package cluster

import (
	"net/http"
	"os"
	"os/exec"
	"strings"

	"github.com/gin-gonic/gin"
)

// UninstallCluster 调用 deploy 二进制卸载集群（需要 KubeKey Cluster YAML，含节点与 SSH 凭据）。
// 同步执行：卸载可能耗时数分钟，客户端需保持连接直到返回。
func (cm *ClusterManager) UninstallCluster(c *gin.Context) {
	var req struct {
		Config string `json:"config"`
		Level  string `json:"level"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Config) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "config（KubeKey Cluster YAML，含节点 SSH 凭据）不能为空"})
		return
	}
	if req.Level == "" {
		req.Level = "full"
	}

	cfgFile, err := os.CreateTemp("", "clusterone-uninstall-*.yaml")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer os.Remove(cfgFile.Name())
	if _, err := cfgFile.WriteString(req.Config); err != nil {
		_ = cfgFile.Close()
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := cfgFile.Close(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	cmd := exec.CommandContext(c.Request.Context(), "deploy", "uninstall", "--config", cfgFile.Name(), "--level", req.Level, "--force")
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "卸载失败: " + err.Error(), "output": string(out)})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "uninstalled", "output": string(out)})
}
