package registry

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/gin-gonic/gin"
)

// ImportImageHandler 上传 docker 镜像 .tar（docker save 产物）并推送到 Harbor 的指定 project。
// 目标地址固定用 192.168.173.21（与 docker 的 insecure-registries / login 配置一致）。
func (r *Registry) ImportImageHandler(c *gin.Context) {
	project := strings.TrimSpace(c.PostForm("project"))
	if project == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "project is required"})
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file is required"})
		return
	}
	f, err := file.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	defer f.Close()

	tmp, err := os.CreateTemp("", "image-import-*.tar")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, f); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	tmp.Close()

	out, err := exec.Command("docker", "load", "-i", tmp.Name()).CombinedOutput()
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "docker load 失败: " + err.Error() + " / " + string(out)})
		return
	}
	src := parseLoadedImage(string(out))
	if src == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "未能从 .tar 解析镜像名，输出: " + string(out)})
		return
	}

	base := src
	if i := strings.LastIndex(src, "/"); i >= 0 {
		base = src[i+1:]
	}
	dst := "192.168.173.21/" + project + "/" + base
	if out, err := exec.Command("docker", "tag", src, dst).CombinedOutput(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "docker tag 失败: " + err.Error() + " / " + string(out)})
		return
	}
	if out, err := exec.Command("docker", "push", dst).CombinedOutput(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "docker push 失败: " + err.Error() + " / " + string(out)})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"image": dst})
}

// parseLoadedImage 从 docker load 输出解析 "Loaded image: <name:tag>"。
func parseLoadedImage(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "Loaded image: "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
