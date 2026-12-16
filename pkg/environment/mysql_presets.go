package environment

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// 本文件移植 k8s-deploy 的 apply_mysql_config / mysqlUlimitScript：
//   - KubeBlocks 1.0.2 忽略 Cluster 的 configSpecs，参数只能改实例 ConfigMap 再滚动重启；
//   - mysqld 若 soft nofile=1024，max_connections 会被压到 214，必须先在 ComponentDefinition
//     的启动命令前加 `ulimit -Sn 65535`（幂等，重复下发不会重复插入）。

// mysqlPreset 是一条 MySQL 预设参数。
type mysqlPreset struct {
	key   string
	value string
}

// mysqlPresets 与 deploy 侧的安装预设表保持一致。
func mysqlPresets(maxConnections int) []mysqlPreset {
	return []mysqlPreset{
		{"innodb_buffer_pool_size", "4294967296"},
		{"innodb_log_buffer_size", "67108864"},
		{"sort_buffer_size", "2097152"},
		{"join_buffer_size", "2097152"},
		{"read_buffer_size", "1048576"},
		{"read_rnd_buffer_size", "2097152"},
		{"max_connections", fmt.Sprintf("%d", maxConnections)},
		{"open_files_limit", "65535"},
		{"table_open_cache", "2000"},
		{"table_definition_cache", "2000"},
		{"thread_cache_size", "256"},
		{"tmp_table_size", "67108864"},
		{"max_heap_table_size", "67108864"},
		{"general_log", "OFF"},
		{"skip_name_resolve", "ON"},
		{"interactive_timeout", "600"},
	}
}

// waitKubeBlocksMySQLReady 等 KubeBlocks MySQL 集群真正 Ready（role probe 成功、账号初始化完成）：
// 只有 pod Ready 不代表 KubeBlocks 完成了主从角色标记和账号创建，此时改 my.cnf
// （尤其打开 skip_name_resolve）会让账号初始化失败、role probe 永久超时。
func waitKubeBlocksMySQLReady(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return
	}
	gvr := schema.GroupVersionResource{Group: "apps.kubeblocks.io", Version: "v1", Resource: "clusters"}
	for i := 0; i < 60; i++ {
		obj, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, "mysql", metav1.GetOptions{})
		if err == nil {
			if phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase"); phase == "Running" {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	if log != nil {
		logf(log, "  [警告] 等待 KubeBlocks MySQL 集群 Ready 超时，继续对齐参数")
	}
}

