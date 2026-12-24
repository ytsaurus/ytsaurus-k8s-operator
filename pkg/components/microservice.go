package components

import (
	"context"
	"maps"
	"slices"

	"k8s.io/utils/ptr"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
)

// microservice manages common resources of YTsaurus service component
// that typically is not directly presented in Cypress
// and doesn't use native connection to communicate with the cluster.
// Examples are YT UI and CHYT controller.
type microservice interface {
	resources.Fetchable
	resources.Syncable
	podsManager

	needSync(updating bool) bool
	needUpdate() ComponentStatus
	syncObservedGeneration(ctx context.Context) error

	getImage() string
	getImageHeaterTarget() *ImageHeaterTarget

	getHttpService() *resources.HTTPService
	buildDeployment() *appsv1.Deployment
	buildService() *corev1.Service
}

type microserviceImpl struct {
	image         string
	labeller      *labeller.Labeller
	instanceCount int32
	ytsaurus      *apiproxy.Ytsaurus

	deployment *resources.Deployment
	service    *resources.HTTPService
	configs    *ConfigMapBuilder

	tolerations  []corev1.Toleration
	nodeSelector map[string]string

	builtDeployment     *appsv1.Deployment
	builtService        *corev1.Service
	configureDeployment func(*appsv1.Deployment)
	serviceType         corev1.ServiceType
	prepared            bool
	prepareErr          error
}

func newMicroservice(
	labeller *labeller.Labeller,
	ytsaurus *apiproxy.Ytsaurus,
	image string,
	instanceCount int32,
	generators map[string]ConfigGenerator,
	deploymentName, serviceName string,
	tolerations []corev1.Toleration,
	nodeSelector map[string]string,
) *microserviceImpl {
	configs := NewConfigMapBuilder(
		labeller,
		ytsaurus,
		labeller.GetMainConfigMapName(),
		ytsaurus.GetResource().Spec.ConfigOverrides,
	)

	for _, fileName := range slices.Sorted(maps.Keys(generators)) {
		generator := generators[fileName]
		configs.AddGenerator(fileName, generator.Format, generator.Generator)
	}

	return &microserviceImpl{
		labeller:      labeller,
		image:         image,
		instanceCount: instanceCount,
		ytsaurus:      ytsaurus,
		service: resources.NewHTTPService(
			serviceName,
			nil,
			labeller,
			ytsaurus),
		deployment: resources.NewDeployment(
			deploymentName,
			labeller,
			ytsaurus,
			tolerations,
			nodeSelector,
		),
		configs:      configs,
		serviceType:  corev1.ServiceTypeClusterIP,
		tolerations:  tolerations,
		nodeSelector: nodeSelector,
	}
}

func (m *microserviceImpl) isUpdateBlocked() bool {
	if m.ytsaurus.IsInitializing() || m.ytsaurus.IsUpdating() || !m.deployment.Exists() || !m.configs.Exists() {
		return false
	}
	// Sync has prepared the instance; missing Services must not bypass update restrictions.
	return m.deployment.IsAnnotationChanged(consts.InstanceHashAnnotationName)
}

func (m *microserviceImpl) Sync(ctx context.Context) error {
	if err := m.prepareResources(); err != nil {
		return err
	}
	if m.isUpdateBlocked() {
		old := m.deployment.OldObject()
		d := old.DeepCopy()
		d.Spec.Replicas = ptr.To(m.getInstanceCount())
		metav1.SetMetaDataAnnotation(&d.ObjectMeta, consts.ObservedGenerationAnnotationName, "")
		if err := m.ytsaurus.SyncObject(ctx, old, d); err != nil {
			return err
		}
		return m.service.Sync(ctx)
	}
	return resources.Sync(ctx, m.deployment, m.configs, m.service)
}

func (m *microserviceImpl) prepareResources() error {
	if !m.prepared {
		m.prepared = true
		m.prepareErr = m.buildResources()
	}
	return m.prepareErr
}

func (m *microserviceImpl) buildResources() error {
	cm, err := m.configs.Build()
	if err != nil {
		return err
	}
	d := m.buildDeployment()
	if version := m.configs.overridesMap.ResourceVersion; version != "" {
		metav1.SetMetaDataAnnotation(&d.ObjectMeta, consts.ConfigOverridesVersionAnnotationName, version)
	}
	if m.configureDeployment != nil {
		m.configureDeployment(d)
	}
	_ = m.buildService()
	metav1.SetMetaDataAnnotation(&d.Spec.Template.ObjectMeta, consts.ConfigHashAnnotationName, cm.Annotations[consts.ConfigHashAnnotationName])
	return m.setInstanceHash()
}

func (m *microserviceImpl) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx, m.deployment, m.configs, m.service)
}

func (m *microserviceImpl) Exists() bool {
	return resources.Exists(m.deployment, m.configs, m.service)
}

