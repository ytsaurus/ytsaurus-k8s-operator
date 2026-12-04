package apiproxy

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
)

// A bulk group can recreate during the global removal phase. Batches with masters
// and the coordinated master-cell maintenance flow follow the cluster phases.
func TestComponentUpdateState(t *testing.T) {
	proxy := ytv1.Component{Type: ytv1.HttpProxyType}
	master := ytv1.Component{Type: ytv1.MasterType}
	resource := &ytv1.Ytsaurus{}
	update := &resource.Status.UpdateStatus
	update.State = ytv1.UpdateStateWaitingForPodsRemoval
	update.UpdatingComponents = []ytv1.Component{proxy}
	update.GroupProgress = []ytv1.ComponentUpdateProgress{{Component: proxy, Phase: ytv1.ComponentUpdatePhaseCreating}}
	owner := NewYtsaurus(resource, nil, nil, nil)

	require.Equal(t, ytv1.UpdateStateWaitingForPodsCreation, owner.GetComponentUpdateState(proxy))
	resource.Spec.ClusterMaintenance = &ytv1.ClusterMaintenance{Shutdown: ytv1.ClusterShutdownExceptMasters}
	require.Equal(t, ytv1.UpdateStateWaitingForPodsRemoval, owner.GetComponentUpdateState(proxy))

	resource.Spec.ClusterMaintenance = nil
	update.UpdatingComponents = append(update.UpdatingComponents, master)
	update.GroupProgress = append(update.GroupProgress, ytv1.ComponentUpdateProgress{Component: master, Phase: ytv1.ComponentUpdatePhaseCreating})
	require.Equal(t, ytv1.UpdateStateWaitingForPodsRemoval, owner.GetComponentUpdateState(proxy))
	require.Equal(t, ytv1.UpdateStateWaitingForPodsRemoval, owner.GetComponentUpdateState(master))
	update.State = ytv1.UpdateStateWaitingForMasterReady
	require.Equal(t, ytv1.UpdateStateWaitingForMasterReady, owner.GetComponentUpdateState(master))
	update.State = ytv1.UpdateStateWaitingForPodsCreation
	require.Equal(t, ytv1.UpdateStateWaitingForPodsCreation, owner.GetComponentUpdateState(proxy))
}

// A persisted hook remains owned by its group as the global flow advances.
// A changed workload must still be able to return to creation or replacement.
func TestComponentPostUpdateState(t *testing.T) {
	qt := ytv1.Component{Type: ytv1.QueryTrackerType}
	resource := &ytv1.Ytsaurus{}
	update := &resource.Status.UpdateStatus
	update.UpdatingComponents = []ytv1.Component{qt}
	owner := NewYtsaurus(resource, nil, nil, nil)
	require.False(t, owner.UsesGroupPostUpdates())
	update.GroupProgress = []ytv1.ComponentUpdateProgress{{Component: qt}}
	group := &update.GroupProgress[0]
	require.True(t, owner.UsesGroupPostUpdates())

	for _, global := range []ytv1.UpdateState{
		ytv1.UpdateStateWaitingForPodsRemoval, ytv1.UpdateStateWaitingForPodsCreation,
		ytv1.UpdateStateWaitingForCypressPatch, ytv1.UpdateStateWaitingForTabletCellsRecovery, ytv1.UpdateStateWaitingForComponentPostUpdates,
	} {
		update.State = global
		group.Phase = ytv1.ComponentUpdatePhaseWorkloadStarted
		group.PostUpdateState = ytv1.UpdateStateWaitingForQTStateUpdate
		require.Equal(t, group.PostUpdateState, owner.GetComponentUpdateState(qt), global)
		group.PostUpdateState = ytv1.UpdateStateUndefined
		want := global
		if global == ytv1.UpdateStateWaitingForPodsRemoval {
			want = ytv1.UpdateStateWaitingForPodsCreation
		}
		require.Equal(t, want, owner.GetComponentUpdateState(qt))
		group.Phase = ytv1.ComponentUpdatePhaseCreating
		require.Equal(t, ytv1.UpdateStateWaitingForPodsCreation, owner.GetComponentUpdateState(qt))
		group.Phase = ytv1.ComponentUpdatePhaseReplacing
		require.Equal(t, ytv1.UpdateStateWaitingForPodsRemoval, owner.GetComponentUpdateState(qt))
	}
	group.Phase = ytv1.ComponentUpdatePhaseWorkloadStarted
	group.PostUpdateState = ytv1.UpdateStateWaitingForQTStateUpdate
	for _, shutdown := range []ytv1.ClusterShutdown{ytv1.ClusterShutdownCompute, ytv1.ClusterShutdownExceptMasters} {
		resource.Spec.ClusterMaintenance = &ytv1.ClusterMaintenance{Shutdown: shutdown}
		require.False(t, owner.UsesGroupPostUpdates())
		require.Equal(t, update.State, owner.GetComponentUpdateState(qt))
	}
	resource.Spec.ClusterMaintenance = nil
	update.UpdatingComponents = append(update.UpdatingComponents, ytv1.Component{Type: ytv1.MasterType})
	require.False(t, owner.UsesGroupPostUpdates())
	require.Equal(t, update.State, owner.GetComponentUpdateState(qt))
}

