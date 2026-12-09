package components

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestStrawberryControllerResources(t *testing.T) {
	configured := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("25m"),
			corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("100m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
	}
	for _, tt := range []struct {
		name    string
		initial corev1.ResourceRequirements
		updated corev1.ResourceRequirements
	}{
		{name: "configured resources", initial: configured},
		{name: "omitted resources", updated: configured},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, ytv1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			yt := testutil.BuildMinimalYtsaurus("test", "test")
			yt.Spec.StrawberryController = &ytv1.StrawberryControllerSpec{}
			proxy := apiproxy.NewYtsaurus(&yt, k8sClient, record.NewFakeRecorder(100), scheme)

			syncAndCheck := func(want corev1.ResourceRequirements) {
				yt.Spec.StrawberryController.Resources = *want.DeepCopy()
				controller := NewStrawberryController(ytconfig.NewGenerator(&yt, "cluster.local"), proxy, nil, nil, nil)
				require.NoError(t, controller.Fetch(ctx))
				require.NoError(t, controller.syncComponents(ctx))

				var deployment appsv1.Deployment
				require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{
					Namespace: yt.Namespace,
					Name:      "strawberry-controller",
				}, &deployment))
				require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
				container := deployment.Spec.Template.Spec.Containers[0]
				require.Equal(t, consts.StrawberryContainerName, container.Name)
				require.True(t, equality.Semantic.DeepEqual(want, container.Resources),
					"resources = %v, want %v", container.Resources, want)
			}

			syncAndCheck(tt.initial)
			// Verify the configured resources are also propagated when an
			// existing deployment is synchronized again.
			syncAndCheck(tt.updated)
		})
	}
}
