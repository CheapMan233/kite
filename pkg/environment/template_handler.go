package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
)

// 工单与单步的执行上限：内置步骤内部有「等 pod / 等端口」的重试，
// 不设总超时会让任务永远停在 running；连续失败过多则提前中止，避免白跑后面的步骤。
const (
	TemplateRunTimeout         = 120 * time.Minute
	StepRunTimeout             = 15 * time.Minute
	HelmStepRunTimeout         = 30 * time.Minute
	maxStepFailuresBeforeAbort = 5
)

// templateResponse 是 API 返回的模板结构（steps 解析为数组）。
type templateResponse struct {
	ID          uint                 `json:"id"`
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Steps       []model.TemplateStep `json:"steps"`
	Locked      bool                 `json:"locked"`
	CreatedAt   string               `json:"createdAt"`
	UpdatedAt   string               `json:"updatedAt"`
}

func toTemplateResponse(t model.EnvironmentTemplate) templateResponse {
	var steps []model.TemplateStep
	_ = json.Unmarshal([]byte(t.Steps), &steps)
	if steps == nil {
		steps = []model.TemplateStep{}
	}
	return templateResponse{
		ID:          t.ID,
		Name:        t.Name,
		Description: t.Description,
		Steps:       steps,
		Locked:      t.Locked,
		CreatedAt:   t.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		UpdatedAt:   t.UpdatedAt.Format("2006-01-02T15:04:05Z07:00"),
	}
}

type templateRequest struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Steps       []model.TemplateStep `json:"steps"`
}

// ListTemplatesHandler GET /templates
func ListTemplatesHandler(c *gin.Context) {
	var list []model.EnvironmentTemplate
	if err := model.DB.Order("created_at").Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]templateResponse, 0, len(list))
	for _, t := range list {
		out = append(out, toTemplateResponse(t))
	}
	c.JSON(http.StatusOK, out)
}

// CreateTemplateHandler POST /templates
func CreateTemplateHandler(c *gin.Context) {
	var req templateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "模板名不能为空"})
		return
	}
	steps, _ := json.Marshal(req.Steps)
	t := model.EnvironmentTemplate{Name: name, Description: req.Description, Steps: string(steps)}
	if err := model.DB.Create(&t).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, toTemplateResponse(t))
}

// UpdateTemplateHandler PUT /templates/:id
func UpdateTemplateHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.EnvironmentTemplate
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	if t.Locked {
		c.JSON(http.StatusConflict, gin.H{"error": "模板已锁定，请先解锁再修改"})
		return
	}
	var req templateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.Name) != "" {
		t.Name = strings.TrimSpace(req.Name)
	}
	t.Description = req.Description
	steps, _ := json.Marshal(req.Steps)
	t.Steps = string(steps)
	if err := model.DB.Save(&t).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, toTemplateResponse(t))
}

