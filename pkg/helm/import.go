package helm

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/common"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	helmregistry "helm.sh/helm/v4/pkg/registry"
)

// ImportChart 上传 .tgz chart 并推送到 Harbor 的指定 project（分类）。
func (h *HelmChartHandler) ImportChart(c *gin.Context) {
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

	data, err := io.ReadAll(f)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	ch, err := loader.LoadArchive(bytes.NewReader(data))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "解析 chart 失败: " + err.Error()})
		return
	}
	if ch.Metadata == nil || ch.Metadata.Name == "" || ch.Metadata.Version == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "chart 缺少 name/version"})
		return
	}

	ref := registryHost() + "/" + project + "/" + ch.Metadata.Name + ":" + ch.Metadata.Version
	client, err := helmregistry.NewClient(
		helmregistry.ClientOptPlainHTTP(),
		helmregistry.ClientOptBasicAuth(common.RegistryUsername, common.RegistryPassword),
	)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if _, err := client.Push(data, ref); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "推送 chart 失败: " + err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"name":    ch.Metadata.Name,
		"version": ch.Metadata.Version,
		"ref":     ref,
	})
}

func registryHost() string {
	h := common.RegistryURL
	h = strings.TrimPrefix(h, "http://")
	h = strings.TrimPrefix(h, "https://")
	return h
}
