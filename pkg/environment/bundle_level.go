package environment

import "github.com/zxh326/kite/pkg/model"

// 包级别判定（自动，不出现在 UI 上）：
//
//	模板含底座动作 + 有工作负载步骤 → 整包（base + 模板依赖）
//	模板只有底座动作               → 底座包（base）
//	模板没有底座动作               → 单包（middleware/business，只模板依赖）
//
// 为什么不让用户选：模板本身就声明了要装什么，级别由它决定；
// 手选级别会让「选了底座但模板不装底座」这类矛盾配置变得可提交。

// templateHasBase 判断模板步骤里是否包含底座类动作。
func templateHasBase(steps []model.TemplateStep) bool {
	for _, s := range steps {
		if s.Type == "builtin" && isBaseBuiltin(s.Builtin) {
			return true
		}
	}
	return false
}

// templateHasWorkload 判断模板是否有 chart/脚本类步骤（有才需要导出镜像/chart）。
func templateHasWorkload(steps []model.TemplateStep) bool {
	for _, s := range steps {
		switch s.Type {
		case "helm", "script", "sql":
			return true
		}
	}
	return false
}

// isBaseBuiltin 是底座类 builtin 动作的白名单。
func isBaseBuiltin(name string) bool {
	switch name {
	case "base", "bootstrap", "kk", "kubekey":
		return true
	}
	return false
}
