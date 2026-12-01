package cluster

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
	"golang.org/x/crypto/ssh"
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

// ProvisionCluster 纳管一组节点并异步下发 K8s 集群底座（内聚 kk create cluster，不依赖 deploy 二进制）。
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

	go runDeployProvision(task, cfgPath, req.PackageDir, req.Nodes)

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

// runDeployProvision 直接在 ClusterOne 内执行「下发集群」核心链路：
//   解压离线二进制 → SSH 配置各节点 containerd（指向 Harbor）→ kk create cluster
// 镜像从中心仓 Harbor 拉取，不再依赖 k8s-deploy 的 deploy 二进制。
func runDeployProvision(task *provisionTask, cfgPath, packageDir string, nodes []provisionNode) {
	logFile, err := os.Create(task.LogPath)
	if err != nil {
		markProvisionStatus(task, "failed")
		return
	}
	defer logFile.Close()

	kk := locateKK(packageDir)
	if kk == "" {
		fmt.Fprintf(logFile, "[clusterone] 未找到 kk 二进制（%s/kubekey/kk）\n", packageDir)
		markProvisionStatus(task, "failed")
		return
	}

	// kk 工作目录（相对 kk 二进制目录的 kubekey/ 子目录）：清证书缓存 + 解压离线二进制。
	kkWorkdir := filepath.Join(packageDir, "kubekey", "kubekey")
	_ = os.RemoveAll(kkWorkdir)
	_ = os.MkdirAll(kkWorkdir, 0o755)
	if bundle := findOfflineBundle(packageDir); bundle != "" {
		fmt.Fprintf(logFile, "[clusterone] 解压离线二进制+系统镜像 %s\n", bundle)
		// images/ 必须一起解：否则 kk 会去仓库拉 pause / kube-apiserver 等系统镜像（且走 https 而失败）
		extract := exec.Command("tar", "xzf", bundle, "-C", kkWorkdir,
			"cni", "containerd", "cri-dockerd", "crictl", "docker", "etcd", "helm", "images", "kube", "registry", "runc")
		extract.Stdout = logFile
		extract.Stderr = logFile
		if err := extract.Run(); err != nil {
			fmt.Fprintf(logFile, "[clusterone] 解压离线包失败: %v\n", err)
		}
		if out, err := exec.Command("sh", "-c", fmt.Sprintf("ls -1 %s | tr '\\n' ' '", kkWorkdir)).CombinedOutput(); err == nil {
			fmt.Fprintf(logFile, "[clusterone] 离线包内容: %s\n", strings.TrimSpace(string(out)))
		}
	} else {
		fmt.Fprintf(logFile, "[clusterone] 未找到离线二进制包，kk 将尝试联网下载\n")
	}

	// 系统依赖：按发行版铺离线 deb / rpm（ubuntu-2404-deps、openeuler-2403-deps）。
	// 先装依赖再动 containerd——kk 的 precheck 缺 conntrack/socat 会直接失败。
	for _, n := range nodes {
		if err := ensureNodeOSDeps(n, packageDir, logFile); err != nil {
			fmt.Fprintf(logFile, "\n[clusterone] %v\n", err)
			markProvisionStatus(task, "failed")
			return
		}
	}

	// 配置并启动各节点的 containerd（指向 Harbor，否则 kk 拉镜像时 CRI 未就绪），并先安装 runc。
	// 节点本地仓库 registry.cnit.local:5000 按约定跑在第一个节点上，所有节点写进 /etc/hosts。
	registryIP := ""
	if len(nodes) > 0 {
		registryIP = nodes[0].Address
	}
	runcBin := findRuncBinary(kkWorkdir)
	for _, n := range nodes {
		if runcBin != "" {
			if err := copyFileToNode(n, runcBin, "/usr/local/sbin/runc", "+x"); err != nil {
				fmt.Fprintf(logFile, "[clusterone] 节点 %s 安装 runc 失败: %v\n", n.Address, err)
			} else {
				fmt.Fprintf(logFile, "[clusterone] 已安装 runc 到节点 %s\n", n.Address)
			}
		}
		fmt.Fprintf(logFile, "[clusterone] 配置节点 %s 的 containerd\n", n.Address)
		if err := configureNodeContainerd(n, registryIP, logFile); err != nil {
			fmt.Fprintf(logFile, "[clusterone] 节点 %s containerd 配置失败: %v\n", n.Address, err)
			markProvisionStatus(task, "failed")
			return
		}
	}

	// 创建集群：镜像从中心仓 Harbor 拉取。
	createArgs := []string{"create", "cluster", "-f", cfgPath, "-y"}
	cmd := exec.Command(kk, createArgs...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	fmt.Fprintf(logFile, "[clusterone] $ kk %s\n", strings.Join(createArgs, " "))
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(logFile, "\n[clusterone] kk create cluster 失败: %v\n", err)
		markProvisionStatus(task, "failed")
		return
	}

	// 保存稳定 YAML 供后续卸载使用
	stableDir := "/data/clusterone/clusters"
	_ = os.MkdirAll(stableDir, 0o755)
	if b, err := os.ReadFile(cfgPath); err == nil {
		_ = os.WriteFile(filepath.Join(stableDir, task.Name+".yaml"), b, 0o600)
	}

	// 纯内网环境补丁：flannel --iface + coredns forward 循环
	if len(nodes) > 0 {
		patchClusterNetworking(logFile, nodes[0])
	}

	// 自动纳管：SSH 到首个节点取 kubeconfig，注册进集群列表
	if len(nodes) > 0 {
		if err := registerClusterFromNode(task.Name, nodes[0]); err != nil {
			fmt.Fprintf(logFile, "[clusterone] 自动纳管失败(可手动纳管): %v\n", err)
		} else {
			fmt.Fprintf(logFile, "[clusterone] 已自动纳管集群 %s\n", task.Name)
		}
	}

	fmt.Fprintf(logFile, "\n[clusterone] 集群底座下发成功\n")
	markProvisionStatus(task, "success")
}

