package cluster

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/baseline"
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

	// kk 在「当前生效的 k8s 基线」里（与下发时同一份），不能写死 /data/pkg
	kkDir := baseline.Dir("k8s")
	if kkDir == "" {
		kkDir = "/data/pkg"
	}
	kk := locateKK(kkDir)
	if kk == "" {
		fmt.Fprintf(logFile, "[clusterone] 未找到 kk 二进制（%s/kubekey/kk）\n", kkDir)
		markUninstallStatus(task, "failed")
		return
	}

	cmd := exec.Command(kk, "delete", "cluster", "-f", cfgFile.Name(), "-y")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	fmt.Fprintf(logFile, "[clusterone] $ kk delete cluster -f %s -y\n", cfgFile.Name())
	if err := cmd.Run(); err != nil {
		// 不视为致命：集群可能已部分卸载，继续清理节点本地数据 + 删除记录。
		fmt.Fprintf(logFile, "[clusterone] 警告: kk delete cluster 退出非零（可能已部分卸载），继续清理: %v\n", err)
	}

	// 深度清理：删除各节点的中间件本地数据 + K8s/containerd 残留
	nodes := parseProvisionNodes(b)
	for _, n := range nodes {
		fmt.Fprintf(logFile, "[clusterone] 清理节点 %s 的本地数据\n", n.Address)
		if err := cleanupNode(n); err != nil {
			fmt.Fprintf(logFile, "[clusterone] 节点 %s 清理失败: %v\n", n.Address, err)
		}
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

// parseProvisionNodes 从 KubeKey YAML 解析节点与 SSH 凭据（用于卸载后的节点深度清理）。
func parseProvisionNodes(b []byte) []provisionNode {
	re := regexp.MustCompile(`address:\s*([^,]+),\s*internalAddress:\s*[^,]+,\s*user:\s*([^,]+),\s*password:\s*"([^"]+)"`)
	var nodes []provisionNode
	for _, m := range re.FindAllSubmatch(b, -1) {
		if len(m) == 4 {
			nodes = append(nodes, provisionNode{
				Address:  strings.TrimSpace(string(m[1])),
				User:     strings.TrimSpace(string(m[2])),
				Password: string(m[3]),
			})
		}
	}
	return nodes
}

// cleanupNode 在节点上停并清理 kubelet/containerd/docker 及中间件本地数据（/data/*）。
func cleanupNode(n provisionNode) error {
	out, err := runNodeCommand(n, nodeCleanupScript)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

const nodeCleanupScript = `systemctl stop kubelet containerd docker 2>/dev/null || true
systemctl disable kubelet containerd docker 2>/dev/null || true
rm -rf /etc/kubernetes /var/lib/kubelet /var/lib/etcd /etc/cni /opt/cni /etc/containerd /var/lib/containerd /etc/docker /var/lib/docker 2>/dev/null || true
rm -f /etc/systemd/system/kubelet* /etc/systemd/system/containerd* /etc/systemd/system/etcd* /usr/local/bin/kube* /usr/local/bin/containerd* /usr/local/bin/ctr /usr/local/bin/crictl /usr/local/bin/etcd 2>/dev/null || true
rm -rf /data/* 2>/dev/null || true
echo NODE_CLEANED`
