package environment

import (
	"context"
	"embed"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/helmutil"
	kregistry "github.com/zxh326/kite/pkg/registry"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/client-go/dynamic"
	chart "helm.sh/helm/v4/pkg/chart/v2"
)

//go:embed tbos-ddl.sql
var tbosDDLFS embed.FS

// tbosDDL 是 TBOS 库表初始化 SQL（模板固定部分）。
var tbosDDL = func() string {
	b, _ := tbosDDLFS.ReadFile("tbos-ddl.sql")
	return string(b)
}()

// CentralRegistry 是唯一镜像/helm 中心仓（Harbor）。所有下发服务统一走这里，
// 绝不依赖主机本地 registry（registry.cnit.local）。
const CentralRegistry = "192.168.173.21"

// EnvironmentInfo 一个隔离环境（pess-* namespace）的就绪状态。
type EnvironmentInfo struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Cluster   string `json:"cluster"`
	Ready     int    `json:"ready"`
	Total     int    `json:"total"`
	Healthy   bool   `json:"healthy"`
	// Phase 是命名空间状态：Active / Terminating（删除中）
	Phase string `json:"phase"`
	// 环境标签（写在命名空间 labels 上，kubectl get ns --show-labels 可直接看到）
	Owner string `json:"owner,omitempty"`
	App   string `json:"app,omitempty"`
	Stage string `json:"stage,omitempty"`
	// State 是环境生命周期状态机：provisioning / active / degraded / deleting
	State string `json:"state"`
	// 对外访问地址（NodePort + 节点 IP），PESS web 走 web-client，TBOS web 走 web
	WebURL  string `json:"webUrl,omitempty"`
	TbosURL string `json:"tbosUrl,omitempty"`
}

// 环境标签：写在命名空间的 labels 上，用 kubectl 也能直接查到，不额外建表。
const (
	LabelOwner = "clusterone.io/owner"
	LabelApp   = "clusterone.io/app"
	LabelStage = "clusterone.io/stage"
	// AnnotationProvisioning 下发进行中的标记；下发结束后删除
	AnnotationProvisioning = "clusterone.io/provisioning"
)

// 环境生命周期状态机：provisioning → active ⇄ degraded → deleting
const (
	StateProvisioning = "provisioning"
	StateActive       = "active"
	StateDegraded     = "degraded"
	StateDeleting     = "deleting"
)

// envState 由命名空间本身推导状态，不依赖额外存储：
// 正在删 / 下发中标记 / 有 Pod 未就绪（degraded） / 其余为 active。
func envState(ns *corev1.Namespace, ready, total int) string {
	if ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating {
		return StateDeleting
	}
	if ns.Annotations[AnnotationProvisioning] == "true" {
		return StateProvisioning
	}
	if total > 0 && ready < total {
		return StateDegraded
	}
	return StateActive
}

// EnvMeta 环境标签：归属人 / 应用 / 阶段。存在命名空间 labels 上。
type EnvMeta struct {
	Owner string `json:"owner"`
	App   string `json:"app"`
	Stage string `json:"stage"`
}

