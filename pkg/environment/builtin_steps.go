package environment

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// longhornManifest 是 Longhorn 的部署清单（来自 k8s-deploy 的 assets/manifests/longhorn.yaml）。
// Longhorn 没有官方 helm chart，统一用清单 apply，作为独立基线。
//
//go:embed assets/longhorn.yaml
var longhornManifest string

// kubeblocksCRDs 是 KubeBlocks 的完整 CRD 包（来自 k8s-deploy 的 kubeblocks_crds.yaml）。
// chart 里不含 addons.extensions.kubeblocks.io 等 CRD，必须先单独 apply，否则 chart 的
// addon 资源会因 CRD 未注册而失败。仅 MySQL 方案（KubeBlocks）需要，TiDB 不用。
//
//go:embed assets/kubeblocks_crds.yaml
var kubeblocksCRDs string

// snapshotCRDs 是快照 CRD（来自 k8s-deploy 的 kubeblocks+mysql+redis+kafka/snapshot.storage.k8s.io_*.yaml）。
// KubeBlocks 的 dataprotection 控制器会 watch VolumeSnapshot/VolumeSnapshotContent；不铺这些 CRD 时
// kubeblocks-dataprotection 会一直 CrashLoopBackOff（"timed out waiting for cache to be synced for
// Kind *v1.VolumeSnapshot"）。
//
//go:embed assets/snapshot_crds.yaml
var snapshotCRDs string

// tidbOperatorCRDs 是 TiDB Operator 的 CRD 包（来自 k8s-deploy 的 tidb-operator-crds/crds.yaml）。
// tidb-operator chart 不自带 CRD，必须先 apply，否则 tidb chart 的 TidbCluster 会失败。
//
//go:embed assets/tidb_operator_crds.yaml
var tidbOperatorCRDs string

// 内置动作的名字（模板步骤展示用）。
var builtinStepNames = map[string]string{
	"longhorn":                 "Longhorn 分布式存储（清单 apply）",
	"middleware":               "下发中间件（MySQL/ES/Kafka/Redis/TDengine）",
	"middleware-mysql":         "数据库（TiDB/MySQL）",
	"middleware-kafka":         "Kafka（chart，combined）",
	"middleware-redis":         "Redis 主从",
	"middleware-elasticsearch": "Elasticsearch",
	"middleware-tdengine":      "TDengine",
	"mysql-root-password":      "重置 MySQL root 密码",
	"init-databases":           "建业务库与 yjtbos 用户",
	"tbos-ddl":                 "TBOS 库表初始化",
	"default-license":          "写入默认 license",
	"rbac":                     "下发 RBAC",
	"kafka-topics":             "Kafka topic 预建",
	"host-aliases":             "注入中间件 hostAliases",
	"expose-ports":             "暴露 web-client / web 端口",
	"restart-deployments":      "重启业务 Deployment",
	"sync-menus":               "同步菜单到 auth",
}

// builtinPreKeys 只依赖中间件、不碰业务 Pod/Service 的动作，排在业务 Helm 之前：
// 业务服务启动时库表/中间件已经就绪，避免起来就 CrashLoop。
var builtinPreKeys = []string{
	"middleware",
	"mysql-root-password",
	"init-databases",
	"tbos-ddl",
	"rbac",
	"kafka-topics",
}

// builtinPostKeys 依赖业务 Deployment/Service/Pod 的动作，只能排在业务 Helm 之后。
// default-license 放在最后：base.license 表由 auth 服务启动时自己建
// （init-databases.sh 只建空库、不含建表），等前面步骤把服务都拉起来、表确实存在后再写。
var builtinPostKeys = []string{
	"host-aliases",
	"expose-ports",
	"restart-deployments",
	"sync-menus",
	"default-license",
}

func builtinStep(key string) model.TemplateStep {
	return model.TemplateStep{Type: "builtin", Builtin: key, Name: builtinStepNames[key]}
}

// isolatedTemplateName 只有「PESS 隔离环境」会自动带上内置动作；
// 其它模板（PESS 独立 / 原版独立 / TBOS 独立）保持纯 Helm 步骤。
const isolatedTemplateName = "PESS 隔离环境"

func builtinPreSteps() []model.TemplateStep {
	out := make([]model.TemplateStep, 0, len(builtinPreKeys))
	for _, k := range builtinPreKeys {
		out = append(out, builtinStep(k))
	}
	return out
}

