package environment

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zxh326/kite/pkg/cluster"
)

// LocalStorageClass 是本地盘存储类名（与 173.2 现场一致，Kafka 等 chart 默认就用它）。
const LocalStorageClass = "local-storage"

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

// ensureLocalPVs 为某个组件在指定命名空间按节点创建本地 PV，
// PV 名与路径都带命名空间（避免 middleware 与 pess-test 等多环境互相占用同一批 PV），
// 路径用宿主目录 /data/<comp>/<ns>/<node>，由 kubelet 在挂载时自动创建。
func ensureLocalPVs(ctx context.Context, cs *cluster.ClientSet, ns, comp, size string, perNode int, log io.Writer) error {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	qty, err := resource.ParseQuantity(size)
	if err != nil {
		return fmt.Errorf("容量 %q 非法: %w", size, err)
	}
	cli := cs.K8sClient.ClientSet.CoreV1().PersistentVolumes()
	created := 0
	for _, n := range nodes.Items {
		for i := 0; i < perNode; i++ {
			name := fmt.Sprintf("%s-%s-%s-%d", comp, ns, n.Name, i)
			if _, err := cli.Get(ctx, name, metav1.GetOptions{}); err == nil {
				continue
			}
			path := fmt.Sprintf("/data/%s/%s", comp, ns)
			if perNode > 1 {
				path = fmt.Sprintf("/data/%s/%s/%s-%d", comp, ns, n.Name, i)
			} else {
				path = fmt.Sprintf("/data/%s/%s/%s", comp, ns, n.Name)
			}
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: corev1.PersistentVolumeSpec{
					Capacity:                      corev1.ResourceList{corev1.ResourceStorage: qty},
					AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
					StorageClassName:              LocalStorageClass,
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
		logf(log, "  local-storage PV：%s 每节点 %d 个 %s（新建 %d）", comp, perNode, size, created)
	}
	return nil
}

func ptrReclaim(v corev1.PersistentVolumeReclaimPolicy) *corev1.PersistentVolumeReclaimPolicy {
	return &v
}

func ptrBinding(v storagev1.VolumeBindingMode) *storagev1.VolumeBindingMode { return &v }

func ptrBool(v bool) *bool { return &v }
