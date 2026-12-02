package environment

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// exportRetention 是导出目录的保留期：超过后自动清理。
const exportRetention = 7 * 24 * time.Hour

// DownloadExportHandler GET /export-tasks/:id/download
// 把一次导出产物目录打成 tar.gz 流式下载（不落中间文件）。
func DownloadExportHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var task model.ExportTask
	if err := model.DB.First(&task, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "export task not found"})
		return
	}
	if task.Status != "success" {
		c.JSON(http.StatusConflict, gin.H{"error": "导出未成功完成（" + task.Status + "）"})
		return
	}
	info, err := os.Stat(task.Dir)
	if err != nil || !info.IsDir() {
		c.JSON(http.StatusNotFound, gin.H{"error": "产物目录不存在（可能已过期清理）"})
		return
	}
	name := filepath.Base(task.Dir) + ".tar.gz"
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Header("Content-Type", "application/gzip")
	gz := gzip.NewWriter(c.Writer)
	tw := tar.NewWriter(gz)
	_ = filepath.Walk(task.Dir, func(p string, fi os.FileInfo, walkErr error) error {
		if walkErr != nil || p == task.Dir {
			return walkErr
		}
		rel, err := filepath.Rel(task.Dir, p)
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: filepath.ToSlash(filepath.Join(filepath.Base(task.Dir), rel)), ModTime: fi.ModTime(), Mode: int64(fi.Mode().Perm())}
		if fi.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			return tw.WriteHeader(hdr)
		}
		hdr.Typeflag = tar.TypeReg
		hdr.Size = fi.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	_ = tw.Close()
	_ = gz.Close()
}

// cleanupExports 清理超过保留期的导出目录；在每次导出结束后调用。
func cleanupExports(logf func(string, ...any)) {
	entries, err := os.ReadDir(ExportRoot)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-exportRetention)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(ExportRoot, e.Name())); err == nil && logf != nil {
			logf("清理过期导出目录 %s（超过 %d 天）", e.Name(), int(exportRetention.Hours()/24))
		}
	}
}

// redactRegistry 把日志里的内网地址替换成逻辑名（界面不出现 IP）。
func redactRegistry(s string) string {
	s = strings.ReplaceAll(s, CentralRegistry, "中心仓")
	s = strings.ReplaceAll(s, LocalRegistry, "本地仓")
	return s
}
