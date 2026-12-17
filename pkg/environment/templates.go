package environment

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/baseline"
	"github.com/zxh326/kite/pkg/cluster"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/yaml"
)

// 新环境默认写入的 general license（PESS 未激活时 UI 会提示未授权）。
// 可用环境变量 CLUSTERONE_DEFAULT_LICENSE 覆盖。
//
//go:embed default-license.txt
var defaultLicenseBlob string

// chartSpec 描述一个待下发 chart：release 名 + 中心仓项目 + chart 名。
type chartSpec struct {
	release   string
	project   string
	chart     string
	imageRepo string // 为空则用模板默认值（已重写到中心仓）
}

// pessCharts 按依赖顺序下发 PESS 服务（与 deploy-ordered.sh 一致）。
var pessCharts = []chartSpec{
	{release: "auth", project: "pess", chart: "auth"},
	{release: "gateway", project: "pess", chart: "gateway"},
	{release: "alarm", project: "pess", chart: "alarm"},
	{release: "complex-alarm", project: "pess", chart: "complex-alarm"},
	{release: "asset", project: "pess", chart: "asset"},
	{release: "door-ctrl", project: "pess", chart: "door-ctrl"},
	{release: "data-collection", project: "pess", chart: "data-collection"},
	{release: "data-controller", project: "pess", chart: "data-controller"},
	{release: "duty-manager", project: "pess", chart: "duty-manager"},
	{release: "ops-manager", project: "pess", chart: "ops-manager"},
	{release: "work-order", project: "pess", chart: "work-order"},
	{release: "report", project: "pess", chart: "report"},
	{release: "mediamtx", project: "pess", chart: "mediamtx"},
	{release: "headless-browser", project: "pess", chart: "headless-browser"},
	{release: "text2vec", project: "pess", chart: "text2vec"},
	{release: "wiki", project: "pess", chart: "wiki"},
	{release: "tbos-adapter", project: "pess", chart: "tbos-adapter"},
	{release: "snmp-server", project: "pess", chart: "snmp-server"},
	{release: "personal-hub", project: "pess", chart: "personal-hub"},
	{release: "sub-system", project: "pess", chart: "sub-system"},
	{release: "notify", project: "pess", chart: "notify"},
	{release: "administration", project: "pess", chart: "administration"},
	{release: "web-client", project: "pess", chart: "web-client"},
}

// tbosCharts TBOS 服务（9 个）。
var tbosCharts = []chartSpec{
	{release: "agent", project: "tbos", chart: "agent"},
	{release: "cgi", project: "tbos", chart: "cgi"},
	{release: "cmdb", project: "tbos", chart: "cmdb"},
	{release: "collector", project: "tbos", chart: "collector"},
	{release: "data-cache", project: "tbos", chart: "data-cache"},
	{release: "data-compute", project: "tbos", chart: "data-compute"},
	{release: "data-query", project: "tbos", chart: "data-query"},
	{release: "scheduler", project: "tbos", chart: "scheduler"},
	{release: "web", project: "tbos", chart: "web"},
}

// middlewareManifests 返回中间件 YAML（镜像全部指向中心仓）：
// MySQL（普通 StatefulSet：mysql-mysql:3306）、ES（StatefulSet 3 副本 + 本地盘）、
// Redis（master + replica）、TDengine（StatefulSet）。
// db=tidb 时 MySQL 清单会被去掉、改由 TiDB Operator 下发；Kafka 走 helm chart，不在清单里。
func middlewareManifests(ns string) string {
	return rewriteManifest(strings.ReplaceAll(middlewareTpl, "__NS__", ns), ns)
}

// singleReplicaManifests 把中间件清单压成单副本（隔离环境用）：
// ES 3→1 且 discovery 改 single-node，TDengine 3→1，redis replica 2→1。
// 共享 middleware 仍用原清单（多副本）。
func singleReplicaManifests(m string) string {
	m = strings.ReplaceAll(m, "replicas: 3", "replicas: 1")
	m = strings.ReplaceAll(m, "replicas: 2", "replicas: 1")
	// ES 的 discovery.type 是 `- {name: discovery.type, value: multi-node}` 这种内联写法
	m = strings.ReplaceAll(m, "{name: discovery.type, value: multi-node}", "{name: discovery.type, value: single-node}")
	// 单副本环境只有 2 个哨兵（master + replica 各一个 sidecar），quorum 2 在挂一个时无法
	// 完成 failover，降到 1。
	m = strings.ReplaceAll(m, "{name: REDIS_SENTINEL_QUORUM, value: \"2\"}", "{name: REDIS_SENTINEL_QUORUM, value: \"1\"}")
	// single-node 下不需要引导三个 master，留着会让 ES 一直等不存在的节点
	return dropLinesContaining(m, "discovery.seed_hosts", "cluster.initial_master_nodes")
}

// dropLinesContaining 删掉包含任一关键字的整行（用于按形态精简 YAML）。
func dropLinesContaining(m string, needles ...string) string {
	lines := strings.Split(m, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		skip := false
		for _, n := range needles {
			if strings.Contains(l, n) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// stripDoc 从多文档 YAML 里去掉匹配 kind + name 的那一段（用于按数据库类型取舍 mysql Cluster）。
func stripDoc(manifest, kind, name string) string {
	out := make([]string, 0)
	for _, d := range splitDocs(manifest) {
		if docMatch(d, kind, name) {
			continue
		}
		out = append(out, d)
	}
	return strings.Join(out, "\n---")
}

// stripMySQLDocs 去掉 MySQL 的清单（StatefulSet + 两个 Service），用于 db=tidb 时避免两套库并存。
func stripMySQLDocs(manifest string) string {
	for _, ref := range [][2]string{
		{"StatefulSet", "mysql-mysql"},
		{"Service", "mysql-mysql"},
		{"Service", "mysql-mysql-headless"},
	} {
		manifest = stripDoc(manifest, ref[0], ref[1])
	}
	return manifest
}

// selectDocs 只保留 kind + name 命中的文档（中间件按组件拆成独立步骤用）。
func selectDocs(manifest string, refs [][2]string) string {
	out := make([]string, 0)
	for _, d := range splitDocs(manifest) {
		for _, r := range refs {
			if docMatch(d, r[0], r[1]) {
				out = append(out, d)
				break
			}
		}
	}
	return strings.Join(out, "\n---")
}

func splitDocs(manifest string) []string {
	docs := strings.Split(manifest, "\n---")
	out := make([]string, 0, len(docs))
	for _, d := range docs {
		if strings.TrimSpace(d) != "" {
			out = append(out, d)
		}
	}
	return out
}

var (
	kindRe = regexp.MustCompile(`(?m)^kind:\s*([A-Za-z0-9._-]+)\s*$`)
	// metadata 可能写成 `metadata: {name: redis, namespace: x}` 的内联形式，
	// 所以 name 既可以出现在行首，也可以紧跟 `{` 或 `,`。
	nameRe = regexp.MustCompile(`(?m)(?:^\s*|[{,]\s*)name:\s*([A-Za-z0-9._-]+)`)
)

// docMatch 精确比较 kind 与 metadata.name（不能用子串，否则 redis 会命中 redis-sentinel）。
func docMatch(doc, kind, name string) bool {
	if m := kindRe.FindStringSubmatch(doc); len(m) != 2 || m[1] != kind {
		return false
	}
	if m := nameRe.FindStringSubmatch(doc); len(m) == 2 {
		return m[1] == name
	}
	return false
}

// middlewareComponent 中间件的一个可独立步骤：名称 + 由哪些对象组成。
type middlewareComponent struct {
	Key     string
	Label   string
	Objects [][2]string
	// ImageRepos 是组件用到的镜像仓库（相对 Harbor 的 project/name），
	// 用于按步骤 params.version 升级镜像 tag。
	ImageRepos []string
}

// 中间件组件拆分：每个组件的对象与原先合并下发时完全一致，只是变成可单独增删/排序的步骤。
var middlewareComponents = []middlewareComponent{
	{"middleware-mysql", "数据库（MySQL/TiDB）", [][2]string{
		{"StatefulSet", "mysql-mysql"}, {"Service", "mysql-mysql"}, {"Service", "mysql-mysql-headless"},
	}, []string{"apecloud/mysql"}},
	{"middleware-kafka", "Kafka（chart，combined）", nil, nil},
	// Redis 主从：1 master + replica，哨兵作为 redis Pod 的 sidecar（与 173.2 一致，
	// 不再单独起 sentinel 工作负载）；别名 Service 供业务按固定域名访问哨兵。
	{"middleware-redis", "Redis 主从（哨兵 sidecar）", [][2]string{
		{"StatefulSet", "redis-master"}, {"StatefulSet", "redis-replica"},
		{"Service", "redis"}, {"Service", "redis-master"}, {"Service", "redis-master-headless"},
		{"Service", "redis-replica-headless"}, {"Service", "redis-replicas"},
		{"Service", "redis-redis-sentinel-redis-sentinel"},
	}, []string{"bitnamilegacy/redis", "bitnamilegacy/redis-sentinel"}},
	{"middleware-elasticsearch", "Elasticsearch", [][2]string{
		{"Service", "elasticsearch"}, {"StatefulSet", "elasticsearch"},
	}, []string{"middleware/elasticsearch-ik"}},
	{"middleware-tdengine", "TDengine", [][2]string{
		{"Service", "tdengine"}, {"Service", "tdengine-rest"}, {"StatefulSet", "tdengine"},
	}, []string{"middleware/tdengine"}},
}

// replaceImageTag 把 manifest 里指定镜像仓库的 tag 换成新版本（中间件组件升级用）。
func replaceImageTag(manifest string, repos []string, tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" || len(repos) == 0 {
		return manifest
	}
	for _, repo := range repos {
		re := regexp.MustCompile(`(image:\s*[^\s]*/` + regexp.QuoteMeta(repo) + `:)[^\s]+`)
		manifest = re.ReplaceAllString(manifest, "${1}"+tag)
	}
	return manifest
}

// middlewareComponentByKey 按 key 找组件定义。
func middlewareComponentByKey(key string) (middlewareComponent, bool) {
	for _, c := range middlewareComponents {
		if c.Key == key {
			return c, true
		}
	}
	return middlewareComponent{}, false
}

// applyMiddleware 下发中间件。db=tidb 走 TiDB Operator；其余下发普通 MySQL StatefulSet
// （不再依赖 KubeBlocks，单隔离环境不需要 operator + addon + 一堆旁路镜像）。
// 合并步骤（builtin=middleware）要等价于各组件单独下发：ES 的本地盘 PV、Kafka 的 chart 都得在这里补齐，
// 否则 ES 只剩 node1 那块老 PV 能绑（es-1/es-2 Pending）、Kafka 根本不存在。
func applyMiddleware(ctx context.Context, cs *cluster.ClientSet, ns, db string, log io.Writer) error {
	manifests := middlewareManifests(ns)
	if db == "tidb" {
		manifests = stripMySQLDocs(manifests)
		logf(log, "  数据库类型: TiDB（不依赖 KubeBlocks）")
	} else {
		logf(log, "  数据库类型: MySQL（StatefulSet，不依赖 KubeBlocks）")
	}
	// 隔离环境只有一套：ES/TDengine/redis 副本都压到 1，ES 用 single-node（否则 1 副本等不到
	// 另外两个 master 起不来），Kafka 也在渲染时按单 broker 处理。
	ctx = withIsolatedEnv(ctx)
	manifests = singleReplicaManifests(manifests)
	// ES 用静态本地盘：每节点一块 10Gi，三副本各落一棵节点
	if err := ensureLocalStorageClass(ctx, cs); err != nil {
		logf(log, "  [警告] 创建 local-storage 存储类失败: %v", err)
	}
	if err := ensureLocalPVs(ctx, cs, ns, "elasticsearch", "10Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 elasticsearch 本地 PV 失败: %v", err)
	}
	// redis 的 PVC 显式用 local-storage：集群装过 Longhorn 后默认 SC 是 longhorn，
	// 不写死就会走动态卷，隔离环境还要等 CSI 就绪
	if err := ensureLocalPVs(ctx, cs, ns, "redis", "5Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 redis 本地 PV 失败: %v", err)
	}
	if db != "tidb" {
		// MySQL 的 PVC 是 local-mysql（每节点 10Gi），同样先建 PV
		if err := ensureLocalPVs(ctx, cs, ns, "mysql", "10Gi", 1, log); err != nil {
			logf(log, "  [警告] 创建 mysql 本地 PV 失败: %v", err)
		}
	}
	// TDengine 的 data/log 两套 PVC 共用 local-tdengine 存储类
	if err := ensureLocalPVsWithSC(ctx, cs, ns, "tdengine-data", "tdengine", "10Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 tdengine-data 本地 PV 失败: %v", err)
	}
	if err := ensureLocalPVsWithSC(ctx, cs, ns, "tdengine-log", "tdengine", "5Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 tdengine-log 本地 PV 失败: %v", err)
	}
	if err := applyManifests(ctx, cs, ns, manifests); err != nil {
		return err
	}
	if db == "tidb" {
		return installTiDB(ctx, cs, ns, log)
	}
	// Kafka 走 chart（与 middleware-kafka 步骤一致）
	if err := ensureLocalPVs(ctx, cs, ns, "kafka", "12Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 kafka 本地 PV 失败: %v", err)
	}
	if err := installChart(ctx, cs, ns, "kafka", "middleware", "kafka", chartVersionOrDefault("middleware/kafka", "kafka", "0.1.1"), "", CentralRegistry+"/apecloud/kafka", log); err != nil {
		return fmt.Errorf("下发 kafka chart 失败: %w", err)
	}
	if err := ensureKafkaWritable(ctx, cs, ns, log); err != nil {
		logf(log, "  [警告] 修正 kafka 数据目录权限失败: %v", err)
	}
	return mirrorApecloudImages(ctx, cs, ns, log)
}

