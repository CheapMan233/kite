package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/baseline"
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
)

const defaultK8sVersion = "v1.28.8"

// centralRegistry 与 environment 包里的 CentralRegistry 保持一致（避免跨包循环依赖）。
const centralRegistry = "192.168.173.21"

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
	// 基线优先：默认用「当前生效的 k8s 基线」里的版本和底座包目录，
	// 这样在页面上回退基线后，下一次下发就会用到旧版本（真正的回退）。
	baselineDir := baseline.Dir("k8s")
	if req.Version == "" {
		if v := baseline.EffectiveK8sVersion(); v != "" {
			req.Version = v
		} else {
			req.Version = defaultK8sVersion
		}
	}
	if req.PackageDir == "" {
		if baselineDir != "" {
			req.PackageDir = baselineDir
		} else {
			req.PackageDir = "/data/pkg"
		}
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

	// 任务落库：页面关闭/刷新后仍可在任务列表里查到
	nodesJSON, _ := json.Marshal(req.Nodes)
	rec := &model.ProvisionTask{
		Name:       req.Name,
		Nodes:      string(nodesJSON),
		Status:     "running",
		Dir:        workDir,
		PackageDir: req.PackageDir,
	}
	if err := model.DB.Create(rec).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	id := fmt.Sprintf("%d", rec.ID)
	task := &provisionTask{
		ID:        id,
		Name:      req.Name,
		Status:    "running",
		StartedAt: time.Now(),
		LogPath:   logPath,
		ConfigDir: workDir,
	}
	provisionTasksMu.Lock()
	provisionTasks[id] = task
	provisionTasksMu.Unlock()

	go runDeployProvision(task, cfgPath, req.PackageDir, req.Nodes)

	c.JSON(http.StatusAccepted, gin.H{"taskId": id, "status": "running"})
}

// GetProvisionStatus 返回下发任务的进度与日志（先查内存，再回落库）。
func (cm *ClusterManager) GetProvisionStatus(c *gin.Context) {
	id := c.Param("id")
	provisionTasksMu.Lock()
	task, ok := provisionTasks[id]
	provisionTasksMu.Unlock()

	name, status, dir := "", "", ""
	if ok {
		name, status, dir = task.Name, task.Status, task.ConfigDir
	} else {
		var rec model.ProvisionTask
		if err := model.DB.First(&rec, "id = ?", id).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		name, status, dir = rec.Name, rec.Status, rec.Dir
	}
	log := ""
	if b, err := os.ReadFile(filepath.Join(dir, "deploy.log")); err == nil {
		log = string(b)
	}
	c.JSON(http.StatusOK, gin.H{
		"id":     id,
		"name":   name,
		"status": status,
		"log":    log,
	})
}

// ListProvisionTasks 下发任务列表（最近 50 条），运行中的状态以内存为准。
func (cm *ClusterManager) ListProvisionTasks(c *gin.Context) {
	var list []model.ProvisionTask
	model.DB.Order("id desc").Limit(50).Find(&list)
	provisionTasksMu.Lock()
	for i := range list {
		if t, ok := provisionTasks[fmt.Sprintf("%d", list[i].ID)]; ok {
			list[i].Status = t.Status
		}
	}
	provisionTasksMu.Unlock()
	c.JSON(http.StatusOK, list)
}

// MarkInterruptedProvisionTasks 启动时把库里残留的 running 标记为中断（进程已不在）。
func MarkInterruptedProvisionTasks() {
	model.DB.Model(&model.ProvisionTask{}).Where("status = ?", "running").Update("status", "interrupted")
}

// baselineRootPrefix 标记「packageDir 指向基线目录」。
const baselineRootPrefix = "/data/clusterone/baselines/"

// preparePackageCopy 把底座包复制到工作目录：kubekey 全量复制（kk 会写状态），其余目录硬链接。
func preparePackageCopy(src, dst string, logFile *os.File) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		from := filepath.Join(src, e.Name())
		to := filepath.Join(dst, e.Name())
		var cmd *exec.Cmd
		if e.Name() == "kubekey" {
			cmd = exec.Command("cp", "-a", from, to)
		} else {
			cmd = exec.Command("cp", "-al", from, to)
		}
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("复制 %s 失败: %w", e.Name(), err)
		}
	}
	return nil
}

