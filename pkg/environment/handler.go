package environment

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// provisionTask 环境下发任务的进度与日志。
type provisionTask struct {
	Status string `json:"status"`
	Log    string `json:"log"`
}

var (
	envTaskMu sync.Mutex
	envTasks  = map[string]*provisionTask{}
)

// ListEnvironmentsHandler GET /api/v1/environments
func ListEnvironmentsHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	envs, err := ListEnvironments(c.Request.Context(), cs)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, envs)
}

// ClusterEnvironments 一个集群下的环境列表（不可达时带 error）。
type ClusterEnvironments struct {
	Cluster      string            `json:"cluster"`
	Environments []EnvironmentInfo `json:"environments"`
	Error        string            `json:"error,omitempty"`
}

// ListAllEnvironmentsHandler GET /api/v1/envs
// 跨所有集群聚合环境列表，供环境管理页按集群分页展示；有环境的集群才会出现在结果里。
func ListAllEnvironmentsHandler(cm *cluster.ClusterManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		clusters, err := model.ListClusters()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		out := make([]ClusterEnvironments, 0, len(clusters))
		// 各集群并行拉取：离线集群最多拖 4s，不会串行累加
		type result struct {
			idx  int
			item ClusterEnvironments
			ok   bool
		}
		results := make([]result, len(clusters))
		var wg sync.WaitGroup
		for i, cl := range clusters {
			if !cl.Enable {
				continue
			}
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()
				cs, cerr := cm.GetClientSet(name)
				if cerr != nil {
					return
				}
				ctx, cancel := context.WithTimeout(c.Request.Context(), 4*time.Second)
				defer cancel()
				envs, lerr := ListEnvironments(ctx, cs)
				if lerr != nil || len(envs) == 0 {
					return
				}
				results[i] = result{
					idx:  i,
					item: ClusterEnvironments{Cluster: name, Environments: envs},
					ok:   true,
				}
			}(i, cl.Name)
		}
		wg.Wait()
		for _, r := range results {
			if r.ok {
				out = append(out, r.item)
			}
		}
		c.JSON(http.StatusOK, out)
	}
}

// ProvisionEnvironmentHandler POST /api/v1/admin/environments
func ProvisionEnvironmentHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	var req struct {
		Name string `json:"name"`
		Mode string `json:"mode"` // isolated(默认) | original
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	// 原版形态固定 ns（pess/tbos），不需要环境名；隔离形态必须给合法环境名
	if req.Mode != "original" {
		if name == "" || !isSafeEnvName(name) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "环境名只能包含小写字母、数字和连字符"})
			return
		}
	}
	provision := ProvisionIsolated
	if req.Mode == "original" {
		provision = ProvisionOriginal
	}
	taskID := name + "-" + randSuffix()
	envTaskMu.Lock()
	envTasks[taskID] = &provisionTask{Status: "running"}
	envTaskMu.Unlock()

	go func() {
		var buf strings.Builder
		err := provision(context.Background(), cs, name, &buf)
		envTaskMu.Lock()
		t := envTasks[taskID]
		if err != nil {
			t.Status = "failed"
			buf.WriteString("\n失败: " + err.Error())
		} else {
			t.Status = "success"
		}
		t.Log = buf.String()
		envTaskMu.Unlock()
	}()

	c.JSON(http.StatusAccepted, gin.H{"taskId": taskID, "status": "running"})
}

// GetProvisionStatusHandler GET /api/v1/admin/environments/provision/:id
func GetProvisionStatusHandler(c *gin.Context) {
	envTaskMu.Lock()
	t := envTasks[c.Param("id")]
	envTaskMu.Unlock()
	if t == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "任务不存在"})
		return
	}
	c.JSON(http.StatusOK, t)
}

