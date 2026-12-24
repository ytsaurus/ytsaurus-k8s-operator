package controllers

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

func completeAllJobs(ctx context.Context, c client.Client, namespace string) {
	GinkgoHelper()
	var jobs batchv1.JobList
	Expect(c.List(ctx, &jobs, client.InNamespace(namespace))).To(Succeed())
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Status.Succeeded > 0 {
			continue
		}
		job.Status.Succeeded = 1
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		})
		Expect(c.Status().Update(ctx, job)).To(Succeed())
	}
}

var _ = Describe("YtsaurusReconciler update blocked", func() {
	const (
		namespace     = "test-update-blocked"
		ytsaurusName  = "test-ytsaurus"
		overridesName = "test-overrides"
		clusterDomain = "cluster.local"
	)

	var (
		ctx        context.Context
		k8sClient  client.Client
		recorder   *record.FakeRecorder
		reconciler *YtsaurusReconciler
		req        reconcile.Request
	)

	drainEvents := func() []string {
		var events []string
		for {
			select {
			case e := <-recorder.Events:
				events = append(events, e)
			default:
				return events
			}
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(ytv1.AddToScheme(scheme)).To(Succeed())

		overrides := corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      overridesName,
			},
			Data: map[string]string{},
		}

		ytsaurus := testutil.BuildMinimalYtsaurus(namespace, ytsaurusName)
		ytsaurus.Generation = 1
		ytsaurus.Spec.EphemeralCluster = true
		ytsaurus.Spec.ConfigOverrides = &corev1.LocalObjectReference{Name: overridesName}
		ytsaurus.Spec.PrimaryMasters.MinReadyInstanceCount = ptr.To(int32(0))
		ytsaurus.Spec.Discovery.MinReadyInstanceCount = ptr.To(int32(0))
		ytsaurus.Spec.HTTPProxies[0].MinReadyInstanceCount = ptr.To(int32(0))
		ytsaurus.Spec.DataNodes[0].MinReadyInstanceCount = ptr.To(int32(0))
		// NOTE: UI has no MinReadyInstanceCount and fake client does not create pods.
		ytsaurus.Spec.UIImage = "test-ui-image"
		ytsaurus.Spec.UI = &ytv1.UISpec{InstanceCount: 0}

		k8sClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&ytv1.Ytsaurus{}, &batchv1.Job{}).
			WithObjects(&overrides, &ytsaurus).
			Build()

		recorder = record.NewFakeRecorder(1000)
		reconciler = &YtsaurusReconciler{
			BaseReconciler: BaseReconciler{
				Client:        k8sClient,
				Scheme:        scheme,
				Recorder:      recorder,
				ClusterDomain: clusterDomain,
			},
		}
		req = reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: namespace,
				Name:      ytsaurusName,
			},
		}

		// Drive cluster to Running.
		var reachedRunning bool
		for range 50 {
			completeAllJobs(ctx, k8sClient, namespace)
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			if res == (ctrl.Result{}) {
				reachedRunning = true
				break
			}
		}
		Expect(reachedRunning).To(BeTrueBecause("cluster should reach Running and stop requeueing"))

		var current ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
		Expect(current.Status.State).To(Equal(ytv1.ClusterStateRunning))
	})

	reconcileUntilIdle := func() (int, ctrl.Result, *ytv1.Ytsaurus) {
		GinkgoHelper()
		const maxSteps = 10
		var res ctrl.Result
		var err error
		for step := 1; step <= maxSteps; step++ {
			res, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			if res == (ctrl.Result{}) {
				var current ytv1.Ytsaurus
				Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
				return step, res, &current
			}
		}
		var current ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
		return maxSteps, res, &current
	}

	DescribeTable("detects pod-only updates without bypassing updatePlan",
		func(deployment, scaling bool) {
			var beforeSts appsv1.StatefulSet
			var beforeDeployment appsv1.Deployment
			stsKey := types.NamespacedName{Namespace: namespace, Name: "dnd-dn-1"}
			deploymentKey := types.NamespacedName{Namespace: namespace, Name: "ytsaurus-ui-deployment"}
			Expect(k8sClient.Get(ctx, stsKey, &beforeSts)).To(Succeed())
			Expect(k8sClient.Get(ctx, deploymentKey, &beforeDeployment)).To(Succeed())
			var yt ytv1.Ytsaurus
			Expect(k8sClient.Get(ctx, req.NamespacedName, &yt)).To(Succeed())
			yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
			if deployment {
				yt.Spec.UI.ExtraEnvVariables = append(yt.Spec.UI.ExtraEnvVariables, corev1.EnvVar{Name: "TEST_VALUE", Value: "changed"})
				if scaling {
					yt.Spec.UI.InstanceCount++
				}
			} else {
				yt.Spec.DataNodes[0].PodAnnotations = map[string]string{"test.example/change": "changed"}
				if scaling {
					yt.Spec.DataNodes[0].InstanceCount++
				}
			}
			yt.Generation++
			Expect(k8sClient.Update(ctx, &yt)).To(Succeed())
			_, result, current := reconcileUntilIdle()
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))
			var afterSts appsv1.StatefulSet
			var afterDeployment appsv1.Deployment
			Expect(k8sClient.Get(ctx, stsKey, &afterSts)).To(Succeed())
			Expect(k8sClient.Get(ctx, deploymentKey, &afterDeployment)).To(Succeed())
			Expect(afterSts.Spec.Template).To(Equal(beforeSts.Spec.Template))
			Expect(afterDeployment.Spec.Template).To(Equal(beforeDeployment.Spec.Template))
			Expect(afterSts.Spec.Replicas).To(HaveValue(Equal(yt.Spec.DataNodes[0].InstanceCount)))
			Expect(afterDeployment.Spec.Replicas).To(HaveValue(Equal(yt.Spec.UI.InstanceCount)))
		},
		Entry("StatefulSet", false, false),
		Entry("Deployment", true, false),
		Entry("StatefulSet with scaling", false, true),
		Entry("Deployment with scaling", true, true),
	)

	It("stops requeueing when pending update is blocked by updatePlan", func() {
		var yt ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &yt)).To(Succeed())

		updatedImage := yt.Spec.CoreImage + "-updated"
		yt.Spec.PrimaryMasters.Image = &updatedImage
		yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
		yt.Generation = 2
		Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

		steps, res, current := reconcileUntilIdle()
		Expect(res).To(Equal(ctrl.Result{}), "should not requeue after entering UpdateBlocked (ran %d steps)", steps)
		Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))
		Expect(current.Status.ObservedGeneration).To(Equal(int64(2)))
		Expect(current.Status.UpdateStatus.BlockedComponentsSummary).To(Equal("{ms}"))
		Expect(meta.IsStatusConditionTrue(current.Status.Conditions, consts.ConditionUpdateIsPossible)).To(BeTrueBecause("%s should be true", consts.ConditionUpdateIsPossible))

		// Re-running reconcile (e.g. on an unrelated event) does not requeue or emit new events.
		_ = drainEvents()
		res, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{}))
		Expect(drainEvents()).To(BeEmpty())
	})

	DescribeTable("runs cm.Sync with slow poll when updatePlan blocks all updates and UpdateIsPossible is not True",
		func(condStatus metav1.ConditionStatus) {
			var yt ytv1.Ytsaurus
			Expect(k8sClient.Get(ctx, req.NamespacedName, &yt)).To(Succeed())

			updatedImage := yt.Spec.CoreImage + "-updated"
			yt.Spec.PrimaryMasters.Image = &updatedImage
			yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
			yt.Generation = 2
			Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

			meta.SetStatusCondition(&yt.Status.Conditions, metav1.Condition{
				Type:               consts.ConditionUpdateIsPossible,
				Status:             condStatus,
				ObservedGeneration: 2,
				Reason:             "Test",
				Message:            "not possible",
			})
			Expect(k8sClient.Status().Update(ctx, &yt)).To(Succeed())

			var overrides corev1.ConfigMap
			overridesKey := types.NamespacedName{Namespace: namespace, Name: overridesName}
			Expect(k8sClient.Get(ctx, overridesKey, &overrides)).To(Succeed())
			overrides.Data = map[string]string{
				"cypress-patch.yson": `{"//sys/scheduler/config" = [{op = replace; path = "/test_key"; value = %true;}];}`,
			}
			Expect(k8sClient.Update(ctx, &overrides)).To(Succeed())

			// First reconcile saves UpdateBlocked state and requeues immediately.
			res, err := reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{Requeue: true}))

			var current ytv1.Ytsaurus
			Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
			Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))
			Expect(current.Status.ObservedGeneration).To(Equal(int64(2)))

			// Second reconcile runs cm.Sync: applies cypress patch first and polls slowly.
			res, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{RequeueAfter: consts.DefaultClusterStatusPollPeriod}))

			var cypressPatch corev1.ConfigMap
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "yt-cypress-patch"}, &cypressPatch)).To(Succeed())
			Expect(cypressPatch.Data["cypress-patch.yson"]).To(ContainSubstring("test_key"))

			// Third reconcile runs cm.Sync: refreshes UpdateIsPossible to True and still polls slowly.
			res, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{RequeueAfter: consts.DefaultClusterStatusPollPeriod}))

			Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(current.Status.Conditions, consts.ConditionUpdateIsPossible)).To(BeTrueBecause("%s should be true", consts.ConditionUpdateIsPossible))

			// Once health check recovered and cypress patch is applied, reconcile stops requeueing.
			res, err = reconciler.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
		},
		Entry("UpdateIsPossible is False", metav1.ConditionFalse),
		Entry("UpdateIsPossible is Unknown", metav1.ConditionUnknown),
	)

	It("keeps requeueing every second when UpdateIsPossible is false and updatePlan allows an update", func() {
		var yt ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &yt)).To(Succeed())

		updatedImage := yt.Spec.CoreImage + "-updated"
		yt.Spec.PrimaryMasters.Image = &updatedImage
		yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
		yt.Generation = 2
		Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

		meta.SetStatusCondition(&yt.Status.Conditions, metav1.Condition{
			Type:               consts.ConditionUpdateIsPossible,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: 2,
			Reason:             "Failure",
			Message:            "unhealthy",
		})
		Expect(k8sClient.Status().Update(ctx, &yt)).To(Succeed())

		// First reconcile transitions to UpdateBlocked and requeues immediately.
		res, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{Requeue: true}))

		var current ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &current)).To(Succeed())
		Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))

		// Second reconcile runs cm.Sync to re-check health and keeps 1s polling.
		res, err = reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(ctrl.Result{RequeueAfter: time.Second}))
	})

	It("starts updating once updatePlan permits the blocked component", func() {
		var yt ytv1.Ytsaurus
		Expect(k8sClient.Get(ctx, req.NamespacedName, &yt)).To(Succeed())

		updatedImage := yt.Spec.CoreImage + "-updated"
		yt.Spec.PrimaryMasters.Image = &updatedImage
		yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
		yt.Generation = 2
		Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

		_, res, current := reconcileUntilIdle()
		Expect(res).To(Equal(ctrl.Result{}))
		Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))

		current.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
		current.Generation = 3
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		res, err := reconciler.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res).ToNot(Equal(ctrl.Result{}))

		Expect(k8sClient.Get(ctx, req.NamespacedName, current)).To(Succeed())
		Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdating))
	})

	Context("when update of data nodes and UI is blocked by updatePlan", func() {
		const (
			dataNodeStatefulSetName = "dnd-dn-1"
			dataNodeConfigMapName   = "yt-data-node-dn-1-config"
			uiDeploymentName        = "ytsaurus-ui-deployment"
			uiConfigMapName         = "yt-ui-config"
			uiSecretName            = "yt-ui-secret"
			uiInitJobName           = "yt-ui-init-job-default"
			uiInitJobConfigMapName  = "yt-ui-init-job-default-config"
		)

		var (
			dataNodeStatefulSet appsv1.StatefulSet
			dataNodeConfigMap   corev1.ConfigMap
			uiDeployment        appsv1.Deployment
			uiConfigMap         corev1.ConfigMap
		)

		getObject := func(name string, obj client.Object) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)).To(Succeed())
		}

		expectUpdateBlocked := func() {
			GinkgoHelper()
			var res ctrl.Result
			for range 20 {
				completeAllJobs(ctx, k8sClient, namespace)
				var err error
				res, err = reconciler.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				if res == (ctrl.Result{}) {
					break
				}
			}
			Expect(res).To(Equal(ctrl.Result{}), "should stop requeueing")

			var current ytv1.Ytsaurus
			getObject(ytsaurusName, &current)
			Expect(current.Status.State).To(Equal(ytv1.ClusterStateUpdateBlocked))
			Expect(current.Status.UpdateStatus.BlockedComponentsSummary).To(Equal("{dnd-dn-1 ui}"))
		}

		expectUpdateNotApplied := func(dataNodeReplicas, uiReplicas int32) {
			GinkgoHelper()

			var statefulSet appsv1.StatefulSet
			getObject(dataNodeStatefulSetName, &statefulSet)
			Expect(statefulSet.Spec.Replicas).To(HaveValue(Equal(dataNodeReplicas)))
			Expect(statefulSet.Spec.Template).To(Equal(dataNodeStatefulSet.Spec.Template))

			var deployment appsv1.Deployment
			getObject(uiDeploymentName, &deployment)
			Expect(deployment.Spec.Replicas).To(HaveValue(Equal(uiReplicas)))
			Expect(deployment.Spec.Template).To(Equal(uiDeployment.Spec.Template))

			var configMap corev1.ConfigMap
			getObject(dataNodeConfigMapName, &configMap)
			Expect(configMap.Data).To(Equal(dataNodeConfigMap.Data))
			configMap = corev1.ConfigMap{}
			getObject(uiConfigMapName, &configMap)
			Expect(configMap.Data).To(Equal(uiConfigMap.Data))
		}

		BeforeEach(func() {
			dataNodeStatefulSet = appsv1.StatefulSet{}
			dataNodeConfigMap = corev1.ConfigMap{}
			uiDeployment = appsv1.Deployment{}
			uiConfigMap = corev1.ConfigMap{}
			getObject(dataNodeStatefulSetName, &dataNodeStatefulSet)
			getObject(dataNodeConfigMapName, &dataNodeConfigMap)
			getObject(uiDeploymentName, &uiDeployment)
			getObject(uiConfigMapName, &uiConfigMap)

			var overrides corev1.ConfigMap
			getObject(overridesName, &overrides)
			overrides.Data = map[string]string{
				"ytserver-data-node.yson": "{test_key = 1}",
				"clusters-config.json":    "{test_key = 1}",
			}
			Expect(k8sClient.Update(ctx, &overrides)).To(Succeed())

			var yt ytv1.Ytsaurus
			getObject(ytsaurusName, &yt)
			yt.Spec.DataNodes[0].Image = ptr.To(yt.Spec.CoreImage + "-updated")
			yt.Spec.UI.Image = ptr.To(yt.Spec.UIImage + "-updated")
			yt.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassNothing}}
			yt.Generation = 2
			Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

			expectUpdateBlocked()
			expectUpdateNotApplied(5, 0)
		})

		DescribeTable("restores deleted resources without applying blocked updates",
			func(name string, obj client.Object) {
				getObject(name, obj)
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

				expectUpdateBlocked()
				getObject(name, obj)
				expectUpdateNotApplied(5, 0)
			},
			Entry("secret", uiSecretName, &corev1.Secret{}),
			Entry("init job", uiInitJobName, &batchv1.Job{}),
			Entry("init job config", uiInitJobConfigMapName, &corev1.ConfigMap{}),
			Entry("data node headless service", "data-nodes-dn-1", &corev1.Service{}),
			Entry("data node monitoring service", "yt-data-node-dn-1-monitoring", &corev1.Service{}),
			Entry("UI service", "ytsaurus-ui", &corev1.Service{}),
		)

		It("restores only replicas of manually scaled resources", func() {
			var statefulSet appsv1.StatefulSet
			getObject(dataNodeStatefulSetName, &statefulSet)
			statefulSet.Spec.Replicas = ptr.To(int32(1))
			Expect(k8sClient.Update(ctx, &statefulSet)).To(Succeed())

			var deployment appsv1.Deployment
			getObject(uiDeploymentName, &deployment)
			deployment.Spec.Replicas = ptr.To(int32(3))
			Expect(k8sClient.Update(ctx, &deployment)).To(Succeed())

			expectUpdateBlocked()
			expectUpdateNotApplied(5, 0)
		})

		It("applies only replicas when instanceCount is changed", func() {
			var yt ytv1.Ytsaurus
			getObject(ytsaurusName, &yt)
			yt.Spec.DataNodes[0].InstanceCount = 7
			yt.Spec.UI.InstanceCount = 2
			yt.Generation = 3
			Expect(k8sClient.Update(ctx, &yt)).To(Succeed())

			expectUpdateBlocked()
			expectUpdateNotApplied(7, 2)
		})
	})
})
