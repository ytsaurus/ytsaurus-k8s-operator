package components

import (
	"context"
	"fmt"
	"slices"

	"go.ytsaurus.tech/yt/go/ypath"
	"go.ytsaurus.tech/yt/go/yt"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type DataNode struct {
	serverComponent

	cfgen          *ytconfig.NodeGenerator
	master         Component
	ytsaurusClient internalYtsaurusClient
}

type dataNodeCounterCheck struct {
	path ypath.Path
	name string
}

func NewDataNode(
	cfgen *ytconfig.NodeGenerator,
	ytsaurus *apiproxy.Ytsaurus,
	master Component,
	yc internalYtsaurusClient,
	spec *ytv1.DataNodesSpec,
) *DataNode {
	l := cfgen.GetComponentLabeller(consts.DataNodeType, spec.Name)

	srv := newServer(
		l,
		ytsaurus,
		&spec.InstanceSpec,
		"/usr/bin/ytserver-node",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetDataNodeConfig(spec)
			}),
		},
		cfgen.GetTimbertruckConfig,
		consts.DataNodeMonitoringPort,
		WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.DataNodeRPCPort,
			Protocol:      corev1.ProtocolTCP,
		}),
	)

	return &DataNode{
		serverComponent: newLocalServerComponent(l, ytsaurus, srv),
		cfgen:           cfgen,
		master:          master,
		ytsaurusClient:  yc,
	}
}

func (n *DataNode) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx, n.server)
}

func (n *DataNode) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if n.ytsaurus.GetClusterState() == ytv1.ClusterStateUpdating {
		if n.ytsaurus.GetUpdateState() == ytv1.UpdateStateWaitingForImaginaryChunksAbsence {
			if status, err := n.handleImaginaryChunksMigration(ctx, dry); status != nil {
				return *status, err
			}
		}
		if status, err := dispatchComponentUpdate(ctx, n.ytsaurus, n, &n.component, n.server, dry); status != nil {
			return *status, err
		}
	}

	if masterStatus := n.master.GetStatus(); !masterStatus.IsRunning() {
		return masterStatus.Blocker(), nil
	}

	if n.NeedSync() {
		if !dry {
			err = n.server.Sync(ctx)
		}
		return ComponentStatusWaitingFor("components"), err
	}

	return n.ArePodsReady(ctx)
}

func (n *DataNode) UpdatePreCheck(ctx context.Context) ComponentStatus {
	var dataNodeRollingCounterChecks = [...]dataNodeCounterCheck{
		{path: ypath.Path(consts.LostVitalChunksCountPath), name: "lost vital chunks"},
		{path: ypath.Path(consts.ParityMissingChunksCountPath), name: "parity missing chunks"},
		{path: ypath.Path(consts.DataMissingChunksCountPath), name: "data missing chunks"},
		{path: ypath.Path(consts.UnsafelyPlacedChunksCountPath), name: "unsafely placed chunks"},
		{path: ypath.Path(consts.QuorumMissingChunksCountPath), name: "quorum missing chunks"},
	}

	if n.ytsaurusClient == nil {
		return ComponentStatusBlocked("YtsaurusClient component is not available")
	}
	ytClient := n.ytsaurusClient.GetYtClient()
	if ytClient == nil {
		return ComponentStatusBlocked("YT client is not available")
	}

	var roll *stsRollingStatus
	if getComponentUpdateStrategy(n.ytsaurus, n.GetType(), n.GetShortName()) == ytv1.ComponentUpdateModeTypeRollingUpdate {
		var err error
		if roll, err = n.server.getRollingUpdateStatus(ctx); err != nil {
			return ComponentStatusBlocked("Failed to get rolling update status: %v", err)
		}
		if roll == nil {
			return ComponentStatusBlocked("Waiting for StatefulSet status of %s", n.GetFullName())
		}
		// Pods at ordinals >= partition are released; the one at partition was released last.
		if roll.partition < roll.totalCount {
			ordinal := int(roll.partition)
			if status := n.checkLastUpdatedDataNode(ctx, ytClient, roll, ordinal); status.SyncStatus != SyncStatusReady {
				return status
			}
			// The node is back: lift the pending_restart set before its pod was released.
			// Only the operator's own request is removed, requests of other users are kept.
			address := n.GetLabeller().GetInstanceAddressPort(ordinal, consts.DataNodeRPCPort)
			if _, err := ytClient.RemoveMaintenance(ctx, yt.MaintenanceComponentClusterNode, address, &yt.RemoveMaintenanceOptions{
				Mine: ptr.To(true),
				Type: ptr.To(yt.MaintenanceTypePendingRestart),
			}); err != nil {
				return ComponentStatusBlocked("Failed to remove pending restart of data node %s: %v", address, err)
			}
		}
	}

	for _, check := range dataNodeRollingCounterChecks {
		if status := checkDataNodeCounter(ctx, ytClient, check); status.SyncStatus != SyncStatusReady {
			return status
		}
	}

	// Mark the node as pending_restart, so masters count its replicas as temporarily unavailable instead of
	// replicating and repairing them while it restarts. Masters drop the request on their own
	// after //sys/@config/node_tracker/pending_restart_lease_timeout.
	if roll != nil && roll.partition > 0 {
		address := n.GetLabeller().GetInstanceAddressPort(int(roll.partition-1), consts.DataNodeRPCPort)
		pendingRestartPath := ypath.Path(consts.ComponentCypressPath(consts.DataNodeType)).Child(address).Attr("pending_restart")
		var pendingRestart bool
		if err := ytClient.GetNode(ctx, pendingRestartPath, &pendingRestart, nil); err != nil {
			return ComponentStatusBlocked("Failed to get pending restart of data node %s: %v", address, err)
		}
		if !pendingRestart {
			comment := fmt.Sprintf("ytsaurus-k8s-operator: rolling update of %s", n.GetFullName())
			if _, err := ytClient.AddMaintenance(ctx, yt.MaintenanceComponentClusterNode, address, yt.MaintenanceTypePendingRestart, comment, nil); err != nil {
				return ComponentStatusBlocked("Failed to set pending restart of data node %s: %v", address, err)
			}
		}
	}

	return ComponentStatusReady()
}