// ensureKafkaWritable 给 chart 下发的 Kafka StatefulSet 补一个 root initContainer：
// 本地盘 PV（hostPath）由 kubelet 以 root 创建，bitnami 镜像以 uid 1001 运行，
// 入口脚本 mkdir /bitnami/kafka/config 会直接 Permission denied，必须先把挂载点 chown 过去。
// fsGroup 对 hostPath 卷不生效，所以只能靠 initContainer。
// mirrorKubeBlocksInstanceSetsFor 在指定时长内反复校正 InstanceSet 镜像：
// KubeBlocks 渲染实例时用的是 addon 内置的 docker.io/apecloud/*，离线集群拉不动；
// 而且 operator 可能在我们 patch 之后再重渲染一次，所以这里持续盯一段时间。
func mirrorKubeBlocksInstanceSetsFor(ctx context.Context, cs *cluster.ClientSet, ns string, dur time.Duration, log io.Writer) {
	deadline := time.Now().Add(dur)
	for {
		_, _, _ = mirrorKubeBlocksAddonImagesOnce(ctx, cs, log)
		mirrorKubeBlocksInstanceSets(ctx, cs, ns, log)
		if time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}

// mirrorKubeBlocksInstanceSets 把 KubeBlocks v1 的 InstanceSet 里 docker.io/apecloud 镜像改到中心仓。
// v1.0 用 InstanceSet（自定义资源）而不是 StatefulSet 承载实例，mirrorApecloudImages 覆盖不到，
// 离线集群会卡在 ImagePullBackOff（config-manager 用的是 accountProvision 镜像）。
func mirrorKubeBlocksInstanceSets(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return
	}
	gvr := schema.GroupVersionResource{Group: "workloads.kubeblocks.io", Version: "v1", Resource: "instancesets"}
	list, err := dyn.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	core := cs.K8sClient.ClientSet.CoreV1()
	for _, obj := range list.Items {
		changed := false
		for _, key := range []string{"containers", "initContainers"} {
			cs, found, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", key)
			if !found {
				continue
			}
			for i, c := range cs {
				cm, ok := c.(map[string]interface{})
				if !ok {
					continue
				}
				img, _ := cm["image"].(string)
				var nv string
				if strings.HasPrefix(img, "docker.io/apecloud/") {
					nv = CentralRegistry + "/apecloud/" + strings.TrimPrefix(img, "docker.io/apecloud/")
				} else if strings.HasPrefix(img, "apecloud/") {
					nv = CentralRegistry + "/" + img
				}
				if nv != "" {
					cm["image"] = nv
					cs[i] = cm
					changed = true
					logf(log, "  KubeBlocks 镜像改中心仓: %s -> %s", img, nv)
				}
			}
			_ = unstructured.SetNestedSlice(obj.Object, cs, "spec", "template", "spec", key)
		}
		if !changed {
			continue
		}
		if _, err := dyn.Resource(gvr).Namespace(ns).Update(ctx, &obj, metav1.UpdateOptions{}); err != nil {
			logf(log, "  [警告] 更新 InstanceSet %s 失败: %v", obj.GetName(), err)
			continue
		}
		// 模板已改，但已建的 Pod 仍用旧镜像（docker.io/apecloud）时删掉让它按新模板重建；
		// 已经用上中心仓镜像的 Pod 不要动，否则会把正在初始化的副本反复打断。
		for i := 0; i < 3; i++ {
			podName := fmt.Sprintf("%s-%d", obj.GetName(), i)
			p, err := core.Pods(ns).Get(ctx, podName, metav1.GetOptions{})
			if err != nil || !podLegacyApecloudImages(p) {
				continue
			}
			_ = core.Pods(ns).Delete(ctx, podName, metav1.DeleteOptions{})
		}
	}
}

// podLegacyApecloudImages 判断 Pod 是否还在用 KubeBlocks addon 的默认镜像（docker.io/apecloud/*）。
func podLegacyApecloudImages(p *corev1.Pod) bool {
	legacy := func(img string) bool {
		return strings.HasPrefix(img, "docker.io/apecloud/") || strings.HasPrefix(img, "apecloud/")
	}
	for _, c := range p.Spec.Containers {
		if legacy(c.Image) {
			return true
		}
	}
	for _, c := range p.Spec.InitContainers {
		if legacy(c.Image) {
			return true
		}
	}
	return false
}

