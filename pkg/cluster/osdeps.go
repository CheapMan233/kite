package cluster

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// osFamily 发行版家族：deb 系（Ubuntu/Debian）与 rpm 系（openEuler/CentOS/RHEL）。
// 判定规则与 k8s-deploy 的 deploy/lib/os-env.sh、deploy/internal/osdeps 同源。
type osFamily string

const (
	familyDeb osFamily = "deb"
	familyRPM osFamily = "rpm"
)

// osDepsDirName 返回该家族的离线依赖目录名（部署包里的同名目录）。
func osDepsDirName(fam osFamily) string {
	if fam == familyRPM {
		return "openeuler-2403-deps"
	}
	return "ubuntu-2404-deps"
}

// detectOSFamilyFromRelease 从 /etc/os-release 内容判定家族：
// 先看 ID，再看 ID_LIKE（派生发行版常只给 ID_LIKE），无法识别时回退 deb（Ubuntu 是既有基线）。
func detectOSFamilyFromRelease(text string) osFamily {
	var id, idLike string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.TrimSpace(k) {
		case "ID":
			id = strings.ToLower(v)
		case "ID_LIKE":
			idLike = strings.ToLower(v)
		}
	}
	switch id {
	case "ubuntu", "debian":
		return familyDeb
	case "openeuler", "centos", "rhel", "fedora":
		return familyRPM
	}
	switch {
	case strings.Contains(idLike, "debian"), strings.Contains(idLike, "ubuntu"):
		return familyDeb
	case strings.Contains(idLike, "openeuler"), strings.Contains(idLike, "rhel"),
		strings.Contains(idLike, "fedora"), strings.Contains(idLike, "centos"):
		return familyRPM
	}
	return familyDeb
}

// detectOSFamily 读取节点 /etc/os-release 判定家族，并返回发行版名（用于日志与前端展示）。
func detectOSFamily(n provisionNode) (osFamily, string, error) {
	out, err := runNodeCommand(n, `cat /etc/os-release 2>/dev/null`)
	if err != nil || strings.TrimSpace(out) == "" {
		return "", "", fmt.Errorf("读取 %s 的 /etc/os-release 失败: %v", n.Address, err)
	}
	name := ""
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(k) == "PRETTY_NAME" {
			name = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	if name == "" {
		name = "unknown"
	}
	return detectOSFamilyFromRelease(out), name, nil
}

// resolveLocalDepsDir 在部署包目录里定位该家族的离线依赖目录。
// 依次尝试 <packageDir>/<name>、<packageDir>/artifacts/<name>、<packageDir>/<name>/rpms 的上级。
func resolveLocalDepsDir(packageDir string, fam osFamily) string {
	name := osDepsDirName(fam)
	cands := []string{
		filepath.Join(packageDir, name),
		filepath.Join(packageDir, "artifacts", name),
		filepath.Join(packageDir, "k8s-offline-deploy", name),
	}
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return c
		}
	}
	return ""
}

// ensureNodeOSDeps 在节点上铺好系统依赖（deb 用 dpkg、rpm 用本地 yum 源），
// 这样 kk 的 precheck 不会因为缺 conntrack/socat 之类的包直接失败。
func ensureNodeOSDeps(n provisionNode, packageDir string, log io.Writer) error {
	fam, osName, err := detectOSFamily(n)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "[clusterone] 节点 %s 系统: %s（%s 系）\n", n.Address, osName, fam)

	localDir := resolveLocalDepsDir(packageDir, fam)
	if localDir == "" {
		return fmt.Errorf("找不到 %s 的离线依赖目录（期望 %s/%s）；缺它节点装不上 conntrack/socat/haproxy 等依赖，kk precheck 会失败",
			n.Address, packageDir, osDepsDirName(fam))
	}

	remoteDir := "/root/" + osDepsDirName(fam)
	if err := syncDirToNode(n, localDir, remoteDir); err != nil {
		return fmt.Errorf("同步依赖目录到 %s 失败: %w", n.Address, err)
	}
	fmt.Fprintf(log, "[clusterone] 已同步离线依赖到 %s:%s\n", n.Address, remoteDir)

	script := renderDebDepsScript(remoteDir)
	if fam == familyRPM {
		script = renderRPMDepsScript(remoteDir)
	}
	out, err := runNodeCommand(n, script)
	if err != nil {
		return fmt.Errorf("%s 依赖安装失败: %w\n%s", n.Address, err, strings.TrimSpace(out))
	}
	fmt.Fprintf(log, "[clusterone] %s 依赖安装完成: %s\n", n.Address, strings.TrimSpace(lastLine(out)))
	return nil
}

