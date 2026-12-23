package controllers_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/controllers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
)

var _ = Describe("CHYT and SPYT controllers", func() {
	const (
		namespace = "chyt-spyt-watch"
		ownName   = "own"
		otherName = "other"
	)

	var h *testutil.TestHelper

	BeforeEach(func() {
		h = testutil.NewTestHelper(GinkgoTB(), namespace, "..")
		h.Start(func(mgr ctrl.Manager) error {
			baseReconciler := controllers.BaseReconciler{
				ClusterDomain: "cluster.local",
				Client:        mgr.GetClient(),
				Scheme:        mgr.GetScheme(),
				Recorder:      mgr.GetEventRecorderFor("chyt-spyt-controller"),
			}
			if err := (&controllers.ChytReconciler{BaseReconciler: baseReconciler}).SetupWithManager(mgr); err != nil {
				return err
			}
			return (&controllers.SpytReconciler{BaseReconciler: baseReconciler}).SetupWithManager(mgr)
		})
	})

	It("should wait for watch events", func(ctx context.Context) {
		ytsaurus := testutil.BuildMinimalYtsaurus(namespace, ytsaurusName)
		testutil.DeployObject(h, &ytsaurus)
		ytsaurus.Status.State = ytv1.ClusterStatePreparing
		testutil.UpdateObjectStatus(h, &ytsaurus)

		otherLabels := map[string]string{consts.YTOperatorInstanceLabelName: "other"}
		ytsaurusRef := &corev1.LocalObjectReference{Name: ytsaurusName}
		objectMeta := func(name string, labels map[string]string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels}
		}
		ownChyt := &ytv1.Chyt{ObjectMeta: objectMeta(ownName, nil), Spec: ytv1.ChytSpec{Ytsaurus: ytsaurusRef, Image: "chyt"}}
		ownSpyt := &ytv1.Spyt{ObjectMeta: objectMeta(ownName, nil), Spec: ytv1.SpytSpec{Ytsaurus: ytsaurusRef, Image: "spyt"}}
		otherChyt := &ytv1.Chyt{ObjectMeta: objectMeta(otherName, otherLabels), Spec: ytv1.ChytSpec{Ytsaurus: ytsaurusRef, Image: "chyt"}}
		otherSpyt := &ytv1.Spyt{ObjectMeta: objectMeta(otherName, otherLabels), Spec: ytv1.SpytSpec{Ytsaurus: ytsaurusRef, Image: "spyt"}}
		for _, obj := range []client.Object{ownChyt, ownSpyt, otherChyt, otherSpyt} {
			testutil.DeployObject(h, obj)
		}

		releaseStatuses := func(ctx context.Context, chyt *ytv1.Chyt, spyt *ytv1.Spyt) ([]string, error) {
			if err := h.GetK8sClient().Get(ctx, client.ObjectKeyFromObject(chyt), chyt); err != nil {
				return nil, err
			}
			if err := h.GetK8sClient().Get(ctx, client.ObjectKeyFromObject(spyt), spyt); err != nil {
				return nil, err
			}
			return []string{string(chyt.Status.ReleaseStatus), string(spyt.Status.ReleaseStatus)}, nil
		}
		notStarted := HaveEach(BeEmpty())
		finished := Equal([]string{string(ytv1.ChytReleaseStatusFinished), string(ytv1.SpytReleaseStatusFinished)})

		By("Waiting while YTsaurus is not ready to work")
		Consistently(ctx, releaseStatuses, 2*time.Second, 200*time.Millisecond).WithArguments(ownChyt, ownSpyt).Should(notStarted)

		By("Starting release when YTsaurus becomes ready to work")
		ytsaurus.Status.State = ytv1.ClusterStateRunning
		testutil.UpdateObjectStatus(h, &ytsaurus)
		Eventually(ctx, releaseStatuses, 30*time.Second, 200*time.Millisecond).WithArguments(ownChyt, ownSpyt).Should(finished)

		By("Ignoring resources managed by other operator instance")
		Expect(releaseStatuses(ctx, otherChyt, otherSpyt)).To(notStarted)

		By("Starting release when operator instance label is removed")
		otherChyt.Labels = nil
		Expect(h.GetK8sClient().Update(ctx, otherChyt)).To(Succeed())
		otherSpyt.Labels = nil
		Expect(h.GetK8sClient().Update(ctx, otherSpyt)).To(Succeed())
		Eventually(ctx, releaseStatuses, 30*time.Second, 200*time.Millisecond).WithArguments(otherChyt, otherSpyt).Should(finished)
	})
})
