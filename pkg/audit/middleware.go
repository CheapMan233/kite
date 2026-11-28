package audit

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// Middleware 记录所有 admin 变更操作（POST/PUT/PATCH/DELETE）到审计日志。
// 挂在 /api/v1/admin 组上，后续新增的页面操作也会自动被记录，无需逐个手写。
func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		method := c.Request.Method
		if method == http.MethodGet || method == http.MethodHead {
			return
		}

		userVal, ok := c.Get("user")
		if !ok {
			return
		}
		user := userVal.(model.User)

		opType := map[string]string{
			http.MethodPut:   "update",
			http.MethodPatch: "update",
			http.MethodDelete: "delete",
		}[method]
		if method == http.MethodPost {
			opType = postOperationType(c.Request.URL.Path)
		}

		resourceType, resourceName := extractResource(c.Request.URL.Path)

		success := c.Writer.Status() >= 200 && c.Writer.Status() < 300
		errMsg := ""
		if !success {
			errMsg = http.StatusText(c.Writer.Status())
		}

		history := model.ResourceHistory{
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

// postOperationType POST 默认 create；若路径末尾是动词（uninstall/import/provision/ssh），用动词。
func postOperationType(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 {
		return "create"
	}
	switch segs[len(segs)-1] {
	case "uninstall", "import", "provision", "ssh":
		return segs[len(segs)-1]
	}
	return "create"
}

// extractResource 从路径解析资源类型与名称，例如 /api/v1/admin/clusters/3 → clusters / 3。
func extractResource(path string) (string, string) {
	const prefix = "/api/v1/admin/"
	if !strings.HasPrefix(path, prefix) {
		return "admin", strings.Trim(path, "/")
	}
	rest := strings.TrimPrefix(path, prefix)
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	if len(segs) == 0 {
		return "admin", ""
	}
	return segs[0], strings.Join(segs[1:], "/")
}
