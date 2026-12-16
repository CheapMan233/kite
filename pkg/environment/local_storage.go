package environment

import (
	"context"
	"fmt"
	"io"
	"sort"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zxh326/kite/pkg/cluster"
)

// LocalStorageClass 是本地盘存储类名（与 173.2 现场一致，Kafka 等 chart 默认就用它）。
const LocalStorageClass = "local-storage"

// LocalStorageClassName 返回组件专属的本地盘存储类名。
// 多个组件共用 local-storage 时，容量 >= 请求量的 PV 会互相抢绑（实际踩过：ES 的 PV 被
// TiDB PD 绑走、TDengine 的盘被 ES 绑走，Kafka 因此找不到可用 PV），按组件拆开就不会串。
func LocalStorageClassName(comp string) string {
	return "local-" + comp
}

// ensureLocalStorageClassFor 保证组件专属的 no-provisioner 存储类存在。
func ensureLocalStorageClassFor(ctx context.Context, cs *cluster.ClientSet, comp string) (string, error) {
	name := LocalStorageClassName(comp)
	cli := cs.K8sClient.ClientSet.StorageV1().StorageClasses()
	if _, err := cli.Get(ctx, name, metav1.GetOptions{}); err == nil {
		return name, nil
	} else if !apierrors.IsNotFound(err) {
		return name, err
	}
	sc := &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: name},
		Provisioner:          "kubernetes.io/no-provisioner",
		ReclaimPolicy:        ptrReclaim(corev1.PersistentVolumeReclaimRetain),
		VolumeBindingMode:    ptrBinding(storagev1.VolumeBindingWaitForFirstConsumer),
		AllowVolumeExpansion: ptrBool(false),
	}
	if _, err := cli.Create(ctx, sc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return name, err
	}
	return name, nil
}

