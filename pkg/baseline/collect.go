package baseline

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// PackageRoot 是 K8s 底座离线包目录（kk 二进制 + 依赖 + 镜像 tar）。
const PackageRoot = "/data/clusterone/pkg"

// AssetsRoot 存放从 kite 二进制导出的静态资产（longhorn.yaml、tidb-operator CRD 等），
// 供基线收集时直接复制，避免 baseline 包反向依赖 environment 包。
const AssetsRoot = "/data/clusterone/assets"

// CentralRegistry 是中心仓地址（chart / 镜像都从这里取）。
const CentralRegistry = "192.168.173.21"

// middlewareCharts 定义每类中间件基线需要收集的 chart（name -> 默认版本）。
// MySQL 方案依赖 KubeBlocks（operator + addon），所以 mysql 基线要带上 kubeblocks；
// Kafka 走 bitnami kafka chart、TiDB 走 tidb-operator，都不再依赖 kubeblocks。
var middlewareCharts = map[string]map[string]string{
	"middleware/mysql": {
		"tidb":          "0.1.0",
		"tidb-operator": "v1-canary",
		"kubeblocks":    "1.0.2",
	},
	"middleware/kafka": {
		"kafka": "0.1.0",
	},
	"middleware/redis": {
		"redis": "0.1.0",
	},
	"middleware/elasticsearch": {
		"elasticsearch": "0.1.0",
	},
	"middleware/tdengine": {
		"tdengine": "0.1.0",
	},
}

// collectAssets 按基线类型自动收集资产到 target 目录，返回补充后的清单信息。
// 收集失败不致命：返回 error 时调用方仍可完成登记，只是包里内容少一些。
func collectAssets(kind, version, target string, o *CreateOptions) (components, images []string, charts map[string]string, err error) {
	components = o.Components
	images = o.Images
	charts = o.Charts

	switch {
	case kind == "k8s":
		o.K8sVersion = K8sBaseVersion
		cs, ie := collectK8sAssets(target)
		if ie != nil {
			return components, images, charts, ie
		}
		if len(cs) > 0 {
			components = mergeUnique(components, cs)
		}
	case kind == "longhorn":
		if e := copyIfExists(filepath.Join(AssetsRoot, "longhorn.yaml"), filepath.Join(target, "longhorn.yaml")); e != nil {
			return components, images, charts, e
		}
	case strings.HasPrefix(kind, "middleware/"):
		cs, e := collectMiddlewareCharts(kind, target, charts)
		if e != nil {
			return components, images, charts, e
		}
		charts = cs
		// MySQL 方案依赖 KubeBlocks 的 CRD 与 addon，随基线一起带走
		if kind == "middleware/mysql" {
			_ = copyIfExists(filepath.Join(AssetsRoot, "kubeblocks_crds.yaml"), filepath.Join(target, "kubeblocks_crds.yaml"))
			_ = copyIfExists(filepath.Join(AssetsRoot, "tidb_operator_crds.yaml"), filepath.Join(target, "tidb_operator_crds.yaml"))
		}
	}

	if len(images) > 0 {
		_ = os.WriteFile(filepath.Join(target, "images.lst"), []byte(strings.Join(images, "\n")+"\n"), 0o644)
	}
	return components, images, charts, nil
}

// K8sBaseVersion 是底座包对应的 Kubernetes 版本（写入 k8s 基线 manifest，下发时按它选版本）。
const K8sBaseVersion = "v1.28.8"

