package environment

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/helmutil"
	"github.com/zxh326/kite/pkg/model"
	kregistry "github.com/zxh326/kite/pkg/registry"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/client-go/dynamic"
	sigsyaml "sigs.k8s.io/yaml"
)

//go:embed tbos-ddl.sql
var tbosDDLFS embed.FS

// kubePrometheusStackValues 是 k8s-deploy 的 kube-prometheus-stack-values.yaml：
// 里面配置了镜像仓（global.imageRegistry、operator/grafana/node-exporter 等镜像地址）、
// 存储类、保留时间等。不下发这份 values 的话，chart 默认镜像全是 quay.io/registry.k8s.io，
// 离线/内网环境拉不到（实测 ImagePullBackOff）。
//
//go:embed assets/charts/kube-prometheus-stack-values.yaml
var kubePrometheusStackValues string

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
	// LabelAppRaw 存未经 slug 化的原始模板名（label 值不允许中文/括号）
	LabelAppRaw = "clusterone.io/app-name"
	LabelStage  = "clusterone.io/stage"
	// AnnotationProvisioning 下发进行中的标记；下发结束后删除
	AnnotationProvisioning = "clusterone.io/provisioning"
)

// infraNamespaces 是基础设施命名空间：即使带 kite 写的标签也不出现在「环境」列表里，
// 避免把 Longhorn / KubeBlocks / k8s 系统组件当成可卸载的业务环境。
var infraNamespaces = map[string]bool{
	"default":         true,
	"kube-system":     true,
	"kube-public":     true,
	"kube-node-lease": true,
	"kube-flannel":    true,
	"kubekey-system":  true,
	"longhorn-system": true,
	"kb-system":       true,
	"kube-apiserver":  true,
}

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
// slugLabel 把任意字符串转成合法 label 值：仅保留 [A-Za-z0-9._-]，首尾裁掉非字母数字，
// 超长截断到 63 字符。空串退化为 "app"。
func slugLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		case r == ' ' || r == '(' || r == ')' || r == '/' || r == '（' || r == '）':
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-._")
	if len(out) > 63 {
		out = out[:63]
	}
	out = strings.Trim(out, "-._")
	if out == "" {
		return "app"
	}
	return out
}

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
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	if m.Owner != "" {
		cur.Labels[LabelOwner] = m.Owner
	}
	if m.App != "" {
		// 模板名可能含中文/括号（如「中间件（MySQL/TiDB）」），label 值必须是
		// 字母数字/-/_/. 且首尾为字母数字，这里做一次 slug 化，原始值放 annotation。
		// 只在标签为空时写入：模板多步骤下发时，后续步骤不会把首个步骤（或模板名）覆盖掉。
		if cur.Labels[LabelApp] == "" {
			cur.Labels[LabelApp] = slugLabel(m.App)
			cur.Annotations[LabelAppRaw] = m.App
		}
	}
	if m.Stage != "" {
		cur.Labels[LabelStage] = m.Stage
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
// firstNodePortURL 依次尝试多个 Service 名，返回第一个 NodePort 地址（TBOS 的对外入口是 web-remote）。
func firstNodePortURL(ctx context.Context, cs *cluster.ClientSet, ns, nodeIP string, svcs []string, scheme string) string {
	for _, svc := range svcs {
		if u := serviceNodePortURL(ctx, cs, ns, svc, "", scheme, nodeIP); u != "" {
			return u
		}
	}
	return ""
}

func serviceNodePortURL(ctx context.Context, cs *cluster.ClientSet, ns, svc, portName, scheme, nodeIP string) string {
	if nodeIP == "" {
		return ""
	}
	s, err := cs.K8sClient.ClientSet.CoreV1().Services(ns).Get(ctx, svc, metav1.GetOptions{})
	if err != nil || s.Spec.Type != corev1.ServiceTypeNodePort {
		return ""
	}
	format := func(port int32) string {
		// 默认端口不写出来：https:443、http:80（现网 pess 就是 https://<ip>）
		if (scheme == "https" && port == 443) || (scheme == "http" && port == 80) {
			return fmt.Sprintf("%s://%s", scheme, nodeIP)
		}
		return fmt.Sprintf("%s://%s:%d", scheme, nodeIP, port)
	}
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

// ListEnvironments 列出由 kite 下发过的命名空间（pess-* 隔离环境，以及模板下发到的// middleware / tbos / 自定义命名空间——只要命名空间上有 kite 写的标签），
// 这样「页面能下发」的环境在页面上也能被卸载。
func ListEnvironments(ctx context.Context, cs *cluster.ClientSet) ([]EnvironmentInfo, error) {
	cli := cs.K8sClient.ClientSet
	nsList, err := cli.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []EnvironmentInfo
	nodeIP := clusterNodeIP(ctx, cs)
	for _, ns := range nsList.Items {
		// 基础设施命名空间不当作可卸载的「环境」
		if infraNamespaces[ns.Name] {
			continue
		}
		managed := strings.HasPrefix(ns.Name, "pess-") ||
			ns.Labels[LabelApp] != "" || ns.Labels[LabelOwner] != "" || ns.Labels[LabelStage] != ""
		if !managed {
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
			TbosURL: firstNodePortURL(ctx, cs, ns.Name, nodeIP, []string{"web-remote", "web"}, "http"),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Namespace < out[j].Namespace })
	return out, nil
}

// DeleteEnvironment 删除一套环境：整个命名空间 + 它的 PVC/PV/Longhorn 卷。
// name 可以是带命名空间的（middleware / tbos / pess-test），也兼容只给环境名（自动补 pess- 前缀）。
// 只做 K8s 资源清理；节点上的宿主目录（local PV 的 /data/...）随 PV 删除后不再被引用，
// 需要彻底删盘请配合节点清理（见返回值里的统计）。
func DeleteEnvironment(ctx context.Context, cs *cluster.ClientSet, name string) error {
	return deleteEnvironment(ctx, cs, name, false, nil)
}

// deleteEnvironment 卸载环境；dropDB 为真时连 PESS/TBOS 共用的 13 个业务库一起清掉。
func deleteEnvironment(ctx context.Context, cs *cluster.ClientSet, name string, dropDB bool, log io.Writer) error {
	ns := strings.TrimSpace(name)
	if ns == "" {
		return fmt.Errorf("环境名不能为空")
	}
	cli := cs.K8sClient.ClientSet
	if _, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil {
		// 兼容老口径：只传 demo1 等价 pess-demo1
		ns = "pess-" + ns
		if _, err2 := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err2 != nil {
			return fmt.Errorf("命名空间 %s 不存在: %w", name, err)
		}
	}
	// 先记下该命名空间占用的 PV，命名空间删完再清 PV 与 Longhorn 卷，避免它们的
	// claimRef 指向已消失的 PVC 而长期停在 Released。
	var vols []string
	seen := map[string]bool{}
	addVol := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			vols = append(vols, name)
		}
	}
	if pvcs, err := cli.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{}); err == nil {
		for _, pvc := range pvcs.Items {
			addVol(pvc.Spec.VolumeName)
		}
	}
	// 只靠 PVC 会漏两类 PV：ensureLocalPVs 预建但没被单副本 Pod 绑定的（Available），
	// 以及早期 chart 里 claimRef 已失效的（Released）。这两类不跟着命名空间消失，
	// 会长期占着 PV 和 /data 下的目录，所以按 claimRef.namespace 和名字里带 -<ns>- 一并收进来。
	if pvList, err := cli.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{}); err == nil {
		for _, pv := range pvList.Items {
			if pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Namespace == ns {
				addVol(pv.Name)
				continue
			}
			if strings.Contains(pv.Name, "-"+ns+"-") {
				addVol(pv.Name)
			}
		}
	}
	if err := cli.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("删除 namespace %s 失败: %w", ns, err)
	}
	// 等待命名空间真正删掉（最多 5 分钟），期间不动 PV，避免 pod 还在挂载。
	// 每 5 轮清一次 PVC 的 pvc-protection finalizer：不清的话命名空间会一直卡在 Terminating。
	for i := 0; i < 150; i++ {
		if _, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err != nil && k8serrors.IsNotFound(err) {
			break
		}
		if i%5 == 0 {
			if pvcs, err := cli.CoreV1().PersistentVolumeClaims(ns).List(ctx, metav1.ListOptions{}); err == nil {
				for _, pvc := range pvcs.Items {
					for _, f := range pvc.Finalizers {
						if f == "kubernetes.io/pvc-protection" {
							pvc.Finalizers = nil
							_, _ = cli.CoreV1().PersistentVolumeClaims(ns).Update(ctx, &pvc, metav1.UpdateOptions{})
							break
						}
					}
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
	// 5 分钟还没删掉：把命名空间的 kubernetes finalizer 也强制摘掉，避免永久 Terminating
	if cur, err := cli.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); err == nil && len(cur.Spec.Finalizers) > 0 {
		cur.Spec.Finalizers = nil
		_, _ = cli.CoreV1().Namespaces().Update(ctx, cur, metav1.UpdateOptions{})
	}
	// 清理 PV 与对应的 Longhorn 卷（Local/Longhorn 两种都按 volumeHandle/hostPath 兜底删），
	// 同时清掉 local/hostPath PV 在节点上的宿主目录（/data/...），避免删完 PV 后数据变孤儿。
	for _, pvName := range vols {
		pv, err := cli.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		if err != nil {
			continue
		}
		if h := pv.Spec.CSI; h != nil && h.VolumeHandle != "" {
			_ = deleteLonghornVolume(ctx, cs, h.VolumeHandle)
		}
		// hostPath / local 两种 PV 都指向节点上的 /data/... 目录
		hostPath := ""
		if pv.Spec.HostPath != nil {
			hostPath = pv.Spec.HostPath.Path
		} else if pv.Spec.Local != nil {
			hostPath = pv.Spec.Local.Path
		}
		if hostPath != "" {
			_ = cleanupNodeDir(ctx, cs, hostPath)
		}
		_ = cli.CoreV1().PersistentVolumes().Delete(ctx, pvName, metav1.DeleteOptions{})
	}
	// 兜底清一遍组件目录（PV 被手工删过、或预建未挂载的目录）
	cleanupEnvDirs(ctx, cs, ns)
	// 上面按命名空间删目录时会把「预建但还没被 Pod 用上」的空副本目录一起带走，
	// 这里按当前数据库类型把每节点全副本目录重新补齐（对齐现网 /data 结构）。
	ensureMiddlewareDataDirs(ctx, cs, log, detectMiddlewareDB(ctx, cs))
	// 业务库在 middleware 的 TiDB/MySQL 里，命名空间删完再清，避免应用还在写
	if dropDB {
		if err := DropBusinessDatabases(ctx, cs, log); err != nil {
			return err
		}
	}
	return nil
}

// cleanupNodeDir 在 PV 所在节点上删掉宿主目录：起一个一次性 Job 把 /data 挂进去执行 rm -rf。
// 只允许清理 /data/ 下的路径，避免误删。
func cleanupNodeDir(ctx context.Context, cs *cluster.ClientSet, hostPath string) error {
	p := strings.TrimSpace(hostPath)
	if !strings.HasPrefix(p, "/data/") || strings.Contains(p, "..") {
		return fmt.Errorf("拒绝清理非 /data 下路径: %s", p)
	}
	rel := strings.TrimPrefix(p, "/data/")
	cli := cs.K8sClient.ClientSet
	// 找到路径所在节点：遍历 PV 的 nodeAffinity 不可靠（这里按路径名匹配节点名兜底）。
	// 直接用 hostPath /data 挂载 + 删除相对路径，Job 由 hostPath 所在节点调度；
	// 用 nodeAffinity 保证只在任意一个节点跑（/data 是三节点共有的同名目录，
	// 但每个节点的目录独立，所以必须对每个 Ready 节点各跑一次）。
	nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	name := "cleanup-" + strings.ToLower(slugLabel(strings.ReplaceAll(rel, "/", "-")))
	if len(name) > 60 {
		name = name[:60]
	}
	for _, n := range nodes.Items {
		jobName := name + "-" + n.Name
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "kube-system"},
			Spec: batchv1.JobSpec{
				TTLSecondsAfterFinished: ptrInt32(60),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector:  map[string]string{"kubernetes.io/hostname": n.Name},
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{{
							Name:    "cleanup",
							Image:   CentralRegistry + "/kubesphereio/busybox:latest",
							Command: []string{"sh", "-c", "rm -rf /hostdata/" + rel + " && echo cleaned"},
							VolumeMounts: []corev1.VolumeMount{{
								Name: "hostdata", MountPath: "/hostdata",
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: "hostdata",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
							},
						}},
					},
				},
			},
		}
		_, _ = cli.BatchV1().Jobs("kube-system").Create(ctx, job, metav1.CreateOptions{})
	}
	return nil
}