// runDeployProvision 直接在 ClusterOne 内执行「下发集群」核心链路：
//
//	解压离线二进制 → SSH 配置各节点 containerd（指向 Harbor）→ kk create cluster
//
// 镜像从中心仓 Harbor 拉取，不再依赖 k8s-deploy 的 deploy 二进制。
// runNodesConcurrently 并行执行每台节点的准备动作（依赖安装、containerd 配置、网络修正都是
// 节点本地状态，互不影响）。各节点的输出先写各自的临时文件，全部结束后按节点顺序回填主日志，
// 避免多 goroutine 交错写导致日志串行错乱。
func runNodesConcurrently(logFile *os.File, nodes []provisionNode, fn func(n provisionNode, w *os.File) error) error {
	type result struct {
		logPath string
		err     error
	}
	results := make([]result, len(nodes))
	start := time.Now()
	var wg sync.WaitGroup
	dir := filepath.Dir(logFile.Name())
	for i, n := range nodes {
		wg.Add(1)
		go func(i int, n provisionNode) {
			defer wg.Done()
			f, err := os.CreateTemp(dir, "node-prep-*.log")
			if err != nil {
				results[i] = result{err: err}
				return
			}
			path := f.Name()
			runErr := fn(n, f)
			_ = f.Close()
			results[i] = result{logPath: path, err: runErr}
		}(i, n)
	}
	wg.Wait()

	var firstErr error
	for i := range nodes {
		if results[i].logPath != "" {
			if b, err := os.ReadFile(results[i].logPath); err == nil {
				_, _ = logFile.Write(b)
			}
			_ = os.Remove(results[i].logPath)
		}
		if results[i].err != nil && firstErr == nil {
			firstErr = results[i].err
		}
	}
	if len(nodes) > 1 {
		fmt.Fprintf(logFile, "[clusterone] 并行处理 %d 台节点耗时 %s\n", len(nodes), time.Since(start).Round(time.Second))
	}
	return firstErr
}

// postProvisionHook 在集群底座下发成功、自动纳管之后执行：用于补装属于底座但不在 kk
// addons 里的组件（Longhorn）。由 pkg/environment 注册，避免 cluster → environment 循环依赖。
var (
	postProvisionHookMu sync.Mutex
	postProvisionHook   func(ctx context.Context, clusterName string, cs *ClientSet, log io.Writer) error
)

// SetPostProvisionHook 注册底座下发后的补装钩子。
func SetPostProvisionHook(fn func(ctx context.Context, clusterName string, cs *ClientSet, log io.Writer) error) {
	postProvisionHookMu.Lock()
	postProvisionHook = fn
	postProvisionHookMu.Unlock()
}

// runPostProvisionHook 纳管完成后调用补装钩子（失败只记日志，不把底座任务判失败）。
func runPostProvisionHook(clusterName string, logFile *os.File) {
	postProvisionHookMu.Lock()
	hook := postProvisionHook
	postProvisionHookMu.Unlock()
	if hook == nil {
		return
	}
	var rec model.Cluster
	if err := model.DB.Where("name = ?", clusterName).First(&rec).Error; err != nil {
		fmt.Fprintf(logFile, "[clusterone] 补装步骤跳过：读取集群 %s 失败: %v\n", clusterName, err)
		return
	}
	cs, err := buildClientSet(&rec)
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] 补装步骤跳过：连接集群失败: %v\n", err)
		return
	}
	if err := hook(context.Background(), clusterName, cs, logFile); err != nil {
		fmt.Fprintf(logFile, "[clusterone] 底座补装失败（可单独下发 Longhorn 模板）: %v\n", err)
	}
}