// ensureLocalStorageClass 保证集群有 local-storage 这个 no-provisioner 存储类。
// 静态 local PV 由 ensureLocalPVs 预创建（等价于 173.2 现场 /data/kafka/... 的做法）。
func ensureLocalStorageClass(ctx context.Context, cs *cluster.ClientSet) error {
	cli := cs.K8sClient.ClientSet.StorageV1().StorageClasses()
	if _, err := cli.Get(ctx, LocalStorageClass, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	sc := &storagev1.StorageClass{
		ObjectMeta:           metav1.ObjectMeta{Name: LocalStorageClass},
		Provisioner:          "kubernetes.io/no-provisioner",
		ReclaimPolicy:        ptrReclaim(corev1.PersistentVolumeReclaimRetain),
		VolumeBindingMode:    ptrBinding(storagev1.VolumeBindingWaitForFirstConsumer),
		AllowVolumeExpansion: ptrBool(false),
	}
	_, err := cli.Create(ctx, sc, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// localPVSchema 定义「与现网 /data 布局一致」的 PV 命名/路径规则（来自 k8s-deploy 的
// internal/config/placement.go 的 componentSchemas，逐字段对齐）：
//   - PV 名：mysql-pv-%d / es-pv-%d / tdengine-data-%d / tidb-pd-%d / kafka-controller-data-%d ...
//   - 绑定：用 claimRef 锁到具体 PVC（data-mysql-mysql-%d / data-elasticsearch-%d ...）
//   - 路径：/data/mysql/mysql-%d、/data/elasticsearch/elasticsearch-%d、/data/tdengine/tdengine-%d/data ...
//
// 这样页面下发出来的 PV/目录与 deploy CLI、与现网 173.8 的 /data 结构完全一致，
// 基线导出后可以用 deploy 接管、也能复用现网已有数据卷。
type localPVSchema struct {
	pvPrefix    string
	claimPrefix string
	pathFmt     string
	replicas    int
}

var localPVSchemas = map[string]localPVSchema{
	"mysql":         {"mysql-pv-%d", "data-mysql-mysql-%d", "/data/mysql/mysql-%d", 3},
	"elasticsearch": {"es-pv-%d", "data-elasticsearch-%d", "/data/elasticsearch/elasticsearch-%d", 3},
	"tdengine-data": {"tdengine-data-%d", "data-tdengine-%d", "/data/tdengine/tdengine-%d/data", 3},
	"tdengine-log":  {"tdengine-log-%d", "log-tdengine-%d", "/data/tdengine/tdengine-%d/log", 3},
	"tidb-pd":       {"tidb-pd-%d", "pd-tidb-pd-%d", "/data/tidb/pd-%d", 3},
	"tidb-tikv":     {"tidb-tikv-%d", "tikv-tidb-tikv-%d", "/data/tidb/tikv-%d", 3},
	"kafka":         {"kafka-controller-data-%d", "data-kafka-kafka-controller-%d", "/data/kafka/kraft-controller-%d", 3},
}

// ensureLocalPVs 为某个组件在指定命名空间按节点创建本地 PV。
// 共享中间件用「现网布局」（claimRef 锁 PVC + /data/<comp>/<comp>-<i>），
// 隔离环境仍用旧的 /data/<comp>/<ns>/<node>（内嵌清单的 PVC 绑的是组件专属存储类）。
func ensureLocalPVs(ctx context.Context, cs *cluster.ClientSet, ns, comp, size string, perNode int, log io.Writer) error {
	return ensureLocalPVsWithSC(ctx, cs, ns, comp, comp, size, perNode, log)
}

// ensureLocalPVsWithSC 同 ensureLocalPVs，但 PV 名/路径用 nameComp、存储类用 scComp：
// TDengine 的 data 和 log 是两套 PV，却共用同一个 chart 存储类（local-tdengine），
// 名字前缀必须区分开，否则两套 PV 会重名。
func ensureLocalPVsWithSC(ctx context.Context, cs *cluster.ClientSet, ns, nameComp, scComp, size string, perNode int, log io.Writer) error {
	if schema, ok := localPVSchemas[nameComp]; ok && !isIsolatedEnv(ctx) {
		// chart 的 PVC 写的是组件专属存储类（local-tdengine 等），PV 用同一个类，
		// 保证 claimRef 失效（重建集群）后 PVC 仍能按 storageClass 正常匹配到 PV。
		sc, err := ensureLocalStorageClassFor(ctx, cs, scComp)
		if err != nil {
			return fmt.Errorf("创建存储类 %s 失败: %w", LocalStorageClassName(scComp), err)
		}
		return ensureLocalPVsBySchema(ctx, cs, ns, schema, size, sc, log)
	}
	return ensureLocalPVsLegacy(ctx, cs, ns, nameComp, scComp, size, perNode, log)
}

// ensureRedisPVs redis 的 PVC 名由 chart 决定（redis-data-redis-master-0 / -replica-0），
// 路径与现网一致 /data/redis/redis-pv-bitnami-<i>，存储类仍是组件专属 local-redis。
func ensureRedisPVs(ctx context.Context, cs *cluster.ClientSet, ns, size string, log io.Writer) error {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		names = append(names, n.Name)
	}
	sort.Strings(names)
	qty, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("容量 %q 非法: %w", size, err)
	}
	sc, err := ensureLocalStorageClassFor(ctx, cs, "redis")
	if err != nil {
		return fmt.Errorf("创建存储类 %s 失败: %w", sc, err)
	}
	cli := cs.K8sClient.ClientSet.CoreV1().PersistentVolumes()
	specs := []struct{ pv, claim, path string }{
		{"redis-pv-0", "redis-data-redis-master-0", "/data/redis/redis-pv-bitnami-0"},
		{"redis-pv-1", "redis-data-redis-replica-0", "/data/redis/redis-pv-bitnami-1"},
		{"redis-pv-2", "redis-data-redis-replica-1", "/data/redis/redis-pv-bitnami-2"},
	}
	created := 0
	for i, sp := range specs {
		if _, err := cli.Get(ctx, sp.pv, metav1.GetOptions{}); err == nil {
			continue
		}
		node := names[i%len(names)]
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: sp.pv},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: qty},
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				StorageClassName:              sc,
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: sp.path},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{
					Required: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "kubernetes.io/hostname",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{node},
							}},
						}},
					},
				},
				ClaimRef: &corev1.ObjectReference{
					Kind: "PersistentVolumeClaim", APIVersion: "v1", Namespace: ns, Name: sp.claim,
				},
			},
		}
		if _, err := cli.Create(ctx, pv, metav1.CreateOptions{}); err != nil {
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			return fmt.Errorf("创建 PV %s 失败: %w", sp.pv, err)
		}
		created++
	}
	if log != nil {
		logf(log, "  local PV（现网布局）：redis-pv 共 %d 个 %s（新建 %d，存储类 %s）", len(specs), size, created, sc)
	}
	return nil
}

