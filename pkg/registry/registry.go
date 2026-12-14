package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/common"
	"github.com/zxh326/kite/pkg/model"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	helmregistry "helm.sh/helm/v4/pkg/registry"
	"sigs.k8s.io/yaml"
)

// Registry 通过 Harbor HTTP API 浏览镜像仓与 OCI chart，并用 helm registry 客户端读取 chart 内容。
type Registry struct {
	baseURL  string
	username string
	password string
	client   *http.Client

	mu         sync.Mutex
	reposCache []RepoInfo
	reposAt    time.Time
	refreshing bool
}

const cacheTTL = 5 * time.Minute

// harborRepoPath 编码 Harbor 的仓库路径段。仓库名可能包含 /（如 administration/admin-cluster），
// Harbor 会先解一次转义，残留的 / 仍会破坏路由并返回 404，导致仓库被误判成 unknown，所以要二次编码。
func harborRepoPath(name string) string {
	escaped := url.PathEscape(name)
	escaped = strings.ReplaceAll(escaped, "%2F", "%252F")
	return strings.ReplaceAll(escaped, "%2f", "%252f")
}

// refreshInBackground 后台刷新缓存（单飞：同一时刻只跑一个），失败保留旧数据。
func (r *Registry) refreshInBackground() {
	r.mu.Lock()
	if r.refreshing {
		r.mu.Unlock()
		return
	}
	r.refreshing = true
	r.mu.Unlock()

	go func() {
		defer func() {
			r.mu.Lock()
			r.refreshing = false
			r.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		repos, err := r.fetchRepositories(ctx)
		if err != nil || len(repos) == 0 {
			return
		}
		r.mu.Lock()
		r.reposCache = repos
		r.reposAt = time.Now()
		r.mu.Unlock()
		r.saveSnapshot(repos)
	}()
}

// invalidateCache 丢掉仓库列表缓存，让下一次 ListRepositories 重新从 Harbor 拉取。
// 仅在无法增量更新时使用：全量重拉要为每个仓库单独查一次制品，对用户感知很慢。
func (r *Registry) invalidateCache() {
	r.mu.Lock()
	r.reposCache = nil
	r.reposAt = time.Time{}
	r.mu.Unlock()
}

// dropRepoFromCache 从缓存的仓库列表里摘掉一个仓库（删除后立即生效，不用全量重拉）。
// 返回 false 表示当前没有可用缓存，调用方需要自行失效。
func (r *Registry) dropRepoFromCache(project, name string) bool {
	name = strings.TrimPrefix(name, project+"/")
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reposCache == nil {
		return false
	}
	out := make([]RepoInfo, 0, len(r.reposCache))
	for _, x := range r.reposCache {
		if x.Project == project && x.Name == name {
			continue
		}
		out = append(out, x)
	}
	r.reposCache = out
	return true
}

// upsertRepoIntoCache 把单个仓库的最新信息合并进缓存（导入后立即生效，不用全量重拉）。
// 返回 false 表示没有缓存或查询失败，调用方需要自行失效。
func (r *Registry) upsertRepoIntoCache(ctx context.Context, project, name string) bool {
	name = strings.TrimPrefix(name, project+"/")
	r.mu.Lock()
	hasCache := r.reposCache != nil
	r.mu.Unlock()
	if !hasCache {
		return false
	}
	infos := r.buildRepoInfos(ctx, project, harborRepo{Name: project + "/" + name})
	typed := false
	for _, i := range infos {
		if i.Type != "unknown" {
			typed = true
			break
		}
	}
	if !typed {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reposCache == nil {
		return false
	}
	out := make([]RepoInfo, 0, len(r.reposCache)+len(infos))
	for _, x := range r.reposCache {
		if x.Project == project && x.Name == name {
			continue
		}
		out = append(out, x)
	}
	out = append(out, infos...)
	r.reposCache = out
	r.reposAt = time.Now()
	return true
}

// WarmCache 在后台预取仓库列表，避免用户首次访问时等待。带重试，避开 Harbor 刚启动的抖动。
func WarmCache() {
	go func() {
		for i := 0; i < 6; i++ {
			time.Sleep(time.Duration(3+i*3) * time.Second)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			repos, err := NewRegistry().ListRepositories(ctx)
			cancel()
			if err == nil && len(repos) > 0 {
				return
			}
		}
	}()
}

var (
	sharedRegistry *Registry
	registryOnce   sync.Once
)

// NewRegistry 返回共享的 Harbor 客户端（带缓存），配置来自 common（REGISTRY_URL/USERNAME/PASSWORD）。
func NewRegistry() *Registry {
	registryOnce.Do(func() {
		transport := &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 32,
			MaxConnsPerHost:     32,
			IdleConnTimeout:     90 * time.Second,
		}
		sharedRegistry = &Registry{
			baseURL:  strings.TrimRight(common.RegistryURL, "/"),
			username: common.RegistryUsername,
			password: common.RegistryPassword,
			client:   &http.Client{Timeout: 30 * time.Second, Transport: transport},
		}
	})
	return sharedRegistry
}

// RepoInfo 是镜像仓里的一个仓库（镜像或 chart）。
type RepoInfo struct {
	Project     string   `json:"project"`
	Name        string   `json:"name"`
	FullName    string   `json:"fullName"`
	Type        string   `json:"type"` // image | chart | unknown
	Tags        []string `json:"tags"`
	PullCount   int      `json:"pullCount"`
	PushTime    string   `json:"pushTime"`
	Size        int64    `json:"size"`
	Description string   `json:"description"`
	Version     string   `json:"version"`
	AppVersion  string   `json:"appVersion"`
	OciRef      string   `json:"ociRef,omitempty"`
}

// ChartFile 是 chart 内的一个模板文件。
type ChartFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// ChartDetail 是 chart 的完整内容。
type ChartDetail struct {
	Name        string      `json:"name"`
	Version     string      `json:"version"`
	AppVersion  string      `json:"appVersion"`
	Description string      `json:"description"`
	ChartYAML   string      `json:"chartYaml"`
	Values      string      `json:"values"`
	Templates   []ChartFile `json:"templates"`
}

// ConfigHandler 返回当前配置的 Harbor 地址，供前端在下发时预填「镜像仓库」。
func (r *Registry) ConfigHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"url":  r.baseURL,
		"host": r.host(),
	})
}