// syncDirToNode 把本地目录打成 tar.gz 传到节点后在远端解包到 remoteDir。
func syncDirToNode(n provisionNode, localDir, remoteDir string) error {
	base := filepath.Base(localDir)
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("deps-%d.tar.gz", time.Now().UnixNano()))
	defer os.Remove(tmp)
	pack := exec.Command("tar", "czf", tmp, "-C", filepath.Dir(localDir), base)
	if out, err := pack.CombinedOutput(); err != nil {
		return fmt.Errorf("打包 %s 失败: %v %s", localDir, err, strings.TrimSpace(string(out)))
	}
	remoteTmp := "/tmp/" + filepath.Base(tmp)
	if err := copyFileToNode(n, tmp, remoteTmp, "+r"); err != nil {
		return err
	}
	cmd := fmt.Sprintf("mkdir -p %s && tar xzf %s -C %s --strip-components=1 && rm -f %s", remoteDir, remoteTmp, remoteDir, remoteTmp)
	if out, err := runNodeCommand(n, cmd); err != nil {
		return fmt.Errorf("远端解包失败: %v %s", err, strings.TrimSpace(out))
	}
	return nil
}

// renderDebDepsScript deb 家族：按顺序装基础库再批量 dpkg -i，最后用 apt-get install -f 收尾并验收。
// 注意：`set -e` 下 `cmd && ...` 为假会让整个脚本退出，所以条件判断一律写成 if。
func renderDebDepsScript(depsDir string) string {
	return `set -e
DEPS_DIR='` + depsDir + `'
cd "$DEPS_DIR" || exit 1
# 关掉 needrestart 的每次 dpkg 调用扫描（Ubuntu 24.04 默认装，单次多花 5-10 秒）
export DEBIAN_FRONTEND=noninteractive
export NEEDRESTART_MODE=l
export NEEDRESTART_SUSPEND=1
# 一次性装完：原来 for 循环逐个 dpkg -i，37 个包就是 37 次 dpkg 启动 + 37 次 needrestart
# 扫描，实测每台节点 5-7 分钟；这里一次 dpkg 装全部，再 --configure -a 按依赖顺序收尾。
dpkg -i --force-confdef --force-confold --skip-same-version *.deb >/dev/null 2>&1 || true
dpkg --configure -a >/dev/null 2>&1 || true
# 离线机器上没有外网，apt 的重试会把这里拖很久：给足超时并禁止重试，装不上就交给下面的验收
apt-get install -f -y -o Acquire::http::Timeout=5 -o Acquire::https::Timeout=5 -o Acquire::Retries=0 >/dev/null 2>&1 || true
for b in containerd docker haproxy keepalived chronyc; do
  if ! command -v "$b" >/dev/null 2>&1; then
    echo "警告: 缺少 $b"
  fi
done
if dpkg --audit | grep -q .; then
  echo "仍有依赖未满足:"
  dpkg --audit
  exit 1
fi
# Longhorn 需要 iscsid 常驻：装了但没启动会让 longhorn-manager/引擎报不健康
if command -v iscsid >/dev/null 2>&1; then
  systemctl enable --now iscsid >/dev/null 2>&1 || true
  echo "iscsid: $(systemctl is-active iscsid 2>/dev/null)"
fi
echo "deb 依赖安装完成"
`
}

// renderRPMDepsScript rpm 家族：写本地 yum 源（enabled=0，按需 --enablerepo）后逐个安装并验收。
func renderRPMDepsScript(depsDir string) string {
	pkgs := "ca-certificates chrony conntrack-tools cryptsetup curl device-mapper ebtables ethtool " +
		"haproxy ipset iptables jq keepalived keyutils libcurl libnfsidmap multipath-tools " +
		"net-snmp net-tools nfs-utils nfs4-acl-tools open-iscsi openssl openssl-libs psmisc " +
		"rpcbind rsync socat sshpass tar tzdata"
	verify := "chrony conntrack-tools haproxy ipset iptables keepalived nfs-utils open-iscsi rsync socat"
	return `set -e
DEPS_DIR='` + depsDir + `'
cat > /etc/yum.repos.d/cnit-offline.repo <<EOF
[cnit-offline]
name=cnit offline deps
baseurl=file://${DEPS_DIR}/rpms
enabled=0
gpgcheck=0
EOF
for pkg in ` + pkgs + `; do
  if rpm -q "$pkg" > /dev/null 2>&1; then
    continue
  fi
  dnf -y --enablerepo=cnit-offline install "$pkg" > /dev/null 2>&1 || true
done
missing=""
for pkg in ` + verify + `; do
  if ! rpm -q "$pkg" > /dev/null 2>&1; then
    missing="$missing $pkg"
  fi
done
if [ -n "$missing" ]; then
  echo "缺少离线依赖:$missing"
  exit 1
fi
echo "rpm 依赖安装完成"
`
}

// lastLine 取输出的最后一行非空内容，用于日志摘要。
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if v := strings.TrimSpace(lines[i]); v != "" {
			return v
		}
	}
	return ""
}
