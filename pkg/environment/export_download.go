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
	if task.Deleted {
		c.JSON(http.StatusGone, gin.H{"error": "产物已被删除"})
		return
	}
	tarPath := task.Dir + ".tar.gz"
	if _, err := os.Stat(tarPath); err == nil {
		c.Header("Content-Disposition", `attachment; filename="`+filepath.Base(tarPath)+`"`)
		c.Header("Content-Type", "application/gzip")
		c.File(tarPath)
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

// DeleteExportTaskHandler DELETE /export-tasks/:id
// 删除一次导出产物（目录 + tar.gz）；任务记录保留并标记 deleted，供页面置灰下载按钮。
func DeleteExportTaskHandler(c *gin.Context) {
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
	if task.Status == "running" {
		c.JSON(http.StatusConflict, gin.H{"error": "构建进行中，暂不能删除"})
		return
	}
	_ = os.RemoveAll(task.Dir)
	_ = os.Remove(task.Dir + ".tar.gz")
	model.DB.Model(&model.ExportTask{}).Where("id = ?", task.ID).Update("deleted", true)
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// exportArtifactExists 判断产物是否还在（未删除且目录或 tar.gz 存在）。
func exportArtifactExists(t model.ExportTask) bool {
	if t.Deleted {
		return false
	}
	if _, err := os.Stat(t.Dir + ".tar.gz"); err == nil {
		return true
	}
	if st, err := os.Stat(t.Dir); err == nil && st.IsDir() {
		return true
	}
	return false
}

// cleanupExports 清理超过保留期的导出目录与对应 tar.gz；在每次导出结束后调用。
func cleanupExports(logf func(string, ...any)) {
	entries, err := os.ReadDir(ExportRoot)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-exportRetention)
	for _, e := range entries {
		p := filepath.Join(ExportRoot, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !e.IsDir() {
			// 目录删掉后可能留下同名 tar.gz，这里顺手清理孤立压缩包
			if strings.HasSuffix(e.Name(), ".tar.gz") && info.ModTime().Before(cutoff) {
				if _, err := os.Stat(strings.TrimSuffix(p, ".tar.gz")); err != nil {
					_ = os.Remove(p)
				}
			}
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.RemoveAll(p); err == nil {
			_ = os.Remove(p + ".tar.gz")
			if logf != nil {
				logf("清理过期导出目录 %s（超过 %d 天）", e.Name(), int(exportRetention.Hours()/24))
			}
		}
	}
}

// redactRegistry 把日志里的内网地址替换成逻辑名（界面不出现 IP）。
func redactRegistry(s string) string {
	s = strings.ReplaceAll(s, CentralRegistry, "中心仓")
	s = strings.ReplaceAll(s, LocalRegistry, "本地仓")
	return s
}
