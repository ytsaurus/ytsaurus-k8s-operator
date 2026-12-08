package components

import (
	"slices"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const qtworkerResourcesHashAnnotation = "ytsaurus.tech/qtworker-resources-hash"

type Qtworker struct {
	spec *ytv1.YQLAgentSpec
}

func newQtworker(spec *ytv1.YQLAgentSpec) *Qtworker {
	return &Qtworker{spec: spec}
}

func qtworkerRoles() []string {
	return []string{"master", "core", "forker"}
}

func qtworkerConfigGenerators(cfgen *ytconfig.Generator, spec *ytv1.YQLAgentSpec) []ConfigGenerator {
	return []ConfigGenerator{
		ProtoTextConfigGenerator(ytconfig.QtworkerWorkerConfigFile, func() *ytconfig.YQLWorkerConfig { return cfgen.GetQtworkerWorkerConfig(spec) }),
		ProtoTextConfigGenerator(ytconfig.QtworkerFSConfigFile, func() *ytconfig.YQLFileStorageConfig { return cfgen.GetQtworkerFSConfig(spec) }),
		ProtoTextConfigGenerator(ytconfig.QtworkerGatewaysConfigFile, func() *ytconfig.YQLGatewaysConfig { return cfgen.GetQtworkerGatewaysConfig(spec) }),
	}
}

func (worker *Qtworker) annotateResources(template *corev1.PodTemplateSpec) error {
	hash, err := resources.Hash(worker.spec.QtworkerResources)
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&template.ObjectMeta, qtworkerResourcesHashAnnotation, hash)
	return nil
}

func (worker *Qtworker) needUpdate(server server) ComponentStatus {
	hash, err := resources.Hash(worker.spec.QtworkerResources)
	if err != nil {
		return ComponentStatusBlocked("Cannot hash qtworker resources: %v", err)
	}
	if server.getPodAnnotation(qtworkerResourcesHashAnnotation) != hash {
		return ComponentStatusNeedUpdate("qtworker resources changed")
	}
	return ComponentStatusReady()
}

func (worker *Qtworker) configurePodSpec(podSpec *corev1.PodSpec) {
	spec := worker.spec
	agent := &podSpec.Containers[0]
	for _, role := range qtworkerRoles() {
		container := corev1.Container{
			Name: "qtworker-" + role, Image: agent.Image,
			Command: []string{"/usr/bin/qtworker"},
			Args: []string{"--role", role, "--cfg", "/config/" + ytconfig.QtworkerWorkerConfigFile,
				"--fs-cfg", "/config/" + ytconfig.QtworkerFSConfigFile,
				"--gateways-cfg", "/config/" + ytconfig.QtworkerGatewaysConfigFile},
			Env: slices.Clone(agent.Env), VolumeMounts: slices.Clone(agent.VolumeMounts),
		}
		if roleResources, ok := spec.QtworkerResources[role]; ok {
			container.Resources = *roleResources.DeepCopy()
		}
		podSpec.Containers = append(podSpec.Containers, container)
	}
}
