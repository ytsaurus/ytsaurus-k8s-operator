package components

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.ytsaurus.tech/yt/go/ypath"
	"go.ytsaurus.tech/yt/go/yt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type QueryTracker struct {
	serverComponent

	cfgen *ytconfig.Generator

	ytsaurusClient internalYtsaurusClient
	tabletNodes    []Component
	initCondition  string
	initQTState    *InitJob
	secret         *resources.StringSecret
}

func NewQueryTracker(
	cfgen *ytconfig.Generator,
	ytsaurus *apiproxy.Ytsaurus,
	yc internalYtsaurusClient,
	tabletNodes []Component,
) *QueryTracker {
	l := cfgen.GetComponentLabeller(consts.QueryTrackerType, "")
	resource := ytsaurus.GetResource()

	srv := newServer(
		l,
		ytsaurus,
		&resource.Spec.QueryTrackers.InstanceSpec,
		"/usr/bin/ytserver-query-tracker",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetQueryTrackerConfig(resource.Spec.QueryTrackers)
			}),
		},
		cfgen.GetTimbertruckConfig,
		consts.QueryTrackerMonitoringPort,
		WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.QueryTrackerRPCPort,
			Protocol:      corev1.ProtocolTCP,
		}),
	)

	queryTracker := &QueryTracker{
		serverComponent: newLocalServerComponent(l, ytsaurus, srv),
		cfgen:           cfgen,
		tabletNodes:     tabletNodes,
		initCondition:   "queryTrackerInitCompleted",
		ytsaurusClient:  yc,
		initQTState: NewInitJobForYtsaurus(
			l,
			ytsaurus,
			"qt-state",
			&resource.Spec.QueryTrackers.InstanceSpec,
			YsonConfigGenerator(consts.ClientConfigFileName, cfgen.GetNativeClientConfig),
		),
		secret: resources.NewStringSecret(
			l.GetSecretName(),
			l,
			ytsaurus),
	}
	queryTracker.initQTState.AddScript(consts.InitJobScriptName, queryTracker.createInitQueryTrackerStateScript)
	return queryTracker
}

func (qt *QueryTracker) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx,
		qt.server,
		qt.initQTState,
		qt.secret,
	)
}

func (qt *QueryTracker) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	runStateJob := false
	if qt.ytsaurus.IsUpdating() {
		if !IsUpdatingComponent(qt.ytsaurus, qt) {
			return ComponentStatusReadyAfter("Not updating component"), nil
		}
		switch state := qt.getWorkloadUpdateState(); state {
		case ytv1.UpdateStateWaitingForQTStateUpdatingPrepare, ytv1.UpdateStateWaitingForQTStateUpdate:
			if qt.ytsaurus.IsUpdateStatusConditionTrue(consts.ConditionQTStateUpdated) {
				return ComponentStatusReady(), nil
			}
			needsJob := qt.server.getInstanceCount() > 0 && !qt.ytsaurusClient.ShouldSkipCypressOperations()
			if !qt.ytsaurus.IsUpdateStatusConditionTrue(consts.ConditionQTStatePreparedForUpdating) {
				return qt.prepareStateUpdate(ctx, dry, needsJob), nil
			}
			if state == ytv1.UpdateStateWaitingForQTStateUpdatingPrepare {
				return ComponentStatusReady(), nil
			}
			if !needsJob || qt.initQTState.IsCompleted() {
				return qt.finishStateUpdate(ctx, dry), nil
			}
			runStateJob = true
		case ytv1.UpdateStateWaitingForPodsRemoval, ytv1.UpdateStateWaitingForPodsCreation:
			if status, err := handleBulkUpdatingClusterState(ctx, qt.ytsaurus, qt, &qt.component, qt.server, dry); status != nil {
				return *status, err
			}
		default:
			return ComponentStatusReady(), nil
		}
	}

	if qt.secret.NeedSync(consts.TokenSecretKey, "") {
		if !dry {
			secretSpec := qt.secret.Build()
			secretSpec.StringData = map[string]string{
				consts.TokenSecretKey: qt.cfgen.GenerateToken(),
			}
			err = qt.secret.Sync(ctx)
		}
		return ComponentStatusWaitingFor(qt.secret.Name()), err
	}

	if status, err := qt.setup(ctx, dry); !status.IsReady() || err != nil {
		return status, err
	}
	if runStateJob {
		return qt.syncStateJob(ctx, dry)
	}

	if qt.NeedSync() {
		if !dry {
			err = qt.server.Sync(ctx)
		}

		return ComponentStatusWaitingFor("components"), err
	}

	if status, err := qt.ArePodsReady(ctx); err != nil || !status.IsReady() {
		return status, err
	}
	return ComponentStatusReady(), nil
}