func TestGroupPreChecksUseAdmittedPolicy(t *testing.T) {
	group := ytv1.Component{Type: ytv1.HttpProxyType, Name: "internal"}
	resource := &ytv1.Ytsaurus{}
	resource.Status.UpdateStatus.GroupProgress = []ytv1.ComponentUpdateProgress{{
		Component: group,
		Strategy:  &ytv1.ComponentUpdateStrategy{RunPreChecks: ptr.To(false)},
	}}
	owner := NewYtsaurus(resource, nil, nil, nil)
	name := group.String()
	require.False(t, owner.ShouldRunGroupPreChecks(group, name))

	resource.Status.UpdateStatus.GroupProgress[0].Strategy.RunPreChecks = ptr.To(true)
	resource.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{
		Component: ytv1.Component{Type: group.Type},
		Strategy:  &ytv1.ComponentUpdateStrategy{RunPreChecks: ptr.To(false)},
	}}
	require.True(t, owner.ShouldRunGroupPreChecks(group, name))
	resource.Status.UpdateStatus.Conditions = []metav1.Condition{{Type: name + "Ready", Status: metav1.ConditionTrue}}
	require.False(t, owner.ShouldRunGroupPreChecks(group, name))
}

func TestPreChecksBeforeNextReplacement(t *testing.T) {
	exec := ytv1.Component{Type: ytv1.ExecNodeType}
	resource := &ytv1.Ytsaurus{}
	update := &resource.Status.UpdateStatus
	update.Conditions = []metav1.Condition{{Type: exec.String() + "Ready", Status: metav1.ConditionTrue}}
	update.GroupProgress = []ytv1.ComponentUpdateProgress{{
		Component: exec, Phase: ytv1.ComponentUpdatePhaseReplacing,
		Strategy: &ytv1.ComponentUpdateStrategy{RollingUpdate: &ytv1.ComponentRollingUpdateMode{}},
	}}
	owner := NewYtsaurus(resource, nil, nil, nil)
	progress := owner.GetGroupProgress(exec)
	require.True(t, owner.ShouldRunGroupPreChecks(exec, exec.String()), "the next partition needs its own drain check")
	progress.Strategy.RunPreChecks = ptr.To(false)
	require.False(t, owner.ShouldRunGroupPreChecks(exec, exec.String()))
	progress.Strategy = &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}}
	require.False(t, owner.ShouldRunGroupPreChecks(exec, exec.String()))
	progress.Strategy = &ytv1.ComponentUpdateStrategy{}
	progress.Phase = ytv1.ComponentUpdatePhaseRemoving
	require.False(t, owner.ShouldRunGroupPreChecks(exec, exec.String()))
}

