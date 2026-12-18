package ytconfig

import (
	"path"
	"regexp"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

const (
	QtworkerWorkerConfigFile   = "qtworker-worker.conf"
	QtworkerFSConfigFile       = "qtworker-fs.conf"
	QtworkerGatewaysConfigFile = "qtworker-gateways.conf"
	QtworkerInspectorPort      = 32391
)

// YQLWorkerConfig describes NYql.NProto.TWorkerConfig.
type YQLWorkerConfig struct {
	ProcessMode      string                   `prototext:"ProcessMode,enum"`
	Qt               QtWorkerConfig           `prototext:"Qt"`
	Logging          YQLWorkerLoggingConfig   `prototext:"Logging"`
	Inspector        YQLWorkerInspectorConfig `prototext:"Inspector"`
	Server           YQLWorkerServerConfig    `prototext:"Server"`
	Executor         YQLTaskExecutorConfig    `prototext:"Executor"`
	DisableUnwinding bool                     `prototext:"DisableUnwinding"`
}

type QtWorkerConfig struct {
	SocketDir    string `prototext:"SocketDir"`
	CorePort     uint32 `prototext:"CorePort"`
	CoreTaskPort uint32 `prototext:"CoreTaskPort"`
}

type YQLWorkerLoggingConfig struct {
	LogDest            []YQLWorkerLogDestination `prototext:"LogDest"`
	AllComponentsLevel string                    `prototext:"AllComponentsLevel,enum"`
	Format             YQLWorkerLogFormat        `prototext:"Format"`
}

type YQLWorkerLogDestination struct {
	Type   string `prototext:"Type,enum"`
	Target string `prototext:"Target,omitempty"`
}

type YQLWorkerLogFormat struct {
	IsStrict bool `prototext:"IsStrict"`
}

type YQLWorkerInspectorConfig struct {
	Hosts               []string `prototext:"Hosts"`
	Port                uint32   `prototext:"Port"`
	MaxInFlight         uint32   `prototext:"MaxInFlight"`
	SendTimeoutSeconds  uint32   `prototext:"SendTimeoutSeconds"`
	TotalTimeoutSeconds uint32   `prototext:"TotalTimeoutSeconds"`
	MaxSendRetries      uint32   `prototext:"MaxSendRetries"`
	RetryIntervalMillis uint32   `prototext:"RetryIntervalMillis"`
}

type YQLWorkerServerConfig struct {
	Threads             uint32 `prototext:"Threads"`
	MaxInFlight         uint32 `prototext:"MaxInFlight"`
	SendTimeoutSeconds  uint32 `prototext:"SendTimeoutSeconds"`
	TotalTimeoutSeconds uint32 `prototext:"TotalTimeoutSeconds"`
}

type YQLTaskExecutorConfig struct {
	Threads                   uint32                  `prototext:"Threads"`
	QueueMaxSize              uint32                  `prototext:"QueueMaxSize"`
	QueuePerUserMaxSize       uint32                  `prototext:"QueuePerUserMaxSize"`
	LoadUdfsDir               string                  `prototext:"LoadUdfsDir"`
	UdfResolverPath           string                  `prototext:"UdfResolverPath"`
	UdfDependencyStubPath     string                  `prototext:"UdfDependencyStubPath"`
	UdfResolverFilterSyscalls bool                    `prototext:"UdfResolverFilterSyscalls"`
	LogLimit                  string                  `prototext:"LogLimit"`
	TaskProcessTrackDir       string                  `prototext:"TaskProcessTrackDir"`
	RunDir                    string                  `prototext:"RunDir"`
	MemoryLimitMb             uint64                  `prototext:"MemoryLimitMb,omitempty"`
	YtTokenResolver           *YQLWorkerTokenResolver `prototext:"YtTokenResolver,omitempty"`
}

type YQLWorkerTokenResolver struct {
	YqlAgent *YQLTokenService `prototext:"YqlAgent"`
}

// YQLFileStorageConfig describes NYql.TFileStorageConfig.
type YQLFileStorageConfig struct {
	Path       string `prototext:"Path"`
	MaxFiles   uint32 `prototext:"MaxFiles"`
	MaxSizeMb  uint32 `prototext:"MaxSizeMb"`
	Threads    uint32 `prototext:"Threads"`
	RetryCount uint32 `prototext:"RetryCount"`
}

// YQLGatewaysConfig describes the subset of NYql.TGatewaysConfig used by qtworker.
type YQLGatewaysConfig struct {
	Yt      *YTGatewayConfig               `prototext:"Yt"`
	Fs      YQLFileStorageAdditionalConfig `prototext:"Fs"`
	SqlCore YQLSQLCoreConfig               `prototext:"SqlCore"`
}

type YQLFileStorageAdditionalConfig struct {
	AllowedURLs []YQLURLPattern `prototext:"AllowedUrls"`
}

type YQLURLPattern struct {
	Pattern string `prototext:"Pattern"`
	Alias   string `prototext:"Alias,omitempty"`
}

type YQLSQLCoreConfig struct {
	ExtendedTranslationFlags []YQLCoreAttr `prototext:"ExtendedTranslationFlags"`
}

type YQLCoreAttr struct {
	Name string   `prototext:"Name"`
	Args []string `prototext:"Args,omitempty"`
}

func (g *Generator) GetQtworkerWorkerConfig(spec *ytv1.YQLAgentSpec) *YQLWorkerConfig {
	if spec == nil {
		return nil
	}
	config := &YQLWorkerConfig{
		ProcessMode: "MULTI_PROCESS",
		Qt: QtWorkerConfig{
			SocketDir:    path.Join(GetYQLAgentRuntimePath(spec), "ipc"),
			CorePort:     21000,
			CoreTaskPort: 21001,
		},
		Logging: YQLWorkerLoggingConfig{
			LogDest: []YQLWorkerLogDestination{
				{
					Type:   "FILE",
					Target: path.Join(ChooseYQLAgentLoggingPath(spec), "qtworker.log"),
				},
				{
					Type: "STDERR",
				},
			},
			AllComponentsLevel: "INFO",
			Format: YQLWorkerLogFormat{
				IsStrict: false,
			},
		},
		Inspector: YQLWorkerInspectorConfig{
			Hosts:               []string{"127.0.0.1"},
			Port:                QtworkerInspectorPort,
			MaxInFlight:         7000,
			SendTimeoutSeconds:  60,
			TotalTimeoutSeconds: 120,
			MaxSendRetries:      60,
			RetryIntervalMillis: 1000,
		},
		Server: YQLWorkerServerConfig{
			Threads:             3,
			MaxInFlight:         7000,
			SendTimeoutSeconds:  60,
			TotalTimeoutSeconds: 120,
		},
		Executor: YQLTaskExecutorConfig{
			Threads:                   0,
			QueueMaxSize:              1000,
			QueuePerUserMaxSize:       50,
			LoadUdfsDir:               "/usr/lib/yql/trusted_udfs",
			UdfResolverPath:           "/usr/bin/udf_resolver",
			UdfDependencyStubPath:     "/usr/lib/libyql_udf_dep_stub.so",
			UdfResolverFilterSyscalls: true,
			LogLimit:                  "50M",
			TaskProcessTrackDir:       path.Join(GetYQLAgentRuntimePath(spec), "tasks"),
			RunDir:                    GetYQLAgentRuntimePath(spec),
		},
		DisableUnwinding: true,
	}
	if limit, ok := spec.Qtworker.Resources["forker"].Limits["memory"]; ok && limit.Sign() > 0 {
		config.Executor.MemoryLimitMb = uint64(max(int64(1), limit.Value()/(1024*1024)))
	}
	if spec.UseTokenResolver {
		config.Executor.YtTokenResolver = &YQLWorkerTokenResolver{
			YqlAgent: &YQLTokenService{
				UnixSocketPath: GetYQLTokenServiceSocket(spec),
			},
		}
	}
	return config
}

func (g *Generator) GetQtworkerFSConfig(spec *ytv1.YQLAgentSpec) *YQLFileStorageConfig {
	if spec == nil {
		return nil
	}
	// Match the native plugin's file-storage defaults.
	return &YQLFileStorageConfig{
		Path:       GetYQLAgentFileStoragePath(spec),
		MaxFiles:   8192,
		MaxSizeMb:  16384,
		Threads:    1,
		RetryCount: 3,
	}
}

func (g *Generator) GetQtworkerGatewaysConfig(spec *ytv1.YQLAgentSpec) *YQLGatewaysConfig {
	if spec == nil {
		return nil
	}
	localYtClusterFileURL := "yt://" + regexp.QuoteMeta(g.ytsaurus.Name) + "/"
	return &YQLGatewaysConfig{
		Yt: &YTGatewayConfig{
			GatewayThreads: 0,
			YTLogLevel:     "YL_INFO",
			MRJobBin:       "/usr/bin/mrjob",
			MRJobSystemLibsWithMD5: []FileWithMD5{
				{File: YQLAgentLibiconvPath},
				{File: YQLAgentLibidnPath},
			},
			YTDebugLogFile: path.Join(ChooseYQLAgentLoggingPath(spec), "qtworker-yt-debug.log"),
			YTDebugLogSize: 1048576,
			ClusterMapping: []YTClusterMapping{
				{
					Name:    g.ytsaurus.Name,
					Cluster: g.GetHTTPProxiesAddress(consts.DefaultHTTPProxyRole),
					Default: true,
				},
			},
			DefaultSettings: []YQLGatewayAttr{
				{
					Name:  "NativeYtTypeCompatibility",
					Value: "production",
				},
			},
		},
		Fs: YQLFileStorageAdditionalConfig{
			AllowedURLs: []YQLURLPattern{
				{Pattern: "^" + localYtClusterFileURL + ".*", Alias: "yt"},
				{Pattern: "^(?!" + localYtClusterFileURL + ").*"},
			},
		},
		SqlCore: YQLSQLCoreConfig{
			ExtendedTranslationFlags: []YQLCoreAttr{
				{
					Name: "Antlr4",
				},
			},
		},
	}
}