func ptrInt32(v int32) *int32 { return &v }

// middlewareDataDirs 是现网 /data 下每个组件要预建的目录（与 k8s-deploy 的 mkdirs 一致）：
// 每台节点都建全量副本目录，Pod 落在哪台都能直接挂载，外部巡检看到的 /data 结构也一致。
// middlewareDataDirs 返回该数据库类型下每台节点应预建的目录（全副本集，对齐现网 /data 结构）。
// 每台节点都要有 0/1/2 三个副本目录，Pod 落到哪台都能直接挂；用不到的数据库组件不建。
func middlewareDataDirs(dbType string) []string {
	dirs := []string{
		"/data/elasticsearch/elasticsearch-0", "/data/elasticsearch/elasticsearch-1", "/data/elasticsearch/elasticsearch-2",
		"/data/tdengine/tdengine-0/data", "/data/tdengine/tdengine-1/data", "/data/tdengine/tdengine-2/data",
		"/data/tdengine/tdengine-0/log", "/data/tdengine/tdengine-1/log", "/data/tdengine/tdengine-2/log",
		"/data/kafka/kraft-controller-0", "/data/kafka/kraft-controller-1", "/data/kafka/kraft-controller-2",
		"/data/kafka/broker-0/data", "/data/kafka/broker-1/data", "/data/kafka/broker-2/data",
		"/data/redis/redis-pv-bitnami-0", "/data/redis/redis-pv-bitnami-1", "/data/redis/redis-pv-bitnami-2",
	}
	if dbType == "mysql" {
		return append(dirs,
			"/data/mysql/mysql-0", "/data/mysql/mysql-1", "/data/mysql/mysql-2")
	}
	return append(dirs,
		"/data/tidb/pd-0", "/data/tidb/pd-1", "/data/tidb/pd-2",
		"/data/tidb/tikv-0", "/data/tidb/tikv-1", "/data/tidb/tikv-2")
}

// middlewareDBTypeFromSteps 从模板步骤推断数据库类型（内置步骤 middleware-mysql 的 db 参数），默认 tidb。
func middlewareDBTypeFromSteps(steps []model.TemplateStep) string {
	for _, s := range steps {
		if s.Builtin == "middleware-mysql" {
			if s.Params["db"] == "mysql" {
				return "mysql"
			}
			return "tidb"
		}
	}
	return "tidb"
}

// detectMiddlewareDB 按集群里实际存在的 Service 判断数据库类型（默认 tidb）。
func detectMiddlewareDB(ctx context.Context, cs *cluster.ClientSet) string {
	cli := cs.K8sClient.ClientSet
	if _, err := cli.CoreV1().Services("middleware").Get(ctx, "tidb-tidb", metav1.GetOptions{}); err == nil {
		return "tidb"
	}
	if _, err := cli.CoreV1().Services("middleware").Get(ctx, "mysql-mysql", metav1.GetOptions{}); err == nil {
		return "mysql"
	}
	return "tidb"
}

// ensureMiddlewareDataDirs 在每台节点预建中间件数据目录并放开权限（对齐现网 mkdirs）。
// 未使用的数据库组件只清空目录（有数据则保留），避免 TiDB 环境里残留空的 /data/mysql。
func ensureMiddlewareDataDirs(ctx context.Context, cs *cluster.ClientSet, log io.Writer, dbType string) {
	cli := cs.K8sClient.ClientSet
	nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	if dbType != "mysql" {
		dbType = "tidb"
	}
	paths := make([]string, 0, len(middlewareDataDirs(dbType)))
	for _, p := range middlewareDataDirs(dbType) {
		paths = append(paths, "/hostdata"+strings.TrimPrefix(p, "/data"))
	}
	// 未使用的数据库组件：只删空目录，有数据就留着（避免误删切库前的数据）
	unused := "mysql"
	if dbType == "mysql" {
		unused = "tidb"
	}
	script := "mkdir -p " + strings.Join(paths, " ") +
		" && chmod -R 777 /hostdata/mysql /hostdata/elasticsearch /hostdata/tdengine /hostdata/kafka /hostdata/redis /hostdata/tidb 2>/dev/null" +
		" ; find /hostdata/" + unused + " -mindepth 1 -maxdepth 2 -type d -empty -delete 2>/dev/null" +
		" ; rmdir /hostdata/" + unused + " 2>/dev/null" +
		" ; echo ok"
	for _, n := range nodes.Items {
		jobName := "mw-dirs-" + strings.ToLower(slugLabel(n.Name))
		if len(jobName) > 60 {
			jobName = jobName[:60]
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "kube-system"},
			Spec: batchv1.JobSpec{
				TTLSecondsAfterFinished: ptrInt32(60),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector:  map[string]string{"kubernetes.io/hostname": n.Name},
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{{
							Name:    "mkdirs",
							Image:   CentralRegistry + "/kubesphereio/busybox:latest",
							Command: []string{"sh", "-c", script},
							VolumeMounts: []corev1.VolumeMount{{
								Name: "hostdata", MountPath: "/hostdata",
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: "hostdata",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
							},
						}},
					},
				},
			},
		}
		if _, err := cli.BatchV1().Jobs("kube-system").Create(ctx, job, metav1.CreateOptions{}); err != nil {
			if !k8serrors.IsAlreadyExists(err) {
				logf(log, "  [警告] 预建中间件目录失败（%s）: %v", n.Name, err)
			}
		}
	}
	logf(log, "  已预建中间件数据目录（每节点 %d 个，对齐现网 /data 布局）", len(paths))
}