func ensureKafkaWritable(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error { // controller / broker 两套 StatefulSet 都要补（分离拓扑下 broker 也有自己的数据盘）
	for _, stsName := range []string{"kafka-kafka-controller", "kafka-kafka-broker"} {
		if err := ensureKafkaStsWritable(ctx, cs, ns, stsName, log); err != nil {
			return err
		}
		if err := ensureKafkaStsClusterID(ctx, cs, ns, stsName, kafkaClusterID(ns), log); err != nil {
			return err
		}
	}
	return nil
}

// ensureKafkaStsClusterID 给 kafka 容器补 KAFKA_KRAFT_CLUSTER_ID：
// controller 和 broker 是两套 StatefulSet，chart 渲染不出来时两边各自随机 format，
// broker 启动就报 INCONSISTENT_CLUSTER_ID；这里统一成按命名空间算出的固定值。
func ensureKafkaStsClusterID(ctx context.Context, cs *cluster.ClientSet, ns, stsName, clusterID string, log io.Writer) error {
	if clusterID == "" {
		return nil
	}
	api := cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns)
	sts, err := api.Get(ctx, stsName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	changed := false
	for i := range sts.Spec.Template.Spec.Containers {
		c := &sts.Spec.Template.Spec.Containers[i]
		if c.Name != "kafka" {
			continue
		}
		found := false
		for j := range c.Env {
			if c.Env[j].Name == "KAFKA_KRAFT_CLUSTER_ID" {
				if c.Env[j].Value != clusterID || c.Env[j].ValueFrom != nil {
					c.Env[j].Value = clusterID
					// chart 原来用 valueFrom 引用 Secret，直接改 Value 必须把 valueFrom 清掉，
					// 否则 k8s 拒绝创建 Pod：may not be specified when `value` is not empty
					c.Env[j].ValueFrom = nil
					changed = true
				}
				found = true
				break
			}
		}
		if !found {
			c.Env = append(c.Env, corev1.EnvVar{Name: "KAFKA_KRAFT_CLUSTER_ID", Value: clusterID})
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if _, err := api.Update(ctx, sts, metav1.UpdateOptions{}); err != nil {
		return err
	}
	logf(log, "  %s 设置 KAFKA_KRAFT_CLUSTER_ID=%s", stsName, clusterID)
	return nil
}

func ensureKafkaStsWritable(ctx context.Context, cs *cluster.ClientSet, ns, stsName string, log io.Writer) error {
	api := cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns)
	// chart 刚 apply 完时 StatefulSet 还在被 controller 改（加 status/默认值），
	// 直接 Update 会撞 "the object has been modified"，这里重取重试。
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		sts, err := api.Get(ctx, stsName, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		found := false
		for _, c := range sts.Spec.Template.Spec.InitContainers {
			if c.Name == "fix-data-dir" {
				found = true
				break
			}
		}
		if found {
			return nil
		}
		root := int64(0)
		fix := corev1.Container{
			Name:            "fix-data-dir",
			Image:           CentralRegistry + "/kubesphereio/busybox:latest",
			Command:         []string{"sh", "-c", "chown -R 1001:1001 /bitnami/kafka"},
			SecurityContext: &corev1.SecurityContext{RunAsUser: &root},
			VolumeMounts:    []corev1.VolumeMount{{Name: "data", MountPath: "/bitnami/kafka"}},
		}
		sts.Spec.Template.Spec.InitContainers = append(
			[]corev1.Container{fix}, sts.Spec.Template.Spec.InitContainers...)
		if _, err := api.Update(ctx, sts, metav1.UpdateOptions{}); err != nil {
			lastErr = err
			time.Sleep(time.Second)
			continue
		}
		logf(log, "  已给 kafka 补 fix-data-dir（本地盘 chown 1001）")
		return nil
	}
	return lastErr
}

// chartVersionOrDefault 优先用「当前生效基线」里记录的 chart 版本，回退到默认值。
// 这样在页面把 middlewar/<x> 基线回退后，下发就会用旧 chart。
func chartVersionOrDefault(baselineKind, chart, def string) string {
	if v := baseline.EffectiveChartVersion(baselineKind, chart); v != "" {
		return v
	}
	return def
}

// installTiDB 下发 TiDB Operator 与 TiDB 集群。
func installTiDB(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	// tidb-operator chart 不自带 CRD，先 apply（否则 tidb chart 的 TidbCluster 会 404）
	if err := applyManifests(ctx, cs, "", tidbOperatorCRDs); err != nil {
		return fmt.Errorf("apply TiDB Operator CRD 失败: %w", err)
	}
	time.Sleep(3 * time.Second)
	opVer := chartVersionOrDefault("middleware/mysql", "tidb-operator", "v1-canary")
	tidbVer := chartVersionOrDefault("middleware/mysql", "tidb", "0.1.0")
	if err := installChart(ctx, cs, ns, "tidb-operator", "middleware", "tidb-operator", opVer, "", CentralRegistry+"/pingcap", log); err != nil {
		return fmt.Errorf("下发 tidb-operator 失败: %w", err)
	}
	if err := mirrorPingcapImages(ctx, cs, ns, log); err != nil {
		logf(log, "  [警告] 改写 tidb-operator 镜像仓库失败: %v", err)
	}
	if err := installChart(ctx, cs, ns, "tidb", "middleware", "tidb", tidbVer, "", CentralRegistry+"/pingcap", log); err != nil {
		return fmt.Errorf("下发 tidb 失败: %w", err)
	}
	// 生产基线用组件专属 local 静态 PV：pd 每节点 5Gi、tikv 每节点 20Gi
	if err := ensureLocalPVsWithSC(ctx, cs, ns, "tidb-pd", "tidb-pd", "5Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 tidb-pd 本地 PV 失败: %v", err)
	}
	if err := ensureLocalPVsWithSC(ctx, cs, ns, "tidb-tikv", "tidb-tikv", "20Gi", 1, log); err != nil {
		logf(log, "  [警告] 创建 tidb-tikv 本地 PV 失败: %v", err)
	}
	if err := mirrorPingcapImages(ctx, cs, ns, log); err != nil {
		logf(log, "  [警告] 改写 tidb 镜像仓库失败: %v", err)
	}
	if err := patchTiDBCluster(ctx, cs, ns, log); err != nil {
		logf(log, "  [警告] 修正 TidbCluster 镜像/存储类失败: %v", err)
	}
	// tidb-server 要等 PD/TiKV 就绪后才会创建；干净集群上后续建库步骤跑得比它早，
	// 这里等到 TidbCluster Ready 再返回，避免建库/初始化 SQL 连不上或误判成 MySQL。
	waitTiDBClusterReady(ctx, cs, ns, log)
	// 业务配置（TBOS/PESS）里数据库地址写死成 mysql-mysql:3306，
	// TiDB 的 Service 叫 mysql，这里补一个同名别名 Service，避免业务连不上。
	if err := ensureMySQLAliasService(ctx, cs, ns); err != nil {
		logf(log, "  [警告] 创建 mysql-mysql 别名 Service 失败: %v", err)
	}
	return nil
}

// ensureMySQLAliasService 创建 mysql-mysql Service（3306 → TiDB 4000），与业务侧写死的 mysql-mysql:3306 对齐。
func ensureMySQLAliasService(ctx context.Context, cs *cluster.ClientSet, ns string) error {
	// 业务侧（PESS/TBOS）写死的是 mysql.middleware:3306；TiDB 的 Service 叫 tidb-tidb:4000，
	// 所以建一个同名 mysql Service 做端口映射；mysql-mysql 一并保留（部分组件用这个名字）。
	for _, name := range []string{"mysql", "mysql-mysql"} {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{
					"app.kubernetes.io/component": "tidb",
					"app.kubernetes.io/instance":  "tidb",
				},
				Ports: []corev1.ServicePort{{Name: "mysql", Port: 3306, TargetPort: intstr.FromInt(4000)}},
			},
		}
		if _, err := cs.K8sClient.ClientSet.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// ensureMySQLExternalNameAlias 给 KubeBlocks MySQL 建 mysql → mysql-mysql 的 ExternalName 别名
// （与 deploy 的 externalNameAliasScript 一致，业务侧统一用 mysql.middleware:3306）。
func ensureMySQLExternalNameAlias(ctx context.Context, cs *cluster.ClientSet, ns string) error {
	cli := cs.K8sClient.ClientSet.CoreV1().Services(ns)
	if _, err := cli.Get(ctx, "mysql", metav1.GetOptions{}); err == nil {
		return nil
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "mysql", Namespace: ns},
		Spec: corev1.ServiceSpec{
			Type:         corev1.ServiceTypeExternalName,
			ExternalName: "mysql-mysql." + ns + ".svc.cluster.local",
		},
	}
	if _, err := cli.Create(ctx, svc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// mirrorPingcapImages 把 chart 里写死的公网镜像（pingcap/xxx、docker.io/pingcap/xxx）改成中心仓地址。
func mirrorPingcapImages(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	rewrite := func(img string) (string, bool) {
		prefix := CentralRegistry + "/"
		switch {
		case strings.HasPrefix(img, "pingcap/"):
			return prefix + img, true
		case strings.HasPrefix(img, "docker.io/pingcap/"):
			return prefix + strings.TrimPrefix(img, "docker.io/"), true
		}
		return img, false
	}
	patchContainers := func(name string, cs []corev1.Container) ([]byte, bool) {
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
	if err != nil {
		return err
	}
	for i := range deps.Items {
		d := &deps.Items[i]
		if patch, ok := patchContainers(d.Name, d.Spec.Template.Spec.Containers); ok {
			if _, err := cs.K8sClient.ClientSet.AppsV1().Deployments(ns).Patch(ctx, d.Name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
				logf(log, "  [警告] 更新 Deployment %s 镜像失败: %v", d.Name, err)
			}
		}
	}
	stss, err := cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range stss.Items {
		s := &stss.Items[i]
		if patch, ok := patchContainers(s.Name, s.Spec.Template.Spec.Containers); ok {
			if _, err := cs.K8sClient.ClientSet.AppsV1().StatefulSets(ns).Patch(ctx, s.Name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
				logf(log, "  [警告] 更新 StatefulSet %s 镜像失败: %v", s.Name, err)
			}
		}
	}
	return nil
}

// patchTiDBCluster 修正 TidbCluster 的镜像与存储类：operator 默认镜像是 pingcap/xxx（公网），
// 存储类默认 local-storage（只有 KubeKey 环境才有）。
func patchTiDBCluster(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return err
	}
	gvr := schema.GroupVersionResource{Group: "pingcap.com", Version: "v1alpha1", Resource: "tidbclusters"}
	// operator 刚创建 CR 时会持续改它（补默认值），这里重取重试，避免 "object has been modified"
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		err := patchTiDBClusterOnce(ctx, cs, dyn, gvr, ns, log)
		if err == nil {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return lastErr
}

// waitTiDBClusterReady 等 TidbCluster status Ready=True（最长 20 分钟）。
// tidb-server Pod（tidb-tidb-0）要等 PD/TiKV 就绪才创建，后续建库/初始化 SQL 步骤依赖它。
func waitTiDBClusterReady(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return
	}
	gvr := schema.GroupVersionResource{Group: "pingcap.com", Version: "v1alpha1", Resource: "tidbclusters"}
	for i := 0; i < 240; i++ {
		obj, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, "tidb", metav1.GetOptions{})
		if err == nil {
			if conds, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions"); found {
				for _, c := range conds {
					if m, ok := c.(map[string]interface{}); ok && m["type"] == "Ready" && m["status"] == "True" {
						logf(log, "  TiDB 集群已就绪")
						return
					}
				}
			}
		}
		if i%12 == 0 {
			logf(log, "  等待 TiDB 集群就绪…")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	logf(log, "  [警告] 等待 TiDB 集群就绪超时（20 分钟），继续后续步骤")
}

func patchTiDBClusterOnce(ctx context.Context, cs *cluster.ClientSet, dyn dynamic.Interface, gvr schema.GroupVersionResource, ns string, log io.Writer) error {
	obj, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, "tidb", metav1.GetOptions{})
	if err != nil {
		return err
	}
	spec, _ := obj.Object["spec"].(map[string]interface{})
	if spec == nil {
		return fmt.Errorf("TidbCluster spec 为空")
	}
	version, _ := spec["version"].(string)
	img := func(name string) string {
		return fmt.Sprintf("%s/pingcap/%s:%s", CentralRegistry, name, version)
	}
	if d, ok := spec["discovery"].(map[string]interface{}); ok {
		d["image"] = img("tidb-operator")
	} else {
		spec["discovery"] = map[string]interface{}{"image": img("tidb-operator")}
	}
	// 存储类：生产基线是「组件专属 local 静态 PV」（pd 5Gi / tikv 20Gi，每节点一块），
	// 不用 longhorn 动态卷——三节点上 longhorn 副本策略和 tikv 的本地盘语义不匹配。
	scOf := map[string]string{
		"pd":   LocalStorageClass,
		"tikv": LocalStorageClass,
	}
	// 资源也按节点容量缩档（与 chart 组件同一套 rsplan）
	var plan *mwPlan
	if p := planMiddlewareResources(ctx, cs); p != nil {
		plan = p
		logf(log, "  资源规划：scale=%.2f（tidb pd/tikv/tidb 按档下发）", p.scale)
	}
	for _, comp := range []string{"pd", "tikv", "tidb"} {
		if c, ok := spec[comp].(map[string]interface{}); ok {
			c["image"] = img(comp)
			if sc, ok := scOf[comp]; ok && hasStorageClass(ctx, cs, sc) {
				c["storageClassName"] = sc
			}
			if plan != nil {
				key := mwKey("tidb", comp)
				if req, ok := plan.bySpec[key]; ok {
					if lim, ok2 := plan.lim[key]; ok2 {
						// 注意：requests/limits 里还有 storage，不能整体覆盖，只能改 cpu/memory
						mergeRes := func(field string, cpu, mem string) {
							m, _ := c[field].(map[string]interface{})
							if m == nil {
								m = map[string]interface{}{}
							}
							m["cpu"] = cpu
							m["memory"] = mem
							c[field] = m
						}
						mergeRes("requests", cpuString(req.cpu), memString(req.mem))
						mergeRes("limits", cpuString(lim.cpu), memString(lim.mem))
					}
				}
			}
		}
	}
	if _, err := dyn.Resource(gvr).Namespace(ns).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return err
	}
	logf(log, "  TidbCluster 已修正：镜像 -> %s/pingcap/*:%s，存储类 -> pd:%s tikv:%s", CentralRegistry, version, scOf["pd"], scOf["tikv"])
	return nil
}

// rbacManifests 返回 administration 的每环境独立 ClusterRole/Binding。
func rbacManifests(ns string) string {
	return strings.ReplaceAll(rbacTpl, "__NS__", ns)
}