// The kubectl column should show the remaining workload, even while all groups
// stay in the batch for later cluster-wide steps.
func TestUpdatingComponentsSummaryHeldScheduler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scheduler := ytv1.Component{Type: ytv1.SchedulerType}
		proxy := ytv1.Component{Type: ytv1.HttpProxyType}
		queue := ytv1.Component{Type: ytv1.QueueAgentType}
		resource := &ytv1.Ytsaurus{}
		resource.Status.State = ytv1.ClusterStateUpdating
		update := &resource.Status.UpdateStatus
		update.State = ytv1.UpdateStateWaitingForPodsRemoval
		update.UpdatingComponents = []ytv1.Component{proxy, scheduler, queue}
		update.GroupProgress = []ytv1.ComponentUpdateProgress{
			{Component: proxy, Phase: ytv1.ComponentUpdatePhaseWorkloadStarted},
			{Component: scheduler, Phase: ytv1.ComponentUpdatePhaseReplacing,
				Strategy: &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}}},
			{Component: queue, Phase: ytv1.ComponentUpdatePhaseWorkloadStarted},
		}
		update.Conditions = []metav1.Condition{{
			Type: "SchedulerWaitingOnDeleteUpdate", Status: metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-131 * time.Second)),
		}}
		owner := NewYtsaurus(resource, nil, nil, nil)
		owner.refreshUpdatingComponentsSummary()
		require.Equal(t, "{sch (waiting 2m11s)}", update.UpdatingComponentsSummary)

		owner.GetGroupProgress(queue).PostUpdateState = ytv1.UpdateStateWaitingForQAStateUpdate
		owner.refreshUpdatingComponentsSummary()
		require.Equal(t, "{sch (waiting 2m11s) qa (WaitingForQAStateUpdate)}", update.UpdatingComponentsSummary)
		owner.GetGroupProgress(queue).PostUpdateState = ytv1.UpdateStateUndefined

		update.Conditions = append(update.Conditions, metav1.Condition{Type: "SchedulerPodsUpdated", Status: metav1.ConditionTrue})
		owner.refreshUpdatingComponentsSummary()
		require.Equal(t, "{sch}", update.UpdatingComponentsSummary)
		owner.GetGroupProgress(scheduler).Phase = ytv1.ComponentUpdatePhaseWorkloadStarted
		owner.refreshUpdatingComponentsSummary()
		require.Empty(t, update.UpdatingComponentsSummary)
		require.Equal(t, []ytv1.Component{proxy, scheduler, queue}, owner.GetUpdatingComponents())
	})
}

func TestUpdatingComponentsSummaryNamedOnDeleteWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resource := &ytv1.Ytsaurus{}
		resource.Status.State = ytv1.ClusterStateUpdating
		update := &resource.Status.UpdateStatus
		update.State = ytv1.UpdateStateWaitingForPodsRemoval
		onDelete := &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}}
		for _, group := range []string{"east", "west"} {
			proxy := ytv1.Component{Type: ytv1.HttpProxyType, Name: group}
			update.UpdatingComponents = append(update.UpdatingComponents, proxy)
			update.GroupProgress = append(update.GroupProgress, ytv1.ComponentUpdateProgress{
				Component: proxy, Phase: ytv1.ComponentUpdatePhaseReplacing, Strategy: onDelete,
			})
		}
		update.Conditions = []metav1.Condition{
			{Type: "HttpProxy-eastWaitingOnDeleteUpdate", Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute))},
			{Type: "HttpProxy-westWaitingOnDeleteUpdate", Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(time.Now().Add(-5 * time.Second))},
		}
		owner := NewYtsaurus(resource, nil, nil, nil)
		owner.refreshUpdatingComponentsSummary()
		require.Equal(t, "{hp-east (waiting 1m0s) hp-west (waiting 5s)}", update.UpdatingComponentsSummary)

		for i := range update.GroupProgress {
			update.GroupProgress[i].Phase = ytv1.ComponentUpdatePhaseWorkloadStarted
		}
		update.State = ytv1.UpdateStateWaitingForOpArchiveUpdate
		owner.refreshUpdatingComponentsSummary()
		require.Empty(t, update.UpdatingComponentsSummary)
	})
}
