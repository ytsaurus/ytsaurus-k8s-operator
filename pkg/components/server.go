package components

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"

	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/log"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
)

const (
	readinessProbeHTTPPath = "/orchid/service"
)

// server manages common resources of YTsaurus cluster server components.
type server interface {
	resources.Fetchable
	resources.Syncable
	podsManager

	setUpdateStrategy(strategy appsv1.StatefulSetUpdateStrategyType, partition, maxUnavailable int32)
	getRollingUpdateStatus(ctx context.Context) (*stsRollingStatus, error)

	needUpdate() ComponentStatus
	needSync(updating bool) bool
	syncObservedGeneration(ctx context.Context) error

	getImageHeaterTarget() *ImageHeaterTarget

	buildStatefulSet() *appsv1.StatefulSet
	rebuildStatefulSet() *appsv1.StatefulSet

	addCARootBundle(c *corev1.Container)
	addTlsSecretMount(c *corev1.Container)
	addMonitoringPort(port corev1.ServicePort)
}

type serverImpl struct {
	image         string
	sidecarImages map[string]string
	labeller      *labeller.Labeller
	proxy         apiproxy.APIProxy
	ytsaurus      *apiproxy.Ytsaurus

	commonSpec    *ytv1.CommonSpec
	commonPodSpec *ytv1.PodSpec
	instanceSpec  *ytv1.InstanceSpec
	instanceCount int32

	binaryPath string

	statefulSet       *resources.StatefulSet
	headlessService   *resources.HeadlessService
	monitoringService *resources.MonitoringService
	caRootBundle      *resources.CABundle
	caBundle          *resources.CABundle
	busServerSecret   *resources.TLSSecret
	busClientSecret   *resources.TLSSecret
	configs           *ConfigMapBuilder
	instanceConfigs   instanceConfigs
	clusterGeneration string

	// timbertruckDelivery / timbertruckConfigs are non-nil only when this component delivers logs.
	timbertruckDelivery *timbertruckDelivery
	timbertruckConfigs  *ConfigMapBuilder
	// timbertruckVolumeMounts are resolved together with the delivery settings above.
	timbertruckVolumeMounts []corev1.VolumeMount

	builtStatefulSet     *appsv1.StatefulSet
	configureStatefulSet func(*appsv1.StatefulSet) error
	prepared             bool
	prepareErr           error

	updateStrategy *appsv1.StatefulSetUpdateStrategy

	componentContainerPorts []corev1.ContainerPort

	readinessProbePort     intstr.IntOrString
	readinessProbeHTTPPath string
}

type timbertruckConfigGenerator func(
	loggers []ytv1.StructuredLoggerSpec,
	workDir string,
	componentName string,
	logsDirectory string,
	logsDeliveryPath string,
) ([]byte, error)

func newServer(
	l *labeller.Labeller,
	ytsaurus *apiproxy.Ytsaurus,
	instanceSpec *ytv1.InstanceSpec,
	binaryPath string,
	generators []ConfigGenerator,
	timbertruckGenerator timbertruckConfigGenerator,
	defaultMonitoringPort int32,
	options ...Option,
) *serverImpl {
	opts := newServerOptions(instanceSpec, defaultMonitoringPort, options...)

	var delivery *timbertruckDelivery
	var configGenerator ConfigGeneratorFunc
	var volumeMounts []corev1.VolumeMount
	if timbertruckGenerator != nil {
		delivery = resolveTimbertruckDelivery(opts.timbertruck, ytsaurus.GetCommonSpec().Timbertruck, instanceSpec)
		if delivery != nil {
			var err error
			volumeMounts, err = buildTimbertruckVolumeMounts(instanceSpec)
			if err != nil {
				log.Log.Error(err, "Timbertruck log delivery is disabled for component",
					"component", l.GetFullComponentName())
				delivery = nil
			} else {
				configGenerator = func() ([]byte, error) {
					workDir := fmt.Sprintf("%s/%s", delivery.LogsDirectory, consts.TimbertruckWorkDirName)
					return timbertruckGenerator(
						delivery.Loggers,
						workDir,
						timbertruckComponentName(l),
						delivery.LogsDirectory,
						delivery.LogsDeliveryPath,
					)
				}
				opts.sidecarImages[consts.TimbertruckContainerName] = delivery.Image
			}
		}
	}
	return newServerConfigured(
		l,
		ytsaurus,
		ytsaurus.GetCommonSpec(),
		ytsaurus.GetCommonPodSpec(),
		instanceSpec,
		binaryPath,
		generators,
		delivery,
		configGenerator,
		volumeMounts,
		opts,
	)
}

