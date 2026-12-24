package components

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
)

type RemoteExecNode struct {
	baseExecNode
}

func NewRemoteExecNodes(
	cfgen *ytconfig.NodeGenerator,
	nodes *ytv1.RemoteExecNodes,
	proxy apiproxy.APIProxy,
	spec ytv1.ExecNodesSpec,
	commonSpec ytv1.CommonSpec,
) *RemoteExecNode {
	l := cfgen.GetComponentLabeller(consts.ExecNodeType, spec.Name)

	srv := newServerConfigured(
		l,
		proxy,
		&commonSpec,
		&ytv1.PodSpec{},
		&spec.InstanceSpec,
		"/usr/bin/ytserver-node",
		[]ConfigGenerator{
			ServerConfigGenerator(l, func() ([]byte, error) {
				return cfgen.GetExecNodeConfig(spec)
			}),
		},
		nil, // no timbertruck delivery for remote nodes
		nil,
		nil,
		newServerOptions(&spec.InstanceSpec, consts.ExecNodeMonitoringPort, WithContainerPorts(corev1.ContainerPort{
			Name:          consts.YTRPCPortName,
			ContainerPort: consts.ExecNodeRPCPort,
			Protocol:      corev1.ProtocolTCP,
		})),
	)

	criConfig := ytconfig.NewCRIConfigGenerator(&spec)
	sidecarConfig := NewJobsSidecarConfig(
		l,
		proxy,
		criConfig,
		commonSpec.ConfigOverrides,
	)

	if criConfig.MonitoringPort != 0 {
		srv.addMonitoringPort(corev1.ServicePort{
			Name:       consts.CRIServiceMonitoringPortName,
			Protocol:   corev1.ProtocolTCP,
			Port:       criConfig.MonitoringPort,
			TargetPort: intstr.FromInt32(criConfig.MonitoringPort),
		})
	}

	node := &RemoteExecNode{
		baseExecNode: baseExecNode{
			serverComponent: newServerComponent(l, proxy, srv),

			cfgen:         cfgen,
			criConfig:     criConfig,
			spec:          &spec,
			sidecarConfig: sidecarConfig,

			jobHTTPSCertificateSecret: resources.NewTLSSecretOrNil(
				spec.JobHTTPSCertificateSecret,
				consts.JobHTTPSSecretVolumeName,
				consts.JobHTTPSSecretMountPoint,
			),
		},
	}
	srv.configureStatefulSet = node.configureStatefulSet
	srv.clusterGeneration = cfgen.GetClusterGeneration()
	if sidecarConfig != nil {
		srv.instanceConfigs = append(srv.instanceConfigs, sidecarConfig)
	}
	return node
}

func (n *RemoteExecNode) Sync(ctx context.Context, dry bool) (ComponentStatus, error) {
	if n.NeedSync() {
		return n.doSyncBase(ctx, dry)
	}

	return n.ArePodsReady(ctx)
}
