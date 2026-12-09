package environment

import (
	"context"
	"fmt"
	"sort"

	"github.com/zxh326/kite/pkg/cluster"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 本文件是 k8s-deploy/internal/rsplan 的移植版：按节点容量把中间件资源规整成
// 「缩档系数 scale（1.00 → 0.10，步长 0.05）」下的 requests/limits，并联动 JVM 堆。
// 目的是让页面下发出来的中间件参数与 deploy CLI 的基线规划一致：
//   - 3×16GiB 机器自动降档（否则 ES/TIKV/Kafka broker 的 requests 之和超过可分配量，Pod 永远 Pending）
//   - 32GiB/64GiB 机器自动给足默认档
//   - ES 的 javaOpts、Kafka 的 heapOpts 跟着 limits 走，避免「limits 小、堆还按 2g 配」被 OOMKilled

// mwRes 是 CPU(毫核)/内存(MiB) 的一对值。
type mwRes struct {
	cpu int64
	mem int64
}

// mwSpec 是一个组件（或组件的某个角色）的资源规格。
type mwSpec struct {
	component string // elasticsearch / tdengine / tidb / redis / kafka / mysql
	block     string // tidb: pd/tikv/tidb；kafka: controller/broker；redis: master/replica
	replicas  int
	req       mwRes
	lim       mwRes
	floor     mwRes
}

// mwProfile 是默认规格表（与 k8s-deploy 的 DefaultProfile 保持一致）。
func mwProfile() []mwSpec {
	return []mwSpec{
		{"elasticsearch", "", 3, mwRes{2000, 4096}, mwRes{4000, 8192}, mwRes{250, 1024}},
		{"tdengine", "", 3, mwRes{4000, 8192}, mwRes{8000, 16384}, mwRes{500, 1024}},
		{"tidb", "tikv", 3, mwRes{4000, 8192}, mwRes{8000, 16384}, mwRes{500, 1024}},
		{"tidb", "tidb", 2, mwRes{2000, 4096}, mwRes{4000, 8192}, mwRes{250, 512}},
		{"tidb", "pd", 3, mwRes{1000, 2048}, mwRes{2000, 4096}, mwRes{100, 256}},
		{"redis", "master", 1, mwRes{200, 128}, mwRes{1000, 2048}, mwRes{100, 64}},
		{"redis", "replica", 2, mwRes{200, 128}, mwRes{1000, 2048}, mwRes{100, 64}},
		{"kafka", "controller", 3, mwRes{250, 512}, mwRes{500, 1024}, mwRes{250, 512}},
		{"kafka", "broker", 3, mwRes{250, 768}, mwRes{500, 1536}, mwRes{250, 768}},
		{"mysql", "", 3, mwRes{1000, 2048}, mwRes{2000, 4096}, mwRes{500, 1024}},
	}
}

// mwPlan 是规划结果：scale + 每个规格算出的 requests/limits。
type mwPlan struct {
	scale  float64
	bySpec map[string]mwRes // key: component/block -> requests
	lim    map[string]mwRes // key: component/block -> limits
}

func mwKey(component, block string) string {
	if block == "" {
		return component
	}
	return component + "/" + block
}

func ceilTo(v, grid int64) int64 {
	if v <= 0 {
		return 0
	}
	if r := v % grid; r != 0 {
		v += grid - r
	}
	return v
}

func atLeast(a, b mwRes) mwRes {
	if b.cpu > a.cpu {
		a.cpu = b.cpu
	}
	if b.mem > a.mem {
		a.mem = b.mem
	}
	return a
}

// planMiddlewareResources 按节点容量求最大可装下的缩档系数。
// 预算 = 节点可分配 - 系统预留（500m / 2GiB），再打 9 折给平台/业务分账留余量。
func planMiddlewareResources(ctx context.Context, cs *cluster.ClientSet) *mwPlan {
	nodes, err := cs.K8sClient.ClientSet.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 {
		return nil
	}
	type nodeCap struct {
		name     string
		cpu, mem int64
		usedCPU  int64
		usedMem  int64
	}
	var caps []nodeCap
	for _, n := range nodes.Items {
		cpu := n.Status.Capacity.Cpu().MilliValue()
		mem := n.Status.Capacity.Memory().Value() / (1024 * 1024)
		if cpu <= 0 || mem <= 0 {
			continue
		}
		budgetCPU := int64(float64(cpu-500) * 0.9)
		budgetMem := int64(float64(mem-2048) * 0.9)
		if budgetCPU < 0 {
			budgetCPU = cpu
		}
		if budgetMem < 0 {
			budgetMem = mem
		}
		caps = append(caps, nodeCap{name: n.Name, cpu: budgetCPU, mem: budgetMem})
	}
	if len(caps) == 0 {
		return nil
	}
	sort.Slice(caps, func(i, j int) bool { return caps[i].name < caps[j].name })

	profile := mwProfile()
	for step := 0; step <= 18; step++ {
		scale := 1.0 - float64(step)*0.05
		demandCPU := map[string]int64{}
		demandMem := map[string]int64{}
		ok := true
		for _, s := range profile {
			for i := 0; i < s.replicas; i++ {
				nc := caps[i%len(caps)]
				cpu := ceilTo(int64(float64(s.req.cpu)*scale), 10)
				mem := ceilTo(int64(float64(s.req.mem)*scale), 16)
				if cpu < s.floor.cpu {
					cpu = s.floor.cpu
				}
				if mem < s.floor.mem {
					mem = s.floor.mem
				}
				demandCPU[nc.name] += cpu
				demandMem[nc.name] += mem
			}
		}
		for _, nc := range caps {
			if demandCPU[nc.name] > nc.cpu || demandMem[nc.name] > nc.mem {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		plan := &mwPlan{scale: scale, bySpec: map[string]mwRes{}, lim: map[string]mwRes{}}
		for _, s := range profile {
			key := mwKey(s.component, s.block)
			req := atLeast(mwRes{
				ceilTo(int64(float64(s.req.cpu)*scale), 10),
				ceilTo(int64(float64(s.req.mem)*scale), 16),
			}, s.floor)
			lim := mwRes{
				ceilTo(int64(float64(s.lim.cpu)*scale), 10),
				ceilTo(int64(float64(s.lim.mem)*scale), 16),
			}
			// limits 至少是 requests 的 2 倍（deploy 默认档就是这么定的），否则压太死直接 OOMKill
			if lim.cpu < req.cpu*2 {
				lim.cpu = req.cpu * 2
			}
			if lim.mem < req.mem*2 {
				lim.mem = req.mem * 2
			}
			plan.bySpec[key] = req
			plan.lim[key] = lim
		}
		return plan
	}
	return nil
}

// cpuString 把毫核格式化成 chart 能接受的形式（整数核或 xxxm）。
func cpuString(milli int64) string {
	if milli%1000 == 0 {
		return fmt.Sprintf("%d", milli/1000)
	}
	return fmt.Sprintf("%dm", milli)
}

func memString(mib int64) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%dGi", mib/1024)
	}
	return fmt.Sprintf("%dMi", mib)
}

// heapMiB 由内存 limits 推 JVM 堆：取一半并夹在 [min,max]，向下取 64MiB 栅格。
func heapMiB(limitMiB, minMiB, maxMiB int64) int64 {
	h := limitMiB / 2
	if h < minMiB {
		h = minMiB
	}
	if h > maxMiB {
		h = maxMiB
	}
	if r := h % 64; r != 0 {
		h -= r
	}
	if h < minMiB {
		h = minMiB
	}
	return h
}

// planResourcesValues 生成 requests+limits 两个独立值的 resources 块。
func planResourcesValues(req, lim mwRes) map[string]interface{} {
	return map[string]interface{}{
		"requests": map[string]interface{}{"cpu": cpuString(req.cpu), "memory": memString(req.mem)},
		"limits":   map[string]interface{}{"cpu": cpuString(lim.cpu), "memory": memString(lim.mem)},
	}
}
