package cluster

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// UninstallCluster 卸载集群：用 kk delete cluster 销毁 K8s 集群，再从 kite 删除记录。
// 集群需由「下发集群」创建（/data/clusterone/clusters/<name>.yaml 里存了带节点凭据的 YAML）。
// 同步执行：卸载可能耗时数分钟，客户端需保持连接直到返回。
func (cm *ClusterManager) UninstallCluster(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cluster id"})
		return
	}
	cluster, err := model.GetClusterByID(uint(id))
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "cluster not found"})
		return
	}

	yamlPath := filepath.Join("/data/clusterone/clusters", cluster.Name+".yaml")
	b, err := os.ReadFile(yamlPath)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "未找到该集群的 KubeKey YAML，无法卸载（仅能删除配置）: " + err.Error()})
		return
	}

	cfgFile, err := os.CreateTemp("", "clusterone-uninstall-*.yaml")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	defer os.Remove(cfgFile.Name())
	if _, err := cfgFile.Write(b); err != nil {
		_ = cfgFile.Close()
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if err := cfgFile.Close(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	kk := locateKK("/data/pkg")
	if kk == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "未找到 kk 二进制（/data/pkg/kubekey/kk）"})
		return
	}

	cmd := exec.CommandContext(c.Request.Context(), kk, "delete", "cluster", "-f", cfgFile.Name(), "-y")
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "卸载失败: " + err.Error(), "output": string(out)})
		return
	}

	if err := model.DeleteCluster(cluster); err != nil {
		c.JSON(http.StatusOK, gin.H{"status": "uninstalled", "warning": "集群已卸载但删除记录失败: " + err.Error(), "output": string(out)})
		return
	}
	TriggerClusterSync()
	c.JSON(http.StatusOK, gin.H{"status": "uninstalled", "output": string(out)})
}