// EnsureEnvMeta 建命名空间（不存在则建）并写入标签与「下发中」标记。
func EnsureEnvMeta(ctx context.Context, cs *cluster.ClientSet, ns string, m EnvMeta) error {
	if err := createNamespace(ctx, cs, ns); err != nil {
		return err
	}
	cli := cs.K8sClient.ClientSet
	cur, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cur.Labels == nil {
		cur.Labels = map[string]string{}
	}
	if m.Owner != "" {
		cur.Labels[LabelOwner] = m.Owner
	}
	if m.App != "" {
		cur.Labels[LabelApp] = m.App
	}
	if m.Stage != "" {
		cur.Labels[LabelStage] = m.Stage
	}
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[AnnotationProvisioning] = "true"
	_, err = cli.CoreV1().Namespaces().Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

// ClearProvisioning 去掉「下发中」标记，状态随之落到 active/degraded；失败不影响业务结果。
func ClearProvisioning(ctx context.Context, cs *cluster.ClientSet, ns string) {
	cli := cs.K8sClient.ClientSet
	cur, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil || cur.Annotations == nil {
		return
	}
	if _, ok := cur.Annotations[AnnotationProvisioning]; !ok {
		return
	}
	delete(cur.Annotations, AnnotationProvisioning)
	_, _ = cli.CoreV1().Namespaces().Update(ctx, cur, metav1.UpdateOptions{})
}

// SetEnvMeta 只更新标签，不动「下发中」标记（手动改标签用）。
func SetEnvMeta(ctx context.Context, cs *cluster.ClientSet, ns string, m EnvMeta) error {
	cli := cs.K8sClient.ClientSet
	cur, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if cur.Labels == nil {
		cur.Labels = map[string]string{}
	}
	set := func(k, v string) {
		if v == "" {
			delete(cur.Labels, k)
			return
		}
		cur.Labels[k] = v
	}
	set(LabelOwner, m.Owner)
	set(LabelApp, m.App)
	set(LabelStage, m.Stage)
	_, err = cli.CoreV1().Namespaces().Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

// clusterNodeIP 取一个可直接访问的节点 IP：优先与集群标识一致的节点，否则取第一个 Ready 节点。
func clusterNodeIP(ctx context.Context, cs *cluster.ClientSet) string {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	fallback := ""
	for _, n := range nodes.Items {
		for _, a := range n.Status.Addresses {
			if a.Type != corev1.NodeInternalIP {
				continue
			}
			if a.Address == cs.Name {
				return a.Address
			}
			if fallback == "" {
				fallback = a.Address
			}
		}
	}
	return fallback
}

// serviceNodePortURL 返回 NodePort Service 指定端口名的对外地址（非 NodePort 或未分配端口则返回空）。
// portName 为空时取第一个已分配 NodePort 的端口；指定端口名不存在时同样回退到第一个。
func serviceNodePortURL(ctx context.Context, cs *cluster.ClientSet, ns, svc, portName, scheme, nodeIP string) string {
	if nodeIP == "" {
		return ""
	}
	s, err := cs.K8sClient.ClientSet.CoreV1().Services(ns).Get(ctx, svc, metav1.GetOptions{})
	if err != nil || s.Spec.Type != corev1.ServiceTypeNodePort {
		return ""
	}
	format := func(port int32) string { return fmt.Sprintf("%s://%s:%d", scheme, nodeIP, port) }
	for _, p := range s.Spec.Ports {
		if portName != "" && p.Name != portName {
			continue
		}
		if p.NodePort == 0 {
			continue
		}
		return format(p.NodePort)
	}
	for _, p := range s.Spec.Ports {
		if p.NodePort != 0 {
			return format(p.NodePort)
		}
	}
	return ""
}

// EnvironmentPod 是环境里单个 Pod 的就绪/异常信息。
type EnvironmentPod struct {
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
	Message  string `json:"message"`
}

// ListEnvironmentPods 列出某环境命名空间下所有 Pod 的就绪状态与异常原因。
func ListEnvironmentPods(ctx context.Context, cs *cluster.ClientSet, ns string) ([]EnvironmentPod, error) {
	cli := cs.K8sClient.ClientSet
	pods, err := cli.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	out := make([]EnvironmentPod, 0, len(pods.Items))
	for _, p := range pods.Items {
		ready := false
		for _, cond := range p.Status.Conditions {
			if cond.Type == "Ready" && cond.Status == "True" {
				ready = true
				break
			}
		}
		var restarts int32
		var msg string
		for _, cst := range p.Status.ContainerStatuses {
			restarts += cst.RestartCount
			if cst.State.Waiting != nil {
				msg = cst.State.Waiting.Reason
				if cst.State.Waiting.Message != "" {
					msg += ": " + cst.State.Waiting.Message
				}
			}
		}
		if !ready && msg == "" && p.Status.Phase == "Pending" {
			msg = "Pending"
		}
		out = append(out, EnvironmentPod{
			Name:     p.Name,
			Phase:    string(p.Status.Phase),
			Ready:    ready,
			Restarts: restarts,
			Message:  msg,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListEnvironments 列出集群里所有 pess-* 隔离环境及 pod 就绪状态。
func ListEnvironments(ctx context.Context, cs *cluster.ClientSet) ([]EnvironmentInfo, error) {
	cli := cs.K8sClient.ClientSet
	nsList, err := cli.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []EnvironmentInfo
	nodeIP := clusterNodeIP(ctx, cs)
	for _, ns := range nsList.Items {
		if !strings.HasPrefix(ns.Name, "pess-") {
			continue
		}
		pods, err := cli.CoreV1().Pods(ns.Name).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		ready, total := 0, 0
		for _, p := range pods.Items {
			if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
				continue
			}
			total++
			for _, cond := range p.Status.Conditions {
				if cond.Type == "Ready" && cond.Status == "True" {
					ready++
					break
				}
			}
		}
		out = append(out, EnvironmentInfo{
			Name:      strings.TrimPrefix(ns.Name, "pess-"),
			Namespace: ns.Name,
			Cluster:   cs.Name,
			Ready:     ready,
			Total:     total,
			Healthy:   total > 0 && ready == total,
			Phase:     string(ns.Status.Phase),
			// 环境标签与状态：存在命名空间上，可被 kubectl 直接查到
			Owner: ns.Labels[LabelOwner],
			App:   ns.Labels[LabelApp],
			Stage: ns.Labels[LabelStage],
			State: envState(&ns, ready, total),
			// PESS 的 nginx 在 80 端口无条件 301 到 https://$host/（丢端口），
			// 所以对外只能给 https 的 NodePort，http 的 NodePort 点进去会连到不存在的 443
			WebURL:  serviceNodePortURL(ctx, cs, ns.Name, "web-client", "https", "https", nodeIP),
			TbosURL: serviceNodePortURL(ctx, cs, ns.Name, "web", "http", "http", nodeIP),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace < out[j].Namespace })
	return out, nil
}

// DeleteEnvironment 删除一套隔离环境（整个 namespace）。
func DeleteEnvironment(ctx context.Context, cs *cluster.ClientSet, name string) error {
	ns := "pess-" + name
	if err := cs.K8sClient.ClientSet.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("删除 namespace %s 失败: %w", ns, err)
	}
	return nil
}

// Stack 定义一个可复用的下发栈（模板的落地单元）：
// 一个 namespace + 服务集 + SQL 初始化 + 可选独立中间件。
type Stack struct {
	Name       string
	Namespace  string
	Charts     []chartSpec
	SQLInit    string
	Middleware bool
}

// deployStack 在指定 namespace 里下发一个完整栈：中间件 + 服务 + SQL + 收尾。
func deployStack(ctx context.Context, cs *cluster.ClientSet, s Stack, log io.Writer) error {
	ns := s.Namespace
	logf(log, "== 下发栈 %s -> %s ==", s.Name, ns)

	if err := createNamespace(ctx, cs, ns); err != nil {
		return err
	}

	if s.Middleware {
		logf(log, "[中间件] %s", ns)
		if err := applyManifests(ctx, cs, ns, middlewareManifests(ns)); err != nil {
			return fmt.Errorf("中间件下发失败: %w", err)
		}
		if err := initMySQL(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: MySQL 初始化失败: %v", err)
		}
		if err := initDatabases(ctx, cs, ns, log); err != nil {
			logf(log, "  警告: 数据库初始化失败: %v", err)
		}
	}

	logf(log, "[服务] %s（%d 个 chart）", ns, len(s.Charts))
	for _, c := range s.Charts {
		if err := installChart(ctx, cs, ns, c.release, c.project, c.chart, "", "", c.imageRepo, log); err != nil {
			logf(log, "  警告: %s 安装失败（继续）: %v", c.release, err)
		}
	}

	if s.SQLInit != "" {
		logf(log, "[SQL 初始化] %s", ns)
		if err := execSQL(ctx, cs, ns, s.SQLInit, log); err != nil {
			logf(log, "  警告: SQL 初始化失败: %v", err)
		}
	}

	logf(log, "[收尾] RBAC / hostAliases / Kafka / 端口")
	_ = applyManifests(ctx, cs, ns, rbacManifests(ns))
	_ = injectHostAliases(ctx, cs, ns, log)
	createKafkaTopics(ctx, cs, ns, log)
	exposeServices(ctx, cs, ns, "", log)
	restartDeployments(ctx, cs, ns, log)

	logf(log, "== 栈 %s 下发完成 ==", s.Name)
	return nil
}

// ProvisionIsolated 形态①：独立隔离环境（pess-<env> 一个 ns 里 PESS+TBOS+中间件）。
func ProvisionIsolated(ctx context.Context, cs *cluster.ClientSet, env string, log io.Writer) error {
	charts := append(append([]chartSpec{}, pessCharts...), tbosCharts...)
	return deployStack(ctx, cs, Stack{
		Name:       "pess-tbos",
		Namespace:  "pess-" + env,
		Charts:     charts,
		SQLInit:    tbosDDL,
		Middleware: true,
	}, log)
}

// ProvisionOriginal 形态②：原版独立（PESS、TBOS 各一个固定 ns：pess / tbos，各自独立一套中间件）。
func ProvisionOriginal(ctx context.Context, cs *cluster.ClientSet, _ string, log io.Writer) error {
	if err := deployStack(ctx, cs, Stack{
		Name:       "pess",
		Namespace:  "pess",
		Charts:     pessCharts,
		Middleware: true,
	}, log); err != nil {
		return err
	}
	return deployStack(ctx, cs, Stack{
		Name:       "tbos",
		Namespace:  "tbos",
		Charts:     tbosCharts,
		SQLInit:    tbosDDL,
		Middleware: true,
	}, log)
}

// ProvisionEnvironment 兼容旧调用：默认走独立隔离环境形态。
func ProvisionEnvironment(ctx context.Context, cs *cluster.ClientSet, env string, log io.Writer) error {
	return ProvisionIsolated(ctx, cs, env, log)
}

// createNamespace 创建 namespace（幂等）。
func createNamespace(ctx context.Context, cs *cluster.ClientSet, ns string) error {
	_, err := cs.K8sClient.ClientSet.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	_, err = cs.K8sClient.ClientSet.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: ns},
	}, metav1.CreateOptions{})
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("创建 namespace %s 失败: %w", ns, err)
	}
	return nil
}

// applyManifests 用 dynamic client 顺序 apply 一组内置 YAML 模板。
func applyManifests(ctx context.Context, cs *cluster.ClientSet, ns, yamls string) error {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return err
	}
	dec := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
	for _, doc := range strings.Split(yamls, "\n---\n") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		obj := &unstructured.Unstructured{}
		if _, _, err := dec.Decode([]byte(doc), nil, obj); err != nil {
			return fmt.Errorf("解析 YAML 失败: %w", err)
		}
		if obj.GetNamespace() == "" {
			obj.SetNamespace(ns)
		}
		gvr := gvrFor(obj)
		applyOpts := metav1.ApplyOptions{FieldManager: "clusterone", Force: true}
		var err error
		if obj.GetKind() == "ClusterRole" || obj.GetKind() == "ClusterRoleBinding" {
			_, err = dyn.Resource(gvr).Apply(ctx, obj.GetName(), obj, applyOpts)
		} else {
			_, err = dyn.Resource(gvr).Namespace(obj.GetNamespace()).Apply(ctx, obj.GetName(), obj, applyOpts)
		}
		if err != nil {
			return fmt.Errorf("apply %s %s 失败: %w", gvr.Resource, obj.GetName(), err)
		}
	}
	return nil
}

