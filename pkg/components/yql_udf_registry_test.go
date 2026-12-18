package components

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.ytsaurus.tech/yt/go/yson"
	"go.ytsaurus.tech/yt/go/yt"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestUDFRegistry(t *testing.T) {
	resource := &ytv1.Ytsaurus{}
	resource.Name = "test"
	resource.Spec.CoreImage = "core:1"
	resource.Spec.QueryTrackers = &ytv1.QueryTrackerSpec{}
	resource.Spec.QueryTrackers.InstanceCount = 1
	resource.Spec.YQLAgents = &ytv1.YQLAgentSpec{}
	cluster := apiproxy.NewYtsaurus(resource, nil, nil, nil)
	cfgen := ytconfig.NewGenerator(resource, "cluster.local")
	yc := NewYtsaurusClient(cfgen, cluster, nil, nil, nil)
	newAgent := func() *YqlAgent { return NewYQLAgent(cfgen, cluster, yc, nil, nil) }

	require.Nil(t, newAgent().provisionUdfRegistry)
	resource.Spec.YQLAgents.Qtworker = &ytv1.YQLQtworkerSpec{}
	coreJob := newAgent().provisionUdfRegistry
	coreContainer := coreJob.Build().Spec.Template.Spec.Containers[0]
	require.Equal(t, "core:1", coreContainer.Image)
	require.Contains(t, coreContainer.Env, corev1.EnvVar{Name: "YQL_AGENT_IMAGE", Value: coreContainer.Image})

	resource.Spec.YQLAgents.Image = ptr.To("agent:2")
	agent := newAgent()
	job := agent.provisionUdfRegistry
	container := job.Build().Spec.Template.Spec.Containers[0]
	require.Equal(t, "agent:2", container.Image)
	require.NotEqual(t, coreJob.reason, job.reason)
	require.Equal(t, agent.udfUploadSecret.Name(), container.EnvFrom[0].SecretRef.Name)
	require.Subset(t, container.Env, getDefaultEnv())
	require.Contains(t, container.Env, corev1.EnvVar{Name: "YT_CLUSTER", Value: "test"})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "YQL_AGENT_IMAGE", Value: container.Image})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "YT_PROXY", Value: cfgen.GetHTTPProxiesAddress(consts.DefaultHTTPProxyRole)})

	config, err := job.configs.Build()
	require.NoError(t, err)
	script := config.Data[consts.InitJobScriptName]
	coreConfig, err := coreJob.configs.Build()
	require.NoError(t, err)
	require.Equal(t, coreConfig.Data[consts.InitJobScriptName], script)
	require.NotContains(t, script, "/orchid/yql_agent/ready")
	require.Contains(t, script, `udf_admin upload --cluster "$YT_CLUSTER" --proxy "$YT_PROXY"`)
	require.Contains(t, script, `udf_admin prune --cluster "$YT_CLUSTER" --proxy "$YT_PROXY"`)

	agent.udfUploadSecret.OldObject().StringData = map[string]string{consts.TokenSecretKey: "uploader-token"}
	for _, generate := range []TextGeneratorFunc{agent.createInitScript, agent.createUpdateScript} {
		commands, err := generate()
		require.NoError(t, err)
		script := strings.Join(commands, "\n")
		require.Contains(t, script, sha256String("uploader-token"))
		require.Contains(t, script, consts.YQLUDFMetaUserName)
		require.Contains(t, script, CheckPathPermission(udfRegistryPath, consts.YQLUDFUploaderUserName, "write"))
		require.Contains(t, script, CheckPathPermission("//sys/accounts/sys", consts.YQLUDFUploaderUserName, "use"))
		require.NotContains(t, script, "udf_admin")
		_, rest, ok := strings.Cut(script, "yt create access_control_object --attributes '")
		require.True(t, ok)
		attrs, _, ok := strings.Cut(rest, "' --ignore-existing")
		require.True(t, ok)
		var aco struct {
			Name         string   `yson:"name"`
			Namespace    string   `yson:"namespace"`
			PrincipalACL []yt.ACE `yson:"principal_acl"`
		}
		require.NoError(t, yson.Unmarshal([]byte(attrs), &aco))
		require.Equal(t, "queries/admin", aco.Namespace+"/"+aco.Name)
		require.Len(t, aco.PrincipalACL, 1)
		require.Equal(t, yt.ActionAllow, aco.PrincipalACL[0].Action)
		require.ElementsMatch(t, []string{"admins", consts.YQLUDFUploaderUserName}, aco.PrincipalACL[0].Subjects)
		require.ElementsMatch(t, []yt.Permission{yt.PermissionAdminister, yt.PermissionRead, yt.PermissionUse}, aco.PrincipalACL[0].Permissions)
	}
}
