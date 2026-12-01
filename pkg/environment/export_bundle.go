package environment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
)

// ExportRoot 离线交付包落盘的根目录
const ExportRoot = "/data/clusterone/exports"

var refSafeRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// imageTarName 把镜像引用转成安全的 tar 文件名：ns_name_tag.tar
func imageTarName(ref string) string {
	r := strings.TrimPrefix(ref, CentralRegistry+"/")
	r = strings.TrimPrefix(r, LocalRegistry+"/")
	r = strings.ReplaceAll(r, "/", "_")
	r = strings.ReplaceAll(r, ":", "_")
	return refSafeRe.ReplaceAllString(r, "_") + ".tar"
}

// ExportBundleHandler POST /api/v1/_clusters/:cluster/env-templates/:id/export
// 异步把模板依赖的 chart 与镜像拉下来落到 /data/clusterone/exports/<dir>。
func ExportBundleHandler(c *gin.Context) {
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
	var req struct {
		Namespace string               `json:"namespace"`
		Steps     []model.TemplateStep `json:"steps"`
	}
	_ = c.ShouldBindJSON(&req)

	steps := req.Steps
	if len(steps) == 0 {
		if err := json.Unmarshal([]byte(tpl.Steps), &steps); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		ns = "pess-export"
	}
	clusterName := c.Param("cluster")
	if clusterName == "" {
		clusterName = c.GetHeader("x-cluster-name")
	}

	dir := filepath.Join(ExportRoot, fmt.Sprintf("%s-%s", refSafeRe.ReplaceAllString(tpl.Name, "_"), time.Now().Format("20060102-150405")))
	task := model.ExportTask{
		TemplateID: tpl.ID, TemplateName: tpl.Name, Cluster: clusterName,
		Status: "running", Dir: dir,
	}
	if err := model.DB.Create(&task).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	go func() {
		var sb strings.Builder
		logf := func(format string, args ...any) {
			fmt.Fprintf(&sb, format+"\n", args...)
			model.DB.Model(&model.ExportTask{}).Where("id = ?", task.ID).Update("log", sb.String())
		}
		status := "success"
		if err := runExport(context.Background(), cs, tpl.Name, steps, ns, dir, logf); err != nil {
			status = "failed"
			logf("失败: %v", err)
		}
		model.DB.Model(&model.ExportTask{}).Where("id = ?", task.ID).Updates(map[string]any{
			"status": status, "log": sb.String(),
		})
	}()

	c.JSON(http.StatusAccepted, gin.H{"taskId": task.ID, "dir": dir, "status": "running"})
}

// runExport 真正执行导出：先出清单，再逐个拉 chart 与镜像。
func runExport(ctx context.Context, cs *cluster.ClientSet, tplName string, steps []model.TemplateStep, ns, dir string, logf func(string, ...any)) error {
	if err := os.MkdirAll(filepath.Join(dir, "charts"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		return err
	}

	logf("解析模板 %s 的依赖…", tplName)
	m := buildExportManifest(ctx, cs, tplName, steps, ns)
	logf("chart %d 个，镜像 %d 个，缺失 %d 项", len(m.Charts), len(m.Images), len(m.Missing))
	if !m.OK {
		return fmt.Errorf("依赖不完整（%d 项缺失），拒绝导出：%s", len(m.Missing), strings.Join(m.Missing, "; "))
	}

	// 1) chart：helm pull 到 charts/
	for _, ch := range m.Charts {
		logf("拉取 chart %s/%s:%s", ch.Project, ch.Chart, ch.Version)
		cmd := exec.CommandContext(ctx, "helm", "pull",
			"oci://"+CentralRegistry+"/"+ch.Project+"/"+ch.Chart,
			"--version", ch.Version, "-d", filepath.Join(dir, "charts"), "--plain-http")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("拉取 chart %s 失败: %v %s", ch.Chart, err, strings.TrimSpace(string(out)))
		}
	}

	// 2) 镜像：docker pull + docker save 到 images/
	for _, img := range m.Images {
		logf("导出镜像 %s", img.Source)
		if out, err := exec.CommandContext(ctx, "docker", "pull", img.Source).CombinedOutput(); err != nil {
			return fmt.Errorf("docker pull %s 失败: %v %s", img.Source, err, strings.TrimSpace(string(out)))
		}
		tar := filepath.Join(dir, "images", imageTarName(img.Source))
		if out, err := exec.CommandContext(ctx, "docker", "save", "-o", tar, img.Source).CombinedOutput(); err != nil {
			return fmt.Errorf("docker save %s 失败: %v %s", img.Source, err, strings.TrimSpace(string(out)))
		}
	}
	logf("镜像与 chart 已落地: %s", dir)

	// 3) 写交付清单：images.yaml（与 k8s-deploy 现有格式对齐）+ checksums.txt
	if err := writeBundleManifests(dir, m); err != nil {
		return err
	}
	logf("已写入 images.yaml / checksums.txt")
	return nil
}

// writeBundleManifests 生成交付包的自描述文件。
func writeBundleManifests(dir string, m ExportManifest) error {
	var y strings.Builder
	y.WriteString("# 离线交付包镜像清单（由 ClusterOne 导出，勿手工修改）\n")
	y.WriteString("version: 1.0.0\n")
	y.WriteString(fmt.Sprintf("template: %q\n", m.Template))
	y.WriteString(fmt.Sprintf("exported_at: %q\n", time.Now().Format(time.RFC3339)))
	y.WriteString("charts:\n")
	for _, c := range m.Charts {
		y.WriteString(fmt.Sprintf("  - ref: %q\n    project: %q\n    chart: %q\n    version: %q\n",
			c.Ref, c.Project, c.Chart, c.Version))
	}
	y.WriteString("images:\n")
	for _, img := range m.Images {
		y.WriteString(fmt.Sprintf("  - file: images/%s\n    source: %q\n    target: %q\n    digest: %q\n",
			imageTarName(img.Source), img.Source, img.LocalRef, img.Digest))
	}
	if err := os.WriteFile(filepath.Join(dir, "images.yaml"), []byte(y.String()), 0o644); err != nil {
		return err
	}
	// checksums.txt：对每个 tar 算 sha256，装机前校验用
	var cs strings.Builder
	for _, img := range m.Images {
		tar := filepath.Join(dir, "images", imageTarName(img.Source))
		sum, err := sha256File(tar)
		if err != nil {
			return err
		}
		cs.WriteString(fmt.Sprintf("%s  images/%s\n", sum, imageTarName(img.Source)))
	}
	return os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(cs.String()), 0o644)
}

// sha256File 计算文件 sha256。
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ListExportTasksHandler GET /export-tasks
func ListExportTasksHandler(c *gin.Context) {
	var list []model.ExportTask
	if err := model.DB.Order("id desc").Limit(50).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// GetExportTaskHandler GET /export-tasks/:id
func GetExportTaskHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.ExportTask
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	c.JSON(http.StatusOK, t)
}
