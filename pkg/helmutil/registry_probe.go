package helmutil

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/zxh326/kite/pkg/common"
)

// ProbeRegistry 在下发前检查镜像仓是否可达（GET /v2/），避免装完才发现拉不到镜像。
func ProbeRegistry(ctx context.Context, registry string) error {
	registry = strings.TrimSpace(registry)
	registry = strings.TrimPrefix(registry, "http://")
	registry = strings.TrimPrefix(registry, "https://")
	registry = strings.TrimRight(registry, "/")
	if registry == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+registry+"/v2/", nil)
	if err != nil {
		return err
	}
	if common.RegistryUsername != "" {
		req.SetBasicAuth(common.RegistryUsername, common.RegistryPassword)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("镜像仓库 %s 不可达: %v", registry, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("镜像仓库 %s 返回 %d（检查地址或账号密码）", registry, resp.StatusCode)
	}
	return nil
}