// gvrFor 根据 kind 推断 GVR（内置模板只用少数几种资源）。
func gvrFor(obj *unstructured.Unstructured) schema.GroupVersionResource {
	gv := obj.GroupVersionKind().GroupVersion()
	switch obj.GetKind() {
	case "ClusterRole", "ClusterRoleBinding":
		return gv.WithResource(strings.ToLower(obj.GetKind()) + "s")
	case "StatefulSet":
		return gv.WithResource("statefulsets")
	case "Service":
		return gv.WithResource("services")
	case "Deployment":
		return gv.WithResource("deployments")
	case "Secret":
		return gv.WithResource("secrets")
	case "ConfigMap":
		return gv.WithResource("configmaps")
	case "PersistentVolumeClaim":
		return gv.WithResource("persistentvolumeclaims")
	default:
		return gv.WithResource(strings.ToLower(obj.GetKind()) + "s")
	}
}

// installChart 从中心仓 OCI 拉取 chart 并 helm 安装（模板内 registry/namespace 重写）。
// chartVersion 是 chart 的 OCI tag（为空表示最新）；imageVersion 是要写入 image.tag 的镜像版本。
func installChart(ctx context.Context, cs *cluster.ClientSet, ns, release, project, chartName, chartVersion, imageVersion, imageRepo string, log io.Writer) error {
	manifest, err := renderChart(ctx, cs, ns, release, project, chartName, chartVersion, imageVersion, imageRepo, log)
	if err != nil {
		return err
	}
	if err := applyManifests(ctx, cs, ns, stripNodePorts(manifest)); err != nil {
		return fmt.Errorf("apply %s 失败: %w", release, err)
	}
	logf(log, "  ok %s/%s", project, chartName)
	return nil
}