const middlewareTpl = `apiVersion: v1
kind: Service
metadata: {name: tdengine, namespace: __NS__, labels: {app: tdengine}}
spec:
  clusterIP: None
  selector: {app: tdengine}
  ports:
  - {name: server, port: 6030, targetPort: 6030}
  - {name: rest-tcp, port: 6031, targetPort: 6031}
  - {name: cluster, port: 6035, targetPort: 6035}
  - {name: rest-http, port: 6041, targetPort: 6041}
---
apiVersion: v1
kind: Service
metadata: {name: tdengine-rest, namespace: __NS__, labels: {app: tdengine}}
spec:
  selector: {app: tdengine}
  ports: [{name: rest-http, port: 6041, targetPort: 6041}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: tdengine, namespace: __NS__, labels: {app: tdengine}}
spec:
  serviceName: tdengine
  replicas: 3
  selector: {matchLabels: {app: tdengine}}
  template:
    metadata: {labels: {app: tdengine}}
    spec:
      containers:
      - name: tdengine
        image: registry.cnit.local:5000/middleware/tdengine:3.4.1.13.community
        imagePullPolicy: IfNotPresent
        ports:
        - {name: server, containerPort: 6030}
        - {name: rest-tcp, containerPort: 6031}
        - {name: cluster, containerPort: 6035}
        - {name: rest-http, containerPort: 6041}
        env:
        - name: POD_NAME
          valueFrom: {fieldRef: {fieldPath: metadata.name}}
        - {name: SERVICE_NAME, value: tdengine}
        - {name: STS_NAME, value: tdengine}
        - {name: STS_NAMESPACE, value: __NS__}
        - {name: TAOS_SERVER_PORT, value: "6030"}
        - {name: TAOS_FQDN, value: "$(POD_NAME).tdengine.__NS__.svc.cluster.local"}
        - {name: TAOS_FIRST_EP, value: "tdengine-0.tdengine.__NS__.svc.cluster.local:6030"}
        - {name: TZ, value: Asia/Shanghai}
        resources:
          requests: {cpu: 512m, memory: 1Gi}
          limits: {cpu: "1", memory: 2Gi}
        readinessProbe: {tcpSocket: {port: 6030}, initialDelaySeconds: 10, periodSeconds: 5}
        volumeMounts:
        - {name: data, mountPath: /var/lib/taos}
        - {name: log, mountPath: /var/log/taos}
        - {name: zoneinfo, mountPath: /usr/share/zoneinfo, readOnly: true}
      volumes:
      - name: zoneinfo
        hostPath: {path: /usr/share/zoneinfo}
  volumeClaimTemplates:
  - metadata: {name: data}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: local-tdengine
      resources: {requests: {storage: 10Gi}}
  - metadata: {name: log}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: local-tdengine
      resources: {requests: {storage: 5Gi}}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: redis-master, namespace: __NS__, labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}}
spec:
  serviceName: redis-master-headless
  replicas: 1
  selector: {matchLabels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}}
  template:
    metadata: {labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}}
    spec:
      securityContext: {fsGroup: 1001}
      # hostPath 本地盘由 kubelet 以 root 创建，fsGroup 对 hostPath 不生效，
      # redis 以 1001 运行会报 "Can't open or create append-only dir appendonlydir: Permission denied"，
      # 先用 root 的 initContainer 把数据目录改给 1001。
      initContainers:
      - name: fix-data-perms
        image: registry.cnit.local:5000/kubesphereio/busybox:latest
        command: ["sh", "-c", "chown -R 1001:1001 /bitnami/redis/data 2>/dev/null || chmod -R 777 /bitnami/redis/data"]
        securityContext: {runAsUser: 0}
        volumeMounts: [{name: data, mountPath: /bitnami/redis/data}]
      containers:
      - name: redis
        image: registry.cnit.local:5000/bitnamilegacy/redis:7.2.4-debian-12-r9
        env:
        - {name: TZ, value: Asia/Shanghai}
        - {name: REDIS_REPLICATION_MODE, value: master}
        - {name: REDIS_PASSWORD, value: cnit}
        - {name: REDIS_PORT, value: "6379"}
        - {name: ALLOW_EMPTY_PASSWORD, value: "no"}
        - {name: REDIS_EXTRA_FLAGS, value: "--appendonly no"}
        ports: [{name: redis, containerPort: 6379}]
        resources:
          requests: {cpu: "200m", memory: "128Mi"}
          limits: {cpu: "1", memory: "1Gi"}
        volumeMounts: [{name: data, mountPath: /bitnami/redis/data}]
      # 哨兵作为 redis 的 sidecar（与 173.2 现场一致）：不再单独起 sentinel 工作负载，
      # 哨兵端口由下面的 sentinel 别名 Service 暴露成业务写死的域名。
      - name: sentinel
        image: registry.cnit.local:5000/bitnamilegacy/redis-sentinel:7.2.4-debian-12-r7
        env:
        - {name: TZ, value: Asia/Shanghai}
        - {name: REDIS_SENTINEL_QUORUM, value: "2"}
        - {name: REDIS_SENTINEL_DOWN_AFTER_MILLISECONDS, value: "30000"}
        - {name: REDIS_SENTINEL_FAILOVER_TIMEOUT, value: "180000"}
        - {name: REDIS_MASTER_SET, value: mymaster}
        - {name: REDIS_SENTINEL_PASSWORD, value: cnit}
        - {name: REDIS_MASTER_PASSWORD, value: cnit}
        - name: REDIS_SENTINEL_ANNOUNCE_IP
          valueFrom: {fieldRef: {fieldPath: status.podIP}}
        ports: [{name: sentinel, containerPort: 26379}]
        resources:
          requests: {cpu: 50m, memory: 64Mi}
          limits: {cpu: 200m, memory: 256Mi}
  volumeClaimTemplates:
  - metadata: {name: data}
    spec: {accessModes: [ReadWriteOnce], storageClassName: local-redis, resources: {requests: {storage: 5Gi}}}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: redis-replica, namespace: __NS__, labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: replica}}
spec:
  serviceName: redis-replica-headless
  replicas: 2
  selector: {matchLabels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: replica}}
  template:
    metadata: {labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: replica}}
    spec:
      securityContext: {fsGroup: 1001}
      initContainers:
      - name: fix-data-perms
        image: registry.cnit.local:5000/kubesphereio/busybox:latest
        command: ["sh", "-c", "chown -R 1001:1001 /bitnami/redis/data 2>/dev/null || chmod -R 777 /bitnami/redis/data"]
        securityContext: {runAsUser: 0}
        volumeMounts: [{name: data, mountPath: /bitnami/redis/data}]
      containers:
      - name: redis
        image: registry.cnit.local:5000/bitnamilegacy/redis:7.2.4-debian-12-r9
        env:
        - {name: TZ, value: Asia/Shanghai}
        - {name: REDIS_REPLICATION_MODE, value: replica}
        - {name: REDIS_MASTER_HOST, value: redis-master.__NS__.svc.cluster.local}
        - {name: REDIS_MASTER_PORT_NUMBER, value: "6379"}
        - {name: REDIS_PASSWORD, value: cnit}
        - {name: REDIS_MASTER_PASSWORD, value: cnit}
        - {name: ALLOW_EMPTY_PASSWORD, value: "no"}
        ports: [{name: redis, containerPort: 6379}]
        resources:
          requests: {cpu: "200m", memory: "128Mi"}
          limits: {cpu: "1", memory: "1Gi"}
        volumeMounts: [{name: data, mountPath: /bitnami/redis/data}]
      - name: sentinel
        image: registry.cnit.local:5000/bitnamilegacy/redis-sentinel:7.2.4-debian-12-r7
        env:
        - {name: TZ, value: Asia/Shanghai}
        - {name: REDIS_SENTINEL_QUORUM, value: "2"}
        - {name: REDIS_SENTINEL_DOWN_AFTER_MILLISECONDS, value: "30000"}
        - {name: REDIS_SENTINEL_FAILOVER_TIMEOUT, value: "180000"}
        - {name: REDIS_MASTER_SET, value: mymaster}
        - {name: REDIS_SENTINEL_PASSWORD, value: cnit}
        - {name: REDIS_MASTER_PASSWORD, value: cnit}
        - name: REDIS_SENTINEL_ANNOUNCE_IP
          valueFrom: {fieldRef: {fieldPath: status.podIP}}
        ports: [{name: sentinel, containerPort: 26379}]
        resources:
          requests: {cpu: 50m, memory: 64Mi}
          limits: {cpu: 200m, memory: 256Mi}
  volumeClaimTemplates:
  - metadata: {name: data}
    spec: {accessModes: [ReadWriteOnce], storageClassName: local-redis, resources: {requests: {storage: 5Gi}}}
---
apiVersion: v1
kind: Service
metadata: {name: redis-master-headless, namespace: __NS__}
spec:
  clusterIP: None
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}
  ports: [{name: redis, port: 6379, targetPort: 6379}, {name: sentinel, port: 26379, targetPort: 26379}]
---
apiVersion: v1
kind: Service
metadata: {name: redis-master, namespace: __NS__}
spec:
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}
  ports: [{name: redis, port: 6379, targetPort: 6379}]
---
apiVersion: v1
kind: Service
metadata: {name: redis-replica-headless, namespace: __NS__}
spec:
  clusterIP: None
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: replica}
  ports: [{name: redis, port: 6379, targetPort: 6379}, {name: sentinel, port: 26379, targetPort: 26379}]
---
apiVersion: v1
kind: Service
metadata: {name: redis-replicas, namespace: __NS__}
spec:
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: replica}
  ports: [{name: redis, port: 6379, targetPort: 6379}]
---
# 业务/哨兵解析用的入口：哨兵容器默认按 "redis" 找主库，业务也直连这个 Service。
apiVersion: v1
kind: Service
metadata: {name: redis, namespace: __NS__}
spec:
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}
  ports: [{name: redis, port: 6379, targetPort: 6379}]
---
# 与 173.2 一致的哨兵别名 Service：业务写死的就是 redis-redis-sentinel-redis-sentinel:26379，
# 后面指向各 redis Pod 里的 sentinel sidecar（不再有独立的 sentinel Pod）。
apiVersion: v1
kind: Service
metadata: {name: redis-redis-sentinel-redis-sentinel, namespace: __NS__, labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: sentinel-alias}}
spec:
  selector: {app.kubernetes.io/name: redis}
  ports: [{name: sentinel, port: 26379, targetPort: 26379}]
---
apiVersion: v1
kind: Service
metadata: {name: elasticsearch, namespace: __NS__, labels: {app: elasticsearch}}
spec:
  clusterIP: None
  selector: {app: elasticsearch}
  ports:
  - {name: http, port: 9200, targetPort: 9200}
  - {name: transport, port: 9300, targetPort: 9300}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: elasticsearch, namespace: __NS__, labels: {app: elasticsearch}}
spec:
  serviceName: elasticsearch
  replicas: 3
  selector: {matchLabels: {app: elasticsearch}}
  template:
    metadata: {labels: {app: elasticsearch}}
    spec:
      securityContext: {fsGroup: 1000}
      # hostPath 的本地盘目录由 kubelet 以 root 创建，ES 以 uid 1000 运行会拿不到
      # node.lock 的写权限（failed to obtain node locks / AccessDeniedException），
      # 这里先用 root 把挂载点改成 ES 用户可写。
      initContainers:
      - name: fix-data-perms
        image: registry.cnit.local:5000/kubesphereio/busybox:latest
        command: ["sh", "-c", "chown -R 1000:1000 /usr/share/elasticsearch/data 2>/dev/null || chmod -R 777 /usr/share/elasticsearch/data"]
        securityContext: {runAsUser: 0}
        volumeMounts: [{name: data, mountPath: /usr/share/elasticsearch/data}]
      containers:
      - name: elasticsearch
        image: registry.cnit.local:5000/middleware/elasticsearch-ik:8.15.0
        imagePullPolicy: IfNotPresent
        ports:
        - {name: http, containerPort: 9200}
        - {name: transport, containerPort: 9300}
        env:
        - {name: cluster.name, value: es-__NS__}
        - name: node.name
          valueFrom: {fieldRef: {fieldPath: metadata.name}}
        - {name: network.host, value: 0.0.0.0}
        - {name: discovery.type, value: multi-node}
        - {name: discovery.seed_hosts, value: "elasticsearch-0.elasticsearch.__NS__.svc.cluster.local:9300,elasticsearch-1.elasticsearch.__NS__.svc.cluster.local:9300,elasticsearch-2.elasticsearch.__NS__.svc.cluster.local:9300"}
        - {name: cluster.initial_master_nodes, value: "elasticsearch-0,elasticsearch-1,elasticsearch-2"}
        - {name: xpack.security.enabled, value: "false"}
        - {name: xpack.security.enrollment.enabled, value: "false"}
        - {name: xpack.security.http.ssl.enabled, value: "false"}
        - {name: xpack.security.transport.ssl.enabled, value: "false"}
        - {name: ES_JAVA_OPTS, value: "-Xms512m -Xmx512m"}
        - {name: TZ, value: Asia/Shanghai}
        resources:
          requests: {cpu: "1", memory: 512Mi}
          limits: {cpu: 1500m, memory: 1Gi}
        readinessProbe: {httpGet: {path: /, port: 9200}, initialDelaySeconds: 20, periodSeconds: 10}
        volumeMounts:
        - {name: data, mountPath: /usr/share/elasticsearch/data}
        - {name: zoneinfo, mountPath: /usr/share/zoneinfo, readOnly: true}
      volumes:
      - name: zoneinfo
        hostPath: {path: /usr/share/zoneinfo}
  volumeClaimTemplates:
  - metadata: {name: data}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: local-elasticsearch
      resources: {requests: {storage: 10Gi}}
---
apiVersion: v1
kind: Service
metadata: {name: mysql-mysql, namespace: __NS__, labels: {app: mysql-mysql}}
spec:
  selector: {app: mysql-mysql}
  ports: [{name: mysql, port: 3306, targetPort: 3306}]
---
apiVersion: v1
kind: Service
metadata: {name: mysql-mysql-headless, namespace: __NS__, labels: {app: mysql-mysql}}
spec:
  clusterIP: None
  selector: {app: mysql-mysql}
  ports: [{name: mysql, port: 3306, targetPort: 3306}]
---
# MySQL 用普通 StatefulSet（镜像来自中心仓），不再依赖 KubeBlocks：
# 单隔离环境不需要 operator + addon + 一堆旁路镜像，业务只认 mysql-mysql:3306。
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: mysql-mysql, namespace: __NS__, labels: {app: mysql-mysql}}
spec:
  serviceName: mysql-mysql-headless
  replicas: 1
  selector: {matchLabels: {app: mysql-mysql}}
  template:
    metadata: {labels: {app: mysql-mysql}}
    spec:
      # Longhorn/本地卷的根目录自带 lost+found，MySQL 入口脚本会判成「数据目录非空」而退出，
      # 先清掉并 chown 给容器里的 mysql 用户（uid 999）。
      initContainers:
      - name: fix-data-dir
        image: registry.cnit.local:5000/kubesphereio/busybox:latest
        command: ["sh", "-c", "rm -rf /var/lib/mysql/lost+found && chown -R 999:999 /var/lib/mysql"]
        securityContext: {runAsUser: 0}
        volumeMounts: [{name: data, mountPath: /var/lib/mysql}]
      containers:
      - name: mysql
        image: registry.cnit.local:5000/apecloud/mysql:5.7.44
        imagePullPolicy: IfNotPresent
        env:
        - {name: MYSQL_ROOT_PASSWORD, value: cnit}
        - {name: TZ, value: Asia/Shanghai}
        ports: [{name: mysql, containerPort: 3306}]
        # 时区统一跟随容器 TZ（默认 Asia/Shanghai，底座安装时也会把节点设成 Asia/Shanghai）。
        # 不写死 +08:00：以后底座换时区，MySQL 自动跟随；表是 datetime 不做换算，写入方与
        # NOW() 必须同一时区，否则同一张表会出现两套时间。
        args: ["--character-set-server=utf8mb4", "--collation-server=utf8mb4_general_ci", "--lower_case_table_names=1", "--default-time-zone=SYSTEM"]
        # 就绪探针即 3306 可登录：后面的「重置 root 密码 / 建库」等步骤靠它判断
        readinessProbe:
          exec: {command: ["sh", "-c", "mysqladmin -h127.0.0.1 -uroot -pcnit ping"]}
          initialDelaySeconds: 15
          periodSeconds: 5
          failureThreshold: 60
        resources:
          requests: {cpu: 500m, memory: 2Gi}
          limits: {cpu: "1", memory: 4Gi}
        volumeMounts: [{name: data, mountPath: /var/lib/mysql}]
  volumeClaimTemplates:
  - metadata: {name: data}
    spec:
      accessModes: [ReadWriteOnce]
      storageClassName: local-mysql
      resources: {requests: {storage: 10Gi}}
`

