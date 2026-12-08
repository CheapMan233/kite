package baseline

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Root 是基线存放根目录：<Root>/<kind>/<version>/{manifest.json,...}，<Root>/<kind>/current 记录当前生效版本。
const Root = "/data/clusterone/baselines"

// Manifest 描述一个基线版本（只读，新增版本不改老版本）。
type Manifest struct {
	Kind       string            `json:"kind"`
	Version    string            `json:"version"`
	Note       string            `json:"note"`
	K8sVersion string            `json:"k8sVersion,omitempty"`
	Components []string          `json:"components"`
	Images     []string          `json:"images"`
	Charts     map[string]string `json:"charts"`
	Source     string            `json:"source"`
	CreatedAt  time.Time         `json:"createdAt"`
}

// Dir 返回某个基线当前生效版本的目录（无基线或未设置时返回空串）。
// 下发链路用它来「回退到上一个基线」：读 current 指向的目录而不是最新目录。
func Dir(kind string) string {
	v := Current(kind)
	if v == "" {
		return ""
	}
	d := versionDir(kind, v)
	if _, err := os.Stat(filepath.Join(d, "manifest.json")); err != nil {
		return ""
	}
	return d
}

// EffectiveK8sVersion 返回 k8s 基线当前生效版本对应的 Kubernetes 版本（如 v1.28.8）。
func EffectiveK8sVersion() string {
	d := Dir("k8s")
	if d == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(d, "manifest.json"))
	if err != nil {
		return ""
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return ""
	}
	return m.K8sVersion
}

// EffectiveChartVersion 返回某类基线当前生效版本里指定 chart 的版本（无则空串）。
func EffectiveChartVersion(kind, chart string) string {
	d := Dir(kind)
	if d == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(d, "manifest.json"))
	if err != nil {
		return ""
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return ""
	}
	return m.Charts[chart]
}

// Info 是列表项：基线 + 是否为当前生效版本。
type Info struct {
	Manifest
	Current bool `json:"current"`
}

func kindDir(kind string) string { return filepath.Join(Root, kind) }

func versionDir(kind, version string) string { return filepath.Join(kindDir(kind), version) }

// Current 返回某个基线类型当前生效的版本（空表示未设置）。
func Current(kind string) string {
	b, err := os.ReadFile(filepath.Join(kindDir(kind), "current"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// SetCurrent 切换某个基线类型生效的版本（即回退/前进到该版本）。
func SetCurrent(kind, version string) error {
	if _, err := os.Stat(filepath.Join(versionDir(kind, version), "manifest.json")); err != nil {
		return fmt.Errorf("基线 %s/%s 不存在", kind, version)
	}
	if err := os.MkdirAll(kindDir(kind), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(kindDir(kind), "current"), []byte(version+"\n"), 0o644)
}

// List 列出所有基线类型与版本。支持两级 kind（如 middleware/mysql）。
func List() ([]Info, error) {
	entries, err := os.ReadDir(Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		kind := e.Name()
		items := scanKind(kind)
		if len(items) > 0 {
			out = append(out, items...)
			continue
		}
		// 一级目录本身不是 kind，则把子目录当作两级 kind（middleware/mysql 等）
		subs, err := os.ReadDir(kindDir(kind))
		if err != nil {
			continue
		}
		for _, s := range subs {
			if !s.IsDir() {
				continue
			}
			out = append(out, scanKind(kind+"/"+s.Name())...)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// scanKind 扫描某个 kind 下所有版本目录。
func scanKind(kind string) []Info {
	cur := Current(kind)
	vers, err := os.ReadDir(kindDir(kind))
	if err != nil {
		return nil
	}
	var out []Info
	for _, v := range vers {
		if !v.IsDir() {
			continue
		}
		m, err := readManifest(kind, v.Name())
		if err != nil {
			continue
		}
		out = append(out, Info{Manifest: *m, Current: v.Name() == cur})
	}
	return out
}

func readManifest(kind, version string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(versionDir(kind, version), "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Get 读取单个基线。
func Get(kind, version string) (*Manifest, error) { return readManifest(kind, version) }

// CreateOptions 新建基线的参数：sourceDir 为内容来源目录（可空，只登记清单）。
type CreateOptions struct {
	Kind       string            `json:"kind"`
	Version    string            `json:"version"`
	Note       string            `json:"note"`
	K8sVersion string            `json:"k8sVersion"`
	SourceDir  string            `json:"sourceDir"`
	Components []string          `json:"components"`
	Images     []string          `json:"images"`
	Charts     map[string]string `json:"charts"`
}

// Create 新建一个基线版本；同版本已存在则报错（基线只增不改）。
func Create(o CreateOptions) (*Manifest, error) {
	if o.Kind == "" || o.Version == "" {
		return nil, fmt.Errorf("kind 和 version 必填")
	}
	target := versionDir(o.Kind, o.Version)
	if _, err := os.Stat(target); err == nil {
		return nil, fmt.Errorf("基线 %s/%s 已存在（基线只能新增，不能覆盖）", o.Kind, o.Version)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return nil, err
	}
	if o.SourceDir != "" {
		if err := copyTree(o.SourceDir, target); err != nil {
			return nil, fmt.Errorf("复制基线内容失败: %w", err)
		}
	}
	// 按类型自动收集资产（k8s 硬链底座包、middleware 拉 chart、longhorn 复制清单），
	// 否则下载下来的基线包里只有一个 manifest.json。
	components, images, charts, cerr := collectAssets(o.Kind, o.Version, target, &o)
	if cerr != nil {
		return nil, fmt.Errorf("收集基线资产失败: %w", cerr)
	}
	m := Manifest{
		Kind:       o.Kind,
		Version:    o.Version,
		Note:       o.Note,
		K8sVersion: o.K8sVersion,
		Components: components,
		Images:     images,
		Charts:     charts,
		Source:     o.SourceDir,
		CreatedAt:  time.Now(),
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(target, "manifest.json"), b, 0o644); err != nil {
		return nil, err
	}
	return &m, nil
}

// copyTree 递归复制目录（跳过 manifest.json，由 Create 自己写）。
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if info.Name() == "manifest.json" {
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode())
	})
}
