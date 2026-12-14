package main

import (
	"net/http"

	"github.com/gin-gonic/gin"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/zxh326/kite/pkg/ai"
	"github.com/zxh326/kite/pkg/apikeys"
	"github.com/zxh326/kite/pkg/audit"
	"github.com/zxh326/kite/pkg/auth"
	"github.com/zxh326/kite/pkg/baseline"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/environment"
	"github.com/zxh326/kite/pkg/helm"
	"github.com/zxh326/kite/pkg/images"
	"github.com/zxh326/kite/pkg/metrics"
	"github.com/zxh326/kite/pkg/middleware"
	"github.com/zxh326/kite/pkg/proxy"
	"github.com/zxh326/kite/pkg/rbac"
	"github.com/zxh326/kite/pkg/registry"
	"github.com/zxh326/kite/pkg/resources"
	"github.com/zxh326/kite/pkg/search"
	"github.com/zxh326/kite/pkg/settings"
	"github.com/zxh326/kite/pkg/system"
	"github.com/zxh326/kite/pkg/templates"
	"github.com/zxh326/kite/pkg/terminal"
	"github.com/zxh326/kite/pkg/users"
	"github.com/zxh326/kite/pkg/version"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

func setupAPIRouter(r *gin.RouterGroup, cm *cluster.ClusterManager) {
	authHandler := auth.NewAuthHandler()
	helmChartsHandler := helm.NewHelmChartHandler()

	// 首次运行时种子环境模板
	environment.SeedTemplates()
	environment.SeedScripts()
	// 后台预热镜像仓缓存，避免首次进镜像仓/Helm 模板页等待
	registry.WarmCache()

	registerBaseRoutes(r)
	r.GET("/api/v1/bootstrap", authHandler.Bootstrap)
	registerAuthRoutes(r, authHandler)
	registerUserRoutes(r, authHandler)
	registerAdminRoutes(r, authHandler, cm, helmChartsHandler)
	registerProtectedRoutes(r, authHandler, cm, helmChartsHandler)
}

func registerBaseRoutes(r *gin.RouterGroup) {
	r.GET("/metrics", gin.WrapH(promhttp.HandlerFor(promclient.Gatherers{
		promclient.DefaultGatherer,
		ctrlmetrics.Registry,
	}, promhttp.HandlerOpts{})))
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/api/v1/version", version.GetVersion)
}

func registerAuthRoutes(r *gin.RouterGroup, authHandler *auth.AuthHandler) {
	authGroup := r.Group("/api/auth")
	authGroup.POST("/setup/create_super_user", authHandler.CreateSuperUser)
	authGroup.POST("/login/password", authHandler.PasswordLogin)
	authGroup.POST("/login/ldap", authHandler.LDAPLogin)
	authGroup.POST("/passkey/login/begin", authHandler.PasskeyLoginBegin)
	authGroup.POST("/passkey/login/finish", authHandler.PasskeyLoginFinish)
	authGroup.GET("/login", authHandler.Login)
	authGroup.GET("/callback", authHandler.Callback)
	authGroup.POST("/logout", authHandler.Logout)
	authGroup.POST("/refresh", authHandler.RefreshToken)
	authGroup.GET("/user", authHandler.RequireAuth(), authHandler.GetUser)
}

func registerUserRoutes(r *gin.RouterGroup, authHandler *auth.AuthHandler) {
	userGroup := r.Group("/api/users")
	userGroup.PUT("/me", authHandler.RequireAuth(), users.UpdateCurrentUser)
	userGroup.POST("/me/password", authHandler.RequireAuth(), users.ChangeCurrentUserPassword)
	userGroup.POST("/me/mfa/setup", authHandler.RequireAuth(), users.SetupCurrentUserMFA)
	userGroup.POST("/me/mfa/enable", authHandler.RequireAuth(), users.EnableCurrentUserMFA)
	userGroup.POST("/me/mfa/disable", authHandler.RequireAuth(), users.DisableCurrentUserMFA)
	userGroup.GET("/me/passkeys", authHandler.RequireAuth(), users.ListCurrentUserPasskeys)
	userGroup.POST("/me/passkeys/begin", authHandler.RequireAuth(), users.BeginCurrentUserPasskeyRegistration)
	userGroup.POST("/me/passkeys/finish", authHandler.RequireAuth(), users.FinishCurrentUserPasskeyRegistration)
	userGroup.DELETE("/me/passkeys/:id", authHandler.RequireAuth(), users.DeleteCurrentUserPasskey)
	userGroup.POST("/sidebar_preference", authHandler.RequireAuth(), users.UpdateSidebarPreference)
}

func registerAdminRoutes(r *gin.RouterGroup, authHandler *auth.AuthHandler, cm *cluster.ClusterManager, helmChartsHandler *helm.HelmChartHandler) {
	adminAPI := r.Group("/api/v1/admin")
	adminAPI.Use(authHandler.RequireAuth(), authHandler.RequireAdmin(), audit.Middleware())

	adminAPI.GET("/audit-logs", audit.ListAuditLogs)

	oauthProviderAPI := adminAPI.Group("/oauth-providers")
	oauthProviderAPI.GET("/", authHandler.ListOAuthProviders)
	oauthProviderAPI.POST("/", authHandler.CreateOAuthProvider)
	oauthProviderAPI.GET("/:id", authHandler.GetOAuthProvider)
	oauthProviderAPI.PUT("/:id", authHandler.UpdateOAuthProvider)
	oauthProviderAPI.DELETE("/:id", authHandler.DeleteOAuthProvider)

	ldapSettingAPI := adminAPI.Group("/ldap-setting")
	ldapSettingAPI.GET("/", authHandler.GetLDAPSetting)
	ldapSettingAPI.PUT("/", authHandler.UpdateLDAPSetting)

	clusterAPI := adminAPI.Group("/clusters")
	clusterAPI.GET("/", cm.GetClusterList)
	clusterAPI.POST("/", cm.CreateCluster)
	clusterAPI.POST("/ssh", cm.AddClusterViaSSH)
	clusterAPI.POST("/provision", cm.ProvisionCluster)
	clusterAPI.GET("/provision/:id", cm.GetProvisionStatus)
	clusterAPI.GET("/provision-tasks", cm.ListProvisionTasks)
	// 基线：只增不改，current 指针用于回退/切换生效版本
	adminAPI.GET("/baselines", baseline.ListBaselines)
	adminAPI.POST("/baselines", baseline.CreateHandler)
	adminAPI.GET("/baselines/:kind/:version", baseline.GetBaseline)
	adminAPI.GET("/baselines/:kind/:version/download", baseline.DownloadBaseline)
	adminAPI.GET("/baselines/download", baseline.DownloadBaselineQuery)
	adminAPI.POST("/baselines/:kind/current", baseline.SetCurrentHandler)
	clusterAPI.POST("/import", cm.ImportClustersFromKubeconfig)
	clusterAPI.PUT("/:id", cm.UpdateCluster)
	clusterAPI.DELETE("/:id", cm.DeleteCluster)
	clusterAPI.POST("/:id/uninstall", cm.UninstallCluster)
	clusterAPI.GET("/uninstall/:id", cm.GetUninstallStatus)

	rbacAPI := adminAPI.Group("/roles")
	rbacAPI.GET("/", rbac.ListRoles)
	rbacAPI.POST("/", rbac.CreateRole)
	rbacAPI.GET("/:id", rbac.GetRole)
	rbacAPI.PUT("/:id", rbac.UpdateRole)
	rbacAPI.DELETE("/:id", rbac.DeleteRole)
	rbacAPI.POST("/:id/assign", rbac.AssignRole)
	rbacAPI.DELETE("/:id/assign", rbac.UnassignRole)

	userAPI := adminAPI.Group("/users")
	userAPI.GET("/", users.ListUsers)
	userAPI.POST("/", users.CreatePasswordUser)
	userAPI.PUT("/:id", users.UpdateUser)
	userAPI.DELETE("/:id", users.DeleteUser)
	userAPI.POST("/:id/reset_password", users.ResetPassword)
	userAPI.POST("/:id/enable", users.SetUserEnabled)
	adminAPI.POST("/sidebar_preference/global", users.UpdateGlobalSidebarPreference)
	adminAPI.DELETE("/sidebar_preference/global", users.ClearGlobalSidebarPreference)

	apiKeyAPI := adminAPI.Group("/apikeys")
	apiKeyAPI.GET("/", apikeys.ListAPIKeys)
	apiKeyAPI.POST("/", apikeys.CreateAPIKey)
	apiKeyAPI.DELETE("/:id", apikeys.DeleteAPIKey)

	generalSettingAPI := adminAPI.Group("/general-setting")
	generalSettingAPI.GET("/", settings.HandleGetGeneralSetting)
	generalSettingAPI.PUT("/", settings.HandleUpdateGeneralSetting)

	templateAPI := adminAPI.Group("/templates")
	templateAPI.POST("/", templates.CreateTemplate)
	templateAPI.PUT("/:id", templates.UpdateTemplate)
	templateAPI.DELETE("/:id", templates.DeleteTemplate)

	helmChartsHandler.RegisterAdminRoutes(adminAPI)
}

func registerProtectedRoutes(r *gin.RouterGroup, authHandler *auth.AuthHandler, cm *cluster.ClusterManager, helmChartsHandler *helm.HelmChartHandler) {
	api := r.Group("/api/v1")
	// 审计：所有变更操作（含镜像上传/删除、模板与脚本增删改、下发服务）都记一条，
	// 与 admin 组共用同一套中间件，RequireAuth 在其内部执行，user 已就位。
	api.Use(audit.Middleware())
	api.GET("/clusters", authHandler.RequireAuth(), cm.GetClusters)
	// 环境管理页按集群分页：跨集群聚合（不依赖当前选中的集群）
	api.GET("/envs", authHandler.RequireAuth(), environment.ListAllEnvironmentsHandler(cm))
	// 脚本管理：脚本库是全局的，不绑集群
	api.GET("/env-scripts", authHandler.RequireAuth(), environment.ListScriptsHandler)
	api.POST("/env-scripts", authHandler.RequireAuth(), environment.CreateScriptHandler)
	api.GET("/env-scripts/:id", authHandler.RequireAuth(), environment.GetScriptHandler)
	api.PUT("/env-scripts/:id", authHandler.RequireAuth(), environment.UpdateScriptHandler)
	api.DELETE("/env-scripts/:id", authHandler.RequireAuth(), environment.DeleteScriptHandler)

	registryClient := registry.NewRegistry()
	api.GET("/registry/repositories", authHandler.RequireAuth(), registryClient.ListRepositoriesHandler)
	api.GET("/registry/config", authHandler.RequireAuth(), registryClient.ConfigHandler)
	api.GET("/registry/charts/:project/:name", authHandler.RequireAuth(), registryClient.GetChartDetailHandler)
	api.DELETE("/registry/repositories/:project/:name", authHandler.RequireAuth(), authHandler.RequireAdmin(), registryClient.DeleteRepositoryHandler)
	api.DELETE("/registry/tags", authHandler.RequireAuth(), authHandler.RequireAdmin(), registryClient.DeleteTagHandler)
	api.POST("/registry/images/import", authHandler.RequireAuth(), authHandler.RequireAdmin(), registryClient.ImportImageHandler)
	defaultAPI := api.Group("")
	defaultAPI.Use(authHandler.RequireAuth(), middleware.ClusterMiddleware(cm))
	registerClusterProtectedRoutes(defaultAPI, helmChartsHandler)

	clusterAPI := api.Group("/_clusters/:cluster")
	clusterAPI.Use(authHandler.RequireAuth(), middleware.ClusterMiddleware(cm))
	registerClusterProtectedRoutes(clusterAPI, helmChartsHandler)
}

func registerClusterProtectedRoutes(api *gin.RouterGroup, helmChartsHandler *helm.HelmChartHandler) {
	api.GET("/overview", system.GetOverview)

	// 隔离环境：一键下发 / 列表 / 删除（全部走中心仓）
	api.GET("/environments", environment.ListEnvironmentsHandler)
	api.POST("/environments", environment.ProvisionEnvironmentHandler)
	api.GET("/environments/provision/:id", environment.GetProvisionStatusHandler)
	api.DELETE("/environments/:name", environment.DeleteEnvironmentHandler)
	api.PUT("/environments/:name/meta", environment.UpdateEnvMetaHandler)
	api.POST("/env-templates/:id/plan", environment.PlanTemplateHandler)
	api.GET("/env-templates/:id/export-manifest", environment.ExportManifestHandler)
	api.POST("/env-templates/:id/export", environment.ExportBundleHandler)
	api.GET("/export-tasks", environment.ListExportTasksHandler)
	api.GET("/export-tasks/:id", environment.GetExportTaskHandler)
	api.GET("/export-tasks/:id/download", environment.DownloadExportHandler)
	// HEAD 用于前端下载前的预检（GET 才能下载大文件，HEAD 只拿状态）
	api.HEAD("/export-tasks/:id/download", environment.DownloadExportHandler)
	api.DELETE("/export-tasks/:id", environment.DeleteExportTaskHandler)
	api.POST("/environments/clone", environment.CloneEnvironmentHandler)
	api.GET("/environments/:name/pods", environment.GetEnvironmentPodsHandler)

	// 环境模板（工作流：Helm 部署 + 前置/后置脚本）
	api.GET("/env-templates", environment.ListTemplatesHandler)
	api.POST("/env-templates", environment.CreateTemplateHandler)
	api.PUT("/env-templates/:id", environment.UpdateTemplateHandler)
	api.DELETE("/env-templates/:id", environment.DeleteTemplateHandler)
	api.POST("/env-templates/:id/provision", environment.ProvisionTemplateHandler)
	api.POST("/env-templates/:id/lock", environment.LockTemplateHandler)
	api.GET("/deploy-tasks", environment.ListDeployTasksHandler)
	api.GET("/deploy-tasks/:id", environment.GetDeployTaskHandler)

	metricsHandler := metrics.NewHandler()
	api.GET("/prometheus/resource-usage-history", metricsHandler.GetResourceUsageHistory)
	api.GET("/prometheus/pods/:namespace/:podName/metrics", metricsHandler.GetPodMetrics)

	logsHandler := resources.NewLogsHandler()
	api.GET("/logs/:namespace/:podName/ws", logsHandler.HandleLogsWebSocket)

	terminalHandler := terminal.NewTerminalHandler()
	api.GET("/terminal/:namespace/:podName/ws", terminalHandler.HandleTerminalWebSocket)

	nodeTerminalHandler := terminal.NewNodeTerminalHandler()
	api.GET("/node-terminal/:nodeName/ws", nodeTerminalHandler.HandleNodeTerminalWebSocket)

	kubectlTerminalHandler := terminal.NewKubectlTerminalHandler()
	api.GET("/kubectl-terminal/ws", kubectlTerminalHandler.HandleKubectlTerminalWebSocket)

	searchHandler := search.NewSearchHandler(resources.SearchFuncs())
	api.GET("/search", searchHandler.GlobalSearch)

	resourceApplyHandler := resources.NewResourceApplyHandler()
	api.POST("/resources/apply", resourceApplyHandler.ApplyResource)

	api.GET("/image/tags", images.GetImageTags)
	api.GET("/templates", templates.ListTemplates)

	helmChartsHandler.RegisterRoutes(api)

	proxyHandler := proxy.NewProxyHandler()
	proxyHandler.RegisterRoutes(api)

	api.POST("/ai/chat", ai.HandleChat)
	api.POST("/ai/execute/continue", ai.HandleExecuteContinue)
	api.POST("/ai/input/continue", ai.HandleInputContinue)

	api.Use(middleware.RBACMiddleware())
	resources.RegisterRoutes(api)
}
