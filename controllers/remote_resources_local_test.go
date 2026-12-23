package controllers_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/controllers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

var _ = Describe("Remote resources controllers", func() {
	const (
		namespace = "remote-resources"
		timeout   = 30 * time.Second
		polling   = 200 * time.Millisecond
	)

	var h *testutil.TestHelper
	var k8sClient client.Client
	var ytBuilder *testutil.YtsaurusBuilder

	BeforeEach(func(ctx context.Context) {
		h = testutil.NewTestHelper(GinkgoTB(), namespace, "..")
		h.Start(func(mgr ctrl.Manager) error {
			baseReconciler := controllers.BaseReconciler{
				ClusterDomain: "cluster.local",
				Client:        mgr.GetClient(),
				Scheme:        mgr.GetScheme(),
				Recorder:      mgr.GetEventRecorderFor("remote-resources-controller"),
			}
			for _, reconciler := range []interface{ SetupWithManager(mgr ctrl.Manager) error }{
				&controllers.RemoteExecNodesReconciler{BaseReconciler: baseReconciler},
				&controllers.RemoteDataNodesReconciler{BaseReconciler: baseReconciler},
				&controllers.RemoteTabletNodesReconciler{BaseReconciler: baseReconciler},
				&controllers.OffshoreDataGatewaysReconciler{BaseReconciler: baseReconciler},
			} {
				if err := reconciler.SetupWithManager(mgr); err != nil {
					return err
				}
			}
			return nil
		})
		k8sClient = h.GetK8sClient()

		ytBuilder = &testutil.YtsaurusBuilder{
			Images:                testutil.CurrImages,
			Namespace:             namespace,
			MinReadyInstanceCount: ptr.To(int32(0)),
		}
		ytBuilder.CreateMinimal()
		Expect(k8sClient.Create(ctx, ytBuilder.CreateRemoteYtsaurus())).To(Succeed())
	})

	// Returns UIDs of objects controlled by owner.
	controlledObjects := func(ctx context.Context, owner client.Object) (map[string]string, error) {
		result := map[string]string{}
		var statefulSets appsv1.StatefulSetList
		var configMaps corev1.ConfigMapList
		var services corev1.ServiceList
		for _, list := range []client.ObjectList{&statefulSets, &configMaps, &services} {
			if err := k8sClient.List(ctx, list, client.InNamespace(namespace)); err != nil {
				return nil, err
			}
		}
		add := func(kind string, obj client.Object) {
			if metav1.IsControlledBy(obj, owner) {
				result[kind+"/"+obj.GetName()] = string(obj.GetUID())
			}
		}
		for i := range statefulSets.Items {
			add("StatefulSet", &statefulSets.Items[i])
		}
		for i := range configMaps.Items {
			add("ConfigMap", &configMaps.Items[i])
		}
		for i := range services.Items {
			add("Service", &services.Items[i])
		}
		return result, nil
	}

	DescribeTable("should restore deleted and modified objects",
		func(ctx context.Context, newObject func() client.Object, statefulSetName string, objectsCount int) {
			owner := newObject()
			testutil.DeployObject(h, owner)
			Eventually(ctx, controlledObjects, timeout, polling).WithArguments(owner).Should(HaveLen(objectsCount))
			before, err := controlledObjects(ctx, owner)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting until controller has nothing to do")
			Eventually(ctx, func(ctx context.Context) (string, error) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), owner)
				switch obj := owner.(type) {
				case *ytv1.RemoteExecNodes:
					return string(obj.Status.ReleaseStatus), err
				case *ytv1.RemoteDataNodes:
					return string(obj.Status.ReleaseStatus), err
				case *ytv1.RemoteTabletNodes:
					return string(obj.Status.ReleaseStatus), err
				case *ytv1.OffshoreDataGateways:
					return string(obj.Status.ReleaseStatus), err
				}
				return "", fmt.Errorf("unexpected type %T", owner)
			}, timeout, polling).Should(Equal(string(ytv1.RemoteNodeReleaseStatusRunning)))

			for _, list := range []client.Object{&appsv1.StatefulSet{}, &corev1.ConfigMap{}, &corev1.Service{}} {
				By(fmt.Sprintf("Deleting all %T", list))
				Expect(k8sClient.DeleteAllOf(ctx, list, client.InNamespace(namespace))).To(Succeed())
				Eventually(ctx, func(g Gomega, ctx context.Context) {
					after, err := controlledObjects(ctx, owner)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(after).To(HaveLen(objectsCount))
				}, timeout, polling).Should(Succeed())
			}

			after, err := controlledObjects(ctx, owner)
			Expect(err).NotTo(HaveOccurred())
			for name, uid := range before {
				Expect(after).To(HaveKeyWithValue(name, Not(Equal(uid))))
			}

			By("Changing replicas of StatefulSet")
			statefulSet := &appsv1.StatefulSet{}
			testutil.GetObject(h, statefulSetName, statefulSet)
			replicas := *statefulSet.Spec.Replicas
			statefulSet.Spec.Replicas = ptr.To(replicas + 2)
			Expect(k8sClient.Update(ctx, statefulSet)).To(Succeed())
			Eventually(ctx, func(ctx context.Context) (int32, error) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(statefulSet), statefulSet)
				return *statefulSet.Spec.Replicas, err
			}, timeout, polling).Should(Equal(replicas))
		},
		Entry("RemoteExecNodes", func() client.Object {
			nodes := ytBuilder.CreateRemoteExecNodes()
			ytBuilder.SetupCRIJobEnvironment(&nodes.Spec.ExecNodesSpec)
			return nodes
		}, "end-"+testutil.RemoteResourceName, 5),
		Entry("RemoteDataNodes", func() client.Object {
			return ytBuilder.CreateRemoteDataNodes()
		}, "dnd-"+testutil.RemoteResourceName, 4),
		Entry("RemoteTabletNodes", func() client.Object {
			return ytBuilder.CreateRemoteTabletNodes()
		}, "tnd-"+testutil.RemoteResourceName, 4),
		Entry("OffshoreDataGateways", func() client.Object {
			return ytBuilder.CreateOffshoreDataGateways()
		}, "odg-"+testutil.RemoteResourceName, 4),
	)

	newExecNodes := func(name string) *ytv1.RemoteExecNodes {
		nodes := ytBuilder.CreateRemoteExecNodes()
		nodes.Name = name
		ytBuilder.SetupCRIJobEnvironment(&nodes.Spec.ExecNodesSpec)
		return nodes
	}

	releaseStatus := func(ctx context.Context, nodes *ytv1.RemoteExecNodes) (ytv1.RemoteNodeReleaseStatus, error) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(nodes), nodes)
		return nodes.Status.ReleaseStatus, err
	}

	DescribeTable("should not overwrite ConfigMap of other resource",
		func(ctx context.Context, configMapName string, modify func(ctx context.Context, nodes *ytv1.RemoteExecNodes)) {
			first, second := newExecNodes("first"), newExecNodes("second")
			testutil.DeployObject(h, first)
			Eventually(ctx, releaseStatus, timeout, polling).WithArguments(first).Should(Equal(ytv1.RemoteNodeReleaseStatusRunning))

			original := &corev1.ConfigMap{}
			testutil.GetObject(h, configMapName, original)
			Expect(metav1.IsControlledBy(original, first)).To(BeTrueBecause("first resource should control ConfigMap"))

			By("Creating resource with same spec.name and different config")
			modify(ctx, second)
			testutil.DeployObject(h, second)
			Eventually(ctx, func(ctx context.Context) ([]corev1.Event, error) {
				events := &corev1.EventList{}
				err := k8sClient.List(ctx, events, client.InNamespace(namespace))
				return events.Items, err
			}, timeout, polling).Should(ContainElement(And(
				HaveField("InvolvedObject.Name", "second"),
				HaveField("Reason", "Conflict"),
				HaveField("Message", ContainSubstring("configmap/%s with different content is already controlled by RemoteExecNodes/first", configMapName)),
			)))

			By("Checking that nothing has been changed")
			Consistently(ctx, func(g Gomega, ctx context.Context) {
				current := &corev1.ConfigMap{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(original), current)).To(Succeed())
				g.Expect(current.ResourceVersion).To(Equal(original.ResourceVersion))
				err := k8sClient.Get(ctx, h.GetObjectKey("end-second"), &appsv1.StatefulSet{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrueBecause("StatefulSet should not start with config of other resource: %v", err))
			}, 3*time.Second, polling).Should(Succeed())
		},
		Entry("server config", "yt-exec-node-config", func(ctx context.Context, nodes *ytv1.RemoteExecNodes) {
			nodes.Spec.Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("77Gi")}
		}),
		Entry("sidecar config", "yt-exec-node-jobs-config", func(ctx context.Context, nodes *ytv1.RemoteExecNodes) {
			testutil.DeployObject(h, &corev1.ConfigMap{
				ObjectMeta: h.GetObjectMeta("second-overrides"),
				Data:       map[string]string{consts.ContainerdConfigFileName: "{test_option=%true}"},
			})
			nodes.Spec.ConfigOverrides = &corev1.LocalObjectReference{Name: "second-overrides"}
		}),
	)

	It("should allow sharing ConfigMap with same content", func(ctx context.Context) {
		first, second := newExecNodes("first"), newExecNodes("second")
		testutil.DeployObject(h, first)
		Eventually(ctx, releaseStatus, timeout, polling).WithArguments(first).Should(Equal(ytv1.RemoteNodeReleaseStatusRunning))
		testutil.DeployObject(h, second)
		Eventually(ctx, releaseStatus, timeout, polling).WithArguments(second).Should(Equal(ytv1.RemoteNodeReleaseStatusRunning))
		testutil.FetchEventually(h, "end-second", &appsv1.StatefulSet{})

		By("Checking that resources do not fight for shared objects")
		versions := func(ctx context.Context) (map[string]string, error) {
			result := map[string]string{}
			var configMaps corev1.ConfigMapList
			var services corev1.ServiceList
			for _, list := range []client.ObjectList{&configMaps, &services} {
				if err := k8sClient.List(ctx, list, client.InNamespace(namespace)); err != nil {
					return nil, err
				}
			}
			for _, item := range configMaps.Items {
				result["ConfigMap/"+item.Name] = item.ResourceVersion
			}
			for _, item := range services.Items {
				result["Service/"+item.Name] = item.ResourceVersion
			}
			return result, nil
		}
		before, err := versions(ctx)
		Expect(err).NotTo(HaveOccurred())
		Consistently(ctx, versions, 3*time.Second, polling).Should(Equal(before))
	})
})
