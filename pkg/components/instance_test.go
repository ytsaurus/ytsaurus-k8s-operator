package components

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
)

type testInstance interface {
	Fetch(ctx context.Context) error
	Sync(ctx context.Context) error
	needUpdate() ComponentStatus
	needSync(updating bool) bool
	syncObservedGeneration(ctx context.Context) error
	removePods(ctx context.Context) error
}

type instanceFixture struct {
	t                 *testing.T
	ctx               context.Context //nolint:containedctx // This is test.
	client            client.Client
	owner             *ytv1.Ytsaurus
	deployment        bool
	configCalls       int
	podCalls          int
	configErr         error
	auxiliary         bool
	auxContent        string
	replicas          int32
	clusterGeneration string
	configContent     string
}

func newInstanceFixture(t *testing.T, deployment bool) *instanceFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, ytv1.AddToScheme(scheme))
	f := &instanceFixture{
		t: t, ctx: context.Background(), deployment: deployment, replicas: 1, configContent: "{value=1;}",
		owner: &ytv1.Ytsaurus{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "test", UID: "owner", Generation: 1},
			Spec:       ytv1.YtsaurusSpec{CommonSpec: ytv1.CommonSpec{CoreImage: "server:old"}},
			Status:     ytv1.YtsaurusStatus{State: ytv1.ClusterStateRunning},
		},
	}
	f.client = fake.NewClientBuilder().WithScheme(scheme).Build()
	instance := f.instance()
	require.NoError(t, instance.Fetch(f.ctx))
	require.NoError(t, instance.Sync(f.ctx))
	f.configCalls, f.podCalls = 0, 0
	return f
}

func (f *instanceFixture) instance() testInstance {
	proxy := apiproxy.NewYtsaurus(f.owner, f.client, record.NewFakeRecorder(1000), f.client.Scheme())
	l := &labeller.Labeller{
		Namespace: "test", ClusterName: "test", ResourceName: "test", ComponentType: consts.DataNodeType, UseShortNames: true,
	}
	generator := ConfigGenerator{
		FileName: "config.yson", Format: ConfigFormatYson,
		Generator: func() ([]byte, error) {
			f.configCalls++
			return []byte(f.configContent), f.configErr
		},
	}
	if f.deployment {
		m := newMicroservice(l, proxy, f.owner.Spec.CoreImage, f.replicas,
			map[string]ConfigGenerator{"config.yson": generator}, "deployment", "service", nil, nil)
		m.configureDeployment = func(d *appsv1.Deployment) {
			f.podCalls++
			d.Spec.Template.Spec.Containers[0].Name = "service"
			d.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "VALUE", Value: f.owner.Spec.ExtraPodAnnotations["value"]}}
		}
		return m
	}
	s := newServer(l, proxy, &ytv1.InstanceSpec{InstanceCount: f.replicas}, "ytserver", []ConfigGenerator{generator}, nil, 10000)
	s.clusterGeneration = f.clusterGeneration
	s.configureStatefulSet = func(ss *appsv1.StatefulSet) error {
		f.podCalls++
		metav1.SetMetaDataAnnotation(&ss.Spec.Template.ObjectMeta, "test.example/value", f.owner.Spec.ExtraPodAnnotations["value"])
		return nil
	}
	if f.auxiliary {
		s.instanceConfigs = append(s.instanceConfigs, NewConfigMapBuilder(l, proxy, "auxiliary", f.owner.Spec.ConfigOverrides,
			ConfigGenerator{FileName: "auxiliary.yson", Format: ConfigFormatYson, Generator: func() ([]byte, error) {
				return []byte(f.auxContent), nil
			}}))
	}
	return s
}

func (f *instanceFixture) fetched() testInstance {
	f.t.Helper()
	instance := f.instance()
	require.NoError(f.t, instance.Fetch(f.ctx))
	return instance
}

func (f *instanceFixture) workload() client.Object {
	f.t.Helper()
	var object client.Object = &appsv1.StatefulSet{}
	name := "dnd"
	if f.deployment {
		object, name = &appsv1.Deployment{}, "deployment"
	}
	require.NoError(f.t, f.client.Get(f.ctx, types.NamespacedName{Namespace: "test", Name: name}, object))
	return object
}

