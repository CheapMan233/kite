package environment

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"os"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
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

// middlewareManifests 返回中间件 YAML（镜像全部指向中心仓）。
// 覆盖 TDengine（StatefulSet）+ Redis（Deployment）。MySQL/Kafka/ES 由 KubeBlocks
// 集群对象承载，后续按中心仓补齐其 cluster 模板。
func middlewareManifests(ns string) string {
	return rewriteManifest(strings.ReplaceAll(middlewareTpl, "__NS__", ns), ns)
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
	{"middleware-mysql", "MySQL（KubeBlocks）", [][2]string{{"Cluster", "mysql"}}, nil},
	{"middleware-kafka", "Kafka（KubeBlocks）", [][2]string{{"Cluster", "kafka"}, {"Service", "kafka"}}, nil},
	// 隔离环境用「单实例 Redis + 哨兵」：Redis 本身单实例，但 TBOS 的 tRPC 配置通过
	// redis-sentinel:26379 做服务发现（REDIS_SENTINEL_ADDRS），所以哨兵必须保留。
	{"middleware-redis", "Redis 单实例 + 哨兵", [][2]string{
		{"Deployment", "redis"}, {"Service", "redis"},
		{"ConfigMap", "redis-sentinel-config"},
		{"Deployment", "redis-sentinel"}, {"Service", "redis-sentinel"},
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

// applyMiddleware 下发中间件。db=mysql 用 KubeBlocks MySQL Cluster；
// db=tidb 则去掉 mysql Cluster，改为下发 tidb-operator + tidb（TiDB Operator 纳管）。
func applyMiddleware(ctx context.Context, cs *cluster.ClientSet, ns, db string, log io.Writer) error {
	manifests := middlewareManifests(ns)
	if db == "tidb" {
		manifests = stripDoc(manifests, "Cluster", "mysql")
		logf(log, "  数据库类型: TiDB（跳过 KubeBlocks MySQL）")
	} else {
		logf(log, "  数据库类型: MySQL（KubeBlocks）")
	}
	if err := applyManifests(ctx, cs, ns, manifests); err != nil {
		return err
	}
	if db == "tidb" {
		return installTiDB(ctx, cs, ns, log)
	}
	return nil
}

// installTiDB 下发 TiDB Operator 与 TiDB 集群。
func installTiDB(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	if err := installChart(ctx, cs, ns, "tidb-operator", "middleware", "tidb-operator", "v1-canary", "", "", log); err != nil {
		return fmt.Errorf("下发 tidb-operator 失败: %w", err)
	}
	if err := installChart(ctx, cs, ns, "tidb", "middleware", "tidb", "0.1.0", "", "", log); err != nil {
		return fmt.Errorf("下发 tidb 失败: %w", err)
	}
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
  replicas: 1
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
      resources: {requests: {storage: 10Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: redis, namespace: __NS__}
spec:
  replicas: 1
  selector: {matchLabels: {app: redis}}
  template:
    metadata: {labels: {app: redis}}
    spec:
      containers:
      - name: redis
        image: registry.cnit.local:5000/bitnamilegacy/redis:7.2.4-debian-12-r9
        args: ["redis-server", "--requirepass", "cnit", "--appendonly", "no", "--save", ""]
        ports: [{containerPort: 6379}]
        resources:
          requests: {cpu: "200m", memory: "128Mi"}
          limits: {cpu: "1", memory: "1Gi"}
---
apiVersion: v1
kind: Service
metadata: {name: redis, namespace: __NS__}
spec:
  selector: {app: redis}
  ports: [{port: 6379, targetPort: 6379}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: redis-sentinel-config, namespace: __NS__}
data:
  sentinel.conf: |
    port 26379
    sentinel resolve-hostnames yes
    sentinel announce-hostnames yes
    sentinel monitor mymaster redis.__NS__.svc.cluster.local 6379 1
    sentinel auth-pass mymaster cnit
    sentinel down-after-milliseconds mymaster 5000
    sentinel failover-timeout mymaster 10000
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: redis-sentinel, namespace: __NS__, labels: {app: redis-sentinel}}
spec:
  replicas: 1
  selector: {matchLabels: {app: redis-sentinel}}
  template:
    metadata: {labels: {app: redis-sentinel}}
    spec:
      containers:
      - name: sentinel
        image: registry.cnit.local:5000/bitnamilegacy/redis-sentinel:7.2.4-debian-12-r7
        command: ["sh", "-c", "cp /etc/redis/sentinel.conf /tmp/sentinel.conf && exec redis-sentinel /tmp/sentinel.conf"]
        ports: [{name: sentinel, containerPort: 26379}]
        resources:
          requests: {cpu: 100m, memory: 128Mi}
          limits: {cpu: 200m, memory: 256Mi}
        volumeMounts: [{name: config, mountPath: /etc/redis}]
      volumes:
      - name: config
        configMap: {name: redis-sentinel-config}
---
apiVersion: v1
kind: Service
metadata: {name: redis-sentinel, namespace: __NS__}
spec:
  selector: {app: redis-sentinel}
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
  replicas: 1
  selector: {matchLabels: {app: elasticsearch}}
  template:
    metadata: {labels: {app: elasticsearch}}
    spec:
      securityContext: {fsGroup: 1000}
      containers:
      - name: elasticsearch
        image: registry.cnit.local:5000/middleware/elasticsearch-ik:8.15.0
        imagePullPolicy: IfNotPresent
        ports:
        - {name: http, containerPort: 9200}
        - {name: transport, containerPort: 9300}
        env:
        - {name: cluster.name, value: es-__NS__}
        - {name: node.name, value: elasticsearch-0}
        - {name: network.host, value: 0.0.0.0}
        - {name: discovery.type, value: single-node}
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
      resources: {requests: {storage: 20Gi}}
---
apiVersion: apps.kubeblocks.io/v1
kind: Cluster
metadata: {name: mysql, namespace: __NS__}
spec:
  clusterDef: mysql
  topology: semisync
  terminationPolicy: Delete
  componentSpecs:
  - name: mysql
    componentDef: mysql-5.7-1.0.2
    serviceVersion: "5.7.44"
    replicas: 1
    resources:
      requests: {cpu: 500m, memory: 2Gi}
      limits: {cpu: "1", memory: 4Gi}
    volumeClaimTemplates:
    - name: data
      spec:
        accessModes: [ReadWriteOnce]
        storageClassName: longhorn-1
        resources: {requests: {storage: 10Gi}}
---
apiVersion: apps.kubeblocks.io/v1
kind: Cluster
metadata: {name: kafka, namespace: __NS__}
spec:
  clusterDef: kafka
  topology: combined
  terminationPolicy: Delete
  componentSpecs:
  - name: kafka-combine
    componentDef: kafka-combine-1.0.2
    serviceVersion: "3.3.2"
    replicas: 1
    resources:
      requests: {cpu: 500m, memory: 1Gi}
      limits: {cpu: "1", memory: 2Gi}
    volumeClaimTemplates:
    - name: data
      spec:
        accessModes: [ReadWriteOnce]
        storageClassName: longhorn-1
        resources: {requests: {storage: 10Gi}}
---
apiVersion: v1
kind: Service
metadata: {name: kafka, namespace: __NS__}
spec:
  selector:
    app.kubernetes.io/instance: kafka
    apps.kubeblocks.io/component-name: kafka-combine
  ports: [{name: kafka, port: 9092, targetPort: 9092}]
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
	secret, err := cli.CoreV1().Secrets(ns).Get(ctx, "mysql-mysql-account-root", metav1.GetOptions{})
	if err != nil {
		return err
	}
	rootPwd := string(secret.Data["password"])
	// 重复下发时 root 密码可能已经是 cnit，两个候选都试一次，避免白等 3 分钟
	pwdCandidates := []string{rootPwd}
	if rootPwd != "cnit" {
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
		return fmt.Errorf("重置 MySQL root 密码失败: %w", lastErr)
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
GRANT ALL PRIVILEGES ON tbos.* TO 'yjtbos'@'%';
FLUSH PRIVILEGES;`

// initDatabases 创建 PESS/TBOS 所需的 13 个数据库 + yjtbos 用户。
func initDatabases(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) error {
	cmd := `mysql -h127.0.0.1 -uroot -pcnit -e "` + initDatabasesSQL + `"`
	var lastErr error
	for i := 0; i < 36; i++ {
		if err := execInPod(ctx, cs, ns, "mysql-mysql-0", "mysql", cmd); err == nil {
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

func stripObj(obj map[string]interface{}) {
	kind, _ := obj["kind"].(string)
	spec, _ := obj["spec"].(map[string]interface{})
	if spec == nil {
		return
	}
	switch kind {
	case "Service":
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
	// 经 base64 传输，避免长串/特殊字符在 /bin/sh -c 里被转义出错
	sql := "INSERT INTO base.license " +
		"(created_at,updated_at,license,name,app,version,type,services,policy,license_id,build_at,effected_at,expired_at) " +
		"SELECT NOW(3),NOW(3),'" + lic + "','','','','general','[]'," +
		"'{\"migrationAllowed\": false, \"authUnavailableMode\": \"useLastKnownGood\", \"machineCodeMismatchAction\": \"block\"}'," +
		"'GeneralLicense','0000-00-00 00:00:00','2026-11-26 09:33:58','2026-12-27 09:34:00' " +
		"WHERE NOT EXISTS (SELECT 1 FROM base.license WHERE type='general')"
	b64 := base64.StdEncoding.EncodeToString([]byte(sql))
	cmd := fmt.Sprintf("echo %s | base64 -d > /tmp/lic.sql && mysql -h127.0.0.1 -uroot -pcnit base < /tmp/lic.sql", b64)
	// base.license 表由 auth 服务启动时自己建（init-databases.sh 只建空库），
	// 这里要等它把表建出来，否则会 table doesn't exist
	var lastErr error
	for i := 0; i < 36; i++ {
		if err := execInPod(ctx, cs, ns, "mysql-mysql-0", "mysql", cmd); err == nil {
			logf(log, "  默认 license 已写入 base.license（general，到期 2026-12-27）")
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
	type alias struct{ ip string; hosts []string }
	var aliases []alias
	addSvc := func(svc string, hosts ...string) {
		s, err := cli.CoreV1().Services(ns).Get(ctx, svc, metav1.GetOptions{})
		if err != nil || s.Spec.ClusterIP == "" {
			return
		}
		aliases = append(aliases, alias{ip: s.Spec.ClusterIP, hosts: hosts})
	}
	// TBOS 的 chart 默认连 tidb-tidb.middleware（TiDB），本方案用 KubeBlocks MySQL，一并指向 mysql
	addSvc("mysql-mysql", "mysql", "mysql.middleware", "tidb-tidb.middleware")
	addSvc("redis", "redis", "redis.middleware")
	addSvc("redis-sentinel", "redis-sentinel.middleware", "redis-redis-sentinel-redis-sentinel.middleware")
	addSvc("tdengine-rest", "tdengine-rest.middleware")
	addSvc("kafka", "kafka.middleware")
	// Kafka 单 broker 场景：0/1/2 三个 advertised-listener 域名都映射到同一 advertised listener IP
	addSvc("kafka-kafka-combine-advertised-listener-0",
		"kafka-kafka-broker-advertised-listener-0.middleware.svc.cluster.local",
		"kafka-kafka-broker-advertised-listener-1.middleware.svc.cluster.local",
		"kafka-kafka-broker-advertised-listener-2.middleware.svc.cluster.local",
	)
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

// createKafkaTopics 单 broker 环境预建全部 topic（RF=1 + min.insync.replicas=1），
// 覆盖 PESS 与 TBOS 所需，避免服务自动按 RF=3 建失败。
func createKafkaTopics(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	// 等 Kafka 真正可连（Pod Running 不代表 9092 已监听），否则所有 topic 都会被跳过
	ready := false
	for i := 0; i < 36; i++ {
		probe := "env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1"
		if err := execInPod(ctx, cs, ns, "kafka-kafka-combine-0", "kafka", probe); err == nil {
			ready = true
			break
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
	base := []struct{ topic string; partitions int }{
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
	ok := 0
	for _, t := range base {
		// 必须清掉 JMX_PORT，否则 kafka-topics.sh 会去连 JMX(5555) 而不是 9092
		cmd := fmt.Sprintf("env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic %s --partitions %d --replication-factor 1", t.topic, t.partitions)
		if err := execInPod(ctx, cs, ns, "kafka-kafka-combine-0", "kafka", cmd); err != nil {
			logf(log, "  预建 Kafka topic %s 跳过: %v", t.topic, err)
			continue
		}
		insync := fmt.Sprintf("env -u JMX_PORT kafka-configs.sh --bootstrap-server localhost:9092 --alter --entity-type topics --entity-name %s --add-config min.insync.replicas=1", t.topic)
		_ = execInPod(ctx, cs, ns, "kafka-kafka-combine-0", "kafka", insync)
		ok++
	}
	offsets := "env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --create --if-not-exists --topic __consumer_offsets --partitions 50 --replication-factor 1 --config cleanup.policy=compact --config segment.bytes=104857600"
	if err := execInPod(ctx, cs, ns, "kafka-kafka-combine-0", "kafka", offsets); err == nil {
		_ = execInPod(ctx, cs, ns, "kafka-kafka-combine-0", "kafka",
			"env -u JMX_PORT kafka-configs.sh --bootstrap-server localhost:9092 --alter --entity-type topics --entity-name __consumer_offsets --add-config min.insync.replicas=1")
		ok++
	}
	logf(log, "  Kafka topic 预建完成（%d 个成功，共 %d 个）", ok, len(base)+1)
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

// execSQL 在 MySQL pod 里执行一段 SQL（通过 stdin 传入，用于 tbos ddl 等模板初始化）。
func execSQL(ctx context.Context, cs *cluster.ClientSet, ns, sql string, log io.Writer) error {
	cli := cs.K8sClient.ClientSet
	req := cli.CoreV1().RESTClient().Post().
		Resource("pods").Name("mysql-mysql-0").Namespace(ns).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: "mysql",
			Command:   []string{"mysql", "-h127.0.0.1", "-uroot", "-pcnit", "tbos"},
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
