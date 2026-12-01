package audit

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// Middleware 记录所有变更操作（POST/PUT/PATCH/DELETE）到审计日志。
// 挂在 /api/v1 与 /api/v1/admin 上，新增接口自动被记录，无需逐个手写。
func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		method := c.Request.Method
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			return
		}

		userVal, ok := c.Get("user")
		if !ok {
			return
		}
		user := userVal.(model.User)

		opType := map[string]string{
			http.MethodPut:    "update",
			http.MethodPatch:  "update",
			http.MethodDelete: "delete",
		}[method]
		if method == http.MethodPost {
			opType = postOperationType(c.Request.URL.Path)
		}

		resourceType, resourceName := extractResource(c.Request.URL.Path)
		if q := safeQuery(c.Request.URL.RawQuery); q != "" {
			resourceName = resourceName + "?" + q
		}

		success := c.Writer.Status() >= 200 && c.Writer.Status() < 300
		errMsg := ""
		if !success {
			errMsg = http.StatusText(c.Writer.Status())
		}

		history := model.ResourceHistory{
			ClusterName:   clusterName(c),
			ResourceType:  resourceType,
			ResourceName:  resourceName,
			OperationType: opType,
			Success:       success,
			ErrorMessage:  errMsg,
			OperatorID:    user.ID,
		}
		_ = model.DB.Create(&history).Error
	}
}

// postOperationType POST 默认 create；若路径末尾是动词，用该动词作为操作类型。
func postOperationType(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 {
		return "create"
	}
	switch segs[len(segs)-1] {
	case "uninstall", "import", "provision", "ssh", "lock", "sync", "restart", "rollback":
		return segs[len(segs)-1]
	}
	return "create"
}

// extractResource 从路径解析资源类型与名称：
//
//	/api/v1/admin/clusters/3                     → clusters / 3
//	/api/v1/registry/tags                        → registry / tags
//	/api/v1/env-scripts/5                        → env-scripts / 5
//	/api/v1/_clusters/1.2.3.4/env-templates/5    → env-templates / 1.2.3.4/5
func extractResource(path string) (string, string) {
	p := strings.TrimPrefix(path, "/api/v1/")
	p = strings.TrimPrefix(p, "admin/")
	segs := strings.Split(strings.Trim(p, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return "admin", ""
	}
	if segs[0] == "_clusters" && len(segs) >= 3 {
		cluster := segs[1]
		rest := segs[2:]
		return rest[0], cluster + "/" + strings.Join(rest[1:], "/")
	}
	return segs[0], strings.Join(segs[1:], "/")
}

// clusterName 取本次请求作用的集群：路径里的 _clusters/:cluster 优先，其次是 x-cluster-name 头。
func clusterName(c *gin.Context) string {
	if v := c.Param("cluster"); v != "" {
		return v
	}
	return strings.TrimSpace(c.GetHeader("x-cluster-name"))
}

// safeQuery 只保留有助于追溯的业务参数，避免把 token 之类的敏感值写进审计。
func safeQuery(raw string) string {
	if raw == "" {
		return ""
	}
	keep := map[string]bool{
		"project": true, "repo": true, "tag": true,
		"namespace": true, "name": true, "version": true,
	}
	parts := strings.Split(raw, "&")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		k := part
		if i := strings.Index(part, "="); i >= 0 {
			k = part[:i]
		}
		if keep[k] {
			out = append(out, part)
		}
	}
	res := strings.Join(out, "&")
	if len(res) > 200 {
		res = res[:200]
	}
	return res
}
