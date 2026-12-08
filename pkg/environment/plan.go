package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

// ResourceUsage 一组资源占用（CPU 单位核，内存/存储单位 GiB）。
type ResourceUsage struct {
	CPU     float64 `json:"cpu"`
	Memory  float64 `json:"memory"`
	Pods    int     `json:"pods"`
	Storage float64 `json:"storage"`
}

func (r *ResourceUsage) add(o ResourceUsage) {
	r.CPU += o.CPU
	r.Memory += o.Memory
	r.Pods += o.Pods
	r.Storage += o.Storage
}

// PlanStep 单个步骤的资源预估。
type PlanStep struct {
	Name string `json:"name"`
	Type string `json:"type"`
	ResourceUsage
	Err string `json:"err,omitempty"`
}

// PlanResult 下发前的资源预估结果。
type PlanResult struct {
	Namespace string        `json:"namespace"`
	Steps     []PlanStep    `json:"steps"`
	Total     ResourceUsage `json:"total"`
	Cluster   struct {
		AllocatableCPU    float64 `json:"allocatableCpu"`
		AllocatableMemory float64 `json:"allocatableMemory"`
		UsedCPU           float64 `json:"usedCpu"`
		UsedMemory        float64 `json:"usedMemory"`
		FreeCPU           float64 `json:"freeCpu"`
		FreeMemory        float64 `json:"freeMemory"`
	} `json:"cluster"`
	Fits     bool     `json:"fits"`
	Warnings []string `json:"warnings"`
}

type containerResources struct {
	Resources struct {
		Requests map[string]string `json:"requests"`
	} `json:"resources"`
}

type workloadDoc struct {
	Kind string `json:"kind"`
	Spec struct {
		Replicas *int32 `json:"replicas"`
		Template struct {
			Spec struct {
				Containers     []containerResources `json:"containers"`
				InitContainers []containerResources `json:"initContainers"`
			} `json:"spec"`
		} `json:"template"`
		Resources struct {
			Requests map[string]string `json:"requests"`
		} `json:"resources"`
	} `json:"spec"`
}

// estimateManifests 统计一段多文档 YAML 里的 Pod 数与 requests，以及 PVC 的存储申请。
func estimateManifests(manifest string) ResourceUsage {
	var u ResourceUsage
	for _, doc := range strings.Split(manifest, "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var w workloadDoc
		if err := yaml.Unmarshal([]byte(doc), &w); err != nil {
			continue
		}
		switch w.Kind {
		case "Deployment", "StatefulSet", "ReplicaSet", "Job":
			replicas := 1
			if w.Spec.Replicas != nil {
				replicas = int(*w.Spec.Replicas)
			}
			if replicas <= 0 {
				replicas = 1
			}
			u.Pods += replicas
			for _, c := range append(w.Spec.Template.Spec.Containers, w.Spec.Template.Spec.InitContainers...) {
				cpu, mem := parseRequests(c.Resources.Requests)
				u.CPU += cpu * float64(replicas)
				u.Memory += mem * float64(replicas)
			}
		case "DaemonSet":
			u.Pods++
			for _, c := range w.Spec.Template.Spec.Containers {
				cpu, mem := parseRequests(c.Resources.Requests)
				u.CPU += cpu
				u.Memory += mem
			}
		case "PersistentVolumeClaim":
			if q, ok := w.Spec.Resources.Requests["storage"]; ok {
				if v, err := resource.ParseQuantity(q); err == nil {
					u.Storage += float64(v.Value()) / (1 << 30)
				}
			}
		}
	}
	return u
}

// parseRequests 解析 resources.requests，返回 核 与 GiB。
func parseRequests(req map[string]string) (float64, float64) {
	var cpu, mem float64
	if q, ok := req["cpu"]; ok {
		if v, err := resource.ParseQuantity(q); err == nil {
			cpu = float64(v.MilliValue()) / 1000
		}
	}
	if q, ok := req["memory"]; ok {
		if v, err := resource.ParseQuantity(q); err == nil {
			mem = float64(v.Value()) / (1 << 30)
		}
	}
	return cpu, mem
}

