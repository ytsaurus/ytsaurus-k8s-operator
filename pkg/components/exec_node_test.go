package components

import (
	"testing"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestExecNodeUnisolatedJobResources(t *testing.T) {
	tests := []struct {
		name         string
		nodeRes      corev1.ResourceRequirements
		jobRes       *corev1.ResourceRequirements
		wantRes      corev1.ResourceRequirements
		wantNilReq   bool
		wantNilLimit bool
	}{
		{
			name: "nil node requests with non-nil job requests",
			nodeRes: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
			},
			jobRes: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
			wantRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("6"),
					corev1.ResourceMemory: resource.MustParse("12Gi"),
				},
			},
		},
		{
			name: "nil node limits with non-nil job limits",
			nodeRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
			jobRes: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
			wantRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("3"),
					corev1.ResourceMemory: resource.MustParse("6Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
		},
		{
			name: "both requests nil stays nil",
			nodeRes: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
			},
			jobRes: &corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
			},
			wantRes: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("6"),
					corev1.ResourceMemory: resource.MustParse("12Gi"),
				},
			},
			wantNilReq: true,
		},
		{
			name: "empty node resources with job resources",
			jobRes: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"),
				},
			},
			wantRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"),
				},
			},
			wantNilLimit: true,
		},
		{
			name: "sums overlapping and disjoint resources",
			nodeRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
			},
			jobRes: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:                    resource.MustParse("3"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory:                 resource.MustParse("8Gi"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				},
			},
			wantRes: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:                    resource.MustParse("4"),
					corev1.ResourceMemory:                 resource.MustParse("2Gi"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:                    resource.MustParse("2"),
					corev1.ResourceMemory:                 resource.MustParse("12Gi"),
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ytsaurus := testutil.BuildMinimalYtsaurus("test", "test-ytsaurus")
			execSpec := ytv1.ExecNodesSpec{
				InstanceSpec: ytv1.InstanceSpec{
					InstanceCount: 1,
					Resources:     *tt.nodeRes.DeepCopy(),
				},
				JobResources: tt.jobRes.DeepCopy(),
			}
			originalNodeRes := execSpec.Resources.DeepCopy()
			originalJobRes := execSpec.JobResources.DeepCopy()

			cfgen := ytconfig.NewLocalNodeGenerator(&ytsaurus, ytsaurus.Name, "cluster.local")
			proxy := apiproxy.NewYtsaurus(&ytsaurus, nil, nil, nil)
			en := NewExecNode(cfgen, proxy, nil, execSpec, nil)

			require.NoError(t, en.configureStatefulSet(en.server.buildStatefulSet()))

			podSpec := en.server.buildStatefulSet().Spec.Template.Spec
			require.Len(t, podSpec.Containers, 1)
			got := podSpec.Containers[0].Resources
			require.True(t, equality.Semantic.DeepEqual(tt.wantRes, got), "got %v, want %v", got, tt.wantRes)
			if tt.wantNilReq {
				require.Nil(t, got.Requests)
			}
			if tt.wantNilLimit {
				require.Nil(t, got.Limits)
			}
			require.True(t, equality.Semantic.DeepEqual(*originalNodeRes, execSpec.Resources))
			require.True(t, equality.Semantic.DeepEqual(originalJobRes, execSpec.JobResources))
		})
	}
}
