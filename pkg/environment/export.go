package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
	kregistry "github.com/zxh326/kite/pkg/registry"
)

// LocalRegistry 离线交付包里节点本地仓库的地址。离线分发时镜像从这里拉，不依赖中心仓。
const LocalRegistry = "registry.cnit.local:5000"

// ExportImage 交付包里需要的一个镜像。
type ExportImage struct {
	// Source 是当前验证环境里实际使用的引用（中心仓）
	Source string `json:"source"`
	// LocalRef 是搬到离线包后在节点本地仓库里的引用
	LocalRef string `json:"localRef"`
	Digest   string `json:"digest,omitempty"`
	Found    bool   `json:"found"`
	Err      string `json:"err,omitempty"`
}

// ExportChart 交付包里需要的一个 chart。
type ExportChart struct {
	Project string `json:"project"`
	Chart   string `json:"chart"`
	Version string `json:"version"`
	Ref     string `json:"ref"`
}

// ExportManifest 模板的导出清单：交付包里需要哪些 chart 和镜像。
type ExportManifest struct {
	Template string        `json:"template"`
	Charts   []ExportChart `json:"charts"`
	Images   []ExportImage `json:"images"`
	Missing  []string      `json:"missing"`
	OK       bool          `json:"ok"`
}

var (
	imageRefRe  = regexp.MustCompile(`(?m)^\s*image:\s*["']?([A-Za-z0-9._/@:-]+)`)
	baseImageRe = regexp.MustCompile(`(?m)^\s*baseImage:\s*["']?([A-Za-z0-9._/@:-]+)`)
	versionRe   = regexp.MustCompile(`(?m)^\s*version:\s*["']?([A-Za-z0-9._-]+)`)
)