func newServerConfigured(
	l *labeller.Labeller,
	proxy apiproxy.APIProxy,
	commonSpec *ytv1.CommonSpec,
	commonPodSpec *ytv1.PodSpec,
	instanceSpec *ytv1.InstanceSpec,
	binaryPath string,
	generators []ConfigGenerator,
	timbertruckDelivery *timbertruckDelivery,
	timbertruckConfigGenerator ConfigGeneratorFunc,
	timbertruckVolumeMounts []corev1.VolumeMount,
	opts *options,
) *serverImpl {
	image := commonSpec.CoreImage
	if instanceSpec.Image != nil {
		image = *instanceSpec.Image
	}

	instanceCount := instanceSpec.InstanceCount
	if maintenance := commonSpec.ClusterMaintenance; maintenance != nil {
		switch maintenance.Shutdown {
		case ytv1.ClusterShutdownCompute:
			switch l.ComponentType {
			case ytv1.ExecNodeType, ytv1.YqlAgentType:
				instanceCount = 0
			}
		case ytv1.ClusterShutdownEverything:
			instanceCount = 0
		case ytv1.ClusterShutdownExceptMasters:
			if l.ComponentType != ytv1.MasterType {
				instanceCount = 0
			}
		case ytv1.ClusterShutdownTablets:
			if l.ComponentType == ytv1.TabletNodeType {
				instanceCount = 0
			}
		}
	}

	var busServerSecret *resources.TLSSecret
	var busClientSecret *resources.TLSSecret
	transportSpec := instanceSpec.NativeTransport
	if transportSpec == nil {
		// FIXME(khlebnikov): do not mount common bus secret into all servers
		transportSpec = commonSpec.NativeTransport
	}

	// FIXME(khlebnikov): refactor this someday
	if ptr.Deref(commonSpec.ClusterFeatures, ytv1.ClusterFeatures{}).EnableAnchorProfilingByDefault {
		for i := range instanceSpec.Loggers {
			if instanceSpec.Loggers[i].EnableAnchorProfiling == nil {
				instanceSpec.Loggers[i].EnableAnchorProfiling = ptr.To(true)
			}
		}
	}

	if transportSpec != nil {
		if transportSpec.TLSSecret != nil {
			busServerSecret = resources.NewTLSSecret(
				transportSpec.TLSSecret.Name,
				consts.BusServerSecretVolumeName,
				consts.BusServerSecretMountPoint)
		}
		if transportSpec.TLSClientSecret != nil {
			busClientSecret = resources.NewTLSSecret(
				transportSpec.TLSClientSecret.Name,
				consts.BusClientSecretVolumeName,
				consts.BusClientSecretMountPoint)
		}
	}

	configs := NewConfigMapBuilder(
		l,
		proxy,
		l.GetMainConfigMapName(),
		commonSpec.ConfigOverrides,
		generators...,
	)

	var timbertruckConfigs *ConfigMapBuilder
	if timbertruckConfigGenerator != nil {
		timbertruckConfigs = buildTimbertruckConfigMap(
			proxy,
			commonSpec.ConfigOverrides,
			l,
			timbertruckConfigGenerator,
		)
	}

	ytsaurus, _ := proxy.(*apiproxy.Ytsaurus)
	return &serverImpl{
		ytsaurus:                ytsaurus,
		labeller:                l,
		image:                   image,
		configs:                 configs,
		instanceConfigs:         instanceConfigs{configs},
		timbertruckDelivery:     timbertruckDelivery,
		timbertruckConfigs:      timbertruckConfigs,
		timbertruckVolumeMounts: timbertruckVolumeMounts,
		sidecarImages:           opts.sidecarImages,
		proxy:                   proxy,
		commonSpec:              commonSpec,
		commonPodSpec:           commonPodSpec,
		instanceSpec:            instanceSpec,
		instanceCount:           instanceCount,
		binaryPath:              binaryPath,
		statefulSet: resources.NewStatefulSet(
			l.GetServerStatefulSetName(),
			l,
			proxy,
			commonSpec,
		),
		headlessService: resources.NewHeadlessService(
			l.GetHeadlessServiceName(),
			l,
			proxy,
		),
		monitoringService: resources.NewMonitoringService(
			opts.monitoringPort,
			l,
			proxy,
		),
		caRootBundle:    resources.NewCARootBundle(commonSpec.CARootBundle),
		caBundle:        resources.NewCABundle(commonSpec.CABundle),
		busServerSecret: busServerSecret,
		busClientSecret: busClientSecret,

		componentContainerPorts: opts.containerPorts,

		readinessProbePort:     opts.readinessProbeEndpointPort,
		readinessProbeHTTPPath: opts.readinessProbeEndpointPath,
	}
}

