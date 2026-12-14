package components

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	cryptorand "crypto/rand"
	mathrand "math/rand"

	"k8s.io/utils/ptr"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	oformat "github.com/onsi/gomega/format"

	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"k8s.io/client-go/tools/record"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clienttesting "k8s.io/client-go/testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/controllers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apihelpers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/canonize"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

var log = logf.Log

func TestComponents(t *testing.T) {
	oformat.MaxLength = 20_000 // Do not truncate large YT errors
	RegisterFailHandler(Fail)
	RunSpecs(t, "Test components")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
})

func LogObjectEvents(ctx context.Context, k8sClient client.WithWatch, namespace string) func() {
	watcher, err := k8sClient.Watch(ctx, &corev1.EventList{}, &client.ListOptions{
		Namespace: namespace,
	})
	Expect(err).ToNot(HaveOccurred())

	logEvent := func(event *corev1.Event) {
		log.Info("Event",
			"type", event.Type,
			"kind", event.InvolvedObject.Kind,
			"name", event.InvolvedObject.Name,
			"reason", event.Reason,
			"message", event.Message,
		)
	}

	go func() {
		for ev := range watcher.ResultChan() {
			switch ev.Type {
			case watch.Added, watch.Modified:
				if event, ok := ev.Object.(*corev1.Event); ok {
					logEvent(event)
				}
			}
		}
	}()

	return watcher.Stop
}

func CompleteOneJob(ctx context.Context, k8sClient client.WithWatch, namespace string) *batchv1.Job {
	var jobs batchv1.JobList
	Expect(k8sClient.List(ctx, &jobs, &client.ListOptions{Namespace: namespace})).To(Succeed())
	for _, job := range jobs.Items {
		if job.Status.Succeeded != 0 {
			continue
		}
		log.Info("Complete job", "name", job.Name)
		job.Status.Succeeded = 1
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
			Type:   batchv1.JobComplete,
			Status: corev1.ConditionTrue,
		})
		Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())
		return &job
	}
	return nil
}

func HandleDaemonSet(ctx context.Context, k8sClient client.WithWatch, namespace string) {
	var objList appsv1.DaemonSetList
	Expect(k8sClient.List(ctx, &objList, &client.ListOptions{Namespace: namespace})).To(Succeed())
	for _, ds := range objList.Items {
		if ds.Status.ObservedGeneration == ds.Generation {
			continue
		}

		desired := int32(1)
		ds.Status = appsv1.DaemonSetStatus{
			ObservedGeneration:     ds.Generation,
			CurrentNumberScheduled: desired,
			NumberMisscheduled:     0,
			DesiredNumberScheduled: desired,
			UpdatedNumberScheduled: desired,
			NumberReady:            desired,
			NumberAvailable:        desired,
		}

		log.Info("Handling DaemonSet", "name", ds.Name)
		Expect(k8sClient.Status().Update(ctx, &ds)).To(Succeed())
	}
}

// Censor values which are volatile or break patch commutativeness.
func CensorMapValues(m map[string]string, keys ...string) map[string]string {
	m = maps.Clone(m)
	for _, key := range keys {
		if _, found := m[key]; found {
			m[key] = "<censored>"
		}
	}
	return m
}