// cleanPartialMySQLDataDirs 清掉「上次没初始化完」的 mysql 数据目录：
// 目录非空但没有 mysql 系统库时，mysqld 会报
// `--initialize specified but the data directory has files in it` 起不来；
// 有 mysql 子目录的说明是真数据，一律不动。
func cleanPartialMySQLDataDirs(ctx context.Context, cs *cluster.ClientSet, log io.Writer) {
	cli := cs.K8sClient.ClientSet
	// 只在「还没有 KubeBlocks MySQL 集群」时清理：已有集群时目录里就是真实数据，
	// 而且清理 Job 会和新起的 mysqld 抢同一个目录（实测把正在初始化的副本清掉 → CrashLoop）。
	if clusterExists(ctx, cs, "mysql-mysql") {
		return
	}
	nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	// KubeBlocks 的 mysql 镜像把 datadir 放在 <PV>/data 下（<PV>/data/mysql 是系统库），
	// 所以「有真实数据」的判据是 data/mysql + data/ibdata1 都在；只有脚手架（log/binlog/temp）
	// 或初始化到一半的残缺 data 目录都要清掉，否则 mysqld 会报
	// `--initialize specified but the data directory has files in it` 起不来。
	script := `for i in 0 1 2; do
  d=/hostdata/mysql/mysql-$i
  [ -d "$d" ] || continue
  if [ -d "$d/data/mysql" ] && [ -f "$d/data/ibdata1" ]; then continue; fi
  [ -z "$(ls -A "$d" 2>/dev/null)" ] && continue
  rm -rf "$d"/* "$d"/.[!.]* 2>/dev/null
  echo "cleared $d"
done; echo done`
	for _, n := range nodes.Items {
		name := "mysql-clean-" + slugLabel(n.Name)
		if len(name) > 60 {
			name = name[:60]
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: strings.ToLower(name), Namespace: "kube-system"},
			Spec: batchv1.JobSpec{
				TTLSecondsAfterFinished: ptrInt32(60),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector:  map[string]string{"kubernetes.io/hostname": n.Name},
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{{
							Name:    "clean",
							Image:   CentralRegistry + "/kubesphereio/busybox:latest",
							Command: []string{"sh", "-c", script},
							VolumeMounts: []corev1.VolumeMount{{
								Name: "hostdata", MountPath: "/hostdata",
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: "hostdata",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
							},
						}},
					},
				},
			},
		}
		if _, err := cli.BatchV1().Jobs("kube-system").Create(ctx, job, metav1.CreateOptions{}); err != nil {
			if !k8serrors.IsAlreadyExists(err) {
				logf(log, "  [警告] 清理半成品 mysql 数据目录失败（%s）: %v", n.Name, err)
			}
		}
	}
	// 必须等清理跑完再继续：否则 Job 会和刚起来的 mysqld 抢同一个数据目录，
	// 把正在初始化的副本清掉，表现为 CrashLoop + "--initialize ... files in it"。
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		pending := false
		for _, n := range nodes.Items {
			name := strings.ToLower("mysql-clean-" + slugLabel(n.Name))
			if len(name) > 60 {
				name = name[:60]
			}
			j, err := cli.BatchV1().Jobs("kube-system").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			if j.Status.Succeeded == 0 && j.Status.Failed == 0 {
				pending = true
			}
		}
		if !pending {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// clusterExists 判断 KubeBlocks 的 Cluster CR 是否已存在（GVR: apps.kubeblocks.io/v1）。
func clusterExists(ctx context.Context, cs *cluster.ClientSet, name string) bool {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return false
	}
	gvr := schema.GroupVersionResource{Group: "apps.kubeblocks.io", Version: "v1", Resource: "clusters"}
	_, err = dyn.Resource(gvr).Namespace("middleware").Get(ctx, name, metav1.GetOptions{})
	return err == nil
}

// ensureKafkaDataDirs 在每个节点预建 kafka 的 hostPath 目录并放开写权限。
// chart 用的是 hostPath PV，目录由 kubelet 以 root 创建，kafka 容器以 1001 运行，
// 权限不对会直接 failed: mkdir /bitnami/kafka/config: Permission denied。
func ensureKafkaDataDirs(ctx context.Context, cs *cluster.ClientSet, log io.Writer) {
	cli := cs.K8sClient.ClientSet
	nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	for _, n := range nodes.Items {
		// 与现网 /data 布局一致：kraft-controller-<i>、broker-<i>/data（i 为节点排序后的序号）
		idx := 0
		for _, other := range nodes.Items {
			if other.Name < n.Name {
				idx++
			}
		}
		script := fmt.Sprintf(
			"mkdir -p /hostdata/kraft-controller-%[1]d /hostdata/broker-%[1]d/data && "+
				"chmod 777 /hostdata/kraft-controller-%[1]d /hostdata/broker-%[1]d /hostdata/broker-%[1]d/data && echo ok", idx)
		jobName := "kafka-dirs-" + strings.ToLower(slugLabel(n.Name))
		if len(jobName) > 60 {
			jobName = jobName[:60]
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "kube-system"},
			Spec: batchv1.JobSpec{
				TTLSecondsAfterFinished: ptrInt32(60),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector:  map[string]string{"kubernetes.io/hostname": n.Name},
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{{
							Name:    "mkdir",
							Image:   CentralRegistry + "/kubesphereio/busybox:latest",
							Command: []string{"sh", "-c", script},
							VolumeMounts: []corev1.VolumeMount{{
								Name: "hostdata", MountPath: "/hostdata",
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: "hostdata",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/data/kafka"},
							},
						}},
					},
				},
			},
		}
		if _, err := cli.BatchV1().Jobs("kube-system").Create(ctx, job, metav1.CreateOptions{}); err != nil {
			if !k8serrors.IsAlreadyExists(err) {
				logf(log, "  [警告] 预建 kafka 数据目录失败（%s）: %v", n.Name, err)
			}
		}
	}
}

// cleanupLegacyKafkaPVs 删掉老版本 chart 建的 local: 类型 PV（kafka-*-data-*），
// 让新 chart 用 hostPath 重建。PV 的 volume source 不可变，同名 PV 不删就永远挂在旧语义上：
// local 要求节点目录预先存在，实际会报 MountVolume.NewMounter ... path does not exist。
func cleanupLegacyKafkaPVs(ctx context.Context, cs *cluster.ClientSet, log io.Writer) {
	cli := cs.K8sClient.ClientSet.CoreV1()
	pvs, err := cli.PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	for _, pv := range pvs.Items {
		if pv.Spec.Local == nil {
			continue
		}
		if !strings.HasPrefix(pv.Name, "kafka-controller-data-") && !strings.HasPrefix(pv.Name, "kafka-broker-data-") {
			continue
		}
		if err := cli.PersistentVolumes().Delete(ctx, pv.Name, metav1.DeleteOptions{}); err != nil {
			logf(log, "  [警告] 删除旧 kafka PV %s 失败: %v", pv.Name, err)
			continue
		}
		logf(log, "  删除旧 kafka PV（local → hostPath）：%s", pv.Name)
	}
}