func newServerOptions(instanceSpec *ytv1.InstanceSpec, defaultMonitoringPort int32, optFuncs ...Option) *options {
	monitoringPort := ptr.Deref(instanceSpec.MonitoringPort, defaultMonitoringPort)
	opts := &options{
		monitoringPort: monitoringPort,
		containerPorts: []corev1.ContainerPort{
			{
				Name:          consts.YTMonitoringContainerPortName,
				ContainerPort: monitoringPort,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		readinessProbeEndpointPort: intstr.FromString(consts.YTMonitoringContainerPortName),
		readinessProbeEndpointPath: readinessProbeHTTPPath,
		sidecarImages:              map[string]string{},
	}

	for _, fn := range optFuncs {
		fn(opts)
	}
	return opts
}

func (s *serverImpl) Fetch(ctx context.Context) error {
	if err := resources.Fetch(ctx, s.statefulSet, s.instanceConfigs, s.timbertruckConfigs, s.headlessService, s.monitoringService); err != nil {
		return err
	}
	if s.timbertruckConfigs != nil && s.timbertruckConfigs.Exists() {
		if _, err := s.timbertruckConfigs.needReload(); err != nil {
			return fmt.Errorf("failed to check timbertruck configuration: %w", err)
		}
	}
	return nil
}

func (s *serverImpl) Exists() bool {
	return resources.Exists(s.statefulSet, s.instanceConfigs, s.timbertruckConfigs, s.headlessService, s.monitoringService)
}

func (s *serverImpl) getPodAnnotation(name string) string {
	return s.statefulSet.OldObject().Spec.Template.Annotations[name]
}

// timbertruckConfigNeedsReload reports whether the timbertruck sidecar configmap is missing or
// its content has drifted from what the operator would generate.
func (s *serverImpl) timbertruckConfigNeedsReload() bool {
	if s.timbertruckConfigs == nil {
		return false
	}
	if !s.timbertruckConfigs.Exists() {
		return true
	}
	status, err := s.timbertruckConfigs.needReload()
	return err == nil && status.IsNeedUpdate()
}

func (s *serverImpl) needSync(updating bool) bool {
	if !s.Exists() || s.statefulSet.GetReplicas() != s.getInstanceCount() || s.timbertruckConfigNeedsReload() {
		return true
	}
	if s.instanceCurrent() {
		return false
	}
	// Equal hashes still need a sync to acknowledge the generation and refresh supporting resources.
	return !s.needUpdate().IsNeedUpdate() || updating
}

func (s *serverImpl) syncObservedGeneration(ctx context.Context) error {
	if s.instanceCurrent() || s.statefulSet.GetReplicas() != s.getInstanceCount() {
		return nil
	}
	if status := s.needUpdate(); !status.IsReady() {
		return nil
	}
	if err := s.Sync(ctx); err != nil {
		return err
	}
	// Refresh the fetched objects so the remaining status checks take the fast path.
	return s.Fetch(ctx)
}

func (s *serverImpl) isUpdateBlocked() bool {
	if s.ytsaurus == nil || s.ytsaurus.IsInitializing() || s.ytsaurus.IsUpdating() || !s.statefulSet.Exists() || !s.instanceConfigs.Exists() {
		return false
	}
	// Sync has prepared the instance; missing Services must not bypass update restrictions.
	return s.statefulSet.IsAnnotationChanged(consts.InstanceHashAnnotationName)
}

func (s *serverImpl) syncBlocked(ctx context.Context) error {
	old := s.statefulSet.OldObject()
	ss := old.DeepCopy()
	ss.Spec.Replicas = ptr.To(s.getInstanceCount())
	metav1.SetMetaDataAnnotation(&ss.ObjectMeta, consts.ObservedGenerationAnnotationName, "")
	if err := s.proxy.SyncObject(ctx, old, ss); err != nil {
		return err
	}
	return resources.Sync(ctx, s.timbertruckConfigs, s.headlessService, s.monitoringService)
}

func (s *serverImpl) Sync(ctx context.Context) error {
	if err := s.prepareResources(); err != nil {
		return err
	}
	if s.isUpdateBlocked() {
		return s.syncBlocked(ctx)
	}
	// Check before changing anything: pods must not start with config of other resource.
	if err := s.instanceConfigs.checkOverwrite(); err != nil {
		return err
	}
	return resources.Sync(ctx,
		s.statefulSet,
		s.instanceConfigs,
		s.timbertruckConfigs,
		s.headlessService,
		s.monitoringService,
	)
}

func (s *serverImpl) prepareResources() error {
	if !s.prepared {
		s.prepared = true
		s.prepareErr = s.buildResources()
	}
	return s.prepareErr
}

func (s *serverImpl) buildResources() error {
	ss := s.buildStatefulSet()
	if version := s.configs.overridesMap.ResourceVersion; version != "" {
		metav1.SetMetaDataAnnotation(&ss.ObjectMeta, consts.ConfigOverridesVersionAnnotationName, version)
	}
	if s.clusterGeneration != "" {
		metav1.SetMetaDataAnnotation(&ss.ObjectMeta, consts.ClusterGenerationAnnotationName, s.clusterGeneration)
	}
	if s.configureStatefulSet != nil {
		if err := s.configureStatefulSet(ss); err != nil {
			return err
		}
	}
	configHash, err := s.instanceConfigs.build()
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&ss.Spec.Template.ObjectMeta, consts.ConfigHashAnnotationName, configHash)
	if s.timbertruckConfigs != nil {
		if _, err := s.timbertruckConfigs.Build(); err != nil {
			return err
		}
	}
	_ = s.headlessService.Build()
	_ = s.monitoringService.Build()
	return s.setInstanceHash()
}

func (s *serverImpl) instanceCurrent() bool {
	return s.statefulSet.IsUpdated() &&
		s.statefulSet.OldObject().Annotations[consts.InstanceHashAnnotationName] != "" &&
		s.statefulSet.OldObject().Annotations[consts.ClusterGenerationAnnotationName] == s.clusterGeneration &&
		s.instanceConfigs.current(s.getPodAnnotation(consts.ConfigHashAnnotationName),
			s.statefulSet.OldObject().Annotations[consts.ConfigOverridesVersionAnnotationName])
}

func (s *serverImpl) needUpdate() ComponentStatus {
	if !s.Exists() {
		return ComponentStatusPending("init")
	}
	if replicas := s.statefulSet.GetReplicas(); replicas > s.getInstanceCount() {
		return ComponentStatusPending("replica count changed: %v -> %v", replicas, s.getInstanceCount())
	}
	if s.instanceCurrent() {
		return ComponentStatusReady()
	}
	if err := s.prepareResources(); err != nil {
		return ComponentStatusBlocked("Cannot build instance resources: %v", err)
	}
	if s.statefulSet.IsAnnotationChanged(consts.InstanceHashAnnotationName) {
		return ComponentStatusNeedUpdate("instance specification changed")
	}
	return ComponentStatusReady()
}

func (s *serverImpl) getImageHeaterTarget() *ImageHeaterTarget {
	images := map[string]string{"image": s.image}
	maps.Insert(images, maps.All(s.sidecarImages))
	return &ImageHeaterTarget{
		Images:           images,
		ImagePullSecrets: s.commonSpec.ImagePullSecrets,
		NodeSelector:     getNodeSelectorWithDefault(s.instanceSpec.NodeSelector, s.commonPodSpec.NodeSelector),
		Tolerations:      getTolerationsWithDefault(s.instanceSpec.Tolerations, s.commonPodSpec.Tolerations),
		NodeAffinity:     ptr.Deref(s.instanceSpec.Affinity, corev1.Affinity{}).NodeAffinity,
	}
}

func (s *serverImpl) getInstanceCount() int32 {
	return s.instanceCount
}

func (s *serverImpl) setInstanceCount(instanceCount int32) {
	s.instanceCount = instanceCount
	if s.builtStatefulSet != nil {
		s.builtStatefulSet.Spec.Replicas = ptr.To(instanceCount)
	}
}

func (s *serverImpl) getMinReadyInstanceCount(margin int32) int32 {
	bound := max(s.getInstanceCount()-margin, 0)
	return min(ptr.Deref(s.instanceSpec.MinReadyInstanceCount, bound), bound)
}

func (s *serverImpl) listPods(ctx context.Context) ([]corev1.Pod, error) {
	return s.statefulSet.ListPods(ctx)
}

// evaluateOnDeleteCompletion decides whether an OnDelete-mode update is complete.
// It returns done=true if every pod has been recreated at updateRevision and at least
// minReady pods are scheduled and ready.
func evaluateOnDeleteCompletion(pods []corev1.Pod, updateRevision string, replicas, minReady int32) (done bool, waitReason string) {
	if len(pods) != int(replicas) {
		return false, fmt.Sprintf("pod count mismatch: expected %d, got %d", replicas, len(pods))
	}

	var readyCount int32
	for i := range pods {
		pod := &pods[i]

		podRevision := pod.Labels[appsv1.StatefulSetRevisionLabel]
		if podRevision != updateRevision {
			return false, fmt.Sprintf("pod %s not updated: revision %q != updateRevision %q", pod.Name, podRevision, updateRevision)
		}

		if podIsScheduled(pod) && podConditionIsTrue(pod, corev1.PodReady) {
			readyCount++
		}
	}

	if readyCount < minReady {
		return false, fmt.Sprintf("not enough ready pods: %d ready < minReady %d", readyCount, minReady)
	}

	return true, ""
}

func (s *serverImpl) arePodsUpdatedToNewRevision(ctx context.Context) bool {
	logger := log.FromContext(ctx)

	sts, err := s.fetchAndValidateStatefulSet(ctx)
	if err != nil || sts == nil {
		return false
	}

	logger.Info("StatefulSet revision status",
		"component", s.labeller.GetFullComponentName(),
		"currentRevision", sts.Status.CurrentRevision,
		"updateRevision", sts.Status.UpdateRevision,
		"currentReplicas", sts.Status.CurrentReplicas,
		"updatedReplicas", sts.Status.UpdatedReplicas,
		"readyReplicas", sts.Status.ReadyReplicas,
		"replicas", sts.Status.Replicas)

	// In OnDelete mode, currentRevision doesn't automatically update to match updateRevision.
	// see https://github.com/kubernetes/kubernetes/issues/106055
	// to be 100% sure, will compare pods StatefulSetRevisionLabel with sts.Status.UpdateRevision
	// Additionally, only minReadyInstanceCount pods need to be scheduled and ready.
	isOnDelete := sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType

	if isOnDelete {
		// Always use the per-pod label check instead of comparing revision fields.
		pods, err := s.statefulSet.ListPods(ctx)
		if err != nil {
			logger.Error(err, "Failed to list pods for StatefulSet", "component", s.labeller.GetFullComponentName())
			return false
		}

		minReady := s.getMinReadyInstanceCount(0)
		done, waitReason := evaluateOnDeleteCompletion(pods, sts.Status.UpdateRevision, *sts.Spec.Replicas, minReady)
		if !done {
			logger.Info("OnDelete update in progress",
				"component", s.labeller.GetFullComponentName(),
				"reason", waitReason,
				"updateRevision", sts.Status.UpdateRevision,
				"minReady", minReady)
			return false
		}

		logger.Info("OnDelete update complete: all pods at new revision and enough are ready",
			"component", s.labeller.GetFullComponentName(),
			"updateRevision", sts.Status.UpdateRevision,
			"totalReplicas", *sts.Spec.Replicas,
			"minReady", minReady)
		return true
	} else if sts.Status.CurrentRevision == sts.Status.UpdateRevision {
		// For RollingUpdate mode, currentRevision will eventually match updateRevision
		logger.Info("Update complete: currentRevision matches updateRevision",
			"component", s.labeller.GetFullComponentName(),
			"revision", sts.Status.CurrentRevision)
		return true
	}

	return false
}

func (s *serverImpl) buildStatefulSet() *appsv1.StatefulSet {
	if s.builtStatefulSet != nil {
		return s.builtStatefulSet
	}

	return s.rebuildStatefulSet()
}

func (s *serverImpl) rebuildStatefulSet() *appsv1.StatefulSet {
	locationCreationCommand := getLocationInitCommand(s.instanceSpec.Locations)

	volumes := createServerVolumes(s.instanceSpec.Volumes, s.labeller.GetMainConfigMapName())
	volumeMounts := createVolumeMounts(s.instanceSpec.VolumeMounts)

	statefulSet := s.statefulSet.Build()

	for key, value := range s.commonPodSpec.PodLabels {
		metav1.SetMetaDataLabel(&statefulSet.Spec.Template.ObjectMeta, key, value)
	}

	for key, value := range s.instanceSpec.PodLabels {
		metav1.SetMetaDataLabel(&statefulSet.Spec.Template.ObjectMeta, key, value)
	}

	for key, value := range s.commonPodSpec.PodAnnotations {
		metav1.SetMetaDataAnnotation(&statefulSet.Spec.Template.ObjectMeta, key, value)
	}

	for key, value := range s.instanceSpec.PodAnnotations {
		metav1.SetMetaDataAnnotation(&statefulSet.Spec.Template.ObjectMeta, key, value)
	}

	statefulSet.Spec.Replicas = ptr.To(s.getInstanceCount())
	statefulSet.Spec.ServiceName = s.headlessService.Name()
	statefulSet.Spec.VolumeClaimTemplates = createVolumeClaims(s.instanceSpec.VolumeClaimTemplates)

	if s.updateStrategy != nil {
		statefulSet.Spec.UpdateStrategy = *s.updateStrategy
	} else if s.statefulSet.Exists() {
		statefulSet.Spec.UpdateStrategy = s.statefulSet.OldObject().Spec.UpdateStrategy
	}

	if len(s.configs.generators) < 1 {
		panic("expected at least one config file")
	}
	filename := s.configs.generators[0].FileName

	configPostprocessingCommand := getConfigPostprocessingCommand(consts.PostprocessConfigScriptName, path.Join(consts.ConfigTemplateMountPoint, filename))

	postprocessVolumeMounts := volumeMounts
	if s.timbertruckDelivery != nil {
		configPostprocessingCommand += timbertruckConfigPostprocessingCommand(s.labeller)
		postprocessVolumeMounts = append(slices.Clone(volumeMounts), timbertruckConfigTemplateVolumeMount())
	}

	var readinessProbeParams ytv1.HealthcheckProbeParams
	if s.instanceSpec.ReadinessProbeParams != nil {
		readinessProbeParams = *s.instanceSpec.ReadinessProbeParams
	}

	command := make([]string, 0, 3+len(s.instanceSpec.EntrypointWrapper))
	command = append(command, s.instanceSpec.EntrypointWrapper...)
	command = append(command, s.binaryPath, "--config", path.Join(consts.ConfigMountPoint, filename))

	// Init containers share resource requests and limits to preserve guaranteed QoS class.
	initResources := getInitContainerResources(s.instanceSpec.Resources)

	podSpec := &statefulSet.Spec.Template.Spec
	*podSpec = corev1.PodSpec{
		RuntimeClassName:             ptrDefault(s.instanceSpec.RuntimeClassName, s.commonPodSpec.RuntimeClassName),
		ImagePullSecrets:             s.commonSpec.ImagePullSecrets,
		SetHostnameAsFQDN:            ptr.To(ptr.Deref(s.instanceSpec.SetHostnameAsFQDN, ptr.Deref(s.commonPodSpec.SetHostnameAsFQDN, true))),
		EnableServiceLinks:           ptr.To(false),
		AutomountServiceAccountToken: ptr.To(false),

		TerminationGracePeriodSeconds: ptrDefault(s.instanceSpec.TerminationGracePeriodSeconds, s.commonPodSpec.TerminationGracePeriodSeconds),

		Containers: []corev1.Container{
			{
				Image:        s.image,
				Name:         consts.YTServerContainerName,
				Command:      command,
				Env:          getDefaultEnv(),
				VolumeMounts: volumeMounts,
				Ports:        s.componentContainerPorts,
				Resources:    *s.instanceSpec.Resources.DeepCopy(),
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Port: s.readinessProbePort,
							Path: s.readinessProbeHTTPPath,
						},
					},
					InitialDelaySeconds: readinessProbeParams.InitialDelaySeconds,
					TimeoutSeconds:      readinessProbeParams.TimeoutSeconds,
					PeriodSeconds:       readinessProbeParams.PeriodSeconds,
					SuccessThreshold:    readinessProbeParams.SuccessThreshold,
					FailureThreshold:    readinessProbeParams.FailureThreshold,
				},
			},
		},
		InitContainers: []corev1.Container{
			{
				Image:        s.image,
				Name:         consts.PrepareLocationsContainerName,
				Command:      []string{"bash", "-xc", locationCreationCommand},
				Env:          getDefaultEnv(),
				VolumeMounts: volumeMounts,
				Resources:    *initResources.DeepCopy(),
			},
			{
				Image:        s.image,
				Name:         consts.PostprocessConfigContainerName,
				Command:      []string{"bash", "-xc", configPostprocessingCommand},
				Env:          getDefaultEnv(),
				VolumeMounts: postprocessVolumeMounts,
				Resources:    *initResources.DeepCopy(),
			},
		},
		Volumes:      volumes,
		Affinity:     s.instanceSpec.Affinity,
		NodeSelector: getNodeSelectorWithDefault(s.instanceSpec.NodeSelector, s.commonPodSpec.NodeSelector),
		Tolerations:  getTolerationsWithDefault(s.instanceSpec.Tolerations, s.commonPodSpec.Tolerations),
		DNSConfig:    ptrDefault(s.instanceSpec.DNSConfig, s.commonPodSpec.DNSConfig),
	}

	if ptr.Deref(s.instanceSpec.HostNetwork, ptr.Deref(s.commonPodSpec.HostNetwork, false)) {
		podSpec.HostNetwork = true
		// https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/#pod-s-dns-policy
		podSpec.DNSPolicy = corev1.DNSClusterFirstWithHostNet
	}
	podSpec.DNSPolicy = ptr.Deref(s.instanceSpec.DNSPolicy, ptr.Deref(s.commonPodSpec.DNSPolicy, podSpec.DNSPolicy))

	s.caRootBundle.AddVolume(podSpec)
	s.caBundle.AddVolume(podSpec)
	s.busServerSecret.AddVolume(podSpec)
	s.busClientSecret.AddVolume(podSpec)

	// Add CA root bundle into all containers.
	for i := range podSpec.Containers {
		s.addCARootBundle(&podSpec.Containers[i])
	}
	for i := range podSpec.InitContainers {
		s.addCARootBundle(&podSpec.InitContainers[i])
	}

	serverContainer := &podSpec.Containers[0]

	// Native transport certificates are required only in server container.
	s.addTlsSecretMount(serverContainer)

	// Append the timbertruck log-delivery sidecar when enabled for this component. Both
	// timbertruckConfigs and timbertruckDelivery are set together (resolveTimbertruckDelivery
	// already required a logs location). The log mount itself is resolved from instanceSpec, so
	// the sidecar sees the same volume and subPath as the server container; a logs location not
	// covered by any volume mount is rejected by the webhook, so here we just skip the sidecar
	// instead of failing the whole pod spec.
	if s.timbertruckDelivery != nil {
		addTimbertruckSidecar(
			podSpec,
			s.timbertruckDelivery.Image,
			s.timbertruckVolumeMounts,
			s.timbertruckConfigs.GetConfigMapName(),
			timbertruckConfigFileName(s.labeller),
		)
		s.addCARootBundle(&podSpec.Containers[len(podSpec.Containers)-1])
	}

	s.builtStatefulSet = statefulSet
	return statefulSet
}

