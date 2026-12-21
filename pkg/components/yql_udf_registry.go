package components

import (
	"go.ytsaurus.tech/yt/go/yt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

const udfRegistryPath = "//sys/yql_agent/udfs"

const registryProvisionScript = `set -eu -o pipefail
marker=//sys/yql_agent/udfs/@provisioned
exists=$(yt exists "$marker")
provisioned=""
if [[ "$exists" == true ]]; then
    provisioned=$(yt get "$marker")
fi
if [[ "$provisioned" == "\"$YQL_AGENT_IMAGE\"" ]]; then
    exit 0
fi

shopt -s nullglob
udfs=(/usr/lib/yql/lib*_udf.so)
if (( ${#udfs[@]} == 0 )); then
    echo "No bundled UDFs found in /usr/lib/yql" >&2
    exit 1
fi

yt remove --force "$marker"
udf_admin upload --cluster "$YT_CLUSTER" --proxy "$YT_PROXY" --stage production --yql-agent-stage production "${udfs[@]}"
udf_admin prune --cluster "$YT_CLUSTER" --proxy "$YT_PROXY" --yes
yt set "$marker" "\"$YQL_AGENT_IMAGE\""
`

func (yqla *YqlAgent) needsUDFRegistry() bool {
	qt := yqla.ytsaurus.GetResource().Spec.QueryTrackers
	return yqla.qtworker != nil && qt != nil && qt.InstanceCount > 0 &&
		!yqla.ytsaurusClient.ShouldSkipCypressOperations() && yqla.ytsaurus.GetClusterMaintenance().Shutdown == ytv1.ClusterShutdownNone
}

func (yqla *YqlAgent) scriptUDFRegistryInit() TextGeneratorFunc {
	if !yqla.needsUDFRegistry() {
		return PlainTextGenerator()
	}
	token, _ := yqla.udfUploadSecret.GetValue(consts.TokenSecretKey)
	uploader := []string{consts.YQLUDFUploaderUserName}
	return JoinTextGenerators(
		PlainTextGenerator(createUserCommand(consts.YQLUDFUploaderUserName, "", token, false)...),
		PlainTextGenerator(createUserCommand(consts.YQLUDFMetaUserName, "", "", false)...),
		PlainTextGenerator("/usr/bin/yt create map_node "+udfRegistryPath+" --recursive --ignore-existing"),
		CheckAndAppendPathACLGenerator(udfRegistryPath, yt.ACE{
			Action:          yt.ActionAllow,
			Subjects:        uploader,
			Permissions:     []yt.Permission{yt.PermissionWrite, yt.PermissionRead, yt.PermissionRemove},
			InheritanceMode: yt.InheritanceModeObjectAndDescendants,
		}),
		CheckAndAppendPathACLGenerator("//sys/accounts/sys", yt.ACE{
			Action:      yt.ActionAllow,
			Subjects:    uploader,
			Permissions: []yt.Permission{yt.PermissionUse},
		}),
		SprintfYsonGenerator("/usr/bin/yt create access_control_object --attributes '%s' --ignore-existing", map[string]any{
			"name":      "admin",
			"namespace": "queries",
			"principal_acl": []yt.ACE{{
				Action:      yt.ActionAllow,
				Subjects:    []string{"admins", consts.YQLUDFUploaderUserName},
				Permissions: []yt.Permission{yt.PermissionAdminister, yt.PermissionRead, yt.PermissionUse},
			}},
		}),
	)
}

func (yqla *YqlAgent) newUdfRegistryProvisioningJob() *InitJob {
	spec := &yqla.ytsaurus.GetResource().Spec
	job := NewInitJobForYtsaurus(yqla.labeller, yqla.ytsaurus, "udf-registry", &spec.YQLAgents.InstanceSpec)
	image := ptr.Deref(spec.YQLAgents.Image, spec.CoreImage)
	// Rerun the job when the agent image changes.
	job.reason = "UDFRegistryProvision_" + sha256String(image)
	job.env = []corev1.EnvVar{
		{Name: "YT_PROXY", Value: yqla.cfgen.GetHTTPProxiesAddress(consts.DefaultHTTPProxyRole)},
		{Name: "YT_CLUSTER", Value: yqla.labeller.GetClusterName()},
		{Name: "YQL_AGENT_IMAGE", Value: image},
	}
	job.envFrom = []corev1.EnvFromSource{yqla.udfUploadSecret.GetEnvSource()}
	job.AddScript(consts.InitJobScriptName, PlainTextGenerator(registryProvisionScript))
	return job
}
