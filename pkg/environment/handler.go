package environment

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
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

// GetEnvironmentPodsHandler GET /api/v1/environments/:name/pods
func GetEnvironmentPodsHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	name := c.Param("name")
	pods, err := ListEnvironmentPods(c.Request.Context(), cs, "pess-"+name)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, pods)
}

// DeleteEnvironmentHandler DELETE /api/v1/admin/environments/:name
func DeleteEnvironmentHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	name := c.Param("name")
	if err := DeleteEnvironment(c.Request.Context(), cs, name); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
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