func (s *serverImpl) setInstanceHash() error {
	instanceHash, err := resources.Hash(
		&s.builtStatefulSet.Spec.Template,
		s.builtStatefulSet.Spec.VolumeClaimTemplates,
	)
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&s.builtStatefulSet.ObjectMeta, consts.InstanceHashAnnotationName, instanceHash)
	return nil
}

func (s *serverImpl) removePods(ctx context.Context) error {
	// Scaling down must not acknowledge or apply the pending instance update.
	old := s.statefulSet.OldObject()
	ss := old.DeepCopy()
	ss.Spec.Replicas = ptr.To(int32(0))
	metav1.SetMetaDataAnnotation(&ss.ObjectMeta, consts.ObservedGenerationAnnotationName, "")
	return s.proxy.SyncObject(ctx, old, ss)
}

func (s *serverImpl) addCARootBundle(c *corev1.Container) {
	s.caRootBundle.AddVolumeMount(c)
	s.caRootBundle.AddContainerEnv(c)
}

func (s *serverImpl) addTlsSecretMount(c *corev1.Container) {
	s.caBundle.AddVolumeMount(c)
	s.busServerSecret.AddVolumeMount(c)
	s.busClientSecret.AddVolumeMount(c)
}

// setUpdateStrategy sets the desired StatefulSet update strategy
func (s *serverImpl) setUpdateStrategy(strategy appsv1.StatefulSetUpdateStrategyType, partition, maxUnavailable int32) {
	s.updateStrategy = &appsv1.StatefulSetUpdateStrategy{
		Type: strategy,
	}
	if strategy == appsv1.RollingUpdateStatefulSetStrategyType {
		s.updateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{
			Partition:      ptr.To(partition),
			MaxUnavailable: ptr.To(intstr.FromInt32(maxUnavailable)),
		}
	}
	// Update strategy in-place if already built; if nil, it will be applied when rebuilt.
	if s.builtStatefulSet != nil {
		s.builtStatefulSet.Spec.UpdateStrategy = *s.updateStrategy
	}
}

