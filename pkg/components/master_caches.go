package components

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type MasterCache struct {
	serverComponent

	cfgen          *ytconfig.Generator
	ytsaurusClient internalYtsaurusClient

	master Component
}

func NewMasterCache(
	cfgen *ytconfig.Generator,
	ytsaurus *apiproxy.Ytsaurus,
	yc internalYtsaurusClient,
	master Component,
) *MasterCache {
	l := cfgen.GetComponentLabeller(consts.MasterCacheType, "")

	resource := ytsaurus.GetResource()
	srv := newServer(
		l,
		ytsaurus,
		&resource.Spec.MasterCaches.InstanceSpec,
		"/usr/bin/ytserver-master-cache",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetMasterCachesConfig(resource.Spec.MasterCaches)
			}),
		},
		cfgen.GetTimbertruckConfig,
		consts.MasterCachesMonitoringPort,
		WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.MasterCachesRPCPort,
			Protocol:      corev1.ProtocolTCP,
		}),
	)

	masterCache := &MasterCache{
		serverComponent: newLocalServerComponent(l, ytsaurus, srv),
		cfgen:           cfgen,
		ytsaurusClient:  yc,
		master:          master,
	}
	srv.configureStatefulSet = masterCache.configureStatefulSet
	return masterCache
}

func (mc *MasterCache) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx, mc.server)
}

func (mc *MasterCache) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if mc.ytsaurus.GetClusterState() == ytv1.ClusterStateUpdating {
		if status, err := dispatchComponentUpdate(ctx, mc.ytsaurus, mc, &mc.component, mc.server, dry); status != nil {
			return *status, err
		}
		if mc.ytsaurus.GetUpdateState() != ytv1.UpdateStateWaitingForPodsCreation {
			return ComponentStatusReady(), nil
		}
	}

	// Do not start until masters are running, otherwise may cache incomplete ClusterMeta.
	if masterStatus := mc.master.GetStatus(); !masterStatus.IsRunning() {
		return masterStatus.Blocker(), nil
	}

	if mc.NeedSync() {
		if !dry {
			err = mc.server.Sync(ctx)
		}
		return ComponentStatusWaitingFor("components"), err
	}

	return mc.ArePodsReady(ctx)
}

func (mc *MasterCache) configureStatefulSet(statefulSet *appsv1.StatefulSet) error {
	masterCachesSpec := mc.ytsaurus.GetResource().Spec.MasterCaches
	if len(masterCachesSpec.HostAddresses) != 0 {
		AddAffinity(statefulSet, mc.getHostAddressLabel(), masterCachesSpec.HostAddresses)
	}

	return nil
}

func (mc *MasterCache) getHostAddressLabel() string {
	masterCachesSpec := mc.ytsaurus.GetResource().Spec.MasterCaches
	if masterCachesSpec.HostAddressLabel != "" {
		return masterCachesSpec.HostAddressLabel
	}
	return defaultHostAddressLabel
}

func (mc *MasterCache) UpdatePreCheck(ctx context.Context) ComponentStatus {
	if mc.ytsaurusClient == nil {
		return ComponentStatusBlocked("YtsaurusClient component is not available")
	}

	ytClient := mc.ytsaurusClient.GetYtClient()
	if ytClient == nil {
		return ComponentStatusBlocked("YT client is not available")
	}

	// Check that the number of instances in YT matches the expected instanceCount
	if err := IsInstanceCountEqualYTSpec(ctx, ytClient, consts.MasterCacheType, mc.server.getInstanceCount()); err != nil {
		return ComponentStatusBlocked("Error: %v", err)
	}

	return ComponentStatusReady()
}