// clusterHeadroom 汇总全集群可分配量与已申请量。
func clusterHeadroom(ctx context.Context, cs *cluster.ClientSet) (allocCPU, allocMem, usedCPU, usedMem float64) {
	cli := cs.K8sClient.ClientSet
	if nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err == nil {
		for _, n := range nodes.Items {
			allocCPU += float64(n.Status.Allocatable.Cpu().MilliValue()) / 1000
			allocMem += float64(n.Status.Allocatable.Memory().Value()) / (1 << 30)
		}
	}
	if pods, err := cli.CoreV1().Pods("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			for _, c := range append(p.Spec.Containers, p.Spec.InitContainers...) {
				if c.Resources.Requests == nil {
					continue
				}
				req := map[string]string{}
				if q, ok := c.Resources.Requests[corev1.ResourceCPU]; ok {
					req["cpu"] = q.String()
				}
				if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
					req["memory"] = q.String()
				}
				cpu, mem := parseRequests(req)
				usedCPU += cpu
				usedMem += mem
			}
		}
	}
	return
}

// PlanTemplateHandler POST /api/v1/_clusters/:cluster/env-templates/:id/plan
// 下发前 dry-run：按真实 values 渲染每个步骤，估算要占多少 CPU/内存/存储，
// 并结合集群剩余额度给出告警——避免下发到一半把节点压满。
func PlanTemplateHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		Namespace string               `json:"namespace"`
		Steps     []model.TemplateStep `json:"steps"`
	}
	_ = c.ShouldBindJSON(&req)

	var tpl model.EnvironmentTemplate
	if err := model.DB.First(&tpl, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	steps := req.Steps
	if len(steps) == 0 {
		_ = json.Unmarshal([]byte(tpl.Steps), &steps)
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" {
		for _, s := range steps {
			if s.Namespace != "" {
				ns = s.Namespace
				break
			}
		}
	}
	if ns == "" {
		ns = "pess-plan-preview"
	}

	result := PlanResult{Namespace: ns, Steps: []PlanStep{}, Warnings: []string{}}
	ctx := withReadOnlyRender(c.Request.Context())
	for _, s := range steps {
		step := PlanStep{Name: s.Name, Type: s.Type}
		targetNS := s.Namespace
		if targetNS == "" {
			targetNS = ns
		}
		switch s.Type {
		case "helm":
			m, err := renderChart(ctx, cs, targetNS, s.Name, s.Project, s.Chart, s.Version, "", "", io.Discard)
			if err != nil {
				step.Err = err.Error()
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s 渲染失败，未计入预估: %v", s.Name, err))
			} else {
				step.ResourceUsage = estimateManifests(stripNodePorts(m))
			}
		case "builtin":
			if s.Builtin == "middleware" {
				step.ResourceUsage = estimateManifests(middlewareManifests(targetNS))
			}
		}
		if step.Pods == 0 && step.Err == "" && s.Type == "helm" {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s 未声明 resources.requests，无法预估实际占用", s.Name))
		}
		result.Total.add(step.ResourceUsage)
		result.Steps = append(result.Steps, step)
	}

	allocCPU, allocMem, usedCPU, usedMem := clusterHeadroom(ctx, cs)
	result.Cluster.AllocatableCPU = round2(allocCPU)
	result.Cluster.AllocatableMemory = round2(allocMem)
	result.Cluster.UsedCPU = round2(usedCPU)
	result.Cluster.UsedMemory = round2(usedMem)
	freeCPU := allocCPU - usedCPU
	freeMem := allocMem - usedMem
	result.Cluster.FreeCPU = round2(freeCPU)
	result.Cluster.FreeMemory = round2(freeMem)

	result.Total.CPU = round2(result.Total.CPU)
	result.Total.Memory = round2(result.Total.Memory)
	result.Total.Storage = round2(result.Total.Storage)

	result.Fits = result.Total.CPU <= freeCPU && result.Total.Memory <= freeMem
	if result.Total.CPU > freeCPU {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("CPU 不足：需要 %.2f 核，集群剩余 %.2f 核", result.Total.CPU, freeCPU))
	}
	if result.Total.Memory > freeMem {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("内存不足：需要 %.2f GiB，集群剩余 %.2f GiB", result.Total.Memory, freeMem))
	}
	c.JSON(http.StatusOK, result)
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