// ensureLocalPVsBySchema 按现网布局建 PV：PV 名/路径/PVC 都带序号，nodeAffinity 锁到第 i 台节点。
// sc 是 PV 的存储类：共享中间件 chart 的 PVC 写的是组件专属类（local-mysql 等），
// PV 必须用同一个类，否则 claimRef 一失效（如重建集群后）PVC 就 Pending。
func ensureLocalPVsBySchema(ctx context.Context, cs *cluster.ClientSet, ns string, schema localPVSchema, size, sc string, log io.Writer) error {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		names = append(names, n.Name)
	}
	sort.Strings(names)
	qty, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("容量 %q 非法: %w", size, err)
	}
	if sc == "" {
		if err := ensureLocalStorageClass(ctx, cs); err != nil {
			return fmt.Errorf("创建存储类失败: %w", err)
		}
		sc = LocalStorageClass
	}
	cli := cs.K8sClient.ClientSet.CoreV1().PersistentVolumes()
	created := 0
	for i := 0; i < schema.replicas && i < len(names); i++ {
		pvName := fmt.Sprintf(schema.pvPrefix, i)
		if _, err := cli.Get(ctx, pvName, metav1.GetOptions{}); err == nil {
			continue
		}
		node := names[i]
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: pvName},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: qty},
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				StorageClassName:              sc,
				// hostPath：kubelet 自动建目录（现网 PV 也用 local 路径，但目录由 deploy 的 mkdirs 建）
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: fmt.Sprintf(schema.pathFmt, i)},
				},
				NodeAffinity: &corev1.VolumeNodeAffinity{
					Required: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      "kubernetes.io/hostname",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{node},
							}},
						}},
					},
				},
				// 锁到具体 PVC，等价于现网 PV 的 claimRef：序号 i 的副本只会落第 i 台节点
				ClaimRef: &corev1.ObjectReference{
					Kind:       "PersistentVolumeClaim",
					APIVersion: "v1",
					Namespace:  ns,
					Name:       fmt.Sprintf(schema.claimPrefix, i),
				},
			},
		}
		if _, err := cli.Create(ctx, pv, metav1.CreateOptions{}); err != nil {
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			return fmt.Errorf("创建 PV %s 失败: %w", pvName, err)
		}
		created++
	}
	if log != nil {
		logf(log, "  local PV（现网布局）：%s 共 %d 个 %s（新建 %d，存储类 %s）", schema.pvPrefix, schema.replicas, size, created, sc)
	}
	return nil
}

