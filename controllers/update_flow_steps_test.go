package controllers

import (
	"github.com/google/go-cmp/cmp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

var _ = Describe("BuildFlowTree", func() {
	type testCase struct {
		name                      string
		updatingComponents        []ytv1.Component
		expectedStates            []ytv1.UpdateState
		unhappyPath               bool
		removeTabletCellsOnUpdate bool
		masterHotUpdate           bool
	}

	Describe("updates with admitted component groups", func() {
		qt := ytv1.Component{Type: consts.QueryTrackerType}
		qa := ytv1.Component{Type: consts.QueueAgentType}
		serial := []ytv1.UpdateState{
			ytv1.UpdateStateWaitingForOpArchiveUpdate, ytv1.UpdateStateWaitingForQTStateUpdatingPrepare,
			ytv1.UpdateStateWaitingForQTStateUpdate, ytv1.UpdateStateWaitingForYqlaUpdate,
			ytv1.UpdateStateWaitingForQAStateUpdatingPrepare, ytv1.UpdateStateWaitingForQAStateUpdate,
		}
		var cm *ComponentManager
		var update *ytv1.UpdateStatus
		BeforeEach(func(ctx SpecContext) {
			resource := testutil.BuildMinimalYtsaurus("test", "test")
			builder := testutil.YtsaurusBuilder{Ytsaurus: &resource}
			builder.WithTabletNodes()
			builder.WithScheduler()
			builder.WithQueryTracker()
			builder.WithQueueAgent()
			builder.WithYqlAgent()
			update = &resource.Status.UpdateStatus
			update.UpdatingComponents = []ytv1.Component{qt, qa, {Type: consts.TabletNodeType}, {Type: consts.SchedulerType}, {Type: consts.YqlAgentType}}
			for _, group := range update.UpdatingComponents {
				update.GroupProgress = append(update.GroupProgress, ytv1.ComponentUpdateProgress{Component: group, Phase: ytv1.ComponentUpdatePhaseWorkloadStarted})
			}
			var err error
			cm, err = NewComponentManager(ctx, apiproxy.NewYtsaurus(&resource, nil, nil, nil), "cluster.local")
			Expect(err).NotTo(HaveOccurred())
			cm.status = ComponentManagerStatus{nowUpdating: update.UpdatingComponents, removeTabletCellsOnUpdate: true}
		})
		It("joins ordinary workloads and their outstanding steps after shared tablet recovery", func(ctx SpecContext) {
			tree := buildFlowTree(cm)
			for _, step := range serial {
				Expect(tree.index).NotTo(HaveKey(step))
			}
			join := tree.index[ytv1.UpdateStateWaitingForComponentPostUpdates]
			Expect(join).NotTo(BeNil())
			Expect(tree.index[ytv1.UpdateStateWaitingForTabletCellsRecovery].next(stepResultMarkHappy)).To(BeIdenticalTo(join))
			Expect(join.next(stepResultMarkHappy).updateState).To(Equal(ytv1.UpdateStateWaitingForTimbertruckPrepared))
			progress := cm.ytsaurus.GetGroupProgress(qt)
			progress.PostUpdateState = ytv1.UpdateStateWaitingForQTStateUpdate
			Expect(join.checkCondition(ctx, cm.ytsaurus, cm)).To(Equal(stepResultMarkUnsatisfied))
			progress.PostUpdateState = ytv1.UpdateStateUndefined
			progress.Phase = ytv1.ComponentUpdatePhaseCreating
			Expect(join.checkCondition(ctx, cm.ytsaurus, cm)).To(Equal(stepResultMarkUnsatisfied))
			progress.Phase = ytv1.ComponentUpdatePhaseWorkloadStarted
			Expect(join.checkCondition(ctx, cm.ytsaurus, cm)).To(Equal(stepResultMarkHappy))
		})
		It("drops a removed QueryTracker from the join while the QueueAgent finishes", func(ctx SpecContext) {
			update.State = ytv1.UpdateStateWaitingForComponentPostUpdates
			cm.ytsaurus.GetGroupProgress(qt).PostUpdateState = ytv1.UpdateStateWaitingForQTStateUpdate
			queue := cm.ytsaurus.GetGroupProgress(qa)
			queue.PostUpdateState = ytv1.UpdateStateWaitingForQAStateUpdate
			cm.ytsaurus.GetResource().Spec.QueryTrackers = nil
			next, err := NewComponentManager(ctx, cm.ytsaurus, "cluster.local")
			Expect(err).NotTo(HaveOccurred())
			next.status = cm.status
			join := buildFlowTree(next).index[update.State]
			Expect(join.checkCondition(ctx, next.ytsaurus, next)).To(Equal(stepResultMarkUnsatisfied))
			queue.PostUpdateState = ytv1.UpdateStateUndefined
			Expect(join.checkCondition(ctx, next.ytsaurus, next)).To(Equal(stepResultMarkHappy))
		})
		It("resumes a serial migration already persisted by an earlier operator", func() {
			update.State = ytv1.UpdateStateWaitingForQTStateUpdate
			tree := buildFlowTree(cm)
			Expect(tree.index).NotTo(HaveKey(ytv1.UpdateStateWaitingForComponentPostUpdates))
			Expect(tree.index[update.State]).NotTo(BeNil())
			Expect(tree.index[update.State].next(stepResultMarkHappy).updateState).To(Equal(ytv1.UpdateStateWaitingForYqlaUpdate))
		})
		It("keeps the ordered post-update steps for a coordinated master update", func() {
			master := ytv1.Component{Type: consts.MasterType}
			update.UpdatingComponents = append(update.UpdatingComponents, master)
			update.GroupProgress = append(update.GroupProgress, ytv1.ComponentUpdateProgress{Component: master})
			cm.status.nowUpdating = update.UpdatingComponents
			tree := buildFlowTree(cm)
			Expect(tree.index).NotTo(HaveKey(ytv1.UpdateStateWaitingForComponentPostUpdates))
			current := tree.index[ytv1.UpdateStateWaitingForTabletCellsRecovery]
			for _, state := range serial {
				current = current.next(stepResultMarkHappy)
				Expect(current.updateState).To(Equal(state))
			}
			Expect(current.next(stepResultMarkHappy).updateState).To(Equal(ytv1.UpdateStateWaitingForSafeModeDisabled))
		})
	})

	DescribeTable("should build correct flow tree",
		func(tc testCase) {
			componentManager := ComponentManager{
				ytsaurus: apiproxy.NewYtsaurus(&ytv1.Ytsaurus{}, nil, nil, nil),
				status: ComponentManagerStatus{
					nowUpdating:               tc.updatingComponents,
					removeTabletCellsOnUpdate: tc.removeTabletCellsOnUpdate,
					masterHotUpdate:           tc.masterHotUpdate,
				},
			}
			tree := buildFlowTree(&componentManager)

			// Collect all states from the tree
			var states []ytv1.UpdateState
			currentStep := tree.head
			for currentStep != nil {
				states = append(states, currentStep.updateState)
				if tc.unhappyPath && currentStep.updateState == ytv1.UpdateStatePossibilityCheck {
					currentStep = currentStep.nextSteps[stepResultMarkUnhappy]
				} else {
					currentStep = currentStep.nextSteps[stepResultMarkHappy]
				}
			}

			Expect(cmp.Diff(tc.expectedStates, states)).To(BeEmpty(), "Flow states mismatch")
		},
		Entry("empty updating components", testCase{
			name:               "empty updating components",
			updatingComponents: []ytv1.Component{},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("master update", testCase{
			name: "master update",
			updatingComponents: []ytv1.Component{
				{Type: consts.MasterType},
			},
			masterHotUpdate: false,
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStatePossibilityCheck,
				ytv1.UpdateStateWaitingForSafeModeEnabled,
				ytv1.UpdateStateWaitingForImaginaryChunksAbsence,
				ytv1.UpdateStateWaitingForSnapshots,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForMasterReady,
				ytv1.UpdateStateWaitingForMasterExitReadOnly,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForSidecarsInitialize,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForSafeModeDisabled,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("tablet update", testCase{
			name: "tablet update",
			updatingComponents: []ytv1.Component{
				{Type: consts.TabletNodeType},
			},
			removeTabletCellsOnUpdate: true,
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStatePossibilityCheck,
				ytv1.UpdateStateWaitingForTabletCellsSaving,
				ytv1.UpdateStateWaitingForTabletCellsRemovingStart,
				ytv1.UpdateStateWaitingForTabletCellsRemoved,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTabletCellsRecovery,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("tablet update with onDelete strategy", testCase{
			updatingComponents:        []ytv1.Component{{Type: consts.TabletNodeType}},
			removeTabletCellsOnUpdate: false,
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStatePossibilityCheck,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("scheduler update", testCase{
			name: "scheduler update",
			updatingComponents: []ytv1.Component{
				{Type: consts.SchedulerType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForOpArchiveUpdate,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("query tracker update", testCase{
			name: "query tracker update",
			updatingComponents: []ytv1.Component{
				{Type: consts.QueryTrackerType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForQTStateUpdatingPrepare,
				ytv1.UpdateStateWaitingForQTStateUpdate,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("yql agent update", testCase{
			name: "yql agent update",
			updatingComponents: []ytv1.Component{
				{Type: consts.YqlAgentType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForYqlaUpdate,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("queue agent update", testCase{
			name: "queue agent update",
			updatingComponents: []ytv1.Component{
				{Type: consts.QueueAgentType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForQAStateUpdatingPrepare,
				ytv1.UpdateStateWaitingForQAStateUpdate,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("random stateless component update", testCase{
			name: "random stateless component update",
			updatingComponents: []ytv1.Component{
				{Type: consts.DiscoveryType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("master update with onDelete strategy", testCase{
			updatingComponents: []ytv1.Component{
				{Type: consts.MasterType},
			},
			masterHotUpdate: true,
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStatePossibilityCheck,
				ytv1.UpdateStateWaitingForImaginaryChunksAbsence,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForMasterReady,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForSidecarsInitialize,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("combined master and tablet update", testCase{
			name: "combined master and tablet update",
			updatingComponents: []ytv1.Component{
				{Type: consts.MasterType},
				{Type: consts.TabletNodeType},
			},
			removeTabletCellsOnUpdate: true,
			masterHotUpdate:           false,
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStatePossibilityCheck,
				ytv1.UpdateStateWaitingForSafeModeEnabled,
				ytv1.UpdateStateWaitingForTabletCellsSaving,
				ytv1.UpdateStateWaitingForTabletCellsRemovingStart,
				ytv1.UpdateStateWaitingForTabletCellsRemoved,
				ytv1.UpdateStateWaitingForImaginaryChunksAbsence,
				ytv1.UpdateStateWaitingForSnapshots,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForMasterReady,
				ytv1.UpdateStateWaitingForMasterExitReadOnly,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForSidecarsInitialize,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTabletCellsRecovery,
				ytv1.UpdateStateWaitingForSafeModeDisabled,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
		Entry("stateless update without image heater", testCase{
			name: "stateless update without image heater",
			updatingComponents: []ytv1.Component{
				{Type: consts.DiscoveryType},
			},
			expectedStates: []ytv1.UpdateState{
				ytv1.UpdateStateNone,
				ytv1.UpdateStateWaitingForPodsRemoval,
				ytv1.UpdateStateWaitingForPodsCreation,
				ytv1.UpdateStateWaitingForCypressPatch,
				ytv1.UpdateStateWaitingForTimbertruckPrepared,
			},
		}),
	)
})

var _ = Describe("HasNonOnDeleteGroup", func() {
	onDelete := &ytv1.ComponentUpdateStrategy{OnDelete: &ytv1.ComponentOnDeleteUpdateMode{}}
	hot := ytv1.ComponentUpdateProgress{Component: ytv1.Component{Type: consts.TabletNodeType, Name: "hot"}, Strategy: onDelete}
	bulk := ytv1.ComponentUpdateProgress{Component: ytv1.Component{Type: consts.TabletNodeType, Name: "bulk"}, Strategy: &ytv1.ComponentUpdateStrategy{}}
	legacy := ytv1.ComponentUpdateProgress{Component: ytv1.Component{Type: consts.TabletNodeType}}
	master := ytv1.ComponentUpdateProgress{Component: ytv1.Component{Type: consts.MasterType}}

	DescribeTable("derives coordinated safety steps from the admitted groups of the requested type",
		func(groups []ytv1.ComponentUpdateProgress, typ consts.ComponentType, expected bool) {
			Expect(hasNonOnDeleteGroup(groups, typ)).To(Equal(expected))
		},
		Entry("no admitted groups", []ytv1.ComponentUpdateProgress{}, consts.TabletNodeType, false),
		Entry("omitted strategy uses bulk", []ytv1.ComponentUpdateProgress{legacy}, consts.TabletNodeType, true),
		Entry("OnDelete tablets with a bulk master", []ytv1.ComponentUpdateProgress{hot, master}, consts.TabletNodeType, false),
		Entry("mixed tablet strategies", []ytv1.ComponentUpdateProgress{hot, bulk}, consts.TabletNodeType, true),
		Entry("bulk master with OnDelete tablets", []ytv1.ComponentUpdateProgress{hot, master}, consts.MasterType, true),
	)
})

var _ = Describe("HasComponent", func() {
	type testCase struct {
		name               string
		updatingComponents []ytv1.Component
		componentType      consts.ComponentType
		expected           bool
	}

	DescribeTable("should correctly check component presence",
		func(tc testCase) {
			result := hasComponent(tc.updatingComponents, tc.componentType)
			Expect(result).To(Equal(tc.expected))
		},
		Entry("nil updating components", testCase{
			name:               "nil updating components",
			updatingComponents: nil,
			componentType:      consts.MasterType,
			expected:           false,
		}),
		Entry("empty updating components", testCase{
			name:               "empty updating components",
			updatingComponents: []ytv1.Component{},
			componentType:      consts.MasterType,
			expected:           false,
		}),
		Entry("component present in updating components", testCase{
			name: "component present in updating components",
			updatingComponents: []ytv1.Component{
				{Type: consts.MasterType},
			},
			componentType: consts.MasterType,
			expected:      true,
		}),
		Entry("component not present in updating components", testCase{
			name: "component not present in updating components",
			updatingComponents: []ytv1.Component{
				{Type: consts.TabletNodeType},
			},
			componentType: consts.MasterType,
			expected:      false,
		}),
	)
})