// cleanupEnvDirs 按组件清一遍 /data/<comp>/<ns>：PV 和 PVC 都删掉后目录仍可能残留
// （例如 PV 被手工删除、或预建 PV 从未被挂载），统一兜底清一次。
func cleanupEnvDirs(ctx context.Context, cs *cluster.ClientSet, ns string) {
	comps := []string{"elasticsearch", "redis", "mysql", "tdengine", "tdengine-data", "tdengine-log", "kafka", "tidb"}
	paths := make([]string, 0, len(comps))
	for _, c := range comps {
		paths = append(paths, "/hostdata/"+c+"/"+ns)
	}
	// pess 的 administration chart 把 unix socket 与备份目录挂在宿主机 /data/cnit 上，
	// 不在组件目录里，卸载时要单独清掉，否则 /data 下会一直留一个 cnit。
	if strings.HasPrefix(ns, "pess") {
		paths = append(paths, "/hostdata/cnit")
	}
	cli := cs.K8sClient.ClientSet
	nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	// 旧布局残留：/data/<comp>/<节点名>（早期按节点摊目录）、/data/tdengine/{data,log}（0.1.2 之前 chart 的挂载点）、
	// /data/tdengine-data|log 两个历史根目录。节点名目录与根目录只在为空时删（rmdir），
	// 最后再清一遍各组件下的空目录（历史环境留下的空脚手架，如 probe-mw/node2），有数据的目录不动。
	rmdirs := []string{"/hostdata/tdengine-data", "/hostdata/tdengine-log"}
	for _, n := range nodes.Items {
		for _, c := range comps {
			rmdirs = append(rmdirs, "/hostdata/"+c+"/"+n.Name)
		}
	}
	script := "rm -rf " + strings.Join(paths, " ") + " /hostdata/tdengine/data /hostdata/tdengine/log" +
		"; rmdir " + strings.Join(rmdirs, " ") + " 2>/dev/null" +
		"; echo cleaned"
	for _, n := range nodes.Items {
		jobName := "cleanup-env-" + strings.ToLower(slugLabel(ns)) + "-" + n.Name
		if len(jobName) > 60 {
			jobName = jobName[:60]
		}
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "kube-system"},
			Spec: batchv1.JobSpec{
				TTLSecondsAfterFinished: ptrInt32(60),
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						NodeSelector:  map[string]string{"kubernetes.io/hostname": n.Name},
						RestartPolicy: corev1.RestartPolicyNever,
						Containers: []corev1.Container{{
							Name:    "cleanup",
							Image:   CentralRegistry + "/kubesphereio/busybox:latest",
							Command: []string{"sh", "-c", script},
							VolumeMounts: []corev1.VolumeMount{{
								Name: "hostdata", MountPath: "/hostdata",
							}},
						}},
						Volumes: []corev1.Volume{{
							Name: "hostdata",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
							},
						}},
					},
				},
			},
		}
		_, _ = cli.BatchV1().Jobs("kube-system").Create(ctx, job, metav1.CreateOptions{})
	}
}