// applyMySQLPresets 在 KubeBlocks MySQL 起来后对齐参数并滚动重启。
func applyMySQLPresets(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	const cdName = "mysql-5.7-1.0.2"
	const cmName = "mysql-mysql-mysql-replication-config"
	// 必须在 KubeBlocks 完成角色探测/账号初始化之后再改 my.cnf：
	// skip_name_resolve=ON 会让 KubeBlocks 的账号初始化（经 127.0.0.1 TCP 连入）
	// 报 Host '127.0.0.1' is not allowed，所有账号建不出来、role probe 永远失败。
	waitKubeBlocksMySQLReady(ctx, cs, ns, log)
	if err := ensureMySQLUlimit(ctx, cs, cdName, log); err != nil {
		logf(log, "  [警告] 注入 mysql ulimit 失败: %v", err)
	}
	cli := cs.K8sClient.ClientSet.CoreV1()
	// 等 KubeBlocks 渲染出实例 ConfigMap（最多 3 分钟）
	var cm *corev1.ConfigMap
	for i := 0; i < 60; i++ {
		if got, err := cli.ConfigMaps(ns).Get(ctx, cmName, metav1.GetOptions{}); err == nil {
			cm = got
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
	if cm == nil {
		logf(log, "  [警告] 未找到 MySQL 参数 ConfigMap %s，跳过参数对齐", cmName)
		return
	}
	data := cm.Data["my.cnf"]
	if data == "" {
		logf(log, "  [警告] ConfigMap %s 没有 my.cnf，跳过参数对齐", cmName)
		return
	}
	changed := false
	for _, p := range mysqlPresets(1000) {
		re := regexp.MustCompile(`(?m)^(\s*)` + regexp.QuoteMeta(p.key) + `\s*=\s*.*$`)
		if re.MatchString(data) {
			nv := re.ReplaceAllString(data, "${1}"+p.key+" = "+p.value)
			if nv != data {
				data = nv
				changed = true
			}
			continue
		}
		// 模板里没有的键补到 [mysqld] 段末（找不到就追加到文件末尾）
		line := p.key + " = " + p.value
		idx := strings.Index(data, "[mysqld]")
		if idx >= 0 {
			start := idx + len("[mysqld]")
			if next := strings.Index(data[start:], "\n["); next >= 0 {
				data = data[:start+next] + "\n" + line + data[start+next:]
			} else {
				data = strings.TrimRight(data, "\n") + "\n" + line + "\n"
			}
		} else {
			data = strings.TrimRight(data, "\n") + "\n" + line + "\n"
		}
		changed = true
	}
	if !changed {
		logf(log, "  MySQL 参数已是预设值")
		return
	}
	cm.Data["my.cnf"] = data
	if _, err := cli.ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		logf(log, "  [警告] 更新 MySQL 参数 ConfigMap 失败: %v", err)
		return
	}
	logf(log, "  MySQL 参数已写入 %s，滚动重启生效", cmName)
	rollingRestartMySQL(ctx, cs, ns, log)
}

// ensureMySQLUlimit 在 ComponentDefinition 的 mysqld 启动命令前插入 `ulimit -Sn 65535`。
func ensureMySQLUlimit(ctx context.Context, cs *cluster.ClientSet, cdName string, log io.Writer) error {
	dyn, err := dynamic.NewForConfig(cs.K8sClient.Configuration)
	if err != nil {
		return err
	}
	gvr := schema.GroupVersionResource{Group: "apps.kubeblocks.io", Version: "v1", Resource: "componentdefinitions"}
	obj, err := dyn.Resource(gvr).Get(ctx, cdName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "runtime", "containers")
	changed := false
	for i, c := range containers {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		cmdList, ok := cm["command"].([]interface{})
		if !ok {
			continue
		}
		for j, raw := range cmdList {
			s, ok := raw.(string)
			if !ok || !strings.Contains(s, "docker-entrypoint.sh mysqld") || strings.Contains(s, "ulimit -Sn 65535") {
				continue
			}
			cmdList[j] = strings.Replace(s, "docker-entrypoint.sh mysqld", "ulimit -Sn 65535\ndocker-entrypoint.sh mysqld", 1)
			changed = true
		}
		cm["command"] = cmdList
		containers[i] = cm
	}
	if !changed {
		return nil
	}
	if err := unstructured.SetNestedSlice(obj.Object, containers, "spec", "runtime", "containers"); err != nil {
		return err
	}
	// 旧 immutable-hash 会让定义变 Unavailable，清掉让 KubeBlocks 重算
	annotations := obj.GetAnnotations()
	if annotations != nil {
		delete(annotations, "apps.kubeblocks.io/immutable-hash")
		obj.SetAnnotations(annotations)
	}
	if _, err := dyn.Resource(gvr).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return err
	}
	logf(log, "  MySQL ComponentDefinition 已注入 ulimit -Sn 65535")
	return nil
}

// rollingRestartMySQL 逐台重启 MySQL 副本，每次都等前一台 Ready。
func rollingRestartMySQL(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	cli := cs.K8sClient.ClientSet.CoreV1()
	for i := 2; i >= 0; i-- {
		name := fmt.Sprintf("mysql-mysql-%d", i)
		_ = cli.Pods(ns).Delete(ctx, name, metav1.DeleteOptions{})
		logf(log, "  重启 %s ...", name)
		for t := 0; t < 60; t++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			p, err := cli.Pods(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				continue
			}
			ready := false
			for _, c := range p.Status.ContainerStatuses {
				if c.Name == "mysql" && c.Ready {
					ready = true
				}
			}
			if ready {
				break
			}
		}
	}
}
