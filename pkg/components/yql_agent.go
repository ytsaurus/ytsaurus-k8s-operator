package components

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.ytsaurus.tech/yt/go/yt"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"

	corev1 "k8s.io/api/core/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apihelpers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/k8sutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ypatch"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type YqlAgent struct {
	serverComponent

	cfgen           *ytconfig.Generator
	master          Component
	ytsaurusClient  internalYtsaurusClient
	initEnvironment *InitJob
	secret          *resources.StringSecret
	execSecret      *resources.StringSecret
	qtworker        *Qtworker
}

func NewYQLAgent(cfgen *ytconfig.Generator, ytsaurus *apiproxy.Ytsaurus, yc internalYtsaurusClient, master Component) *YqlAgent {
	l := cfgen.GetComponentLabeller(consts.YqlAgentType, "")

	resource := ytsaurus.GetResource()
	spec := resource.Spec.YQLAgents

	generators := []ConfigGenerator{ServerConfigGenerator(l, func() ([]byte, error) {
		return cfgen.GetYQLAgentConfig(spec)
	})}
	opts := []Option{WithContainerPorts(corev1.ContainerPort{
		Name: consts.YTRPCPortName, ContainerPort: consts.YQLAgentRPCPort, Protocol: corev1.ProtocolTCP,
	})}
	if spec.Qtworker != nil {
		generators = append(generators, qtworkerConfigGenerators(cfgen, spec)...)

		image := resource.Spec.CoreImage
		if spec.Image != nil {
			image = *spec.Image
		}
		for _, role := range qtworkerRoles() {
			opts = append(opts, WithSidecarImage("qtworker-"+role, image))
		}
	}

	instanceSpec := spec.InstanceSpec
	instanceSpec.Locations = slices.Clone(spec.Locations)
	for _, location := range []ytv1.LocationSpec{
		{LocationType: ytv1.LocationTypeYqlAgentRuntime, Path: ytconfig.GetYQLAgentRuntimePath(spec)},
		{LocationType: ytv1.LocationTypeYqlAgentFileStorage, Path: ytconfig.GetYQLAgentFileStoragePath(spec)},
	} {
		if apihelpers.FindFirstLocation(instanceSpec.Locations, location.LocationType) == nil {
			instanceSpec.Locations = append(instanceSpec.Locations, location)
		}
	}

	srv := newServer(
		l,
		ytsaurus,
		&instanceSpec,
		"/usr/bin/ytserver-yql-agent",
		generators,
		cfgen.GetTimbertruckConfig,
		consts.YQLAgentMonitoringPort,
		opts...,
	)

	var execSecret *resources.StringSecret
	if resource.Spec.YQLAgents.DQEngine != nil {
		execSecret = resources.NewStringSecret(l.GetSidecarSecretName("exec"), l, ytsaurus)
	}

	yqlAgent := &YqlAgent{
		serverComponent: newLocalServerComponent(l, ytsaurus, srv),
		cfgen:           cfgen,
		master:          master,
		ytsaurusClient:  yc,
		initEnvironment: NewInitJobForYtsaurus(
			l,
			ytsaurus,
			"yql-agent-environment",
			&resource.Spec.YQLAgents.InstanceSpec,
			YsonConfigGenerator(consts.ClientConfigFileName, cfgen.GetNativeClientConfig),
		),
		secret: resources.NewStringSecret(
			l.GetSecretName(),
			l,
			ytsaurus,
		),
		execSecret: execSecret,
	}
	yqlAgent.initEnvironment.AddScript(consts.YQLAgentInitializationScriptName, yqlAgent.createInitScript)
	yqlAgent.initEnvironment.AddScript(consts.YQLAgentUpdateScriptName, yqlAgent.createUpdateScript)
	if spec.Qtworker != nil {
		yqlAgent.qtworker = newQtworker(spec.Qtworker)
	}
	return yqlAgent
}

func (yqla *YqlAgent) GetFullName() string {
	return yqla.labeller.GetFullComponentName()
}

func (yqla *YqlAgent) GetShortName() string {
	return yqla.labeller.GetInstanceGroup()
}

func (yqla *YqlAgent) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx,
		yqla.server,
		yqla.initEnvironment,
		yqla.secret,
		yqla.execSecret,
	)
}

func (yqla *YqlAgent) NeedUpdate() ComponentStatus {
	status := yqla.serverComponent.NeedUpdate()
	if !status.IsReady() || yqla.qtworker == nil {
		return status
	}
	return yqla.qtworker.needUpdate(yqla.server)
}

func (yqla *YqlAgent) NeedSync() bool {
	if yqla.serverComponent.NeedSync() {
		return true
	}
	if yqla.qtworker == nil {
		return false
	}
	return yqla.IsUpdatingResources() && yqla.qtworker.needUpdate(yqla.server).IsNeedUpdate()
}