// deleteLonghornVolume 尽力删除 Longhorn 卷（CR 不在或已删都视为成功）。
func deleteLonghornVolume(ctx context.Context, cs *cluster.ClientSet, name string) error {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return err
	}
	gvr := schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	return dyn.Resource(gvr).Namespace("longhorn-system").Delete(ctx, name, metav1.DeleteOptions{})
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
	// Windows 上维护的 YAML 可能是 CRLF，先统一成 LF，否则 "\n---\n" 切不开多文档
	yamls = strings.ReplaceAll(yamls, "\r\n", "\n")
	dec := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
	for _, doc := range strings.Split(yamls, "\n---\n") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		obj := &unstructured.Unstructured{}
		if _, _, err := dec.Decode([]byte(doc), nil, obj); err != nil {
			// 纯注释/空文档（"---\n# xx\n---"）decode 会报 Kind 缺失，直接跳过
			if strings.Contains(err.Error(), "Kind") && strings.Contains(err.Error(), "missing") {
				continue
			}
			return fmt.Errorf("解析 YAML 失败: %w", err)
		}
		if obj.GetKind() == "" {
			continue
		}
		if obj.GetNamespace() == "" {
			obj.SetNamespace(ns)
		}
		gvr := gvrFor(obj)
		applyOpts := metav1.ApplyOptions{FieldManager: "clusterone", Force: true}
		var err error
		// 集群级资源不能带 namespace 路径，否则会拼出 namespaces/x/namespaces/y 这种非法路径
		if clusterScopedKind(obj.GetKind()) {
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

// clusterScopedKind 判断是否集群级资源（apply 时不能带 namespace）。
func clusterScopedKind(kind string) bool {
	switch kind {
	case "Namespace", "ClusterRole", "ClusterRoleBinding", "CustomResourceDefinition",
		"PriorityClass", "StorageClass", "PersistentVolume", "Node", "IngressClass",
		"MutatingWebhookConfiguration", "ValidatingWebhookConfiguration", "APIService",
		// KubeBlocks 的集群级 CR
		"Addon", "ComponentDefinition", "ClusterDefinition", "ComponentVersion",
		"Configuration", "ConfigurationConstraint", "BackupRepo", "StorageProvider":
		return true
	}
	return false
}

// gvrFor 根据 kind 推断 GVR（内置模板只用少数几种资源）。
func gvrFor(obj *unstructured.Unstructured) schema.GroupVersionResource {
	gv := obj.GroupVersionKind().GroupVersion()
	switch obj.GetKind() {
	case "CustomResourceDefinition":
		return gv.WithResource("customresourcedefinitions")
	case "PriorityClass":
		return gv.WithResource("priorityclasses")
	case "StorageClass":
		return gv.WithResource("storageclasses")
	case "IngressClass":
		return gv.WithResource("ingressclasses")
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
	// Prometheus / PrometheusRule 等 -us 结尾的 kind 不是简单加 s：
	// Prometheus → prometheuses（不是 prometheuss），否则 apply 报
	// "the server could not find the requested resource"（实测踩过）。
	case "Prometheus":
		return gv.WithResource("prometheuses")
	case "PrometheusRule":
		return gv.WithResource("prometheusrules")
	default:
		return gv.WithResource(strings.ToLower(obj.GetKind()) + "s")
	}
}

// waitForCRDDiscovery 等 CRD 真正出现在 API discovery 里再 apply 同 chart 的 CR：
// 只 sleep 固定 3 秒不够，kube-prometheus-stack 会报 "the server could not find the
// requested resource"（实测 alertmanager/prometheus CR 都是这样）。最多等 2 分钟，
// 拿不到也不报错（后续 apply 还有自己的重试）。
func waitForCRDDiscovery(ctx context.Context, cs *cluster.ClientSet, yamls string) {
	var groups []string
	for _, doc := range strings.Split(yamls, "\n---\n") {
		obj := &unstructured.Unstructured{}
		dec := yaml.NewDecodingSerializer(unstructured.UnstructuredJSONScheme)
		if _, _, err := dec.Decode([]byte(doc), nil, obj); err != nil {
			continue
		}
		if gv := obj.GroupVersionKind().GroupVersion().String(); gv != "" {
			groups = append(groups, gv)
		}
	}
	if len(groups) == 0 {
		return
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		all := true
		for _, gv := range groups {
			if _, err := cs.K8sClient.ClientSet.Discovery().ServerResourcesForGroupVersion(gv); err != nil {
				all = false
				break
			}
		}
		if all || time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// installChart 从中心仓 OCI 拉取 chart 并 helm 安装（模板内 registry/namespace 重写）。
// chartVersion 是 chart 的 OCI tag（为空表示最新）；imageVersion 是要写入 image.tag 的镜像版本。
func installChart(ctx context.Context, cs *cluster.ClientSet, ns, release, project, chartName, chartVersion, imageVersion, imageRepo string, log io.Writer) error {
	manifest, err := renderChart(ctx, cs, ns, release, project, chartName, chartVersion, imageVersion, imageRepo, log)
	if err != nil {
		return err
	}
	normal, hooks := splitHookDocs(stripNodePorts(manifest))
	// CRD 必须先落地，否则同 chart 里依赖这些 CRD 的 CR（如 kubeblocks 的 addon）会 apply 失败
	crds, rest := splitCRDDocs(normal)
	if isIsolatedEnv(ctx) {
		// 单副本隔离环境统一 Recreate：滚动更新会短暂起两个 Pod，auth 这类服务启动时
		// 两实例同时跑 DB 迁移会撞 Duplicate entry，直接起不来。
		rest = withRecreateStrategy(rest)
	}
	if strings.TrimSpace(crds) != "" {
		if err := applyManifests(ctx, cs, ns, crds); err != nil {
			return fmt.Errorf("apply %s CRD 失败: %w", release, err)
		}
		waitForCRDDiscovery(ctx, cs, crds)
	}
	// CRD 注册到 API server 生效有延迟（kube-prometheus-stack 的 alertmanager/prometheus
	// CR 就曾因此在 CRD 刚 apply 完时报 "the server could not find the requested resource"）。
	// 这类错误带重试，最多等 2 分钟；其它错误（如 nodePort 越界）不重试，走下面的兜底。
	var applyErr error
	for i := 0; i < 30; i++ {
		applyErr = applyManifests(ctx, cs, ns, rest)
		if applyErr == nil {
			break
		}
		if !strings.Contains(applyErr.Error(), "could not find the requested resource") {
			break
		}
		time.Sleep(4 * time.Second)
	}
	if applyErr != nil {
		// 集群的 node-port-range 可能不含 chart 写死的 nodePort（现网 80-40000 可以，
		// 默认 30000-32767 的集群不行）。这种情况退回「删掉 nodePort 让 K8s 自己分配」。
		if !strings.Contains(applyErr.Error(), "not in the valid range") {
			return fmt.Errorf("apply %s 失败: %w", release, applyErr)
		}
		rest = stripNodePortsForce(rest)
		if err2 := applyManifests(ctx, cs, ns, rest); err2 != nil {
			return fmt.Errorf("apply %s 失败: %w", release, err2)
		}
	}
	if strings.TrimSpace(hooks) != "" {
		// hook 资源（如 kubeblocks 的 addon）依赖同 chart 里的 CRD，CRD 落地需要时间，
		// 这里带重试 apply，避免 CRD 未注册就 apply hook 直接失败。
		var herr error
		for i := 0; i < 30; i++ {
			if herr = applyManifests(ctx, cs, ns, hooks); herr == nil {
				break
			}
			time.Sleep(4 * time.Second)
		}
		if herr != nil {
			return fmt.Errorf("apply %s hooks 失败: %w", release, herr)
		}
	}
	logf(log, "  ok %s/%s", project, chartName)
	return nil
}

// withRecreateStrategy 给清单里的每个 Deployment 补 strategy: Recreate（单副本隔离环境用）。
func withRecreateStrategy(manifest string) string {
	docs := strings.Split(manifest, "\n---\n")
	for i, d := range docs {
		if !strings.Contains(d, "kind: Deployment") || strings.Contains(d, "strategy:") {
			continue
		}
		lines := strings.Split(d, "\n")
		for j, l := range lines {
			if strings.TrimSpace(l) == "spec:" {
				lines = append(lines[:j+1], append([]string{"  strategy: {type: Recreate}"}, lines[j+1:]...)...)
				break
			}
		}
		docs[i] = strings.Join(lines, "\n")
	}
	return strings.Join(docs, "\n---\n")
}

// splitCRDDocs 把普通资源按 CustomResourceDefinition 与非 CRD 拆开，保证 CRD 先创建。
func splitCRDDocs(manifest string) (crds, rest string) {
	var c, r []string
	for _, doc := range strings.Split(manifest, "\n---\n") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		if strings.Contains(doc, "kind: CustomResourceDefinition") {
			c = append(c, doc)
			continue
		}
		r = append(r, doc)
	}
	return strings.Join(c, "\n---\n"), strings.Join(r, "\n---\n")
}

// splitHookDocs 把渲染结果按 helm hook 注解拆成「普通资源」和「hook 资源」两部分。
func splitHookDocs(manifest string) (normal, hooks string) {
	var n, h []string
	for _, doc := range strings.Split(manifest, "\n---\n") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		if strings.Contains(doc, "helm.sh/hook") {
			h = append(h, doc)
			continue
		}
		n = append(n, doc)
	}
	return strings.Join(n, "\n---\n"), strings.Join(h, "\n---\n")
}

// renderChartCRDs 取出 chart 及其子 chart 的 crds/ 目录下的 CRD 清单。
func renderChartCRDs(c *chart.Chart) string {
	if c == nil {
		return ""
	}
	var docs []string
	for _, crd := range c.CRDObjects() {
		if crd.File == nil || len(crd.File.Data) == 0 {
			continue
		}
		docs = append(docs, strings.TrimSpace(string(crd.File.Data)))
	}
	return strings.Join(docs, "\n---\n")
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
	rewriteChartRefsDeep(loaded, ns)

	cfg, err := helmutil.NewActionConfig(cs.K8sClient.Configuration, helmutil.StorageNamespace(ns))
	if err != nil {
		return "", nil, err
	}
	serviceValues := map[string]interface{}{"type": "ClusterIP"}
	// 对外访问的 web 服务保留 NodePort 和 chart 里写死的 nodePort
	// （现网 pess web-client=80/443、tbos web-remote=6080，集群 node-port-range 是 80-40000）；
	// kite 控制台在现网是 NodePort 30080，chart 只给 ClusterIP，这里一并放开。
	// 其余服务统一 ClusterIP：环境列表里的「访问地址」就是按 NodePort 拼出来的。
	keepNodePort := chartName == "web-client" || chartName == "web-remote" || chartName == "kite"
	if keepNodePort {
		serviceValues["type"] = "NodePort"
	}
	// chart 默认 Service 可能写死 nodePort（如 snmp-server 的 6850/161）；ClusterIP 不允许 nodePort，
	// 否则 apply 被拒（"may not be used when type is 'ClusterIP'"）。
	// 注意 helm -f 是深度合并：只删 key 会被 chart 默认值补回来，必须显式置 null 覆盖。
	// ports 既可能是数组（snmp-server），也可能是 map（web-client 的 http/https）。
	if svc, ok := loaded.Values["service"].(map[string]interface{}); ok && !keepNodePort {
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
	// 业务副本数：TBOS 与现网一致是双副本（chart 默认 1，deploy 侧靠 values 抬到 2）；
	// PESS 隔离环境单副本，其余保持 1。
	replicaCount := 1
	if project == "tbos" && !isIsolatedEnv(ctx) {
		replicaCount = 2
	}
	values := map[string]interface{}{
		"namespace": ns,
		// 部分 chart 的 Service 写死了非法 nodePort（web-client:80、collector-remote:27481、web-remote:6080 等），
		// 统一改成 ClusterIP，对外端口由 exposeServices 按 K8s 合法区间分配
		"service": serviceValues,
		// 目标环境要求所有服务单副本
		"replicaCount": replicaCount,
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
		// 隔离环境是单套环境：Kafka 只起 1 个 controller（combined），副本/ISR 都是 1。
		// 共享 middleware 仍按 3 节点现场（3 controller）下发。
		replicas, rf, minISR := 3, 3, 2
		// 单 controller 时 KRaft 必须显式给出 quorum voters 和固定 clusterId，
		// 否则 kafka 启动 NPE（raftManager() is null）。
		clusterID := ""
		quorumVoters := ""
		if isIsolatedEnv(ctx) {
			replicas, rf, minISR = 1, 1, 1
			clusterID = "MkU3OEVBNTcwNTJENDM2Qk"
			quorumVoters = fmt.Sprintf("0@kafka-kafka-controller-0.kafka-kafka-controller-headless.%s.svc.cluster.local:9093", ns)
		} else {
			// controller 和 broker 是两套 StatefulSet，各自 format 元数据日志；
			// clusterId 不显式给的话两边会各生成一个，broker 起来就报
			// INCONSISTENT_CLUSTER_ID。这里按命名空间生成固定值，两边共用。
			clusterID = kafkaClusterID(ns)
		}
		brokerReplicas := 0
		// 生产基线：controller / broker 分离（3 + 3），参数按 k8s-deploy 的现值来：
		// controller 1C/2Gi 请求、2C/4Gi 限制；broker 4C/8Gi 请求、8C/8Gi 限制。
		// 隔离环境资源小，仍然合并成 1 个 Pod。
		if !isIsolatedEnv(ctx) {
			brokerReplicas = 3
		}
		values["kafka"] = map[string]interface{}{
			"fullnameOverride": "kafka-kafka",
			"kraft": map[string]interface{}{
				"enabled":                true,
				"clusterId":              clusterID,
				"controllerQuorumVoters": quorumVoters,
			},
			"extraConfig": fmt.Sprintf("default.replication.factor=%d\n"+
				"offsets.topic.replication.factor=%d\n"+
				"transaction.state.log.replication.factor=%d\n"+
				"transaction.state.log.min.isr=%d\n"+
				"min.insync.replicas=%d\n"+
				"log.retention.hours=48\n"+
				"log.retention.bytes=5368709120\n"+
				"log.segment.bytes=1073741824\n"+
				"log.cleanup.policy=delete\n"+
				"allow.everyone.if.no.acl.found=true\n", rf, rf, rf, minISR, minISR),
			"controller": map[string]interface{}{
				"replicaCount": replicas,
				"minId":        0,
				// 共享中间件是 controller / broker 分离拓扑（和现网 KubeBlocks 时代一致）：
				// controller 只管元数据，业务流量走独立 broker；隔离环境单节点仍然合并成 1 个 Pod。
				"controllerOnly": !isIsolatedEnv(ctx),
				"extraConfig":    "metadata.log.dir=/bitnami/kafka/metadata\n",
				"persistence": map[string]interface{}{
					"enabled":      true,
					"storageClass": LocalStorageClassName("kafka"),
					"mountPath":    "/bitnami/kafka",
					"size":         "12Gi",
				},
				"logPersistence": map[string]interface{}{"enabled": false},
				"resources": map[string]interface{}{
					// 生产基线（k8s-deploy kafka-cluster.yaml）：controller 1C/2Gi 请求、2C/4Gi 限制
					"requests": map[string]interface{}{"cpu": "1", "memory": "2Gi"},
					"limits":   map[string]interface{}{"cpu": "2", "memory": "4Gi"},
				},
			},
			"broker": map[string]interface{}{
				"replicaCount": brokerReplicas,
				"minId":        100,
				"persistence": map[string]interface{}{
					"enabled":      true,
					"storageClass": LocalStorageClassName("kafka"),
					"mountPath":    "/bitnami/kafka",
					"size":         "11Gi",
				},
				"logPersistence": map[string]interface{}{"enabled": false},
				"resources": map[string]interface{}{
					// 生产基线：broker 4C/8Gi 请求、8C/8Gi 限制
					"requests": map[string]interface{}{"cpu": "4", "memory": "8Gi"},
					"limits":   map[string]interface{}{"cpu": "8", "memory": "8Gi"},
				},
			},
		}
	}
	// 中间件组件统一走 Harbor chart（与 deploy 侧同源）：副本数、单节点、PV 由这里按形态给值。
	// 静态 PV 由 ClusterOne 建（ensureLocalPVs），所以 chart 侧的 placement PV 全部关掉。
	if project == "middleware" {
		isolated := isIsolatedEnv(ctx)
		replicas := 3
		if isolated {
			replicas = 1
		}
		switch chartName {
		case "elasticsearch":
			values["replicas"] = replicas
			values["singleNode"] = isolated
			values["persistence"] = map[string]interface{}{
				"createPVs": false, "storageClass": LocalStorageClassName("elasticsearch"), "size": "10Gi",
			}
		case "tdengine":
			values["replicas"] = replicas
			values["persistence"] = map[string]interface{}{
				"createPVs": false, "storageClass": LocalStorageClassName("tdengine"),
				"dataSize": "10Gi", "logSize": "10Gi",
			}
		case "mysql":
			values["replicas"] = 1
			values["persistence"] = map[string]interface{}{
				"storageClass": LocalStorageClassName("mysql"), "size": "10Gi",
			}
		case "redis":
			// 组件专属存储类：redis 的 2Gi PV 不能被别的组件抢绑
			redisPersist := map[string]interface{}{
				"enabled": true, "storageClass": LocalStorageClassName("redis"), "size": "2Gi",
			}
			values["master"] = map[string]interface{}{"persistence": redisPersist}
			values["replica"] = map[string]interface{}{"persistence": redisPersist}
			if isolated {
				values["replica"] = map[string]interface{}{
					"replicaCount": 1,
					"persistence":  redisPersist,
				}
				values["sentinel"] = map[string]interface{}{"quorum": 1}
			}
		}
		// 按节点容量规划资源（移植自 k8s-deploy/internal/rsplan）：
		// requests 随 scale 缩放、limits 至少 2×requests，ES/Kafka 的堆跟着 limits 走。
		if plan := planMiddlewareResources(ctx, cs); plan != nil {
			apply := func(comp, block string) (mwRes, mwRes, bool) {
				key := mwKey(comp, block)
				r, ok1 := plan.bySpec[key]
				l, ok2 := plan.lim[key]
				return r, l, ok1 && ok2
			}
			switch chartName {
			case "elasticsearch":
				if r, l, ok := apply("elasticsearch", ""); ok {
					values["resources"] = planResourcesValues(r, l)
					h := heapMiB(l.mem, 512, 4096)
					values["javaOpts"] = fmt.Sprintf("-Xms%dm -Xmx%dm", h, h)
				}
			case "tdengine":
				if r, l, ok := apply("tdengine", ""); ok {
					values["resources"] = planResourcesValues(r, l)
				}
			case "kafka":
				kv, _ := values["kafka"].(map[string]interface{})
				if kv != nil {
					if r, l, ok := apply("kafka", "controller"); ok {
						if c, _ := kv["controller"].(map[string]interface{}); c != nil {
							c["resources"] = planResourcesValues(r, l)
							h := heapMiB(l.mem, 256, 1536)
							c["heapOpts"] = fmt.Sprintf("-Xmx%dm -Xms%dm", h, h)
						}
					}
					if r, l, ok := apply("kafka", "broker"); ok {
						if b, _ := kv["broker"].(map[string]interface{}); b != nil {
							b["resources"] = planResourcesValues(r, l)
							h := heapMiB(l.mem, 256, 1536)
							b["heapOpts"] = fmt.Sprintf("-Xmx%dm -Xms%dm", h, h)
						}
					}
				}
			case "redis":
				if r, l, ok := apply("redis", "master"); ok {
					if m, _ := values["master"].(map[string]interface{}); m != nil {
						m["resources"] = planResourcesValues(r, l)
					}
				}
				if r, l, ok := apply("redis", "replica"); ok {
					if m, _ := values["replica"].(map[string]interface{}); m != nil {
						m["resources"] = planResourcesValues(r, l)
					}
				}
			}
			logf(log, "  资源规划：scale=%.2f（按节点容量自动缩档）", plan.scale)
		}
	}
	// 业务（pess/tbos）的中间件地址统一用环境变量注入：
	// 隔离环境指向同命名空间的中间件，共享中间件模式指向 middleware 命名空间。
	if project == "pess" || project == "tbos" {
		env := serviceEnv(isIsolatedEnv(ctx))
		// 数据库可能是 MySQL（mysql-mysql:3306）也可能是 TiDB（tidb-tidb:4000），按现场实际存在的 Service 选
		env["MYSQL_ADDR"] = datastoreAddr(ctx, cs, ns, isIsolatedEnv(ctx))
		mergeChartEnv(values, loaded.Values["env"], env)
		// pess 系 chart 的真正数据源是挂载的 conf.yaml（来自 common-config 子 chart），
		// 只注入环境变量没用：ch 里的 host 默认是 <svc>.pess.svc.cluster.local，
		// 共享中间件模式下必须改到 middleware 命名空间，否则业务一直连本 ns 的 mysql/redis。
		values["common-config"] = businessCommonConfig(ctx, cs, ns)
	}
	// 有的 chart（如 tidb）把 replicas 定义成 map（replicas.pd/tikv/tidb），
	// 统一塞 replicas: 1 会让模板渲染直接失败，这种情况不覆盖。
	if _, isMap := loaded.Values["replicas"].(map[string]interface{}); !isMap {
		values["replicas"] = 1
	}
	// 中间件 chart 的副本数要盖掉上面的「统一 1 副本」默认值：
	// 共享形态 ES/TDengine 是 3 副本（隔离形态保持 1）。
	if project == "middleware" && (chartName == "elasticsearch" || chartName == "tdengine") && !isIsolatedEnv(ctx) {
		values["replicas"] = 3
	}
	imageValues := map[string]interface{}{}
	// administration chart 的默认镜像仓库是宿主机本地 registry.cnit.local（不可用），
	// 且需要 middleware 命名空间（其内建 Role 指向该 ns）。
	// 镜像已从 admin-cluster 合并进 administration，仓库名与 chart 名一致。
	if imageRepo == "" && chartName == "administration" {
		imageRepo = CentralRegistry + "/pess/administration"
		if isIsolatedEnv(ctx) {
			// 隔离形态：备份用的 Role 应该落在环境自己的命名空间里，
			// 不再像共享形态那样去建一个空的 middleware 命名空间。
			bc, _ := values["clusterBackup"].(map[string]interface{})
			if bc == nil {
				bc = map[string]interface{}{}
			}
			bc["mysqlNamespace"] = ns
			values["clusterBackup"] = bc
		} else if !isReadOnlyRender(ctx) {
			// 只渲染（plan / export-manifest）时不能建命名空间，否则只读接口会改集群状态
			_ = createNamespace(ctx, cs, "middleware")
		}
	}
	if imageRepo != "" {
		if idx := strings.LastIndex(imageRepo, "/"); idx > 0 {
			imageValues["registry"] = imageRepo[:idx]
			imageValues["repository"] = imageRepo[idx+1:]
		} else {
			// 只给了仓库域名（如 192.168.173.21）：覆盖 registry，repository 保留 chart 默认
			imageValues["registry"] = imageRepo
		}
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
	if chartName == "kite" {
		// 集群内控制台的镜像仓地址：不注入就会落到代码默认值 127.0.0.1，
		// 镜像仓页面、Helm 弹窗预填、模板下发全部指错。
		// 离线包导出时 values 里的中心仓地址会被改写成节点本地仓（registry.cnit.local:5000）。
		values["extraEnvs"] = appendChartEnv(loaded.Values["extraEnvs"], "REGISTRY_URL", "http://"+CentralRegistry)
	}
	if project == "middleware" && chartName == "kube-prometheus-stack" {
		// 复用 k8s-deploy 的 values（镜像仓/存储/保留期都在里面），否则 chart 默认镜像
		// 全是 quay.io/registry.k8s.io，内网拉不到。
		var pv map[string]interface{}
		if err := sigsyaml.Unmarshal([]byte(kubePrometheusStackValues), &pv); err == nil {
			// values 里写的是离线节点本地仓 registry.cnit.local:5000，下发到当前集群
			// 要改走中心仓（与 chart 模板的 rewriteManifest 同一套规则）
			pv = rewriteMap(pv, ns).(map[string]interface{})
			values = mergeMaps(pv, values)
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
	manifest := rel.Manifest
	// helm template（DryRunClient）不输出 chart 的 crds/ 目录（helm install 才装），
	// kube-prometheus-stack 的 CRD 在子 chart charts/crds/crds 下，渲染结果里 0 个 CRD；
	// 这里把 chart（含子 chart）的 CRD 补到 manifest 前面，splitCRDDocs 会先 apply 它们。
	if crds := renderChartCRDs(loaded); crds != "" {
		manifest = crds + "\n---\n" + manifest
	}
	if chartName == "administration" {
		// administration 的模板只用 image.repository 拼镜像（忽略 registry），渲染出来是
		// `image: "administration:<tag>"`，节点会当 docker.io/library/administration 去拉；
		// 这里按渲染结果兜底补中心仓前缀（连引号一起匹配，避免留下半个引号）。
		re := regexp.MustCompile(`image:\s*"?administration:([^"\s]+)"?`)
		manifest = re.ReplaceAllString(manifest, "image: "+CentralRegistry+"/pess/administration:$1")
	}
	if project == "middleware" && chartName == "redis" {
		// 共享中间件的 redis chart（deploy 仓库 redis-bitnami）里有两处写死：
		//   1) sentinel-alias-svc.yaml 的 namespace: middleware —— 隔离环境会建错命名空间；
		//   2) chart 不建 `redis` 这个 Service —— 哨兵容器靠它解析主库，业务也直连它。
		// 渲染后统一修正，chart 本身保持和 deploy 侧一致（不做本地改动）。
		manifest = strings.ReplaceAll(manifest, "namespace: middleware", "namespace: "+ns)
		manifest = appendRedisService(manifest, ns)
	}
	if chartName == "kite" {
		// chart 只给 ClusterIP、也不支持 nodePort；现网控制台是 NodePort 30080，
		// 这里在渲染结果上补齐（chart 本体不动，保持和上游一致）。
		manifest = pinKiteNodePort(manifest)
	}
	return manifest, values, nil
}

// pinKiteNodePort 把 kite 控制台的 Service 改成 NodePort 30080（与现网一致）。
func pinKiteNodePort(manifest string) string {
	docs := strings.Split(manifest, "\n---\n")
	for i, doc := range docs {
		if !strings.Contains(doc, "kind: Service") || !strings.Contains(doc, "name: kite") {
			continue
		}
		doc = strings.Replace(doc, "type: ClusterIP", "type: NodePort", 1)
		if !strings.Contains(doc, "nodePort:") && strings.Contains(doc, "port: 8080") {
			doc = strings.Replace(doc, "port: 8080", "port: 8080\n      nodePort: 30080", 1)
		}
		docs[i] = doc
	}
	return strings.Join(docs, "\n---\n")
}

// checkWorkloadsHealthy 在下发结束后检查命名空间里的工作负载：
// 只看「明确坏了」的状态（CrashLoopBackOff / ErrImagePull / ImagePullBackOff / PodFailed），
// 最多等 5 分钟；Pending / ContainerCreating 属于正常调度或启动，不据此判失败。
func checkWorkloadsHealthy(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	cli := cs.K8sClient.ClientSet.CoreV1()
	deadline := time.Now().Add(5 * time.Minute)
	var lastBad map[string]string
	for {
		bad := map[string]string{}
		if pods, err := cli.Pods(ns).List(ctx, metav1.ListOptions{}); err == nil {
			for _, p := range pods.Items {
				if p.Status.Phase == corev1.PodFailed {
					bad[p.Name] = "PodFailed"
					continue
				}
				for _, cst := range p.Status.ContainerStatuses {
					if w := cst.State.Waiting; w != nil {
						switch w.Reason {
						case "ErrImagePull", "ImagePullBackOff", "CreateContainerConfigError":
							bad[p.Name] = w.Reason
						case "CrashLoopBackOff":
							// 刚创建时也会短暂出现，给两分钟缓冲
							if cst.RestartCount >= 2 || time.Since(p.CreationTimestamp.Time) > 2*time.Minute {
								bad[p.Name] = w.Reason
							}
						}
					}
				}
				for _, cst := range p.Status.InitContainerStatuses {
					if w := cst.State.Waiting; w != nil {
						if w.Reason == "CrashLoopBackOff" || w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" {
							bad[p.Name] = "Init:" + w.Reason
						}
					}
				}
			}
		}
		lastBad = bad
		if len(bad) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	names := make([]string, 0, len(lastBad))
	for name, reason := range lastBad {
		names = append(names, name+"("+reason+")")
	}
	sort.Strings(names)
	logf(log, "  [工作负载校验] 以下 Pod 未恢复: %s", strings.Join(names, ", "))
	return fmt.Errorf("工作负载未就绪（%d 个 Pod 异常）: %s", len(names), strings.Join(names, ", "))
}

// appendRedisService 补上 redis 主库入口 Service 和哨兵别名 Service（幂等：同名 apply 覆盖）。
// 哨兵别名是业务写死的地址（redis-redis-sentinel-redis-sentinel.<ns>:26379），chart 里那份
// sentinel-alias-svc.yaml 放在 templates/ 之外，Helm 根本不会渲染，必须在这里补。
func appendRedisService(manifest, ns string) string {
	return manifest + `
---
apiVersion: v1
kind: Service
metadata: {name: redis, namespace: ` + ns + `}
spec:
  selector: {app.kubernetes.io/name: redis, app.kubernetes.io/component: master}
  ports: [{name: redis, port: 6379, targetPort: redis}]
---
apiVersion: v1
kind: Service
metadata:
  name: redis-redis-sentinel-redis-sentinel
  namespace: ` + ns + `
  labels: {app.kubernetes.io/name: redis, app.kubernetes.io/component: sentinel-alias}
spec:
  selector: {app.kubernetes.io/name: redis}
  ports: [{name: sentinel, port: 26379, targetPort: 26379}]
`
}

// readOnlyRenderKey 标记「只渲染、不落地」的调用（plan / export-manifest）：
// 这类接口不允许在集群上创建任何资源（曾因渲染 administration chart 真的建出了 middleware 名字空间）。
type readOnlyRenderKey struct{}

func withReadOnlyRender(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyRenderKey{}, true)
}

func isReadOnlyRender(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyRenderKey{}).(bool)
	return v
}

// isolatedEnvKey 标记「单命名空间隔离环境」：副本一律 1、不需要 redis 哨兵、
// 业务通过环境变量直连本命名空间的中间件（与 173.2 现场的 chart env 键名保持一致）。
type isolatedEnvKey struct{}

// withIsolatedEnv 标记后续渲染/下发按隔离环境处理（只影响副本数与中间件地址注入）。
func withIsolatedEnv(ctx context.Context) context.Context {
	return context.WithValue(ctx, isolatedEnvKey{}, true)
}

func isIsolatedEnv(ctx context.Context) bool {
	v, _ := ctx.Value(isolatedEnvKey{}).(bool)
	return v
}

// datastoreAddr 按现场实际存在的 Service 选数据库地址：
// MySQL 是 mysql-mysql:3306，TiDB 是 tidb-tidb:4000（两者都可能在 middleware 里）。
func datastoreAddr(ctx context.Context, cs *cluster.ClientSet, ns string, isolated bool) string {
	cli := cs.K8sClient.ClientSet
	hasSvc := func(n, svc string) bool {
		_, err := cli.CoreV1().Services(n).Get(ctx, svc, metav1.GetOptions{})
		return err == nil
	}
	if isolated {
		if hasSvc(ns, "tidb-tidb") {
			return "tidb-tidb:4000"
		}
		return "mysql-mysql:3306"
	}
	if hasSvc("middleware", "tidb-tidb") {
		return "tidb-tidb.middleware:4000"
	}
	return "mysql-mysql.middleware:3306"
}

// kafkaClusterID 按命名空间生成固定的 KRaft cluster id（22 位 base64url）。
// controller 和 broker 两套 StatefulSet 都要用它 format 元数据日志，否则 broker 启动会报
// INCONSISTENT_CLUSTER_ID（两边各自随机生成了一个 id）。
func kafkaClusterID(ns string) string {
	// 必须是合法 22 位 base64url（Kafka 内部按 UUID 的 base64 校验）；
	// 另外首字符不能是 '-'/'_'，否则 bitnami 启动脚本里的
	// `kafka-storage format --cluster-id $KAFKA_KRAFT_CLUSTER_ID` 会把它当成选项解析，
	// 报 "argument --cluster-id/-t: expected one argument"。
	for i := 0; i < 64; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("clusterone-kafka-%s-%d", ns, i)))
		id := base64.RawURLEncoding.EncodeToString(sum[:16])
		if id[0] != '-' && id[0] != '_' {
			return id
		}
	}
	sum := sha256.Sum256([]byte("clusterone-kafka-" + ns))
	return "A" + base64.RawURLEncoding.EncodeToString(sum[:16])[1:]
}

