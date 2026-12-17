package cluster

import (
	"fmt"
	"os"
	"strings"
)

// tuneNodeMultipath 给每个节点的 multipathd 加「Longhorn 卷设备」黑名单（与 k8s-deploy 的
// tune_multipath 步骤对齐，幂等）。必须在 Longhorn 卷 attach 之前执行。
//
// Longhorn 的卷经 iSCSI 暴露成单路径 SCSI 设备（udev ID_PATH 形如
// ip-10.233.64.7:3260-iscsi-iqn.2019-10.io.longhorn:pvc-<uuid>-lun-1），节点上默认启用的
// multipathd 会把它当作多路径候选接管成 /dev/mapper/mpathX。被接管后 kubelet 调 mke2fs
// 格式化 Longhorn 设备会拒绝：
//
//	mke2fs: /dev/longhorn/pvc-xxx is apparently in use by the system; will not make a filesystem here!
//	→ MountVolume.MountDevice failed ... Pod 永远卡在 Init/ContainerCreating
//
// 黑名单按 udev 属性里的 longhorn 关键字精确匹配，不动真 SAN 多路径设备；已被接管且未被挂载的
// 映射会被释放（在用的一律不碰，避免打断业务卷）。上一代集群残留的「无成员设备」映射也一并释放。
func tuneNodeMultipath(logFile *os.File, nodes []provisionNode) error {
	return runNodesConcurrently(logFile, nodes, func(n provisionNode, w *os.File) error {
		out, err := runNodeCommand(n, nodeMultipathScript)
		if err != nil {
			fmt.Fprintf(w, "[clusterone] %s multipathd 黑名单下发失败: %v\n", n.Address, err)
			return err
		}
		if !strings.Contains(out, "MULTIPATH_OK") {
			fmt.Fprintf(w, "[clusterone] %s multipathd 黑名单未生效: %s\n", n.Address, strings.TrimSpace(out))
			return fmt.Errorf("节点 %s multipathd 黑名单未生效", n.Address)
		}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line == "MULTIPATH_OK" {
				continue
			}
			fmt.Fprintf(w, "[clusterone] %s: %s\n", n.Address, line)
		}
		return nil
	})
}

// nodeMultipathScript 是单节点的黑名单下发脚本。
// 我们的黑名单块整体重写（以头注释起到该 blacklist 块结束的 } 为止），重跑幂等，且随版本升级必然生效；
// 追加而非重写，保留运维自己的 defaults/device 段。判据收在最后一行 MULTIPATH_OK 上。
const nodeMultipathScript = `conf=/etc/multipath.conf
marker='iqn.2019-10.io.longhorn'
if grep -q "$marker" "$conf" 2>/dev/null; then
  awk 'BEGIN{s=0} /Kite 写入，勿手删/{s=1} s==1{ if ($0 ~ /^}/) {s=0}; next } {print}' "$conf" > "$conf.kite.tmp" &&
    mv "$conf.kite.tmp" "$conf"
fi
touch "$conf"
cat >> "$conf" <<'MULTIPATH_EOF'

# —— Longhorn 卷设备黑名单（Kite 写入，勿手删）——
# Longhorn 卷经 iSCSI 暴露为单路径 SCSI 设备（ID_PATH 含 iqn.2019-10.io.longhorn）；
# 被 multipathd 接管会让 kubelet 的 mke2fs 判定设备 in use，Pod 卡在 MountDevice 失败。
# 按 udev 属性里的 longhorn 关键字精确匹配，不影响真 SAN 多路径设备。
blacklist {
    property "(ID_PATH|ID_SERIAL|ID_WWN_WITH_EXTENSION).*longhorn.*"
    # 只靠上面那条 property 规则不够（multipath-tools 版本不同匹配语义有差异），
    # 下面按设备签名兜底：Longhorn 的 iSCSI 卷由 tgt 暴露，vendor/product 恒为 IET/VIRTUAL-DISK。
    device {
        vendor "IET"
        product "VIRTUAL-DISK"
    }
}
MULTIPATH_EOF
echo 'MULTIPATH_CONF_WRITTEN'
if command -v systemctl >/dev/null 2>&1 && systemctl is-active multipathd >/dev/null 2>&1; then
  systemctl reload multipathd >/dev/null 2>&1 || systemctl restart multipathd >/dev/null 2>&1 || true
fi
if command -v multipath >/dev/null 2>&1; then
  for m in $(multipath -ll 2>/dev/null | awk '$2 ~ /^\(/ {print $1}'); do
    lh=0; ndev=0
    for d in $(multipath -ll "$m" 2>/dev/null | grep -oE 'sd[a-z]+' | sort -u); do
      ndev=$((ndev+1))
      udevadm info "/dev/$d" 2>/dev/null | grep -q 'longhorn' && lh=1
    done
    stale=0; [ "$ndev" = 0 ] && stale=1
    if [ "$lh" = 1 ] || [ "$stale" = 1 ]; then
      if findmnt -rn -S "/dev/mapper/$m" >/dev/null 2>&1; then
        echo "MULTIPATH_SKIP_INUSE $m"
      elif multipath -f "$m" >/dev/null 2>&1; then
        echo "MULTIPATH_RELEASED $m"
      fi
    fi
  done
fi
grep -q "$marker" "$conf" 2>/dev/null || { echo 'MULTIPATH_FAIL 黑名单未写入' >&2; exit 1; }
echo 'MULTIPATH_OK'`