func instanceTemplate(object client.Object) corev1.PodTemplateSpec {
	switch object := object.(type) {
	case *appsv1.StatefulSet:
		return object.Spec.Template
	case *appsv1.Deployment:
		return object.Spec.Template
	default:
		panic("unexpected workload")
	}
}

func TestInstanceObservedGeneration(t *testing.T) {
	for _, deployment := range []bool{false, true} {
		name := "StatefulSet"
		if deployment {
			name = "Deployment"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("matching generation skips resource construction", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsReady())
				require.False(t, instance.needSync(false))
				require.Zero(t, f.configCalls)
				require.Zero(t, f.podCalls)
			})
			t.Run("equal hashes acknowledge an unrelated change", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				before := f.workload()
				f.owner.Generation++
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsReady())
				require.NoError(t, instance.syncObservedGeneration(f.ctx))
				require.Equal(t, 1, f.podCalls, "preparation must be reusable across decision and sync")
				after := f.workload()
				require.Equal(t, "2", after.GetAnnotations()[consts.ObservedGenerationAnnotationName])
				require.Equal(t, before.GetAnnotations()[consts.InstanceHashAnnotationName], after.GetAnnotations()[consts.InstanceHashAnnotationName])
				require.Equal(t, instanceTemplate(before), instanceTemplate(after))
				f.configCalls, f.podCalls = 0, 0
				require.True(t, f.fetched().needUpdate().IsReady())
				require.Zero(t, f.configCalls)
				require.Zero(t, f.podCalls)
			})
			t.Run("final pod configuration changes require an update", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				f.owner.Generation++
				f.owner.Spec.ExtraPodAnnotations = map[string]string{"value": "new"}
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsNeedUpdate())
				require.False(t, instance.needSync(false))
				require.True(t, instance.needSync(true))
				require.Equal(t, 1, f.podCalls)
			})
			t.Run("missing hashes require an update", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				object := f.workload()
				delete(object.GetAnnotations(), consts.InstanceHashAnnotationName)
				require.NoError(t, f.client.Update(f.ctx, object))
				require.True(t, f.fetched().needUpdate().IsNeedUpdate())
			})
			t.Run("manual template edits are preserved until the instance hash is removed", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				object := f.workload()
				switch object := object.(type) {
				case *appsv1.StatefulSet:
					object.Spec.Template.Spec.Containers[0].Image = "manual:experiment"
				case *appsv1.Deployment:
					object.Spec.Template.Spec.Containers[0].Image = "manual:experiment"
				}
				require.NoError(t, f.client.Update(f.ctx, object))
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsReady())
				require.False(t, instance.needSync(false))
				require.Equal(t, "manual:experiment", instanceTemplate(f.workload()).Spec.Containers[0].Image)
				require.Zero(t, f.configCalls)
				require.Zero(t, f.podCalls)

				delete(object.GetAnnotations(), consts.InstanceHashAnnotationName)
				require.NoError(t, f.client.Update(f.ctx, object))
				instance = f.fetched()
				require.True(t, instance.needUpdate().IsNeedUpdate())
				f.owner.Status.State = ytv1.ClusterStateUpdating
				require.NoError(t, instance.Sync(f.ctx))
				require.Equal(t, f.owner.Spec.CoreImage, instanceTemplate(f.workload()).Spec.Containers[0].Image)
				require.True(t, f.fetched().needUpdate().IsReady())
			})
			t.Run("blocked scaling preserves the pending generation", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				before := f.workload()
				f.owner.Generation++
				f.owner.Spec.ExtraPodAnnotations = map[string]string{"value": "new"}
				f.replicas++
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsNeedUpdate())
				require.True(t, instance.needSync(false))
				require.NoError(t, instance.Sync(f.ctx))
				after := f.workload()
				before.GetAnnotations()[consts.ObservedGenerationAnnotationName] = ""
				require.Equal(t, before.GetAnnotations(), after.GetAnnotations())
				require.Equal(t, instanceTemplate(before), instanceTemplate(after))
				switch after := after.(type) {
				case *appsv1.StatefulSet:
					require.Equal(t, f.replicas, ptr.Deref(after.Spec.Replicas, 1))
				case *appsv1.Deployment:
					require.Equal(t, f.replicas, ptr.Deref(after.Spec.Replicas, 1))
				}
				require.True(t, f.fetched().needUpdate().IsNeedUpdate())
			})
			t.Run("image updates synchronize at zero replicas", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				f.replicas = 0
				require.NoError(t, f.fetched().Sync(f.ctx))
				f.owner.Generation++
				f.owner.Spec.CoreImage = "server:new"
				f.owner.Status.State = ytv1.ClusterStateUpdating
				instance := f.fetched()
				require.True(t, instance.needUpdate().IsNeedUpdate())
				require.True(t, instance.needSync(true))
				require.NoError(t, instance.Sync(f.ctx))
				require.True(t, f.fetched().needUpdate().IsReady())
			})
			t.Run("generation errors block synchronization", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				f.owner.Generation++
				f.configErr = errors.New("config generation failed")
				instance := f.fetched()
				require.Equal(t, SyncStatusBlocked, instance.needUpdate().SyncStatus)
				require.ErrorIs(t, instance.Sync(f.ctx), f.configErr)
				require.Equal(t, "1", f.workload().GetAnnotations()[consts.ObservedGenerationAnnotationName])
			})
			for _, changesInstance := range []bool{false, true} {
				name := "unrelated overrides acknowledge their version"
				if changesInstance {
					name = "override changes invalidate a matching generation"
				}
				t.Run(name, func(t *testing.T) {
					f := newInstanceFixture(t, deployment)
					overrides := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "overrides", Namespace: "test"}}
					require.NoError(t, f.client.Create(f.ctx, overrides))
					f.owner.Spec.ConfigOverrides = &corev1.LocalObjectReference{Name: overrides.Name}
					f.owner.Generation++
					require.NoError(t, f.fetched().syncObservedGeneration(f.ctx))
					f.configCalls, f.podCalls = 0, 0
					overrides.Data = map[string]string{"unused.yson": "{value=2;}"}
					if changesInstance {
						overrides.Data = map[string]string{"config.yson": "{value=2;}"}
					}
					require.NoError(t, f.client.Update(f.ctx, overrides))
					instance := f.fetched()
					require.Equal(t, changesInstance, instance.needUpdate().IsNeedUpdate())
					require.Equal(t, 1, f.podCalls)
					if !changesInstance {
						require.NoError(t, instance.syncObservedGeneration(f.ctx))
						f.configCalls, f.podCalls = 0, 0
						require.True(t, f.fetched().needUpdate().IsReady())
						require.Zero(t, f.configCalls)
						require.Zero(t, f.podCalls)
					}
				})
			}
			t.Run("bulk removal preserves the pending update", func(t *testing.T) {
				f := newInstanceFixture(t, deployment)
				before := f.workload()
				f.owner.Generation++
				f.owner.Spec.CoreImage = "server:new"
				instance := f.fetched()
				require.NoError(t, instance.removePods(f.ctx))
				after := f.workload()
				before.GetAnnotations()[consts.ObservedGenerationAnnotationName] = ""
				require.Equal(t, before.GetAnnotations(), after.GetAnnotations())
				require.Equal(t, instanceTemplate(before), instanceTemplate(after))
				f.owner.Status.State = ytv1.ClusterStateUpdating
				instance = f.fetched()
				require.True(t, instance.needUpdate().IsNeedUpdate())
				require.NoError(t, instance.Sync(f.ctx))
				require.True(t, f.fetched().needUpdate().IsReady())
				require.Equal(t, "server:new", instanceTemplate(f.workload()).Spec.Containers[0].Image)
			})
		})
	}
}