func (qt *QueryTracker) setup(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if qt.server.getInstanceCount() == 0 {
		return ComponentStatusReady(), nil
	}

	// Wait for tablet nodes to proceed with query tracker state init.
	if len(qt.tabletNodes) == 0 {
		return ComponentStatusBlockedBy("tablet nodes"), fmt.Errorf("cannot initialize query tracker without tablet nodes")
	}

	for _, tnd := range qt.tabletNodes {
		if tndStatus := servingDependencyStatus(qt.ytsaurus, tnd); !tndStatus.IsRunning() {
			return tndStatus.Blocker(), nil
		}
	}

	if qt.ytsaurusClient.ShouldSkipCypressOperations() {
		return ComponentStatusReady(), nil
	}

	var ytClient yt.Client
	if !dry {
		ytClient = qt.ytsaurusClient.GetYtClient()
		if ytClient == nil {
			return ComponentStatusWaitingFor("getting yt client"), err
		}
	}

	if qt.ytsaurus.GetClusterState() != ytv1.ClusterStateUpdating {
		if !dry {
			err = qt.createUser(ctx, ytClient)
			if err != nil {
				return ComponentStatusWaitingFor("create qt user"), err
			}
		}
	}

	if !dry {
		err = qt.init(ctx, ytClient)
		if err != nil {
			return ComponentStatusWaitingFor("%s initialization", qt.GetFullName()), err
		}

		qt.ytsaurus.SetStatusCondition(metav1.Condition{
			Type:    qt.initCondition,
			Status:  metav1.ConditionTrue,
			Reason:  "InitQueryTrackerCompleted",
			Message: "Init query tracker successfully completed",
		})
	}

	// During an update the migration runs from the group's own post-update step.
	if !qt.ytsaurus.IsUpdating() {
		if status, err := qt.syncStateJob(ctx, dry); err != nil || !status.IsReady() {
			return status, err
		}
	}

	if qt.ytsaurus.IsStatusConditionTrue(qt.initCondition) {
		return ComponentStatusReady(), err
	}
	return ComponentStatusWaitingFor("setting %s condition", qt.initCondition), err
}

func (qt *QueryTracker) createUser(ctx context.Context, ytClient yt.Client) (err error) {
	logger := log.FromContext(ctx)

	token, _ := qt.secret.GetValue(consts.TokenSecretKey)
	err = CreateUser(ctx, ytClient, "query_tracker", token, true)
	if err != nil {
		logger.Error(err, "Creating user 'query_tracker' failed")
		return err
	}

	return nil
}

