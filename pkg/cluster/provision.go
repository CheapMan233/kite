package cluster

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// provisionTask 跟踪一次「下发集群」任务。
type provisionTask struct {
	ID        string
	Name      string
	Status    string // running | success | failed
	StartedAt time.Time
	LogPath   string
	ConfigDir string
}

var (
	provisionTasks   = map[string]*provisionTask{}
	provisionTasksMu sync.Mutex
	provisionSeq     int
)

const defaultK8sVersion = "v1.28.8"

type provisionNode struct {
	Address  string `json:"address" binding:"required"`
	User     string `json:"user" binding:"required"`
	Password string `json:"password" binding:"required"`
}

type provisionRequest struct {
	Name       string          `json:"name" binding:"required"`
	Nodes      []provisionNode `json:"nodes" binding:"required,min=1"`
	PackageDir string          `json:"packageDir"`
	Version    string          `json:"version"`
}

// ProvisionCluster 纳管一组节点并异步下发 K8s 集群底座（调 deploy 二进制）。
func (cm *ClusterManager) ProvisionCluster(c *gin.Context) {
	var req provisionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Version == "" {
		req.Version = defaultK8sVersion
	}
	if req.PackageDir == "" {
		req.PackageDir = "/data/pkg"
	}

	workDir := filepath.Join("/data/clusterone", "provision-"+time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	cfgPath := filepath.Join(workDir, "cluster.yaml")
	logPath := filepath.Join(workDir, "deploy.log")

	if err := os.WriteFile(cfgPath, []byte(renderClusterConfig(req.Name, req.Version, req.Nodes)), 0o600); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	provisionTasksMu.Lock()
	provisionSeq++
	id := fmt.Sprintf("%d", provisionSeq)
	task := &provisionTask{
		ID:        id,
		Name:      req.Name,
		Status:    "running",
		StartedAt: time.Now(),
		LogPath:   logPath,
		ConfigDir: workDir,
	}
	provisionTasks[id] = task
	provisionTasksMu.Unlock()

	go runDeployProvision(task, cfgPath, req.PackageDir)

	c.JSON(http.StatusAccepted, gin.H{"taskId": id, "status": "running"})
}

// GetProvisionStatus 返回下发任务的进度与日志。
func (cm *ClusterManager) GetProvisionStatus(c *gin.Context) {
	provisionTasksMu.Lock()
	task, ok := provisionTasks[c.Param("id")]
	provisionTasksMu.Unlock()
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	log := ""
	if b, err := os.ReadFile(task.LogPath); err == nil {
		log = string(b)
	}
	c.JSON(http.StatusOK, gin.H{
		"id":     task.ID,
		"name":   task.Name,
		"status": task.Status,
		"log":    log,
	})
}

func runDeployProvision(task *provisionTask, cfgPath, packageDir string) {
	logFile, err := os.Create(task.LogPath)
	if err != nil {
		markProvisionStatus(task, "failed")
		return
	}
	defer logFile.Close()

	cmd := exec.Command("deploy", "deploy", "-f", cfgPath, "--package-dir", packageDir, "--yes")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(logFile, "\n[clusterone] deploy 失败: %v\n", err)
		markProvisionStatus(task, "failed")
		return
	}
	fmt.Fprintf(logFile, "\n[clusterone] 集群底座下发成功\n")
	markProvisionStatus(task, "success")
}

func markProvisionStatus(task *provisionTask, status string) {
	provisionTasksMu.Lock()
	task.Status = status
	provisionTasksMu.Unlock()
}

// renderClusterConfig 生成 KubeKey Cluster YAML（3 控制面高可用，节点复用角色）。
func renderClusterConfig(name, version string, nodes []provisionNode) string {
	names := make([]string, 0, len(nodes))
	hostLines := make([]string, 0, len(nodes))
	for i, n := range nodes {
		hostName := fmt.Sprintf("node-%d", i+1)
		names = append(names, hostName)
		hostLines = append(hostLines, fmt.Sprintf(
			"  - {name: %s, address: %s, internalAddress: %s, user: %s, password: %q}",
			hostName, n.Address, n.Address, n.User, n.Password,
		))
	}
	first := ""
	if len(names) > 0 {
		first = names[0]
	}
	return fmt.Sprintf(`apiVersion: kubekey.kubesphere.io/v1alpha2
kind: Cluster
metadata:
  name: %s
spec:
  vip: ""
  ntp: "127.0.0.1"
  hosts:
%s
  roleGroups:
    etcd:
%s
    control-plane:
%s
    worker:
%s
    registry:
    - %s
  controlPlaneEndpoint:
    internalLoadbalancer: haproxy
    domain: lb.kubesphere.local
    address: ""
    port: 6443
  kubernetes:
    version: %s
    clusterName: cluster.local
    autoRenewCerts: true
    containerManager: containerd
    imageRepo: "registry.aliyuncs.com/google_containers"
  etcd:
    type: kubekey
  network:
    plugin: flannel
    kubePodsCIDR: 10.233.64.0/18
    kubeServiceCIDR: 10.233.0.0/18
    multusCNI:
      enabled: false
  registry:
    auths:
      "registry.cnit.local":
        skipTLSVerify: true
    privateRegistry: "registry.cnit.local"
    namespaceOverride: "kubesphereio"
    registryMirrors: []
    insecureRegistries: []
  addons: []
`, name, strings.Join(hostLines, "\n"), listYAML(names), listYAML(names), listYAML(names), first, version)
}

func listYAML(items []string) string {
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, "    - "+it)
	}
	return strings.Join(lines, "\n")
}
