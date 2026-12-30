package components

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.ytsaurus.tech/yt/go/yson"
	"sigs.k8s.io/yaml"

	yeml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/pmezard/go-difflib/difflib"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/labeller"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/ypatch"
)

const (
	JsPrologue string = "module.exports = "
)

type ConfigFormat string

const (
	ConfigFormatText               ConfigFormat = "text"
	ConfigFormatYson               ConfigFormat = "yson"
	ConfigFormatJson               ConfigFormat = "json"
	ConfigFormatJsonWithJsPrologue ConfigFormat = "json_with_js_prologue"
	ConfigFormatToml               ConfigFormat = "toml"
	ConfigFormatYaml               ConfigFormat = "yaml"
	ConfigFormatHeader             ConfigFormat = "header"
	ConfigFormatFooter             ConfigFormat = "footer"
)

type TextGeneratorFunc func() ([]string, error)

type ConfigGeneratorFunc func() ([]byte, error)

type ConfigGenerator struct {
	FileName            string
	ConfigOverridesName string
	GlobalOverridesName string
	// Format is the desired serialization format for config map.
	// Note that conversion from YSON to Format (if needed) is performed as a very last
	// step of config generation pipeline.
	Format ConfigFormat
	// Generator must generate config in YSON.
	Generator ConfigGeneratorFunc
}

func YsonConfigGenerator(fileName string, generator ConfigGeneratorFunc) ConfigGenerator {
	return ConfigGenerator{
		FileName:  fileName,
		Format:    ConfigFormatYson,
		Generator: generator,
	}
}

func JoinTextLines(text []string) []byte {
	n := len(text)
	for _, line := range text {
		n += len(line)
	}
	var result strings.Builder
	result.Grow(n)
	for _, line := range text {
		result.WriteString(line)
		result.WriteString("\n")
	}
	return []byte(result.String())
}

func TextConfigGenerator(fileName string, generator TextGeneratorFunc) ConfigGenerator {
	return ConfigGenerator{
		FileName: fileName,
		Format:   ConfigFormatText,
		Generator: func() ([]byte, error) {
			text, err := generator()
			if err != nil {
				return nil, err
			}
			return JoinTextLines(text), nil
		},
	}
}

func ServerConfigGenerator(l *labeller.Labeller, generator ConfigGeneratorFunc) ConfigGenerator {
	configName := l.GetServerConfigName()
	return ConfigGenerator{
		FileName:            configName + ".yson",
		ConfigOverridesName: configName,
		GlobalOverridesName: consts.YtserverAllConfigOverrideName,
		Format:              ConfigFormatYson,
		Generator:           generator,
	}
}

type ConfigMapBuilder struct {
	labeller *labeller.Labeller
	apiProxy apiproxy.APIProxy

	generators []ConfigGenerator

	configOverrides *corev1.LocalObjectReference
	overridesMap    corev1.ConfigMap

	configMap *resources.ConfigMap
}

func NewConfigMapBuilder(
	labeller *labeller.Labeller,
	apiProxy apiproxy.APIProxy,
	name string,
	configOverrides *corev1.LocalObjectReference,
	generators ...ConfigGenerator,
) *ConfigMapBuilder {
	return &ConfigMapBuilder{
		labeller:        labeller,
		apiProxy:        apiProxy,
		configOverrides: configOverrides,
		configMap:       resources.NewConfigMap(name, labeller, apiProxy),
		generators:      generators,
	}
}

func (h *ConfigMapBuilder) AddGenerator(fileName string, format ConfigFormat, generator ConfigGeneratorFunc) {
	h.generators = append(h.generators, ConfigGenerator{
		FileName:  fileName,
		Format:    format,
		Generator: generator,
	})
}

func overrideYsonConfigs(base []byte, overrides []byte, format ConfigFormat) ([]byte, error) {
	switch format {
	case ConfigFormatHeader:
		return slices.Concat(overrides, base), nil
	case ConfigFormatFooter:
		return slices.Concat(base, overrides), nil
	}

	config := ypatch.OrderedValue{}
	err := yson.Unmarshal(base, &config)
	if err != nil {
		return nil, err
	}
	if format == ConfigFormatYaml {
		var config any
		if err = yeml.UnmarshalStrict(overrides, &config); err == nil {
			overrides, err = yson.Marshal(config)
		}
		if err != nil {
			return nil, err
		}
	}
	err = yson.Unmarshal(overrides, &config)
	if err != nil {
		return base, err
	}
	return yson.MarshalFormat(&config, yson.FormatPretty)
}

func (h *ConfigMapBuilder) GetConfigMapName() string {
	return h.configMap.Name()
}

