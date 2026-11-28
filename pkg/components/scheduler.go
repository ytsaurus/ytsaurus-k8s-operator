package components

import (
	"context"
	"fmt"
	"strings"

	"go.ytsaurus.tech/yt/go/ypath"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"

	corev1 "k8s.io/api/core/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

const (
	schedulerAlertsPath = "//sys/scheduler/@alerts"
	orchidPath          = "//sys/scheduler/orchid"
)

type Scheduler struct {
	serverComponent

	cfgen            *ytconfig.Generator
	master           Component
	tabletNodes      []Component
	ytsaurusClient   internalYtsaurusClient
	initUserJob      *InitJob
	initOpArchiveJob *InitJob
	secret           *resources.StringSecret
}

func NewScheduler(
	cfgen *ytconfig.Generator,
	ytsaurus *apiproxy.Ytsaurus,
	master Component,
	yc internalYtsaurusClient,
	tabletNodes []Component,
) *Scheduler {
	l := cfgen.GetComponentLabeller(consts.SchedulerType, "")

	resource := ytsaurus.GetResource()

	srv := newServer(
		l,
		ytsaurus,
		&resource.Spec.Schedulers.InstanceSpec,
		"/usr/bin/ytserver-scheduler",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetSchedulerConfig(resource.Spec.Schedulers)
			}),
		},
		cfgen.GetTimbertruckConfig,
		consts.SchedulerMonitoringPort,
		WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.SchedulerRPCPort,
			Protocol:      corev1.ProtocolTCP,
		}),
	)

	scheduler := Scheduler{
		serverComponent: newLocalServerComponent(l, ytsaurus, srv),
		cfgen:           cfgen,
		master:          master,
		tabletNodes:     tabletNodes,
		ytsaurusClient:  yc,
		initUserJob: NewInitJobForYtsaurus(
			l,
			ytsaurus,
			"user",
			&resource.Spec.Schedulers.InstanceSpec,
			YsonConfigGenerator(consts.ClientConfigFileName, cfgen.GetNativeClientConfig),
		),
		initOpArchiveJob: NewInitJobForYtsaurus(
			l,
			ytsaurus,
			"op-archive",
			&resource.Spec.Schedulers.InstanceSpec,
			YsonConfigGenerator(consts.ClientConfigFileName, cfgen.GetNativeClientConfig),
		),
		secret: resources.NewStringSecret(
			l.GetSecretName(),
			l,
			ytsaurus),
	}

	scheduler.initUserJob.AddInitJobScript(scheduler.createInitUserScript)

	scheduler.initOpArchiveJob.AddScript(consts.OperationsArchiveInitializationScriptName, scheduler.scriptInitOperationsArchive)
	scheduler.initOpArchiveJob.AddScript(consts.OperationsArchiveUpdateScriptName, scheduler.scriptInitOperationsArchive)
	scheduler.initOpArchiveJob.envFrom = []corev1.EnvFromSource{scheduler.secret.GetEnvSource()}

	return &scheduler
}

func (s *Scheduler) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx,
		s.server,
		s.initOpArchiveJob,
		s.initUserJob,
		s.secret,
	)
}

func (s *Scheduler) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if s.ytsaurus.IsUpdating() {
		if !IsUpdatingComponent(s.ytsaurus, s) {
			return ComponentStatusReadyAfter("Not updating component"), nil
		}
		switch updateState := s.getWorkloadUpdateState(); updateState {
		case ytv1.UpdateStateWaitingForPodsRemoval, ytv1.UpdateStateWaitingForPodsCreation:
			if status, err := dispatchComponentUpdate(ctx, s.ytsaurus, s, &s.component, s.server, dry); status != nil {
				return *status, err
			}
		case ytv1.UpdateStateWaitingForOpArchiveUpdate:
			if s.ytsaurus.IsUpdateStatusConditionTrue(s.ytsaurus.GetUpdateStateCompleteCondition(updateState)) {
				return ComponentStatusReady(), nil
			}
			if status := s.tabletsForOpArchive(); !status.IsReady() {
				return status, nil
			}
			return s.initOpArchiveJob.RunUpdateScript(ctx, dry, s.ytsaurus, updateState, consts.OperationsArchiveUpdateScriptName, nil)
		default:
			return ComponentStatusReady(), nil
		}
	}

	if masterStatus := s.master.GetStatus(); !masterStatus.IsRunning() {
		return masterStatus.Blocker(), nil
	}

	if s.secret.NeedSync(consts.TokenSecretKey, "") {
		if !dry {
			secretSpec := s.secret.Build()
			secretSpec.StringData = map[string]string{
				consts.TokenSecretKey: s.cfgen.GenerateToken(),
			}
			err = s.secret.Sync(ctx)
		}
		return ComponentStatusWaitingFor(s.secret.Name()), err
	}

	if s.NeedSync() {
		if !dry {
			err = s.server.Sync(ctx)
		}
		return ComponentStatusWaitingFor("components"), err
	}

	if status, err := s.ArePodsReady(ctx); !status.IsReady() || err != nil {
		return status, err
	}

	if s.ytsaurus.IsReadyForInitJobs() && !s.initOpArchiveJob.IsCompleted() {
		if status, err := s.initOpArchive(ctx, dry); !status.IsReady() || err != nil {
			return status, err
		}
	}

	return ComponentStatusReady(), nil
}