func runDeployProvision(task *provisionTask, cfgPath, packageDir string, nodes []provisionNode) {
	logFile, err := os.Create(task.LogPath)
	if err != nil {
		markProvisionStatus(task, "failed")
		return
	}
	defer logFile.Close()

	// 基线目录是只读资产：kk 会往 packageDir/kubekey/kubekey 下写解压产物和节点状态目录
	//（k8s-nodeN、logs），直接用它当工作目录会污染基线，并让 kk 误判「节点已有 etcd」。
	// 这里把底座包复制到本次任务的工作目录再用：kubekey 完整复制（kk 会改写），
	// images/依赖目录用硬链接（同一 inode，不额外占盘）。
	if strings.HasPrefix(packageDir, baselineRootPrefix) {
		workPkg := filepath.Join(filepath.Dir(cfgPath), "pkg")
		if err := preparePackageCopy(packageDir, workPkg, logFile); err != nil {
			fmt.Fprintf(logFile, "\n[clusterone] 复制底座包失败: %v\n", err)
			markProvisionStatus(task, "failed")
			return
		}
		fmt.Fprintf(logFile, "[clusterone] 底座包已复制到工作目录 %s（基线保持只读）\n", workPkg)
		packageDir = workPkg
	}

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
	// 三台节点并行装：每台是独立 SSH，互不影响；串行装等于 3 倍的纯等待时间。
	if err := runNodesConcurrently(logFile, nodes, func(n provisionNode, w *os.File) error {
		if err := ensureNodeOSDeps(n, packageDir, w); err != nil {
			return err
		}
		ensureNodeTimezone(w, n)
		return nil
	}); err != nil {
		fmt.Fprintf(logFile, "\n[clusterone] %v\n", err)
		markProvisionStatus(task, "failed")
		return
	}

	// 配置并启动各节点的 containerd（指向 Harbor，否则 kk 拉镜像时 CRI 未就绪），并先安装 runc。
	// 节点本地仓库 registry.cnit.local:5000 按约定跑在第一个节点上，所有节点写进 /etc/hosts。
	registryIP := ""
	if len(nodes) > 0 {
		registryIP = nodes[0].Address
	}
	runcBin := findRuncBinary(kkWorkdir)
	if err := runNodesConcurrently(logFile, nodes, func(n provisionNode, w *os.File) error {
		if runcBin != "" {
			if err := copyFileToNode(n, runcBin, "/usr/local/sbin/runc", "+x"); err != nil {
				fmt.Fprintf(w, "[clusterone] 节点 %s 安装 runc 失败: %v\n", n.Address, err)
			} else {
				fmt.Fprintf(w, "[clusterone] 已安装 runc 到节点 %s\n", n.Address)
			}
		}
		fmt.Fprintf(w, "[clusterone] 配置节点 %s 的 containerd\n", n.Address)
		if err := configureNodeContainerd(n, registryIP, w); err != nil {
			return err
		}
		// 预置 kubelet 默认 sandbox（registry.k8s.io/pause:3.10.1），否则首次 kubeadm init 会去拉公网镜像失败
		if err := prepareKubeletPause(n, packageDir, w); err != nil {
			fmt.Fprintf(w, "[clusterone] 节点 %s 预置 pause 失败（继续）: %v\n", n.Address, err)
		}
		return nil
	}); err != nil {
		fmt.Fprintf(logFile, "[clusterone] containerd 配置失败: %v\n", err)
		markProvisionStatus(task, "failed")
		return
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

	// 纯内网环境补丁：flannel --iface + coredns forward 循环 + 每节点的 nft/ipvs0 修正
	if len(nodes) > 0 {
		// multipathd 黑名单：Longhorn 卷是 iSCSI 单路径 SCSI 设备，multipathd 未黑名单时会把它
		// 接管成 /dev/mapper/mpathX，kubelet 的 mke2fs 判 "device is apparently in use" 导致
		// Longhorn 卷永久挂不上（与 k8s-deploy 的 tune_multipath 步骤对齐）。必须在补装 Longhorn 之前。
		if err := tuneNodeMultipath(logFile, nodes); err != nil {
			fmt.Fprintf(logFile, "[clusterone] multipath 黑名单下发失败: %v\n", err)
			markProvisionStatus(task, "failed")
			return
		}
		patchClusterNetworking(logFile, nodes[0])
		// nft 的 FORWARD policy 与 kube-ipvs0 是每个节点各自的状态，必须逐节点修（并行）
		_ = runNodesConcurrently(logFile, nodes[1:], func(n provisionNode, w *os.File) error {
			patchNodeForwarding(w, n)
			return nil
		})
		// kubectl 自动补全（每台节点都装，运维登录即用）
		for _, n := range nodes {
			installKubectlCompletion(logFile, n)
		}
		// 节点间 SSH 全网格免密（与 k8s-deploy 的 passwordless 步骤对齐）
		setupPasswordlessSSH(logFile, nodes)
		// containerd 加 docker.io → Harbor 镜像源：中间件 addon 里有大量 docker.io/apecloud/*
		// 引用（KubeBlocks mysql 的 config-manager 等），离线集群不配这个会一直 ImagePullBackOff
		ensureContainerdHarborMirror(logFile, nodes)
	}

	// 自动纳管：SSH 到首个节点取 kubeconfig，注册进集群列表
	if len(nodes) > 0 {
		if err := registerClusterFromNode(task.Name, nodes[0]); err != nil {
			fmt.Fprintf(logFile, "[clusterone] 自动纳管失败(可手动纳管): %v\n", err)
		} else {
			fmt.Fprintf(logFile, "[clusterone] 已自动纳管集群 %s\n", task.Name)
		}
	}

	// 底座 = K8s + Longhorn：kk 的 addons 为空，Longhorn 由环境包注册的钩子补装
	if len(nodes) > 0 {
		runPostProvisionHook(task.Name, logFile)
	}

	fmt.Fprintf(logFile, "\n[clusterone] 集群底座下发成功\n")
	markProvisionStatus(task, "success")
	// 工作目录只留日志：pkg 副本每次约 1G（kk + 依赖），不清会持续吃盘
	_ = os.RemoveAll(filepath.Join(filepath.Dir(task.LogPath), "pkg"))
}

// setupPasswordlessSSH 配置节点间 SSH 全网格免密（与 k8s-deploy 的 passwordless 步骤一致）：
// 每节点生成 id_rsa → 收集所有公钥 → 合并去重写入每台节点的 authorized_keys，
// 结果是任意节点都能免密访问其它节点（1→2/3、2→1/3、3→1/2，加节点同理）。
// ensureContainerdHarborMirror 给每台节点加 docker.io → Harbor 镜像源并重启 containerd。
// KubeBlocks addon 的镜像引用（mysql config-manager 等）写死 docker.io/apecloud/*，
// 离线集群不配镜像源就会一直 ImagePullBackOff；Harbor 上项目名与 docker.io 下组织名一致
// （apecloud/...），所以直接把 docker.io 指到 Harbor 即可。
func ensureContainerdHarborMirror(logFile *os.File, nodes []provisionNode) {
	if len(nodes) == 0 {
		return
	}
	script := fmt.Sprintf(`set -e
CFG=/etc/containerd/config.toml
[ -f "$CFG" ] || { echo NO_CONTAINERD_CONFIG; exit 0; }
python3 - "$CFG" %s <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
changed = False
if 'registry.mirrors."docker.io"' not in s:
    anchor = '[plugins."io.containerd.cri.v1.images".registry.mirrors]'
    if anchor in s:
        s = s.replace(anchor, anchor + '\n        [plugins."io.containerd.cri.v1.images".registry.mirrors."docker.io"]\n          endpoint = ["http://%%s"]' %% sys.argv[2], 1)
        changed = True
if 'registry.configs."docker.io".auth' not in s and 'registry.configs."192.168.173.21".auth' not in s:
    anchor = '[plugins."io.containerd.cri.v1.images".registry.configs]'
    if anchor in s:
        s = s.replace(anchor, anchor + '\n        [plugins."io.containerd.cri.v1.images".registry.configs."docker.io".auth]\n          username = "admin"\n          password = "Harbor@2026cnit"', 1)
        changed = True
if changed:
    open(p, 'w').write(s)
    print("CONTAINERD_MIRROR_PATCHED")
else:
    print("CONTAINERD_MIRROR_ALREADY")
PY
if grep -q 'registry.mirrors."docker.io"' "$CFG" 2>/dev/null; then
  systemctl restart containerd && sleep 3 && echo CONTAINERD_RESTARTED
fi
`, centralRegistry)
	for _, n := range nodes {
		out, err := runNodeCommand(n, script)
		if err != nil {
			fmt.Fprintf(logFile, "[clusterone] %s 配置 containerd 镜像源失败: %v\n", n.Address, err)
			continue
		}
		fmt.Fprintf(logFile, "[clusterone] %s containerd: %s\n", n.Address, strings.TrimSpace(out))
	}
}

func setupPasswordlessSSH(logFile *os.File, nodes []provisionNode) {
	if len(nodes) == 0 {
		return
	}
	genScript := `mkdir -p $HOME/.ssh && chmod 700 $HOME/.ssh
if [ ! -f $HOME/.ssh/id_rsa ]; then ssh-keygen -t rsa -b 4096 -f $HOME/.ssh/id_rsa -N "" -C "clusterone" >/dev/null 2>&1; fi
cat $HOME/.ssh/id_rsa.pub 2>/dev/null
`
	pubkeys := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out, err := runNodeCommand(n, genScript)
		if err != nil {
			fmt.Fprintf(logFile, "[clusterone] %s 生成/读取 SSH 密钥失败: %v\n", n.Address, err)
			continue
		}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "ssh-rsa ") || strings.HasPrefix(line, "ssh-ed25519 ") {
				pubkeys = append(pubkeys, line)
				break
			}
		}
	}
	if len(pubkeys) == 0 {
		fmt.Fprintf(logFile, "[clusterone] 未收集到任何公钥，跳过节点间免密\n")
		return
	}
	ok := 0
	for _, n := range nodes {
		var b strings.Builder
		b.WriteString("mkdir -p $HOME/.ssh && chmod 700 $HOME/.ssh\n")
		b.WriteString("TMP_AUTH=$(mktemp)\n")
		b.WriteString("if [ -f $HOME/.ssh/authorized_keys ]; then cat $HOME/.ssh/authorized_keys >> \"$TMP_AUTH\"; fi\n")
		for _, pk := range pubkeys {
			fmt.Fprintf(&b, "echo '%s' >> \"$TMP_AUTH\"\n", pk)
		}
		b.WriteString("sort -u \"$TMP_AUTH\" > $HOME/.ssh/authorized_keys\n")
		b.WriteString("rm -f \"$TMP_AUTH\"\n")
		b.WriteString("chmod 600 $HOME/.ssh/authorized_keys\n")
		b.WriteString("echo AUTH_KEYS_UPDATED\n")
		if out, err := runNodeCommand(n, b.String()); err != nil {
			fmt.Fprintf(logFile, "[clusterone] %s 分发公钥失败: %v\n%s\n", n.Address, err, out)
			continue
		}
		ok++
	}
	fmt.Fprintf(logFile, "[clusterone] 节点间 SSH 免密已配置（%d 台节点 × %d 个公钥）\n", ok, len(pubkeys))
}