// ListRepositoriesHandler 返回全部仓库（含类型与 tag），带短 TTL 缓存。
func (r *Registry) ListRepositoriesHandler(c *gin.Context) {
	repos, err := r.ListRepositories(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, repos)
}

// GetChartDetailHandler 返回某个 OCI chart 的 Chart.yaml / values.yaml / templates。
func (r *Registry) GetChartDetailHandler(c *gin.Context) {
	d, err := r.ChartDetail(c.Request.Context(), c.Param("project"), c.Param("name"), c.Query("version"))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, d)
}

// DeleteRepositoryHandler 删除镜像仓里的一个仓库（chart 或镜像）。
func (r *Registry) DeleteRepositoryHandler(c *gin.Context) {
	if err := r.DeleteRepository(c.Request.Context(), c.Param("project"), c.Param("name")); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// 增量从缓存里摘掉，避免下一次列表请求全量重拉（那会很慢）
	if !r.dropRepoFromCache(c.Param("project"), c.Param("name")) {
		r.invalidateCache()
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// ListRepositories 返回全部仓库。
// 有缓存时永远立刻返回：即使超过 TTL 也先给旧数据，再在后台刷新（全量拉取实测约 10s，不能挡在请求里）。
func (r *Registry) ListRepositories(ctx context.Context) ([]RepoInfo, error) {
	r.mu.Lock()
	if r.reposCache != nil {
		out := r.reposCache
		stale := time.Since(r.reposAt) >= cacheTTL
		r.mu.Unlock()
		if stale {
			r.refreshInBackground()
		}
		return out, nil
	}
	r.mu.Unlock()

	// 用独立上下文拉取：前端请求中断/刷新不应该把正在进行的拉取取消掉（否则会缓存到半截数据）
	fetchCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	repos, err := r.fetchRepositories(fetchCtx)
	if err != nil || len(repos) == 0 {
		// Harbor 抖动时用数据库里最近一次成功的数据兜底
		if cached, cerr := r.loadSnapshot(); cerr == nil && len(cached) > 0 {
			r.mu.Lock()
			r.reposCache = cached
			r.reposAt = time.Now()
			r.mu.Unlock()
			return cached, nil
		}
		if err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	r.reposCache = repos
	r.reposAt = time.Now()
	r.mu.Unlock()
	r.saveSnapshot(repos)
	return repos, nil
}

// loadSnapshot 读取数据库里最近一次成功拉取的镜像仓数据。
func (r *Registry) loadSnapshot() ([]RepoInfo, error) {
	var snap model.RegistrySnapshot
	if err := model.DB.Where("key = ?", "repositories").First(&snap).Error; err != nil {
		return nil, err
	}
	var repos []RepoInfo
	if err := json.Unmarshal([]byte(snap.Data), &repos); err != nil {
		return nil, err
	}
	return repos, nil
}

// saveSnapshot 把本次成功拉取的数据落库，供 Harbor 抖动时兜底。
func (r *Registry) saveSnapshot(repos []RepoInfo) {
	b, err := json.Marshal(repos)
	if err != nil {
		return
	}
	var snap model.RegistrySnapshot
	if err := model.DB.Where("key = ?", "repositories").First(&snap).Error; err != nil {
		_ = model.DB.Create(&model.RegistrySnapshot{Key: "repositories", Data: string(b)}).Error
		return
	}
	snap.Data = string(b)
	_ = model.DB.Save(&snap).Error
}

// ChartDetail 读取 chart 的 Chart.yaml / values.yaml / templates。
func (r *Registry) ChartDetail(ctx context.Context, project, name, version string) (*ChartDetail, error) {
	if version == "" {
		v, err := r.latestVersion(ctx, project, name)
		if err != nil {
			return nil, err
		}
		version = v
	}
	ref := r.host() + "/" + project + "/" + name + ":" + version
	client, err := helmregistry.NewClient(
		helmregistry.ClientOptPlainHTTP(),
		helmregistry.ClientOptBasicAuth(r.username, r.password),
	)
	if err != nil {
		return nil, err
	}
	result, err := client.Pull(ref)
	if err != nil {
		return nil, fmt.Errorf("拉取 chart %s 失败: %w", ref, err)
	}
	if result == nil || result.Chart == nil || len(result.Chart.Data) == 0 {
		return nil, fmt.Errorf("chart %s 内容为空", ref)
	}
	ch, err := loader.LoadArchive(bytes.NewReader(result.Chart.Data))
	if err != nil {
		return nil, fmt.Errorf("解析 chart %s 失败: %w", ref, err)
	}
	d := &ChartDetail{Name: name, Version: version}
	if ch.Metadata != nil {
		d.Name = ch.Metadata.Name
		d.Version = ch.Metadata.Version
		d.AppVersion = ch.Metadata.AppVersion
		d.Description = ch.Metadata.Description
	}
	d.ChartYAML = rawChartFile(ch, "Chart.yaml")
	d.Values = rawChartFile(ch, "values.yaml")
	if d.Values == "" && len(ch.Values) > 0 {
		if b, err := yaml.Marshal(ch.Values); err == nil {
			d.Values = string(b)
		}
	}
	for _, f := range ch.Templates {
		if f == nil {
			continue
		}
		d.Templates = append(d.Templates, ChartFile{
			Path:    strings.TrimPrefix(f.Name, "templates/"),
			Content: string(f.Data),
		})
	}
	sort.Slice(d.Templates, func(i, j int) bool { return d.Templates[i].Path < d.Templates[j].Path })
	return d, nil
}

// ---------- 内部 ----------

type harborProject struct {
	Name      string `json:"name"`
	ProjectID int    `json:"project_id"`
}

type harborRepo struct {
	Name          string `json:"name"`
	ArtifactCount int    `json:"artifact_count"`
	PullCount     int    `json:"pull_count"`
}

type harborArtifact struct {
	Type           string           `json:"type"`
	Digest         string           `json:"digest"`
	PushTime       string           `json:"push_time"`
	Size           int64            `json:"size"`
	Tags           []harborTag      `json:"tags"`
	ExtraAttrs     harborExtraAttrs `json:"extra_attrs"`
	RepositoryName string           `json:"repository_name"`
}

type harborTag struct {
	Name string `json:"name"`
}

type harborExtraAttrs struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	AppVersion  string `json:"appVersion"`
	Description string `json:"description"`
}

func (r *Registry) fetchRepositories(ctx context.Context) ([]RepoInfo, error) {
	var projects []harborProject
	if err := r.get(ctx, "/api/v2.0/projects?page_size=100", &projects); err != nil {
		return nil, err
	}

	type repoRef struct {
		project string
		repo    harborRepo
	}
	var refs []repoRef
	var refsMu sync.Mutex
	var pwg sync.WaitGroup
	psem := make(chan struct{}, 8)
	for _, p := range projects {
		pwg.Add(1)
		go func(p harborProject) {
			defer pwg.Done()
			psem <- struct{}{}
			defer func() { <-psem }()
			var repos []harborRepo
			if err := r.get(ctx, "/api/v2.0/projects/"+url.PathEscape(p.Name)+"/repositories?page_size=100", &repos); err != nil {
				return
			}
			refsMu.Lock()
			for _, repo := range repos {
				refs = append(refs, repoRef{project: p.Name, repo: repo})
			}
			refsMu.Unlock()
		}(p)
	}
	pwg.Wait()

	// 并发抓取每个仓库的 artifact（原来串行 N+1 请求很慢）。
	var out []RepoInfo
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, ref := range refs {
		wg.Add(1)
		go func(ref repoRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			infos := r.buildRepoInfos(ctx, ref.project, ref.repo)
			mu.Lock()
			out = append(out, infos...)
			mu.Unlock()
		}(ref)
	}
	wg.Wait()

	// 整体上下文已取消/超时时结果必然是残缺的，不写缓存
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("镜像仓数据拉取被中断: %w", err)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].FullName != out[j].FullName {
			return out[i].FullName < out[j].FullName
		}
		return out[i].Type < out[j].Type
	})
	// 全部仓库都拿不到制品，说明整体拉取失败（Harbor 刚启动/网络抖动），返回错误避免把坏结果写进缓存。
	typed := 0
	for _, r := range out {
		if r.Type != "unknown" {
			typed++
		}
	}
	if len(out) > 0 && typed == 0 {
		return nil, fmt.Errorf("镜像仓数据拉取失败（全部仓库无制品，请稍后重试）")
	}
	return out, nil
}

