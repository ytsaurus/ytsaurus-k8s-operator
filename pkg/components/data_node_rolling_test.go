package components

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.ytsaurus.tech/yt/go/ypath"
	"go.ytsaurus.tech/yt/go/yson"
	"go.ytsaurus.tech/yt/go/yt"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
)

const (
	dndOperatorUser = "operator"
	dndAdminUser    = "admin"
)

// dndYtClient serves the YT requests of data node pre-checks from the fixture.
type dndYtClient struct {
	internalYtsaurusClient
	yt.Client
	f *dndRollingFixture
}

func (c dndYtClient) GetYtClient() yt.Client { return c }

func (c dndYtClient) GetNode(_ context.Context, path ypath.YPath, result any, _ *yt.GetNodeOptions) error {
	return c.f.get(string(path.YPath()), result)
}

func (c dndYtClient) AddMaintenance(
	_ context.Context,
	component yt.MaintenanceComponent,
	address string,
	maintenanceType yt.MaintenanceType,
	_ string,
	_ *yt.AddMaintenanceOptions,
) (*yt.AddMaintenanceResponse, error) {
	f := c.f
	f.ytRequests++
	require.Equal(f.t, yt.MaintenanceComponentClusterNode, component)
	require.Equal(f.t, yt.MaintenanceTypePendingRestart, maintenanceType)
	require.NotContains(f.t, f.pendingRestart[address], dndOperatorUser, "duplicate pending restart of %s", address)
	f.pendingRestart[address] = append(f.pendingRestart[address], dndOperatorUser)
	f.added = append(f.added, address)
	return &yt.AddMaintenanceResponse{}, nil
}

func (c dndYtClient) RemoveMaintenance(
	_ context.Context,
	component yt.MaintenanceComponent,
	address string,
	options *yt.RemoveMaintenanceOptions,
) (*yt.RemoveMaintenanceResponse, error) {
	f := c.f
	f.ytRequests++
	require.Equal(f.t, yt.MaintenanceComponentClusterNode, component)
	require.Equal(f.t, ptr.To(true), options.Mine, "only the operator's own requests are removed")
	require.Equal(f.t, ptr.To(yt.MaintenanceTypePendingRestart), options.Type)
	var kept []string
	for _, user := range f.pendingRestart[address] {
		if user != dndOperatorUser {
			kept = append(kept, user)
		}
	}
	if len(kept) == 0 {
		delete(f.pendingRestart, address)
	} else {
		f.pendingRestart[address] = kept
	}
	return &yt.RemoveMaintenanceResponse{}, nil
}

// dndRollingFixture simulates the StatefulSet (partition, revisions, pods) and the cluster.
type dndRollingFixture struct {
	server
	t               *testing.T
	cluster         *apiproxy.Ytsaurus
	node            *DataNode
	roll            stsRollingStatus
	pods            []corev1.Pod
	online          map[int]float64     // missing ordinal: the sensor read fails
	pendingRestart  map[string][]string // address -> users who requested pending restart
	added           []string            // addresses passed to AddMaintenance
	lostVitalChunks int
	ytRequests      int
}

func (f *dndRollingFixture) getInstanceCount() int32 { return f.roll.totalCount }
func (f *dndRollingFixture) getMinReadyInstanceCount(margin int32) int32 {
	return f.roll.totalCount - margin
}
func (*dndRollingFixture) needUpdate() ComponentStatus { return ComponentStatusReady() }
func (f *dndRollingFixture) getRollingUpdateStatus(context.Context) (*stsRollingStatus, error) {
	roll := f.roll
	return &roll, nil
}
func (f *dndRollingFixture) listPods(context.Context) ([]corev1.Pod, error) { return f.pods, nil }
func (f *dndRollingFixture) setUpdateStrategy(_ appsv1.StatefulSetUpdateStrategyType, partition, _ int32) {
	f.roll.partition = partition
}
func (*dndRollingFixture) Sync(context.Context) error { return nil }