type stsRollingStatus struct {
	partition         int32
	availableReplicas int32
	updatedReplicas   int32
	totalCount        int32
	updateRevision    string
	currentRevision   string
}

// IsFinished is true when all pods are exposed and on the new revision.
func (s stsRollingStatus) IsFinished() bool {
	return s.partition == 0 && s.updatedReplicas == s.totalCount
}

func (s stsRollingStatus) UnavailableReplicas() int32 {
	return max(int32(0), s.totalCount-s.availableReplicas)
}

// InProgressReplicas counts pods committed to update (above partition) but not yet on the new revision.
// This covers the timing window where partition was lowered but pods haven't restarted yet.
func (s stsRollingStatus) InProgressReplicas() int32 {
	return max(int32(0), s.totalCount-s.partition-s.updatedReplicas)
}

func (s stsRollingStatus) UnavailableOrInProgressReplicas() int32 {
	// Take the larger of actual unavailability and in-progress count to avoid
	// double-counting pods that are both in-progress and already unavailable.
	return max(s.UnavailableReplicas(), s.InProgressReplicas())
}

func (s *serverImpl) getRollingUpdateStatus(ctx context.Context) (*stsRollingStatus, error) {
	sts, err := s.fetchAndValidateStatefulSet(ctx)
	if err != nil || sts == nil {
		return nil, err
	}
	var partition int32
	if sts.Spec.UpdateStrategy.RollingUpdate != nil {
		partition = ptr.Deref(sts.Spec.UpdateStrategy.RollingUpdate.Partition, 0)
	}
	return &stsRollingStatus{
		totalCount:        ptr.Deref(sts.Spec.Replicas, 1),
		partition:         partition,
		availableReplicas: sts.Status.AvailableReplicas,
		updatedReplicas:   sts.Status.UpdatedReplicas,
		updateRevision:    sts.Status.UpdateRevision,
		currentRevision:   sts.Status.CurrentRevision,
	}, nil
}

func (s *serverImpl) addMonitoringPort(port corev1.ServicePort) {
	s.monitoringService.AddPort(port)
}

func (s *serverImpl) fetchAndValidateStatefulSet(ctx context.Context) (*appsv1.StatefulSet, error) {
	logger := log.FromContext(ctx)
	if !resources.Exists(s.statefulSet) {
		return nil, nil
	}

	if err := s.statefulSet.Fetch(ctx); err != nil {
		logger.Error(err, "Failed to fetch StatefulSet status", "component", s.labeller.GetFullComponentName())
		return nil, err
	}

	sts := s.statefulSet.OldObject()
	if sts.Status.UpdateRevision == "" {
		return nil, nil
	}

	// for race condition case when new revision is created but status not updated yet
	if sts.Generation != sts.Status.ObservedGeneration {
		logger.Info("StatefulSet status not observed yet",
			"component", s.labeller.GetFullComponentName(),
			"generation", sts.Generation,
			"observedGeneration", sts.Status.ObservedGeneration)
		return nil, nil
	}

	return sts, nil
}