func TestInstanceServiceRepairPreservesPendingUpdate(t *testing.T) {
	for _, serviceKind := range []string{"headless", "monitoring", "deployment"} {
		t.Run(serviceKind, func(t *testing.T) {
			f := newInstanceFixture(t, serviceKind == "deployment")
			before := f.workload()
			instance := f.fetched()
			var service client.Object
			var config *ConfigMapBuilder
			switch instance := instance.(type) {
			case *serverImpl:
				service = instance.headlessService.OldObject()
				if serviceKind == "monitoring" {
					service = instance.monitoringService.OldObject()
				}
				config = instance.configs
			case *microserviceImpl:
				service = instance.service.OldObject()
				config = instance.configs
			}
			beforeConfig := config.configMap.OldObject().DeepCopy()
			require.NoError(t, f.client.Delete(f.ctx, service))
			f.owner.Generation++
			f.owner.Spec.CoreImage = "server:new"
			f.configContent = "{value=2;}"
			instance = f.fetched()
			require.Equal(t, SyncStatusPending, instance.needUpdate().SyncStatus)
			require.True(t, instance.needSync(false))
			require.NoError(t, instance.Sync(f.ctx))

			after := f.workload()
			require.Equal(t, instanceTemplate(before), instanceTemplate(after), "repairing a Service must preserve the deployed template")
			require.Equal(t, before.GetAnnotations()[consts.InstanceHashAnnotationName], after.GetAnnotations()[consts.InstanceHashAnnotationName])
			require.Empty(t, after.GetAnnotations()[consts.ObservedGenerationAnnotationName])
			require.NoError(t, f.client.Get(f.ctx, client.ObjectKeyFromObject(service), &corev1.Service{}))
			var afterConfig corev1.ConfigMap
			require.NoError(t, f.client.Get(f.ctx, client.ObjectKeyFromObject(beforeConfig), &afterConfig))
			require.Equal(t, beforeConfig.Data, afterConfig.Data)
			require.True(t, f.fetched().needUpdate().IsNeedUpdate(), "the instance update must remain pending after the repair")
		})
	}
}

