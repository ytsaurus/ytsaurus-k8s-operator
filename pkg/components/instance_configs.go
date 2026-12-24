package components

import (
	"context"

	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/resources"
)

// instanceConfigs contains the configmaps that require an instance restart when changed.
// Configmaps reloaded independently, such as timbertruck's, are managed separately.
type instanceConfigs []*ConfigMapBuilder

func (configs instanceConfigs) Fetch(ctx context.Context) error {
	for _, config := range configs {
		if err := config.Fetch(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (configs instanceConfigs) Exists() bool {
	for _, config := range configs {
		if !config.Exists() {
			return false
		}
	}
	return true
}

func (configs instanceConfigs) Sync(ctx context.Context) error {
	for _, config := range configs {
		if err := config.Sync(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (configs instanceConfigs) checkOverwrite() error {
	for _, config := range configs {
		if err := config.checkOverwrite(); err != nil {
			return err
		}
	}
	return nil
}

// current uses the workload's observed override version: an equal configmap may be shared
// with another resource whose generation and override annotations differ from ours.
func (configs instanceConfigs) current(templateHash, overridesVersion string) bool {
	hashes := make([]string, 0, len(configs))
	for _, config := range configs {
		if !config.Exists() || config.overridesMap.ResourceVersion != overridesVersion {
			return false
		}
		hash, err := resources.Hash(config.configMap.OldObject().Data)
		if err != nil {
			return false
		}
		hashes = append(hashes, hash)
	}
	hash, err := combineConfigHashes(hashes)
	return err == nil && hash == templateHash
}

func (configs instanceConfigs) build() (string, error) {
	hashes := make([]string, 0, len(configs))
	for _, config := range configs {
		cm, err := config.Build()
		if err != nil {
			return "", err
		}
		hashes = append(hashes, cm.Annotations[consts.ConfigHashAnnotationName])
	}
	return combineConfigHashes(hashes)
}

func combineConfigHashes(hashes []string) (string, error) {
	// Keep the existing hash for components with a single configmap.
	if len(hashes) == 1 {
		return hashes[0], nil
	}
	return resources.Hash(hashes)
}