// installKubectlCompletion 给节点配置 kubectl 自动补全（含 k 别名）。
func installKubectlCompletion(logFile *os.File, n provisionNode) {
	script := `set +e
command -v kubectl >/dev/null 2>&1 || exit 0
mkdir -p /etc/bash_completion.d
kubectl completion bash > /etc/bash_completion.d/kubectl 2>/dev/null || exit 0
for rc in /root/.bashrc /home/*/.bashrc; do
  [ -f "$rc" ] || continue
  grep -q 'bash_completion.d/kubectl' "$rc" 2>/dev/null || printf '\n# kubectl 自动补全\nsource /etc/bash_completion.d/kubectl 2>/dev/null || true\n' >> "$rc"
  grep -q 'alias k=kubectl' "$rc" 2>/dev/null || printf 'alias k=kubectl\ncomplete -o default -F __start_kubectl k\n' >> "$rc"
done
echo kubectl-completion-ready
`
	out, err := runNodeCommand(n, script)
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] %s kubectl 补全配置失败: %v\n", n.Address, err)
		return
	}
	if s := strings.TrimSpace(out); s != "" {
		fmt.Fprintf(logFile, "[clusterone] %s 补全: %s\n", n.Address, s)
	}
}

// ensureNodeTimezone 把节点时区统一为 Asia/Shanghai。
// 官方系统镜像默认都是 Etc/UTC：不设时区时节点上所有容器（Go 服务）都按 UTC 写时间，
// 与 MySQL/页面展示的 +08 对不上（license 的 effected_at 就踩过这个坑）。
// 失败只记日志，不阻塞集群底座安装。
func ensureNodeTimezone(logFile *os.File, n provisionNode) {
	script := `set +e
timedatectl set-timezone Asia/Shanghai >/dev/null 2>&1
# 有些发行版 timedatectl 不写 /etc/timezone，而部分程序只认这个文件，这里统一兜底
ln -sf /usr/share/zoneinfo/Asia/Shanghai /etc/localtime
echo Asia/Shanghai > /etc/timezone
date '+%Y-%m-%d %H:%M:%S %Z'`
	out, err := runNodeCommand(n, script)
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] %s 设置时区失败: %v\n", n.Address, err)
		return
	}
	fmt.Fprintf(logFile, "[clusterone] %s 时区: %s\n", n.Address, strings.TrimSpace(out))
}