const rbacTpl = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: administration-__NS__}
rules:
- apiGroups: [""]
  resources: ["namespaces"]
  verbs: ["get", "list"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: administration-__NS__}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: administration-__NS__
subjects:
- kind: ServiceAccount
  name: administration
  namespace: __NS__
`

// initMySQL 等 MySQL 就绪后，把 root 密码重置为 cnit（PESS 服务硬编码的密码）。
func initMySQL(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	cli := cs.K8sClient.ClientSet
	for i := 0; i < 60; i++ {
		pod, err := cli.CoreV1().Pods(ns).Get(ctx, "mysql-mysql-0", metav1.GetOptions{})
		if err == nil && pod.Status.Phase == corev1.PodRunning {
			ready := true
			for _, c := range pod.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status != corev1.ConditionTrue {
					ready = false
				}
			}
			if ready {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	// 候选密码：老的 KubeBlocks 环境有 account secret，普通 StatefulSet 环境是初始化时定的 cnit。
	// secret 不存在时不再直接报错（否则「重置密码」看起来像密钥丢了，把真实原因藏掉）。
	pwdCandidates := make([]string, 0, 2)
	if secret, err := cli.CoreV1().Secrets(ns).Get(ctx, "mysql-mysql-account-root", metav1.GetOptions{}); err == nil {
		if p := string(secret.Data["password"]); p != "" {
			pwdCandidates = append(pwdCandidates, p)
		}
	}
	if len(pwdCandidates) == 0 || pwdCandidates[0] != "cnit" {
		pwdCandidates = append(pwdCandidates, "cnit")
	}
	// Pod 4/4 Ready 不等于 3306 已经监听，需要重试等待
	var lastErr error
	for i := 0; i < 12; i++ {
		done := false
		for _, pwd := range pwdCandidates {
			cmd := fmt.Sprintf(`mysql -h127.0.0.1 -uroot -p%s -e "ALTER USER 'root'@'%%' IDENTIFIED BY 'cnit'; FLUSH PRIVILEGES;"`, pwd)
			if err := execInPod(ctx, cs, ns, "mysql-mysql-0", "mysql", cmd); err == nil {
				lastErr = nil
				done = true
				break
			} else {
				lastErr = err
			}
		}
		if done {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("重置 MySQL root 密码失败（MySQL 未就绪或候选密码都不匹配）: %w", lastErr)
	}
	logf(log, "  MySQL root 密码已重置为 cnit")
	return nil
}

// initDatabasesSQL 建 13 个业务库 + yjtbos 用户（PESS/TBOS 共用，幂等）。
// 同时用于在线下发（kubectl exec mysql -e "..."）和离线包 sql/init-databases.sql。
const initDatabasesSQL = `CREATE DATABASE IF NOT EXISTS alarm CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS asset CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS base CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS cloudPESS CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS cnit CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS dutyManager CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS gateway CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS message CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS personalHub CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS report CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS tbos CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS wiki CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS workOrder CHARACTER SET utf8mb4;
CREATE USER IF NOT EXISTS 'yjtbos'@'%' IDENTIFIED BY 'Tencent123';
GRANT ALL PRIVILEGES ON *.* TO 'yjtbos'@'%';
FLUSH PRIVILEGES;`

// businessDatabases 是 PESS/TBOS 共用的 13 个业务库（与 initDatabasesSQL 保持一致）。
var businessDatabases = []string{
	"alarm", "asset", "base", "cloudPESS", "cnit", "dutyManager", "gateway",
	"message", "personalHub", "report", "tbos", "wiki", "workOrder",
}

// DropBusinessDatabases 清空 PESS/TBOS 的业务库：卸载环境时按需调用。
// PESS 与 TBOS 共用这 13 个库，两者都卸载后库里的数据已无意义，重新下发会重新建库。
func DropBusinessDatabases(ctx context.Context, cs *cluster.ClientSet, log io.Writer) error {
	var sb strings.Builder
	for _, db := range businessDatabases {
		sb.WriteString("DROP DATABASE IF EXISTS `" + db + "`;\n")
	}
	dbNS, pod, ctr, pwd := datastoreTarget(ctx, cs, "middleware")
	if ctr == "tidb" {
		if err := runSQLViaHelperPod(ctx, cs, dbNS, "tidb-tidb", 4000, pwd, sb.String()); err != nil {
			return fmt.Errorf("清理业务库失败: %w", err)
		}
	} else {
		cmd := mysqlAdminPrefix(ctx, cs, dbNS, pwd) + `mysql ${MH:-} -u"$MU" -e "` + sb.String() + `"`
		if err := execInPod(ctx, cs, dbNS, pod, ctr, cmd); err != nil {
			return fmt.Errorf("清理业务库失败: %w", err)
		}
	}
	logf(log, "  已清理 %d 个业务库", len(businessDatabases))
	return nil
}

// datastoreTarget 找到数据库实际可用的 Pod/容器/root 密码：
// 普通 MySQL 是 mysql-mysql-0 + Secret mysql-mysql-account-root(password)；
// TiDB 是 tidb-tidb-0 + Secret tidb-init(root，Operator 的 initializer.createPassword 生成)。
func datastoreTarget(ctx context.Context, cs *cluster.ClientSet, ns string) (dbNS, pod, container, password string) {
	cli := cs.K8sClient.ClientSet
	// 共享中间件在 middleware 命名空间；隔离环境（pess-xxx）的步骤要跨命名空间找库
	namespaces := []string{ns}
	if ns != "middleware" {
		namespaces = append(namespaces, "middleware")
	}
	// 数据库类型按 TidbCluster CR 判断，不看 Pod：tidb-server Pod 要等 PD/TiKV 就绪才创建，
	// 干净集群上建库步骤跑得比 Pod 早，按 Pod 判会误判成 MySQL（实测）。
	if dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration); err == nil {
		gvr := schema.GroupVersionResource{Group: "pingcap.com", Version: "v1alpha1", Resource: "tidbclusters"}
		for _, n := range namespaces {
			if _, err := dyn.Resource(gvr).Namespace(n).Get(ctx, "tidb", metav1.GetOptions{}); err == nil {
				pwd := "cnit"
				if s, err := cli.CoreV1().Secrets(n).Get(ctx, "tidb-init", metav1.GetOptions{}); err == nil {
					if v := strings.TrimSpace(string(s.Data["root"])); v != "" {
						pwd = v
					}
				}
				return n, "tidb-tidb-0", "tidb", pwd
			}
		}
	}
	for _, n := range namespaces {
		if _, err := cli.CoreV1().Pods(n).Get(ctx, "mysql-mysql-0", metav1.GetOptions{}); err != nil {
			continue
		}
		pwd := "cnit"
		if s, err := cli.CoreV1().Secrets(n).Get(ctx, "mysql-mysql-account-root", metav1.GetOptions{}); err == nil {
			if v := strings.TrimSpace(string(s.Data["password"])); v != "" {
				pwd = v
			}
		}
		return n, "mysql-mysql-0", "mysql", pwd
	}
	return "middleware", "mysql-mysql-0", "mysql", "cnit"
}

// sqlPasswordEnv 返回放进 shell 命令前缀的 `MYSQL_PWD='...'`（避免把密码写在 mysql 参数里，
// 也避免随机密码里的特殊字符被 shell 解释）。
func sqlPasswordEnv(pwd string) string {
	return "MYSQL_PWD='" + strings.ReplaceAll(pwd, "'", `'\''`) + "' "
}

// sqlPasswordExport 返回 `export MYSQL_PWD='...';`：复合命令里前缀赋值只作用于第一条命令，
// 必须 export 才能让后面的 mysql 也拿到密码。
func sqlPasswordExport(pwd string) string {
	return "export MYSQL_PWD='" + strings.ReplaceAll(pwd, "'", `'\''`) + "'; "
}

// runSQLViaHelperPod 用临时 mysql 客户端 Pod 执行 SQL。
// TiDB 的 tidb-server 镜像里没有 mysql 客户端，不能像 MySQL 那样 exec 进 pod；
// 这里起一个一次性的客户端 Pod（连 service），跑完读日志再删掉。
func runSQLViaHelperPod(ctx context.Context, cs *cluster.ClientSet, ns, host string, port int, pwd, sql string) error {
	core := cs.K8sClient.ClientSet.CoreV1()
	name := fmt.Sprintf("clusterone-sql-%d", time.Now().UnixNano()%1000000000)
	b64 := base64.StdEncoding.EncodeToString([]byte(sql))
	script := fmt.Sprintf(
		`echo %s | base64 -d > /tmp/q.sql && for i in $(seq 1 60); do %smysql -h%s -P%d -uroot < /tmp/q.sql && exit 0; sleep 3; done; exit 1`,
		b64, sqlPasswordEnv(pwd), host, port)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    "sql",
				Image:   CentralRegistry + "/apecloud/mysql:5.7.44",
				Command: []string{"sh", "-c", script},
			}},
		},
	}
	if _, err := core.Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("创建 SQL 客户端 Pod 失败: %w", err)
	}
	defer func() {
		_ = core.Pods(ns).Delete(context.Background(), name, metav1.DeleteOptions{})
	}()
	for i := 0; i < 60; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
		p, err := core.Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		switch p.Status.Phase {
		case corev1.PodSucceeded:
			return nil
		case corev1.PodFailed:
			out, _ := core.Pods(ns).GetLogs(name, &corev1.PodLogOptions{}).DoRaw(ctx)
			return fmt.Errorf("SQL 执行失败: %s", strings.TrimSpace(string(out)))
		}
	}
	return fmt.Errorf("SQL 客户端 Pod %s 超时未完成", name)
}

// mysqlRootPrefix 返回在 MySQL 容器里以 root 执行 SQL 的前缀命令。
// KubeBlocks 只建了 root@localhost（无口令），而预设参数把 skip_name_resolve 打开后，
// 127.0.0.1 不再解析成 localhost，`-h127.0.0.1 -uroot` 会报 Host '127.0.0.1' is not allowed。
// 所以优先走 socket 免密，失败再退回 socket + 口令。
func mysqlRootPrefix(pwd string) string {
	return `if mysql -uroot -N -e "select 1" >/dev/null 2>&1; then ` + sqlPasswordExport("") +
		`else ` + sqlPasswordExport(pwd) + `fi; `
}

// mysqlAdminPrefix 返回在 MySQL 容器里执行管理 SQL 的前缀。
// KubeBlocks 的账号都是 @'%'，且 skip_name_resolve=ON 后 127.0.0.1 / socket 都不匹配，
// 只能经 Service（mysql-mysql）用 kbadmin 连；没有 kbadmin 时退回 root（socket 免密或带口令）。
func mysqlAdminPrefix(ctx context.Context, cs *cluster.ClientSet, ns, pwd string) string {
	if s, err := cs.K8sClient.ClientSet.CoreV1().Secrets(ns).Get(ctx, "mysql-mysql-account-kbadmin", metav1.GetOptions{}); err == nil {
		u := strings.TrimSpace(string(s.Data["username"]))
		p := strings.TrimSpace(string(s.Data["password"]))
		if u != "" && p != "" {
			return "export MYSQL_PWD='" + strings.ReplaceAll(p, "'", `'\''`) + "'; MH='-hmysql-mysql'; MU='" + u + "'; "
		}
	}
	return `if mysql -uroot -N -e "select 1" >/dev/null 2>&1; then export MYSQL_PWD=''; MH=''; MU='root'; else ` +
		sqlPasswordExport(pwd) + `MH=''; MU='root'; fi; `
}

// initDatabases 创建 PESS/TBOS 所需的 13 个数据库 + yjtbos 用户。
func initDatabases(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	dbNS, pod, ctr, pwd := datastoreTarget(ctx, cs, ns)
	if ctr == "tidb" {
		if err := runSQLViaHelperPod(ctx, cs, dbNS, "tidb-tidb", 4000, pwd, initDatabasesSQL); err != nil {
			return fmt.Errorf("建库失败: %w", err)
		}
		logf(log, "  13 个数据库 + yjtbos 用户已创建（TiDB，经临时客户端 Pod）")
		return nil
	}
	// KubeBlocks 只建 root@localhost，业务 Pod 从自己 IP 连过来会 Access denied；
	// 这里补 root@'%'，口令用 deploy 基线的 cnit（业务镜像里写死的就是这个）。
	rootSQL := "CREATE USER IF NOT EXISTS 'root'@'%' IDENTIFIED BY 'cnit';\n" +
		"ALTER USER 'root'@'%' IDENTIFIED BY 'cnit';\n" +
		"GRANT ALL PRIVILEGES ON *.* TO 'root'@'%' WITH GRANT OPTION;\n"
	cmd := mysqlAdminPrefix(ctx, cs, dbNS, pwd) + `mysql ${MH:-} -u"$MU" -e "` + rootSQL + initDatabasesSQL + `"`
	var lastErr error
	for i := 0; i < 36; i++ {
		if err := execInPod(ctx, cs, dbNS, pod, ctr, cmd); err == nil {
			lastErr = nil
			break
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("建库失败: %w", lastErr)
	}
	logf(log, "  13 个数据库 + yjtbos 用户已创建")
	return nil
}

// exposeServices 暴露 web-client / web(TBOS) / mediamtx 服务（NodePort）。
func exposeServices(ctx context.Context, cs *cluster.ClientSet, ns, env string, log io.Writer) {
	cli := cs.K8sClient.ClientSet
	_ = env
	// web-client：chart 可能只建了 Deployment，补一个 http:80 / https:443 的 NodePort Service
	if _, err := cli.CoreV1().Services(ns).Get(ctx, "web-client", metav1.GetOptions{}); err != nil {
		sel := map[string]string{"app.kubernetes.io/name": "web-client", "app.kubernetes.io/instance": "web-client"}
		if d, derr := cli.AppsV1().Deployments(ns).Get(ctx, "web-client", metav1.GetOptions{}); derr == nil && len(d.Spec.Selector.MatchLabels) > 0 {
			sel = d.Spec.Selector.MatchLabels
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "web-client", Namespace: ns},
			Spec: corev1.ServiceSpec{
				Type:     corev1.ServiceTypeNodePort,
				Selector: sel,
				Ports: []corev1.ServicePort{
					{Name: "http", Port: 80, TargetPort: intstr.FromInt(80)},
					{Name: "https", Port: 443, TargetPort: intstr.FromInt(443)},
				},
			},
		}
		if _, err := cli.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			logf(log, "  创建 web-client Service 失败: %v", err)
		} else {
			logf(log, "  已创建 web-client NodePort Service (http:80/https:443)")
		}
	}
	// chart 渲染出来的 Service 统一是 ClusterIP（nodePort 被剔除），这里把对外入口逐个改成 NodePort：
	// PESS web -> web-client，TBOS web -> web
	for _, name := range []string{"web-client", "web"} {
		s, err := cli.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil || s == nil {
			continue
		}
		if s.Spec.Type == corev1.ServiceTypeNodePort {
			continue
		}
		s.Spec.Type = corev1.ServiceTypeNodePort
		if _, err := cli.CoreV1().Services(ns).Update(ctx, s, metav1.UpdateOptions{}); err != nil {
			logf(log, "  %s 改 NodePort 失败: %v", name, err)
		} else {
			logf(log, "  %s 已改为 NodePort", name)
		}
	}
	// mediamtx Service（chart 可能只建了 Deployment）：用 Deployment 自身的 selector
	if _, err := cli.CoreV1().Services(ns).Get(ctx, "mediamtx", metav1.GetOptions{}); err != nil {
		sel := map[string]string{"app.kubernetes.io/name": "mediamtx"}
		if d, derr := cli.AppsV1().Deployments(ns).Get(ctx, "mediamtx", metav1.GetOptions{}); derr == nil && len(d.Spec.Selector.MatchLabels) > 0 {
			sel = d.Spec.Selector.MatchLabels
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "mediamtx", Namespace: ns},
			Spec: corev1.ServiceSpec{
				Selector: sel,
				Ports: []corev1.ServicePort{
					{Name: "rtsp", Port: 8554, TargetPort: intstr.FromInt(8554)},
					{Name: "rtmp", Port: 1935, TargetPort: intstr.FromInt(1935)},
				},
			},
		}
		if _, err := cli.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			logf(log, "  创建 mediamtx Service 失败: %v", err)
		}
	}
	logf(log, "  web-client / web / mediamtx 端口已处理")
}

// stripNodePorts 用结构化 YAML 剔除与目标集群不兼容的字段（不依赖缩进猜测，避免误删）：
//   - Service.spec.ports[].nodePort：chart 写死的端口（80/6080/27481…）非法
//   - Pod 模板的 nodeSelector / affinity：chart 绑死 k8s-node1，目标集群节点名不同
//   - Pod 模板里 docker-binary 的 volume / volumeMount：containerd 节点没有 /usr/bin/docker
func stripNodePorts(manifest string) string {
	docs := strings.Split(manifest, "\n---\n")
	out := make([]string, 0, len(docs))
	for _, doc := range docs {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var obj map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			out = append(out, doc)
			continue
		}
		stripObj(obj)
		b, err := yaml.Marshal(obj)
		if err != nil {
			out = append(out, doc)
			continue
		}
		out = append(out, string(b))
	}
	return strings.Join(out, "\n---\n")
}

// stripNodePortsForce 无条件删掉所有 Service 的 nodePort（集群 node-port-range 不支持时兜底）。
func stripNodePortsForce(manifest string) string {
	docs := strings.Split(manifest, "\n---\n")
	out := make([]string, 0, len(docs))
	for _, doc := range docs {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var obj map[string]interface{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			out = append(out, doc)
			continue
		}
		if kind, _ := obj["kind"].(string); kind == "Service" {
			if spec, ok := obj["spec"].(map[string]interface{}); ok {
				if ports, ok := spec["ports"].([]interface{}); ok {
					for _, p := range ports {
						if pm, ok := p.(map[string]interface{}); ok {
							delete(pm, "nodePort")
						}
					}
				}
			}
		}
		b, err := yaml.Marshal(obj)
		if err != nil {
			out = append(out, doc)
			continue
		}
		out = append(out, string(b))
	}
	return strings.Join(out, "\n---\n")
}

func stripObj(obj map[string]interface{}) {
	kind, _ := obj["kind"].(string)
	spec, _ := obj["spec"].(map[string]interface{})
	if spec == nil {
		return
	}
	switch kind {
	case "Service":
		// 对外 web 服务保留 chart 里的 nodePort（现网 pess web-client=80/443、tbos web-remote=6080、
		// kite 控制台=30080，集群 node-port-range 是 80-40000）；
		// 其余服务统一 ClusterIP，删掉 nodePort 让 K8s 自己分配。
		name := ""
		if meta, ok := obj["metadata"].(map[string]interface{}); ok {
			name, _ = meta["name"].(string)
		}
		if name == "web-client" || name == "web-remote" || name == "kite" {
			break
		}
		ports, _ := spec["ports"].([]interface{})
		for _, p := range ports {
			if pm, ok := p.(map[string]interface{}); ok {
				delete(pm, "nodePort")
			}
		}
	case "Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob":
		tmpl, _ := spec["template"].(map[string]interface{})
		pspec, _ := tmpl["spec"].(map[string]interface{})
		if pspec == nil {
			return
		}
		delete(pspec, "nodeSelector")
		delete(pspec, "affinity")
		stripDockerBinary(pspec)
	}
}

// stripDockerBinary 移除 docker-binary 卷及其挂载引用（整卷移除，不留空 hostPath）
func stripDockerBinary(pspec map[string]interface{}) {
	vols, _ := pspec["volumes"].([]interface{})
	if len(vols) > 0 {
		kept := make([]interface{}, 0, len(vols))
		for _, v := range vols {
			vm, ok := v.(map[string]interface{})
			if !ok {
				kept = append(kept, v)
				continue
			}
			if name, _ := vm["name"].(string); name == "docker-binary" {
				continue
			}
			if hp, ok := vm["hostPath"].(map[string]interface{}); ok {
				if p, _ := hp["path"].(string); strings.Contains(p, "/usr/bin/docker") {
					continue
				}
			}
			kept = append(kept, v)
		}
		pspec["volumes"] = kept
	}
	containers, _ := pspec["containers"].([]interface{})
	for _, c := range containers {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		mounts, _ := cm["volumeMounts"].([]interface{})
		if len(mounts) == 0 {
			continue
		}
		kept := make([]interface{}, 0, len(mounts))
		for _, m := range mounts {
			mm, ok := m.(map[string]interface{})
			if ok {
				if name, _ := mm["name"].(string); name == "docker-binary" {
					continue
				}
				if mp, _ := mm["mountPath"].(string); strings.Contains(mp, "/usr/bin/docker") {
					continue
				}
			}
			kept = append(kept, m)
		}
		cm["volumeMounts"] = kept
	}
}

// writeDefaultLicense 给新环境写入默认 general license：已存在则不覆盖。
// 内置值来自现网可用的 general license，可用 CLUSTERONE_DEFAULT_LICENSE 覆盖。
func writeDefaultLicense(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	lic := strings.TrimSpace(defaultLicenseBlob)
	if v := strings.TrimSpace(os.Getenv("CLUSTERONE_DEFAULT_LICENSE")); v != "" {
		lic = v
	}
	if lic == "" {
		return nil
	}
	// 经 base64 传输，避免长串/特殊字符在 /bin/sh -c 里被转义出错。
	// 先关掉严格模式：build_at 用的是 '0000-00-00 00:00:00'，MySQL 5.7 默认 sql_mode 含
	// NO_ZERO_DATE，会直接报 Incorrect datetime value 让整条 license 写不进去。
	sql := "SET SESSION sql_mode='';\n" + "INSERT INTO base.license " +
		"(created_at,updated_at,license,name,app,version,type,services,policy,license_id,build_at,effected_at,expired_at) " +
		"SELECT NOW(3),NOW(3),'" + lic + "','','','','general','[]'," +
		"'{\"migrationAllowed\": false, \"authUnavailableMode\": \"useLastKnownGood\", \"machineCodeMismatchAction\": \"block\"}'," +
		"'GeneralLicense','0000-00-00 00:00:00',NOW(3),DATE_ADD(NOW(3), INTERVAL 1 MONTH) " +
		"WHERE NOT EXISTS (SELECT 1 FROM base.license WHERE type='general')"
	b64 := base64.StdEncoding.EncodeToString([]byte(sql))
	dbNS, pod, ctr, pwd := datastoreTarget(ctx, cs, ns)
	if ctr == "tidb" {
		if err := runSQLViaHelperPod(ctx, cs, dbNS, "tidb-tidb", 4000, pwd, "CREATE DATABASE IF NOT EXISTS base; USE base;\n"+sql); err != nil {
			return fmt.Errorf("写入默认 license 失败: %w", err)
		}
		logf(log, "  默认 license 已写入 base.license（general，有效期：生效=写入时间，到期=一个月后）")
		return nil
	}
	cmd := fmt.Sprintf("%secho %s | base64 -d > /tmp/lic.sql && mysql ${MH:-} -u\"$MU\" base < /tmp/lic.sql", mysqlAdminPrefix(ctx, cs, dbNS, pwd), b64)
	// base.license 表由 auth 服务启动时自己建（init-databases.sh 只建空库），
	// 这里要等它把表建出来，否则会 table doesn't exist
	var lastErr error
	for i := 0; i < 36; i++ {
		if err := execInPod(ctx, cs, dbNS, pod, ctr, cmd); err == nil {
			logf(log, "  默认 license 已写入 base.license（general，有效期：生效=写入时间，到期=一个月后）")
			return nil
		} else {
			lastErr = err
			if i == 0 {
				logf(log, "  等待 auth 初始化 base 库表后写入 license…")
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("写入默认 license 失败（确认 auth 是否已建出 base.license 表）: %w", lastErr)
}

// applyTbosDDL 把 TBOS 建表脚本导入 tbos 库（模板路径原先漏了这步，导致 cgi/cmdb 启动报表不存在）。
// 原始 DDL 用的是不带 IF NOT EXISTS 的 CREATE TABLE，这里改写后再执行，保证可重复下发。
func applyTbosDDL(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	if strings.TrimSpace(tbosDDL) == "" {
		return nil
	}
	ddl := strings.ReplaceAll(tbosDDL, "CREATE TABLE `", "CREATE TABLE IF NOT EXISTS `")
	var lastErr error
	for i := 0; i < 12; i++ {
		if err := execSQL(ctx, cs, ns, ddl, log); err == nil {
			logf(log, "  TBOS 库表已初始化")
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("初始化 TBOS 库表失败: %w", lastErr)
}

// provisionEnvironmentAfterInstall 补齐隔离环境的全套收尾，与参考下发脚本保持一致：
// 中间件（MySQL/ES/Kafka/TDengine/Redis）-> 11 个业务库 -> RBAC -> hostAliases -> Kafka topic -> 端口。
func provisionEnvironmentAfterInstall(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	// 收尾阶段可能涉及中间件就绪等待，给整体加超时，避免 exec 卡死导致工单悬住
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	logf(log, "[中间件] %s", ns)
	if err := applyManifests(ctx, cs, ns, middlewareManifests(ns)); err != nil {
		logf(log, "  警告: 中间件下发失败: %v", err)
	} else {
		if err := initMySQL(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: MySQL 初始化失败: %v", err)
		}
		if err := initDatabases(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: 业务库初始化失败: %v", err)
		}
		if err := applyTbosDDL(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: TBOS 库表初始化失败: %v", err)
		}
		if err := writeDefaultLicense(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: 默认 license 写入失败: %v", err)
		}
	}
	logf(log, "[收尾] RBAC / hostAliases / Kafka / 端口")
	_ = applyManifests(ctx, cs, ns, rbacManifests(ns))
	_ = injectHostAliases(ctx, cs, ns, log)
	createKafkaTopics(ctx, cs, ns, log)
	exposeServices(ctx, cs, ns, "", log)
	restartDeployments(ctx, cs, ns, log)
	syncMenus(ctx, cs, ns, log)
}

func restartDeployments(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	cli := cs.K8sClient.ClientSet
	deps, err := cli.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	ts := time.Now().Format(time.RFC3339)
	for _, d := range deps.Items {
		patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"clusterone/restartedAt":%q}}}}}`, ts)
		if _, err := cli.AppsV1().Deployments(ns).Patch(ctx, d.Name, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			logf(log, "  重启 %s 失败: %v", d.Name, err)
		}
	}
	logf(log, "  已触发 %d 个 Deployment 滚动重启", len(deps.Items))
}