// businessCommonConfig 生成 pess/tbos chart 里 common-config 子 chart 的 values：
// 业务真正读的是挂载的 conf.yaml（mysql/redis/elasticsearch 的 host 写死成 <svc>.<ns>），
// 共享中间件模式下要把它们指到 middleware 命名空间；隔离环境中间件就在同命名空间，保持原名。
func businessCommonConfig(ctx context.Context, cs *cluster.ClientSet, ns string) map[string]interface{} {
	isolated := isIsolatedEnv(ctx)
	mwNS := ns
	if !isolated {
		mwNS = "middleware"
	}
	// 数据库：MySQL 或 TiDB，按现场存在的 pod 选
	dbHost, dbPort, dbPass := "mysql-mysql", "3306", "cnit"
	dbUser := "root"
	cli := cs.K8sClient.ClientSet
	if _, err := cli.CoreV1().Pods(mwNS).Get(ctx, "tidb-tidb-0", metav1.GetOptions{}); err == nil {
		dbHost, dbPort = "tidb-tidb", "4000"
		if s, err := cli.CoreV1().Secrets(mwNS).Get(ctx, "tidb-init", metav1.GetOptions{}); err == nil {
			if v := strings.TrimSpace(string(s.Data["root"])); v != "" {
				dbPass = v
			}
		}
	} else if _, err := cli.CoreV1().Secrets(mwNS).Get(ctx, "mysql-mysql-account-root", metav1.GetOptions{}); err == nil {
		// KubeBlocks 场景有两个密码：root 是内部管理用的（KB 自己维护、会变），
		// 业务统一用 init-databases 建的服务账号 yjtbos，不要把 root 发给业务。
		dbUser, dbPass = "yjtbos", "Tencent123"
	}
	fqdn := func(svc string) string { return svc + "." + mwNS + ".svc.cluster.local" }
	mysqlCfg := map[string]interface{}{
		"host": fqdn(dbHost), "port": dbPort, "user": dbUser, "password": dbPass, "database": "cnit",
	}
	redisCfg := map[string]interface{}{"host": fqdn("redis"), "port": "6379"}
	esCfg := map[string]interface{}{"url": "http://" + fqdn("elasticsearch") + ":9200"}
	return map[string]interface{}{
		"env": map[string]interface{}{
			"mysql":         mysqlCfg,
			"redis":         redisCfg,
			"elasticsearch": esCfg,
		},
		"service": map[string]interface{}{
			"mysql":         mysqlCfg,
			"redis":         map[string]interface{}{"host": fqdn("redis"), "port": "6379", "password": "cnit", "db": 0, "poolSize": 10},
			"elasticsearch": esCfg,
		},
	}
}

