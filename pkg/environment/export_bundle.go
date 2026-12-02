package environment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
	"sigs.k8s.io/yaml"
)

// ExportRoot 离线交付包落盘的根目录
const ExportRoot = "/data/clusterone/exports"

var refSafeRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// imageTarName 把镜像引用转成安全的 tar 文件名：ns_name_tag.tar
func imageTarName(ref string) string {
	r := strings.TrimPrefix(ref, CentralRegistry+"/")
	r = strings.TrimPrefix(r, LocalRegistry+"/")
	r = strings.ReplaceAll(r, "/", "_")
	r = strings.ReplaceAll(r, ":", "_")
	return refSafeRe.ReplaceAllString(r, "_") + ".tar"
}

// ExportBundleHandler POST /api/v1/_clusters/:cluster/env-templates/:id/export
// 异步把模板依赖的 chart 与镜像拉下来落到 /data/clusterone/exports/<dir>。
func ExportBundleHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var tpl model.EnvironmentTemplate
	if err := model.DB.First(&tpl, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	var req struct {
		Namespace   string               `json:"namespace"`
		Steps       []model.TemplateStep `json:"steps"`
		IncludeBase bool                 `json:"includeBase"`
	}
	_ = c.ShouldBindJSON(&req)

	steps := req.Steps
	if len(steps) == 0 {
		if err := json.Unmarshal([]byte(tpl.Steps), &steps); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
	}
	// 包级别由模板自动判断：有底座 → 整包/底座包；没有 → 单包。
	hasBase := templateHasBase(steps)
	hasWorkload := templateHasWorkload(steps)
	level := "business"
	switch {
	case hasBase && hasWorkload:
		level = "full"
	case hasBase && !hasWorkload:
		level = "base"
	}
	includeBase := hasBase

	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		ns = "pess-export"
	}
	clusterName := c.Param("cluster")
	if clusterName == "" {
		clusterName = c.GetHeader("x-cluster-name")
	}

	dir := filepath.Join(ExportRoot, fmt.Sprintf("%s-%s", refSafeRe.ReplaceAllString(tpl.Name, "_"), time.Now().Format("20060102-150405")))
	task := model.ExportTask{
		TemplateID: tpl.ID, TemplateName: tpl.Name, Cluster: clusterName,
		Status: "running", Dir: dir,
	}
	if err := model.DB.Create(&task).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	go func() {
		var sb strings.Builder
		logf := func(format string, args ...any) {
			fmt.Fprintf(&sb, "%s\n", redactRegistry(fmt.Sprintf(format, args...)))
			model.DB.Model(&model.ExportTask{}).Where("id = ?", task.ID).Update("log", sb.String())
		}
		status := "success"
		if err := runExport(context.Background(), cs, tpl.Name, steps, ns, dir, includeBase, level, logf); err != nil {
			status = "failed"
			logf("失败: %v", err)
		}
		model.DB.Model(&model.ExportTask{}).Where("id = ?", task.ID).Updates(map[string]any{
			"status": status, "log": sb.String(),
		})
		cleanupExports(logf)
	}()

	c.JSON(http.StatusAccepted, gin.H{"taskId": task.ID, "dir": dir, "status": "running"})
}

