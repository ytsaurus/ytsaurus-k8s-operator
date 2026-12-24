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

func TestUIBuildDeploymentResources(t *testing.T) {
	tests := []struct {
		name              string
		resources         corev1.ResourceRequirements
		wantInitResources corev1.ResourceRequirements
	}{
		{
			name: "guaranteed integer CPU adjusts init container CPU",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
			wantInitResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1999m"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1999m"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		},
		{
			name: "burstable resources copied as-is",
			resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
			wantInitResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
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
			ytsaurus.Spec.UI = &ytv1.UISpec{
				Image:         ptr.To("ui:latest"),
				InstanceCount: 1,
				Resources:     *tt.resources.DeepCopy(),
			}
			originalResources := ytsaurus.Spec.UI.Resources.DeepCopy()

			cfgen := ytconfig.NewGenerator(&ytsaurus, "cluster.local")
			proxy := apiproxy.NewYtsaurus(&ytsaurus, nil, nil, nil)
			ui := NewUI(cfgen, proxy, nil)
			ui.configureDeployment(ui.microservice.buildDeployment())

			podSpec := ui.microservice.buildDeployment().Spec.Template.Spec
			require.Len(t, podSpec.Containers, 1)
			require.Len(t, podSpec.InitContainers, 1)
			require.True(t, equality.Semantic.DeepEqual(*originalResources, podSpec.Containers[0].Resources))
			require.True(t, equality.Semantic.DeepEqual(tt.wantInitResources, podSpec.InitContainers[0].Resources))
			require.True(t, equality.Semantic.DeepEqual(*originalResources, ytsaurus.Spec.UI.Resources))
		})
	}
}
