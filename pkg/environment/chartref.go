package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/zxh326/kite/pkg/common"
)

// harborArtifact 是 Harbor artifact 的最小字段（type + tags）。
type harborArtifact struct {
	Type string `json:"type"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
}

// resolveChartRef 把模板步骤里的 version 解析成 OCI chart 的 tag。
//
// Harbor 里同一个仓库可以同时有 IMAGE 与 CHART 两种 artifact（例如 tbos/agent：
// CHART tag=0.1.0、IMAGE tag=20261026T164238）。模板 UI 的「版本」填的是镜像版本，
// 直接拿它去 helm pull 会命中文档不含 descriptors 的镜像 manifest，报
// "manifest does not contain minimum number of descriptors (2), descriptors found: 0"。
//
// 规则：
//   - version 命中 CHART tag → 原样使用；
//   - version 命中 IMAGE tag → chart 用该仓库最新 CHART tag，原值作为镜像版本返回；
//   - 未命中（含空）→ 用最新 CHART tag。
func resolveChartRef(ctx context.Context, project, chart, version string) (chartVersion, imageVersion string) {
	arts, err := harborArtifacts(ctx, project, chart)
	if err != nil {
		return "", ""
	}
	var chartTags, imageTags []string
	for _, a := range arts {
		for _, t := range a.Tags {
			switch strings.ToUpper(a.Type) {
			case "CHART":
				chartTags = append(chartTags, t.Name)
			case "IMAGE":
				imageTags = append(imageTags, t.Name)
			}
		}
	}
	if len(chartTags) == 0 {
		return "", ""
	}
	sort.Strings(chartTags)
	for _, t := range chartTags {
		if t == version {
			return version, ""
		}
	}
	latest := chartTags[len(chartTags)-1]
	for _, t := range imageTags {
		if t == version {
			return latest, version
		}
	}
	return latest, ""
}

func harborArtifacts(ctx context.Context, project, repo string) ([]harborArtifact, error) {
	u := common.RegistryURL + "/api/v2.0/projects/" + url.PathEscape(project) +
		"/repositories/" + url.PathEscape(repo) + "/artifacts?page_size=50&with_tag=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(common.RegistryUsername, common.RegistryPassword)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errNotFound
	}
	var out []harborArtifact
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

var errNotFound = &notFoundError{}

type notFoundError struct{}

func (*notFoundError) Error() string { return "not found" }

// verifyChartPullable 检查 Harbor 里该 chart 的 manifest 是否真能拉到。
// Harbor 里会出现「tag 还在、manifest blob 丢了」的坏 artifact，此时 helm pull 只报
// `not found`，很容易误判成网络或权限问题，所以下发前先探一遍。
func verifyChartPullable(ctx context.Context, project, chart, version string) error {
	cv, _ := resolveChartRef(ctx, project, chart, version)
	if cv == "" {
		return fmt.Errorf("中心仓里没有 %s/%s 的 chart 版本", project, chart)
	}
	u := common.RegistryURL + "/v2/" + url.PathEscape(project) + "/" + url.PathEscape(chart) +
		"/manifests/" + url.PathEscape(cv)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(common.RegistryUsername, common.RegistryPassword)
	req.Header.Set("Accept",
		"application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("访问中心仓失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("chart %s:%s 在中心仓不可拉取（HTTP %d），需要重新推送该 chart",
			chart, cv, resp.StatusCode)
	}
	return nil
}