func newDndRollingFixture(t *testing.T, runPreChecks *bool) *dndRollingFixture {
	t.Helper()
	l := &labeller.Labeller{Namespace: "sample", ResourceName: "cluster", ClusterName: "cluster",
		ComponentType: consts.DataNodeType, InstanceGroup: "rack-a", UseShortNames: true, ClusterDomain: "company.internal"}
	cr := &ytv1.Ytsaurus{}
	// Selector by the short group name, as the update plan is written by users.
	cr.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
		Component: ytv1.Component{Type: consts.DataNodeType, Name: "rack-a"},
		Strategy:  &ytv1.ComponentUpdateStrategy{RollingUpdate: &ytv1.ComponentRollingUpdateMode{}, RunPreChecks: runPreChecks},
	}}
	cr.Status.State = ytv1.ClusterStateUpdating
	cr.Status.UpdateStatus.State = ytv1.UpdateStateWaitingForPodsRemoval
	cr.Status.UpdateStatus.UpdatingComponents = []ytv1.Component{{Type: consts.DataNodeType, Name: "rack-a"}}

	f := &dndRollingFixture{
		t:       t,
		cluster: apiproxy.NewYtsaurus(cr, nil, nil, nil),
		roll: stsRollingStatus{
			totalCount: 3, partition: 3, availableReplicas: 3,
			currentRevision: testOldRevision, updateRevision: testUpdateRevision,
		},
		online:         map[int]float64{},
		pendingRestart: map[string][]string{},
	}
	f.node = &DataNode{serverComponent: serverComponent{component: component{labeller: l, ytsaurus: f.cluster}}}
	f.node.server = f
	f.node.ytsaurusClient = dndYtClient{f: f}
	return f
}

func (f *dndRollingFixture) address(ordinal int) string {
	return f.node.GetLabeller().GetInstanceAddressPort(ordinal, consts.DataNodeRPCPort)
}

func (f *dndRollingFixture) get(path string, result any) error {
	f.ytRequests++
	switch path {
	case consts.LostVitalChunksCountPath:
		*result.(*int) = f.lostVitalChunks
		return nil
	case consts.ParityMissingChunksCountPath, consts.DataMissingChunksCountPath,
		consts.UnsafelyPlacedChunksCountPath, consts.QuorumMissingChunksCountPath:
		*result.(*int) = 0
		return nil
	}
	for ordinal := range int(f.roll.totalCount) {
		switch path {
		case fmt.Sprintf("//sys/data_nodes/%s/orchid/sensors/yt/data_node/online", f.address(ordinal)):
			value, ok := f.online[ordinal]
			if !ok {
				return fmt.Errorf("node %d is not reachable", ordinal)
			}
			return yson.Unmarshal(fmt.Appendf(nil, `[{tags={}; value=%v}]`, value), result)
		case fmt.Sprintf("//sys/data_nodes/%s/@pending_restart", f.address(ordinal)):
			*result.(*bool) = len(f.pendingRestart[f.address(ordinal)]) > 0
			return nil
		}
	}
	f.t.Fatalf("unexpected YT request %q", path)
	return nil
}

func (f *dndRollingFixture) reconcile(t *testing.T) {
	t.Helper()
	_, err := dispatchComponentUpdate(t.Context(), f.cluster, f.node, &f.node.component, f, false)
	require.NoError(t, err)
}

// restart simulates the StatefulSet controller restarting the pod at the current partition
// with the new revision; the pod becomes Ready but the node is not online yet.
func (f *dndRollingFixture) restart(ordinal int) {
	f.roll.updatedReplicas++
	name := fmt.Sprintf("%s-%d", f.node.GetLabeller().GetServerStatefulSetName(), ordinal)
	f.pods = append(f.pods, makeOnDeletePod(name, podOpts{revision: testUpdateRevision, scheduled: true, ready: true}))
	f.online[ordinal] = 0
}

func (f *dndRollingFixture) podsUpdated() bool {
	return f.cluster.IsUpdateStatusConditionTrue(f.node.GetLabeller().GetPodsUpdatedCondition())
}

func (f *dndRollingFixture) requirePendingRestart(t *testing.T, ordinals ...int) {
	t.Helper()
	expected := map[string][]string{}
	for _, ordinal := range ordinals {
		expected[f.address(ordinal)] = []string{dndOperatorUser}
	}
	require.Equal(t, expected, f.pendingRestart)
}