// buildRepoInfos 拉取单个仓库的 artifact，按类型（image/chart）分别构造 RepoInfo。
// 一个仓库可能同时有 IMAGE 与 CHART artifact，此时返回两条，供镜像仓库与 App Catalog 各自过滤。
func (r *Registry) buildRepoInfos(ctx context.Context, project string, repo harborRepo) []RepoInfo {
	base := RepoInfo{
		Project:   project,
		FullName:  repo.Name,
		Name:      strings.TrimPrefix(repo.Name, project+"/"),
		PullCount: repo.PullCount,
		Type:      "unknown",
	}
	var arts []harborArtifact
	if err := r.get(ctx, "/api/v2.0/projects/"+url.PathEscape(project)+"/repositories/"+harborRepoPath(base.Name)+"/artifacts?page_size=100", &arts); err != nil {
		log.Printf("registry: 拉取 %s/%s 制品失败: %v", project, base.Name, err)
		return []RepoInfo{base}
	}
	if len(arts) == 0 {
		return []RepoInfo{base}
	}

	groups := map[string]*RepoInfo{}
	for _, a := range arts {
		t := strings.ToLower(a.Type)
		if t != "image" && t != "chart" {
			continue
		}
		g, ok := groups[t]
		if !ok {
			g = &RepoInfo{
				Project:     project,
				FullName:    repo.Name,
				Name:        base.Name,
				PullCount:   repo.PullCount,
				Type:        t,
				PushTime:    a.PushTime,
				Size:        a.Size,
				Description: a.ExtraAttrs.Description,
				Version:     a.ExtraAttrs.Version,
				AppVersion:  a.ExtraAttrs.AppVersion,
			}
			groups[t] = g
		}
		for _, tg := range a.Tags {
			g.Tags = append(g.Tags, tg.Name)
		}
	}

	var out []RepoInfo
	for _, g := range groups {
		sort.Strings(g.Tags)
		if g.Type == "chart" && g.Version != "" {
			g.OciRef = "oci://" + r.host() + "/" + g.Project + "/" + g.Name + ":" + g.Version
		}
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type < out[j].Type })
	return out
}

