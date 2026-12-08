package k8sutil

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// EnsureDirectoryMount reuses a container's volume mount covering directory,
// or adds an emptyDir volume to the Pod and mounts it into the container.
func EnsureDirectoryMount(pod *corev1.PodSpec, container *corev1.Container, directory, volumeName string) error {
	for _, mount := range slices.Backward(container.VolumeMounts) {
		if mount.MountPath == directory || strings.HasPrefix(directory, strings.TrimSuffix(mount.MountPath, "/")+"/") {
			if mount.ReadOnly {
				return fmt.Errorf("directory %q is covered by read-only mount %q at %q", directory, mount.Name, mount.MountPath)
			}
			return nil
		}
	}
	for _, mount := range container.VolumeMounts {
		if mount.Name == volumeName {
			return fmt.Errorf("cannot mount directory %q: volume name %q is already in use at %q", directory, volumeName, mount.MountPath)
		}
	}

	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: volumeName, VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}})
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volumeName, MountPath: directory})
	return nil
}