// patchClusterNetworking 修复纯内网环境两个常见问题（无默认路由 → flannel 显式 --iface；
// 节点 resolv.conf 指回自己 → coredns forward 循环）。失败不阻塞集群底座，只记日志。
func patchClusterNetworking(logFile *os.File, n provisionNode) {
	iface, _ := runNodeCommand(n, `ip -4 addr show 2>/dev/null | awk -v ip="`+n.Address+`" '/inet / && index($2, ip)==1 {print $NF; exit}' | tr -d '\r\n\t '`)
	iface = strings.TrimSpace(iface)
	if iface != "" && iface != "lo" {
		cmd := fmt.Sprintf(`kubectl --kubeconfig /etc/kubernetes/admin.conf get ds kube-flannel-ds -n kube-flannel -o jsonpath='{.spec.template.spec.containers[0].args}' 2>/dev/null | grep -q -- '--iface' || kubectl --kubeconfig /etc/kubernetes/admin.conf patch ds kube-flannel-ds -n kube-flannel -p '{"spec":{"template":{"spec":{"containers":[{"name":"kube-flannel","args":["--ip-masq","--kube-subnet-mgr","--iface=%s"]}]}}}}'`, iface)
		if out, err := runNodeCommand(n, cmd); err != nil {
			fmt.Fprintf(logFile, "[clusterone] flannel --iface 补丁失败: %v\n%s\n", err, out)
		} else {
			fmt.Fprintf(logFile, "[clusterone] flannel --iface=%s 已配置\n", iface)
		}
	}

	corednsCmd := `kubectl --kubeconfig /etc/kubernetes/admin.conf get cm coredns -n kube-system -o json | python3 -c 'import sys,json,re; d=json.load(sys.stdin); cf=d["data"]["Corefile"]; cf=re.sub(r"    forward \. /etc/resolv\.conf \{[^}]*\}\n","",cf,flags=re.S); d["data"]["Corefile"]=cf; print(json.dumps(d))' > /tmp/cm-coredns.json && kubectl --kubeconfig /etc/kubernetes/admin.conf apply -f /tmp/cm-coredns.json`
	if out, err := runNodeCommand(n, corednsCmd); err != nil {
		fmt.Fprintf(logFile, "[clusterone] coredns 补丁失败: %v\n%s\n", err, out)
	} else {
		fmt.Fprintf(logFile, "[clusterone] coredns forward 已移除\n")
	}
}

// registerClusterFromNode 下发成功后自动纳管：SSH 取 kubeconfig 并注册进 kite。
func registerClusterFromNode(name string, n provisionNode) error {
	if _, err := model.GetClusterByName(name); err == nil {
		return fmt.Errorf("集群 %s 已存在", name)
	}
	kubeconfig, err := fetchKubeconfigViaSSH(n.Address, 22, n.User, n.Password)
	if err != nil {
		return err
	}
	kubeconfig, err = rewriteKubeconfigServer(kubeconfig, n.Address)
	if err != nil {
		return err
	}
	cluster := &model.Cluster{
		Name:   name,
		Config: model.SecretString(kubeconfig),
		Enable: true,
	}
	if err := model.AddCluster(cluster); err != nil {
		return err
	}
	TriggerClusterSync()
	return nil
}

// findOfflineBundle 定位 kk 离线二进制包（images/kubekey/k8s-offline*.tar.gz）。
func findOfflineBundle(packageDir string) string {
	if matches, err := filepath.Glob(filepath.Join(packageDir, "images", "kubekey", "k8s-offline*.tar.gz")); err == nil && len(matches) > 0 {
		return matches[0]
	}
	return ""
}