func (qt *QueryTracker) init(ctx context.Context, ytClient yt.Client) (err error) {
	logger := log.FromContext(ctx)

	_, err = ytClient.CreateNode(
		ctx,
		ypath.Path("//sys/query_tracker/config"),
		yt.NodeDocument,
		&yt.CreateNodeOptions{
			Attributes: map[string]interface{}{
				"value": map[string]interface{}{
					"query_tracker": map[string]interface{}{
						"ql_engine": map[string]interface{}{
							"default_cluster": qt.labeller.GetClusterName(),
						},
						"chyt_engine": map[string]interface{}{
							"default_cluster": qt.labeller.GetClusterName(),
						},
						"spyt_engine": map[string]interface{}{
							"default_cluster": qt.labeller.GetClusterName(),
						},
					},
				},
			},
			Recursive:      true,
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating document '//sys/query_tracker/config' failed")
		return err
	}

	err = ytClient.SetNode(
		ctx,
		ypath.Path("//sys/@cluster_connection/query_tracker"),
		map[string]interface{}{
			"stages": map[string]interface{}{
				"production": map[string]interface{}{
					"root":    "//sys/query_tracker",
					"user":    "query_tracker",
					"channel": map[string]interface{}{"addresses": qt.cfgen.GetQueryTrackerAddresses()},
				},
			},
		},
		nil,
	)
	if err != nil {
		logger.Error(err, "Setting '//sys/@cluster_connection/query_tracker' failed")
		return err
	}

	clusterConnectionAttr := make(map[string]interface{})
	err = ytClient.GetNode(ctx, ypath.Path("//sys/@cluster_connection"), &clusterConnectionAttr, nil)
	if err != nil {
		logger.Error(err, "Getting '//sys/@cluster_connection' failed")
		return err
	}

	err = ytClient.SetNode(
		ctx,
		ypath.Path(fmt.Sprintf("//sys/clusters/%s", qt.labeller.GetClusterName())),
		clusterConnectionAttr,
		nil,
	)
	if err != nil {
		logger.Error(err, fmt.Sprintf("Setting '//sys/clusters/%s' failed", qt.labeller.GetClusterName()))
		return err
	}

	_, err = ytClient.CreateObject(
		ctx,
		yt.NodeAccessControlObjectNamespace,
		&yt.CreateObjectOptions{
			Attributes: map[string]interface{}{
				"name": "queries",
				"acl": []interface{}{
					map[string]interface{}{
						"action":           "allow",
						"subjects":         []string{"owner"},
						"permissions":      []string{"read", "write", "administer", "remove"},
						"inheritance_mode": "immediate_descendants_only",
					},
					map[string]interface{}{
						"action":           "allow",
						"subjects":         []string{"users"},
						"permissions":      []string{"modify_children"},
						"inheritance_mode": "object_only",
					},
				},
			},
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating access control object namespace 'queries' failed")
		return err
	}

	_, err = ytClient.CreateObject(
		ctx,
		yt.NodeAccessControlObject,
		&yt.CreateObjectOptions{
			Attributes: map[string]interface{}{
				"name":      "nobody",
				"namespace": "queries",
			},
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating access control object 'nobody' in namespace 'queries' failed")
		return err
	}

	_, err = ytClient.CreateObject(
		ctx,
		yt.NodeAccessControlObject,
		&yt.CreateObjectOptions{
			Attributes: map[string]interface{}{
				"name":      "everyone",
				"namespace": "queries",
				"principal_acl": []interface{}{map[string]interface{}{
					"action":      "allow",
					"subjects":    []string{"everyone"},
					"permissions": []string{"read", "use"},
				}},
			},
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating access control object 'everyone' in namespace 'queries' failed")
		return err
	}

	_, err = ytClient.CreateObject(
		ctx,
		yt.NodeAccessControlObject,
		&yt.CreateObjectOptions{
			Attributes: map[string]interface{}{
				"name":      "everyone-use",
				"namespace": "queries",
				"principal_acl": []interface{}{map[string]interface{}{
					"action":      "allow",
					"subjects":    []string{"everyone"},
					"permissions": []string{"use"},
				}},
			},
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating access control object 'everyone-use' in namespace 'queries' failed")
		return err
	}

	_, err = ytClient.CreateObject(
		ctx,
		yt.NodeAccessControlObject,
		&yt.CreateObjectOptions{
			Attributes: map[string]interface{}{
				"name":      "everyone-share",
				"namespace": "queries",
				"principal_acl": []interface{}{map[string]interface{}{
					"action":      "allow",
					"subjects":    []string{"everyone"},
					"permissions": []string{"read", "use"},
				}},
			},
			IgnoreExisting: true,
		},
	)
	if err != nil {
		logger.Error(err, "Creating access control object 'everyone-share' in namespace 'queries' failed")
		return err
	}
	return nil
}

func (qt *QueryTracker) createInitQueryTrackerStateScript() ([]string, error) {
	path := "/usr/bin/init_query_tracker_state"

	script := []string{
		initJobWithNativeDriverPrologue(),
		fmt.Sprintf("if [[ -f \"%s\" ]]; then %s --force --latest --proxy %s; fi",
			path, path, qt.cfgen.GetHTTPProxiesServiceAddress(consts.DefaultHTTPProxyRole)),
	}

	return script, nil
}

func (qt *QueryTracker) syncStateJob(ctx context.Context, dry bool) (ComponentStatus, error) {
	if !dry {
		job := qt.initQTState.Build()
		job.Spec.Template.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{qt.secret.GetEnvSource()}
	}
	return qt.initQTState.Sync(ctx, dry)
}

func (qt *QueryTracker) prepareStateUpdate(ctx context.Context, dry, needsJob bool) ComponentStatus {
	if !dry {
		if needsJob {
			qt.initQTState.Restart()
		}
		qt.ytsaurus.SetUpdateStatusCondition(ctx, metav1.Condition{
			Type:    consts.ConditionQTStatePreparedForUpdating,
			Status:  metav1.ConditionTrue,
			Reason:  "QTStatePreparedForUpdating",
			Message: "Query Tracker state prepared for updating",
		})
		qt.ytsaurus.SetUpdateStatusCondition(ctx, metav1.Condition{
			Type:    consts.ConditionQTStateUpdated,
			Status:  metav1.ConditionFalse,
			Reason:  string(ytv1.UpdateStateWaitingForQTStateUpdate),
			Message: "Waiting for the query tracker state migration job",
		})
	}
	return ComponentStatusUpdating("Preparing query tracker state migration")
}

func (qt *QueryTracker) finishStateUpdate(ctx context.Context, dry bool) ComponentStatus {
	if !dry {
		qt.ytsaurus.SetUpdateStatusCondition(ctx, metav1.Condition{
			Type:    consts.ConditionQTStateUpdated,
			Status:  metav1.ConditionTrue,
			Reason:  "QTStateUpdated",
			Message: "Query tracker state updated",
		})
	}
	return ComponentStatusUpdating("Recording query tracker state migration completion")
}

func (qt *QueryTracker) UpdatePreCheck(ctx context.Context) ComponentStatus {
	// Get YT client from the ytsaurusClient component
	if qt.ytsaurusClient == nil {
		return ComponentStatusBlocked("YtsaurusClient component is not available")
	}
	ytClient := qt.ytsaurusClient.GetYtClient()

	// Check that the number of instances in YT matches the expected instanceCount
	if err := IsInstanceCountEqualYTSpec(ctx, ytClient, consts.QueryTrackerType, qt.server.getInstanceCount()); err != nil {
		return ComponentStatusBlocked("Error: %v", err)
	}

	return ComponentStatusReady()
}