// resolveEnvNamespace 把「环境名」解析成真实命名空间：
// 共享中间件的环境就叫 middleware，业务环境叫 pess-xxx，两种都要认，
// 不能一律套 "pess-" 前缀（否则 middleware 会被解析成不存在的 pess-middleware）。
func resolveEnvNamespace(ctx context.Context, cs *cluster.ClientSet, name string) string {
	cli := cs.K8sClient.ClientSet.CoreV1().Namespaces()
	if _, err := cli.Get(ctx, name, metav1.GetOptions{}); err == nil {
		return name
	}
	if prefixed := "pess-" + name; prefixed != name {
		if _, err := cli.Get(ctx, prefixed, metav1.GetOptions{}); err == nil {
			return prefixed
		}
	}
	return name
}

// GetEnvironmentPodsHandler GET /api/v1/environments/:name/pods
func GetEnvironmentPodsHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	name := c.Param("name")
	ns := resolveEnvNamespace(c.Request.Context(), cs, name)
	pods, err := ListEnvironmentPods(c.Request.Context(), cs, ns)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, pods)
}

// UpdateEnvMetaHandler PUT /api/v1/environments/:name/meta
// 修改环境的归属人/应用/阶段标签（写在命名空间 labels 上）。
func UpdateEnvMetaHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	name := c.Param("name")
	var meta EnvMeta
	if err := c.ShouldBindJSON(&meta); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ns := resolveEnvNamespace(c.Request.Context(), cs, name)
	if err := SetEnvMeta(c.Request.Context(), cs, ns, meta); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, meta)
}

// DeleteEnvironmentHandler DELETE /api/v1/admin/environments/:name?dropDatabases=true
func DeleteEnvironmentHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	name := c.Param("name")
	dropDB := c.Query("dropDatabases") == "true"
	// 只有 PESS/TBOS 共用那 13 个业务库，其它命名空间（如 middleware）没有「清库」概念
	if dropDB && !sharesBusinessDatabases(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "只有 PESS/TBOS 环境支持同时清理业务库"})
		return
	}
	if err := deleteEnvironment(c.Request.Context(), cs, name, dropDB, c.Writer); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "deleted", "dropDatabases": dropDB})
}

// sharesBusinessDatabases 判断该命名空间是否使用 PESS/TBOS 共用的业务库。
func sharesBusinessDatabases(ns string) bool {
	n := strings.ToLower(strings.TrimSpace(ns))
	return n == "pess" || n == "tbos" || strings.HasPrefix(n, "pess-")
}

// CloneEnvironmentHandler POST /api/v1/environments/clone
// 把源环境（默认 pess-demo1）的资源整体克隆成一个新环境，作为下发工单记录。
func CloneEnvironmentHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	var req struct {
		Source string `json:"source"`
		Target string `json:"target"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	src := strings.TrimSpace(req.Source)
	if src == "" {
		src = "pess-demo1"
	}
	if !strings.HasPrefix(src, "pess-") {
		src = "pess-" + src
	}
	target := strings.TrimSpace(req.Target)
	if target == "" || !isSafeEnvName(target) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标环境名只能包含小写字母、数字和连字符"})
		return
	}
	dst := "pess-" + target
	task := model.DeployTask{
		TemplateName: "克隆 " + src,
		Cluster:      cs.Name,
		Namespace:    dst,
		Status:       "running",
	}
	if err := model.DB.Create(&task).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	go func() {
		w := &taskLogWriter{taskID: task.ID}
		err := CloneEnvironment(context.Background(), cs, src, dst, w)
		status := "success"
		if err != nil {
			status = "failed"
			_, _ = w.Write([]byte("\n失败: " + err.Error()))
		}
		model.DB.Model(&model.DeployTask{}).Where("id = ?", task.ID).Updates(map[string]interface{}{
			"status": status,
			"log":    w.buf.String(),
		})
	}()
	c.JSON(http.StatusAccepted, gin.H{"taskId": task.ID, "status": "running"})
}

func isSafeEnvName(s string) bool {
	if s == "" {
		return false
	}
	for _, ch := range s {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func randSuffix() string {
	return time.Now().Format("150405")
}