func builtinPostSteps() []model.TemplateStep {
	out := make([]model.TemplateStep, 0, len(builtinPostKeys))
	for _, k := range builtinPostKeys {
		out = append(out, builtinStep(k))
	}
	return out
}

// runBuiltinStep 执行一个内置动作。params 是模板步骤上配置的参数（如中间件的 db=mysql|tidb）。
// disableLonghornConversionWebhook 把 Longhorn 的 CRD conversion 策略置为 None。
// manager 启动时会等 conversion webhook 就绪，webhook 在 manager 自己里面时就会死锁：
// 自检失败 → fatal → 重启 → 自检失败。置 None 后 manager 直接启动，Longhorn 功能不受影响
// （代价是 CRD 版本之间的自动转换不生效，当前只有一个版本，无影响）。
func disableLonghornConversionWebhook(ctx context.Context, cs *cluster.ClientSet, log io.Writer) error {
	cli, err := apiextensionsclient.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return err
	}
	list, err := cli.ApiextensionsV1().CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	patched := 0
	for i := range list.Items {
		crd := &list.Items[i]
		if !strings.HasSuffix(crd.Name, ".longhorn.io") {
			continue
		}
		if crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy == apiextensionsv1.NoneConverter {
			continue
		}
		crd.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.NoneConverter}
		if _, err := cli.ApiextensionsV1().CustomResourceDefinitions().Update(ctx, crd, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("更新 CRD %s 失败: %w", crd.Name, err)
		}
		patched++
	}
	fmt.Fprintf(log, "[基线] 已关闭 Longhorn CRD conversion webhook（%d 个）\n", patched)
	return nil
}

// hasStorageClass 判断集群是否有指定 StorageClass。
func hasStorageClass(ctx context.Context, cs *cluster.ClientSet, name string) bool {
	_, err := cs.K8sClient.ClientSet.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
	return err == nil
}

// addonReady 判断 KubeBlocks 是否已有 addon（Cluster CR 引用的 componentDef 来自 addon）。
func addonReady(ctx context.Context, cs *cluster.ClientSet) bool {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return false
	}
	gvr := schema.GroupVersionResource{Group: "extensions.kubeblocks.io", Version: "v1alpha1", Resource: "addons"}
	l, err := dyn.Resource(gvr).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false
	}
	return len(l.Items) > 0
}

// installKubeBlocksChart 安装 KubeBlocks chart；onlyHooks=true 时只重放 chart 的 hook 资源
// （addon 定义在 hook 里，operator 装好但 addon 缺失时用它补齐）。
func installKubeBlocksChart(ctx context.Context, cs *cluster.ClientSet, log io.Writer, onlyHooks bool) error {
	if !onlyHooks {
		return installChart(ctx, cs, "kb-system", "kubeblocks", "middleware", "kubeblocks", "1.0.2", "", CentralRegistry, log)
	}
	manifest, err := renderChart(ctx, cs, "kb-system", "kubeblocks", "middleware", "kubeblocks", "1.0.2", "", CentralRegistry, log)
	if err != nil {
		return err
	}
	// addon 是 chart 里 templates/addons/*.yaml 的普通资源（不带 helm hook），
	// 这里按 kind: Addon 过滤后单独 apply，补齐缺失的 addon。
	var docs []string
	for _, doc := range strings.Split(stripNodePorts(manifest), "\n---\n") {
		if strings.Contains(doc, "kind: Addon\n") {
			docs = append(docs, doc)
		}
	}
	if len(docs) == 0 {
		return fmt.Errorf("chart 里没有找到 Addon 定义")
	}
	if err := applyManifests(ctx, cs, "kb-system", strings.Join(docs, "\n---\n")); err != nil {
		return fmt.Errorf("apply KubeBlocks addon 失败: %w", err)
	}
	logf(log, "  KubeBlocks addon 已补齐（%d 个）", len(docs))
	return nil
}

