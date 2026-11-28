package apiproxy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/metrics"
)

type Ytsaurus struct {
	APIProxy

	ytsaurus *ytv1.Ytsaurus
}

func NewYtsaurus(
	ytsaurus *ytv1.Ytsaurus,
	client client.Client,
	recorder record.EventRecorder,
	scheme *runtime.Scheme,
) *Ytsaurus {
	return &Ytsaurus{
		APIProxy: NewAPIProxy(ytsaurus, client, recorder, scheme),
		ytsaurus: ytsaurus,
	}
}

func (c *Ytsaurus) GetResource() *ytv1.Ytsaurus {
	return c.ytsaurus
}

func (c *Ytsaurus) GetCommonSpec() *ytv1.CommonSpec {
	return &c.GetResource().Spec.CommonSpec
}

func (c *Ytsaurus) GetCommonPodSpec() *ytv1.PodSpec {
	return &c.GetResource().Spec.PodSpec
}

func (c *Ytsaurus) GetClusterFeatures() ytv1.ClusterFeatures {
	return ptr.Deref(c.GetCommonSpec().ClusterFeatures, ytv1.ClusterFeatures{})
}

func (c *Ytsaurus) GetClusterMaintenance() ytv1.ClusterMaintenance {
	return ptr.Deref(c.GetCommonSpec().ClusterMaintenance, ytv1.ClusterMaintenance{})
}

func (c *Ytsaurus) GetClusterState() ytv1.ClusterState {
	return c.ytsaurus.Status.State
}

func (c *Ytsaurus) SetClusterState(clusterState ytv1.ClusterState) bool {
	if c.ytsaurus.Status.State == clusterState {
		return false
	}
	c.ytsaurus.Status.State = clusterState
	readyToWork := metav1.ConditionFalse
	if c.IsReadyToWork() {
		readyToWork = metav1.ConditionTrue
	}
	c.SetStatusCondition(metav1.Condition{
		Type:    consts.ConditionReadyToWork,
		Status:  readyToWork,
		Reason:  string(clusterState),
		Message: fmt.Sprintf("Cluster state is %v", clusterState),
	})
	c.RecordNormal("ClusterState", fmt.Sprintf("Cluster state is %v", clusterState))
	return true
}

func (c *Ytsaurus) IsInitializing() bool {
	return c.GetClusterState() == ytv1.ClusterStateInitializing
}

func (c *Ytsaurus) IsReadyToWork() bool {
	switch c.GetClusterState() {
	case ytv1.ClusterStateRunning, ytv1.ClusterStateUpdateBlocked:
		return true
	}
	return false
}

func (c *Ytsaurus) IsReadyToUpdate() bool {
	switch c.GetClusterState() {
	case ytv1.ClusterStatePreparing, ytv1.ClusterStateRunning, ytv1.ClusterStateUpdateBlocked, ytv1.ClusterStateMaintenance:
		return true
	}
	return false
}

func (c *Ytsaurus) IsReadyForInitJobs() bool {
	switch c.GetClusterState() {
	case ytv1.ClusterStateInitializing,
		ytv1.ClusterStatePreparing,
		ytv1.ClusterStateRunning,
		ytv1.ClusterStateReconfiguration,
		ytv1.ClusterStateMaintenance,
		ytv1.ClusterStateUpdateBlocked:
		return true
	}
	return false
}

func (c *Ytsaurus) IsUpdating() bool {
	return c.GetClusterState() == ytv1.ClusterStateUpdating
}

func (c *Ytsaurus) GetUpdateState() ytv1.UpdateState {
	return c.ytsaurus.Status.UpdateStatus.State
}

func (c *Ytsaurus) SetUpdateState(updateState ytv1.UpdateState) {
	c.ytsaurus.Status.UpdateStatus.State = updateState
}

func (c *Ytsaurus) GetUpdatingComponents() []ytv1.Component {
	return c.ytsaurus.Status.UpdateStatus.UpdatingComponents
}

func (c *Ytsaurus) IsUpdatingComponent(componentType consts.ComponentType, componentName string) bool {
	for _, component := range c.GetUpdatingComponents() {
		if component.Type == componentType && component.Name == componentName {
			return true
		}
	}
	return false
}

func (c *Ytsaurus) GetGroupProgress(component ytv1.Component) *ytv1.ComponentUpdateProgress {
	groups := c.ytsaurus.Status.UpdateStatus.GroupProgress
	for i := range groups {
		if groups[i].Component == component {
			return &groups[i]
		}
	}
	return nil
}

// UsesGroupPostUpdates reports whether component groups can run their own
// post-update steps. Master updates and maintenance use the coordinated flow.
func (c *Ytsaurus) UsesGroupPostUpdates() bool {
	if len(c.ytsaurus.Status.UpdateStatus.GroupProgress) == 0 || c.GetClusterMaintenance().Shutdown != ytv1.ClusterShutdownNone {
		return false
	}
	return !c.updatingMasters()
}