func TestDataNodeRollingWaitsForEachUpdatedNode(t *testing.T) {
	f := newDndRollingFixture(t, nil)

	f.reconcile(t)
	require.EqualValues(t, 2, f.roll.partition, "first pod is released after the initial checks")
	f.requirePendingRestart(t, 2)

	for ordinal := 2; ordinal >= 0; ordinal-- {
		f.restart(ordinal)
		f.reconcile(t)
		require.EqualValues(t, ordinal, f.roll.partition, "pod %d is Ready but its node is not online", ordinal)
		require.False(t, f.podsUpdated())
		f.requirePendingRestart(t, ordinal)

		f.online[ordinal] = 1
		f.lostVitalChunks = 1
		f.reconcile(t)
		require.EqualValues(t, ordinal, f.roll.partition, "chunk counters are checked on every step")
		f.requirePendingRestart(t)

		f.lostVitalChunks = 0
		f.reconcile(t)
		require.EqualValues(t, max(ordinal-1, 0), f.roll.partition)
		if ordinal > 0 {
			f.requirePendingRestart(t, ordinal-1)
		} else {
			f.requirePendingRestart(t)
		}
	}
	require.True(t, f.podsUpdated(), "completion waits for the last updated node")
	require.Equal(t, []string{f.address(2), f.address(1), f.address(0)}, f.added)

	f.lostVitalChunks = 1
	requests := f.ytRequests
	f.reconcile(t)
	require.True(t, f.podsUpdated())
	require.Equal(t, requests, f.ytRequests, "no checks after the component is marked updated")
}

func TestDataNodeRollingRequiresPodAtUpdateRevision(t *testing.T) {
	f := newDndRollingFixture(t, ptr.To(true))
	f.reconcile(t)
	f.restart(2)
	f.online[2] = 1

	f.pods[0].Labels[appsv1.StatefulSetRevisionLabel] = testOldRevision
	f.reconcile(t)
	require.EqualValues(t, 2, f.roll.partition)

	f.pods[0].Labels[appsv1.StatefulSetRevisionLabel] = testUpdateRevision
	f.pods[0].Status.Conditions = nil
	f.reconcile(t)
	require.EqualValues(t, 2, f.roll.partition)

	f.pods[0] = makeOnDeletePod(f.pods[0].Name, podOpts{revision: testUpdateRevision, scheduled: true, ready: true})
	delete(f.online, 2)
	f.reconcile(t)
	require.EqualValues(t, 2, f.roll.partition, "sensor read errors block the rollout")
	f.requirePendingRestart(t, 2)

	f.online[2] = 1
	f.reconcile(t)
	require.EqualValues(t, 1, f.roll.partition)
	f.requirePendingRestart(t, 1)
}

func TestDataNodeRollingKeepsForeignPendingRestart(t *testing.T) {
	f := newDndRollingFixture(t, nil)
	f.pendingRestart[f.address(1)] = []string{dndAdminUser}

	for ordinal := 2; ordinal >= 0; ordinal-- {
		f.reconcile(t)
		f.restart(ordinal)
		f.online[ordinal] = 1
	}
	f.reconcile(t)
	require.True(t, f.podsUpdated())
	require.Equal(t, []string{f.address(2), f.address(0)}, f.added, "already pending restart node is not requested again")
	require.Equal(t, map[string][]string{f.address(1): {dndAdminUser}}, f.pendingRestart, "requests of other users are kept")
}

func TestDataNodeRollingWithoutPreChecks(t *testing.T) {
	f := newDndRollingFixture(t, ptr.To(false))
	f.lostVitalChunks = 1

	for ordinal := 2; ordinal >= 0; ordinal-- {
		f.reconcile(t)
		require.EqualValues(t, ordinal, f.roll.partition)
		f.restart(ordinal)
	}
	f.reconcile(t)
	require.True(t, f.podsUpdated())
	require.Zero(t, f.ytRequests, "RunPreChecks=false disables every check, counters and pending restart included")
}
