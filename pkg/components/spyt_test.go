package components

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.ytsaurus.tech/yt/go/yson"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/testutil"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytcluster"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

func TestSpytSyncClusterState(t *testing.T) {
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
			resource := &ytv1.Spyt{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "spyt"}}
			cfgen := ytconfig.NewLocalNodeGenerator(ytcluster.NewCluster(&ytsaurus), resource.Name, "cluster.local")
			spyt := NewSpyt(cfgen, apiproxy.NewSpyt(resource, nil, nil, nil), &ytsaurus)

			status, err := spyt.Sync(t.Context(), true)
			require.NoError(t, err)
			if tt.blocked {
				require.Equal(t, SyncStatusBlocked, status.SyncStatus)
				require.Empty(t, resource.Status.ReleaseStatus)
			} else {
				require.Equal(t, SyncStatusPending, status.SyncStatus)
				require.Equal(t, ytv1.SpytReleaseStatusCreatingUserSecret, resource.Status.ReleaseStatus)
			}
		})
	}
}

func TestSpytQueryTrackerDynamicConfig(t *testing.T) {
	spyt := &Spyt{
		labeller: &labeller.Labeller{ClusterName: "minisaurus"},
		spyt: apiproxy.NewSpyt(&ytv1.Spyt{Spec: ytv1.SpytSpec{
			Image:         "ghcr.io/ytsaurus/spyt:2.11.2",
			SparkVersions: []string{"3.5.9", "4.2.1"},
		}}, nil, nil, nil),
	}
	command, err := spyt.buildQueryTrackerDynamicConfigCommand()
	require.NoError(t, err)
	_, configYson, found := strings.Cut(command, "/usr/bin/yt set -r //sys/query_tracker/config/query_tracker/spyt_engine '")
	require.True(t, found)
	require.True(t, strings.HasSuffix(configYson, "'"))

	var config struct {
		DefaultCluster string `yson:"default_cluster"`
		SparkVersion   string `yson:"spark_version"`
		SpytVersion    string `yson:"spyt_version"`
		ProxyConfig    struct {
			Clusters        []string       `yson:"clusters"`
			DefaultSettings map[string]any `yson:"default_settings"`
		} `yson:"proxy_config"`
	}
	require.NoError(t, yson.Unmarshal([]byte(strings.TrimSuffix(configYson, "'")), &config))
	require.Equal(t, "minisaurus", config.DefaultCluster)
	require.Equal(t, "3.5.9", config.SparkVersion)
	require.Equal(t, "2.11.2", config.SpytVersion)
	require.Equal(t, []string{"minisaurus"}, config.ProxyConfig.Clusters)
	require.NotContains(t, config.ProxyConfig.DefaultSettings, "spark_conf")
}

func TestSpytQueryTrackerDynamicConfigGuards(t *testing.T) {
	for _, tt := range []struct {
		name          string
		image         string
		sparkVersions []string
	}{
		{name: "no versions", image: "spyt:2.11.2"},
		{name: "no image tag", image: "spyt", sparkVersions: []string{"3.5.9"}},
		{name: "no image", sparkVersions: []string{"3.5.9"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spyt := &Spyt{spyt: apiproxy.NewSpyt(&ytv1.Spyt{Spec: ytv1.SpytSpec{
				Image: tt.image, SparkVersions: tt.sparkVersions,
			}}, nil, nil, nil)}
			command, err := spyt.buildQueryTrackerDynamicConfigCommand()
			require.NoError(t, err)
			require.Empty(t, command)
		})
	}
}