// renderChart 只渲染不落库：下发与「下发前资源预估」共用同一套 values，
// 保证预估的就是真正会被创建的东西。
// renderChart 只渲染不落库：下发与「下发前资源预估」共用同一套 values。
func renderChart(ctx context.Context, cs *cluster.ClientSet, ns, release, project, chartName, chartVersion, imageVersion, imageRepo string, log io.Writer) (string, error) {
	manifest, _, err := renderChartFull(ctx, cs, ns, release, project, chartName, chartVersion, imageVersion, imageRepo, log)
	return manifest, err
}

// renderChartFull 同 renderChart，但把实际使用的 values 一并返回（导出离线包时写成 values.yaml）。
func renderChartFull(ctx context.Context, cs *cluster.ClientSet, ns, release, project, chartName, chartVersion, imageVersion, imageRepo string, log io.Writer) (string, map[string]interface{}, error) {
	// 模板里的 version 往往是镜像 tag（Harbor 同仓库同时有 CHART/IMAGE 两种 artifact）；
	// 先解析成 chart tag，原镜像 tag 转入 imageVersion，避免 helm pull 命中镜像 manifest。
	if cv, iv := resolveChartRef(ctx, project, chartName, chartVersion); cv != "" {
		if iv != "" && imageVersion == "" {
			imageVersion = iv
		}
		chartVersion = cv
	}
	ref := "oci://" + CentralRegistry + "/" + project + "/" + chartName
	if chartVersion != "" {
		ref += ":" + chartVersion
	}
	loaded, err := helmutil.LoadArchive(ref, nil)
	if err != nil {
		return "", nil, fmt.Errorf("拉取 %s 失败: %w", ref, err)
	}
	rewriteChartRefs(loaded, ns)

	cfg, err := helmutil.NewActionConfig(cs.K8sClient.Configuration, helmutil.StorageNamespace(ns))
	if err != nil {
		return "", nil, err
	}
	serviceValues := map[string]interface{}{"type": "ClusterIP"}
	// chart 默认 Service 可能写死 nodePort（如 web-client 的 80/443、snmp-server 的 6850/161）；
	// ClusterIP 不允许 nodePort，否则 apply 被拒（"may not be used when type is 'ClusterIP'"）。
	// 注意 helm -f 是深度合并：只删 key 会被 chart 默认值补回来，必须显式置 null 覆盖。
	// ports 既可能是数组（snmp-server），也可能是 map（web-client 的 http/https）。
	if svc, ok := loaded.Values["service"].(map[string]interface{}); ok {
		switch ports := svc["ports"].(type) {
		case []interface{}:
			if len(ports) > 0 {
				cleaned := make([]interface{}, 0, len(ports))
				for _, p := range ports {
					if pm, ok := p.(map[string]interface{}); ok {
						pm["nodePort"] = nil
					}
					cleaned = append(cleaned, p)
				}
				serviceValues["ports"] = cleaned
			}
		case map[string]interface{}:
			for _, p := range ports {
				if pm, ok := p.(map[string]interface{}); ok {
					pm["nodePort"] = nil
				}
			}
			serviceValues["ports"] = ports
		}
	}
	values := map[string]interface{}{
		"namespace": ns,
		// 部分 chart 的 Service 写死了非法 nodePort（web-client:80、collector-remote:27481、web-remote:6080 等），
		// 统一改成 ClusterIP，对外端口由 exposeServices 按 K8s 合法区间分配
		"service": serviceValues,
		// 目标环境要求所有服务单副本
		"replicaCount": 1,
		// chart 里绑死了 k8s-node1 这类 selector，目标集群节点名不同会导致 Pending，统一清空
		"nodeSelector": map[string]interface{}{},
		"affinity":     map[string]interface{}{},
	}
	// tidb chart 必须由 placement 渲染出 nodeAffinity（pd/tikv 的 local PV），
	// 否则模板里 AC-19 护栏会硬失败；这里按当前集群 Ready 节点生成。
	if project == "middleware" && chartName == "tidb" {
		if aff := tidbNodeAffinity(ctx, cs); len(aff) > 0 {
			values["nodeAffinity"] = aff
		}
	}
	// kafka chart（bitnami 薄层）同样要求 placement 渲染 nodeAffinity（controller/broker 本地 PV）
	if project == "middleware" && chartName == "kafka" {
		if aff := kafkaNodeAffinity(ctx, cs); len(aff) > 0 {
			values["nodeAffinity"] = aff
		}
	}
	// 有的 chart（如 tidb）把 replicas 定义成 map（replicas.pd/tikv/tidb），
	// 统一塞 replicas: 1 会让模板渲染直接失败，这种情况不覆盖。
	if _, isMap := loaded.Values["replicas"].(map[string]interface{}); !isMap {
		values["replicas"] = 1
	}
	imageValues := map[string]interface{}{}
	// administration chart 的默认镜像仓库是宿主机本地 registry.cnit.local（不可用），
	// 且需要 middleware 命名空间（其内建 Role 指向该 ns）。
	// 镜像已从 admin-cluster 合并进 administration，仓库名与 chart 名一致。
	if imageRepo == "" && chartName == "administration" {
		imageRepo = CentralRegistry + "/pess/administration"
		_ = createNamespace(ctx, cs, "middleware")
	}
	if imageRepo != "" {
		imageValues["repository"] = imageRepo
	}
	if imageVersion != "" {
		imageValues["tag"] = imageVersion
		logf(log, "  %s/%s -> 镜像版本 %s", project, chartName, imageVersion)
	} else {
		repo := imageRepo
		if repo == "" {
			repo = CentralRegistry + "/" + project + "/" + chartName
		}
		if v := resolveImageVersion(repo); v != "" {
			imageValues["tag"] = v
			logf(log, "  %s/%s -> 版本 %s", project, chartName, v)
		}
	}
	if len(imageValues) > 0 {
		values["image"] = imageValues
	}
	// TBOS 系 chart 的 env 默认指向 TiDB（tidb-tidb.middleware:4000），本方案用 KubeBlocks MySQL，
	// 端口必须改成 3306；其余 REDIS/KAFKA 地址由 hostAliases 解析，保持 chart 默认即可
	if project == "tbos" {
		values["env"] = map[string]interface{}{
			"MYSQL_ADDR": "mysql-mysql:3306",
		}
	}
	// 统一用 helm template 渲染、剔除 nodePort 行后再 apply：
	// chart 里写死的 nodePort（80/6080/27481…）与 ClusterIP 类型冲突或超出合法区间，不能直接提交给 API Server
	rel, err := helmutil.InstallRelease(ctx, cfg, loaded, values, helmutil.InstallReleaseOptions{
		ReleaseName:     release,
		Namespace:       ns,
		CreateNamespace: false,
		DryRun:          true,
	})
	if err != nil || rel == nil || rel.Manifest == "" {
		return "", nil, fmt.Errorf("渲染 %s 失败: %v", release, err)
	}
	return rel.Manifest, values, nil
}

