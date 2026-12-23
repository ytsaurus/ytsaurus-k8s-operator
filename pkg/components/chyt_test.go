package components

import (
	"testing"

	"github.com/stretchr/testify/require"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytcluster"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestChytSyncClusterState(t *testing.T) {
	for _, tt := range []struct {
		state   ytv1.ClusterState
		blocked bool
	}{
		{state: ytv1.ClusterStateInitializing, blocked: true},
		{state: ytv1.ClusterStatePreparing, blocked: true},
		{state: ytv1.ClusterStateReconfiguration, blocked: true},
		{state: ytv1.ClusterStateMaintenance, blocked: true},
		{state: ytv1.ClusterStateUpdating, blocked: true},
		{state: ytv1.ClusterStateRunning},
		{state: ytv1.ClusterStateUpdateBlocked},
	} {
		t.Run(string(tt.state), func(t *testing.T) {
			ytsaurus := testutil.BuildMinimalYtsaurus("test", "test-ytsaurus")
			ytsaurus.Status.State = tt.state
			resource := &ytv1.Chyt{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "chyt"}}
			cfgen := ytconfig.NewLocalNodeGenerator(ytcluster.NewCluster(&ytsaurus), resource.Name, "cluster.local")
			chyt := NewChyt(cfgen, apiproxy.NewChyt(resource, nil, nil, nil), &ytsaurus)

			status, err := chyt.Sync(t.Context(), true)
			require.NoError(t, err)
			if tt.blocked {
				require.Equal(t, SyncStatusBlocked, status.SyncStatus)
				require.Empty(t, resource.Status.ReleaseStatus)
			} else {
				require.Equal(t, SyncStatusPending, status.SyncStatus)
				require.Equal(t, ytv1.ChytReleaseStatusCreatingUserSecret, resource.Status.ReleaseStatus)
			}
		})
	}
}