// mirrorApecloudImages 把 workload 里 docker.io/apecloud、apecloud/ 前缀的镜像改到中心仓。
func mirrorApecloudImages(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	rewrite := func(img string) (string, bool) {
		prefix := CentralRegistry + "/"
		switch {
		case strings.HasPrefix(img, "apecloud/"):
			return prefix + img, true
		case strings.HasPrefix(img, "docker.io/apecloud/"):
			return prefix + strings.TrimPrefix(img, "docker.io/"), true
		}
		return img, false
	}
	patchOf := func(name string, cs []corev1.Container) ([]byte, bool) {
		var items []string
		for i := range cs {
			if img, ok := rewrite(cs[i].Image); ok {
				items = append(items, fmt.Sprintf(`{"name":%q,"image":%q}`, cs[i].Name, img))
				logf(log, "  镜像改中心仓: %s:%s", name, img)
			}
		}
		if len(items) == 0 {
			return nil, false
		}
		return []byte(fmt.Sprintf(`{"spec":{"template":{"spec":{"containers":[%s]}}}}`, strings.Join(items, ","))), true
	}
	deps, err := cs.K8sClient.ClientSet.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err == nil {
		for i := range deps.Items {
			d := &deps.Items[i]
			if patch, ok := patchOf(d.Name, d.Spec.Template.Spec.Containers); ok {
				_, _ = cs.K8sClient.ClientSet.AppsV1().Deployments(ns).Patch(ctx, d.Name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
			}
		}
	}
	stss, err := cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns).List(ctx, metav1.ListOptions{})
	if err == nil {
		for i := range stss.Items {
			s := &stss.Items[i]
			if patch, ok := patchOf(s.Name, s.Spec.Template.Spec.Containers); ok {
				_, _ = cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns).Patch(ctx, s.Name, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
			}
		}
	}
	return nil
}