func (yqla *YqlAgent) GetCypressPatch() ypatch.PatchSet {
	return ypatch.PatchSet{
		// NOTE: Patch for YtsaurusClient will copy "@cluster_connection" into "//sys/clusters".
		"//sys/@cluster_connection": {
			ypatch.Replace(
				"/yql_agent/stages/production/channel/addresses",
				yqla.cfgen.GetYQLAgentAddresses(),
			),
		},
	}
}

func (yqla *YqlAgent) initUsers() string {
	token, _ := yqla.secret.GetValue(consts.TokenSecretKey)
	commands := createUserCommand(consts.YQLAgentUserName, "", token, true)
	if yqla.execSecret != nil {
		execToken, _ := yqla.execSecret.GetValue(consts.TokenSecretKey)
		commands = append(commands, createUserCommand(consts.YQLAgentExecUserName, "", execToken, false)...)
	}
	return strings.Join(commands, "\n")
}

func (yqla *YqlAgent) scriptDQInit() TextGeneratorFunc {
	if yqla.execSecret == nil {
		return PlainTextGenerator()
	}
	dqDirectoryACE := yt.ACE{
		Action:          yt.ActionAllow,
		Subjects:        []string{consts.YQLAgentExecUserName},
		Permissions:     []yt.Permission{yt.PermissionCreate, yt.PermissionRead, yt.PermissionRemove, yt.PermissionWrite},
		InheritanceMode: yt.InheritanceModeObjectAndDescendants,
	}
	sysAccountACE := yt.ACE{
		Action:          yt.ActionAllow,
		Subjects:        []string{consts.YQLAgentExecUserName},
		Permissions:     []yt.Permission{yt.PermissionUse},
		InheritanceMode: yt.InheritanceModeObjectAndDescendants,
	}
	return JoinTextGenerators(
		PlainTextGenerator("/usr/bin/yt create map_node //sys/yql_agent/dq --ignore-existing"),
		CheckAndAppendPathACLGenerator("//sys/yql_agent/dq", dqDirectoryACE),
		CheckAndAppendPathACLGenerator("//sys/accounts/sys", sysAccountACE),
	)
}

func (yqla *YqlAgent) createInitScript() ([]string, error) {
	var sb strings.Builder
	sb.WriteString("[")
	for _, addr := range yqla.cfgen.GetYQLAgentAddresses() {
		sb.WriteString("\"")
		sb.WriteString(addr)
		sb.WriteString("\";")
	}
	sb.WriteString("]")
	yqlAgentAddrs := sb.String()
	script := []string{
		initJobWithNativeDriverPrologue(),
		yqla.initUsers(),
		"/usr/bin/yt create document //sys/yql_agent/config --attributes '{value={}}' --recursive --ignore-existing",
		fmt.Sprintf("/usr/bin/yt set //sys/@cluster_connection/yql_agent '{stages={production={channel={disable_balancing_on_single_address=%%false;addresses=%v}}}}'", yqlAgentAddrs),
		fmt.Sprintf("/usr/bin/yt get //sys/@cluster_connection | /usr/bin/yt set //sys/clusters/%s", yqla.labeller.GetClusterName()),
	}
	return JoinTextGenerators(
		PlainTextGenerator(script...),
		yqla.scriptDQInit(),
	)()
}

func (yqla *YqlAgent) createUpdateScript() ([]string, error) {
	script := []string{
		initJobWithNativeDriverPrologue(),
		yqla.initUsers(),
		fmt.Sprintf("/usr/bin/yt set //sys/@cluster_connection/yql_agent/stages/production/channel/disable_balancing_on_single_address '%%false'"),
	}
	return JoinTextGenerators(
		PlainTextGenerator(script...),
		yqla.scriptDQInit(),
	)()
}

func (yqla *YqlAgent) configurePodSpec(podSpec *corev1.PodSpec) error {
	spec := yqla.ytsaurus.GetResource().Spec.YQLAgents
	container := &podSpec.Containers[0]

	if ytconfig.YQLAgentNeedsToken(spec) {
		podSpec.Volumes = append(podSpec.Volumes, yqla.secret.GetTokenVolume(consts.YQLAgentTokenVolumeName))
		container.VolumeMounts = append(container.VolumeMounts, yqla.secret.GetTokenVolumeMount(consts.YQLAgentTokenVolumeName))
	}

	if yqla.execSecret != nil {
		podSpec.Volumes = append(podSpec.Volumes, yqla.execSecret.GetTokenVolume(consts.YQLExecTokenVolumeName))
		container.VolumeMounts = append(container.VolumeMounts, yqla.execSecret.GetTokenVolumeMount(consts.YQLExecTokenVolumeName))
	}

	forceIPv4 := "0"
	forceIPv6 := "0"
	if yqla.ytsaurus.GetResource().Spec.UseIPv6 && !yqla.ytsaurus.GetResource().Spec.UseIPv4 {
		forceIPv6 = "1"
	} else if !yqla.ytsaurus.GetResource().Spec.UseIPv6 && yqla.ytsaurus.GetResource().Spec.UseIPv4 {
		forceIPv4 = "1"
	}
	container.Env = append(container.Env,
		corev1.EnvVar{Name: "YT_FORCE_IPV4", Value: forceIPv4},
		corev1.EnvVar{Name: "YT_FORCE_IPV6", Value: forceIPv6},
	)

	for _, mount := range []struct {
		directory  string
		volumeName string
	}{
		{ytconfig.GetYQLAgentRuntimePath(spec), "yql-agent-runtime"},
		{ytconfig.GetYQLAgentFileStoragePath(spec), "yql-agent-file-storage"},
		{ytconfig.ChooseYQLAgentLoggingPath(spec), "yql-agent-logs"},
	} {
		if err := k8sutil.EnsureDirectoryMount(podSpec, container, mount.directory, mount.volumeName); err != nil {
			return err
		}
	}
	for i := range podSpec.InitContainers {
		if podSpec.InitContainers[i].Name == consts.PrepareLocationsContainerName {
			podSpec.InitContainers[i].VolumeMounts = slices.Clone(container.VolumeMounts)
		}
	}

	if yqla.qtworker != nil {
		yqla.qtworker.configurePodSpec(podSpec)
	}
	return nil
}