// injectHostAliases 把中间件/共享域名以 hostAliases 注入所有 Deployment。
func injectHostAliases(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	cli := cs.K8sClient.ClientSet
	type alias struct {
		ip    string
		hosts []string
	}
	var aliases []alias
	// serviceAliasIP 返回可用于 hostAliases 的 IP：普通 Service 用 ClusterIP；
	// headless（clusterIP=None，如 ES/redis-master）没有 ClusterIP，退回第一个后端 Pod IP。
	serviceAliasIP := func(svc string) string {
		s, err := cli.CoreV1().Services(ns).Get(ctx, svc, metav1.GetOptions{})
		if err != nil {
			return ""
		}
		if s.Spec.ClusterIP != "" && s.Spec.ClusterIP != "None" {
			return s.Spec.ClusterIP
		}
		sel := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: s.Spec.Selector})
		if sel == "" {
			return ""
		}
		pods, err := cli.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
		if err != nil {
			return ""
		}
		for _, p := range pods.Items {
			if p.Status.PodIP != "" {
				return p.Status.PodIP
			}
		}
		return ""
	}
	addSvc := func(svc string, hosts ...string) {
		if ip := serviceAliasIP(svc); ip != "" {
			aliases = append(aliases, alias{ip: ip, hosts: hosts})
		}
	}
	// TBOS 的 chart 默认连 tidb-tidb.middleware（TiDB），业务写死的是 mysql-mysql，一并指向它
	addSvc("mysql-mysql", "mysql", "mysql.middleware", "tidb-tidb.middleware")
	addSvc("redis", "redis", "redis.middleware")
	// 哨兵现在是 redis Pod 的 sidecar，统一由别名 Service 暴露；业务写死的是 KubeBlocks 时代的域名
	addSvc("redis-redis-sentinel-redis-sentinel", "redis-sentinel", "redis-sentinel.middleware",
		"redis-redis-sentinel.middleware", "redis-redis-sentinel-redis-sentinel.middleware")
	addSvc("tdengine-rest", "tdengine-rest.middleware")
	addSvc("elasticsearch", "elasticsearch", "elasticsearch.middleware")
	// Kafka：chart 形态的服务叫 kafka-kafka，KubeBlocks 形态叫 kafka；业务统一连 kafka.middleware。
	// 另外业务（gateway/alarm…）还会按 KubeBlocks 时代的 advertised-listener 域名连，一并指到 broker 服务。
	addSvc("kafka-kafka", "kafka", "kafka.middleware",
		"kafka-kafka-broker-advertised-listener-0.middleware.svc.cluster.local",
		"kafka-kafka-broker-advertised-listener-1.middleware.svc.cluster.local",
		"kafka-kafka-broker-advertised-listener-2.middleware.svc.cluster.local")
	addSvc("kafka", "kafka", "kafka.middleware")
	// TBOS 服务 <name>.tbos
	for _, name := range []string{"agent", "cgi", "cmdb", "collector", "data-cache", "data-compute", "data-query", "scheduler", "web"} {
		addSvc(name, name+".tbos")
	}

	if len(aliases) == 0 {
		logf(log, "  跳过 hostAliases：命名空间 %s 里没有可用的中间件 Service", ns)
		return nil
	}

	deps, err := cli.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, d := range deps.Items {
		// 按 IP 归并 hostAliases：API Server 不允许同一 IP 出现多条，重复 patch 也不能累积
		byIP := map[string][]string{}
		order := make([]string, 0, len(aliases))
		add := func(ip string, hosts ...string) {
			if ip == "" {
				return
			}
			if _, ok := byIP[ip]; !ok {
				order = append(order, ip)
			}
			byIP[ip] = append(byIP[ip], hosts...)
		}
		for _, ha := range d.Spec.Template.Spec.HostAliases {
			add(ha.IP, ha.Hostnames...)
		}
		for _, a := range aliases {
			add(a.ip, a.hosts...)
		}
		merged := make([]corev1.HostAlias, 0, len(order))
		for _, ip := range order {
			seenH := map[string]bool{}
			hosts := make([]string, 0, len(byIP[ip]))
			for _, h := range byIP[ip] {
				if seenH[h] {
					continue
				}
				seenH[h] = true
				hosts = append(hosts, h)
			}
			merged = append(merged, corev1.HostAlias{IP: ip, Hostnames: hosts})
		}
		patch := fmt.Sprintf(`{"spec":{"template":{"spec":{"hostAliases":%s}}}}`, hostAliasesJSON(merged))
		if _, err := cli.AppsV1().Deployments(ns).Patch(ctx, d.Name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			logf(log, "  hostAliases 注入 %s 失败: %v", d.Name, err)
		}
	}
	logf(log, "  hostAliases 已注入 %d 个 Deployment", len(deps.Items))
	return nil
}

