package controllers

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

var _ = Describe("CHYT and SPYT requeue", func() {
	const (
		namespace    = "test-requeue"
		ytsaurusName = "test-ytsaurus"
		releaseName  = "test-release"
	)

	objectMeta := metav1.ObjectMeta{Namespace: namespace, Name: releaseName}
	ytsaurusRef := &corev1.LocalObjectReference{Name: ytsaurusName}

	DescribeTable("does not poll while YTsaurus is not ready to work",
		func(ctx context.Context, newReconciler func(BaseReconciler) reconcile.Reconciler, object client.Object) {
			ytsaurus := testutil.BuildMinimalYtsaurus(namespace, ytsaurusName)
			ytsaurus.Status.State = ytv1.ClusterStatePreparing

			scheme := runtime.NewScheme()
			Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
			Expect(ytv1.AddToScheme(scheme)).To(Succeed())
			reconciler := newReconciler(BaseReconciler{
				Client:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(object, &ytsaurus).Build(),
				Scheme:        scheme,
				Recorder:      record.NewFakeRecorder(100),
				ClusterDomain: "cluster.local",
			})
			res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(object)})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
		},
		Entry("CHYT",
			func(base BaseReconciler) reconcile.Reconciler { return &ChytReconciler{BaseReconciler: base} },
			&ytv1.Chyt{ObjectMeta: objectMeta, Spec: ytv1.ChytSpec{Ytsaurus: ytsaurusRef}},
		),
		Entry("SPYT",
			func(base BaseReconciler) reconcile.Reconciler { return &SpytReconciler{BaseReconciler: base} },
			&ytv1.Spyt{ObjectMeta: objectMeta, Spec: ytv1.SpytSpec{Ytsaurus: ytsaurusRef}},
		),
	)

	DescribeTable("handles YTsaurus update only when it becomes ready to work",
		func(oldState, newState ytv1.ClusterState, expected bool) {
			oldYtsaurus := &ytv1.Ytsaurus{Status: ytv1.YtsaurusStatus{State: oldState}}
			newYtsaurus := &ytv1.Ytsaurus{Status: ytv1.YtsaurusStatus{State: newState}}
			Expect(ytsaurusReadyToWorkPredicate().Update(event.UpdateEvent{
				ObjectOld: oldYtsaurus,
				ObjectNew: newYtsaurus,
			})).To(Equal(expected))
		},
		Entry("initialized", ytv1.ClusterStatePreparing, ytv1.ClusterStateRunning, true),
		Entry("blocked update", ytv1.ClusterStatePreparing, ytv1.ClusterStateUpdateBlocked, true),
		Entry("still not ready", ytv1.ClusterStateInitializing, ytv1.ClusterStatePreparing, false),
		Entry("still running", ytv1.ClusterStateRunning, ytv1.ClusterStateRunning, false),
		Entry("running to blocked update", ytv1.ClusterStateRunning, ytv1.ClusterStateUpdateBlocked, false),
		Entry("update started", ytv1.ClusterStateRunning, ytv1.ClusterStateUpdating, false),
	)
})
