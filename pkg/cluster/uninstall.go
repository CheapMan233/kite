package cluster

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// uninstallTask 跟踪一次「卸载集群」任务。
type uninstallTask struct {
	ID      string
	Name    string
	Status  string // running | success | failed
	LogPath string
}

var (
	uninstallTasks   = map[string]*uninstallTask{}
	uninstallTasksMu sync.Mutex
	uninstallSeq     int
)

// UninstallCluster 异步卸载集群：kk delete cluster 销毁 K8s 集群，成功后从 kite 删除记录。
// 返回 taskId，前端轮询 GetUninstallStatus 获取进度与日志。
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

	uninstallTasksMu.Lock()
	uninstallSeq++
	taskID := fmt.Sprintf("%d", uninstallSeq)
	logPath := filepath.Join("/data/clusterone", fmt.Sprintf("uninstall-%s.log", taskID))
	task := &uninstallTask{ID: taskID, Name: cluster.Name, Status: "running", LogPath: logPath}
	uninstallTasks[taskID] = task
	uninstallTasksMu.Unlock()

	go runUninstall(task, cluster)

	c.JSON(http.StatusAccepted, gin.H{"taskId": taskID, "status": "running"})
}

// GetUninstallStatus 返回卸载任务的进度与日志。
func (cm *ClusterManager) GetUninstallStatus(c *gin.Context) {
	uninstallTasksMu.Lock()
	task, ok := uninstallTasks[c.Param("id")]
	uninstallTasksMu.Unlock()
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	log := ""
	if b, err := os.ReadFile(task.LogPath); err == nil {
		log = string(b)
	}
	c.JSON(http.StatusOK, gin.H{"id": task.ID, "name": task.Name, "status": task.Status, "log": log})
}

func runUninstall(task *uninstallTask, cluster *model.Cluster) {
	logFile, err := os.Create(task.LogPath)
	if err != nil {
		markUninstallStatus(task, "failed")
		return
	}
	defer logFile.Close()

	yamlPath := filepath.Join("/data/clusterone/clusters", cluster.Name+".yaml")
	b, err := os.ReadFile(yamlPath)
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] 未找到该集群的 KubeKey YAML，无法卸载: %v\n", err)
		markUninstallStatus(task, "failed")
		return
	}

	cfgFile, err := os.CreateTemp("", "clusterone-uninstall-*.yaml")
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] 创建临时配置失败: %v\n", err)
		markUninstallStatus(task, "failed")
		return
	}
	defer os.Remove(cfgFile.Name())
	if _, err := cfgFile.Write(b); err != nil {
		_ = cfgFile.Close()
		fmt.Fprintf(logFile, "[clusterone] 写入临时配置失败: %v\n", err)
		markUninstallStatus(task, "failed")
		return
	}
	if err := cfgFile.Close(); err != nil {
		fmt.Fprintf(logFile, "[clusterone] 关闭临时配置失败: %v\n", err)
		markUninstallStatus(task, "failed")
		return
	}

	kk := locateKK("/data/pkg")
	if kk == "" {
		fmt.Fprintf(logFile, "[clusterone] 未找到 kk 二进制（/data/pkg/kubekey/kk）\n")
		markUninstallStatus(task, "failed")
		return
	}

	cmd := exec.Command(kk, "delete", "cluster", "-f", cfgFile.Name(), "-y")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	fmt.Fprintf(logFile, "[clusterone] $ kk delete cluster -f %s -y\n", cfgFile.Name())
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(logFile, "\n[clusterone] 卸载失败: %v\n", err)
		markUninstallStatus(task, "failed")
		return
	}

	if err := model.DeleteCluster(cluster); err != nil {
		fmt.Fprintf(logFile, "[clusterone] 集群已卸载但删除记录失败: %v\n", err)
	} else {
		TriggerClusterSync()
	}
	fmt.Fprintf(logFile, "\n[clusterone] 集群卸载成功\n")
	markUninstallStatus(task, "success")
}

func markUninstallStatus(task *uninstallTask, status string) {
	uninstallTasksMu.Lock()
	task.Status = status
	uninstallTasksMu.Unlock()
}
