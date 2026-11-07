package ytcluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
)

type testComponentObject struct {
	client.Object
	ytv1.YtsaurusComponentBase
	ytsaurusName string
	spec         ytv1.ComponentSpec
}

func (o *testComponentObject) GetYtsaurusName() string {
	return o.ytsaurusName
}

func (o *testComponentObject) GetComponentSpec() ytv1.ComponentSpec {
	return o.spec
}

func newTestComponentObject(spec ytv1.ComponentSpec) *testComponentObject {
	component := spec.GetComponent()
	return &testComponentObject{
		Object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: "test", Name: component.String(), UID: "uid", Generation: 1,
		}},
		ytsaurusName: "cluster",
		spec:         spec,
	}
}

func TestLinkComponents(t *testing.T) {
	for _, componentType := range []ytv1.ComponentType{
		ytv1.DataNodeType, ytv1.ExecNodeType, ytv1.TabletNodeType, ytv1.HttpProxyType, ytv1.RpcProxyType,
	} {
		t.Run(string(componentType), func(t *testing.T) {
			resource := &ytv1.Ytsaurus{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "cluster"}}
			resource.Spec.DataNodes = []ytv1.DataNodesSpec{{Name: "inline"}}
			resource.Spec.ExecNodes = []ytv1.ExecNodesSpec{{Name: "inline"}}
			resource.Spec.TabletNodes = []ytv1.TabletNodesSpec{{Name: "inline"}}
			resource.Spec.HTTPProxies = []ytv1.HTTPProxiesSpec{{Role: "inline"}}
			resource.Spec.RPCProxies = []ytv1.RPCProxiesSpec{{Role: "inline"}}
			cluster := NewCluster(resource)
			for _, name := range []string{"z", "a"} {
				instance := ytv1.InstanceSpec{InstanceCount: 3}
				specs := map[ytv1.ComponentType]ytv1.ComponentSpec{
					ytv1.DataNodeType:   &ytv1.DataNodesSpec{InstanceSpec: instance, Name: name},
					ytv1.ExecNodeType:   &ytv1.ExecNodesSpec{InstanceSpec: instance, Name: name},
					ytv1.TabletNodeType: &ytv1.TabletNodesSpec{InstanceSpec: instance, Name: name},
					ytv1.HttpProxyType:  &ytv1.HTTPProxiesSpec{InstanceSpec: instance, Role: name},
					ytv1.RpcProxyType:   &ytv1.RPCProxiesSpec{InstanceSpec: instance, Role: name},
				}
				require.NoError(t, cluster.AddComponentObject(newTestComponentObject(specs[componentType])))
			}
			require.NoError(t, cluster.LinkComponents())
			var names []string
			for _, spec := range cluster.GetComponentSpecs() {
				component := spec.GetComponent()
				if component.Type == componentType {
					names = append(names, component.Name)
				}
			}
			require.Equal(t, []string{"inline", "a", "z"}, names)
			for _, name := range []string{"a", "z"} {
				require.Equal(t, 3, cluster.GetInstanceCount(ytv1.Component{Type: componentType, Name: name}))
			}
		})
	}
}

func TestComponentObjectConflicts(t *testing.T) {
	cluster := NewCluster(&ytv1.Ytsaurus{Spec: ytv1.YtsaurusSpec{
		ExecNodes: []ytv1.ExecNodesSpec{{Name: "default"}},
	}})
	require.ErrorContains(t, cluster.AddComponentObject(newTestComponentObject(&ytv1.ExecNodesSpec{})), "duplicate component")
	object := newTestComponentObject(&ytv1.ExecNodesSpec{Name: "attached"})
	require.NoError(t, cluster.AddComponentObject(object))
	require.ErrorContains(t, cluster.AddComponentObject(object), "duplicate component")
}

func TestObservedComponentGenerations(t *testing.T) {
	cluster := NewCluster(&ytv1.Ytsaurus{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "cluster"}})
	require.True(t, cluster.AreComponentGenerationsObserved())
	object := newTestComponentObject(&ytv1.ExecNodesSpec{Name: "attached"})
	require.NoError(t, cluster.AddComponentObject(object))
	require.False(t, cluster.AreComponentGenerationsObserved())
	cluster.UpdateObservedComponentGenerations()
	require.True(t, cluster.AreComponentGenerationsObserved())

	object.SetGeneration(2)
	require.False(t, cluster.AreComponentGenerationsObserved())
	cluster.UpdateObservedComponentGenerations()
	require.True(t, cluster.AreComponentGenerationsObserved())

	object.SetUID("replacement")
	require.False(t, cluster.AreComponentGenerationsObserved())
	cluster.UpdateObservedComponentGenerations()
	require.True(t, cluster.AreComponentGenerationsObserved())

	require.NoError(t, cluster.DeleteComponentObject(object))
	require.False(t, cluster.AreComponentGenerationsObserved())
	cluster.UpdateObservedComponentGenerations()
	require.True(t, cluster.AreComponentGenerationsObserved())
}

