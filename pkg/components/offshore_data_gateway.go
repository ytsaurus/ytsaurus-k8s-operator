package components

import (
	"context"

	corev1 "k8s.io/api/core/v1"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type OffshoreDataGateway struct {
	serverComponent

	cfgen *ytconfig.NodeGenerator
	spec  *ytv1.OffshoreDataGatewaySpec
}

func NewOffshoreDataGateways(
	cfgen *ytconfig.NodeGenerator,
	proxy apiproxy.APIProxy,
	spec ytv1.OffshoreDataGatewaySpec,
	commonSpec ytv1.CommonSpec,
) *OffshoreDataGateway {
	l := cfgen.GetComponentLabeller(consts.OffshoreDataGatewayType, "")

	srv := newServerConfigured(
		l,
		proxy,
		&commonSpec,
		&ytv1.PodSpec{},
		&spec.InstanceSpec,
		"/usr/bin/ytserver-offshore-data-gateway",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetOffshoreDataGatewaysConfig(spec)
			}),
		},
		nil, // no timbertruck delivery for remote nodes
		nil,
		nil,
		newServerOptions(&spec.InstanceSpec, consts.OffshoreDataGatewayMonitoringPort, WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.OffshoreDataGatewayRPCPort,
			Protocol:      corev1.ProtocolTCP,
		})),
	)
	srv.clusterGeneration = cfgen.GetClusterGeneration()
	return &OffshoreDataGateway{
		serverComponent: newServerComponent(l, proxy, srv),

		cfgen: cfgen,
		spec:  &spec,
	}
}

func (p *OffshoreDataGateway) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	var err error

	if p.NeedSync() {
		if !dry {
			err = p.server.Sync(ctx)
		}
		return ComponentStatusWaitingFor("components"), err
	}

	return p.ArePodsReady(ctx)
}

func (p *OffshoreDataGateway) Fetch(ctx context.Context) error {
	return resources.Fetch(ctx, p.server)
}