// ensureLocalPVsLegacy 是隔离环境用的旧布局：/data/<comp>/<ns>/<node>，组件专属存储类。
func ensureLocalPVsLegacy(ctx context.Context, cs *cluster.ClientSet, ns, nameComp, scComp, size string, perNode int, log io.Writer) error {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	qty, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("容量 %q 非法: %w", size, err)
	}
	// PV 用组件专属存储类，避免不同组件的 PV 被别的 PVC 抢绑
	sc, err := ensureLocalStorageClassFor(ctx, cs, scComp)
	if err != nil {
		return fmt.Errorf("创建存储类 %s 失败: %w", sc, err)
	}
	cli := cs.K8sClient.ClientSet.CoreV1().PersistentVolumes()
	created := 0
	for _, n := range nodes.Items {
		for i := 0; i < perNode; i++ {
			name := fmt.Sprintf("%s-%s-%s-%d", nameComp, ns, n.Name, i)
			if existing, err := cli.Get(ctx, name, metav1.GetOptions{}); err == nil {
				// Released 的 PV 说明它绑过一个已删掉的 PVC，claimRef 会把新 PVC 挡在外面，
				// 重新下发时（比如删了集群又建一遍）会卡在 Pending，这里清掉旧引用让它重新可用。
				if existing.Status.Phase == corev1.VolumeReleased && existing.Spec.ClaimRef != nil {
					existing.Spec.ClaimRef = nil
					if _, err := cli.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
						logf(log, "  [警告] 复用 Released PV %s 失败: %v", name, err)
					} else {
						logf(log, "  复用已释放的 PV：%s", name)
					}
				}
				continue
			}
			path := fmt.Sprintf("/data/%s/%s", nameComp, ns)
			if perNode > 1 {
				path = fmt.Sprintf("/data/%s/%s/%s-%d", nameComp, ns, n.Name, i)
			} else {
				path = fmt.Sprintf("/data/%s/%s/%s", nameComp, ns, n.Name)
			}
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: corev1.PersistentVolumeSpec{
					Capacity:                      corev1.ResourceList{corev1.ResourceStorage: qty},
					AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
					StorageClassName:              sc,
					// hostPath 而非 local：kubelet 会自动创建目录，省掉“路径不存在挂载失败”
					PersistentVolumeSource: corev1.PersistentVolumeSource{
						HostPath: &corev1.HostPathVolumeSource{Path: path},
					},
					NodeAffinity: &corev1.VolumeNodeAffinity{
						Required: &corev1.NodeSelector{
							NodeSelectorTerms: []corev1.NodeSelectorTerm{{
								MatchExpressions: []corev1.NodeSelectorRequirement{{
									Key:      "kubernetes.io/hostname",
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{n.Name},
								}},
							}},
						},
					},
				},
			}
			if _, err := cli.Create(ctx, pv, metav1.CreateOptions{}); err != nil {
				if apierrors.IsAlreadyExists(err) {
					continue
				}
				return fmt.Errorf("创建 PV %s 失败: %w", name, err)
			}
			created++
		}
	}
	if log != nil {
		logf(log, "  local-storage PV：%s 每节点 %d 个 %s（新建 %d，存储类 %s）", nameComp, perNode, size, created, sc)
	}
	return nil
}

func ptrReclaim(v corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolumeReclaimPolicy {
	return &v
}

// ensureServiceAlias 以已有 Service 为模板建一个别名 Service（幂等）。
// 业务二进制的默认地址写死成 `mysql.middleware` / `kafka.middleware`，而中间件实际叫
// `tidb-tidb` / `kafka-kafka`；加一个同名别名就不用改业务侧配置。
func ensureServiceAlias(ctx context.Context, cs *cluster.ClientSet, ns, alias, source string) error {
	cli := cs.K8sClient.ClientSet.CoreV1().Services(ns)
	src, err := cli.Get(ctx, source, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("读取源 Service %s 失败: %w", source, err)
	}
	ports := make([]corev1.ServicePort, 0, len(src.Spec.Ports))
	for _, p := range src.Spec.Ports {
		p.NodePort = 0
		ports = append(ports, p)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: alias, Namespace: ns, Labels: src.Labels},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: src.Spec.Selector,
			Ports:    ports,
		},
	}
	if _, err := cli.Get(ctx, alias, metav1.GetOptions{}); err == nil {
		_, err = cli.Update(ctx, svc, metav1.UpdateOptions{})
		return err
	}
	_, err = cli.Create(ctx, svc, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func ptrBinding(v storagev1.VolumeBindingMode) *storagev1.VolumeBindingMode { return &v }

func ptrBool(v bool) *bool { return &v }