func (yqla *YqlAgent) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if yqla.ytsaurus.IsUpdating() {
		if !IsUpdatingComponent(yqla.ytsaurus, yqla) {
			return ComponentStatusReadyAfter("Not updating component"), nil
		}
		switch updateState := yqla.ytsaurus.GetUpdateState(); updateState {
		case ytv1.UpdateStateWaitingForPodsRemoval, ytv1.UpdateStateWaitingForPodsCreation:
			// Handle bulk update with pre-checks
			if status, err := handleBulkUpdatingClusterState(ctx, yqla.ytsaurus, yqla, &yqla.component, yqla.server, dry); status != nil {
				return *status, err
			}
		case ytv1.UpdateStateWaitingForYqlaUpdate:
			return yqla.initEnvironment.RunUpdateScript(ctx, dry, yqla.ytsaurus, updateState, consts.YQLAgentUpdateScriptName, nil)
		default:
			return ComponentStatusReady(), nil
		}
	}

	if masterStatus := yqla.master.GetStatus(); !masterStatus.IsRunning() {
		return masterStatus.Blocker(), nil
	}

	if yqla.secret.NeedSync(consts.TokenSecretKey, "") {
		if !dry {
			s := yqla.secret.Build()
			s.StringData = map[string]string{
				consts.TokenSecretKey: yqla.cfgen.GenerateToken(),
			}
			err = yqla.secret.Sync(ctx)
		}
		return ComponentStatusWaitingFor(yqla.secret.Name()), err
	}

	if yqla.execSecret != nil && yqla.execSecret.NeedSync(consts.TokenSecretKey, "") {
		if !dry {
			s := yqla.execSecret.Build()
			s.StringData = map[string]string{
				consts.TokenSecretKey: yqla.cfgen.GenerateToken(),
			}
			err = yqla.execSecret.Sync(ctx)
		}
		return ComponentStatusWaitingFor(yqla.execSecret.Name()), err
	}

	if yqla.ytsaurus.IsReadyForInitJobs() && !yqla.initEnvironment.IsCompleted() {
		if status, err := yqla.initEnvironment.RunScript(ctx, dry, "YQLAgentInit", consts.YQLAgentInitializationScriptName, nil); err != nil || !status.IsReady() {
			return status, err
		}
	}

	if yqla.NeedSync() {
		if !dry {
			ss := yqla.server.buildStatefulSet()

			if err := yqla.configurePodSpec(&ss.Spec.Template.Spec); err != nil {
				return ComponentStatusBlocked("Cannot configure YQL agent volumes: %v", err), err
			}
			if yqla.qtworker != nil {
				if err := yqla.qtworker.annotateResources(&ss.Spec.Template); err != nil {
					return ComponentStatusWaitingFor("qtworker resources hash"), err
				}
			}

			err = yqla.server.Sync(ctx)
		}
		return ComponentStatusWaitingFor("components"), err
	}

	if status, err := yqla.ArePodsReady(ctx); !status.IsReady() || err != nil {
		return status, err
	}

	// FIXME: Refactor this mess. During update flow sync must do only actions for current update phase.
	if yqla.ytsaurus.GetClusterState() == ytv1.ClusterStateUpdating && yqla.ytsaurus.GetUpdateState() == ytv1.UpdateStateWaitingForPodsCreation {
		return ComponentStatusReady(), nil
	}

	return ComponentStatusReady(), nil
}

func (yqla *YqlAgent) UpdatePreCheck(ctx context.Context) ComponentStatus {
	// Get YT client from the ytsaurusClient component
	if yqla.ytsaurusClient == nil {
		return ComponentStatusBlocked("YtsaurusClient component is not available")
	}
	ytClient := yqla.ytsaurusClient.GetYtClient()

	// Check that the number of instances in YT matches the expected instanceCount
	if err := IsInstanceCountEqualYTSpec(ctx, ytClient, consts.YqlAgentType, yqla.server.getInstanceCount()); err != nil {
		return ComponentStatusBlocked("Error: %v", err)
	}

	return ComponentStatusReady()
}