var _ = Describe("Components reconciler", Label("reconciler"), func() {
	var specCtx context.Context
	var namespace string
	var ytBuilder *testutil.YtsaurusBuilder
	var ytsaurus *ytv1.Ytsaurus
	var controllerObjects []apiproxy.ControllerObject
	var k8sScheme *runtime.Scheme
	var k8sEvents []*corev1.Event
	var k8sClient client.WithWatch
	var statefulSets map[string]*appsv1.StatefulSet
	var daemonSets map[string]*appsv1.DaemonSet
	var configMaps map[string]*corev1.ConfigMap
	var secrets map[string]*corev1.Secret
	var jobs map[string]*batchv1.Job
	var diffBase string

	objectKind := func(obj client.Object) string {
		gvks, _, err := k8sScheme.ObjectKinds(obj)
		Expect(err).To(Succeed())
		Expect(gvks).To(HaveLen(1))
		return gvks[0].Kind
	}

	assertStruct := func(name string, s any) {
		By(fmt.Sprintf("Assert %s", name), func() {
			canonize.AssertStruct(GinkgoT(), name, s)
		})
		if diffBase != "" {
			By(fmt.Sprintf("Assert diff %s since %q", name, diffBase), func() {
				canonize.AssertStructDiff(GinkgoT(), diffBase, name, s)
			})
		}
	}

	// NOTE: execution order for each test spec:
	// - BeforeEach OncePerOrdered      (reset diff base)
	// - BeforeEach OncePerOrdered      (init, configuration)
	// - BeforeAll  [Ordered]           (modification)
	// - BeforeEach                     (modification)
	// - JustBeforeEach OncePerOrdered  (creation)
	// - It                             (modification)
	// - JustAfterEach                  (reconciler)
	// - JustAfterEach                  (diagnosis, validation)
	// - JustAfterEach                  (assert, canonize)
	// - AfterEach                      (extra validation)
	// - AfterEach                      (set diff base)
	// - DeferCleanup                   (cleanup)
	// - AfterEach OncePerOrdered       (destruction)
	//
	// Ordered group of test-cases share one cluster,
	// First test-case in ordered group defines diff base for followers.
	//
	// See:
	// https://onsi.github.io/ginkgo/#separating-creation-and-configuration-justbeforeeach
	// https://onsi.github.io/ginkgo/#spec-cleanup-aftereach-and-defercleanup
	// https://onsi.github.io/ginkgo/#separating-diagnostics-collection-and-teardown-justaftereach
	// https://onsi.github.io/ginkgo/#ordered-containers
	// NOTE: cross-node operations must use specCtx, in-node operations should use node ctx.

	BeforeEach(OncePerOrdered, func(ctx context.Context) {
		By("Resetting diff base")
		diffBase = ""

		By("Creating spec context", func() {
			var cancel context.CancelFunc
			Expect(specCtx).To(BeNil())
			specCtx, cancel = context.WithCancel(context.Background())
			DeferCleanup(func() {
				cancel()
				Expect(specCtx).ToNot(BeNil())
				specCtx = nil
			})
		})

		By("Creating fake k8s client", func() {
			k8sScheme = runtime.NewScheme()
			Expect(clientgoscheme.AddToScheme(k8sScheme)).To(Succeed())
			Expect(ytv1.AddToScheme(k8sScheme)).To(Succeed())

			codecs := serializer.NewCodecFactory(k8sScheme)
			k8sObjectTraker := clienttesting.NewObjectTracker(k8sScheme, codecs.UniversalDeserializer())

			getGeneration := func(obj client.Object) int64 {
				gvr, _ := meta.UnsafeGuessKindToResource(obj.GetObjectKind().GroupVersionKind())
				currentObj, err := k8sObjectTraker.Get(gvr, obj.GetNamespace(), obj.GetName())
				if apierrors.IsNotFound(err) {
					return 0
				}
				Expect(err).To(Succeed())
				accessor, err := meta.Accessor(currentObj)
				Expect(err).To(Succeed())
				generation := accessor.GetGeneration()
				Expect(generation).ToNot(Equal(int64(0)))
				return generation
			}

			clientBuilder := fake.NewClientBuilder()
			clientBuilder.WithScheme(k8sScheme)
			clientBuilder.WithObjectTracker(k8sObjectTraker)
			for _, object := range ytv1.KnownObjectTypes() {
				clientBuilder.WithStatusSubresource(object.(client.Object))
			}
			clientBuilder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, client client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := client.Get(ctx, key, obj, opts...)
					if obj.GetObjectKind().GroupVersionKind().Empty() {
						gvks, _, err := k8sScheme.ObjectKinds(obj)
						Expect(err).To(Succeed())
						Expect(gvks).To(HaveLen(1))
						obj.GetObjectKind().SetGroupVersionKind(gvks[0])
					}
					log.Info("Get object",
						"ok", err == nil,
						"gvk", obj.GetObjectKind().GroupVersionKind(),
						"key", key,
						"resourceVersion", obj.GetResourceVersion(),
						"generation", obj.GetGeneration(),
					)
					return err
				},
				Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					gvks, _, err := k8sScheme.ObjectKinds(obj)
					Expect(err).To(Succeed())
					Expect(gvks).To(HaveLen(1))
					obj.GetObjectKind().SetGroupVersionKind(gvks[0])
					obj.SetGeneration(1)

					log.Info("Create object",
						"gvk", obj.GetObjectKind().GroupVersionKind(),
						"name", obj.GetName(),
						"resourceVersion", obj.GetResourceVersion(),
						"generation", obj.GetGeneration(),
					)
					return client.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					obj.SetGeneration(getGeneration(obj) + 1)
					log.Info("Update object",
						"gvk", obj.GetObjectKind().GroupVersionKind(),
						"name", obj.GetName(),
						"resourceVersion", obj.GetResourceVersion(),
						"generation", obj.GetGeneration(),
					)
					return c.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					obj.SetGeneration(getGeneration(obj) + 1)
					log.Info("Patch object",
						"gvk", obj.GetObjectKind().GroupVersionKind(),
						"name", obj.GetName(),
						"generation", obj.GetGeneration(),
					)
					return client.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					obj.SetGeneration(getGeneration(obj))
					log.Info("Delete object",
						"gvk", obj.GetObjectKind().GroupVersionKind(),
						"name", obj.GetName(),
						"generation", obj.GetGeneration(),
					)
					return client.Delete(ctx, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					log.Info("SubResourceUpdate", "gvk", obj.GetObjectKind().GroupVersionKind(), "name", obj.GetName(), "subResourceName", subResourceName)
					return client.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			})
			k8sClient = clientBuilder.Build()
		})

		namespace = "ytsaurus-components"

		DeferCleanup(LogObjectEvents(specCtx, k8sClient, namespace))

		controllerObjects = nil

		By("Creating minimal Ytsaurus spec", func() {
			ytBuilder = &testutil.YtsaurusBuilder{
				MinReadyInstanceCount: ptr.To(int32(0)), // Do not wait any pods.
				Images:                testutil.CurrImages,
				Namespace:             namespace,
			}
			ytBuilder.CreateMinimal()
			ytsaurus = ytBuilder.Ytsaurus
		})

		// generator = ytconfig.NewGenerator(ytsaurus, "cluster.local")
	})

	AfterEach(func() {
		By("Setting diff base to " + GinkgoT().Name())
		diffBase = GinkgoT().Name()
	})

	JustBeforeEach(OncePerOrdered, func(ctx context.Context) {

		By("Creating namespace", func() {
			namespaceObject := corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: namespace,
				},
			}
			Expect(k8sClient.Create(ctx, &namespaceObject)).Should(Succeed())
		})
	})

	JustBeforeEach(OncePerOrdered, func(ctx context.Context) {
		if ytsaurus == nil {
			return
		}

		By("Creating ytsaurus resource", func() {
			if ytBuilder.Overrides != nil {
				Expect(k8sClient.Create(ctx, ytBuilder.Overrides)).To(Succeed())
			}
			if ytBuilder.YtsaurusAdminSecret != nil {
				Expect(k8sClient.Create(ctx, ytBuilder.YtsaurusAdminSecret)).To(Succeed())
			}
			Expect(k8sClient.Create(ctx, ytsaurus)).To(Succeed())
			controllerObjects = append(controllerObjects, ytsaurus)
		})
	})

	JustAfterEach(func(ctx context.Context) {
		var eventBroadcaster record.EventBroadcaster
		var fetchEvents func() []*corev1.Event

		By("Watching events", func() {
			eventBroadcaster = record.NewBroadcaster(
				record.WithContext(ctx),
				record.WithCorrelatorOptions(record.CorrelatorOptions{
					MaxEvents: 1000,
				}),
			)
			DeferCleanup(eventBroadcaster.Shutdown)

			savedEvents := make(chan *corev1.Event, 1000)
			eventWatcher := eventBroadcaster.StartEventWatcher(func(event *corev1.Event) {
				log.Info("Event",
					"type", event.Type,
					"kind", event.InvolvedObject.Kind,
					"name", event.InvolvedObject.Name,
					"reason", event.Reason,
					"message", event.Message,
				)
				event.FirstTimestamp.Reset()
				event.LastTimestamp.Reset()
				event.Name = ""
				savedEvents <- event
			})

			fetchEvents = func() (events []*corev1.Event) {
				Eventually(eventWatcher.ResultChan).WithPolling(time.Millisecond).MustPassRepeatedly(100).To(BeEmpty())
				eventWatcher.Stop()
				for {
					select {
					case e := <-savedEvents:
						events = append(events, e)
					default:
						return events
					}
				}
			}
		})

		By("Running ytsaurus reconciler", func() {
			baseReconciler := controllers.BaseReconciler{
				ClusterDomain: "cluster.local",
				Client:        k8sClient,
				Scheme:        k8sScheme,
				Recorder:      eventBroadcaster.NewRecorder(k8sScheme, corev1.EventSource{Component: "ytsaurus"}),
			}

			reconcilers := map[string]reconcile.Reconciler{
				"Ytsaurus":             &controllers.YtsaurusReconciler{BaseReconciler: baseReconciler},
				"RemoteDataNodes":      &controllers.RemoteDataNodesReconciler{BaseReconciler: baseReconciler},
				"RemoteExecNodes":      &controllers.RemoteExecNodesReconciler{BaseReconciler: baseReconciler},
				"RemoteTabletNodes":    &controllers.RemoteTabletNodesReconciler{BaseReconciler: baseReconciler},
				"OffshoreDataGateways": &controllers.OffshoreDataGatewaysReconciler{BaseReconciler: baseReconciler},
				"Chyt":                 &controllers.ChytReconciler{BaseReconciler: baseReconciler},
				"Spyt":                 &controllers.SpytReconciler{BaseReconciler: baseReconciler},
			}

			// Override crypto/rand reader to generate deterministic tokens.
			{
				origReader := cryptorand.Reader
				defer func() {
					cryptorand.Reader = origReader
				}()
				cryptorand.Reader = mathrand.New(mathrand.NewSource(42))
			}

			Expect(controllerObjects).ToNot(BeEmpty())

			type ReconcilerRequest struct {
				Kind, Name string
			}
			var requestQueue []ReconcilerRequest
			for _, obj := range controllerObjects {
				kind := objectKind(obj)
				Expect(reconcilers).To(HaveKey(kind))
				requestQueue = append(requestQueue, ReconcilerRequest{
					Kind: kind,
					Name: obj.GetName(),
				})
			}

			var index int
			Eventually(ctx, func(ctx context.Context) (bool, error) {
				if len(requestQueue) == 0 {
					return false, nil
				}

				CompleteOneJob(ctx, k8sClient, namespace)
				HandleDaemonSet(ctx, k8sClient, namespace)

				if index++; index >= len(requestQueue) {
					index = 0
				}
				req := requestQueue[index]

				reconcilerRequest := reconcile.Request{
					NamespacedName: types.NamespacedName{
						Namespace: namespace,
						Name:      req.Name,
					},
				}

				log.Info("Reconcile", "kind", req.Kind, "name", req.Name)
				result, err := reconcilers[req.Kind].Reconcile(ctx, reconcilerRequest)
				//nolint:staticcheck // Deprecated.
				if err != nil {
					log.Info("Error", "kind", req.Kind, "name", req.Name, "delay", result.RequeueAfter, "error", err)
				} else if result.RequeueAfter == consts.DefaultClusterStatusPollPeriod {
					log.Info("Stuck", "kind", req.Kind, "name", req.Name, "delay", result.RequeueAfter)
					requestQueue = slices.Delete(requestQueue, index, index+1)
				} else if result.Requeue || result.RequeueAfter > 0 {
					log.Info("Requeue", "kind", req.Kind, "name", req.Name, "delay", result.RequeueAfter)
				} else {
					log.Info("Complete", "kind", req.Kind, "name", req.Name)
					requestQueue = slices.Delete(requestQueue, index, index+1)
				}
				return true, err
			}, "60s", "0ms").Should(BeFalseBecause("all reconciliation requests should be completed"))

			By("Fetching events", func() {
				k8sEvents = fetchEvents()
			})
		})

	})

	JustAfterEach(func(ctx context.Context) {
		for _, obj := range controllerObjects {
			kind := objectKind(obj)
			By(fmt.Sprintf("Checking %s %s", kind, obj.GetName()))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())

			Expect(obj.GetStatusObservedGeneration()).To(Equal(obj.GetGeneration()), "ObservedGeneration")

			switch kind {
			case "Ytsaurus":
				if ytsaurus.Spec.ClusterMaintenance == nil {
					Expect(obj).To(HaveField("Status.State", Equal(ytv1.ClusterStateRunning)))
				}
			case "Chyt":
				Expect(obj).To(HaveField("Status.ReleaseStatus", Equal(ytv1.ChytReleaseStatusFinished)))
			case "Spyt":
				Expect(obj).To(HaveField("Status.ReleaseStatus", Equal(ytv1.SpytReleaseStatusFinished)))
			default:
				Expect(obj).To(HaveField("Status.ReleaseStatus", Equal(ytv1.RemoteNodeReleaseStatusRunning)))
			}

			conditions := obj.GetStatusConditions()
			for i := range conditions {
				conditions[i].LastTransitionTime.Reset()
			}
			obj.SetStatusConditions(conditions)

			assertStruct(kind, obj)
		}
	})

	JustAfterEach(func(ctx context.Context) {
		var objectList []metav1.ObjectMeta

		By("Checking Events", func() {
			canonize.AssertStruct(GinkgoT(), "Events", k8sEvents)
		})

		By("Checking Services", func() {
			var objList corev1.ServiceList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found Service", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)

				assertStruct("Service "+obj.Name, obj)

				Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))
			}
		})

		By("Checking StatefulSets", func() {
			statefulSets = make(map[string]*appsv1.StatefulSet)
			var objList appsv1.StatefulSetList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found StatefulSet", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)
				statefulSets[obj.Name] = obj

				Expect(obj.Spec.Template.Annotations).To(HaveKey(consts.ConfigHashAnnotationName))
				Expect(obj.Annotations).To(HaveKey(consts.InstanceHashAnnotationName))
				Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))

				censoredObj := obj.DeepCopy()
				censoredObj.Annotations = CensorMapValues(obj.Annotations, consts.InstanceHashAnnotationName)
				censoredObj.Spec.Template.Annotations = CensorMapValues(obj.Spec.Template.Annotations, consts.ConfigHashAnnotationName)

				assertStruct("StatefulSet "+obj.Name, censoredObj)
			}
		})

		By("Checking DaemonSets", func() {
			daemonSets = make(map[string]*appsv1.DaemonSet)
			var objList appsv1.DaemonSetList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found DaemonSet", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)
				daemonSets[obj.Name] = obj

				Expect(obj.Annotations).To(HaveKey(consts.InstanceHashAnnotationName))
				Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))

				censoredObj := obj.DeepCopy()
				censoredObj.Annotations = CensorMapValues(obj.Annotations, consts.InstanceHashAnnotationName)

				assertStruct("DaemonSets "+obj.Name, censoredObj)
			}
		})

		By("Checking Deployments", func() {
			var objList appsv1.DeploymentList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found Deployment", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)

				obj.Annotations = CensorMapValues(obj.Annotations, consts.InstanceHashAnnotationName)
				obj.Spec.Template.Annotations = CensorMapValues(obj.Spec.Template.Annotations, consts.ConfigHashAnnotationName)

				Expect(obj.Spec.Template.Annotations).To(HaveKey(consts.ConfigHashAnnotationName))
				Expect(obj.Annotations).To(HaveKey(consts.InstanceHashAnnotationName))
				Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))

				censoredObj := obj.DeepCopy()
				censoredObj.Annotations = CensorMapValues(obj.Annotations, consts.InstanceHashAnnotationName)
				censoredObj.Spec.Template.Annotations = CensorMapValues(obj.Spec.Template.Annotations, consts.ConfigHashAnnotationName)

				assertStruct("Deployment "+obj.Name, censoredObj)
			}
		})

		By("Checking ConfigMaps", func() {
			configMaps = make(map[string]*corev1.ConfigMap)
			var objList corev1.ConfigMapList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found ConfigMap", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)
				configMaps[obj.Name] = obj

				if strings.HasSuffix(obj.Name, "-config") {
					Expect(obj.Annotations).To(HaveKey(consts.ConfigHashAnnotationName))
					Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))
				}

				censoredObj := obj.DeepCopy()
				censoredObj.Annotations = CensorMapValues(obj.Annotations, consts.ConfigHashAnnotationName)

				assertStruct("ConfigMap "+obj.Name, censoredObj)
			}
		})

		By("Checking Secrets", func() {
			secrets = make(map[string]*corev1.Secret)
			var objList corev1.SecretList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found Secret", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)
				secrets[obj.Name] = obj
				censoredObj := obj.DeepCopy()
				assertStruct("Secret "+obj.Name, censoredObj)
			}
		})

		By("Checking Jobs", func() {
			jobs = make(map[string]*batchv1.Job)
			var objList batchv1.JobList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found Job", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)
				jobs[obj.Name] = obj

				assertStruct("Job "+obj.Name, obj)

				Expect(obj.Annotations).To(HaveKey(consts.ObservedGenerationAnnotationName))
			}
		})

		By("Checking RemoteYtsaurus", func() {
			var objList ytv1.RemoteYtsaurusList
			Expect(k8sClient.List(ctx, &objList)).To(Succeed())
			for i := range objList.Items {
				obj := &objList.Items[i]
				log.Info("Found RemoteYtsaurus", "name", obj.Name)
				objectList = append(objectList, obj.ObjectMeta)

				assertStruct("RemoteYtsaurus "+obj.Name, obj)
			}
		})

		By("Checking object list", func() {
			slices.SortStableFunc(objectList, func(a, b metav1.ObjectMeta) int {
				return cmp.Compare(a.Name, b.Name)
			})

			for i := range objectList {
				obj := &objectList[i]
				obj.Annotations = CensorMapValues(obj.Annotations, consts.ConfigHashAnnotationName, consts.InstanceHashAnnotationName)
			}

			assertStruct("Object List", objectList)
		})
	})

	Context("Minimal", Ordered, func() {
		It("Test", func(ctx context.Context) {})
		Context("Zero-diff", func() {
			BeforeAll(func(ctx context.Context) {
				Expect(diffBase).ToNot(BeEmpty())
				Expect(k8sClient.Update(ctx, ytsaurus)).To(Succeed())
				Expect(ytsaurus.Generation).To(Equal(int64(2)))
			})
			It("Test", func(ctx context.Context) {})
		})
		Context("Zero-diff 2", func() {
			BeforeAll(func(ctx context.Context) {
				Expect(diffBase).ToNot(BeEmpty())
				Expect(k8sClient.Update(ctx, ytsaurus)).To(Succeed())
				Expect(ytsaurus.Generation).To(Equal(int64(3)))
			})
			It("Test", func(ctx context.Context) {})
		})
		Context("Overrides", func() {
			BeforeAll(func(ctx context.Context) {
				ytBuilder.WithOverrides()
				ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{{Class: consts.ComponentClassEverything}}
				ytBuilder.Overrides.Data["ytserver-discovery.yaml"] = `override_yaml: {bool: true, number: 1, float: 0.5, string: str}`
				ytBuilder.Overrides.Data["ytserver-discovery.yson"] = `{ override_yson = {bool=%true; number=1; float=0.5; string=str} }`
				Expect(k8sClient.Create(ctx, ytBuilder.Overrides)).To(Succeed())
				Expect(k8sClient.Update(ctx, ytsaurus)).To(Succeed())
			})
			It("Test", func(ctx context.Context) {})
		})
	})

	Context("Image heater only for masters", func() {
		BeforeEach(func() {
			ytsaurus.Spec.UpdatePlan = []ytv1.ComponentUpdateSelector{
				{
					Component: ytv1.Component{
						Type: ytv1.ImageHeaterType,
						Name: consts.GetStatefulSetPrefix(ytv1.MasterType),
					},
					Concurrency: ptr.To(int32(2)),
				},
			}
		})
		It("Test", func(ctx context.Context) {})
		AfterEach(func() {
			Expect(daemonSets).To(ConsistOf(
				HaveField("ObjectMeta.Annotations", HaveKeyWithValue(
					consts.ImageHeaterTargetsAnnotationName,
					consts.GetStatefulSetPrefix(ytv1.MasterType),
				))),
			)
		})
	})

	Context("With all components", Ordered, func() {
		BeforeAll(func() {
			ytBuilder.DebugLogs = true
			ytBuilder.CreateMinimal()
			ytsaurus = ytBuilder.Ytsaurus

			ytsaurus.Spec.PrimaryMasters.MaxChangelogCountToKeep = ptr.To(12)
			ytsaurus.Spec.PrimaryMasters.MaxSnapshotCountToKeep = ptr.To(11)
			ytsaurus.Spec.PrimaryMasters.Locations[0].Quota = ptr.To(resource.MustParse("1Gi"))
			ytsaurus.Spec.PrimaryMasters.Locations[1].Quota = ptr.To(resource.MustParse("3Gi"))

			ytBuilder.WithAdminUser()
			ytBuilder.WithOverrides()
			ytBuilder.Overrides.Data["ytserver-all.yaml"] = `overrides_all_yaml: true`
			ytBuilder.Overrides.Data["ytserver-all.yson"] = `{overrides_all_yson=%true}`
			ytBuilder.Overrides.Data["client.yson"] = `{overrides_client_yson=%true}`
			ytBuilder.Overrides.Data["header-cluster-initialization.sh"] = "# HEADER\n"
			ytBuilder.Overrides.Data["footer-cluster-initialization.sh"] = "# FOOTER\n"
			ytBuilder.WithSecondaryMaster()
			ytBuilder.WithMasterCaches()
			ytBuilder.WithRPCProxies()
			ytBuilder.WithDataNodes()
			ytBuilder.WithTabletNodes()
			// Do not bootstrap tablet cell bundles.
			ytsaurus.Spec.TabletNodes[0].MinReadyInstanceCount = ptr.To(int32(0))
			ytsaurus.Spec.TabletNodes[0].TabletCellSlots = ptr.To(5)
			ytBuilder.WithScheduler()
			ytBuilder.WithControllerAgents()
			ytBuilder.WithExecNodes()
			ytBuilder.ImagePullSecret = &corev1.LocalObjectReference{Name: "image-pull-secret"}
			ytBuilder.CRIService = ptr.To(ytv1.CRIServiceCRIO)
			ytBuilder.WithCRIJobEnvironment()
			ytsaurus.Spec.ExecNodes[0].JobEnvironment.CRI.EntrypointWrapper = []string{"wrapper"}
			ytBuilder.WithNRIPlugins()
			ytsaurus.Spec.ExecNodes[0].JobNetwork = &ytv1.JobNetworkSpec{
				NetworkCapacity: ptr.To(int64(1000)),
				StartPort:       ptr.To(29000),
				PortCount:       ptr.To(1000),
			}
			ytsaurus.Spec.ExecNodes[0].Resources.Requests = ytsaurus.Spec.ExecNodes[0].Resources.Limits.DeepCopy()
			ytsaurus.Spec.ExecNodes[0].JobResources.Requests = ytsaurus.Spec.ExecNodes[0].JobResources.Limits.DeepCopy()
			ytBuilder.WithStrawberryController()
			ytBuilder.WithQueueAgent()
			ytBuilder.Images.QueryTracker = "localhost/query-tracker:0.6.0"
			ytBuilder.WithQueryTracker()
			ytBuilder.WithYqlAgent()
			ytBuilder.WithoutYqlUdf()
			ytBuilder.WithYqlAgentDQ()
			ytBuilder.WithHydraPersistenceUploader()
			ytBuilder.WithTimbertruck()
			// Timbertruck delivery requires a logs location and at least one structured logger
			// (see resolveTimbertruckDelivery); add them so the master actually gets a sidecar.
			masterLogs := apihelpers.FindFirstLocation(ytsaurus.Spec.PrimaryMasters.Locations, ytv1.LocationTypeLogs)
			Expect(masterLogs).ToNot(BeNil())
			masterLogs.LowWatermark = ptr.To(resource.MustParse("123M"))
			ytsaurus.Spec.PrimaryMasters.InstanceSpec.Volumes = append(
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.Volumes,
				ytv1.Volume{
					Name: "logs",
					VolumeSource: ytv1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			)
			ytsaurus.Spec.PrimaryMasters.InstanceSpec.VolumeMounts = append(
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.VolumeMounts,
				corev1.VolumeMount{
					Name:      "logs",
					MountPath: "/yt/logs",
				},
			)
			ytsaurus.Spec.PrimaryMasters.InstanceSpec.StructuredLoggers = append(
				ytsaurus.Spec.PrimaryMasters.InstanceSpec.StructuredLoggers,
				ytv1.StructuredLoggerSpec{
					Category: ptr.To("Access"),
					BaseLoggerSpec: ytv1.BaseLoggerSpec{
						Name:   "access",
						Format: ytv1.LogFormatJson,
					},
				},
			)
			ytBuilder.WithUI()
			ytBuilder.WithAllClusterFeatures()
			ytBuilder.WithAllGlobalPodOptions()
			ytBuilder.WithAllInstancePodOptions(&ytsaurus.Spec.PrimaryMasters.InstanceSpec)
			ytBuilder.WithNativeTransportTLS("native-server-cert", "native-client-cert")
			ytBuilder.WithHTTPSProxies("https-server-cert", false)
			ytBuilder.WithJobHTTPSCertificate("ytsaurus-job-https-cert")
		})
		It("Test", func(ctx context.Context) {})
		AfterEach(func() {
			By("Checking exec node Guaranteed QoS and fractional init container CPUs", func() {
				Expect(statefulSets).To(HaveKey("end"))
				podSpec := &statefulSets["end"].Spec.Template.Spec
				for _, container := range slices.Concat(podSpec.Containers, podSpec.InitContainers) {
					for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
						request := container.Resources.Requests[name]
						limit := container.Resources.Limits[name]
						Expect(request.Sign()).To(Equal(1), "%s %s request must be positive for Guaranteed QoS", container.Name, name)
						Expect(request.Equal(limit)).To(BeTrueBecause("%s %s request must equal its limit for Guaranteed QoS", container.Name, name))
					}
				}
				Expect(podSpec.InitContainers).ToNot(BeEmpty())
				for _, container := range podSpec.InitContainers {
					Expect(container.Resources.Requests.Cpu().MilliValue()%1000).ToNot(BeZero(), "%s CPU request must be fractional", container.Name)
					Expect(container.Resources.Limits.Cpu().MilliValue()%1000).ToNot(BeZero(), "%s CPU limit must be fractional", container.Name)
				}
			})
			for _, sts := range statefulSets {
				log.Info("sts", "name", sts.Name)
				podSpec := &sts.Spec.Template.Spec
				Expect(podSpec.ImagePullSecrets).To(Equal(ytsaurus.Spec.ImagePullSecrets))
				options := &ytsaurus.Spec.PodSpec
				for k, v := range options.PodAnnotations {
					Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue(k, v))
				}
				for k, v := range options.PodLabels {
					Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(k, v))
				}
				if sts.Name == "ms" {
					options = &ytsaurus.Spec.PrimaryMasters.PodSpec
					for k, v := range options.PodAnnotations {
						Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue(k, v))
					}
					for k, v := range options.PodLabels {
						Expect(sts.Spec.Template.Labels).To(HaveKeyWithValue(k, v))
					}
				}
				Expect(podSpec.Tolerations).To(Equal(options.Tolerations))
				Expect(podSpec.NodeSelector).To(Equal(options.NodeSelector))
				Expect(podSpec.RuntimeClassName).To(BeEquivalentTo(options.RuntimeClassName))
				Expect(podSpec.TerminationGracePeriodSeconds).To(BeEquivalentTo(options.TerminationGracePeriodSeconds))
				Expect(&podSpec.HostNetwork).To(BeEquivalentTo(options.HostNetwork))
				Expect(podSpec.SetHostnameAsFQDN).To(BeEquivalentTo(options.SetHostnameAsFQDN))
				Expect(&podSpec.DNSPolicy).To(BeEquivalentTo(options.DNSPolicy))
				Expect(podSpec.DNSConfig).To(BeEquivalentTo(options.DNSConfig))
			}
			for _, job := range jobs {
				log.Info("job", "name", job.Name)
				podSpec := &job.Spec.Template.Spec
				Expect(podSpec.ImagePullSecrets).To(Equal(ytsaurus.Spec.ImagePullSecrets))
				options := &ytsaurus.Spec.PodSpec
				if strings.HasPrefix(job.Name, "yt-master-") || strings.HasPrefix(job.Name, "yt-client-") {
					options = &ytsaurus.Spec.PrimaryMasters.PodSpec
				}
				Expect(podSpec.Tolerations).To(Equal(options.Tolerations))
				Expect(podSpec.NodeSelector).To(Equal(options.NodeSelector))
				Expect(podSpec.RuntimeClassName).To(BeNil())
				Expect(podSpec.TerminationGracePeriodSeconds).To(BeNil())
				Expect(&podSpec.HostNetwork).To(BeEquivalentTo(options.HostNetwork))
				Expect(podSpec.SetHostnameAsFQDN).To(BeEquivalentTo(options.SetHostnameAsFQDN))
				Expect(&podSpec.DNSPolicy).To(BeEquivalentTo(options.DNSPolicy))
				Expect(podSpec.DNSConfig).To(BeEquivalentTo(options.DNSConfig))
			}
		})
		Context("Zero-diff", func() {
			BeforeAll(func(ctx context.Context) {
				Expect(k8sClient.Update(ctx, ytsaurus)).To(Succeed())
				Expect(ytsaurus.Generation).To(Equal(int64(2)))
			})
			It("Test", func(ctx context.Context) {})
		})
	})

	Context("Master cells maintenance", func() {
		BeforeEach(func() {
			ytsaurus.Spec.ClusterMaintenance = &ytv1.ClusterMaintenance{
				Shutdown: ytv1.ClusterShutdownExceptMasters,
			}
			ytBuilder.WithSecondaryMaster()
		})
		It("Test", func(ctx context.Context) {})
		AfterEach(func() {
			Expect(ytsaurus).To(HaveField("Status.State", Equal(ytv1.ClusterStateMaintenance)))
			for _, sts := range statefulSets {
				replicas := int32(0)
				if sts.Labels["app.kubernetes.io/name"] == "yt-master" {
					replicas = 1
				}
				Expect(sts.Spec.Replicas).To(HaveValue(Equal(replicas)), "replicas for sts %v", sts.Name)
			}
		})
	})

	Context("Master cell roles", func() {
		BeforeEach(func() {
			// Primary master cell with explicit default roles.
			ytsaurus.Spec.PrimaryMasters.Roles = ptr.To(ytv1.GetMasterCellRoles(nil, true, true))
			// Secondary master cells with:
			// - implicit default roles
			// - explicit default roles
			// - explicit empty roles
			ytBuilder.WithSecondaryMaster().Roles = nil
			ytBuilder.WithSecondaryMaster().Roles = ptr.To(ytv1.GetMasterCellRoles(nil, false, true))
			ytBuilder.WithSecondaryMaster().Roles = ptr.To([]ytv1.MasterCellRole{})
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With job proxy logs", func() {
		BeforeEach(func() {
			ytBuilder.WithExecNodes()
			ytBuilder.WithJobProxyLogs()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI job environment", func() {
		BeforeEach(func() {
			ytBuilder.WithExecNodes()
			ytBuilder.WithCRIJobEnvironment()
			ytBuilder.WithNRIPlugins()
			ytBuilder.WithOverrides()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI job environment - Cgroup-v1", func() {
		BeforeEach(func() {
			ytBuilder.WithExecNodes()
			ytBuilder.CgroupV1 = true
			ytBuilder.WithCRIJobEnvironment()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI job environment - CRI-O", Label("crio"), func() {
		BeforeEach(func() {
			ytBuilder.CRIService = ptr.To(ytv1.CRIServiceCRIO)
			ytBuilder.ImagePullSecret = &corev1.LocalObjectReference{Name: "image-pull-secret"}
			ytBuilder.WithExecNodes()
			ytBuilder.WithCRIJobEnvironment()
			ytBuilder.WithNRIPlugins()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI and NVIDIA container runtime", func() {
		BeforeEach(func() {
			ytBuilder.WithExecNodes()
			ytBuilder.WithCRIJobEnvironment()
			ytBuilder.WithNvidiaContainerRuntime()
			ytBuilder.WithOverrides()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI and NVIDIA container runtime - CRI-O", Label("crio"), func() {
		BeforeEach(func() {
			ytBuilder.CRIService = ptr.To(ytv1.CRIServiceCRIO)
			ytBuilder.WithExecNodes()
			ytBuilder.WithCRIJobEnvironment()
			ytBuilder.WithNvidiaContainerRuntime()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CRI and METAX container runtime", func() {
		BeforeEach(func() {
			ytBuilder.WithExecNodes()
			ytBuilder.WithCRIJobEnvironment()
			ytBuilder.WithMetaxContainerRuntime()
			ytBuilder.WithOverrides()
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With CHYT", Label("chyt"), func() {
		BeforeEach(func(ctx context.Context) {
			chyt := ytBuilder.CreateChyt()
			Expect(k8sClient.Create(ctx, chyt)).To(Succeed())
			controllerObjects = append(controllerObjects, chyt)
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With SPYT", Label("spyt"), func() {
		BeforeEach(func(ctx context.Context) {
			spyt := ytBuilder.CreateSpyt()
			spyt.Spec.Image = "ghcr.io/ytsaurus/spyt:2.11.2"
			spyt.Spec.SparkVersions = []string{"3.5.9", "4.2.1"}
			Expect(k8sClient.Create(ctx, spyt)).To(Succeed())
			controllerObjects = append(controllerObjects, spyt)
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("With non-default medium", func() {
		BeforeEach(func() {
			ytsaurus.Spec.ClusterFeatures.DefaultPrimaryMedium = ptr.To("store")
			ytBuilder.WithDataNodes()
			ytsaurus.Spec.DataNodes[0].Locations[0].Medium = "store"
			ytBuilder.WithExecNodes()
			ytsaurus.Spec.ExecNodes[0].Locations[0].Medium = "cache"
			ytsaurus.Spec.ExecNodes[0].Locations[1].Medium = "slot"
		})
		It("Test", func(ctx context.Context) {})
	})

	Context("Remote", func() {
		BeforeEach(func(ctx context.Context) {
			ytsaurus = nil

			ytBuilder.WithMasterCaches()
			remoteYtsaurus := ytBuilder.CreateRemoteYtsaurus()
			Expect(k8sClient.Create(ctx, remoteYtsaurus)).To(Succeed())
		})

		Context("Exec nodes", func() {
			BeforeEach(func(ctx context.Context) {
				execNodes := ytBuilder.CreateRemoteExecNodes()
				execNodes.Spec.JobHTTPSCertificateSecret = &corev1.LocalObjectReference{Name: "ytsaurus-job-https-cert"}
				Expect(k8sClient.Create(ctx, execNodes)).To(Succeed())
				controllerObjects = append(controllerObjects, execNodes)
			})
			It("Test", func(ctx context.Context) {})
		})

		Context("Data nodes", func() {
			BeforeEach(func(ctx context.Context) {
				dataNodes := ytBuilder.CreateRemoteDataNodes()
				Expect(k8sClient.Create(ctx, dataNodes)).To(Succeed())
				controllerObjects = append(controllerObjects, dataNodes)
			})
			It("Test", func(ctx context.Context) {})
		})

		Context("Tablet nodes", func() {
			BeforeEach(func(ctx context.Context) {
				tabletNodes := ytBuilder.CreateRemoteTabletNodes()
				Expect(k8sClient.Create(ctx, tabletNodes)).To(Succeed())
				controllerObjects = append(controllerObjects, tabletNodes)
			})
			It("Test", func(ctx context.Context) {})
		})

		Context("Offshore data nodes", func() {
			BeforeEach(func(ctx context.Context) {
				offshoreNodes := ytBuilder.CreateOffshoreDataGateways()
				Expect(k8sClient.Create(ctx, offshoreNodes)).To(Succeed())
				controllerObjects = append(controllerObjects, offshoreNodes)
			})
			It("Test", func(ctx context.Context) {})
		})
	})

	Context("With YQL-agent", func() {
		BeforeEach(func() {
			ytBuilder.WithQueryTracker()
			ytBuilder.WithYqlAgent()
		})

		It("Test", func(ctx context.Context) {})

		Context("DQ", func() {
			BeforeEach(func() {
				ytBuilder.WithYqlAgentDQ()
			})
			It("Test", func(ctx context.Context) {})

			Context("with HTTPS-only", func() {
				BeforeEach(func() {
					ytBuilder.WithHTTPSProxies("https-server-cert", true)
					const image = "localhost/query-tracker:0.6.0"
					ytsaurus.Spec.QueryTrackers.Image = ptr.To(image)
					ytsaurus.Spec.YQLAgents.Image = ptr.To(image)
				})
				It("Test", func(ctx context.Context) {})
			})
		})

		Context("Qtworker", func() {
			BeforeEach(func() {
				ytsaurus.Spec.YQLAgents.Qtworker = &ytv1.YQLQtworkerSpec{
					Resources: map[string]corev1.ResourceRequirements{
						"core":   {Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}},
						"forker": {Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}},
					},
				}
			})
			It("Test", func(ctx context.Context) {})

			Context("with token resolver", func() {
				BeforeEach(func() {
					ytsaurus.Spec.YQLAgents.UseTokenResolver = true
				})
				It("Test", func(ctx context.Context) {})
			})
		})

		Context("Token resolver", func() {
			BeforeEach(func() {
				ytsaurus.Spec.YQLAgents.UseTokenResolver = true
			})
			It("Test", func(ctx context.Context) {})
		})
	})
})