// kafkaPodCandidates 兼容两种 Kafka 形态：chart（kafka-kafka-controller-0）与老的 KubeBlocks
// （kafka-kafka-combine-0）。以前写死成 KubeBlocks 的名字，换成 chart 后永远等不到、topic 直接被跳过。
var kafkaPodCandidates = []string{"kafka-kafka-controller-0", "kafka-kafka-combine-0"}

// findKafkaPod 返回当前存在的 Kafka broker Pod 名（优先 chart 形态）；都没有时返回空串。
func findKafkaPod(ctx context.Context, cs *cluster.ClientSet, ns string) string {
	for _, name := range kafkaPodCandidates {
		if _, err := cs.K8sClient.ClientSet.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return name
		}
	}
	return ""
}

// createKafkaTopics 单 broker 环境预建全部 topic（RF=1 + min.insync.replicas=1），
// 覆盖 PESS 与 TBOS 所需，避免服务自动按 RF=3 建失败。
func createKafkaTopics(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	// 等 Kafka 真正可连（Pod Running 不代表 9092 已监听），否则所有 topic 都会被跳过；
	// 单 broker + 本地盘首次启动要初始化元数据，给足 5 分钟。
	ready := false
	pod := ""
	for i := 0; i < 60; i++ {
		probe := "env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1"
		if pod = findKafkaPod(ctx, cs, ns); pod != "" {
			if err := execInPod(ctx, cs, ns, pod, "kafka", probe); err == nil {
				ready = true
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	if !ready {
		logf(log, "  警告: Kafka 未就绪，跳过 topic 预建")
		return
	}
	base := []struct {
		topic      string
		partitions int
	}{
		{"alarm", 10},
		{"gateway_log", 10},
		{"ASSET_SPACE_DELETE", 1},
		{"agent_points", 10},
		{"CAPACITY_LOG", 10},
		{"DATA_COLLECTION_OPERATION_LOG", 10},
		{"MESSAGE_EMAIL", 10},
		{"MESSAGE_NORMAL", 10},
		{"STORAGE_RULE_POINT_TOPIC", 10},
		{"SUBSYSTEM_OPERATION_LOG", 10},
		{"TBOSADAPTER_OPERATION_LOG", 10},
	}
	// 每个 kafka-topics.sh 都是一次 JVM 启动（单 broker 环境实测 15-25s），
	// 11 个 topic 逐个 exec 会让这一步白跑 8 分钟；合并成一段脚本只起一次 JVM。
	var sb strings.Builder
	sb.WriteString("set +e\n")
	for _, t := range base {
		// 必须清掉 JMX_PORT，否则 kafka-topics.sh 会去连 JMX(5555) 而不是 9092。
		// min.insync.replicas 已经在 kafka chart 的 extraConfig 里按环境定好了（单副本=1），
		// 这里不再逐 topic 调 kafka-configs.sh，少起一半 JVM。
		fmt.Fprintf(&sb, "env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic %s --partitions %d --replication-factor 1 >/dev/null 2>&1 || true\n", t.topic, t.partitions)
	}
	sb.WriteString("env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic __consumer_offsets --partitions 50 --replication-factor 1 --config cleanup.policy=compact --config segment.bytes=104857600 >/dev/null 2>&1 || true\n")
	sb.WriteString("env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --list 2>/dev/null | wc -l\n")
	if err := execInPod(ctx, cs, ns, pod, "kafka", sb.String()); err != nil {
		logf(log, "  警告: Kafka topic 预建失败: %v", err)
		return
	}
	logf(log, "  Kafka topic 预建完成（共 %d 个）", len(base)+1)
}

// hostAliasesJSON 用字符串拼 JSON（hostAliases 数量少，可控）。
func hostAliasesJSON(list []corev1.HostAlias) string {
	parts := make([]string, 0, len(list))
	seenIP := map[string]bool{}
	for _, h := range list {
		// API Server 不允许同一 IP 重复出现，这里再兜一层去重
		if h.IP == "" || seenIP[h.IP] {
			continue
		}
		seenIP[h.IP] = true
		hosts := make([]string, 0, len(h.Hostnames))
		seenH := map[string]bool{}
		for _, hh := range h.Hostnames {
			if hh == "" || seenH[hh] {
				continue
			}
			seenH[hh] = true
			hosts = append(hosts, `"`+hh+`"`)
		}
		parts = append(parts, fmt.Sprintf(`{"ip":%q,"hostnames":[%s]}`, h.IP, strings.Join(hosts, ",")))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// execInPod 在 pod 指定容器里执行命令。
func execInPod(ctx context.Context, cs *cluster.ClientSet, ns, pod, container, cmd string) error {
	cli := cs.K8sClient.ClientSet
	req := cli.CoreV1().RESTClient().Post().
		Resource("pods").Name(pod).Namespace(ns).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			// 用子 shell 包一层再接 /dev/null：既避免 mysql 等在认证失败时阻塞读 stdin，
			// 又不会覆盖命令内部自己的 `< file` 重定向
			Command: []string{"/bin/sh", "-c", "(" + cmd + ") </dev/null"},
			Stdout:  true,
			Stderr:  true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(cs.K8sClient.Configuration, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	// 每条命令单独超时并挂 stdout/stderr，避免客户端因输出无法写出而挂死整个工单
	cmdCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var buf bytes.Buffer
	err = exec.StreamWithContext(cmdCtx, remotecommand.StreamOptions{Stdout: &buf, Stderr: &buf})
	if err != nil {
		out := strings.TrimSpace(buf.String())
		if out != "" {
			return fmt.Errorf("%w: %s", err, out)
		}
		return err
	}
	return nil
}

// execSQL 在数据库 pod 里执行一段 SQL（通过 stdin 传入，用于 tbos ddl 等模板初始化）。
func execSQL(ctx context.Context, cs *cluster.ClientSet, ns, sql string, log io.Writer) error {
	cli := cs.K8sClient.ClientSet
	dbNS, pod, ctr, pwd := datastoreTarget(ctx, cs, ns)
	if ctr == "tidb" {
		return runSQLViaHelperPod(ctx, cs, dbNS, "tidb-tidb", 4000, pwd, "CREATE DATABASE IF NOT EXISTS tbos; USE tbos;\n"+sql)
	}
	req := cli.CoreV1().RESTClient().Post().
		Resource("pods").Name(pod).Namespace(dbNS).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: ctr,
			Command:   []string{"sh", "-c", mysqlAdminPrefix(ctx, cs, dbNS, pwd) + `mysql ${MH:-} -u"$MU" tbos`},
			Stdin:     true,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)
	exec, err := remotecommand.NewSPDYExecutor(cs.K8sClient.Configuration, http.MethodPost, req.URL())
	if err != nil {
		return err
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  strings.NewReader(sql),
		Stdout: io.Discard,
		Stderr: io.Discard,
	})
}