// runNodeCommand SSH 到节点执行命令（root/密码，端口 22）。
func runNodeCommand(n provisionNode, cmd string) (string, error) {
	cfg := &ssh.ClientConfig{
		User:            n.User,
		Auth:            []ssh.AuthMethod{ssh.Password(n.Password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(n.Address, "22"), cfg)
	if err != nil {
		return "", fmt.Errorf("SSH 连接 %s 失败: %w", n.Address, err)
	}
	defer client.Close()
	return runSSHCommand(client, cmd)
}

// findRuncBinary 在 kk 工作目录定位 runc 二进制（runc/*/amd64/runc.amd64）。
func findRuncBinary(kkWorkdir string) string {
	if matches, err := filepath.Glob(filepath.Join(kkWorkdir, "runc", "*", "amd64", "runc.amd64")); err == nil && len(matches) > 0 {
		return matches[0]
	}
	return ""
}

// copyFileToNode 通过 SSH stdin 管道把控制机上的文件写到节点（不依赖 scp/sshpass）。
func copyFileToNode(n provisionNode, localPath, remotePath, mode string) error {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	cfg := &ssh.ClientConfig{
		User:            n.User,
		Auth:            []ssh.AuthMethod{ssh.Password(n.Password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(n.Address, "22"), cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	stdin, err := session.StdinPipe()
	if err != nil {
		return err
	}
	go func() {
		defer stdin.Close()
		_, _ = stdin.Write(data)
	}()
	return session.Run("cat > " + remotePath + " && chmod " + mode + " " + remotePath)
}

// configureNodeContainerd 在节点上写 containerd systemd unit + config.toml（指向 Harbor）并启动。
// registryIP 是节点本地仓库（registry.cnit.local:5000）所在机器的 IP，通常是第一个节点。
func configureNodeContainerd(n provisionNode, registryIP string, logFile *os.File) error {
	out, err := runNodeCommand(n, renderContainerdSetupScript(registryIP))
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	fmt.Fprintf(logFile, "  %s\n", strings.TrimSpace(out))
	return nil
}

// renderContainerdSetupScript 生成 containerd 配置脚本。
// registryIP 非空时同时写入 /etc/hosts，让节点能解析 registry.cnit.local（离线包用节点本地仓库）。
func renderContainerdSetupScript(registryIP string) string {
	hostsLine := ""
	if registryIP != "" {
		hostsLine = fmt.Sprintf(
			"grep -q 'registry.cnit.local' /etc/hosts || echo '%s registry.cnit.local' >> /etc/hosts\n",
			registryIP)
	}
	return strings.Replace(containerdSetupScript, "__HOSTS_LINE__", hostsLine, 1)
}

// containerdSetupScript 配置 containerd：systemd unit + CRI config（Harbor 为 insecure registry）+ 启动。
const containerdSetupScript = `set -e
__HOSTS_LINE__cat > /etc/systemd/system/containerd.service <<'UNIT'
[Unit]
Description=containerd container runtime
After=network.target local-fs.target
[Service]
ExecStartPre=-/sbin/modprobe overlay
ExecStart=/usr/bin/containerd
Delegate=yes
KillMode=process
Restart=always
RestartSec=5
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
OOMScoreAdjust=-999
[Install]
WantedBy=multi-user.target
UNIT
cat > /etc/containerd/config.toml <<'CONFIG'
version = 2
[plugins]
  [plugins."io.containerd.grpc.v1.cri"]
    sandbox_image = "192.168.173.21/kubesphereio/pause:3.9"
    enable_unprivileged_ports = true
    enable_unprivileged_icmp = true
    [plugins."io.containerd.grpc.v1.cri".containerd]
      [plugins."io.containerd.grpc.v1.cri".containerd.runtimes]
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
          runtime_type = "io.containerd.runc.v2"
          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
            SystemdCgroup = true
    [plugins."io.containerd.grpc.v1.cri".registry]
      [plugins."io.containerd.grpc.v1.cri".registry.mirrors]
        [plugins."io.containerd.grpc.v1.cri".registry.mirrors."192.168.173.21"]
          endpoint = ["http://192.168.173.21"]
        # 节点本地仓库（离线交付包用）：走明文 http，域名由 /etc/hosts 解析
        [plugins."io.containerd.grpc.v1.cri".registry.mirrors."registry.cnit.local"]
          endpoint = ["http://registry.cnit.local:5000"]
        [plugins."io.containerd.grpc.v1.cri".registry.mirrors."registry.cnit.local:5000"]
          endpoint = ["http://registry.cnit.local:5000"]
      [plugins."io.containerd.grpc.v1.cri".registry.configs]
        [plugins."io.containerd.grpc.v1.cri".registry.configs."192.168.173.21".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.grpc.v1.cri".registry.configs."registry.cnit.local".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.grpc.v1.cri".registry.configs."registry.cnit.local:5000".tls]
          insecure_skip_verify = true
CONFIG
systemctl daemon-reload
systemctl enable --now containerd
sleep 3
systemctl is-active containerd
`

// locateKK 定位 kk（KubeKey）二进制：依次找 packageDir/artifacts/bin/kk、packageDir/kubekey/kk，回退 PATH。
func locateKK(packageDir string) string {
	for _, cand := range []string{
		filepath.Join(packageDir, "artifacts", "bin", "kk"),
		filepath.Join(packageDir, "kubekey", "kk"),
	} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	if p, err := exec.LookPath("kk"); err == nil {
		return p
	}
	return ""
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
  ntp: "ntp.aliyun.com"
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
      "192.168.173.21":
        skipTLSVerify: true
    privateRegistry: "192.168.173.21"
    namespaceOverride: "kubesphereio"
    registryMirrors: []
    insecureRegistries: ["192.168.173.21"]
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