// LockTemplateHandler POST /templates/:id/lock  请求体 {"locked":true|false}
func LockTemplateHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.EnvironmentTemplate
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	var req struct {
		Locked bool `json:"locked"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	t.Locked = req.Locked
	if err := model.DB.Save(&t).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, toTemplateResponse(t))
}

// DeleteTemplateHandler DELETE /templates/:id
func DeleteTemplateHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.EnvironmentTemplate
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	if t.Locked {
		c.JSON(http.StatusConflict, gin.H{"error": "模板已锁定，请先解锁再删除"})
		return
	}
	if err := model.DB.Delete(&model.EnvironmentTemplate{}, id).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "deleted"})
}

// ---- 下发 ----

// taskLogWriter 把执行日志实时写入工单记录。
type taskLogWriter struct {
	taskID uint
	buf    strings.Builder
	mu     sync.Mutex
}

func (w *taskLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	model.DB.Model(&model.DeployTask{}).Where("id = ?", w.taskID).Update("log", w.buf.String())
	return len(p), nil
}

// ProvisionTemplateHandler POST /env-templates/:id/provision
func ProvisionTemplateHandler(c *gin.Context) {
	cs := c.MustGet("cluster").(*cluster.ClientSet)
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var req struct {
		Namespace string               `json:"namespace"`
		Mode      string               `json:"mode"`
		Owner     string               `json:"owner"`
		App       string               `json:"app"`
		Stage     string               `json:"stage"`
		Steps     []model.TemplateStep `json:"steps"`
	}
	_ = c.ShouldBindJSON(&req)
	ns := strings.TrimSpace(req.Namespace)
	var tpl model.EnvironmentTemplate
	if err := model.DB.First(&tpl, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	}
	steps := req.Steps
	if len(steps) == 0 {
		_ = json.Unmarshal([]byte(tpl.Steps), &steps)
	}
	if len(steps) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "模板没有任何步骤"})
		return
	}
	// 未显式指定命名空间时，退回到第一个步骤的命名空间（内置动作/收尾步骤都依赖它）
	if ns == "" {
		for _, s := range steps {
			if s.Namespace != "" {
				ns = s.Namespace
				break
			}
		}
	}
	if ns != "" && !isSafeEnvName(ns) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "命名空间名不合法"})
		return
	}
	clusterName := c.Param("cluster")
	if clusterName == "" {
		clusterName = c.GetHeader("x-cluster-name")
	}
	// 工单目标命名空间取所有步骤的命名空间汇总（模板可能同时下发到 pess / tbos）
	nsSet := map[string]bool{}
	for _, s := range steps {
		if s.Namespace != "" {
			nsSet[s.Namespace] = true
		}
	}
	var nsNames []string
	for n := range nsSet {
		nsNames = append(nsNames, n)
	}
	sort.Strings(nsNames)
	nsSummary := strings.Join(nsNames, ", ")
	if nsSummary == "" {
		nsSummary = ns
	}
	task := model.DeployTask{
		TemplateID:   tpl.ID,
		TemplateName: tpl.Name,
		Cluster:      clusterName,
		Namespace:    nsSummary,
		Status:       "running",
	}
	if err := model.DB.Create(&task).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	// gin.Context 不能在 goroutine 里读，归属人先算好
	owner := req.Owner
	if owner == "" {
		owner = operatorName(c)
	}
	go func() {
		w := &taskLogWriter{taskID: task.ID}
		// 整个工单限时：内置步骤内部有重试（等 pod、等 MySQL 端口），不设总超时会让
		// 任务无限停在 running。超时后 ctx 取消，各步骤的重试循环随之退出、任务落 failed。
		ctx, cancel := context.WithTimeout(context.Background(), TemplateRunTimeout)
		defer cancel()
		// 「PESS 隔离环境」是单套环境：副本一律 1、没有 redis 哨兵，中间件地址靠 env 注入。
		// 在工单级别打标，组件步骤（如单独的 Redis 主从）也会按单副本下发。
		if tpl.Name == isolatedTemplateName {
			ctx = withIsolatedEnv(ctx)
		}
		// 下发前给环境打标签并标记「下发中」，状态机据此显示 provisioning
		meta := EnvMeta{Owner: owner, App: req.App, Stage: req.Stage}
		if meta.App == "" {
			meta.App = tpl.Name
		}
		if ns != "" {
			if err := EnsureEnvMeta(ctx, cs, ns, meta); err != nil {
				_, _ = w.Write([]byte("警告: 写入环境标签失败: " + err.Error() + "\n"))
			}
		}
		err := runTemplate(ctx, cs, ns, steps, w)
		if ns != "" {
			ClearProvisioning(context.Background(), cs, ns)
		}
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

// operatorName 取当前操作者的用户名，用于环境归属人默认值。
func operatorName(c *gin.Context) string {
	if v, ok := c.Get("user"); ok {
		if u, ok := v.(model.User); ok {
			return u.Username
		}
	}
	return ""
}

// ListDeployTasksHandler GET /deploy-tasks
func ListDeployTasksHandler(c *gin.Context) {
	var list []model.DeployTask
	if err := model.DB.Order("id desc").Limit(200).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// GetDeployTaskHandler GET /deploy-tasks/:id
func GetDeployTaskHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var t model.DeployTask
	if err := model.DB.First(&t, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
		return
	}
	c.JSON(http.StatusOK, t)
}

// runTemplate 按顺序执行模板步骤。helm 部署、sql 在 MySQL 里执行、script 用 Job 执行。
// renderStepBody 把脚本/SQL 里的 {{key}} 替换成步骤参数值（未提供的保持原样）。
func renderStepBody(body string, params map[string]string) string {
	if len(params) == 0 || !strings.Contains(body, "{{") {
		return body
	}
	for k, v := range params {
		body = strings.ReplaceAll(body, "{{"+k+"}}", v)
	}
	return body
}

// unresolvedPlaceholder 返回第一个没被替换掉的 {{...}}（诊断用），没有则返回空串。
func unresolvedPlaceholder(body string) string {
	i := strings.Index(body, "{{")
	if i < 0 {
		return ""
	}
	j := strings.Index(body[i:], "}}")
	if j < 0 {
		return ""
	}
	return body[i : i+j+2]
}

func runTemplate(ctx context.Context, cs *cluster.ClientSet, ns string, steps []model.TemplateStep, log io.Writer) error {
	failures := 0
	okCount := 0
	logf(log, "== 执行模板到命名空间 %s（%d 步）==", ns, len(steps))
	// 下发前先确认所有 chart 都能从中心仓拉到：Harbor 里「tag 在、manifest 丢了」的坏
	// artifact 要等部署到那一步才报 not found，容易被当成网络问题，这里直接前置拦下。
	var unreachable []string
	checked := 0
	for _, s := range steps {
		if s.Type != "helm" || s.Project == "" || s.Chart == "" {
			continue
		}
		checked++
		if err := verifyChartPullable(ctx, s.Project, s.Chart, s.Version); err != nil {
			unreachable = append(unreachable, fmt.Sprintf("  %s（%s/%s）: %v", s.Name, s.Project, s.Chart, err))
		}
	}
	if len(unreachable) > 0 {
		return fmt.Errorf("下发前检查未通过，以下 chart 不可用：\n%s", strings.Join(unreachable, "\n"))
	}
	if checked > 0 {
		logf(log, "  下发前检查：%d 个 chart 均可从中心仓拉取", checked)
	}
	// 每台节点预建全部中间件副本目录（对齐现网 /data 结构）：
	// 放在模板开头统一做一次，KubeBlocks（builtin 步骤）与 chart 步骤都能用上。
	if ns == "middleware" || ns == "" {
		ensureMiddlewareDataDirs(ctx, cs, log, middlewareDBTypeFromSteps(steps))
	}
	// 前置内置步骤（中间件等）排在业务 Helm 之前，命名空间必须先建好
	if ns != "" {
		if err := createNamespace(ctx, cs, ns); err != nil {
			logf(log, "  警告: 建命名空间失败: %v", err)
		}
	}
	for i, step := range steps {
		// 任务总超时或用户终止时，后续步骤不再执行
		if ctx.Err() != nil {
			failures += len(steps) - i
			logf(log, "  任务已终止（%v），跳过剩余 %d 步", ctx.Err(), len(steps)-i)
			break
		}
		logf(log, "[%d/%d] %s (%s)", i+1, len(steps), step.Name, step.Type)
		// 单步也限时：一个 helm 安装或内置动作不应独占整个工单
		stepTimeout := StepRunTimeout
		if step.Type == "helm" {
			stepTimeout = HelmStepRunTimeout
		}
		if err := runOneStep(ctx, stepTimeout, cs, ns, step, log); err != nil {
			failures++
			logf(log, "  失败: %v", err)
			// 连续失败过多说明前置条件不满足（如数据库没起来），继续跑后面的步骤只会更慢
			if okCount == 0 && failures >= maxStepFailuresBeforeAbort {
				logf(log, "  连续 %d 步失败且无任何成功，终止剩余步骤（请检查前置依赖）", failures)
				failures += len(steps) - i - 1
				break
			}
		} else {
			okCount++
		}
	}
	// 模板里已有 builtin 步骤时，收尾动作由步骤本身驱动，不再重复执行旧的隐式收尾
	hasBuiltinStep := false
	for _, s := range steps {
		if s.Type == "builtin" {
			hasBuiltinStep = true
			break
		}
	}
	if !hasBuiltinStep {
		helmNS := ""
		for _, s := range steps {
			if s.Type == "helm" && s.Namespace != "" {
				helmNS = s.Namespace
				break
			}
		}
		if helmNS == "" {
			helmNS = ns
		}
		// 只有「隔离环境」（pess-xxx）才需要这套收尾：它会额外下发中间件 + 建库 + RBAC，
		// 普通的 chart 组合模板（比如只装个控制台）不该被灌一整套中间件进来。
		if strings.HasPrefix(helmNS, "pess-") {
			provisionEnvironmentAfterInstall(ctx, cs, helmNS, log)
		}
	}
	// 步骤全成功不代表工作负载就绪（曾出现「任务成功但 Pod 全 CrashLoop」），
	// 这里再等一轮：只把 CrashLoopBackOff / 镜像拉取失败 / Failed 判成失败，
	// Pending、ContainerCreating 属于正常调度/启动，不据此下结论。
	if failures == 0 && ns != "" {
		if err := checkWorkloadsHealthy(ctx, cs, ns, log); err != nil {
			logf(log, "== 模板执行完成：成功 %d 步，失败 %d 步 ==", okCount, failures)
			return err
		}
	}
	logf(log, "== 模板执行完成：成功 %d 步，失败 %d 步 ==", okCount, failures)
	if failures > 0 {
		return fmt.Errorf("模板执行有 %d 步失败（成功 %d 步）", failures, okCount)
	}
	return nil
}

// runOneStep 执行单个模板步骤，并给它单独的时间上限（避免一步拖死整个工单）。
func runOneStep(ctx context.Context, timeout time.Duration, cs *cluster.ClientSet, ns string, step model.TemplateStep, log io.Writer) error {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch step.Type {
	case "helm":
		if step.Chart == "" || step.Project == "" {
			logf(log, "  跳过：缺少 project/chart")
			return nil
		}
		targetNS := step.Namespace
		if targetNS == "" {
			targetNS = defaultHelmNamespace(step, ns)
		}
		if err := createNamespace(stepCtx, cs, targetNS); err != nil {
			logf(log, "  警告: 建命名空间失败: %v", err)
		}
		// 中间件 chart 的 PVC 都挂 local-storage，先把每个节点的静态 PV 建出来
		if step.Project == "middleware" {
			// 每台节点预建全部副本目录（对齐现网 /data 结构，Pod 落哪台都能挂）
			dbType := "tidb"
			if step.Chart == "mysql" {
				dbType = "mysql"
			}
			ensureMiddlewareDataDirs(stepCtx, cs, log, dbType)
			if err := ensureLocalStorageClass(stepCtx, cs); err != nil {
				logf(log, "  [警告] 创建 local-storage 存储类失败: %v", err)
			}
			pv := func(comp, size string) {
				if err := ensureLocalPVs(stepCtx, cs, targetNS, comp, size, 1, log); err != nil {
					logf(log, "  [警告] 创建 %s 本地 PV 失败: %v", comp, err)
				}
			}
			switch step.Chart {
			case "redis":
				if err := ensureRedisPVs(stepCtx, cs, targetNS, "2Gi", log); err != nil {
					logf(log, "  [警告] 创建 redis 本地 PV 失败: %v", err)
				}
			case "mysql":
				pv("mysql", "10Gi")
			case "elasticsearch":
				pv("elasticsearch", "10Gi")
			case "tdengine":
				// data/log 两套 PV 共用一个 chart 存储类（local-tdengine），PV 名前缀要区分
				if err := ensureLocalPVsWithSC(stepCtx, cs, targetNS, "tdengine-data", "tdengine", "10Gi", 1, log); err != nil {
					logf(log, "  [警告] 创建 tdengine-data 本地 PV 失败: %v", err)
				}
				if err := ensureLocalPVsWithSC(stepCtx, cs, targetNS, "tdengine-log", "tdengine", "10Gi", 1, log); err != nil {
					logf(log, "  [警告] 创建 tdengine-log 本地 PV 失败: %v", err)
				}
			case "kafka":
				// 老版本 chart 的 kafka-*-data-* PV 是 local: 类型（要求节点目录预先存在），
				// 新 chart 改成了 hostPath，但 PV 的 volume source 不可改、同名 PV 会一直沿用旧的，
				// 导致 Pod 卡在 path does not exist。这里把旧的 local: PV 删掉让 chart 重建。
				cleanupLegacyKafkaPVs(stepCtx, cs, log)
				// hostPath 目录由 kubelet 用 root 建，kafka 以 1001 写会 Permission denied，
				// 先把目录建好并放开权限
				ensureKafkaDataDirs(stepCtx, cs, log)
			}
		}
		// 中间件 chart 的 step.Version 是 chart 版本，不是镜像 tag（业务 chart 才是镜像 tag）
		chartVer, imageVer := "", step.Version
		if step.Project == "middleware" {
			chartVer, imageVer = step.Version, ""
		}
		if err := installChart(stepCtx, cs, targetNS, step.Name, step.Project, step.Chart, chartVer, imageVer, "", log); err != nil {
			return fmt.Errorf("helm 部署失败: %w", err)
		}
		// 共享中间件：给业务写死的默认地址补别名（kafka.middleware / mysql.middleware）
		if step.Project == "middleware" {
			switch step.Chart {
			case "kafka":
				// 本地盘 PV 是 kubelet 用 root 建的，kafka 以 1001 运行会报
				// "mkdir: cannot create directory '/bitnami/kafka/config': Permission denied"，
				// 装完补一个 root initContainer 改权限（幂等）。
				if err := ensureKafkaWritable(stepCtx, cs, targetNS, log); err != nil {
					logf(log, "  [警告] 修正 kafka 数据目录权限失败: %v", err)
				}
				if err := ensureServiceAlias(stepCtx, cs, targetNS, "kafka", "kafka-kafka"); err != nil {
					logf(log, "  [警告] 创建 kafka 别名 Service 失败: %v", err)
				}
				// 业务二进制里 Kafka 用的是 KubeBlocks 时代的 broker 地址
				// kafka-kafka-broker-advertised-listener-{0,1,2}，这里补同名别名指到 kafka-kafka
				for i := 0; i < 3; i++ {
					name := fmt.Sprintf("kafka-kafka-broker-advertised-listener-%d", i)
					if err := ensureServiceAlias(stepCtx, cs, targetNS, name, "kafka-kafka"); err != nil {
						logf(log, "  [警告] 创建 %s 别名 Service 失败: %v", name, err)
					}
				}
			case "mysql":
				if err := ensureServiceAlias(stepCtx, cs, targetNS, "mysql", "mysql-mysql"); err != nil {
					logf(log, "  [警告] 创建 mysql 别名 Service 失败: %v", err)
				}
			}
		}
		return nil
	case "sql":
		if strings.TrimSpace(step.Script) == "" {
			return nil
		}
		body := renderStepBody(step.Script, step.Params)
		if left := unresolvedPlaceholder(body); left != "" {
			logf(log, "  警告: 占位符 %s 未填值", left)
		}
		if err := execSQL(stepCtx, cs, ns, body, log); err != nil {
			return fmt.Errorf("SQL 执行失败: %w", err)
		}
		return nil
	case "script":
		if strings.TrimSpace(step.Script) == "" {
			return nil
		}
		body := renderStepBody(step.Script, step.Params)
		if left := unresolvedPlaceholder(body); left != "" {
			logf(log, "  警告: 占位符 %s 未填值", left)
		}
		if err := runShellJob(stepCtx, cs, ns, step.Name, body); err != nil {
			return fmt.Errorf("脚本作业创建失败: %w", err)
		}
		return nil
	case "builtin":
		if step.Builtin == "" {
			logf(log, "  跳过：缺少内置动作 key")
			return nil
		}
		targetNS := step.Namespace
		if targetNS == "" {
			// 内置步骤没写命名空间时按组件归属推导：中间件/数据库初始化归 middleware，
			// 其余（收尾等）跟随模板默认命名空间。全量模板的 kite 步骤写了 kite-system，
			// 默认 ns 会取成 kite-system，不能让它把 KubeBlocks MySQL 等中间件也装进去。
			targetNS = defaultStepNamespace(step, ns)
		}
		if targetNS == "" {
			return fmt.Errorf("未指定命名空间")
		}
		// 内置步骤可能排在业务 Helm 之前，此时命名空间还没被 helm 步骤创建出来
		if err := createNamespace(stepCtx, cs, targetNS); err != nil {
			logf(log, "  警告: 建命名空间失败: %v", err)
		}
		if err := runBuiltinStep(stepCtx, cs, targetNS, step.Builtin, step.Params, log); err != nil {
			return fmt.Errorf("内置动作执行失败: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("未知步骤类型: %s", step.Type)
	}
}

// defaultHelmNamespace 步骤没写 Namespace 时的默认命名空间。
// 全量模板里 kite 步骤写了 kite-system，模板默认 ns 会被带偏，所以每个 project
// 都按归属给默认命名空间：middleware 的 chart 归 middleware（kite 除外），
// pess 归 pess，tbos 归 tbos；其余才用模板默认 ns。
func defaultHelmNamespace(step model.TemplateStep, tplNS string) string {
	switch step.Project {
	case "middleware":
		switch step.Chart {
		case "kube-prometheus-stack":
			// 监控组件与 deploy（deploy_monitoring.go prometheusNS="monitoring"）一致，
			// 不能按 project=middleware 塞进 middleware
			return "monitoring"
		case "kite":
			return "kite-system"
		default:
			return "middleware"
		}
	case "pess":
		return "pess"
	case "tbos":
		return "tbos"
	default:
		return tplNS
	}
}

// defaultStepNamespace 内置步骤没写 Namespace 时的默认命名空间。
// 中间的数据库/中间件类内置动作归 middleware；其余（收尾等）才用模板默认 ns。
func defaultStepNamespace(step model.TemplateStep, tplNS string) string {
	switch {
	case strings.HasPrefix(step.Builtin, "middleware"):
		return "middleware"
	case step.Builtin == "init-databases" || step.Builtin == "tbos-ddl":
		return "middleware"
	default:
		return tplNS
	}
}

// runShellJob 用 busybox Job 在命名空间里执行一段 shell 脚本。
func runShellJob(ctx context.Context, cs *cluster.ClientSet, ns, name, script string) error {
	jobName := sanitizeName(name)
	if jobName == "" {
		jobName = "tpl-script"
	}
	job := fmt.Sprintf(`apiVersion: batch/v1
kind: Job
metadata:
  name: %s
  namespace: %s
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: script
          image: %s/library/busybox:latest
          command: ["sh", "-c"]
          args:
            - |
%s
`, jobName, ns, CentralRegistry, indent(script, "              "))
	return applyManifests(ctx, cs, ns, job)
}

func indent(s, prefix string) string {
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SeedTemplates 首次运行时为两种内置形态各创建一个模板（不覆盖已有数据）。
// 之后每次启动都会把内置步骤补齐到还没有内置步骤的模板里。
// MiddlewareTemplateName 中间件模板名：只下发中间件，数据库类型用步骤参数 db 选择。
const MiddlewareTemplateName = "中间件（MySQL/TiDB）"

// BaseTemplateName 底座模板名：只含基础底座（K8s 安装器 + Longhorn + OS 依赖），导出为底座包。
const BaseTemplateName = "基础底座（K8s + Longhorn）"

// middlewareTemplateSteps 中间件模板的步骤：每个组件单独一步，可单独增删/排序。
// 所有组件都走 Harbor 上的 chart（deploy 侧同源，chart/镜像能跟随 deploy 更新）：
// mysql / kafka / redis / elasticsearch / tdengine；隔离环境的单副本形态由 values 决定。
func middlewareTemplateSteps(db string) []model.TemplateStep {
	if db == "" {
		db = "tidb"
	}
	var out []model.TemplateStep
	if strings.ToLower(db) == "mysql" {
		out = append(out, model.TemplateStep{Type: "helm", Name: "mysql", Project: "middleware", Chart: "mysql", Version: "0.1.2"})
	} else {
		// TiDB 场景由内置步骤装 tidb-operator + tidb chart（MySQL 不部署）
		out = append(out, model.TemplateStep{
			Type: "builtin", Builtin: "middleware-mysql",
			Name:   builtinStepNames["middleware-mysql"],
			Params: map[string]string{"db": db},
		})
	}
	out = append(out, model.TemplateStep{Type: "helm", Name: "kafka", Project: "middleware", Chart: "kafka", Version: "0.1.1"})
	out = append(out, model.TemplateStep{Type: "helm", Name: "redis", Project: "middleware", Chart: "redis", Version: "0.1.0"})
	out = append(out, model.TemplateStep{Type: "helm", Name: "elasticsearch", Project: "middleware", Chart: "elasticsearch", Version: "0.1.1"})
	out = append(out, model.TemplateStep{Type: "helm", Name: "tdengine", Project: "middleware", Chart: "tdengine", Version: "0.1.2"})
	return out
}

// seedMiddlewareTemplate 中间件单独成模板，每个组件一步。
// 已存在的旧版（只有一个合并的「下发中间件」步骤）会被展开成组件步骤。
func seedMiddlewareTemplate() {
	var tpl model.EnvironmentTemplate
	if err := model.DB.Where("name = ?", MiddlewareTemplateName).First(&tpl).Error; err != nil {
		b, err := json.Marshal(middlewareTemplateSteps("tidb"))
		if err != nil {
			return
		}
		_ = model.DB.Create(&model.EnvironmentTemplate{
			Name:        MiddlewareTemplateName,
			Description: "只下发中间件，每个组件单独一步（MySQL/TiDB、Kafka、Redis 哨兵、ES、TDengine）。",
			Steps:       string(b),
		}).Error
		return
	}
	var steps []model.TemplateStep
	if err := json.Unmarshal([]byte(tpl.Steps), &steps); err != nil {
		return
	}
	// 旧版只有一个合并步骤 → 展开；旧版含手工写的 middleware-redis → 换成官方 chart 步骤
	if len(steps) == 1 && steps[0].Type == "builtin" && steps[0].Builtin == "middleware" {
		db := steps[0].Params["db"]
		b, err := json.Marshal(middlewareTemplateSteps(db))
		if err != nil {
			return
		}
		model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
		return
	}
	// 内置步骤显示名跟随代码；数据库默认值也从 mysql 迁到 tidb（仅当用户没改过名字）
	changed := false
	for i, s := range steps {
		if s.Type != "builtin" {
			continue
		}
		if want := builtinStepNames[s.Builtin]; want != "" && want != s.Name {
			steps[i].Name = want
			changed = true
		}
		if s.Builtin == "middleware-mysql" && (s.Params["db"] == "" || s.Params["db"] == "mysql") &&
			s.Name == "MySQL（KubeBlocks）" {
			if steps[i].Params == nil {
				steps[i].Params = map[string]string{}
			}
			steps[i].Params["db"] = "tidb"
			changed = true
		}
	}
	if changed {
		if b, err := json.Marshal(steps); err == nil {
			model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
		}
	}
	// Kafka 从内置 KubeBlocks 步骤迁到 bitnami chart（middleware/kafka，KRaft）
	hasHelmKafka := false
	for _, s := range steps {
		if s.Type == "helm" && s.Project == "middleware" && s.Chart == "kafka" {
			hasHelmKafka = true
			break
		}
	}
	var convertedSteps []model.TemplateStep
	kafkaConverted := false
	for _, s := range steps {
		if s.Type == "builtin" && s.Builtin == "middleware-kafka" {
			kafkaConverted = true
			if !hasHelmKafka {
				convertedSteps = append(convertedSteps, model.TemplateStep{Type: "helm", Name: "kafka", Project: "middleware", Chart: "kafka", Version: "0.1.1"})
				hasHelmKafka = true
			}
			continue
		}
		convertedSteps = append(convertedSteps, s)
	}
	if kafkaConverted {
		steps = convertedSteps
		if b, err := json.Marshal(steps); err == nil {
			model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
		}
	}
	// 内置中间件步骤统一迁到 Harbor chart（与 deploy 仓库同源，chart/镜像可跟随更新）
	chartOfBuiltin := map[string]model.TemplateStep{
		"middleware-redis":         {Type: "helm", Name: "redis", Project: "middleware", Chart: "redis", Version: "0.1.0"},
		"middleware-elasticsearch": {Type: "helm", Name: "elasticsearch", Project: "middleware", Chart: "elasticsearch", Version: "0.1.1"},
		"middleware-tdengine":      {Type: "helm", Name: "tdengine", Project: "middleware", Chart: "tdengine", Version: "0.1.2"},
	}
	hasHelm := map[string]bool{}
	for _, s := range steps {
		if s.Type == "helm" && s.Project == "middleware" {
			hasHelm[s.Chart] = true
		}
	}
	converted := make([]model.TemplateStep, 0, len(steps))
	changedBits := false
	for _, s := range steps {
		if target, ok := chartOfBuiltin[s.Builtin]; ok && s.Type == "builtin" {
			changedBits = true
			if !hasHelm[target.Chart] {
				converted = append(converted, target)
				hasHelm[target.Chart] = true
			}
			continue
		}
		converted = append(converted, s)
	}
	if changedBits {
		steps = converted
		if b, err := json.Marshal(steps); err == nil {
			model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
		}
	}
	return
}

// FullTemplateName 全量交付模板：底座(base 包) + 中间件 + 平台组件 + PESS + TBOS。
const FullTemplateName = "全量交付（平台+PESS+TBOS）"

// migrateKafkaStep 把模板里的内置 KubeBlocks Kafka 步骤换成 bitnami chart（middleware/kafka）。
func migrateKafkaStep(tpl model.EnvironmentTemplate) {
	var steps []model.TemplateStep
	if json.Unmarshal([]byte(tpl.Steps), &steps) != nil {
		return
	}
	hasHelmKafka := false
	for _, s := range steps {
		if s.Type == "helm" && s.Project == "middleware" && s.Chart == "kafka" {
			hasHelmKafka = true
			break
		}
	}
	changed := false
	var out []model.TemplateStep
	for _, s := range steps {
		if s.Type == "builtin" && s.Builtin == "middleware-kafka" {
			changed = true
			if !hasHelmKafka {
				out = append(out, model.TemplateStep{Type: "helm", Name: "kafka", Project: "middleware", Chart: "kafka", Version: "0.1.1"})
				hasHelmKafka = true
			}
			continue
		}
		out = append(out, s)
	}
	if changed {
		if b, err := json.Marshal(out); err == nil {
			model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
		}
	}
}

// ensureDatabaseInitSteps 给业务模板补数据库初始化步骤（已有模板迁移，幂等）：
// PESS 需要 13 个业务库；TBOS 还需要 yjtbos 用户与库表。
// 位置固定在「第一个 pess/tbos 业务 helm 之前」（即中间件之后），保证建库先于业务、后于 MySQL。
func ensureDatabaseInitSteps() {
	var list []model.EnvironmentTemplate
	if err := model.DB.Find(&list).Error; err != nil {
		return
	}
	for _, t := range list {
		var steps []model.TemplateStep
		if json.Unmarshal([]byte(t.Steps), &steps) != nil {
			continue
		}
		hasPess, hasTbos := false, false
		for _, s := range steps {
			if s.Type == "helm" {
				switch s.Project {
				case "pess":
					hasPess = true
				case "tbos":
					hasTbos = true
				}
			}
		}
		if !hasPess && !hasTbos {
			continue
		}
		// 去掉旧的初始化步骤，按业务需求重新插入到正确位置
		var body []model.TemplateStep
		for _, s := range steps {
			if s.Type == "builtin" && (s.Builtin == "init-databases" || s.Builtin == "tbos-ddl") {
				continue
			}
			body = append(body, s)
		}
		var want []model.TemplateStep
		if hasPess {
			want = append(want, builtinStep("init-databases"))
		}
		if hasTbos {
			if !hasPess {
				want = append(want, builtinStep("init-databases"))
			}
			want = append(want, builtinStep("tbos-ddl"))
		}
		insertAt := len(body)
		for i, s := range body {
			if s.Type == "helm" && (s.Project == "pess" || s.Project == "tbos") {
				insertAt = i
				break
			}
		}
		merged := append([]model.TemplateStep{}, body[:insertAt]...)
		merged = append(merged, want...)
		merged = append(merged, body[insertAt:]...)
		if b, err := json.Marshal(merged); err == nil {
			if string(b) == t.Steps {
				continue
			}
			model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", t.ID).Update("steps", string(b))
		}
	}
}

// seedBaseTemplate 创建底座模板：一个 builtin base 步骤，导出时复制 /data/pkg 底座目录。
func seedBaseTemplate() {
	var tpl model.EnvironmentTemplate
	if err := model.DB.Where("name = ?", BaseTemplateName).First(&tpl).Error; err == nil {
		return
	}
	b, err := json.Marshal([]model.TemplateStep{{
		Type: "builtin", Builtin: "base",
		Name: "基础底座（K8s + Longhorn）",
	}})
	if err != nil {
		return
	}
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        BaseTemplateName,
		Description: "K8s 安装器（kk）+ Longhorn + OS 依赖镜像；导出为可裸机安装的底座包。",
		Steps:       string(b),
	}).Error
}

// seedFullTemplate 全量交付模板：一次把整平台装出来。
// 底座步骤（builtin base）让导出时带上 /data/pkg 底座目录，成为整包。
func seedFullTemplate() {
	var count int64
	model.DB.Model(&model.EnvironmentTemplate{}).Where("name = ?", FullTemplateName).Count(&count)
	if count > 0 {
		// 旧版全量模板没有底座步骤：补一个到最前，导出即整包
		var tpl model.EnvironmentTemplate
		if err := model.DB.Where("name = ?", FullTemplateName).First(&tpl).Error; err == nil {
			var steps []model.TemplateStep
			if json.Unmarshal([]byte(tpl.Steps), &steps) == nil {
				hasBase := false
				for _, s := range steps {
					if s.Type == "builtin" && s.Builtin == "base" {
						hasBase = true
						break
					}
				}
				if !hasBase {
					steps = append([]model.TemplateStep{{Type: "builtin", Builtin: "base", Name: "基础底座（K8s + Longhorn）"}}, steps...)
					if b, err := json.Marshal(steps); err == nil {
						model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
					}
				}
				// kite 平台组件要装在独立命名空间 kite-system（与现网一致），
				// 早期模板没写 Namespace，会跟着模板命名空间落到 middleware 里。
				fixed := false
				for i := range steps {
					if steps[i].Type == "helm" && steps[i].Chart == "kite" && steps[i].Namespace == "" {
						steps[i].Namespace = "kite-system"
						fixed = true
					}
				}
				if fixed {
					if b, err := json.Marshal(steps); err == nil {
						model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
					}
				}
				// 全量模板里的 longhorn helm 步骤迁回内嵌清单（Harbor 那个 0.1.0 chart 拉不下来）
				migrated := false
				for i := range steps {
					if steps[i].Type == "helm" && steps[i].Chart == "longhorn" {
						steps[i] = model.TemplateStep{Type: "builtin", Builtin: "longhorn", Name: "longhorn"}
						migrated = true
					}
					// 监控组件与 deploy 一致放 monitoring；早期模板没写 Namespace，
					// 会被模板默认 ns（kite-system）带偏
					if steps[i].Type == "helm" && steps[i].Chart == "kube-prometheus-stack" && steps[i].Namespace == "" {
						steps[i].Namespace = "monitoring"
						migrated = true
					}
					// 全量初始部署的数据库默认用 TiDB（与 deploy 新集群默认一致），
					// 存量模板里还是 db=mysql（KubeBlocks）的迁到 tidb
					if steps[i].Builtin == "middleware-mysql" && strings.ToLower(strings.TrimSpace(steps[i].Params["db"])) == "mysql" {
						if steps[i].Params == nil {
							steps[i].Params = map[string]string{}
						}
						steps[i].Params["db"] = "tidb"
						migrated = true
					}
				}
				if migrated {
					if b, err := json.Marshal(steps); err == nil {
						model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", tpl.ID).Update("steps", string(b))
					}
				}
			}
		}
		// Kafka 从内置 KubeBlocks 步骤迁到 bitnami chart
		var tpl2 model.EnvironmentTemplate
		if err := model.DB.Where("name = ?", FullTemplateName).First(&tpl2).Error; err == nil {
			migrateKafkaStep(tpl2)
		}
		return
	}
	steps := []model.TemplateStep{{Type: "builtin", Builtin: "base", Name: "基础底座（K8s + Longhorn）"}}
	steps = append(steps, middlewareTemplateSteps("tidb")...)
	// 数据库初始化：中间件就绪后建业务库 + TBOS 库表，再装业务
	steps = append(steps, builtinStep("init-databases"), builtinStep("tbos-ddl"))
	// 平台组件：存储 + 监控（含 Grafana）+ 控制台
	// Longhorn 没有可用的 OCI chart（Harbor 里的 0.1.0 是占位/损坏 artifact），
	// 直接用内嵌清单 apply，和「基础底座」模板保持一致。
	steps = append(steps,
		model.TemplateStep{Type: "builtin", Builtin: "longhorn", Name: "longhorn"},
		model.TemplateStep{Type: "helm", Name: "kube-prometheus-stack", Project: "middleware", Chart: "kube-prometheus-stack", Version: "87.19.0", Namespace: "monitoring"},
		model.TemplateStep{Type: "helm", Name: "kite", Project: "middleware", Chart: "kite", Version: "0.17.0", Namespace: "kite-system"},
	)
	for _, c := range pessCharts {
		steps = append(steps, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart})
	}
	for _, c := range tbosCharts {
		steps = append(steps, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart})
	}
	b, err := json.Marshal(steps)
	if err != nil {
		return
	}
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        FullTemplateName,
		Description: "整平台交付：中间件 + 存储/监控/控制台 + PESS 全部服务 + TBOS 全部服务；底座由 base 包负责。",
		Steps:       string(b),
	}).Error
}

func SeedTemplates() {
	defer ensureBuiltinSteps()
	defer seedMiddlewareTemplate()
	defer seedFullTemplate()
	defer seedBaseTemplate()
	defer ensureDatabaseInitSteps()
	var count int64
	if err := model.DB.Model(&model.EnvironmentTemplate{}).Count(&count).Error; err != nil || count > 0 {
		return
	}
	allCharts := []model.TemplateStep{}
	for _, c := range pessCharts {
		allCharts = append(allCharts, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart})
	}
	for _, c := range tbosCharts {
		allCharts = append(allCharts, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart})
	}
	stepsJSON, _ := json.Marshal(allCharts)
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        "PESS 隔离环境",
		Description: "在单个命名空间部署 PESS + TBOS 全部 Helm 服务（可编辑增删步骤）",
		Steps:       string(stepsJSON),
	}).Error

	pessSteps := []model.TemplateStep{builtinStep("init-databases")}
	for _, c := range pessCharts {
		pessSteps = append(pessSteps, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart})
	}
	tbosSteps := []model.TemplateStep{builtinStep("init-databases"), builtinStep("tbos-ddl")}
	for _, c := range tbosCharts {
		tbosSteps = append(tbosSteps, model.TemplateStep{Type: "helm", Name: c.release, Project: c.project, Chart: c.chart, Namespace: "tbos"})
	}
	pessJSON, _ := json.Marshal(pessSteps)
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        "PESS 独立",
		Description: "仅部署 PESS 服务到下发命名空间",
		Steps:       string(pessJSON),
	}).Error
	combined := append(append([]model.TemplateStep{}, pessSteps...), tbosSteps...)
	combinedJSON, _ := json.Marshal(combined)
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        "PESS + TBOS 原版独立",
		Description: "PESS 部署到下发命名空间，TBOS 部署到 tbos 命名空间",
		Steps:       string(combinedJSON),
	}).Error
	tbosJSON, _ := json.Marshal(tbosSteps)
	_ = model.DB.Create(&model.EnvironmentTemplate{
		Name:        "TBOS 独立",
		Description: "仅部署 TBOS 服务到 tbos 命名空间",
		Steps:       string(tbosJSON),
	}).Error
}
