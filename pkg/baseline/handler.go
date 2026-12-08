package baseline

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"
)

// ListBaselines GET /baselines —— 列出全部基线版本（含 current 标记）。
func ListBaselines(c *gin.Context) {
	list, err := List()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// GetBaseline GET /baselines/:kind/:version
func GetBaseline(c *gin.Context) {
	m, err := Get(c.Param("kind"), c.Param("version"))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, m)
}

// SetCurrentHandler POST /baselines/:kind/current {version} —— 切换生效版本（回退/前进）。
func SetCurrentHandler(c *gin.Context) {
	var req struct {
		Version string `json:"version" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	kind := c.Param("kind")
	if err := SetCurrent(kind, req.Version); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"kind": kind, "current": req.Version})
}

// CreateHandler POST /baselines —— 新建基线版本（只增不改）。
func CreateHandler(c *gin.Context) {
	var o CreateOptions
	if err := c.ShouldBindJSON(&o); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	m, err := Create(o)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, m)
}

// DownloadBaseline GET /baselines/:kind/:version/download —— 打包下载基线目录。
// 两级 kind（如 middleware/mysql）在路径里是两段，gin 匹配不到，所以同时支持
// /baselines/download?kind=middleware/mysql&version=... 这种查询参数形式。
func DownloadBaseline(c *gin.Context) {
	kind, version := c.Param("kind"), c.Param("version")
	if kind == "" {
		kind = c.Query("kind")
	}
	if version == "" {
		version = c.Query("version")
	}
	serveBaselineArchive(c, kind, version)
}

// DownloadBaselineQuery GET /baselines/download?kind=&version=
func DownloadBaselineQuery(c *gin.Context) {
	serveBaselineArchive(c, c.Query("kind"), c.Query("version"))
}

func serveBaselineArchive(c *gin.Context, kind, version string) {
	if kind == "" || version == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "kind/version 不能为空"})
		return
	}
	dir := versionDir(kind, version)
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "基线不存在"})
		return
	}
	name := fmt.Sprintf("%s-%s.tar.gz", strings.ReplaceAll(kind, "/", "-"), version)
	// 流式打包：直接写 HTTP 响应，不再落 /tmp 临时文件（k8s 基线包上 G，落盘会挤占磁盘）
	c.Header("Content-Type", "application/gzip")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	c.Status(http.StatusOK)
	if err := streamTarGz(c.Writer, dir); err != nil {
		// 响应头已发出，只能记录日志（客户端会看到不完整的包）
		klog.Warningf("stream baseline %s/%s failed: %v", kind, version, err)
	}
}

// streamTarGz 把目录以 tar.gz 流式写入 w（含 manifest.json），不产生临时文件。
func streamTarGz(w io.Writer, dir string) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	base := filepath.Base(dir)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.Join(base, rel)
		if info.IsDir() {
			return tw.WriteHeader(hdr)
		}
		// 硬链接文件（基线里的 kk 包）按普通文件写出，保证下载包可独立解压安装
		hdr.Typeflag = tar.TypeReg
		hdr.Linkname = ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		fh, err := os.Open(path)
		if err != nil {
			return err
		}
		defer fh.Close()
		n, err := io.CopyN(tw, fh, hdr.Size)
		if err != nil {
			return err
		}
		if n != hdr.Size {
			return fmt.Errorf("读取 %s 长度不一致", path)
		}
		return nil
	})
	if cerr := tw.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if cerr := gz.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return err
}

// tarGzDir 把目录打成 tar.gz 文件（保留给需要落盘的调用方）。
func tarGzDir(dir, out string) error {
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	base := filepath.Base(dir)
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.Join(base, rel)
		if info.IsDir() {
			return tw.WriteHeader(hdr)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		fh, err := os.Open(path)
		if err != nil {
			return err
		}
		defer fh.Close()
		if _, err := io.CopyN(tw, fh, hdr.Size); err != nil {
			return err
		}
		return nil
	})
}