// LatestImageVersion 返回某仓库 IMAGE 制品的真实版本 tag（优先非 latest），供 image.tag 使用。
func (r *Registry) LatestImageVersion(ctx context.Context, project, name string) string {
	var arts []harborArtifact
	if err := r.get(ctx, "/api/v2.0/projects/"+url.PathEscape(project)+"/repositories/"+harborRepoPath(name)+"/artifacts?page_size=100", &arts); err != nil {
		return ""
	}
	var tags []string
	for _, a := range arts {
		if strings.ToLower(a.Type) != "image" {
			continue
		}
		for _, t := range a.Tags {
			tags = append(tags, t.Name)
		}
	}
	if len(tags) == 0 {
		return ""
	}
	sort.Strings(tags)
	for i := len(tags) - 1; i >= 0; i-- {
		if tags[i] != "latest" {
			return tags[i]
		}
	}
	return tags[len(tags)-1]
}

func (r *Registry) latestVersion(ctx context.Context, project, name string) (string, error) {
	var arts []harborArtifact
	if err := r.get(ctx, "/api/v2.0/projects/"+url.PathEscape(project)+"/repositories/"+harborRepoPath(name)+"/artifacts?page_size=100", &arts); err != nil {
		return "", err
	}
	// 混合仓库（同时有镜像与 chart）优先取 chart 制品的版本，避免取到镜像的 latest。
	var chartTags []string
	for _, a := range arts {
		if strings.ToLower(a.Type) != "chart" {
			continue
		}
		for _, t := range a.Tags {
			chartTags = append(chartTags, t.Name)
		}
	}
	if len(chartTags) == 0 {
		for _, a := range arts {
			for _, t := range a.Tags {
				chartTags = append(chartTags, t.Name)
			}
		}
	}
	if len(chartTags) == 0 {
		return "", fmt.Errorf("chart %s/%s 无可用版本", project, name)
	}
	sort.Strings(chartTags)
	return chartTags[len(chartTags)-1], nil
}

