package ytconfig

import (
	"fmt"
	"path"
	"slices"

	"k8s.io/utils/ptr"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apihelpers"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

const (
	runtimeTypeOCI = "oci"

	runtimeNameRunc     = "runc"
	crioRuntimePathRunc = "/usr/libexec/crio/runc"

	runtimeNameCrun     = "crun"
	crioRuntimePathCrun = "/usr/libexec/crio/crun"

	runtimeNameNvidia = "nvidia"
	runtimePathNvidia = "/usr/bin/nvidia-container-runtime"

	runtimeNameMetax = "metax"
	runtimePathMetax = "/usr/bin/mx-container-runtime"

	crioMonitorCgroup = "pod"
	crioMonitorPath   = "/usr/libexec/crio/conmon"

	shmSizeAnnotation = "io.kubernetes.cri-o.ShmSize"
)

type CRIConfigGenerator struct {
	Service        ytv1.CRIServiceType
	Spec           ytv1.CRIJobEnvironmentSpec
	NRISpec        *ytv1.NRIPluginsSpec
	Runtime        *ytv1.JobRuntimeSpec
	Isolated       bool
	StoragePath    *string
	MonitoringPort int32
}

func NewCRIConfigGenerator(spec *ytv1.ExecNodesSpec) *CRIConfigGenerator {
	envSpec := spec.JobEnvironment
	if envSpec == nil || envSpec.CRI == nil {
		return &CRIConfigGenerator{
			Service: ytv1.CRIServiceNone,
		}
	}
	criSpec := envSpec.CRI
	config := &CRIConfigGenerator{
		Spec:           *criSpec,
		NRISpec:        envSpec.NRI,
		Runtime:        envSpec.Runtime,
		Service:        ptr.Deref(criSpec.CRIService, ytv1.CRIServiceContainerd),
		Isolated:       ptr.Deref(envSpec.Isolated, true),
		MonitoringPort: ptr.Deref(criSpec.MonitoringPort, consts.CRIServiceMonitoringPort),
	}
	if location := apihelpers.FindFirstLocation(spec.Locations, ytv1.LocationTypeImageCache); location != nil {
		config.StoragePath = &location.Path
	}
	return config
}

func (cri *CRIConfigGenerator) GetSocketPath() string {
	socketName := consts.CRIServiceSocketName
	if cri.Service == ytv1.CRIServiceContainerd {
		socketName = consts.ContainerdSocketName
	}
	if cri.StoragePath != nil {
		return path.Join(*cri.StoragePath, socketName)
	}
	// In non-overlayfs setup CRI could work without own location.
	return path.Join(consts.ConfigMountPoint, socketName)
}

func (cri *CRIConfigGenerator) GetCRIToolsEnv() []corev1.EnvVar {
	var env []corev1.EnvVar
	switch cri.Service {
	case ytv1.CRIServiceContainerd:
		// ctr
		env = append(env, corev1.EnvVar{Name: "CONTAINERD_ADDRESS", Value: cri.GetSocketPath()})
		env = append(env, corev1.EnvVar{Name: "CONTAINERD_NAMESPACE", Value: "k8s.io"})
		fallthrough
	case ytv1.CRIServiceCRIO:
		// crictl
		env = append(env, corev1.EnvVar{Name: "CONTAINER_RUNTIME_ENDPOINT", Value: "unix://" + cri.GetSocketPath()})
	}
	return env
}

func (cri *CRIConfigGenerator) GetCRIOSignaturePolicy() ([]byte, error) {
	// Allow any container images.
	policy := map[string]any{
		"default": []map[string]any{
			{
				"type": "insecureAcceptAnything",
			},
		},
	}
	return marshallYsonConfig(policy)
}

func (cri *CRIConfigGenerator) GetCRIOSeccompPrivilegedPolicy() ([]byte, error) {
	// See https://github.com/cri-o/cri-o/issues/9675
	policy := map[string]any{
		"defaultAction": "SCMP_ACT_ALLOW",
	}
	return marshallYsonConfig(policy)
}

func (cri *CRIConfigGenerator) GetCRIOConfig() ([]byte, error) {
	// See https://github.com/cri-o/cri-o/blob/main/docs/crio.conf.5.md

	crioAPI := map[string]any{
		"listen": cri.GetSocketPath(),
	}

	crioImage := map[string]any{
		"signature_policy": path.Join(consts.CRIOConfigMountPoint, consts.CRIOSignaturePolicyFileName),
	}

	if cri.Spec.ImagePullSecret != nil {
		secretPath := path.Join(consts.DockerSecretMountPath, consts.DockerSecretFileName)
		crioImage["global_auth_file"] = secretPath
		crioImage["pause_image_auth_file"] = secretPath
	}

	crioMetrics := map[string]any{}

	crioRuntimeRuntimes := map[string]any{
		runtimeNameRunc: map[string]any{
			"runtime_type": runtimeTypeOCI,
			"runtime_path": crioRuntimePathRunc,
			"allowed_annotations": []string{
				shmSizeAnnotation,
			},
			"monitor_cgroup": crioMonitorCgroup,
			"monitor_path":   crioMonitorPath,
		},
		runtimeNameCrun: map[string]any{
			"runtime_type": runtimeTypeOCI,
			"runtime_path": crioRuntimePathCrun,
			"allowed_annotations": []string{
				shmSizeAnnotation,
			},
			"monitor_cgroup": crioMonitorCgroup,
			"monitor_path":   crioMonitorPath,
		},
	}

	crioRuntime := map[string]any{
		"cgroup_manager":             "cgroupfs",
		"conmon_cgroup":              crioMonitorCgroup,
		"default_runtime":            runtimeNameCrun,
		"runtimes":                   crioRuntimeRuntimes,
		"privileged_seccomp_profile": path.Join(consts.CRIOConfigMountPoint, consts.CRIOSeccompPrivilegedFileName),
	}

	crio := map[string]any{
		"api":     crioAPI,
		"image":   crioImage,
		"metrics": crioMetrics,
		"runtime": crioRuntime,
	}

	config := map[string]any{
		"crio": crio,
	}

	if cri.StoragePath != nil {
		crio["root"] = *cri.StoragePath
	}

	if cri.Spec.SandboxImage != nil {
		crioImage["pause_image"] = *cri.Spec.SandboxImage
	}

	if cri.MonitoringPort != 0 {
		crioMetrics["enable_metrics"] = true
		crioMetrics["metrics_host"] = ""
		crioMetrics["metrics_port"] = cri.MonitoringPort
	}

	if nriSpec := cri.NRISpec; nriSpec != nil {
		nri := map[string]any{
			"enable_nri":              nriSpec.SocketPath != nil || nriSpec.PluginDir != nil,
			"nri_disable_connections": nriSpec.SocketPath == nil,
		}
		if sock := nriSpec.SocketPath; sock != nil {
			nri["nri_listen"] = *sock
		}
		if dir := nriSpec.PluginDir; dir != nil {
			nri["nri_plugin_dir"] = *dir
		}
		if dir := nriSpec.ConfigDir; dir != nil {
			nri["nri_plugin_config_dir"] = *dir
		}
		if timeout := nriSpec.RegistrationTimeout; timeout != nil {
			nri["nri_plugin_registration_timeout"] = timeout.Duration.String()
		}
		if timeout := nriSpec.RequestTimeout; timeout != nil {
			nri["nri_plugin_request_timeout"] = timeout.Duration.String()
		}
		crio["nri"] = nri
	}

	if cri.Runtime != nil && cri.Runtime.Nvidia != nil {
		crioRuntimeRuntimes[runtimeNameNvidia] = map[string]any{
			"runtime_type": runtimeTypeOCI,
			"runtime_path": runtimePathNvidia,
			"allowed_annotations": []string{
				shmSizeAnnotation,
			},
			"monitor_cgroup": crioMonitorCgroup,
			"monitor_path":   crioMonitorPath,
		}
		crioRuntime["default_runtime"] = runtimeNameNvidia
	}

	return marshallYsonConfig(config)
}

func (cri *CRIConfigGenerator) GetContainerdConfig() ([]byte, error) {
	const criPlugin = "io.containerd.grpc.v1.cri"
	runtimes, defaultRuntimeName := cri.getContainerdRuntimes()

	plugins := map[string]any{
		criPlugin: map[string]any{
			"sandbox_image":               cri.Spec.SandboxImage,
			"restrict_oom_score_adj":      true,
			"image_pull_progress_timeout": "5m0s",

			"cni": map[string]any{
				"conf_dir": "/etc/cni/net.d",
				"bin_dir":  "/usr/local/lib/cni",
			},

			"containerd": map[string]any{
				"default_runtime_name": defaultRuntimeName,
				"runtimes":             runtimes,
			},

			"registry": map[string]any{
				"config_path": cri.Spec.RegistryConfigPath,
			},
		},
	}

	// See https://github.com/containerd/containerd/blob/main/docs/cri/config.md
	config := map[string]any{
		"version": 2,
		"root":    cri.StoragePath,

		"grpc": map[string]any{
			"address": cri.GetSocketPath(),
			"uid":     0,
			"gid":     0,
		},

		"plugins":          plugins,
		"required_plugins": []string{criPlugin},
	}

	if cri.MonitoringPort != 0 {
		config["metrics"] = map[string]any{
			"address": fmt.Sprintf(":%d", cri.MonitoringPort),
		}
	}

	if nriSpec := cri.NRISpec; nriSpec != nil {
		nri := map[string]any{
			"disable":             nriSpec.SocketPath == nil && nriSpec.PluginDir == nil,
			"disable_connections": nriSpec.SocketPath == nil,
		}
		if sock := nriSpec.SocketPath; sock != nil {
			nri["socket_path"] = *sock
		}
		if dir := nriSpec.PluginDir; dir != nil {
			nri["plugin_path"] = *dir
		}
		if dir := nriSpec.ConfigDir; dir != nil {
			nri["plugin_config_path"] = *dir
		}
		if timeout := nriSpec.RegistrationTimeout; timeout != nil {
			nri["plugin_registration_timeout"] = timeout.Duration.String()
		}
		if timeout := nriSpec.RequestTimeout; timeout != nil {
			nri["plugin_request_timeout"] = timeout.Duration.String()
		}
		plugins["io.containerd.nri.v1.nri"] = nri
	}

	// TODO(khlebnikov): Refactor and remove this mess with formats.
	return marshallYsonConfig(config)
}

func (cri *CRIConfigGenerator) getContainerdRuntimes() (runtimes map[string]any, defaultRuntimeName string) {
	runtimes = map[string]any{
		runtimeNameRunc: map[string]any{
			"runtime_type": "io.containerd.runc.v2",
			"sandbox_mode": "podsandbox",
			"options": map[string]any{
				"SystemdCgroup": false,
			},
		},
	}
	defaultRuntimeName = runtimeNameRunc

	if cri.Runtime != nil {
		if cri.Runtime.Nvidia != nil {
			runtimes[runtimeNameNvidia] = map[string]any{
				"runtime_type": "io.containerd.runc.v2",
				"sandbox_mode": "podsandbox",
				"options": map[string]any{
					"BinaryName": runtimePathNvidia,
				},
			}
			defaultRuntimeName = runtimeNameNvidia
		}
		if cri.Runtime.Metax != nil {
			runtimes[runtimeNameMetax] = map[string]any{
				"runtime_type": "io.containerd.runc.v2",
				"sandbox_mode": "podsandbox",
				"options": map[string]any{
					"BinaryName": runtimePathMetax,
				},
			}
			defaultRuntimeName = runtimeNameMetax
		}
	}

	return runtimes, defaultRuntimeName
}

func (cri *CRIConfigGenerator) GetAdditionalEnvironmentVariables(spec *ytv1.ExecNodesSpec) map[string]string {
	if cri.Runtime == nil {
		return nil
	}
	if spec.GPUManager != nil && ptr.Deref(spec.GPUManager.GPUInfoProvider, ytv1.GPUInfoProviderGPUAgent) != ytv1.GPUInfoProviderGPUAgent {
		return nil
	}

	var gpuProvider string
	switch {
	case cri.Runtime == nil:
		return nil
	case cri.Runtime.Nvidia != nil:
		gpuProvider = "nvidia"
	case cri.Runtime.Metax != nil:
		gpuProvider = "metax"
	}

	if gpuProvider == "" {
		return nil
	}

	return map[string]string{
		// for gpuagent_runner.sh
		"YT_GPU_PROVIDER": gpuProvider,
	}
}

func (cri *CRIConfigGenerator) GetCommand(wrapper []string) (command []string, args []string) {
	var configs string
	switch cri.Service {
	case ytv1.CRIServiceContainerd:
		configs = consts.ContainerdConfigMountPoint
		args = []string{"--config", path.Join(configs, consts.ContainerdConfigFileName)}
	case ytv1.CRIServiceCRIO:
		configs = consts.CRIOConfigMountPoint
		args = []string{"--config", path.Join(configs, consts.CRIOConfigFileName), "--config-dir", ""}
	}

	command = append(command, "/bin/bash", path.Join(configs, consts.SetupCgroupScriptName))
	command = append(command, wrapper...)
	if !slices.Contains(command, "tini") {
		command = append(command, "tini", "--")
	}
	command = append(command, string(cri.Service))

	return command, args
}

// GetSetupCgroupScript generates script to setup nested cgroup v2:
// - setup cgroup namespace
// - move itself into sub-cgroup "init"
// - disable OOM group kill for container
// - set oom_score_adj to -900
// - do not enable OOM group kill for "init" - kubectl exec could put here task with high oom_score_adj
// - jobs will be started with memory.oom.group=1 and oom_score_adj=0
//
//nolint:dupword //no
func (cri *CRIConfigGenerator) GetSetupCgroupScript() ([]byte, error) {
	script := `#!/bin/bash
set -eux -o pipefail
findmnt /sys/fs/cgroup || mount -t cgroup2 cgroup2 /sys/fs/cgroup
if [ "$(cat /proc/self/cgroup)" != "0::/" ] ; then
  umount /sys/fs/cgroup
  exec unshare --cgroup /bin/bash "$0" "$@"
fi
mkdir /sys/fs/cgroup/init
echo $$ >/sys/fs/cgroup/init/cgroup.procs
controllers=($(</sys/fs/cgroup/cgroup.controllers))
echo ${controllers[@]/#/+} >/sys/fs/cgroup/cgroup.subtree_control
echo 0 >/sys/fs/cgroup/memory.oom.group
echo -900 >/proc/self/oom_score_adj
exec "$@"
`
	if cri.Spec.DeprecatedCgroupV1 {
		script = `#!/bin/bash
echo -900 >/proc/self/oom_score_adj
exec "$@"
`
	}
	return []byte(script), nil
}