func (h *ConfigMapBuilder) getConfig(descriptor ConfigGenerator) ([]byte, error) {
	name := h.GetConfigMapName()
	serializedConfig, err := descriptor.Generator()
	if err != nil {
		h.apiProxy.RecordWarning("Failure", fmt.Sprintf("Cannot build configmap/%s %q: %s",
			name, descriptor.FileName, err))
		return nil, fmt.Errorf("failed to generate configmap/%s %q: %w", name, descriptor.FileName, err)
	}

	if h.overridesMap.GetResourceVersion() != "" {
		overrides := []struct {
			Name   string
			Format ConfigFormat
		}{
			{fmt.Sprintf("%s.yaml", descriptor.GlobalOverridesName), ConfigFormatYaml},
			{fmt.Sprintf("%s.yson", descriptor.GlobalOverridesName), ConfigFormatYson},
			{fmt.Sprintf("%s.yaml", descriptor.ConfigOverridesName), ConfigFormatYaml},
			{descriptor.FileName, ConfigFormatYson}, // NOTE: Compat, we had yson overrides for toml.
			{fmt.Sprintf("%s--%s.yaml", name, descriptor.ConfigOverridesName), ConfigFormatYaml},
			{fmt.Sprintf("%s--%s", name, descriptor.FileName), ConfigFormatYson},
			{consts.ConfigOverridesHeaderPrefix + descriptor.FileName, ConfigFormatHeader},
			{consts.ConfigOverridesFooterPrefix + descriptor.FileName, ConfigFormatFooter},
			{fmt.Sprintf("%s--%s%s", name, consts.ConfigOverridesHeaderPrefix, descriptor.FileName), ConfigFormatHeader},
			{fmt.Sprintf("%s--%s%s", name, consts.ConfigOverridesFooterPrefix, descriptor.FileName), ConfigFormatFooter},
		}
		for _, override := range overrides {
			if value, ok := h.overridesMap.Data[override.Name]; ok {
				configWithOverrides, err := overrideYsonConfigs(serializedConfig, []byte(value), override.Format)
				if err != nil {
					h.apiProxy.RecordWarning("Failure", fmt.Sprintf("Cannot apply configmap/%s %q override %q: %s",
						name, descriptor.FileName, override.Name, err))
					return nil, fmt.Errorf("failed to apply configmap/%s %q override %q: %w",
						name, descriptor.FileName, override.Name, err)
				}
				h.apiProxy.RecordNormal("Override", fmt.Sprintf("Applied configmap/%s %q override %q",
					name, descriptor.FileName, override.Name))
				serializedConfig = configWithOverrides
			}
		}
	}

	switch descriptor.Format {
	case ConfigFormatJson, ConfigFormatJsonWithJsPrologue:
		var config any
		err := yson.Unmarshal(serializedConfig, &config)
		if err != nil {
			return nil, err
		}
		serializedConfig, err = json.Marshal(config)
		if err != nil {
			return nil, err
		}
		if descriptor.Format == ConfigFormatJsonWithJsPrologue {
			serializedConfig = append([]byte(JsPrologue), serializedConfig...)
		}
	case ConfigFormatToml:
		var config any
		err := yson.Unmarshal(serializedConfig, &config)
		if err != nil {
			return nil, err
		}

		var buf bytes.Buffer
		err = toml.NewEncoder(&buf).Encode(config)
		if err != nil {
			return nil, err
		}
		serializedConfig = buf.Bytes()
	case ConfigFormatYaml:
		var config any
		if err := yson.Unmarshal(serializedConfig, &config); err != nil {
			return nil, err
		}
		var err error
		serializedConfig, err = yaml.Marshal(config)
		if err != nil {
			return nil, err
		}
	}

	return serializedConfig, nil
}

func (h *ConfigMapBuilder) getCurrentConfigValue(fileName string) []byte {
	if !h.configMap.Exists() {
		return nil
	}

	data, exists := h.configMap.OldObject().Data[fileName]
	if !exists {
		return nil
	}
	return []byte(data)
}

func (h *ConfigMapBuilder) getAnnotation(ann string) string {
	return h.configMap.OldObject().Annotations[ann]
}

func (h *ConfigMapBuilder) setAnnotation(ann, value string) {
	metav1.SetMetaDataAnnotation(&h.configMap.NewObject().ObjectMeta, ann, value)
}

// isCurrent checks the observed inputs without regenerating the configuration.
// Overrides can change independently of the owner's generation.
func (h *ConfigMapBuilder) isCurrent() bool {
	if !h.Exists() || !h.configMap.IsUpdated() ||
		h.getAnnotation(consts.ConfigOverridesVersionAnnotationName) != h.overridesMap.ResourceVersion {
		return false
	}
	hash, err := resources.Hash(h.configMap.OldObject().Data)
	return err == nil && hash == h.getAnnotation(consts.ConfigHashAnnotationName)
}