// get 带重试，抵御 Harbor 侧偶发的连接/读取抖动。
func (r *Registry) get(ctx context.Context, path string, out any) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
		lastErr = r.getOnce(ctx, path, out)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func (r *Registry) getOnce(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(r.username, r.password)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("访问镜像仓失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("镜像仓返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// DeleteRepository 删除指定 project 下的一个仓库（chart 或镜像），并清空缓存。
func (r *Registry) DeleteRepository(ctx context.Context, project, name string) error {
	path := "/api/v2.0/projects/" + url.PathEscape(project) + "/repositories/" + harborRepoPath(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(r.username, r.password)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("删除仓库失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("删除仓库 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	// 缓存由调用方增量维护（dropRepoFromCache），这里不再整表失效
	return nil
}

// ResolveImageDigest 按 tag 解析镜像 digest（导出离线包时用来固化版本，防止 tag 漂移）。
func (r *Registry) ResolveImageDigest(ctx context.Context, project, repo, tag string) (string, error) {
	path := "/api/v2.0/projects/" + url.PathEscape(project) +
		"/repositories/" + harborRepoPath(repo) + "/artifacts/" + url.PathEscape(tag)
	var art harborArtifact
	if err := r.get(ctx, path, &art); err != nil {
		return "", fmt.Errorf("解析 %s/%s:%s 失败: %w", project, repo, tag, err)
	}
	if art.Digest == "" {
		return "", fmt.Errorf("%s/%s:%s 未取到 digest", project, repo, tag)
	}
	return art.Digest, nil
}

// DeleteTag 删除某个仓库下的指定 tag。删完如果该制品已经没有 tag，就连同制品一起删掉，释放空间。
func (r *Registry) DeleteTag(ctx context.Context, project, repo, tag string) error {
	artsPath := "/api/v2.0/projects/" + url.PathEscape(project) +
		"/repositories/" + harborRepoPath(repo) + "/artifacts"
	listPath := artsPath + "?page_size=100&with_tag=true"

	var arts []harborArtifact
	if err := r.get(ctx, listPath, &arts); err != nil {
		return fmt.Errorf("读取 %s/%s 的版本失败: %w", project, repo, err)
	}
	digest := ""
	for _, a := range arts {
		for _, t := range a.Tags {
			if t.Name == tag {
				digest = a.Digest
			}
		}
	}
	if digest == "" {
		return fmt.Errorf("在 %s/%s 下找不到版本 %q", project, repo, tag)
	}

	if err := r.deletePath(ctx, artsPath+"/"+digest+"/tags/"+url.PathEscape(tag), "删除版本"); err != nil {
		return err
	}

	// 该制品还有别的 tag 就保留；一个都不剩才删制品
	var after []harborArtifact
	if err := r.get(ctx, listPath, &after); err == nil {
		for _, a := range after {
			if a.Digest == digest && len(a.Tags) == 0 {
				_ = r.deletePath(ctx, artsPath+"/"+digest, "删除制品")
				break
			}
		}
	}
	return nil
}

// DeleteTagHandler 删除某个仓库下的单个版本（tag）。
// 用 query 而不是路径参数，避免仓库名里的 /（嵌套仓库）把路由切坏。
func (r *Registry) DeleteTagHandler(c *gin.Context) {
	project := strings.TrimSpace(c.Query("project"))
	repo := strings.TrimSpace(c.Query("repo"))
	tag := strings.TrimSpace(c.Query("tag"))
	if project == "" || repo == "" || tag == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "project、repo、tag 都必须提供"})
		return
	}
	if err := r.DeleteTag(c.Request.Context(), project, repo, tag); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	// 增量刷新这一个仓库的 tag 列表
	if !r.upsertRepoIntoCache(c.Request.Context(), project, repo) {
		r.invalidateCache()
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true, "tag": tag})
}

// deletePath 发一个 DELETE 请求（Harbor 成功返回 200/204）。
func (r *Registry) deletePath(ctx context.Context, path, what string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, r.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(r.username, r.password)
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s失败: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s HTTP %d: %s", what, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (r *Registry) host() string {
	h := r.baseURL
	h = strings.TrimPrefix(h, "http://")
	h = strings.TrimPrefix(h, "https://")
	return h
}

func rawChartFile(ch *chart.Chart, name string) string {
	for _, f := range ch.Raw {
		if f == nil {
			continue
		}
		if strings.EqualFold(strings.TrimPrefix(f.Name, "./"), name) {
			return string(f.Data)
		}
	}
	return ""
}