func TestGetInstanceCount(t *testing.T) {
	instance := ytv1.InstanceSpec{InstanceCount: 3}
	resource := &ytv1.Ytsaurus{Spec: ytv1.YtsaurusSpec{
		Discovery:            ytv1.DiscoverySpec{InstanceSpec: instance},
		PrimaryMasters:       ytv1.PrimaryMastersSpec{InstanceSpec: instance},
		SecondaryMasters:     []ytv1.SecondaryMastersSpec{{InstanceSpec: instance, CellTag: 2}},
		HTTPProxies:          []ytv1.HTTPProxiesSpec{{InstanceSpec: instance, Role: "default"}},
		RPCProxies:           []ytv1.RPCProxiesSpec{{InstanceSpec: instance, Role: "default"}},
		TCPProxies:           []ytv1.TCPProxiesSpec{{InstanceSpec: instance, Role: "default"}},
		KafkaProxies:         []ytv1.KafkaProxiesSpec{{InstanceSpec: instance, Role: "default"}},
		ExecNodes:            []ytv1.ExecNodesSpec{{InstanceSpec: instance, Name: "exec"}},
		DataNodes:            []ytv1.DataNodesSpec{{InstanceSpec: instance, Name: "data"}},
		TabletNodes:          []ytv1.TabletNodesSpec{{InstanceSpec: instance, Name: "tablet"}},
		MasterCaches:         &ytv1.MasterCachesSpec{InstanceSpec: instance},
		Schedulers:           &ytv1.SchedulersSpec{InstanceSpec: instance},
		ControllerAgents:     &ytv1.ControllerAgentsSpec{InstanceSpec: instance},
		StrawberryController: &ytv1.StrawberryControllerSpec{},
		QueryTrackers:        &ytv1.QueryTrackerSpec{InstanceSpec: instance},
		YQLAgents:            &ytv1.YQLAgentSpec{InstanceSpec: instance},
		QueueAgents:          &ytv1.QueueAgentSpec{InstanceSpec: instance},
		CypressProxies:       &ytv1.CypressProxiesSpec{InstanceSpec: instance},
		BundleController:     &ytv1.BundleControllerSpec{InstanceSpec: instance},
		TabletBalancer:       &ytv1.TabletBalancerSpec{InstanceSpec: instance},
		UI:                   &ytv1.UISpec{InstanceCount: 3},
	}}
	cluster := NewCluster(resource)
	for _, spec := range cluster.GetComponentSpecs() {
		component := spec.GetComponent()
		t.Run(component.String(), func(t *testing.T) {
			expected := 3
			if component.Type == ytv1.StrawberryControllerType {
				expected = 1
			}
			require.Equal(t, expected, cluster.GetInstanceCount(component))
		})
	}

	t.Run("additional specs", func(t *testing.T) {
		nodes := &ytv1.ExecNodesSpec{InstanceSpec: ytv1.InstanceSpec{InstanceCount: 5}, Name: "attached"}
		cluster.ExecNodes = append(cluster.ExecNodes, nodes)
		cluster.Components[nodes.GetComponent()] = nodes
		require.Equal(t, 5, cluster.GetInstanceCount(nodes.GetComponent()))
		nodes.InstanceCount = 7
		require.Equal(t, 7, cluster.GetInstanceCount(nodes.GetComponent()))
	})

	t.Run("unknown component", func(t *testing.T) {
		require.Equal(t, -1, cluster.GetInstanceCount(ytv1.Component{Type: "unknown"}))
		for _, spec := range cluster.GetComponentSpecs() {
			component := spec.GetComponent()
			component.Name = "missing"
			require.Equal(t, -1, cluster.GetInstanceCount(component))
		}
	})

	t.Run("omitted optional specs", func(t *testing.T) {
		empty := NewCluster(&ytv1.Ytsaurus{})
		for _, spec := range cluster.GetComponentSpecs() {
			component := spec.GetComponent()
			require.LessOrEqual(t, empty.GetInstanceCount(component), 0, "component: %v", component)
		}
	})
}