// serviceEnv 是注入给业务的中间件地址。
//   - 隔离环境：中间件就在同一个命名空间，用短名（mysql-mysql/redis/...）；
//   - 共享中间件：业务在 pess/tbos 命名空间，中间件在 middleware，必须带 .middleware 后缀。
//
// chart 自带的默认值是 KubeBlocks/TiDB 时代的地址（mysql/tidb-tidb.middleware:4000、
//
//	redis-redis-sentinel-redis-sentinel.middleware 等），已经和现在的中间件对不上，所以统一覆盖。
func serviceEnv(isolated bool) map[string]string {
	suffix := ""
	if !isolated {
		suffix = ".middleware"
	}
	return map[string]string{
		"MYSQL_ADDR":           "mysql-mysql" + suffix + ":3306",
		"MYSQL_USER":           "yjtbos",
		"MYSQL_PASSWORD":       "Tencent123",
		"REDIS_ADDR":           "redis" + suffix + ":6379",
		"REDIS_PASSWORD":       "cnit",
		"REDIS_SENTINEL_ADDRS": "redis-redis-sentinel-redis-sentinel" + suffix + ":26379",
		"KAFKA_ADDR":           "kafka-kafka" + suffix + ":9092",
	}
}

// mergeMaps 深度合并两个 values map：override 优先，map 递归合并，其余直接覆盖。
func mergeMaps(base, override map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		bm, ok1 := out[k].(map[string]interface{})
		vm, ok2 := v.(map[string]interface{})
		if ok1 && ok2 {
			out[k] = mergeMaps(bm, vm)
			continue
		}
		out[k] = v
	}
	return out
}

