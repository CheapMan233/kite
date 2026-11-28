package helm

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/registry"
)

// ListRegistryCharts 把 Harbor OCI 里的 chart 作为 App Catalog 的一个源列出。
func (h *HelmChartHandler) ListRegistryCharts(c *gin.Context) {
	reg := registry.NewRegistry()
	repos, err := reg.ListRepositories(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	items := make([]helmChart, 0, len(repos))
	for _, repo := range repos {
		if repo.Type != "chart" {
			continue
		}
		item := helmChart{
			RepositoryName: repo.Project,
			Source:         "registry",
			Name:           repo.Name,
			Version:        repo.Version,
			AppVersion:     repo.AppVersion,
			Description:    repo.Description,
			ChartURL:       repo.OciRef,
		}
		if t, err := time.Parse(time.RFC3339, repo.PushTime); err == nil {
			item.UpdatedAt = &t
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "total": len(items)})
}

func (h *HelmChartHandler) findRegistryChart(c *gin.Context, project, name string) (registry.RepoInfo, bool) {
	reg := registry.NewRegistry()
	repos, err := reg.ListRepositories(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return registry.RepoInfo{}, false
	}
	for _, repo := range repos {
		if repo.Type == "chart" && repo.Project == project && repo.Name == name {
			return repo, true
		}
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "chart not found"})
	return registry.RepoInfo{}, false
}

// GetRegistryChart 返回 Harbor OCI chart 的详情。
func (h *HelmChartHandler) GetRegistryChart(c *gin.Context) {
	project := c.Param("project")
	name := c.Param("name")
	version := c.Query("version")

	repo, ok := h.findRegistryChart(c, project, name)
	if !ok {
		return
	}
	reg := registry.NewRegistry()
	detail, err := reg.ChartDetail(c.Request.Context(), project, name, version)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	item := helmChart{
		RepositoryName: repo.Project,
		Source:         "registry",
		Name:           detail.Name,
		Version:        detail.Version,
		AppVersion:     detail.AppVersion,
		Description:    detail.Description,
		ChartURL:       repo.OciRef,
	}
	if t, err := time.Parse(time.RFC3339, repo.PushTime); err == nil {
		item.UpdatedAt = &t
	}
	c.JSON(http.StatusOK, helmChartDetail{
		helmChart: item,
		Readme:    "",
		Versions:  []helmChartVersion{{Version: detail.Version, AppVersion: detail.AppVersion}},
	})
}

// GetRegistryChartContent 返回 Harbor OCI chart 的 values 或 templates。
func (h *HelmChartHandler) GetRegistryChartContent(c *gin.Context) {
	project := c.Param("project")
	name := c.Param("name")
	content := c.Param("content")
	if content != "values" && content != "templates" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported chart content"})
		return
	}
	reg := registry.NewRegistry()
	detail, err := reg.ChartDetail(c.Request.Context(), project, name, c.Query("version"))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if content == "values" {
		c.JSON(http.StatusOK, helmChartContentResponse{Content: detail.Values})
		return
	}
	templates := make([]chartTemplate, 0, len(detail.Templates))
	for _, f := range detail.Templates {
		templates = append(templates, chartTemplate{Path: f.Path, Content: f.Content})
	}
	c.JSON(http.StatusOK, helmChartContentResponse{Templates: templates})
}
