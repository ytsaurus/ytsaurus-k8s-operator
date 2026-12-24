package components

import (
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestStrawberryControllerBuildDeploymentResources(t *testing.T) {
	tests := []struct {
		name      string
		resources corev1.ResourceRequirements
	}{
		{
			name: "requests and limits",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
		},
		{
			name: "limits only",
			resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("100Mi"),
				},
			},
		},
		{
			name: "empty resources",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ytsaurus := testutil.BuildMinimalYtsaurus("test", "test-ytsaurus")
			ytsaurus.Spec.StrawberryController = &ytv1.StrawberryControllerSpec{
				Image:     ptr.To("strawberry:latest"),
				Resources: *tt.resources.DeepCopy(),
			}
			originalResources := ytsaurus.Spec.StrawberryController.Resources.DeepCopy()

			cfgen := ytconfig.NewGenerator(&ytsaurus, "cluster.local")
			proxy := apiproxy.NewYtsaurus(&ytsaurus, nil, nil, nil)
			strawberry := NewStrawberryController(cfgen, proxy, nil, nil, nil)
			strawberry.configureDeployment(strawberry.microservice.buildDeployment())

			podSpec := strawberry.microservice.buildDeployment().Spec.Template.Spec
			require.Len(t, podSpec.Containers, 1)
			require.True(t, equality.Semantic.DeepEqual(*originalResources, podSpec.Containers[0].Resources))
			require.True(t, equality.Semantic.DeepEqual(*originalResources, ytsaurus.Spec.StrawberryController.Resources))
		})
	}
}
