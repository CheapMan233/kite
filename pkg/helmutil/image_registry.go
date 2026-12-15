package helmutil

import (
	"strings"

	chart "helm.sh/helm/v4/pkg/chart/v2"
)

// publicImageRegistries 是 chart 里常见的公网镜像仓库前缀（含 registry-1.docker.io，
// 它包含 docker.io/ 子串，必须先替换长前缀）。
var publicImageRegistries = []string{
	"registry-1.docker.io/",
	"docker.io/",
	"ghcr.io/",
	"quay.io/",
	"gcr.io/",
	"k8s.gcr.io/",
	"registry.k8s.io/",
}

// RewriteImageRegistry 把 chart 里写死的公网镜像仓库改到指定的镜像仓（如 192.168.173.21）。
// 改的是模板内容和默认 values，用户自定义 values 由上层决定是否覆盖。
func RewriteImageRegistry(c *chart.Chart, registry string) {
	registry = strings.TrimSpace(registry)
	registry = strings.TrimPrefix(registry, "http://")
	registry = strings.TrimPrefix(registry, "https://")
	registry = strings.TrimRight(registry, "/")
	if registry == "" || c == nil {
		return
	}
	rewrite := func(s string) string {
		for _, p := range publicImageRegistries {
			s = strings.ReplaceAll(s, p, registry+"/")
		}
		return s
	}
	rewriteChartTree(c, rewrite)
}

// rewriteChartTree 递归处理 chart 及其子 chart：kube-prometheus-stack 这类
// 带 dependencies 的 chart，镜像写在子 chart 的模板/默认值里，只改顶层会漏。
func rewriteChartTree(c *chart.Chart, rewrite func(string) string) {
	if c == nil {
		return
	}
	for _, t := range c.Templates {
		if t != nil && len(t.Data) > 0 {
			t.Data = []byte(rewrite(string(t.Data)))
		}
	}
	if c.Values != nil {
		if v, ok := rewriteRegistryValues(c.Values, rewrite).(map[string]interface{}); ok {
			c.Values = v
		}
	}
	for _, dep := range c.Dependencies() {
		rewriteChartTree(dep, rewrite)
	}
}

func rewriteRegistryValues(v interface{}, rewrite func(string) string) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, vv := range x {
			out[k] = rewriteRegistryValues(vv, rewrite)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, vv := range x {
			out[i] = rewriteRegistryValues(vv, rewrite)
		}
		return out
	case string:
		return rewrite(x)
	default:
		return v
	}
}