// rewriteChartRefs 重写 chart 模板与默认值：registry.cnit.local → 中心仓；pess-bob → 当前 ns。
func rewriteChartRefs(c *chart.Chart, ns string) {
	for _, t := range c.Templates {
		t.Data = []byte(rewriteManifest(string(t.Data), ns))
	}
	c.Values = rewriteMap(c.Values, ns).(map[string]interface{})
}

// datedTagRe 匹配带日期的 image tag（如 20260515T163535），中心仓只有 latest/版本 tag。
var datedTagRe = regexp.MustCompile(`20\d{6}T\d{6}`)

func rewriteManifest(s, ns string) string {
	env := strings.TrimPrefix(ns, "pess-")
	s = strings.ReplaceAll(s, "registry.cnit.local:5000", CentralRegistry)
	s = strings.ReplaceAll(s, "registry.cnit.local", CentralRegistry)
	s = strings.ReplaceAll(s, "pess-bob", ns)
	s = strings.ReplaceAll(s, "alice-", env+"-")
	s = strings.ReplaceAll(s, "kf0102-", env+"-")
	s = datedTagRe.ReplaceAllString(s, "latest")
	return s
}

// tidbNodeAffinity 生成 tidb chart 需要的 placement 列表：
// 每个 Ready 节点一份，pd/tikv 各用一个 local PV，路径按节点名区分。
func tidbNodeAffinity(ctx context.Context, cs *cluster.ClientSet) []map[string]string {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	out := make([]map[string]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready || n.Spec.Unschedulable {
			continue
		}
		h := n.Name
		out = append(out, map[string]string{
			"hostname":      h,
			"pdPvName":      "tidb-pd-" + h,
			"pdClaimName":   "tidb-pd-" + h,
			"pdPath":        "/data/tidb/pd/" + h,
			"tikvPvName":    "tidb-tikv-" + h,
			"tikvClaimName": "tidb-tikv-" + h,
			"tikvPath":      "/data/tidb/tikv/" + h,
		})
	}
	return out
}