// runExport 真正执行导出：先出清单，再逐个拉 chart 与镜像。
func runExport(ctx context.Context, cs *cluster.ClientSet, tplName string, steps []model.TemplateStep, ns, dir string, includeBase bool, level string, logf func(string, ...any)) error {
	// 底座步骤的 params.os（ubuntu/euler）决定带哪套 OS 依赖；空=两套都带
	osName := ""
	for _, s := range steps {
		if s.Type == "builtin" && s.Builtin == "base" {
			osName = strings.ToLower(strings.TrimSpace(s.Params["os"]))
		}
	}
	if level == "base" {
		logf("包级别 base：只导出底座包（不导出模板 chart/镜像）")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := copyBasePackages(dir, osName, logf); err != nil {
			return err
		}
		logf("底座包已落地: %s", dir)
		return nil
	}
	if err := os.MkdirAll(filepath.Join(dir, "charts"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		return err
	}

	logf("解析模板 %s 的依赖…", tplName)
	m := buildExportManifest(ctx, cs, tplName, steps, ns)
	logf("chart %d 个，镜像 %d 个，缺失 %d 项", len(m.Charts), len(m.Images), len(m.Missing))
	if !m.OK {
		return fmt.Errorf("依赖不完整（%d 项缺失），拒绝导出：%s", len(m.Missing), strings.Join(m.Missing, "; "))
	}

	// 1) chart：helm pull 到 charts/，并把里面的中心仓地址改回节点本地仓库
	var chartFiles []bundleChart
	if err := os.MkdirAll(filepath.Join(dir, "values"), 0o755); err != nil {
		return err
	}
	for _, ch := range m.Charts {
		logf("拉取 chart %s/%s:%s", ch.Project, ch.Chart, ch.Version)
		cmd := exec.CommandContext(ctx, "helm", "pull",
			"oci://"+CentralRegistry+"/"+ch.Project+"/"+ch.Chart,
			"--version", ch.Version, "-d", filepath.Join(dir, "charts"), "--plain-http")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("拉取 chart %s 失败: %v %s", ch.Chart, err, strings.TrimSpace(string(out)))
		}
		file := fmt.Sprintf("%s-%s.tgz", ch.Chart, ch.Version)
		tgz := filepath.Join(dir, "charts", file)
		if err := rewriteChartToLocal(tgz); err != nil {
			return fmt.Errorf("改写 chart %s 的镜像地址失败: %w", ch.Chart, err)
		}
		// 同一套 values 写成 values.yaml：与验证时完全一致，装机时用 -f 传入
		_, vals, rerr := renderChartFull(ctx, cs, ns, ch.Chart, ch.Project, ch.Chart, ch.Version, "", "", io.Discard)
		if rerr != nil {
			logf("  警告: 生成 %s 的 values 失败: %v", ch.Chart, rerr)
		} else {
			if b, merr := yaml.Marshal(vals); merr == nil {
				body := strings.ReplaceAll(string(b), CentralRegistry, LocalRegistry)
				if werr := os.WriteFile(filepath.Join(dir, "values", file+".yaml"), []byte(body), 0o644); werr != nil {
					return werr
				}
			}
		}
		chartFiles = append(chartFiles, bundleChart{ch.Project, ch.Chart, ch.Version, file})
	}

	// 2) 镜像：docker pull → 打本地仓 tag → docker save 到 images/
	//    交付包里的镜像名必须是节点本地仓库（registry.cnit.local:5000），
	//    否则 load 出来仍是中心仓地址，装完后本地仓库与节点上都看不到这些镜像。
	for _, img := range m.Images {
		saveRef := img.LocalRef
		if saveRef == "" {
			saveRef = img.Source
		}
		logf("导出镜像 %s → %s", img.Source, saveRef)
		if out, err := exec.CommandContext(ctx, "docker", "pull", img.Source).CombinedOutput(); err != nil {
			return fmt.Errorf("docker pull %s 失败: %v %s", img.Source, err, strings.TrimSpace(string(out)))
		}
		if saveRef != img.Source {
			if out, err := exec.CommandContext(ctx, "docker", "tag", img.Source, saveRef).CombinedOutput(); err != nil {
				return fmt.Errorf("docker tag %s %s 失败: %v %s", img.Source, saveRef, err, strings.TrimSpace(string(out)))
			}
		}
		tar := filepath.Join(dir, "images", imageTarName(img.Source))
		if out, err := exec.CommandContext(ctx, "docker", "save", "-o", tar, saveRef).CombinedOutput(); err != nil {
			return fmt.Errorf("docker save %s 失败: %v %s", saveRef, err, strings.TrimSpace(string(out)))
		}
		// 清掉中心仓 tag（镜像本身保留在本地仓 tag 下），避免导出机残留两套名字
		if saveRef != img.Source {
			_ = exec.CommandContext(ctx, "docker", "rmi", img.Source).Run()
		}
	}
	logf("镜像与 chart 已落地: %s", dir)

	// 3) 写交付清单：images.yaml + checksums.txt + images.lst + install.sh
	if err := writeDatabaseSQL(dir, steps); err != nil {
		return err
	}
	if err := writeBundleManifests(dir, m); err != nil {
		return err
	}
	// 4) 基础包 / 底座包：交付包要能在裸机上从零装起（系统除外）
	if includeBase {
		if err := copyBasePackages(dir, osName, logf); err != nil {
			return err
		}
	} else {
		logf("跳过基础包/底座包（includeBase=false）")
	}
	if err := writeInstallScript(dir, m, chartFiles); err != nil {
		return err
	}
	if err := writeVerifyScript(dir); err != nil {
		return err
	}
	logf("已写入 images.yaml / images.lst / checksums.txt / install.sh")
	// 5) 打包成 tar.gz 落盘：下载直接给文件，不再实时压缩
	logf("压缩中…")
	tarPath := dir + ".tar.gz"
	if err := tarGzDir(dir, tarPath); err != nil {
		return fmt.Errorf("压缩 %s 失败: %w", tarPath, err)
	}
	if st, err := os.Stat(tarPath); err == nil {
		logf("已生成 %s（%.1f MB）", filepath.Base(tarPath), float64(st.Size())/1024/1024)
	}
	return nil
}