func TestAuxiliaryInstanceConfigRequiresRestart(t *testing.T) {
	f := newInstanceFixture(t, false)
	f.auxiliary, f.auxContent = true, "{value=1;}"
	f.owner.Status.State = ytv1.ClusterStateUpdating
	require.NoError(t, f.fetched().Sync(f.ctx))
	before := instanceTemplate(f.workload())
	f.auxContent = "{value=2;}"
	f.owner.Generation++
	instance := f.fetched()
	require.True(t, instance.needUpdate().IsNeedUpdate())
	require.NoError(t, instance.Sync(f.ctx))
	require.NotEqual(t, before.Annotations[consts.ConfigHashAnnotationName], instanceTemplate(f.workload()).Annotations[consts.ConfigHashAnnotationName])
}

func TestInstanceClusterGeneration(t *testing.T) {
	f := newInstanceFixture(t, false)
	f.clusterGeneration = "1"
	require.NoError(t, f.fetched().syncObservedGeneration(f.ctx))
	require.Equal(t, "1", f.workload().GetAnnotations()[consts.ClusterGenerationAnnotationName])
	f.configCalls, f.podCalls = 0, 0
	require.True(t, f.fetched().needUpdate().IsReady())
	require.Zero(t, f.configCalls)
	f.clusterGeneration = "2"
	f.configContent = "{value=2;}"
	require.True(t, f.fetched().needUpdate().IsNeedUpdate(), "a remote connection change must invalidate the owner's generation fast path")
}

func TestInstanceGenerationWithSharedConfig(t *testing.T) {
	f := newInstanceFixture(t, false)
	server := f.fetched().(*serverImpl)
	var config corev1.ConfigMap
	key := types.NamespacedName{Namespace: "test", Name: server.configs.GetConfigMapName()}
	require.NoError(t, f.client.Get(f.ctx, key, &config))
	config.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: ytv1.GroupVersion.String(), Kind: "Ytsaurus", Name: "other", UID: "other", Controller: ptr.To(true),
	}}
	require.NoError(t, f.client.Update(f.ctx, &config))
	f.owner.Generation++
	require.NoError(t, f.fetched().syncObservedGeneration(f.ctx))
	f.configCalls, f.podCalls = 0, 0
	require.True(t, f.fetched().needUpdate().IsReady())
	require.Zero(t, f.configCalls)
	require.NoError(t, f.client.Get(f.ctx, key, &config))
	require.Equal(t, types.UID("other"), metav1.GetControllerOf(&config).UID)
}