func (h *ConfigMapBuilder) needReload() (ComponentStatus, error) {
	for _, descriptor := range h.generators {
		newConfig, err := h.getConfig(descriptor)
		if err != nil {
			return ComponentStatusBlocked("Config %s generation error: %v", descriptor.FileName, err), err
		}
		if curConfig := h.getCurrentConfigValue(descriptor.FileName); curConfig == nil && newConfig != nil {
			h.apiProxy.RecordNormal("Reconciliation", fmt.Sprintf("Config %s needs creation", descriptor.FileName))
			return ComponentStatusNeedUpdate("Config %s needs creation", descriptor.FileName), nil
		} else if !bytes.Equal(curConfig, newConfig) {
			diff := difflib.UnifiedDiff{
				A:        difflib.SplitLines(string(curConfig)),
				B:        difflib.SplitLines(string(newConfig)),
				FromFile: "old/" + descriptor.FileName,
				ToFile:   "new/" + descriptor.FileName,
				Context:  3,
			}
			configsDiff, err := difflib.GetUnifiedDiffString(diff)
			if err != nil {
				return ComponentStatusBlocked("Config %s diff generation error: %v", descriptor.FileName, err), err
			}
			h.apiProxy.RecordNormal("Reconciliation", fmt.Sprintf("Config %s needs reload. Diff:\n%s", descriptor.FileName, configsDiff))
			return ComponentStatusNeedUpdate("Config %s needs reload", descriptor.FileName), nil
		}
	}
	if h.configMap.IsAnnotationChanged(consts.InitJobReasonAnnotationName) {
		return ComponentStatusNeedUpdate("Annotation %s changed", consts.InitJobReasonAnnotationName), nil
	}
	return ComponentStatusReady(), nil
}

func (h *ConfigMapBuilder) Build() (*corev1.ConfigMap, error) {
	cm := h.configMap.Build()

	if version := h.overridesMap.ResourceVersion; version != "" {
		metav1.SetMetaDataAnnotation(&cm.ObjectMeta, consts.ConfigOverridesVersionAnnotationName, version)
	}

	for _, descriptor := range h.generators {
		if _, exists := cm.Data[descriptor.FileName]; exists {
			return nil, fmt.Errorf("duplicate config generator: %v", descriptor.FileName)
		}
		data, err := h.getConfig(descriptor)
		if err != nil {
			return nil, err
		}
		if data != nil {
			cm.Data[descriptor.FileName] = string(data)
		}
	}

	currentHash, err := resources.Hash(cm.Data)
	if err != nil {
		return nil, err
	}
	metav1.SetMetaDataAnnotation(&cm.ObjectMeta, consts.ConfigHashAnnotationName, currentHash)

	return cm, nil
}

func (h *ConfigMapBuilder) Sync(ctx context.Context) error {
	status, err := h.needReload()
	if err != nil {
		return err
	}
	if h.Exists() && !status.IsNeedUpdate() &&
		(h.isCurrent() || h.apiProxy.GetForeignController(h.configMap.OldObject()) != nil) {
		return nil
	}
	if err := h.checkOverwrite(); err != nil {
		return err
	}
	return h.configMap.Sync(ctx)
}

// checkOverwrite returns error if sync is going to replace content of configmap controlled by other resource.
// Resources with equal generated names could share configmap only while they generate the same content,
// otherwise they would overwrite each other endlessly.
func (h *ConfigMapBuilder) checkOverwrite() error {
	if h == nil || !h.Exists() {
		return nil
	}
	owner := h.apiProxy.GetForeignController(h.configMap.OldObject())
	if owner == nil {
		return nil
	}
	if status, err := h.needReload(); err != nil || !status.IsNeedUpdate() {
		return err
	}
	err := fmt.Errorf("configmap/%s with different content is already controlled by %s/%s, use unique spec.name for each resource",
		h.GetConfigMapName(), owner.Kind, owner.Name)
	h.apiProxy.RecordWarning("Conflict", err.Error())
	return err
}

func (h *ConfigMapBuilder) Fetch(ctx context.Context) error {
	if h.configOverrides != nil {
		name := h.configOverrides.Name
		err := h.apiProxy.FetchObject(ctx, name, &h.overridesMap)
		if err != nil {
			return err
		}
	}
	return h.configMap.Fetch(ctx)
}

func (h *ConfigMapBuilder) Exists() bool {
	return h.configMap.Exists()
}
