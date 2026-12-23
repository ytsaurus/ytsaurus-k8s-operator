package controllers

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

var _ = Describe("Ignored resources", func() {
	otherInstance := metav1.ObjectMeta{
		Namespace: "test-ignored",
		Name:      "test",
		Labels:    map[string]string{consts.YTOperatorInstanceLabelName: "other"},
	}

	// NOTE: Referenced clusters do not exist: ignored resources must not cause errors and retries.
	DescribeTable("are not polled",
		func(ctx context.Context, newReconciler func(BaseReconciler) reconcile.Reconciler, object client.Object) {
			scheme := runtime.NewScheme()
			Expect(ytv1.AddToScheme(scheme)).To(Succeed())
			reconciler := newReconciler(BaseReconciler{
				Client:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(object).Build(),
				Scheme:        scheme,
				Recorder:      record.NewFakeRecorder(100),
				ClusterDomain: "cluster.local",
			})
			res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(object)})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
		},
		Entry("Ytsaurus of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler { return &YtsaurusReconciler{BaseReconciler: base} },
			&ytv1.Ytsaurus{ObjectMeta: otherInstance},
		),
		Entry("Ytsaurus with isManaged=false",
			func(base BaseReconciler) reconcile.Reconciler { return &YtsaurusReconciler{BaseReconciler: base} },
			&ytv1.Ytsaurus{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test-ignored", Name: "test"},
				Spec:       ytv1.YtsaurusSpec{IsManaged: ptr.To(false)},
			},
		),
		Entry("Chyt of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler { return &ChytReconciler{BaseReconciler: base} },
			&ytv1.Chyt{ObjectMeta: otherInstance},
		),
		Entry("Spyt of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler { return &SpytReconciler{BaseReconciler: base} },
			&ytv1.Spyt{ObjectMeta: otherInstance},
		),
		Entry("RemoteExecNodes of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler {
				return &RemoteExecNodesReconciler{BaseReconciler: base}
			},
			&ytv1.RemoteExecNodes{ObjectMeta: otherInstance},
		),
		Entry("RemoteDataNodes of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler {
				return &RemoteDataNodesReconciler{BaseReconciler: base}
			},
			&ytv1.RemoteDataNodes{ObjectMeta: otherInstance},
		),
		Entry("RemoteTabletNodes of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler {
				return &RemoteTabletNodesReconciler{BaseReconciler: base}
			},
			&ytv1.RemoteTabletNodes{ObjectMeta: otherInstance},
		),
		Entry("OffshoreDataGateways of other operator instance",
			func(base BaseReconciler) reconcile.Reconciler {
				return &OffshoreDataGatewaysReconciler{BaseReconciler: base}
			},
			&ytv1.OffshoreDataGateways{ObjectMeta: otherInstance},
		),
	)
})