// collectK8sAssets 用硬链接把 kk 离线包（含 images）链进基线目录（同一 inode，不额外占盘），
// 并生成可直接离线安装的 install.sh + images.lst。下载的包解压后即可执行 install.sh。
func collectK8sAssets(target string) ([]string, error) {
	var comps []string
	entries, err := os.ReadDir(PackageRoot)
	if err != nil {
		return nil, fmt.Errorf("读取底座包目录失败: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		src := filepath.Join(PackageRoot, e.Name())
		dst := filepath.Join(target, e.Name())
		if err := linkTree(src, dst); err != nil {
			if cerr := copyTree(src, dst); cerr != nil {
				return comps, fmt.Errorf("收集 %s 失败: %v (复制回退也失败: %v)", e.Name(), err, cerr)
			}
		}
		comps = append(comps, e.Name())
	}
	// 镜像清单（kk 用 images.yaml 找系统镜像；images.lst 给人看）
	_ = copyIfExists(filepath.Join(PackageRoot, "images", "images.yaml"), filepath.Join(target, "images.yaml"))
	var tars []string
	_ = filepath.Walk(filepath.Join(PackageRoot, "images"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(info.Name(), ".tar") || strings.HasSuffix(info.Name(), ".tar.gz") {
			if rel, e := filepath.Rel(PackageRoot, path); e == nil {
				tars = append(tars, rel)
			}
		}
		return nil
	})
	sort.Strings(tars)
	if len(tars) > 0 {
		_ = os.WriteFile(filepath.Join(target, "images.lst"), []byte(strings.Join(tars, "\n")+"\n"), 0o644)
	}
	// 安装脚本：解包后直接执行即可离线装集群
	_ = os.WriteFile(filepath.Join(target, "install.sh"), []byte(k8sInstallScript), 0o755)
	_ = os.WriteFile(filepath.Join(target, "reset-node.sh"), []byte(k8sResetScript), 0o755)
	_ = os.WriteFile(filepath.Join(target, "prepare-node.sh"), []byte(k8sPrepareNodeScript), 0o755)
	_ = os.WriteFile(filepath.Join(target, "README.md"), []byte(k8sReadme), 0o644)
	return comps, nil
}

// k8sPrepareNodeScript 预置节点容器运行时：containerd 配置（指向 Harbor）+ pause 镜像。
// install.sh 会对配置里的每台节点执行它——缺了这步，containerd 2.x 用 kk 默认的 v1 配置
// 会报 unknown service runtime.v1.ImageService，kk 拉镜像直接失败。
const k8sPrepareNodeScript = `#!/bin/bash
# 节点运行时预置（containerd + pause）。参数：REGISTRY_IP PKG_DIR [USER PASS]
set -u
REG="${1:-192.168.173.21}"
DIR="${2:-$(cd "$(dirname "$0")" && pwd)}"
REG_USER="${3:-admin}"
REG_PASS="${4:-Harbor@2026cnit}"

echo "  预置 containerd（仓库 ${REG}）"
# 1) 二进制：缺失时从包内复制
if ! command -v containerd >/dev/null 2>&1; then
  for b in containerd containerd-shim-runc-v2 ctr; do
    [ -f "$DIR/kubekey/kubekey/containerd/bin/$b" ] && cp "$DIR/kubekey/kubekey/containerd/bin/$b" /usr/bin/ 2>/dev/null
  done
  chmod +x /usr/bin/containerd /usr/bin/ctr 2>/dev/null
fi
command -v runc >/dev/null 2>&1 || { [ -f "$DIR/kubekey/kubekey/runc/bin/runc" ] && cp "$DIR/kubekey/kubekey/runc/bin/runc" /usr/local/bin/ && chmod +x /usr/local/bin/runc; }
command -v crictl >/dev/null 2>&1 || { [ -f "$DIR/kubekey/kubekey/crictl/bin/crictl" ] && cp "$DIR/kubekey/kubekey/crictl/bin/crictl" /usr/local/bin/ && chmod +x /usr/local/bin/crictl; }

# 2) systemd unit
if [ ! -f /etc/systemd/system/containerd.service ]; then
cat > /etc/systemd/system/containerd.service <<'UNIT'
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
fi

# 3) config.toml：containerd 2.x 的 CRI 插件路径是 io.containerd.cri.v1.*
MAJOR=$(/usr/bin/containerd --version 2>/dev/null | awk '{print $3}' | sed 's/^v//' | cut -d. -f1)
mkdir -p /etc/containerd
if [ "${MAJOR:-1}" -ge 2 ] 2>/dev/null; then
cat > /etc/containerd/config.toml <<CONFIG2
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
      [plugins."io.containerd.cri.v1.images".registry.mirrors."${REG}"]
        endpoint = ["http://${REG}"]
      [plugins."io.containerd.cri.v1.images".registry.configs."${REG}".auth]
        username = "${REG_USER}"
        password = "${REG_PASS}"
      [plugins."io.containerd.cri.v1.images".registry.configs."${REG}".tls]
        insecure_skip_verify = true
CONFIG2
else
cat > /etc/containerd/config.toml <<CONFIG1
version = 2
[plugins]
  [plugins."io.containerd.grpc.v1.cri"]
    sandbox_image = "registry.cn-beijing.aliyuncs.com/kubesphereio/pause:3.9"
    enable_unprivileged_ports = true
    enable_unprivileged_icmp = true
    [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
      runtime_type = "io.containerd.runc.v2"
      [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc.options]
        SystemdCgroup = true
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."${REG}"]
      endpoint = ["http://${REG}"]
    [plugins."io.containerd.grpc.v1.cri".registry.configs."${REG}".auth]
      username = "${REG_USER}"
      password = "${REG_PASS}"
    [plugins."io.containerd.grpc.v1.cri".registry.configs."${REG}".tls]
      insecure_skip_verify = true
CONFIG1
fi

# 必须 restart：enable --now 在 containerd 已运行时不会重载新写的 config
systemctl daemon-reload
systemctl enable containerd >/dev/null 2>&1
systemctl restart containerd
sleep 3
echo "  containerd: $(systemctl is-active containerd) $(crictl version 2>/dev/null | head -1)"

# 4) pause 镜像预置成 kubelet 默认 sandbox 名，避免 kubeadm init 去拉公网
PAUSE_TAR="$DIR/images/kubekey/pause-3.9.tar"
if [ -f "$PAUSE_TAR" ]; then
  ctr -n k8s.io images import "$PAUSE_TAR" >/dev/null 2>&1 || true
  ctr -n k8s.io images tag registry.cn-beijing.aliyuncs.com/kubesphereio/pause:3.9 registry.k8s.io/pause:3.10.1 >/dev/null 2>&1 || true
fi
echo "  pause: $(ctr -n k8s.io images ls -q 2>/dev/null | grep -c pause) 个"
`

// k8sResetScript 是独立的节点重置脚本：install.sh --reset 会调用它，
// 多节点场景可以 scp 到其它节点各执行一次。
const k8sResetScript = `#!/bin/bash
# 节点标准重置（配合 install.sh 使用；本机执行）
# 依据 kubeadm 官方 reset 清单 + kk 的两个硬性要求：
#   1) /etc/ssl/etcd/ssl 必须有 ca.pem + ca-key.pem（否则 kk 走 FetchETCDCerts 直接 fatal）
#   2) /usr/local/bin/etcdctl 必须保留（kk 的 ExistETCDHealthCheck 依赖它）
set +e
echo "==> 1/6 停止服务"
systemctl stop kubelet 2>/dev/null
systemctl stop etcd 2>/dev/null
systemctl disable kubelet etcd 2>/dev/null

echo "==> 2/6 kubeadm reset"
kubeadm reset -f --cri-socket unix:///run/containerd/containerd.sock >/dev/null 2>&1

echo "==> 3/6 清理 k8s / etcd / CNI 目录"
rm -rf /etc/kubernetes /var/lib/kubelet /var/lib/etcd /var/lib/kube-proxy /etc/cni /var/lib/cni /run/flannel 2>/dev/null
rm -f /etc/systemd/system/kubelet.service /etc/systemd/system/etcd.service 2>/dev/null
rm -rf /etc/systemd/system/kubelet.service.d 2>/dev/null
systemctl daemon-reload >/dev/null 2>&1

echo "==> 4/6 清理网络残留"
ip link del flannel.1 2>/dev/null
ip link del cni0 2>/dev/null
ip link del kube-ipvs0 2>/dev/null
ip link del nodelocaldns 2>/dev/null
ipvsadm --clear 2>/dev/null
iptables -t nat -F 2>/dev/null
iptables -t filter -F 2>/dev/null
iptables -t raw -F 2>/dev/null

echo "==> 5/6 重建 etcd CA 对"
rm -rf /etc/ssl/etcd
mkdir -p /etc/ssl/etcd/ssl
cd /etc/ssl/etcd/ssl || exit 1
openssl genrsa -out ca-key.pem 2048 >/dev/null 2>&1
openssl req -x509 -new -nodes -key ca-key.pem -subj "/CN=etcd-ca" -days 3650 -out ca.pem 2>/dev/null
chmod 600 ca-key.pem 2>/dev/null

echo "==> 6/6 检查 etcd 二进制（install.sh 会补）"
command -v etcdctl >/dev/null 2>&1 && echo "etcdctl: $(etcdctl version 2>/dev/null | head -1)" || echo "etcdctl 缺失（install.sh 会从包内安装）"

echo -n "k8s 目录: "; ls /etc/kubernetes 2>/dev/null || echo "已清理"
echo -n "etcd 数据: "; ls /var/lib/etcd 2>/dev/null || echo "已清理"
echo -n "证书: "; ls /etc/ssl/etcd/ssl 2>/dev/null | tr '\n' ' '; echo
echo "reset 完成"
`

const k8sInstallScript = `#!/bin/bash
# K8s 底座离线安装（基线包自带 kk + 依赖 + 镜像，无需外网）
# 用法：
#   ./install.sh [配置文件]              # 直接安装（节点需已就绪）
#   ./install.sh [配置文件] --reset      # 先标准重置本机再安装
# 说明：--reset 只清理执行脚本的这台节点，多节点安装时其它节点请各自执行一次 reset
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
RESET=0
CONFARG=""
for a in "$@"; do
  case "$a" in
    --reset) RESET=1 ;;
    -*) echo "未知参数: $a"; exit 1 ;;
    *) CONFARG="$a" ;;
  esac
done
ARG="${CONFARG:-$DIR/config-sample.yaml}"
case "$ARG" in
  /*) CFG="$ARG" ;;
  ./*) CFG="$PWD/${ARG#./}" ;;
  *) CFG="$PWD/$ARG" ;;
esac
[ -f "$CFG" ] || { echo "配置文件不存在: $CFG"; exit 1; }
KK="$DIR/kubekey/kk"

if [ "$RESET" = "1" ]; then
  echo "==> 0/5 标准重置本机（--reset）"
  systemctl stop kubelet 2>/dev/null || true
  systemctl stop etcd 2>/dev/null || true
  systemctl disable kubelet etcd 2>/dev/null || true
  kubeadm reset -f --cri-socket unix:///run/containerd/containerd.sock >/dev/null 2>&1 || true
  rm -rf /etc/kubernetes /var/lib/kubelet /var/lib/etcd /var/lib/kube-proxy /etc/cni /var/lib/cni /run/flannel 2>/dev/null || true
  rm -f /etc/systemd/system/kubelet.service /etc/systemd/system/etcd.service 2>/dev/null || true
  rm -rf /etc/systemd/system/kubelet.service.d 2>/dev/null || true
  ip link del flannel.1 2>/dev/null || true
  ip link del cni0 2>/dev/null || true
  ip link del kube-ipvs0 2>/dev/null || true
  ip link del nodelocaldns 2>/dev/null || true
  ipvsadm --clear 2>/dev/null || true
  iptables -t nat -F 2>/dev/null || true
  iptables -t filter -F 2>/dev/null || true
  iptables -t raw -F 2>/dev/null || true
  # kk 要求 /etc/ssl/etcd/ssl 里已有 CA 对，否则走 FetchETCDCerts 直接 fatal
  rm -rf /etc/ssl/etcd
  mkdir -p /etc/ssl/etcd/ssl
  ( cd /etc/ssl/etcd/ssl \
    && openssl genrsa -out ca-key.pem 2048 >/dev/null 2>&1 \
    && openssl req -x509 -new -nodes -key ca-key.pem -subj "/CN=etcd-ca" -days 3650 -out ca.pem 2>/dev/null )
  chmod 600 /etc/ssl/etcd/ssl/ca-key.pem 2>/dev/null || true
  systemctl daemon-reload >/dev/null 2>&1 || true
  echo "    重置完成：k8s/etcd/CNI 已清理，CA 对已生成"
fi

echo "==> 1/5 校验离线包"
for p in kubekey/kk kubekey/kubekey images.yaml images.lst; do
  [ -e "$DIR/$p" ] || { echo "缺少 $p"; exit 1; }
done
chmod +x "$KK" 2>/dev/null || true

echo "==> 2/5 安装系统依赖"
if command -v dpkg >/dev/null 2>&1 && [ -d "$DIR/ubuntu-2404-deps" ]; then
  ( cd "$DIR/ubuntu-2404-deps" && dpkg -i ./*.deb >/dev/null 2>&1 || true )
  apt-get install -f -y -o Acquire::http::Timeout=5 -o Acquire::Retries=0 >/dev/null 2>&1 || true
elif command -v rpm >/dev/null 2>&1 && [ -d "$DIR/openeuler-2403-deps" ]; then
  rpm -Uvh --replacepkgs "$DIR"/openeuler-2403-deps/*.rpm >/dev/null 2>&1 || true
fi
systemctl enable --now iscsid >/dev/null 2>&1 || true

# kk 的 ExistETCDHealthCheck 依赖 etcdctl；包内自带 etcd 二进制，缺失时就地安装
if ! command -v etcdctl >/dev/null 2>&1; then
  ETCD_TGZ="$(ls "$DIR"/kubekey/kubekey/etcd/*/amd64/etcd-*-linux-amd64.tar.gz 2>/dev/null | head -1)"
  if [ -n "$ETCD_TGZ" ]; then
    TMPD="$(mktemp -d)"
    tar xzf "$ETCD_TGZ" -C "$TMPD"
    cp "$TMPD"/etcd-*-linux-amd64/etcd "$TMPD"/etcd-*-linux-amd64/etcdctl /usr/local/bin/ 2>/dev/null || true
    chmod +x /usr/local/bin/etcd /usr/local/bin/etcdctl 2>/dev/null || true
    rm -rf "$TMPD"
    echo "    已从包内安装 etcd/etcdctl"
  else
    echo "    警告：包内未找到 etcd 二进制，kk 的 etcd 健康检查可能失败"
  fi
fi

echo "==> 3/5 镜像清单：$(wc -l < "$DIR/images.lst") 个"
du -sh "$DIR/images" 2>/dev/null || true

echo "==> 3.5/5 预置节点运行时（containerd / pause）"
REGIP="$(grep -oE 'privateRegistry:[[:space:]]*"[^"]+"' "$CFG" 2>/dev/null | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+')"
REGIP="${REGIP:-192.168.173.21}"
if [ -x "$DIR/prepare-node.sh" ] || [ -f "$DIR/prepare-node.sh" ]; then
  bash "$DIR/prepare-node.sh" "$REGIP" "$DIR" || echo "    [警告] 本机 containerd 预置失败"
  # 多节点：把 prepare-node.sh + pause 镜像分发到其它节点各自执行
  if command -v sshpass >/dev/null 2>&1 && command -v python3 >/dev/null 2>&1; then
    SELF_IP="$(hostname -I 2>/dev/null | awk '{print $1}')"
    python3 - "$CFG" <<'PY' > /tmp/.kk-hosts.txt 2>/dev/null || true
import re, sys
s = open(sys.argv[1]).read()
pat = re.compile(r'address:\s*([0-9.]+).*?user:\s*([A-Za-z0-9_.-]+),\s*password:\s*"([^"]*)"')
for m in pat.finditer(s):
    print(m.group(1), m.group(2), m.group(3), sep='|')
PY
    while IFS='|' read -r addr user pass; do
      [ -z "$addr" ] && continue
      [ "$addr" = "$SELF_IP" ] && continue
      echo "    -> 分发预置到 $addr"
      sshpass -p "$pass" scp -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
        "$DIR/prepare-node.sh" "$DIR/images/kubekey/pause-3.9.tar" "$user@$addr:/tmp/" >/dev/null 2>&1 || { echo "      分发失败，跳过"; continue; }
      sshpass -p "$pass" ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "$user@$addr" \
        "bash /tmp/prepare-node.sh '$REGIP' '$DIR'" 2>&1 | sed 's/^/      /' || echo "      预置失败"
    done < /tmp/.kk-hosts.txt
    rm -f /tmp/.kk-hosts.txt
  else
    echo "    提示：本机缺少 sshpass/python3，其它节点请各自执行 ./prepare-node.sh"
  fi
fi

echo "==> 4/5 kk 安装集群：$CFG"
cd "$DIR/kubekey"
"$KK" create cluster -f "$CFG" --with-kubernetes v1.28.8 --container-manager containerd -y

echo "==> 5/5 完成"
kubectl get node -o wide || true

# 节点间 SSH 全网格免密（与 deploy 的 passwordless 一致）：每节点生成密钥，
# 收集所有公钥后合并去重写入每台的 authorized_keys。
if command -v sshpass >/dev/null 2>&1 && command -v python3 >/dev/null 2>&1; then
  python3 - "$CFG" <<'PY' > /tmp/.kk-pw-hosts.txt 2>/dev/null || true
import re, sys
s = open(sys.argv[1]).read()
pat = re.compile(r'address:\s*([0-9.]+).*?user:\s*([A-Za-z0-9_.-]+),\s*password:\s*"([^"]*)"')
for m in pat.finditer(s):
    print(m.group(1), m.group(2), m.group(3), sep='|')
PY
  PUBKEYS=""
  while IFS='|' read -r addr user pass; do
    [ -z "$addr" ] && continue
    PK=$(sshpass -p "$pass" ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "$user@$addr" \
      'mkdir -p $HOME/.ssh && chmod 700 $HOME/.ssh
       [ -f $HOME/.ssh/id_rsa ] || ssh-keygen -t rsa -b 4096 -f $HOME/.ssh/id_rsa -N "" -C "clusterone" >/dev/null 2>&1
       cat $HOME/.ssh/id_rsa.pub' 2>/dev/null | grep -E '^ssh-(rsa|ed25519) ' | head -1)
    [ -n "$PK" ] && PUBKEYS="$PUBKEYS$PK
"
  done < /tmp/.kk-pw-hosts.txt
  if [ -n "$PUBKEYS" ]; then
    while IFS='|' read -r addr user pass; do
      [ -z "$addr" ] && continue
      printf '%s' "$PUBKEYS" | sshpass -p "$pass" ssh -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null "$user@$addr" \
        'mkdir -p $HOME/.ssh && chmod 700 $HOME/.ssh
         TMP=$(mktemp); [ -f $HOME/.ssh/authorized_keys ] && cat $HOME/.ssh/authorized_keys >> "$TMP"
         cat >> "$TMP"; sort -u "$TMP" > $HOME/.ssh/authorized_keys; rm -f "$TMP"; chmod 600 $HOME/.ssh/authorized_keys
         echo AUTH_KEYS_UPDATED' 2>&1 | sed 's/^/    /'
    done < /tmp/.kk-pw-hosts.txt
    echo "    节点间 SSH 免密已配置"
  fi
  rm -f /tmp/.kk-pw-hosts.txt
fi

# kubectl 自动补全：补全脚本落在 /etc/bash_completion.d，并挂到交互式 shell
if command -v kubectl >/dev/null 2>&1; then
  mkdir -p /etc/bash_completion.d
  if kubectl completion bash > /etc/bash_completion.d/kubectl 2>/dev/null; then
    for rc in /root/.bashrc /home/*/.bashrc; do
      [ -f "$rc" ] || continue
      grep -q 'bash_completion.d/kubectl' "$rc" 2>/dev/null || \
        printf '\n# kubectl 自动补全\nsource /etc/bash_completion.d/kubectl 2>/dev/null || true\n' >> "$rc"
      grep -q 'alias k=kubectl' "$rc" 2>/dev/null || \
        printf "alias k=kubectl\ncomplete -o default -F __start_kubectl k\n" >> "$rc"
    done
    echo "    kubectl 自动补全已安装（/etc/bash_completion.d/kubectl，新 shell 生效）"
  else
    echo "    警告：kubectl completion 生成失败，跳过补全"
  fi
fi
echo
echo "注意：docker 的 nft FORWARD 若为 drop，会导致跨节点 pod 不通，检查："
echo "  nft list chain ip filter FORWARD    # 应为 policy accept"
echo "  ip link set kube-ipvs0 up           # kube-proxy ipvs 模式必须 UP"
echo "  ip link set nodelocaldns up         # pod DNS 依赖它"
`

const k8sReadme = `# K8s 底座基线包

内容：
- kubekey/            kk 二进制 + 离线配置（安装器）
- ubuntu-2404-deps/   deb 依赖（Ubuntu 24.04）
- openeuler-2403-deps/ rpm 依赖（openEuler 24.03）
- images/             系统镜像 tar（kube-apiserver/pause/etcd/coredns/flannel 等）
- images.lst          镜像文件清单
- images.yaml         kk 使用的镜像映射
- install.sh          离线安装脚本（支持 --reset）
- reset-node.sh       节点标准重置脚本（多节点时 scp 到各节点分别执行）
- manifest.json       基线元信息

安装：
    tar xzf k8s-<version>.tar.gz && cd <version>
    ./install.sh config-3node.yaml                 # 节点已就绪时直接装
    ./install.sh config-3node.yaml --reset         # 先标准重置本机再装（多节点需各节点执行）

--reset 会做：停 kubelet/etcd → kubeadm reset → 清理 /etc/kubernetes、/var/lib/{kubelet,etcd,kube-proxy}、
/run/flannel、CNI 目录 → 删 flannel.1/cni0/kube-ipvs0/nodelocaldns → 清 ipvs/iptables →
重建 /etc/ssl/etcd/ssl 的 CA 对（kk 要求 ca.pem + ca-key.pem）。
etcd/etcdctl 缺失时会从包内 kubekey/kubekey/etcd/ 自动安装。

注意：
1. 镜像全部在本地，安装过程不需要外网；如需覆盖仓库地址可设 REGISTRY 环境变量
2. 节点若装了 docker，其 nft 规则可能把 FORWARD 设为 drop，install.sh 会打印检查命令
3. 基线只增不改，安装失败请新建版本而不是改这个包
`

// collectMiddlewareCharts 从中心仓拉取该中间件需要的 chart 到基线目录。
func collectMiddlewareCharts(kind, target string, given map[string]string) (map[string]string, error) {
	needles := middlewareCharts[kind]
	out := map[string]string{}
	for name, defVer := range needles {
		ver := defVer
		if given != nil {
			if v, ok := given[name]; ok && v != "" {
				ver = v
			}
		}
		if err := helmPull(name, ver, target); err != nil {
			return out, fmt.Errorf("拉取 chart %s:%s 失败: %w", name, ver, err)
		}
		out[name] = ver
	}
	return out, nil
}

// helmPull 用 helm 拉取 OCI chart 到目录（离线仓库是 HTTP，需 --plain-http）。
func helmPull(name, version, target string) error {
	helm, err := exec.LookPath("helm")
	if err != nil {
		return fmt.Errorf("未找到 helm: %w", err)
	}
	url := fmt.Sprintf("oci://%s/middleware/%s", CentralRegistry, name)
	cmd := exec.Command(helm, "pull", url, "--version", version, "--plain-http", "--destination", target)
	cmd.Env = append(os.Environ(), "HELM_EXPERIMENTAL_OCI=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// linkTree 递归创建硬链接（同 inode，不占额外空间）；跨设备时由调用方回退到复制。
func linkTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.Link(path, target); err != nil {
			return err
		}
		return nil
	})
}

// copyIfExists 源文件存在时复制（不存在不算错误）。
func copyIfExists(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return nil
}

func mergeUnique(base, extra []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, base...), extra...) {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