// patchNodeForwarding 只做每节点的转发/ipvs 修正（集群级补丁只对首节点做一次即可）。
func patchNodeForwarding(logFile *os.File, n provisionNode) {
	script := `set +e
if nft list chain ip filter FORWARD >/dev/null 2>&1; then
  if nft list chain ip filter FORWARD 2>/dev/null | grep -q 'policy drop'; then
    nft 'add chain ip filter FORWARD { type filter hook forward priority filter; policy accept; }' >/dev/null 2>&1 && echo nft-forward-accept
  fi
fi
if ip link show kube-ipvs0 >/dev/null 2>&1; then
  ip link set kube-ipvs0 up 2>/dev/null && echo ipvs0-up
fi
# nodelocaldns 的 dummy 接口必须是 UP，否则 pod 的 DNS（169.254.25.10）全部解析失败
if ip link show nodelocaldns >/dev/null 2>&1; then
  ip link set nodelocaldns up 2>/dev/null && echo nodelocaldns-up
fi
`
	out, err := runNodeCommand(n, script)
	if err != nil {
		fmt.Fprintf(logFile, "[clusterone] %s 网络修正失败: %v\n%s\n", n.Address, err, out)
		return
	}
	fmt.Fprintf(logFile, "[clusterone] %s 网络修正: %s\n", n.Address,
		strings.ReplaceAll(strings.TrimSpace(out), "\n", "; "))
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

	// 节点装了 docker 时，docker 会用 nftables 建 `table ip filter` 的 FORWARD 链且 policy=drop，
	// 而 flannel/kube-proxy 写的是 iptables(legacy) 表；nft 的 forward drop 会让跨节点 pod 流量
	// 在转发阶段被丢弃（表现为：同节点 pod 通、跨节点全不通、node→对端 cni0 却可达）。
	// kube-proxy 用 ipvs 模式时，kube-ipvs0 必须 UP，否则所有 ClusterIP（含 apiserver 10.233.0.1）不通。
	fixScript := `set +e
if nft list chain ip filter FORWARD >/dev/null 2>&1; then
  if nft list chain ip filter FORWARD 2>/dev/null | grep -q 'policy drop'; then
    nft 'add chain ip filter FORWARD { type filter hook forward priority filter; policy accept; }' >/dev/null 2>&1 && echo nft-forward-accept
  fi
fi
if ip link show kube-ipvs0 >/dev/null 2>&1; then
  ip link set kube-ipvs0 up 2>/dev/null && echo ipvs0-up
fi
`
	if out, err := runNodeCommand(n, fixScript); err != nil {
		fmt.Fprintf(logFile, "[clusterone] 网络修正失败: %v\n%s\n", err, out)
	} else {
		fmt.Fprintf(logFile, "[clusterone] 网络修正: %s\n", strings.ReplaceAll(strings.TrimSpace(out), "\n", "; "))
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

// prepareKubeletPause 把离线包的 pause 镜像预置成 kubelet 默认 sandbox 名（registry.k8s.io/pause:3.10.1），
// 避免 kubeadm init 首次启动 kubelet 时去拉公网 registry.k8s.io（内网无 DNS，直接失败）。
func prepareKubeletPause(n provisionNode, packageDir string, logFile *os.File) error {
	pauseTar := filepath.Join(packageDir, "images", "kubekey", "pause-3.9.tar")
	if _, err := os.Stat(pauseTar); err != nil {
		return fmt.Errorf("pause 离线包不存在: %w", err)
	}
	if err := copyFileToNode(n, pauseTar, "/tmp/pause-3.9.tar", "+r"); err != nil {
		return err
	}
	script := `set -e
ctr -n k8s.io images import /tmp/pause-3.9.tar >/dev/null 2>&1 || true
if ! ctr -n k8s.io images ls -q 2>/dev/null | grep -q 'registry.k8s.io/pause:3.10.1'; then
  ctr -n k8s.io images tag registry.cn-beijing.aliyuncs.com/kubesphereio/pause:3.9 registry.k8s.io/pause:3.10.1 2>/dev/null || true
fi
if ! ctr -n k8s.io images ls -q 2>/dev/null | grep -q 'registry.k8s.io/pause:3.10.1'; then
  ctr -n k8s.io images tag 192.168.173.21/kubesphereio/pause:3.9 registry.k8s.io/pause:3.10.1 2>/dev/null || true
fi
rm -f /tmp/pause-3.9.tar
ctr -n k8s.io images ls -q 2>/dev/null | grep -q 'registry.k8s.io/pause:3.10.1' && echo pause-ready
`
	out, err := runNodeCommand(n, script)
	if err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(out))
	}
	fmt.Fprintf(logFile, "  pause 预置: %s\n", strings.TrimSpace(out))
	return mirrorImagesOnNode(n, logFile)
}

