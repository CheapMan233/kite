package environment

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/common"
	"github.com/zxh326/kite/pkg/helmutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/client-go/dynamic"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/registry"
)

// CentralRegistry 是唯一镜像/helm 中心仓（Harbor）。所有下发服务统一走这里，
// 绝不依赖主机本地 registry（registry.cnit.local）。
const CentralRegistry = "192.168.173.21"

// EnvironmentInfo 一个隔离环境（pess-* namespace）的就绪状态。
type EnvironmentInfo struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Ready     int    `json:"ready"`
	Total     int    `json:"total"`
	Healthy   bool   `json:"healthy"`
}

// ListEnvironments 列出集群里所有 pess-* 隔离环境及 pod 就绪状态。
func ListEnvironments(ctx context.Context, cs *cluster.ClientSet) ([]EnvironmentInfo, error) {
	cli := cs.K8sClient.ClientSet
	nsList, err := cli.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []EnvironmentInfo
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
			Ready:     ready,
			Total:     total,
			Healthy:   total > 0 && ready == total,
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

// ProvisionEnvironment 一键下发一套隔离环境（Go 原生编排，全部走中心仓）：
//  1. 创建 namespace pess-<env>
//  2. 下发中间件（MySQL/Redis/Kafka/TDengine/ES，YAML 模板内置，镜像指向中心仓）
//  3. 按依赖顺序 helm 安装 PESS + TBOS chart（OCI 从中心仓拉取，模板内 registry/namespace 重写）
//  4. 收尾：RBAC、hostAliases、Kafka topic
func ProvisionEnvironment(ctx context.Context, cs *cluster.ClientSet, env string, log io.Writer) error {
	ns := "pess-" + env
	logf(log, "== 下发隔离环境 %s ==", ns)

	if err := createNamespace(ctx, cs, ns); err != nil {
		return err
	}

	logf(log, "[1/4] 下发中间件")
	if err := applyManifests(ctx, cs, ns, middlewareManifests(ns)); err != nil {
		return fmt.Errorf("中间件下发失败: %w", err)
	}

	logf(log, "[1.5/4] 初始化 MySQL（重置 root 密码为 cnit）")
	if err := initMySQL(ctx, cs, ns, log); err != nil {
		logf(log, "  警告: MySQL 初始化失败: %v", err)
	}

	logf(log, "[1.6/4] 初始化数据库（13 个库 + yjtbos 用户）")
	if err := initDatabases(ctx, cs, ns, log); err != nil {
		logf(log, "  警告: 数据库初始化失败: %v", err)
	}

	logf(log, "[2/4] 安装 PESS 服务")
	for _, c := range pessCharts {
		if err := installChart(ctx, cs, ns, c.release, c.project, c.chart, c.imageRepo, log); err != nil {
			logf(log, "  警告: PESS %s 安装失败（继续）: %v", c.release, err)
		}
	}

	logf(log, "[3/4] 安装 TBOS 服务")
	for _, c := range tbosCharts {
		if err := installChart(ctx, cs, ns, c.release, c.project, c.chart, c.imageRepo, log); err != nil {
			logf(log, "  警告: TBOS %s 安装失败（继续）: %v", c.release, err)
		}
	}

	logf(log, "[4/4] 收尾（RBAC / hostAliases / Kafka topic / 端口）")
	if err := applyManifests(ctx, cs, ns, rbacManifests(ns)); err != nil {
		logf(log, "  警告: RBAC 应用失败: %v", err)
	}
	if err := injectHostAliases(ctx, cs, ns, log); err != nil {
		logf(log, "  警告: hostAliases 注入失败: %v", err)
	}
	createKafkaTopics(ctx, cs, ns, log)
	exposeServices(ctx, cs, ns, env, log)
	restartDeployments(ctx, cs, ns, log)

	logf(log, "== 隔离环境 %s 下发完成 ==", ns)
	return nil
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
func installChart(ctx context.Context, cs *cluster.ClientSet, ns, release, project, chartName, imageRepo string, log io.Writer) error {
	ref := "oci://" + CentralRegistry + "/" + project + "/" + chartName
	loaded, err := helmutil.LoadArchive(ref, nil)
	if err != nil {
		return fmt.Errorf("拉取 %s 失败: %w", ref, err)
	}
	rewriteChartRefs(loaded, ns)

	cfg, err := helmutil.NewActionConfig(cs.K8sClient.Configuration, helmutil.StorageNamespace(ns))
	if err != nil {
		return err
	}
	values := map[string]interface{}{"namespace": ns}
	// 从中心仓解析该服务镜像的真实版本（非 latest），作为 image.tag
	repo := imageRepo
	if repo == "" {
		repo = CentralRegistry + "/" + project + "/" + chartName
	}
	if v := resolveImageVersion(repo); v != "" {
		values["image"] = map[string]interface{}{"tag": v}
		logf(log, "  %s/%s -> 版本 %s", project, chartName, v)
	}
	if imageRepo != "" {
		values["image"] = map[string]interface{}{"repository": imageRepo}
	}
	if _, err := helmutil.InstallRelease(ctx, cfg, loaded, values, helmutil.InstallReleaseOptions{
		ReleaseName:     release,
		Namespace:       ns,
		CreateNamespace: false,
		Wait:            false,
	}); err != nil {
		return fmt.Errorf("helm install %s 失败: %w", release, err)
	}
	logf(log, "  ok %s/%s", project, chartName)
	return nil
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

// resolveImageVersion 从中心仓解析镜像的真实版本 tag（排除 latest）。
func resolveImageVersion(ref string) string {
	ref = strings.TrimPrefix(ref, "registry.cnit.local:5000/")
	if !strings.Contains(ref, "/") {
		return ""
	}
	client, err := registry.NewClient(
		registry.ClientOptPlainHTTP(),
		registry.ClientOptBasicAuth(common.RegistryUsername, common.RegistryPassword),
	)
	if err != nil {
		return ""
	}
	tags, err := client.Tags(ref)
	if err != nil || len(tags) == 0 {
		return ""
	}
	// 取最后一个非 latest 的 tag（Harbor 返回的 tag 列表通常按时间排序，版本 tag 在 latest 之外）
	for i := len(tags) - 1; i >= 0; i-- {
		if tags[i] != "latest" {
			return tags[i]
		}
	}
	return tags[len(tags)-1]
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