// kafkaNodeAffinity 生成 kafka chart 需要的 placement 列表：
// 每个 Ready 节点一组 controller/broker 本地 PV（路径按节点名区分）。
func kafkaNodeAffinity(ctx context.Context, cs *cluster.ClientSet) []map[string]string {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	out := make([]map[string]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready || n.Spec.Unschedulable {
			continue
		}
		h := n.Name
		out = append(out, map[string]string{
			"hostname":                h,
			"controllerDataPvName":    "kafka-controller-data-" + h,
			"controllerDataPath":      "/data/kafka/controller-" + h,
			"controllerDataClaimName": "kafka-controller-data-" + h,
			"brokerDataPvName":        "kafka-broker-data-" + h,
			"brokerDataPath":          "/data/kafka/broker-" + h,
			"brokerDataClaimName":     "kafka-broker-data-" + h,
		})
	}
	return out
}

// resolveImageVersion 从中心仓解析镜像的真实版本 tag（排除 latest）。
func resolveImageVersion(ref string) string {
	ref = strings.TrimPrefix(ref, "registry.cnit.local:5000/")
	ref = strings.TrimPrefix(ref, CentralRegistry+"/")
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) != 2 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return kregistry.NewRegistry().LatestImageVersion(ctx, parts[0], parts[1])
}

func rewriteMap(v interface{}, ns string) interface{} {	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, vv := range x {
			out[k] = rewriteMap(vv, ns)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, vv := range x {
			out[i] = rewriteMap(vv, ns)
		}
		return out
	case string:
		return rewriteManifest(x, ns)
	default:
		return v
	}
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}

func ptr[T any](v T) *T { return &v }
