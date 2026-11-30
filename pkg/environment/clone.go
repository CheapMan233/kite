package environment

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/zxh326/kite/pkg/cluster"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// cloneResources 克隆环境时需要复制的资源类型（按依赖顺序：配置/存储 -> 工作负载 -> 网络/权限）。
var cloneResources = []schema.GroupVersionResource{
	{Group: "", Version: "v1", Resource: "configmaps"},
	{Group: "", Version: "v1", Resource: "secrets"},
	{Group: "", Version: "v1", Resource: "serviceaccounts"},
	{Group: "", Version: "v1", Resource: "services"},
	{Group: "", Version: "v1", Resource: "persistentvolumeclaims"},
	{Group: "apps", Version: "v1", Resource: "statefulsets"},
	{Group: "apps", Version: "v1", Resource: "deployments"},
	{Group: "apps", Version: "v1", Resource: "daemonsets"},
	{Group: "apps.kubeblocks.io", Version: "v1", Resource: "clusters"},
	{Group: "autoscaling", Version: "v2", Resource: "horizontalpodautoscalers"},
	{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"},
	{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"},
	{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
}

// CloneEnvironment 把一个源命名空间（如 pess-demo1）的业务资源整体克隆到目标命名空间。
func CloneEnvironment(ctx context.Context, cs *cluster.ClientSet, src, dst string, log io.Writer) error {
	if !isSafeEnvName(dst) {
		return fmt.Errorf("目标环境名不合法")
	}
	if dst == src {
		return fmt.Errorf("目标环境不能与源环境相同")
	}
	if err := createNamespace(ctx, cs, dst); err != nil {
		return fmt.Errorf("创建命名空间 %s 失败: %w", dst, err)
	}
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return fmt.Errorf("创建动态客户端失败: %w", err)
	}

	logf(log, "== 从 %s 克隆到 %s ==", src, dst)
	total, skipped := 0, 0
	for _, gvr := range cloneResources {
		list, err := dyn.Resource(gvr).Namespace(src).List(ctx, metav1.ListOptions{})
		if err != nil {
			logf(log, "跳过 %s/%s（资源不可用）: %v", gvr.Group, gvr.Resource, err)
			continue
		}
		if len(list.Items) == 0 {
			continue
		}
		for i := range list.Items {
			obj := list.Items[i].DeepCopy()
			name := obj.GetName()
			if strings.HasPrefix(name, "kube-root-ca.") ||
				strings.HasPrefix(name, "sh.helm.release.") ||
				strings.HasPrefix(name, "default-token-") {
				continue
			}
			cleanForClone(obj)
			obj.SetNamespace(dst)
			if _, err := dyn.Resource(gvr).Namespace(dst).Get(ctx, name, metav1.GetOptions{}); err == nil {
				skipped++
				continue
			}
			if _, err := dyn.Resource(gvr).Namespace(dst).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
				logf(log, "  克隆 %s/%s 失败: %v", gvr.Resource, name, err)
				continue
			}
			total++
		}
		logf(log, "  %s: %d 个", gvr.Resource, len(list.Items))
	}
	logf(log, "== 克隆完成：新建 %d 个资源，跳过已存在 %d 个 ==", total, skipped)
	return nil
}

// cleanForClone 清理创建时不接受或会冲突的字段。
func cleanForClone(obj *unstructured.Unstructured) {
	meta, _, _ := unstructured.NestedMap(obj.Object, "metadata")
	if meta == nil {
		meta = map[string]interface{}{}
	}
	for _, k := range []string{
		"uid", "resourceVersion", "creationTimestamp", "generation",
		"managedFields", "ownerReferences", "selfLink",
		"deletionTimestamp", "finalizers",
	} {
		delete(meta, k)
	}
	obj.Object["metadata"] = meta
	unstructured.RemoveNestedField(obj.Object, "status")

	switch strings.ToLower(obj.GetKind()) {
	case "service":
		unstructured.RemoveNestedField(obj.Object, "spec", "clusterIP")
		unstructured.RemoveNestedField(obj.Object, "spec", "clusterIPs")
		if ports, ok, _ := unstructured.NestedSlice(obj.Object, "spec", "ports"); ok {
			for _, p := range ports {
				if m, ok := p.(map[string]interface{}); ok {
					delete(m, "nodePort")
				}
			}
			_ = unstructured.SetNestedSlice(obj.Object, ports, "spec", "ports")
		}
	case "persistentvolumeclaim":
		unstructured.RemoveNestedField(obj.Object, "spec", "volumeName")
		// 去掉绑定相关的注解，否则 K8s 认为 PVC 已绑定旧 PV，不会重新供应存储（会变成 Lost）
		if ann := obj.GetAnnotations(); len(ann) > 0 {
			for k := range ann {
				if strings.HasPrefix(k, "pv.kubernetes.io/") ||
					strings.HasPrefix(k, "volume.kubernetes.io/") ||
					strings.HasPrefix(k, "volume.beta.kubernetes.io/") {
					delete(ann, k)
				}
			}
			obj.SetAnnotations(ann)
		}
	}
}
