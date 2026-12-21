package k8sutil

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestEnsureDirectoryMountReusesExistingVolume(t *testing.T) {
	pod := &corev1.PodSpec{Containers: []corev1.Container{{VolumeMounts: []corev1.VolumeMount{
		{Name: "user-data", MountPath: "/data"},
	}}}}
	require.NoError(t, EnsureDirectoryMount(pod, &pod.Containers[0], "/data/logs", "logs"))
	require.Empty(t, pod.Volumes)
	require.Len(t, pod.Containers[0].VolumeMounts, 1)
}

func TestEnsureDirectoryMountCreatesVolume(t *testing.T) {
	pod := &corev1.PodSpec{Containers: []corev1.Container{{}}}
	for range 2 {
		require.NoError(t, EnsureDirectoryMount(pod, &pod.Containers[0], "/data/logs", "logs"))
	}
	require.Equal(t, []corev1.Volume{{Name: "logs", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}, pod.Volumes)
	require.Equal(t, []corev1.VolumeMount{{Name: "logs", MountPath: "/data/logs"}}, pod.Containers[0].VolumeMounts)
}