func (c *Ytsaurus) updatingMasters() bool {
	for _, component := range c.GetUpdatingComponents() {
		if component.Type == consts.MasterType {
			return true
		}
	}
	return false
}

// GetComponentUpdateState selects the group's workload or post-update step
// while the cluster coordinates the rest of the batch.
func (c *Ytsaurus) GetComponentUpdateState(component ytv1.Component) ytv1.UpdateState {
	state := c.GetUpdateState()
	switch state {
	case ytv1.UpdateStateWaitingForPodsRemoval, ytv1.UpdateStateWaitingForPodsCreation:
		// Master recovery and master-cell maintenance use the shared pod phases.
		if c.GetClusterMaintenance().Shutdown == ytv1.ClusterShutdownExceptMasters || c.updatingMasters() {
			return state
		}
	case ytv1.UpdateStateWaitingForCypressPatch, ytv1.UpdateStateWaitingForTabletCellsRecovery, ytv1.UpdateStateWaitingForComponentPostUpdates:
		if !c.UsesGroupPostUpdates() {
			return state
		}
	default:
		return state
	}

	progress := c.GetGroupProgress(component)
	if progress == nil {
		return state
	}
	switch progress.Phase {
	case ytv1.ComponentUpdatePhasePending, ytv1.ComponentUpdatePhaseRemoving, ytv1.ComponentUpdatePhaseReplacing:
		return ytv1.UpdateStateWaitingForPodsRemoval
	case ytv1.ComponentUpdatePhaseCreating:
		return ytv1.UpdateStateWaitingForPodsCreation
	case ytv1.ComponentUpdatePhaseWorkloadStarted:
		if progress.PostUpdateState != ytv1.UpdateStateUndefined && c.GetClusterMaintenance().Shutdown == ytv1.ClusterShutdownNone {
			return progress.PostUpdateState
		}
		if state == ytv1.UpdateStateWaitingForPodsRemoval {
			return ytv1.UpdateStateWaitingForPodsCreation
		}
	}
	return state
}

func (c *Ytsaurus) IsUpdateStatusConditionTrue(condition string) bool {
	return meta.IsStatusConditionTrue(c.ytsaurus.Status.UpdateStatus.Conditions, condition)
}

func (c *Ytsaurus) IsUpdateStatusConditionFalse(condition string) bool {
	return meta.IsStatusConditionFalse(c.ytsaurus.Status.UpdateStatus.Conditions, condition)
}

func (c *Ytsaurus) GetUpdateStatusCondition(condition string) *metav1.Condition {
	return meta.FindStatusCondition(c.ytsaurus.Status.UpdateStatus.Conditions, condition)
}

func (c *Ytsaurus) SetUpdateStatusCondition(ctx context.Context, condition metav1.Condition) {
	logger := log.FromContext(ctx)
	logger.Info("Setting update status condition", "condition", condition)
	meta.SetStatusCondition(&c.ytsaurus.Status.UpdateStatus.Conditions, condition)
	sortConditions(c.ytsaurus.Status.UpdateStatus.Conditions)
}

func (c *Ytsaurus) SetUpdatingComponents(canUpdate []ytv1.Component) {
	c.ytsaurus.Status.UpdateStatus.UpdatingComponents = canUpdate
}

// ShouldRunGroupPreChecks uses the admitted group's policy even if the plan changes.
func (c *Ytsaurus) ShouldRunGroupPreChecks(component ytv1.Component, fullName string) bool {
	if progress := c.GetGroupProgress(component); progress != nil {
		if progress.Strategy != nil {
			if !ptr.Deref(progress.Strategy.RunPreChecks, true) {
				return false
			}
			// Each partition drains a different pod. Passing a previous partition's
			// precheck says nothing about the next pod that will be replaced.
			if progress.Phase == ytv1.ComponentUpdatePhaseReplacing && progress.Strategy.RollingUpdate != nil {
				return true
			}
		}
		return !c.IsUpdateStatusConditionTrue(fullName + consts.ConditionReady)
	}
	return c.ShouldRunPreChecks(component.Type, fullName)
}

// ShouldRunPreChecks is status-based and can flip to false after successful execution.
func (c *Ytsaurus) ShouldRunPreChecks(componentType consts.ComponentType, componentName string) bool {
	// is RunPreChecks enabled for this component at all?
	if !c.shouldEnablePreChecksFromSpec(componentType, componentName) {
		return false
	}

	// have we already completed pre-checks for this component?
	cond := meta.FindStatusCondition(
		c.ytsaurus.Status.UpdateStatus.Conditions,
		fmt.Sprintf("%sReady", componentName),
	)
	if cond != nil && cond.Status == metav1.ConditionTrue {
		// interpret as "already completed"
		return false
	}
	return true
}

func (c *Ytsaurus) shouldEnablePreChecksFromSpec(componentType consts.ComponentType, componentName string) bool {
	for _, selector := range c.ytsaurus.Spec.UpdatePlan {
		if selector.Component.Type == componentType &&
			(selector.Component.Name == "" || selector.Component.Name == componentName) {
			if selector.Strategy != nil {
				return ptr.Deref(selector.Strategy.RunPreChecks, true)
			}
		}
	}
	return true
}