func (s *Scheduler) initOpArchive(ctx context.Context, dry bool) (ComponentStatus, error) {
	if len(s.tabletNodes) == 0 {
		return ComponentStatusReady(), nil
	}

	status, err := s.initUserJob.Sync(ctx, dry)
	if status.SyncStatus != SyncStatusReady {
		return status, err
	}

	if status := s.tabletsForOpArchive(); !status.IsReady() {
		return status, nil
	}
	return s.initOpArchiveJob.RunScript(ctx, dry, "InitOperationsArchive", consts.OperationsArchiveInitializationScriptName, nil)
}

func (s *Scheduler) tabletsForOpArchive() ComponentStatus {
	for _, tnd := range s.tabletNodes {
		if status := servingDependencyStatus(s.ytsaurus, tnd); !status.IsRunning() {
			return status.Blocker()
		}
	}
	return ComponentStatusReady()
}

func (s *Scheduler) createInitUserScript() string {
	token, _ := s.secret.GetValue(consts.TokenSecretKey)
	commands := createUserCommand("operation_archivarius", "", token, true)
	script := []string{
		initJobWithNativeDriverPrologue(),
	}
	script = append(script, commands...)

	return strings.Join(script, "\n")
}

// omgronny: The file was renamed in ytsaurus image. Refer to
// https://github.com/ytsaurus/ytsaurus/commit/e5348fef221110ce27bba13df5f9790649084b01
const setInitOpArchivePath = `
export INIT_OP_ARCHIVE=/usr/bin/init_operations_archive
if [ ! -f $INIT_OP_ARCHIVE ]; then
export INIT_OP_ARCHIVE=/usr/bin/init_operation_archive
fi
`

func (s *Scheduler) scriptInitOperationsArchive() ([]string, error) {
	return []string{
		initJobWithNativeDriverPrologue(),
		setInitOpArchivePath,
		fmt.Sprintf("$INIT_OP_ARCHIVE --force --latest --proxy %s",
			s.cfgen.GetHTTPProxiesServiceAddress(consts.DefaultHTTPProxyRole)),
		SetWithIgnoreExisting("//sys/cluster_nodes/@config", "'{\"%true\" = {job_agent={enable_job_reporter=%true}}}'"),
	}, nil
}

func (s *Scheduler) UpdatePreCheck(ctx context.Context) ComponentStatus {
	logger := log.FromContext(ctx)

	if s.ytsaurusClient == nil {
		return ComponentStatusBlocked("YtsaurusClient component is not available")
	}

	ytClient := s.ytsaurusClient.GetYtClient()
	if ytClient == nil {
		return ComponentStatusBlocked("YT client is not available")
	}

	// Check for scheduler alerts
	var schedulerAlerts []any
	if err := ytClient.GetNode(ctx, ypath.Path(schedulerAlertsPath), &schedulerAlerts, nil); err != nil {
		return ComponentStatusBlocked("Could not check scheduler alerts: %v", err)
	}

	alertCount := len(schedulerAlerts)
	if alertCount > 0 {
		return ComponentStatusBlocked("Scheduler has %d alerts: %v", alertCount, schedulerAlerts)
	}

	// Try to get orchid data
	var orchidData map[string]interface{}
	if err := ytClient.GetNode(ctx, ypath.Path(orchidPath), &orchidData, nil); err != nil {
		return ComponentStatusBlocked("Failed to get scheduler orchid data: %v", err)
	}
	logger.Info("Scheduler orchid data retrieved successfully")

	return ComponentStatusReady()
}