// rewriteChartToLocal 把 chart 包里的中心仓地址改回节点本地仓库，否则离线机器会去拉中心仓。
func rewriteChartToLocal(tgz string) error {
	tmp, err := os.MkdirTemp("", "chart-rw-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if out, err := exec.Command("tar", "xzf", tgz, "-C", tmp).CombinedOutput(); err != nil {
		return fmt.Errorf("解包失败: %v %s", err, strings.TrimSpace(string(out)))
	}
	// 目录里所有文本文件做一次替换
	script := fmt.Sprintf(`grep -rl %q %s 2>/dev/null | while read -r f; do sed -i 's|%s|%s|g' "$f"; done`,
		CentralRegistry, tmp, CentralRegistry, LocalRegistry)
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		return fmt.Errorf("替换失败: %v %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Remove(tgz); err != nil {
		return err
	}
	// 重新打包（保持 chart 目录在根）
	if out, err := exec.Command("sh", "-c", fmt.Sprintf("cd %s && tar czf %s *", tmp, tgz)).CombinedOutput(); err != nil {
		return fmt.Errorf("重新打包失败: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// BasePackageRoot 基础包/底座包在控制端的来源目录
const BasePackageRoot = "/data/pkg"

// basePackages 交付包里要带的基础/底座目录（系统除外，其余都走包内）。
var basePackages = []string{"ubuntu-2404-deps", "openeuler-2403-deps", "kubekey", "images"}

// copyBasePackages 把基础包（OS 依赖 deb/rpm）与底座包（kk + 离线二进制）复制进交付包。
// osName 为 ubuntu/euler 时只带对应发行版依赖；为空则两套都带。
func copyBasePackages(dir string, osName string, logf func(string, ...any)) error {
	baseDir := filepath.Join(dir, "base")
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return err
	}
	for _, name := range basePackages {
		if osName != "" {
			if strings.HasPrefix(name, "ubuntu") && osName != "ubuntu" {
				logf("  跳过 base/%s（目标 OS=%s）", name, osName)
				continue
			}
			if strings.HasPrefix(name, "openeuler") && osName != "euler" {
				logf("  跳过 base/%s（目标 OS=%s）", name, osName)
				continue
			}
		}
		src := filepath.Join(BasePackageRoot, name)
		st, err := os.Stat(src)
		if err != nil || !st.IsDir() {
			logf("  跳过 base/%s（%s 不存在）", name, src)
			continue
		}
		logf("  复制 base/%s …", name)
		if out, err := exec.Command("cp", "-a", src, filepath.Join(baseDir, name)).CombinedOutput(); err != nil {
			return fmt.Errorf("复制 %s 失败: %v %s", name, err, strings.TrimSpace(string(out)))
		}
	}
	// 记录到清单，便于装机时核对
	return nil
}

// writeVerifyScript 生成交付包自检脚本：装机前先跑它，确认包没坏、环境就绪。
func writeVerifyScript(dir string) error {
	body := `#!/bin/bash
# 离线交付包自检（由 ClusterOne 导出生成）
# 用法: REGISTRY=registry.cnit.local:5000 ./verify.sh
set -uo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
REGISTRY="${REGISTRY:-registry.cnit.local:5000}"
PASS=0; FAIL=0
ok()   { echo "  [ OK ] $1"; PASS=$((PASS+1)); }
bad()  { echo "  [FAIL] $1"; FAIL=$((FAIL+1)); }

echo "== 1. 校验文件完整性 =="
if (cd "$DIR" && sha256sum -c checksums.txt >/dev/null 2>&1); then ok "镜像 tar 与清单一致"; else bad "sha256 校验失败"; fi

echo "== 2. 交付内容齐全 =="
for f in install.sh images.yaml images.lst checksums.txt; do
  [ -f "$DIR/$f" ] && ok "$f" || bad "缺少 $f"
done
[ -d "$DIR/charts" ] && ok "charts/" || bad "缺少 charts/"

echo "== 3. chart 不含中心仓引用 =="
LEFT="$(grep -rl '192\.168\.173\.21' "$DIR/charts" 2>/dev/null | wc -l | tr -d ' ')"
[ "$LEFT" = "0" ] && ok "chart 已全部指向本地仓库" || bad "$LEFT 个 chart 仍引用中心仓"

echo "== 4. 本地镜像仓库可达 =="
if curl -sf -m 5 "http://$REGISTRY/v2/" >/dev/null 2>&1; then
  ok "http://$REGISTRY/v2/"
else
  bad "连不上 $REGISTRY（底座包是否已执行？）"
fi

echo "== 5. registry.cnit.local 域名可解析 =="
if getent hosts registry.cnit.local >/dev/null 2>&1; then ok "可解析"; else bad "无法解析 registry.cnit.local"; fi

echo "== 6. 基础包/底座包（可选） =="
if [ -d "$DIR/base" ]; then
  for d in "$DIR"/base/*; do [ -e "$d" ] && ok "base/$(basename "$d")"; done
else
  echo "  [ -- ] 未包含 base/（导出时 includeBase=false）"
fi

echo
echo "== 结果: 通过 $PASS 项，失败 $FAIL 项 =="
[ "$FAIL" = "0" ] || exit 1
`
	p := filepath.Join(dir, "verify.sh")
	return os.WriteFile(p, []byte(body), 0o755)
}

// bundleChart 交付包里一个已落地的 chart。
type bundleChart struct {
	Project, Chart, Version, File string
}

// writeInstallScript 生成离线安装脚本：校验 → 导入镜像并推到本地仓库 → helm 安装。
func writeInstallScript(dir string, m ExportManifest, charts []bundleChart) error {
	var sh strings.Builder
	sh.WriteString(`#!/bin/bash
# 离线交付包安装脚本（由 ClusterOne 导出生成）
# 用法: REGISTRY=registry.cnit.local:5000 NAMESPACE=pess-demo ./install.sh
set -euo pipefail
DIR="$(cd "$(dirname "$0")" && pwd)"
REGISTRY="${REGISTRY:-registry.cnit.local:5000}"
NAMESPACE="${NAMESPACE:-pess-demo}"
SKIP_REGISTRY_PUSH="${SKIP_REGISTRY_PUSH:-0}"

echo "==> 1/4 校验完整性"
(cd "$DIR" && sha256sum -c checksums.txt)

if [ "$SKIP_REGISTRY_PUSH" != "1" ]; then
  echo "==> 检查本地镜像仓库 $REGISTRY"
  if ! curl -sf -m 5 "http://$REGISTRY/v2/" >/dev/null 2>&1; then
    cat <<EOF
[错误] 连不上本地镜像仓库 http://$REGISTRY/v2/
本交付包假设"底座包"已经把节点本地仓库起好了（registry.cnit.local:5000）。
请先执行底座包（其中包含 registry 镜像与启动步骤），再运行本脚本。
临时跳过镜像导入可执行：SKIP_REGISTRY_PUSH=1 ./install.sh
EOF
    exit 1
  fi
  echo "==> 2/4 导入镜像并推送到 $REGISTRY"
  while IFS='|' read -r file src tgt; do
    [ -z "$file" ] && continue
    echo "  load $file"
    docker load -i "$DIR/$file"
    # target 里的仓库域名若与 REGISTRY 不同，按 REGISTRY 重写
    tgt="${tgt/registry.cnit.local:5000/$REGISTRY}"
    if [ "$src" != "$tgt" ]; then
      docker tag "$src" "$tgt"
    fi
    docker push "$tgt"
    # 清掉中心仓 tag 的本地镜像（镜像本身保留在本地仓 tag 下），避免节点残留
    if [ "$src" != "$tgt" ]; then
      docker rmi "$src" >/dev/null 2>&1 || true
    fi
  done < "$DIR/images.lst"
else
  echo "==> 2/4 跳过镜像导入（SKIP_REGISTRY_PUSH=1）"
fi

echo "==> 3/4 安装 chart 到命名空间 $NAMESPACE"
# 数据库初始化：先建业务库/用户/表，再装业务 chart（MySQL 与 TiDB 都走 mysql 协议）
if [ -d "$DIR/sql" ] && ls "$DIR"/sql/*.sql >/dev/null 2>&1; then
  MYSQL_NS="${MYSQL_NS:-middleware}"
  if [ -z "${MYSQL_POD:-}" ]; then
    for p in mysql-mysql-0 tidb-tidb-0; do
      if kubectl -n "$MYSQL_NS" get pod "$p" >/dev/null 2>&1; then MYSQL_POD="$p"; break; fi
    done
  fi
  if [ -z "${MYSQL_POD:-}" ]; then
    echo "==> 2.5/4 [警告] 未找到 MySQL/TiDB Pod（namespace=$MYSQL_NS），跳过数据库初始化"
    echo "    可指定：MYSQL_NS=xxx MYSQL_POD=yyy ./install.sh"
  else
    echo "==> 2.5/4 初始化数据库（$MYSQL_NS/$MYSQL_POD）"
    for f in "$DIR"/sql/*.sql; do
      echo "  执行 $(basename "$f")"
      kubectl -n "$MYSQL_NS" exec "$MYSQL_POD" -- sh -c "mysql -uroot -pcnit" < "$f" || { echo "[错误] 执行 $f 失败"; exit 1; }
    done
  fi
fi
if [ -d "$DIR/base" ]; then
  echo "    检测到 base/（基础包 + 底座包）；裸机请先执行其中的安装步骤："
  ls -1 "$DIR/base" | sed 's/^/      base\//'
fi
# 仓库地址不是默认值时，chart 内的引用也要跟着改，否则 pod 仍会去拉 registry.cnit.local
CHART_DIR="$DIR/charts"
VALUES_DIR="$DIR/values"
if [ "$REGISTRY" != "registry.cnit.local:5000" ]; then
  echo "    改写 chart/values 内的仓库地址为 $REGISTRY"
  CHART_DIR="$DIR/.charts-$REGISTRY"
  VALUES_DIR="$DIR/.values-$REGISTRY"
  rm -rf "$CHART_DIR" "$VALUES_DIR"; mkdir -p "$CHART_DIR" "$VALUES_DIR"
  for tgz in "$DIR"/charts/*.tgz; do
    tmp="$(mktemp -d)"
    tar xzf "$tgz" -C "$tmp"
    grep -rl "registry.cnit.local:5000" "$tmp" 2>/dev/null | while read -r f; do
      sed -i "s|registry.cnit.local:5000|$REGISTRY|g" "$f"
    done
    ( cd "$tmp" && tar czf "$CHART_DIR/$(basename "$tgz")" * )
    rm -rf "$tmp"
  done
  for vf in "$DIR"/values/*.yaml; do
    [ -f "$vf" ] || continue
    sed "s|registry.cnit.local:5000|$REGISTRY|g" "$vf" > "$VALUES_DIR/$(basename "$vf")"
  done
fi
HELM_EXTRA=()
install_chart() {  # $1=release  $2=chart 文件
  VF="$VALUES_DIR/$2.yaml"
  ARGS=()
  [ -f "$VF" ] && ARGS+=(-f "$VF")
  if [ "${HELM_DRY_RUN:-0}" = "1" ]; then
    helm template "$1" "$CHART_DIR/$2" -n "$NAMESPACE" --set namespace="$NAMESPACE" "${ARGS[@]}" >/dev/null \
      && echo "    [dry-run] $1 渲染通过"
  else
    helm upgrade --install "$1" "$CHART_DIR/$2" -n "$NAMESPACE" --create-namespace --set namespace="$NAMESPACE" "${ARGS[@]}"
  fi
}
`)
	for _, c := range charts {
		sh.WriteString(fmt.Sprintf(`install_chart %s %s
`, c.Chart, c.File))
	}
	sh.WriteString(`echo "==> 完成"
`)
	p := filepath.Join(dir, "install.sh")
	if err := os.WriteFile(p, []byte(sh.String()), 0o755); err != nil {
		return err
	}
	// images.lst 给 shell 用，避免在 bash 里解析 YAML
	// src 用本地仓引用：docker load 出来的镜像名就是 registry.cnit.local:5000/...
	var lst strings.Builder
	for _, img := range m.Images {
		src := img.LocalRef
		if src == "" {
			src = img.Source
		}
		lst.WriteString(fmt.Sprintf("images/%s|%s|%s\n", imageTarName(img.Source), src, img.LocalRef))
	}
	return os.WriteFile(filepath.Join(dir, "images.lst"), []byte(lst.String()), 0o644)
}

// writeDatabaseSQL 把模板里的数据库初始化步骤转成 sql/ 脚本（install.sh 装 chart 前执行）：
//   - init-databases → 建 13 个业务库 + yjtbos 用户
//   - tbos-ddl      → TBOS 库表
func writeDatabaseSQL(dir string, steps []model.TemplateStep) error {
	var files []struct{ name, body string }
	for _, s := range steps {
		if s.Type != "builtin" {
			continue
		}
		switch s.Builtin {
		case "init-databases":
			files = append(files, struct{ name, body string }{"init-databases.sql", initDatabasesSQL})
		case "tbos-ddl":
			ddl := strings.ReplaceAll(tbosDDL, "CREATE TABLE `", "CREATE TABLE IF NOT EXISTS `")
			if strings.TrimSpace(ddl) != "" {
				files = append(files, struct{ name, body string }{"tbos-ddl.sql", ddl})
			}
		}
	}
	if len(files) == 0 {
		return nil
	}
	sqlDir := filepath.Join(dir, "sql")
	if err := os.MkdirAll(sqlDir, 0o755); err != nil {
		return err
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(sqlDir, f.name), []byte(f.body), 0o644); err != nil {
			return fmt.Errorf("写 %s 失败: %w", f.name, err)
		}
	}
	return nil
}

// writeBundleManifests 生成交付包的自描述文件。
func writeBundleManifests(dir string, m ExportManifest) error {
	var y strings.Builder
	y.WriteString("# 离线交付包镜像清单（由 ClusterOne 导出，勿手工修改）\n")
	y.WriteString("version: 1.0.0\n")
	y.WriteString(fmt.Sprintf("template: %q\n", m.Template))
	y.WriteString(fmt.Sprintf("exported_at: %q\n", time.Now().Format(time.RFC3339)))
	y.WriteString("charts:\n")
	for _, c := range m.Charts {
		y.WriteString(fmt.Sprintf("  - ref: %q\n    project: %q\n    chart: %q\n    version: %q\n",
			c.Ref, c.Project, c.Chart, c.Version))
	}
	y.WriteString("images:\n")
	for _, img := range m.Images {
		y.WriteString(fmt.Sprintf("  - file: images/%s\n    source: %q\n    target: %q\n    digest: %q\n",
			imageTarName(img.Source), img.Source, img.LocalRef, img.Digest))
	}
	if err := os.WriteFile(filepath.Join(dir, "images.yaml"), []byte(y.String()), 0o644); err != nil {
		return err
	}
	// checksums.txt：对每个 tar 算 sha256，装机前校验用
	var cs strings.Builder
	for _, img := range m.Images {
		tar := filepath.Join(dir, "images", imageTarName(img.Source))
		sum, err := sha256File(tar)
		if err != nil {
			return err
		}
		cs.WriteString(fmt.Sprintf("%s  images/%s\n", sum, imageTarName(img.Source)))
	}
	return os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(cs.String()), 0o644)
}

// sha256File 计算文件 sha256。
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ListExportTasksHandler GET /export-tasks
func ListExportTasksHandler(c *gin.Context) {
	var list []model.ExportTask
	if err := model.DB.Order("id desc").Limit(50).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for i := range list {
		list[i].Available = exportArtifactExists(list[i])
	}
	c.JSON(http.StatusOK, list)
}

// GetExportTaskHandler GET /export-tasks/:id
func GetExportTaskHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.ExportTask
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	t.Available = exportArtifactExists(t)
	c.JSON(http.StatusOK, t)
}
