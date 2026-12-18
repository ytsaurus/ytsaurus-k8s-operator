package consts

import (
	"time"
)

const (
	ConfigMountPoint           = "/config"
	ConfigTemplateMountPoint   = "/config_template"
	HTTPSSecretMountPoint      = "/tls/https_secret"
	RPCProxySecretMountPoint   = "/tls/rpc_secret"
	BusServerSecretMountPoint  = "/tls/bus_secret"
	BusClientSecretMountPoint  = "/tls/bus_client_secret"
	CABundleMountPoint         = "/tls/ca_bundle"
	CARootBundleMountPoint     = "/etc/ssl/certs"
	JobHTTPSSecretMountPoint   = "/etc/ssl/ytsaurus-job-https"
	UIClustersConfigMountPoint = "/opt/app"
	UICustomConfigMountPoint   = "/opt/app/dist/server/configs/custom"
	UISecretsMountPoint        = "/opt/app/secrets"
	UIVaultMountPoint          = "/vault"
	SecretsMountBase           = "/var/run/secrets"
)

const (
	YTServerContainerName                 = "ytserver"
	PostprocessConfigContainerName        = "postprocess-config"
	PrepareLocationsContainerName         = "prepare-locations"
	PrepareSecretContainerName            = "prepare-secret"
	UIContainerName                       = "yt-ui"
	StrawberryContainerName               = "strawberry"
	HydraPersistenceUploaderContainerName = "hydra-persistence-uploader"
	TimbertruckContainerName              = "timbertruck"
	QtworkerMasterContainerName           = "qtworker-master"
	QtworkerCoreContainerName             = "qtworker-core"
	QtworkerForkerContainerName           = "qtworker-forker"
)

const (
	ClientConfigFileName = "client.yson"
	ClientConfigPathEnv  = "YT_DRIVER_CONFIG_PATH"

	YtserverAllConfigOverrideName = "ytserver-all"

	CypressPatchFileName         = "cypress-patch.yson"
	PendingCypressPatchFileName  = "pending-cypress-patch.yson"
	PreviousCypressPatchFileName = "previous-cypress-patch.yson"

	InitJobDefaultReason = "InitJob"
	InitJobScriptName    = "init-job-script.sh"

	PostprocessConfigScriptName               = "postprocess-config.sh"
	MasterCellsInitializationScriptName       = "master-cells-initialization.sh"
	ClusterInitializationScriptName           = "cluster-initialization.sh"
	MasterEnterReadOnlyScriptName             = "master-enter-read-only.sh"
	MasterExitReadOnlyScriptName              = "master-exit-read-only.sh"
	MasterCellsPreparationScriptName          = "master-cells-preparation.sh"
	MasterCellsWaitRegistrationScriptName     = "master-cells-wait-registration.sh"
	MasterCellsSettlementScriptName           = "master-cells-settlement.sh"
	MasterCellsCompletionScriptName           = "master-cells-completion.sh"
	OperationsArchiveInitializationScriptName = "operations-archive-initialization.sh"
	OperationsArchiveUpdateScriptName         = "operations-archive-update.sh"
	YQLAgentInitializationScriptName          = "yql-agent-initialization.sh"
	YQLAgentUpdateScriptName                  = "yql-agent-update.sh"

	ConfigOverridesHeaderPrefix = "header-"
	ConfigOverridesFooterPrefix = "footer-"

	UIClusterConfigFileName = "clusters-config.json"
	UISecretFileName        = "yt-interface-secret.json"
	CABundleFileName        = "ca.crt"
	CARootBundleFileName    = "ca-certificates.crt"
	// NOTE: See https://github.com/ytsaurus/ytsaurus/issues/1524
	SSLCertFileKey      = "SSL_CERT_FILE"
	SSLCertDirKey       = "SSL_CERT_DIR"
	RequestsCABundleKey = "REQUESTS_CA_BUNDLE"

	JobHTTPSCertificateFileKey = "YT_JOB_HTTPS_CERTIFICATE_FILE"
	JobHTTPSPrivateKeyFileKey  = "YT_JOB_HTTPS_PRIVATE_KEY_FILE"

	TokenSecretKey = "YT_TOKEN"
	TokenFileName  = "token"
)

const (
	JobsContainerName = "jobs"

	SetupCgroupScriptName = "setup-cgroup.sh"

	CRIServiceSocketName = "cri.sock"

	CRIOConfigVolumeName          = "config-crio"
	CRIOConfigMountPoint          = "/config/crio"
	CRIOConfigFileName            = "crio.conf"
	CRIOSignaturePolicyFileName   = "policy.json"
	CRIOSeccompPrivilegedFileName = "seccomp-privileged.json"

	CRINamespace  = "yt"
	CRIBaseCgroup = "/yt"

	ContainerdConfigVolumeName = "config-containerd"
	ContainerdConfigMountPoint = "/config/containerd"
	ContainerdSocketName       = "containerd.sock"
	ContainerdConfigFileName   = "containerd.toml"

	DockerSecretVolumeName = "image-pull-secret"
	DockerSecretMountPath  = "/config/image-pull-secret"
	DockerSecretFileName   = "config.json"

	TimbertruckConfigMountPoint = "/etc/timbertruck"
)

const (
	ConfigTemplateVolumeName  = "config-template"
	ConfigVolumeName          = "config"
	HTTPSSecretVolumeName     = "https-secret"
	RPCProxySecretVolumeName  = "rpc-secret"
	BusServerSecretVolumeName = "bus-secret"
	BusClientSecretVolumeName = "bus-client-secret"
	CARootBundleVolumeName    = "ca-root-bundle"
	CABundleVolumeName        = "ca-bundle"
	JobHTTPSSecretVolumeName  = "job-https-secret"
	InitScriptVolumeName      = "init-script"
	UIVaultVolumeName         = "vault"
	UISecretsVolumeName       = "secrets"
	TimbertruckWorkDirName    = "timbertruck"
	YQLAgentTokenVolumeName   = "yql-agent-secret"
	YQLExecTokenVolumeName    = "yql-agent-exec-secret"
)

const (
	// Pass certificates via secure vault too - to avoid logging bulky values
	BusCABundleVaultName          = "YT_BUS_CA_BUNDLE"
	BusClientCertificateVaultName = "YT_BUS_CLIENT_CERTIFICATE"
	BusClientPrivateKeyVaultName  = "YT_BUS_CLIENT_PRIVATE_KEY"
	BusServerCertificateVaultName = "YT_BUS_SERVER_CERTIFICATE"
	BusServerPrivateKeyVaultName  = "YT_BUS_SERVER_PRIVATE_KEY"

	SecureVaultEnvPrefix = "YT_SECURE_VAULT_"
)

const (
	HTTPSSecretUpdatePeriod = time.Second * 60
)