// scanImages 从渲染结果里提取所有镜像引用（含 initContainers）。
// tidb 这类 CR 用的是 baseImage + version 两段式，这里拼成完整引用。
func scanImages(manifest string) []string {
	seen := map[string]bool{}
	var out []string
	validImage := regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]*(:[a-zA-Z0-9._-]+)?$`)
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			return
		}
		// 渲染结果里的配置文本（如 values 中的 type:/minLength:/description:）不是镜像，跳过
		if !validImage.MatchString(ref) {
			return
		}
		seen[ref] = true
		out = append(out, ref)
	}
	for _, m := range imageRefRe.FindAllStringSubmatch(manifest, -1) {
		add(m[1])
	}
	// tidb 这类 CR：一份文档里有一个 cluster 级 version，所有 baseImage 共用它
	for _, doc := range splitDocs(manifest) {
		bases := baseImageRe.FindAllStringSubmatch(doc, -1)
		if len(bases) == 0 {
			continue
		}
		tag := ""
		if v := versionRe.FindStringSubmatch(doc); len(v) == 2 {
			tag = v[1]
		}
		for _, b := range bases {
			if tag != "" {
				add(strings.TrimSpace(b[1]) + ":" + tag)
			} else {
				add(strings.TrimSpace(b[1]))
			}
		}
	}
	return out
}

// splitImageRef 拆分 host/ns/name:tag 为 (project, repo, tag)。
// 中心仓只支持一层 project，所以 project 取路径第一段，其余作为 repo。
// 外部 registry 前缀（quay.io/docker.io/ghcr.io/registry.k8s.io）会先被跳过，
// 否则会拿 host 名当 Harbor 项目名。
func splitImageRef(ref string) (project, repo, tag string, ok bool) {
	ref = strings.TrimPrefix(ref, CentralRegistry+"/")
	ref = strings.TrimPrefix(ref, LocalRegistry+"/")
	tag = "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		tag = ref[i+1:]
		ref = ref[:i]
	}
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", false
	}
	if strings.Contains(parts[0], ".") || strings.Contains(parts[0], ":") || parts[0] == "localhost" {
		ref = parts[1]
		parts = strings.SplitN(ref, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", "", "", false
		}
	}
	return parts[0], parts[1], tag, true
}

// ExportManifestHandler GET /api/v1/_clusters/:cluster/env-templates/:id/export-manifest
// 把模板解析成「离线交付包需要什么」：chart 清单 + 镜像清单（带 digest 固化）。
// 只读，不拉取任何产物，用在下发前判断交付包是否完整。
func ExportManifestHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var tpl model.EnvironmentTemplate
	if err := model.DB.First(&tpl, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	var steps []model.TemplateStep
	if err := json.Unmarshal([]byte(tpl.Steps), &steps); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	ns := strings.TrimSpace(c.Query("namespace"))
	if ns == "" {
		ns = "pess-export-preview"
	}
	res := buildExportManifest(withReadOnlyRender(c.Request.Context()), cs, tpl.Name, steps, ns)
	c.JSON(http.StatusOK, res)
}

// buildExportManifest 遍历模板步骤，收集 chart 与镜像并校验存在性。
func buildExportManifest(ctx context.Context, cs *cluster.ClientSet, tplName string, steps []model.TemplateStep, ns string) ExportManifest {
	res := ExportManifest{Template: tplName, Charts: []ExportChart{}, Images: []ExportImage{}, Missing: []string{}}
	reg := kregistry.NewRegistry()

	chartSeen := map[string]bool{}
	imageSeen := map[string]bool{}

	addImages := func(manifest string) {
		for _, ref := range scanImages(manifest) {
			if imageSeen[ref] {
				continue
			}
			imageSeen[ref] = true
			// LocalRef 必须带本地仓前缀：ref 可能是裸名（如 pingcap/tidb-operator），
			// 直接沿用时 docker push 会去 Docker Hub；统一重写为 registry.cnit.local:5000/xxx。
			localRef := strings.Replace(ref, CentralRegistry, LocalRegistry, 1)
			if !strings.HasPrefix(ref, CentralRegistry+"/") && !strings.HasPrefix(ref, LocalRegistry+"/") {
				localRef = LocalRegistry + "/" + ref
			}
			img := ExportImage{Source: ref, LocalRef: localRef}
			project, repo, tag, ok := splitImageRef(ref)
			if !ok {
				img.Err = "无法解析镜像引用"
				res.Missing = append(res.Missing, ref)
				res.Images = append(res.Images, img)
				continue
			}
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			digest, derr := reg.ResolveImageDigest(dctx, project, repo, tag)
			cancel()
			if derr != nil {
				img.Err = derr.Error()
				res.Missing = append(res.Missing, ref)
			} else {
				img.Digest = digest
				img.Found = true
			}
			res.Images = append(res.Images, img)
		}
	}

	for _, s := range steps {
		targetNS := s.Namespace
		if targetNS == "" {
			targetNS = ns
		}
		switch s.Type {
		case "helm":
			// 模板里的 version 常是镜像 tag（如 V2.04.01-test01），直接作为 --version 传给
			// helm pull 会被当成 SemVer 约束解析而报 "improper constraint"；先解析成 chart tag。
			version := s.Version
			if cv, _ := resolveChartRef(ctx, s.Project, s.Chart, s.Version); cv != "" {
				version = cv
			} else if version == "" {
				version = "0.1.0"
			}
			key := s.Project + "/" + s.Chart + ":" + version
			if !chartSeen[key] {
				chartSeen[key] = true
				res.Charts = append(res.Charts, ExportChart{
					Project: s.Project, Chart: s.Chart, Version: version,
					Ref: "oci://" + CentralRegistry + "/" + s.Project + "/" + s.Chart + ":" + version,
				})
			}
			manifest, err := renderChart(ctx, cs, targetNS, s.Name, s.Project, s.Chart, s.Version, "", "", io.Discard)
			if err != nil {
				res.Missing = append(res.Missing, fmt.Sprintf("chart %s/%s 渲染失败: %v", s.Project, s.Chart, err))
				continue
			}
			addImages(manifest)
		case "builtin":
			// 数据库选 TiDB 时走的是 chart 安装，不是清单切片，要单独展开
			if s.Builtin == "middleware-mysql" && strings.ToLower(strings.TrimSpace(s.Params["db"])) == "tidb" {
				for _, ch := range []struct{ chart, version string }{
					{"tidb-operator", "v1-canary"},
					{"tidb", "0.1.0"},
				} {
					key := "middleware/" + ch.chart + ":" + ch.version
					if !chartSeen[key] {
						chartSeen[key] = true
						res.Charts = append(res.Charts, ExportChart{
							Project: "middleware", Chart: ch.chart, Version: ch.version,
							Ref: "oci://" + CentralRegistry + "/middleware/" + ch.chart + ":" + ch.version,
						})
					}
					manifest, err := renderChart(ctx, cs, targetNS, ch.chart, "middleware", ch.chart, ch.version, "", "", io.Discard)
					if err != nil {
						res.Missing = append(res.Missing, fmt.Sprintf("chart middleware/%s 渲染失败: %v", ch.chart, err))
						continue
					}
					addImages(manifest)
				}
				continue
			}
			if comp, ok := middlewareComponentByKey(s.Builtin); ok {
				mfs := selectDocs(middlewareManifests(targetNS), comp.Objects)
				mfs = replaceImageTag(mfs, comp.ImageRepos, s.Params["version"])
				addImages(mfs)
			} else if s.Builtin == "middleware" {
				addImages(middlewareManifests(targetNS))
			}
		}
	}

	sort.Slice(res.Charts, func(i, j int) bool {
		if res.Charts[i].Project != res.Charts[j].Project {
			return res.Charts[i].Project < res.Charts[j].Project
		}
		return res.Charts[i].Chart < res.Charts[j].Chart
	})
	sort.Slice(res.Images, func(i, j int) bool { return res.Images[i].Source < res.Images[j].Source })
	res.OK = len(res.Missing) == 0
	return res
}