// mirrorImages 是需要从 Harbor 预置成「公网镜像名」的清单：
// 有些 chart/operator 把镜像写死成 docker.io/xxx（离线环境无 DNS），提前 tag 好即可直接命中本地。
var mirrorImages = [][2]string{
	{"pingcap/tidb-operator:v1.6.6", "docker.io/pingcap/tidb-operator:v1.6.6"},
}

// mirrorImagesOnNode 把中心仓里的镜像 tag 成公网名字，避免离线环境拉 docker.io 失败。
func mirrorImagesOnNode(n provisionNode, logFile *os.File) error {
	var b strings.Builder
	b.WriteString("set +e\n")
	// 本地盘组件的落盘目录（local PV 的 path 必须预先存在，否则 mount 失败）：
	// kk 生成的节点名是 k8s-nodeN，PV 路径按 /data/<comp>/<nodeName>，这里预建一批，
	// 避免下发 Kafka 等组件时出现 "path ... does not exist" 的挂载失败。
	b.WriteString("for i in 1 2 3 4 5 6 7 8 9 10; do mkdir -p /data/kafka/k8s-node$i-0 /data/kafka/k8s-node$i-1 /data/kafka/k8s-node$i /data/elasticsearch/k8s-node$i /data/tdengine/k8s-node$i; done 2>/dev/null\n")
	b.WriteString("mkdir -p /data/kafka /data/elasticsearch /data/tdengine 2>/dev/null\n")
	// 注意：不要预建 /etc/ssl/etcd/ssl（空目录会被 kk 当作「已有证书」复用而报错），
	// 也不要删 /usr/local/bin/etcd*——kk 的 ExistETCDHealthCheck 需要 etcdctl。
	// 节点重置彻底后（/etc/ssl/etcd 有 ca.pem+ca-key.pem）kk 会走 GenerateETCDCerts。
	b.WriteString("systemctl disable --now etcd >/dev/null 2>&1; rm -f /etc/systemd/system/etcd.service >/dev/null 2>&1; systemctl daemon-reload >/dev/null 2>&1\n")
	for _, kv := range mirrorImages {
		src := "192.168.173.21/" + kv[0]
		dst := kv[1]
		fmt.Fprintf(&b, `if ! ctr -n k8s.io images ls -q 2>/dev/null | grep -q '%s'; then
  ctr -n k8s.io images pull --plain-http --user admin:Harbor@2026cnit %s >/dev/null 2>&1
  ctr -n k8s.io images tag %s %s >/dev/null 2>&1
fi
ctr -n k8s.io images ls -q 2>/dev/null | grep -q '%s' && echo 'mirror-ready %s'
`, dst, src, src, dst, dst, dst)
	}
	out, err := runNodeCommand(n, b.String())
	if err != nil {
		fmt.Fprintf(logFile, "  [警告] 预置镜像失败: %v %s\n", err, strings.TrimSpace(out))
		return nil
	}
	if s := strings.TrimSpace(out); s != "" {
		fmt.Fprintf(logFile, "  镜像预置: %s\n", strings.ReplaceAll(s, "\n", "; "))
	}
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
# 重装/重建集群时 /etc/containerd 可能已被清掉，不建目录会导致写 config.toml 直接失败
mkdir -p /etc/containerd /usr/local/sbin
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
# containerd 2.x 把 CRI 插件拆成 io.containerd.cri.v1.runtime / .images，
# 旧的 io.containerd.grpc.v1.cri 路径在 2.x 上不再加载（crictl 会报 unknown service）。
# sandbox_image 用 kk 离线包导入的名字，避免依赖 Harbor。
CONTAINERD_MAJOR=$(/usr/bin/containerd --version 2>/dev/null | awk '{print $3}' | sed 's/^v//' | cut -d. -f1)
if [ "${CONTAINERD_MAJOR:-1}" -ge 2 ] 2>/dev/null; then
  cat > /etc/containerd/config.toml <<'CONFIG2'
version = 2
[plugins]
  [plugins."io.containerd.cri.v1.runtime"]
    sandbox_image = "registry.cn-beijing.aliyuncs.com/kubesphereio/pause:3.9"
    [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc]
      runtime_type = "io.containerd.runc.v2"
      [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.runc.options]
        SystemdCgroup = true
  [plugins."io.containerd.cri.v1.images"]
    [plugins."io.containerd.cri.v1.images".registry]
      [plugins."io.containerd.cri.v1.images".registry.mirrors]
        [plugins."io.containerd.cri.v1.images".registry.mirrors."192.168.173.21"]
          endpoint = ["http://192.168.173.21"]
        [plugins."io.containerd.cri.v1.images".registry.mirrors."registry.cnit.local"]
          endpoint = ["http://registry.cnit.local:5000"]
        [plugins."io.containerd.cri.v1.images".registry.mirrors."registry.cnit.local:5000"]
          endpoint = ["http://registry.cnit.local:5000"]
      [plugins."io.containerd.cri.v1.images".registry.configs]
        [plugins."io.containerd.cri.v1.images".registry.configs."192.168.173.21".auth]
          username = "admin"
          password = "Harbor@2026cnit"
        [plugins."io.containerd.cri.v1.images".registry.configs."192.168.173.21".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.cri.v1.images".registry.configs."registry.cnit.local".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.cri.v1.images".registry.configs."registry.cnit.local:5000".tls]
          insecure_skip_verify = true
CONFIG2
else
  cat > /etc/containerd/config.toml <<'CONFIG'
version = 2
[plugins]
  [plugins."io.containerd.grpc.v1.cri"]
    sandbox_image = "registry.cn-beijing.aliyuncs.com/kubesphereio/pause:3.9"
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
        [plugins."io.containerd.grpc.v1.cri".registry.mirrors."registry.cnit.local"]
          endpoint = ["http://registry.cnit.local:5000"]
        [plugins."io.containerd.grpc.v1.cri".registry.mirrors."registry.cnit.local:5000"]
          endpoint = ["http://registry.cnit.local:5000"]
      [plugins."io.containerd.grpc.v1.cri".registry.configs]
        [plugins."io.containerd.grpc.v1.cri".registry.configs."192.168.173.21".auth]
          username = "admin"
          password = "Harbor@2026cnit"
        [plugins."io.containerd.grpc.v1.cri".registry.configs."192.168.173.21".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.grpc.v1.cri".registry.configs."registry.cnit.local".tls]
          insecure_skip_verify = true
        [plugins."io.containerd.grpc.v1.cri".registry.configs."registry.cnit.local:5000".tls]
          insecure_skip_verify = true
CONFIG
fi
systemctl daemon-reload
systemctl enable containerd
# 必须 restart：enable --now 在 containerd 已运行时不会重载新写的 config，
# 旧配置继续跑会导致 crictl 报 unknown service runtime.v1.ImageService
systemctl restart containerd
sleep 3
systemctl is-active containerd
crictl version 2>/dev/null | head -2 || true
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
	// 状态必须落库：任务列表读的是 provision_tasks 表，只改内存会导致页面永久显示 running，
	// 重启后还会被 MarkInterruptedProvisionTasks 误标成 interrupted。
	if task.ID != "" {
		if id, err := strconv.ParseUint(task.ID, 10, 64); err == nil {
			_ = model.DB.Model(&model.ProvisionTask{}).Where("id = ?", id).
				Update("status", status).Error
		}
	}
}

// renderClusterConfig 生成 KubeKey Cluster YAML（3 控制面高可用，节点复用角色）。
func renderClusterConfig(name, version string, nodes []provisionNode) string {
	names := make([]string, 0, len(nodes))
	hostLines := make([]string, 0, len(nodes))
	for i, n := range nodes {
		hostName := fmt.Sprintf("k8s-node%d", i+1)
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
  name: %q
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
    # 与现网一致：PESS web-client 用 nodePort 80/443、TBOS web-remote 用 6080，
    # 默认范围 30000-32767 建不出来，必须放开到 80-40000。
    apiserverArgs:
      - service-node-port-range=80-40000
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
