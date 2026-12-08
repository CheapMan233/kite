package environment

import (
	"os"
	"path/filepath"
)

// baselineAssetsDir 是基线收集资产时读取的目录（baseline 包不反向依赖 environment）。
const baselineAssetsDir = "/data/clusterone/assets"

// ExportBaselineAssets 把内置清单导出到 /data/clusterone/assets，供「新建基线」自动收集。
// 已存在则跳过（不覆盖用户可能改过的版本）。
func ExportBaselineAssets() error {
	if err := os.MkdirAll(baselineAssetsDir, 0o755); err != nil {
		return err
	}
	files := map[string]string{
		"longhorn.yaml":           longhornManifest,
		"kubeblocks_crds.yaml":    kubeblocksCRDs,
		"tidb_operator_crds.yaml": tidbOperatorCRDs,
	}
	for name, content := range files {
		if content == "" {
			continue
		}
		path := filepath.Join(baselineAssetsDir, name)
		if _, err := os.Stat(path); err == nil {
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}