func (c *Ytsaurus) SetBlockedComponents(components []ytv1.Component) bool {
	summary := BuildComponentsSummary(components)
	if c.ytsaurus.Status.UpdateStatus.BlockedComponentsSummary == summary {
		return false
	}
	c.ytsaurus.Status.UpdateStatus.BlockedComponentsSummary = summary
	return true
}

func (c *Ytsaurus) ClearUpdateStatus() {
	c.ytsaurus.Status.UpdateStatus = ytv1.UpdateStatus{
		State:                    ytv1.UpdateStateUndefined,
		BlockedComponentsSummary: c.ytsaurus.Status.UpdateStatus.BlockedComponentsSummary,
		MasterCellsMaintenance:   c.ytsaurus.Status.UpdateStatus.MasterCellsMaintenance,
	}
}

func (c *Ytsaurus) LogUpdate(ctx context.Context, message string) {
	logger := log.FromContext(ctx)
	c.RecordNormal("Update", message)
	logger.Info(fmt.Sprintf("Ytsaurus update: %s", message))
}

func (c *Ytsaurus) SaveClusterState(ctx context.Context, clusterState ytv1.ClusterState) error {
	logger := log.FromContext(ctx)
	c.SetClusterState(clusterState)
	if err := c.UpdateStatus(ctx); err != nil {
		logger.Error(err, "unable to update Ytsaurus cluster status")
		return err
	}

	return nil
}

func (c *Ytsaurus) SaveUpdateState(ctx context.Context, updateState ytv1.UpdateState) error {
	logger := log.FromContext(ctx)
	c.SetUpdateState(updateState)
	if err := c.UpdateStatus(ctx); err != nil {
		logger.Error(err, "unable to update Ytsaurus update state")
		return err
	}
	return nil
}

func (c *Ytsaurus) GetUpdateStateCompleteCondition(updateState ytv1.UpdateState) string {
	return string(updateState) + consts.ConditionUpdateStateComplete
}

func BuildComponentsSummary(components []ytv1.Component) string {
	var names []string
	for _, component := range components {
		names = append(names, shortLabeller(component).GetComponentShortName())
	}
	return formatComponentNames(names)
}

func shortLabeller(component ytv1.Component) *labeller.Labeller {
	return (&labeller.Labeller{UseShortNames: true}).ForComponent(component.Type, component.Name)
}

func formatComponentNames(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return "{" + strings.Join(names, " ") + "}"
}

func (c *Ytsaurus) UpdateStatus(ctx context.Context) error {
	c.refreshUpdatingComponentsSummary()
	return c.APIProxy.UpdateStatus(ctx)
}

// Show outstanding workloads and post-update steps while retaining the full
// admitted batch for reconciliation.
func (c *Ytsaurus) refreshUpdatingComponentsSummary() {
	var names []string
	for _, component := range c.GetUpdatingComponents() {
		l := shortLabeller(component)
		name := l.GetComponentShortName()
		var waitingSince *metav1.Time
		waiting := c.GetUpdateStatusCondition(l.GetWaitingOnDeleteUpdateCondition())
		if waiting != nil && waiting.Status == metav1.ConditionTrue && c.IsUpdating() &&
			c.GetComponentUpdateState(component) == ytv1.UpdateStateWaitingForPodsRemoval &&
			!c.IsUpdateStatusConditionTrue(l.GetPodsUpdatedCondition()) {
			waitingSince = &waiting.LastTransitionTime
		}
		metrics.ObserveOnDeleteWait(c.ytsaurus.Name, c.ytsaurus.Namespace, name, waitingSince)

		if group := c.GetGroupProgress(component); group != nil && group.Phase == ytv1.ComponentUpdatePhaseWorkloadStarted {
			if group.PostUpdateState == ytv1.UpdateStateUndefined {
				continue
			}
			name = fmt.Sprintf("%s (%s)", name, group.PostUpdateState)
		} else if waitingSince != nil {
			name = fmt.Sprintf("%s (waiting %s)", name, time.Since(waitingSince.Time).Truncate(time.Second))
		}
		names = append(names, name)
	}
	c.ytsaurus.Status.UpdateStatus.UpdatingComponentsSummary = formatComponentNames(names)
}

func (c *Ytsaurus) GetImageHeater(target string) *ytv1.ComponentUpdateSelector {
	planned := false
	for _, selector := range c.ytsaurus.Spec.UpdatePlan {
		if selector.Component.Type == ytv1.ImageHeaterType {
			planned = true
			if name := selector.Component.Name; name == "" || target == "" || name == target {
				return ptr.To(selector)
			}
		}
	}
	if !planned && c.GetClusterFeatures().EnableImageHeater {
		return ptr.To(ytv1.ComponentUpdateSelector{})
	}
	return nil
}