func (m *microserviceImpl) getInstanceCount() int32 {
	return m.instanceCount
}

func (m *microserviceImpl) setInstanceCount(instanceCount int32) {
	m.instanceCount = instanceCount
	if m.builtDeployment != nil {
		m.builtDeployment.Spec.Replicas = ptr.To(instanceCount)
	}
}

func (m *microserviceImpl) getMinReadyInstanceCount(margin int32) int32 {
	return max(m.getInstanceCount()-margin, 0)
}

func (m *microserviceImpl) listPods(ctx context.Context) ([]corev1.Pod, error) {
	return m.deployment.ListPods(ctx)
}

func (m *microserviceImpl) needSync(updating bool) bool {
	if !m.Exists() || m.deployment.GetReplicas() != m.getInstanceCount() {
		return true
	}
	if m.instanceCurrent() {
		return false
	}
	return !m.needUpdate().IsNeedUpdate() || updating
}

func (m *microserviceImpl) syncObservedGeneration(ctx context.Context) error {
	if m.instanceCurrent() || m.deployment.GetReplicas() != m.getInstanceCount() {
		return nil
	}
	if status := m.needUpdate(); !status.IsReady() {
		return nil
	}
	if err := m.Sync(ctx); err != nil {
		return err
	}
	return m.Fetch(ctx)
}

func (m *microserviceImpl) buildDeployment() *appsv1.Deployment {
	if m.builtDeployment != nil {
		return m.builtDeployment
	}

	return m.rebuildDeployment()
}

func (m *microserviceImpl) getHttpService() *resources.HTTPService {
	return m.service
}

func (m *microserviceImpl) rebuildDeployment() *appsv1.Deployment {
	m.builtDeployment = m.deployment.Build()
	m.builtDeployment.Spec.Replicas = ptr.To(m.getInstanceCount())
	m.builtDeployment.Spec.Template.Spec.Containers = []corev1.Container{
		{
			Image: m.image,
		},
	}
	return m.builtDeployment
}

func (m *microserviceImpl) setInstanceHash() error {
	instanceHash, err := resources.Hash(&m.builtDeployment.Spec.Template)
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&m.builtDeployment.ObjectMeta, consts.InstanceHashAnnotationName, instanceHash)
	return nil
}

func (m *microserviceImpl) buildService() *corev1.Service {
	if m.builtService == nil {
		m.builtService = m.service.Build()
		m.builtService.Spec.Type = m.serviceType
	}
	return m.builtService
}

func (m *microserviceImpl) arePodsUpdatedToNewRevision(ctx context.Context) bool {
	// For now, return true
	return true
}

func (m *microserviceImpl) needUpdate() ComponentStatus {
	if !m.Exists() {
		return ComponentStatusPending("init")
	}
	if replicas := m.deployment.GetReplicas(); replicas > m.getInstanceCount() {
		return ComponentStatusPending("replica count changed: %v -> %v", replicas, m.getInstanceCount())
	}
	if m.instanceCurrent() {
		return ComponentStatusReady()
	}
	if err := m.prepareResources(); err != nil {
		return ComponentStatusBlocked("Cannot build instance resources: %v", err)
	}
	if m.deployment.IsAnnotationChanged(consts.InstanceHashAnnotationName) {
		return ComponentStatusNeedUpdate("instance specification changed")
	}
	return ComponentStatusReady()
}

func (m *microserviceImpl) getPodAnnotation(name string) string {
	return m.deployment.OldObject().Spec.Template.Annotations[name]
}

func (m *microserviceImpl) instanceCurrent() bool {
	return m.deployment.IsUpdated() &&
		m.deployment.OldObject().Annotations[consts.InstanceHashAnnotationName] != "" &&
		(instanceConfigs{m.configs}).current(m.getPodAnnotation(consts.ConfigHashAnnotationName),
			m.deployment.OldObject().Annotations[consts.ConfigOverridesVersionAnnotationName])
}

func (m *microserviceImpl) removePods(ctx context.Context) error {
	old := m.deployment.OldObject()
	d := old.DeepCopy()
	d.Spec.Replicas = ptr.To(int32(0))
	metav1.SetMetaDataAnnotation(&d.ObjectMeta, consts.ObservedGenerationAnnotationName, "")
	return m.ytsaurus.SyncObject(ctx, old, d)
}

func (m *microserviceImpl) getImage() string {
	return m.image
}

func (m *microserviceImpl) getImageHeaterTarget() *ImageHeaterTarget {
	return &ImageHeaterTarget{
		Images:           map[string]string{"image": m.image},
		ImagePullSecrets: m.ytsaurus.GetCommonSpec().ImagePullSecrets,
		NodeSelector:     m.nodeSelector,
		Tolerations:      m.tolerations,
		NodeAffinity:     nil,
	}
}