// ensureKubeBlocks 确保 KubeBlocks operator 已安装（仅 MySQL 方案需要；TiDB 方案不装）。
func ensureKubeBlocks(ctx context.Context, cs *cluster.ClientSet, log io.Writer) error {
	const gv = "apps.kubeblocks.io/v1"
	// 快照 CRD 幂等补铺：kubeblocks-dataprotection 控制器 watch VolumeSnapshot，
	// 缺这些 CRD 会一直 CrashLoopBackOff（老集群补课 + 新装都走这里）。
	if _, err := cs.K8sClient.ClientSet.Discovery().ServerResourcesForGroupVersion("snapshot.storage.k8s.io/v1"); err != nil {
		if err := applyManifests(ctx, cs, "", snapshotCRDs); err != nil {
			return fmt.Errorf("apply VolumeSnapshot CRD 失败: %w", err)
		}
	}
	if _, err := cs.K8sClient.ClientSet.Discovery().ServerResourcesForGroupVersion(gv); err == nil {
		// operator 已装，但 addon（componentDef）可能没落地：addon 定义在 chart 的 hook 里
		if addonReady(ctx, cs) {
			return nil
		}
		logf(log, "  KubeBlocks 已安装但缺少 addon，重新应用 chart 补齐…")
		return installKubeBlocksChart(ctx, cs, log, true)
	}
	logf(log, "  未检测到 KubeBlocks，先安装 operator（kb-system）…")
	if err := createNamespace(ctx, cs, "kb-system"); err != nil {
		return fmt.Errorf("创建 kb-system 命名空间失败: %w", err)
	}
	// 先铺 CRD（chart 不含 addons 等 CRD），否则 chart 的 addon 资源 apply 会失败
	logf(log, "  apply KubeBlocks CRD（%d KB）…", len(kubeblocksCRDs)/1024)
	if err := applyManifests(ctx, cs, "", kubeblocksCRDs); err != nil {
		return fmt.Errorf("apply KubeBlocks CRD 失败: %w", err)
	}
	time.Sleep(5 * time.Second)
	if err := installKubeBlocksChart(ctx, cs, log, false); err != nil {
		return fmt.Errorf("安装 KubeBlocks 失败: %w", err)
	}
	for i := 0; i < 60; i++ {
		if _, err := cs.K8sClient.ClientSet.Discovery().ServerResourcesForGroupVersion(gv); err == nil {
			logf(log, "  KubeBlocks CRD 已就绪")
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("KubeBlocks CRD 超时未就绪")
}

// kubeBlocksMySQLManifest 是 KubeBlocks 管理的 MySQL 集群定义（与 k8s-deploy 的
// assets/charts/kubeblocks+mysql+redis+kafka/mysql-ha-cluster.yaml 一致）：
// clusterDef=mysql、topology=semisync、3 副本、每副本一块 10Gi 本地盘。
func kubeBlocksMySQLManifest(ns string, req, lim mwRes) string {
	m := `
apiVersion: apps.kubeblocks.io/v1
kind: Cluster
metadata:
  name: mysql
  namespace: __NS__
spec:
  clusterDef: mysql
  topology: semisync
  terminationPolicy: Delete
  componentSpecs:
    - name: mysql
      serviceVersion: "5.7.44"
      replicas: 3
      resources:
        limits:
          cpu: "__LIMCPU__"
          memory: "__LIMMEM__"
        requests:
          cpu: "__REQCPU__"
          memory: "__REQMEM__"
      volumeClaimTemplates:
        - name: data
          spec:
            accessModes:
              - ReadWriteOnce
            storageClassName: local-mysql
            resources:
              requests:
                storage: 10Gi
`
	r := strings.NewReplacer(
		"__NS__", ns,
		"__REQCPU__", cpuString(req.cpu),
		"__REQMEM__", memString(req.mem),
		"__LIMCPU__", cpuString(lim.cpu),
		"__LIMMEM__", memString(lim.mem),
	)
	return r.Replace(m)
}

// waitKubeBlocksMySQL 等 KubeBlocks MySQL 的 3 个副本 Ready，超时不报错只提醒，
// 因为后面的建库步骤自己会重试。
func waitKubeBlocksMySQL(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	cli := cs.K8sClient.ClientSet.CoreV1()
	for i := 0; i < 96; i++ {
		// KubeBlocks 会在实例创建后再次重渲染 InstanceSet（把镜像改回 docker.io/apecloud），
		// 所以等待期间持续校正，一旦发现回退就改回中心仓并重建 Pod。
		// addon 的 ComponentVersion 是异步创建的，也持续补改（否则 operator 按 CV 还原镜像）。
		_, _, _ = mirrorKubeBlocksAddonImagesOnce(ctx, cs, log)
		mirrorKubeBlocksInstanceSets(ctx, cs, ns, log)
		ready := 0
		for _, name := range []string{"mysql-mysql-0", "mysql-mysql-1", "mysql-mysql-2"} {
			p, err := cli.Pods(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if p.Status.Phase == corev1.PodRunning {
				for _, c := range p.Status.ContainerStatuses {
					if c.Ready {
						ready++
						break
					}
				}
			}
		}
		if ready == 3 {
			logf(log, "  KubeBlocks MySQL 三副本已就绪")
			return
		}
		if i%10 == 0 {
			logf(log, "  等待 KubeBlocks MySQL 副本就绪（%d/3）…", ready)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	logf(log, "  [警告] KubeBlocks MySQL 8 分钟内未全部就绪，继续后续步骤")
}

// mirrorKubeBlocksAddonImages 把 KubeBlocks addon 自带镜像（docker.io/apecloud/*）改到中心仓。
// addon 的 ComponentVersion 里写死了 docker.io/apecloud/xxx，离线集群拉不动
// （实测 mysql 卡在 Init:ImagePullBackOff，报 registry-1.docker.io 解析失败）。
//
// ComponentVersion 由 KubeBlocks 的 addon controller 装完 addon chart 后异步创建：
// 刚装完 operator 时 list 为空，只改一次会漏掉；随后 operator 会按 CV 把 InstanceSet
// 的镜像还原回 docker.io/apecloud，Pod 永远初始化不完（干净集群首次下发实测踩过）。
// 所以这里等到 CV 出现并确认全部改完，最多等 90 秒。
func mirrorKubeBlocksAddonImages(ctx context.Context, cs *cluster.ClientSet, log io.Writer) error {
	deadline := time.Now().Add(90 * time.Second)
	for {
		total, remaining, err := mirrorKubeBlocksAddonImagesOnce(ctx, cs, log)
		if err != nil {
			return err
		}
		if total > 0 && remaining == 0 {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if total == 0 {
				logf(log, "  [警告] KubeBlocks addon 的 ComponentVersion 未出现，跳过镜像改写")
			} else {
				logf(log, "  [警告] 等待 KubeBlocks addon 镜像改写超时（仍有 %d 处未改到中心仓）", remaining)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
}

// mirrorKubeBlocksAddonImagesOnce 扫描一次 ComponentVersion，把 docker.io/apecloud/*
// 改到中心仓。返回 (total, changed)：total 是实际列到的 CV 数量（0 表示 addon 还没落地），
// changed 是仍未改到中心仓的引用数（0 表示都改完了）。
func mirrorKubeBlocksAddonImagesOnce(ctx context.Context, cs *cluster.ClientSet, log io.Writer) (int, int, error) {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return 0, 0, err
	}
	gvr := schema.GroupVersionResource{Group: "apps.kubeblocks.io", Version: "v1", Resource: "componentversions"}
	list, err := dyn.Resource(gvr).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, 0, err
	}
	rewrite := func(img string) (string, bool) {
		if strings.HasPrefix(img, "docker.io/apecloud/") {
			return CentralRegistry + "/apecloud/" + strings.TrimPrefix(img, "docker.io/apecloud/"), true
		}
		return img, false
	}
	remaining := 0
	for _, obj := range list.Items {
		releases, found, _ := unstructured.NestedSlice(obj.Object, "spec", "releases")
		if !found {
			continue
		}
		changed := false
		matched := 0
		for i, r := range releases {
			rel, ok := r.(map[string]interface{})
			if !ok {
				continue
			}
			images, ok := rel["images"].(map[string]interface{})
			if !ok {
				continue
			}
			for k, v := range images {
				s, ok := v.(string)
				if !ok {
					continue
				}
				if nv, ok := rewrite(s); ok {
					images[k] = nv
					changed = true
					matched++
				}
			}
			releases[i] = rel
		}
		if !changed {
			continue
		}
		_ = unstructured.SetNestedSlice(obj.Object, releases, "spec", "releases")
		if _, err := dyn.Resource(gvr).Update(ctx, &obj, metav1.UpdateOptions{}); err != nil {
			logf(log, "  [警告] 改写 ComponentVersion %s 镜像失败: %v", obj.GetName(), err)
			remaining += matched
		} else {
			logf(log, "  addon 镜像改中心仓: %s", obj.GetName())
		}
	}
	return len(list.Items), remaining, nil
}

// 底座下发（provision）只跑 kk，Longhorn 不在 kk addons 里；这里注册补装钩子，
// 让「基础底座（K8s + Longhorn）」这条路装完 K8s 就把 Longhorn 补上。
func init() {
	cluster.SetPostProvisionHook(func(ctx context.Context, clusterName string, cs *cluster.ClientSet, log io.Writer) error {
		fmt.Fprintf(log, "[clusterone] 底座补装 Longhorn（%s）\n", clusterName)
		return applyLonghorn(ctx, cs, log)
	})
}

// applyLonghorn 下发 Longhorn 清单（幂等）：底座模板与独立 Longhorn 模板共用。
func applyLonghorn(ctx context.Context, cs *cluster.ClientSet, log io.Writer) error {
	// Longhorn 无官方 helm chart，直接 apply 内置清单（幂等）。
	// 清单里镜像是 registry.cnit.local/longhornio/*，这里改指向中心仓 Harbor。
	mfs := strings.ReplaceAll(longhornManifest, "registry.cnit.local/longhornio/", CentralRegistry+"/longhornio/")
	fmt.Fprintf(log, "[基线] 下发 Longhorn 清单（%d KB）\n", len(mfs)/1024)
	if err := applyManifests(ctx, cs, "longhorn-system", mfs); err != nil {
		return fmt.Errorf("Longhorn 清单下发失败: %w", err)
	}
	fmt.Fprintln(log, "[基线] Longhorn 清单已应用")
	// manager 启动时会自检 conversion webhook，webhook 未就绪就 fatal 形成死循环；
	// 把 Longhorn CRD 的 conversion 策略置 None 来跳过自检（版本内升级不做自动转换）。
	if err := disableLonghornConversionWebhook(ctx, cs, log); err != nil {
		logf(log, "  [警告] 关闭 Longhorn conversion webhook 失败: %v", err)
	}
	return nil
}

// mysqlNamespace 找 MySQL 实际所在的命名空间：
// 隔离环境里中间件在同一 ns；共享中间件模式下业务在 pess/tbos、数据库在 middleware。
// 找不到时退回传入的 ns，让后续报错信息保持直观。
func mysqlNamespace(ctx context.Context, cs *cluster.ClientSet, ns string) string {
	cli := cs.K8sClient.ClientSet
	// MySQL 是 mysql-mysql-0；TiDB 场景是 tidb-tidb-0，两种都要认，
	// 否则共享中间件模式下会误判成「本命名空间没有数据库」。
	hasDB := func(n string) bool {
		if _, err := cli.CoreV1().Pods(n).Get(ctx, "mysql-mysql-0", metav1.GetOptions{}); err == nil {
			return true
		}
		if _, err := cli.CoreV1().Pods(n).Get(ctx, "tidb-tidb-0", metav1.GetOptions{}); err == nil {
			return true
		}
		return false
	}
	if hasDB(ns) {
		return ns
	}
	if ns != "middleware" && hasDB("middleware") {
		return "middleware"
	}
	return ns
}

func runBuiltinStep(ctx context.Context, cs *cluster.ClientSet, ns, key string, params map[string]string, log io.Writer) error {
	switch key {
	case "base":
		// K8s 由「下发集群」（provision / kk）安装；Longhorn 不在 kk 的 addons 里，
		// 这里按模板名（K8s + Longhorn）把 Longhorn 清单补上，底座下发完就是完整底座。
		fmt.Fprintf(log, "[基线] K8s 已由下发集群（provision）安装，这里补 Longhorn\n")
		return applyLonghorn(ctx, cs, log)
	case "longhorn":
		return applyLonghorn(ctx, cs, log)
	case "middleware":
		db := strings.ToLower(strings.TrimSpace(params["db"]))
		if db == "" {
			db = "tidb"
		}
		return applyMiddleware(ctx, cs, ns, db, log)
	case "middleware-mysql", "middleware-kafka", "middleware-redis", "middleware-elasticsearch", "middleware-tdengine":
		comp, ok := middlewareComponentByKey(key)
		if !ok {
			return fmt.Errorf("未知的中间件组件: %s", key)
		}
		// 数据库：db=mysql 走 KubeBlocks；默认（含未指定）走 TiDB Operator。
		if key == "middleware-mysql" {
			db := strings.ToLower(strings.TrimSpace(params["db"]))
			if db != "mysql" {
				logf(log, "  数据库类型: TiDB（不依赖 KubeBlocks）")
				return installTiDB(ctx, cs, ns, log)
			}
			logf(log, "  数据库类型: MySQL（KubeBlocks 主从三节点，带本地 PV）")
			if err := ensureKubeBlocks(ctx, cs, log); err != nil {
				return fmt.Errorf("安装 KubeBlocks 失败: %w", err)
			}
			// addon 的 ComponentVersion 里写死 docker.io/apecloud/*，离线集群拉不动，先改中心仓
			if err := mirrorKubeBlocksAddonImages(ctx, cs, log); err != nil {
				logf(log, "  [警告] 改写 KubeBlocks addon 镜像失败: %v", err)
			}
			// 三个副本各落一块本地盘（每节点 10Gi，存储类 local-mysql）
			if err := ensureLocalPVs(ctx, cs, ns, "mysql", "10Gi", 1, log); err != nil {
				return fmt.Errorf("创建 mysql 本地 PV 失败: %w", err)
			}
			// 复用旧目录时：上一次没初始化完残留的 scaffolding（log/binlog/temp 但没 mysql 系统库）
			// 会让 mysqld 报 "--initialize specified but the data directory has files in it" 起不来，
			// 重新下发前把这种半成品目录清空（真正有数据的目录会带 mysql 子目录，不动）
			cleanPartialMySQLDataDirs(ctx, cs, log)
			// 资源按节点容量规划（与 chart 组件同一套 rsplan 逻辑）
			mysqlReq := mwRes{cpu: 1000, mem: 2048}
			mysqlLim := mwRes{cpu: 2000, mem: 4096}
			if plan := planMiddlewareResources(ctx, cs); plan != nil {
				if r, ok := plan.bySpec[mwKey("mysql", "")]; ok {
					mysqlReq = r
				}
				if l, ok := plan.lim[mwKey("mysql", "")]; ok {
					mysqlLim = l
				}
				logf(log, "  资源规划：scale=%.2f（mysql requests %s/%s，limits %s/%s）",
					plan.scale, cpuString(mysqlReq.cpu), memString(mysqlReq.mem), cpuString(mysqlLim.cpu), memString(mysqlLim.mem))
			}
			if err := applyManifests(ctx, cs, ns, kubeBlocksMySQLManifest(ns, mysqlReq, mysqlLim)); err != nil {
				return fmt.Errorf("下发 KubeBlocks MySQL 集群失败: %w", err)
			}
			// KubeBlocks 渲染实例时用的是内置 docker.io/apecloud 镜像，先持续校正成中心仓
			mirrorKubeBlocksInstanceSetsFor(ctx, cs, ns, 90*time.Second, log)
			// 等三个副本起来（最多 8 分钟），后面的建库/业务步骤要连它
			waitKubeBlocksMySQL(ctx, cs, ns, log)
			// 业务侧统一用 mysql.middleware:3306，KubeBlocks 的 Service 叫 mysql-mysql，补一个别名
			if err := ensureMySQLExternalNameAlias(ctx, cs, ns); err != nil {
				logf(log, "  [警告] 创建 mysql 别名 Service 失败: %v", err)
			}
			// 参数对齐（deploy 的 apply_mysql_config）：改实例 ConfigMap + 滚动重启
			applyMySQLPresets(ctx, cs, ns, log)
			return nil
		} else if key == "middleware-kafka" {
			// Kafka 走 helm chart（与 k8s-deploy 的 assets/charts/kafka 一致，combined 拓扑）。
			logf(log, "  Kafka 使用 chart 方式下发（deploy 同款 values，combined 拓扑）")
			if err := ensureLocalStorageClass(ctx, cs); err != nil {
				return fmt.Errorf("创建 local-storage 存储类失败: %w", err)
			}
			// combined 模式：3 个 controller 同时充当 broker，每节点 1 块 12Gi 本地盘
			if err := ensureLocalPVs(ctx, cs, ns, "kafka", "12Gi", 1, log); err != nil {
				return fmt.Errorf("创建 kafka 本地 PV 失败: %w", err)
			}
			if err := installChart(ctx, cs, ns, "kafka", "middleware", "kafka", chartVersionOrDefault("middleware/kafka", "kafka", "0.1.1"), "", CentralRegistry+"/apecloud/kafka", log); err != nil {
				return fmt.Errorf("下发 kafka chart 失败: %w", err)
			}
			if err := ensureKafkaWritable(ctx, cs, ns, log); err != nil {
				logf(log, "  [警告] 修正 kafka 数据目录权限失败: %v", err)
			}
			return mirrorApecloudImages(ctx, cs, ns, log)
		}
		mfs := selectDocs(middlewareManifests(ns), comp.Objects)
		if isIsolatedEnv(ctx) {
			// 隔离环境单副本（组件步骤也会被单独点/被模板重复下发，这里再压一次）
			mfs = singleReplicaManifests(mfs)
		}
		// Elasticsearch 用本地盘（每节点一块 10Gi），三副本各落一棵节点，
		// 不再依赖 Longhorn 的副本调度（三节点小盘 + 多卷时容易调度失败）。
		if key == "middleware-elasticsearch" {
			if err := ensureLocalStorageClass(ctx, cs); err != nil {
				return fmt.Errorf("创建 local-storage 存储类失败: %w", err)
			}
			if err := ensureLocalPVs(ctx, cs, ns, "elasticsearch", "10Gi", 1, log); err != nil {
				return fmt.Errorf("创建 elasticsearch 本地 PV 失败: %w", err)
			}
		}
		if key == "middleware-redis" {
			// redis 的 PVC 写了 storageClassName: local-storage，先把每节点的静态 PV 建出来
			if err := ensureLocalStorageClass(ctx, cs); err != nil {
				return fmt.Errorf("创建 local-storage 存储类失败: %w", err)
			}
			if err := ensureLocalPVs(ctx, cs, ns, "redis", "5Gi", 1, log); err != nil {
				return fmt.Errorf("创建 redis 本地 PV 失败: %w", err)
			}
		}
		if key == "middleware-tdengine" {
			// TDengine 的 data/log 两套 PVC 都用 local-tdengine 存储类；
			// PV 按现网布局 /data/tdengine/tdengine-<i>/{data,log} 预建，否则 PVC 永远 Pending。
			if err := ensureLocalPVsWithSC(ctx, cs, ns, "tdengine-data", "tdengine", "10Gi", 1, log); err != nil {
				return fmt.Errorf("创建 tdengine-data 本地 PV 失败: %w", err)
			}
			if err := ensureLocalPVsWithSC(ctx, cs, ns, "tdengine-log", "tdengine", "5Gi", 1, log); err != nil {
				return fmt.Errorf("创建 tdengine-log 本地 PV 失败: %w", err)
			}
		}
		mfs = replaceImageTag(mfs, comp.ImageRepos, params["version"])
		// 清单里写死 storageClassName: longhorn-1，集群没有 Longhorn 时去掉，
		// 让它落到集群默认 StorageClass（没有默认 SC 时 k8s 会明确报错，比 Pending 好排查）
		if !hasStorageClass(ctx, cs, "longhorn-1") {
			mfs = strings.ReplaceAll(mfs, "        storageClassName: longhorn-1\n", "")
			mfs = strings.ReplaceAll(mfs, "storageClassName: longhorn-1", "")
			logf(log, "  未检测到 StorageClass longhorn-1，改用集群默认存储类")
		}
		return applyManifests(ctx, cs, ns, mfs)
	case "mysql-root-password":
		return initMySQL(ctx, cs, mysqlNamespace(ctx, cs, ns), log)
	case "init-databases":
		return initDatabases(ctx, cs, mysqlNamespace(ctx, cs, ns), log)
	case "tbos-ddl":
		return applyTbosDDL(ctx, cs, mysqlNamespace(ctx, cs, ns), log)
	case "default-license":
		return writeDefaultLicense(ctx, cs, mysqlNamespace(ctx, cs, ns), log)
	case "rbac":
		return applyManifests(ctx, cs, ns, rbacManifests(ns))
	case "host-aliases":
		return injectHostAliases(ctx, cs, ns, log)
	case "kafka-topics":
		createKafkaTopics(ctx, cs, ns, log)
		return nil
	case "expose-ports":
		exposeServices(ctx, cs, ns, "", log)
		return nil
	case "restart-deployments":
		restartDeployments(ctx, cs, ns, log)
		return nil
	case "sync-menus":
		syncMenus(ctx, cs, ns, log)
		return nil
	default:
		return fmt.Errorf("未知的内置动作: %s", key)
	}
}

// ensureBuiltinSteps 只在「PESS 隔离环境」还没有内置步骤时补齐一次：
// 前置放最前、后置放最后。补齐之后不再干预顺序，用户可以随意拖动/删除（模板不做前置后置限制）。
func ensureBuiltinSteps() {
	var list []model.EnvironmentTemplate
	if err := model.DB.Find(&list).Error; err != nil {
		return
	}
	for _, t := range list {
		if t.Name != isolatedTemplateName {
			continue
		}
		var steps []model.TemplateStep
		if err := json.Unmarshal([]byte(t.Steps), &steps); err != nil {
			continue
		}
		hasBuiltin := false
		for _, s := range steps {
			if s.Type == "builtin" {
				hasBuiltin = true
				break
			}
		}
		if !hasBuiltin {
			next := append(append(builtinPreSteps(), steps...), builtinPostSteps()...)
			steps = next
		}
		// Redis：隔离环境用单实例清单步骤（Deployment + Service redis，不带哨兵）；
		// 老的 helm redis 步骤（bitnami 1主2从）会被替换成这个 builtin 步骤。
		hasRedis := false
		insertAt := -1
		for i, s := range steps {
			if s.Builtin == "middleware-redis" {
				hasRedis = true
			}
			if s.Type == "builtin" && s.Builtin == "middleware" {
				insertAt = i + 1
			}
		}
		if !hasRedis {
			redisStep := model.TemplateStep{Type: "builtin", Builtin: "middleware-redis", Name: builtinStepNames["middleware-redis"]}
			// 去掉已存在的 helm redis 步骤，避免两套 Redis 并存
			filtered := make([]model.TemplateStep, 0, len(steps))
			for _, s := range steps {
				if s.Type == "helm" && s.Chart == "redis" {
					continue
				}
				filtered = append(filtered, s)
			}
			steps = filtered
			if insertAt < 0 || insertAt > len(steps) {
				steps = append(steps, redisStep)
			} else {
				steps = append(steps[:insertAt], append([]model.TemplateStep{redisStep}, steps[insertAt:]...)...)
			}
		}
		// 内置步骤的显示名跟随代码更新（如 Redis 从哨兵改单实例）
		for i, s := range steps {
			if s.Type == "builtin" && s.Builtin != "" {
				if want := builtinStepNames[s.Builtin]; want != "" && want != s.Name {
					steps[i].Name = want
				}
			}
		}
		b, err := json.Marshal(steps)
		if err != nil {
			continue
		}
		if string(b) == t.Steps {
			continue
		}
		model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", t.ID).Update("steps", string(b))
	}
}
