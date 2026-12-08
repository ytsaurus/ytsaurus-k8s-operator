package components

import (
	"testing"

	"github.com/stretchr/testify/require"
	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ytconfig"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestQtworkerPodSpec(t *testing.T) {
	spec := &ytv1.YQLAgentSpec{
		QtworkerResources: map[string]corev1.ResourceRequirements{
			"core":   {Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
			"forker": {Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}},
		},
	}
	agent := corev1.Container{
		Name:  "yql-agent",
		Image: "yql:test",
		Env:   []corev1.EnvVar{{Name: "YT_FORCE_IPV4", Value: "1"}},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "runtime", MountPath: ytconfig.YQLAgentRunDir},
			{Name: "file-storage", MountPath: ytconfig.YqlAgentFileStorageDir},
			{Name: "logs", MountPath: "/var/log"},
			{Name: "config", MountPath: "/config", ReadOnly: true},
		},
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{Command: []string{"check-agent"}},
		}},
	}
	originalAgent := agent.DeepCopy()
	pod := &corev1.PodSpec{Containers: []corev1.Container{agent}}
	newQtworker(spec).configurePodSpec(pod)

	require.Len(t, pod.Containers, 4)
	require.Equal(t, *originalAgent, pod.Containers[0])
	require.Nil(t, pod.ShareProcessNamespace)
	for i, role := range []string{"master", "core", "forker"} {
		worker := pod.Containers[i+1]
		require.Equal(t, "qtworker-"+role, worker.Name)
		require.Equal(t, []string{"/usr/bin/qtworker"}, worker.Command)
		require.Equal(t, []string{"--role", role, "--cfg", "/config/" + ytconfig.QtworkerWorkerConfigFile,
			"--fs-cfg", "/config/" + ytconfig.QtworkerFSConfigFile,
			"--gateways-cfg", "/config/" + ytconfig.QtworkerGatewaysConfigFile}, worker.Args)
		require.Equal(t, pod.Containers[0].Image, worker.Image)
		require.Equal(t, pod.Containers[0].VolumeMounts, worker.VolumeMounts)
		require.Equal(t, pod.Containers[0].Env, worker.Env)
		require.Equal(t, spec.QtworkerResources[role], worker.Resources)
		require.Nil(t, worker.ReadinessProbe)
		require.Nil(t, worker.LivenessProbe)
	}
}