// checkLastUpdatedDataNode verifies the data node at the given ordinal released by the rolling
// partition: its pod must be Ready at the update revision, and the node itself must report online,
// which it does only after every master cell has acknowledged its full data heartbeat.
func (n *DataNode) checkLastUpdatedDataNode(ctx context.Context, ytClient yt.Client, roll *stsRollingStatus, ordinal int) ComponentStatus {
	podName := fmt.Sprintf("%s-%d", n.GetLabeller().GetServerStatefulSetName(), ordinal)
	pods, err := n.server.listPods(ctx)
	if err != nil {
		return ComponentStatusBlocked("Failed to list pods: %v", err)
	}
	i := slices.IndexFunc(pods, func(pod corev1.Pod) bool { return pod.Name == podName })
	if i < 0 || podIsTerminating(&pods[i]) ||
		pods[i].Labels[appsv1.StatefulSetRevisionLabel] != roll.updateRevision ||
		!podConditionIsTrue(&pods[i], corev1.PodReady) {
		return ComponentStatusBlocked("Waiting for data node pod %s to be ready at revision %s", podName, roll.updateRevision)
	}

	address := n.GetLabeller().GetInstanceAddressPort(ordinal, consts.DataNodeRPCPort)
	sensorPath := ypath.Path(consts.ComponentCypressPath(consts.DataNodeType)).
		JoinChild(address, "orchid", "sensors", "yt", "data_node", "online")
	var projections []struct {
		Value float64 `yson:"value"`
	}
	if err := ytClient.GetNode(ctx, sensorPath, &projections, nil); err != nil {
		return ComponentStatusBlocked("Waiting for data node %s to report its online state: %v", address, err)
	}
	if len(projections) == 0 {
		return ComponentStatusBlocked("Waiting for data node %s to report its online state", address)
	}
	for _, projection := range projections {
		if projection.Value != 1 {
			return ComponentStatusBlocked("Waiting for data node %s to be online on all master cells", address)
		}
	}
	return ComponentStatusReady()
}

func checkDataNodeCounter(ctx context.Context, ytClient yt.Client, check dataNodeCounterCheck) ComponentStatus {
	count := 0
	if err := ytClient.GetNode(ctx, check.path, &count, nil); err != nil {
		return ComponentStatusBlocked("failed to get %s count: %v", check.name, err)
	}
	if count > 0 {
		return ComponentStatusBlocked("there are %s: %v", check.name, count)
	}
	return ComponentStatusReady()
}

// handleImaginaryChunksMigration will remove dnd pods if client component detects active dnds with imaginary chunks
// and sets relevant condition.
// Nodes pods will be recreated (and updated if needed) later at UpdateStateWaitingForPodsCreation stage.
// After that they will be re-registered in master with real chunks, since client component will set an attribute in cypress.
func (n *DataNode) handleImaginaryChunksMigration(ctx context.Context, dry bool) (*ComponentStatus, error) {
	if !n.ytsaurus.IsUpdateStatusConditionTrue(consts.ConditionDataNodesNeedPodsRemoval) {
		// nothing to do, either no imaginary chunks is detected or condition to remove pods is not set yet
		return nil, nil
	}
	// https://github.com/ytsaurus/ytsaurus-k8s-operator/issues/396
	var err error
	if !dry {
		err = removePods(ctx, n.server, &n.component)
	}
	return ptr.To(ComponentStatusUpdateStep("pods removal for imaginary chunks migration")), err
}