// mergeChartEnv 把中间件地址合并进 chart 的 env：
// pess 系 chart 的 env 是 [{name,value}] 列表，tbos 系是 map，两种都按原结构改写。
func mergeChartEnv(values map[string]interface{}, defaultEnv interface{}, want map[string]string) {
	switch env := defaultEnv.(type) {
	case []interface{}:
		out := make([]interface{}, 0, len(env)+len(want))
		seen := map[string]bool{}
		for _, item := range env {
			m, ok := item.(map[string]interface{})
			if !ok {
				out = append(out, item)
				continue
			}
			name, _ := m["name"].(string)
			if v, ok := want[name]; ok {
				m["value"] = v
				seen[name] = true
			}
			out = append(out, m)
		}
		for k, v := range want {
			if !seen[k] {
				out = append(out, map[string]interface{}{"name": k, "value": v})
			}
		}
		values["env"] = out
	case map[string]interface{}:
		for k, v := range want {
			env[k] = v
		}
		values["env"] = env
	}
}

// appendChartEnv 在 chart 默认 extraEnvs 基础上追加/覆盖一个环境变量（kite chart 用 extraEnvs）。
func appendChartEnv(defaultEnv interface{}, name, value string) []interface{} {
	out := []interface{}{}
	seen := false
	if env, ok := defaultEnv.([]interface{}); ok {
		for _, item := range env {
			m, ok := item.(map[string]interface{})
			if !ok {
				out = append(out, item)
				continue
			}
			if n, _ := m["name"].(string); n == name {
				m["value"] = value
				seen = true
			}
			out = append(out, m)
		}
	}
	if !seen {
		out = append(out, map[string]interface{}{"name": name, "value": value})
	}
	return out
}

// rewriteChartRefs 重写 chart 模板与默认值：registry.cnit.local → 中心仓；pess-bob → 当前 ns。
func rewriteChartRefs(c *chart.Chart, ns string) {
	for _, t := range c.Templates {
		t.Data = []byte(rewriteManifest(string(t.Data), ns))
	}
	c.Values = rewriteMap(c.Values, ns).(map[string]interface{})
}

// rewriteChartRefsDeep 同 rewriteChartRefs，但递归处理子 chart：
// kube-prometheus-stack 的 grafana 是子 chart，默认镜像写死 quay.io/kiwigrid/k8s-sidecar
// 和 docker.io/grafana/grafana，不递归就漏改（实测 ImagePullBackOff）。
func rewriteChartRefsDeep(c *chart.Chart, ns string) {
	if c == nil {
		return
	}
	rewriteChartRefs(c, ns)
	for _, dep := range c.Dependencies() {
		rewriteChartRefsDeep(dep, ns)
	}
}

// datedTagRe 匹配带日期的 image tag（如 20260515T163535），中心仓只有 latest/版本 tag。
var datedTagRe = regexp.MustCompile(`20\d{6}T\d{6}`)

func rewriteManifest(s, ns string) string {
	env := strings.TrimPrefix(ns, "pess-")
	s = strings.ReplaceAll(s, "registry.cnit.local:5000", CentralRegistry)
	s = strings.ReplaceAll(s, "registry.cnit.local", CentralRegistry)
	// kite 平台 chart 的镜像写死在 ghcr.io（离线环境拉不到），改走中心仓
	s = strings.ReplaceAll(s, "ghcr.io/kite-org/", CentralRegistry+"/kite-org/")
	// kube-prometheus-stack 的子 chart（grafana 的 k8s-sidecar、node-exporter 等）
	// 默认镜像写死 quay.io / docker.io / registry.k8s.io，内网拉不到，统一改走中心仓。
	// 中心仓里项目名与上游组织名一致（kiwigrid/k8s-sidecar、grafana/grafana 等）。
	s = strings.ReplaceAll(s, "quay.io/", CentralRegistry+"/")
	s = strings.ReplaceAll(s, "registry.k8s.io/", CentralRegistry+"/")
	s = strings.ReplaceAll(s, "docker.io/", CentralRegistry+"/")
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
		idx := len(out)
		out = append(out, map[string]string{
			"hostname": h,
			// PV 名/路径与现网（k8s-deploy placement.go）逐字一致：
			// kafka-controller-data-<i> → /data/kafka/kraft-controller-<i>
			"controllerDataPvName": fmt.Sprintf("kafka-controller-data-%d", idx),
			"controllerDataPath":   fmt.Sprintf("/data/kafka/kraft-controller-%d", idx),
			// PV 预绑定的 PVC 名必须与 StatefulSet 实际生成的一致：
			// STS kafka-kafka-controller + volumeClaimTemplate data → data-kafka-kafka-controller-<ordinal>
			"controllerDataClaimName": fmt.Sprintf("data-kafka-kafka-controller-%d", idx),
			"brokerDataPvName":        fmt.Sprintf("kafka-broker-data-%d", idx),
			"brokerDataPath":          fmt.Sprintf("/data/kafka/broker-%d/data", idx),
			"brokerDataClaimName":     fmt.Sprintf("data-kafka-kafka-broker-%d", idx),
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

func rewriteMap(v interface{}, ns string) interface{} {
	switch x := v.(type) {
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
