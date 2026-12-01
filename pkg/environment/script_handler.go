package environment

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
)

// normalizeParams 去掉空 key、去重，并校验 key 只能是字母数字下划线（才能作为 {{key}} 占位符）。
func normalizeParams(in []scriptParam) []scriptParam {
	out := make([]scriptParam, 0, len(in))
	seen := map[string]bool{}
	for _, p := range in {
		k := strings.TrimSpace(p.Key)
		if k == "" || seen[k] {
			continue
		}
		ok := true
		for _, r := range k {
			if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				continue
			}
			ok = false
			break
		}
		if !ok {
			continue
		}
		seen[k] = true
		p.Key = k
		if strings.TrimSpace(p.Label) == "" {
			p.Label = k
		}
		out = append(out, p)
	}
	return out
}

// 内置脚本的内容：与 provisionEnvironmentAfterInstall 里实际执行的动作保持一致，
// 目的是让「脚本管理」页面能看见一次下发到底跑了哪些前置/后置脚本和 SQL。
func builtinScripts() []model.EnvScript {
	dbInitSQL := `CREATE DATABASE IF NOT EXISTS alarm CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS asset CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS base CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS cloudPESS CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS cnit CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS dutyManager CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS gateway CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS message CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS personalHub CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS report CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS tbos CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS wiki CHARACTER SET utf8mb4;
CREATE DATABASE IF NOT EXISTS workOrder CHARACTER SET utf8mb4;
CREATE USER IF NOT EXISTS 'yjtbos'@'%' IDENTIFIED BY 'Tencent123';
GRANT ALL PRIVILEGES ON tbos.* TO 'yjtbos'@'%';
FLUSH PRIVILEGES;`

	licenseSQL := `INSERT INTO base.license
  (created_at, updated_at, license, name, app, version, type, services, policy,
   license_id, build_at, effected_at, expired_at)
SELECT NOW(3), NOW(3), '<内置 general license，可用环境变量 CLUSTERONE_DEFAULT_LICENSE 覆盖>',
       '', '', '', 'general', '[]',
       '{"migrationAllowed": false, "authUnavailableMode": "useLastKnownGood", "machineCodeMismatchAction": "block"}',
       'GeneralLicense', '0000-00-00 00:00:00', '2026-11-26 09:33:58', '2026-12-27 09:34:00'
WHERE NOT EXISTS (SELECT 1 FROM base.license WHERE type = 'general');`

	kafkaScript := `# 单 broker 场景：先探活，再按 RF=1 / min.insync.replicas=1 预建全部 topic
# 必须清掉 JMX_PORT，否则 kafka-topics.sh 会去连 JMX(5555) 而不是 9092
TOPICS="alarm gateway_log ASSET_SPACE_DELETE agent_points CAPACITY_LOG
DATA_COLLECTION_OPERATION_LOG MESSAGE_EMAIL MESSAGE_NORMAL
STORAGE_RULE_POINT_TOPIC SUBSYSTEM_OPERATION_LOG TBOSADAPTER_OPERATION_LOG"

for t in $TOPICS; do
  env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 \
    --create --if-not-exists --topic "$t" --partitions 10 --replication-factor 1
  env -u JMX_PORT kafka-configs.sh --bootstrap-server localhost:9092 \
    --alter --entity-type topics --entity-name "$t" --add-config min.insync.replicas=1
done

env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 \
  --create --if-not-exists --topic __consumer_offsets --partitions 50 \
  --replication-factor 1 --config cleanup.policy=compact --config segment.bytes=104857600`

	menuScript := `# 通过 port-forward 把 auth 的 8000 端口映射到本地，再 POST 菜单同步
# 等价于：kubectl port-forward pod/<auth-pod> 0:8000
# 随后 curl -X POST http://127.0.0.1:<本地端口>/base/api/v1/role/menu/sync -d @menu.json`

	return []model.EnvScript{
		{
			Name:        "等待中间件就绪",
			Kind:        "script",
			Phase:       "pre",
			Description: "下发业务服务前，等 MySQL / Kafka / ES 真正可连（Pod Ready 不等于端口已监听）",
			Content: `# MySQL：Pod 4/4 Ready 后 3306 仍可能未监听，需轮询
for i in $(seq 1 36); do
  mysql -h127.0.0.1 -uroot -p"$ROOT_PWD" -e "select 1" >/dev/null 2>&1 && break
  sleep 5
done

# Kafka：先探活再建 topic
for i in $(seq 1 36); do
  env -u JMX_PORT kafka-topics.sh --bootstrap-server localhost:9092 --list >/dev/null 2>&1 && break
  sleep 5
done`,
			Builtin: true,
		},
		{
			Name:        "重置 MySQL root 密码",
			Kind:        "script",
			Phase:       "post",
			Description: "把 KubeBlocks 生成的 root 密码改成 cnit，重复下发时两个候选密码都会尝试（幂等）",
			Content: `# 依次尝试初始密码与 cnit，任一成功即可（重复下发不会白等）
mysql -h127.0.0.1 -uroot -p"$ROOT_PWD" \
  -e "ALTER USER 'root'@'%' IDENTIFIED BY 'cnit'; FLUSH PRIVILEGES;"`,
			Builtin: true,
		},
		{
			Name:        "建业务库与 yjtbos 用户",
			Kind:        "sql",
			Phase:       "post",
			Description: "创建 13 个业务库与 TBOS 专用账号（幂等，IF NOT EXISTS）",
			Content:     dbInitSQL,
			Builtin:     true,
		},
		{
			Name:        "TBOS 库表初始化",
			Kind:        "sql",
			Phase:       "post",
			Description: "导入 TBOS 建表脚本（t_mozu_info 等 10 张表），已改写为 IF NOT EXISTS 保证可重复下发",
			Content:     tbosDDL,
			Builtin:     true,
		},
		{
			Name:        "写入默认 license",
			Kind:        "sql",
			Phase:       "post",
			Description: "新环境写入 general license，已存在则不覆盖；可用 CLUSTERONE_DEFAULT_LICENSE 覆盖内容",
			Content:     licenseSQL,
			Builtin:     true,
		},
		{
			Name:        "注入中间件 hostAliases",
			Kind:        "script",
			Phase:       "post",
			Description: "把 mysql / redis / redis-sentinel / tdengine / kafka 等服务地址按 IP 归并后写入所有 Deployment 的 hostAliases",
			Content: `# 按 IP 归并（同一 IP 只能出现一条，否则 API Server 报 duplicate entries）
# mysql 同时映射 tidb-tidb.middleware，兼容仍写死 TiDB 域名的 chart
kubectl -n "$NS" get svc mysql-mysql redis redis-sentinel tdengine-rest kafka -o wide
kubectl -n "$NS" patch deploy --all --type=merge -p '{"spec":{"template":{"spec":{"hostAliases":[...]}}}}'`,
			Builtin: true,
		},
		{
			Name:        "Kafka topic 预建",
			Kind:        "script",
			Phase:       "post",
			Description: "单 broker 环境按 RF=1 预建全部 topic，避免服务按 RF=3 建失败",
			Content:     kafkaScript,
			Builtin:     true,
		},
		{
			Name:        "暴露 web-client / web 端口",
			Kind:        "script",
			Phase:       "post",
			Description: "把 PESS web(web-client) 与 TBOS web 的 Service 改成 NodePort；PESS 的 http 会 301 到 https，对外请用 https 端口",
			Content: `kubectl -n "$NS" patch svc web-client -p '{"spec":{"type":"NodePort"}}'
kubectl -n "$NS" patch svc web -p '{"spec":{"type":"NodePort"}}'
kubectl -n "$NS" get svc web-client web`,
			Builtin: true,
		},
		{
			Name:        "重启业务 Deployment",
			Kind:        "script",
			Phase:       "post",
			Description: "配置类改动（configmap / hostAliases）只在容器启动时生效，需要触发一次滚动重启",
			Content: `kubectl -n "$NS" patch deploy --all --type=merge \
  -p "{\"spec\":{\"template\":{\"metadata\":{\"annotations\":{\"clusterone/restartedAt\":\"$(date -Iseconds)\"}}}}}"`,
			Builtin: true,
		},
		{
			Name:        "同步菜单到 auth",
			Kind:        "script",
			Phase:       "post",
			Description: "port-forward 到 auth:8000 后 POST 菜单定义，使新环境菜单与标准一致（成功返回 HTTP 200）",
			Content:     menuScript,
			Builtin:     true,
		},
	}
}

// SeedScripts 把内置脚本写入脚本库（按名字幂等 upsert，不覆盖用户自建脚本）。
func SeedScripts() {
	for _, s := range builtinScripts() {
		var existing model.EnvScript
		err := model.DB.Where("name = ?", s.Name).First(&existing).Error
		if err != nil {
			_ = model.DB.Create(&s).Error
			continue
		}
		if !existing.Builtin {
			// 同名但用户自建：不覆盖
			continue
		}
		// 内置脚本内容随代码演进，每次都刷新
		existing.Kind = s.Kind
		existing.Phase = s.Phase
		existing.Description = s.Description
		existing.Content = s.Content
		_ = model.DB.Save(&existing).Error
	}
}

type scriptRequest struct {
	Name        string        `json:"name"`
	Kind        string        `json:"kind"`
	Phase       string        `json:"phase"`
	Description string        `json:"description"`
	Content     string        `json:"content"`
	Params      []scriptParam `json:"params"`
}

type scriptParam struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Default  string `json:"default"`
	Required bool   `json:"required"`
}

// scriptResponse 把 Params 从 JSON 字符串还原成数组返回给前端。
type scriptResponse struct {
	ID          uint          `json:"id"`
	Name        string        `json:"name"`
	Kind        string        `json:"kind"`
	Phase       string        `json:"phase"`
	Description string        `json:"description"`
	Content     string        `json:"content"`
	Params      []scriptParam `json:"params"`
	Builtin     bool          `json:"builtin"`
	CreatedAt   time.Time     `json:"createdAt"`
	UpdatedAt   time.Time     `json:"updatedAt"`
}

func toScriptResponse(s model.EnvScript) scriptResponse {
	params := []scriptParam{}
	if strings.TrimSpace(s.Params) != "" {
		_ = json.Unmarshal([]byte(s.Params), &params)
	}
	if params == nil {
		params = []scriptParam{}
	}
	return scriptResponse{
		ID: s.ID, Name: s.Name, Kind: s.Kind, Phase: s.Phase,
		Description: s.Description, Content: s.Content, Params: params,
		Builtin: s.Builtin, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
}

// ListScriptsHandler GET /env-scripts
func ListScriptsHandler(c *gin.Context) {
	var list []model.EnvScript
	q := model.DB.Order("builtin desc, phase, name")
	if kind := c.Query("kind"); kind != "" {
		q = q.Where("kind = ?", kind)
	}
	if err := q.Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]scriptResponse, 0, len(list))
	for _, s := range list {
		out = append(out, toScriptResponse(s))
	}
	c.JSON(http.StatusOK, out)
}

// GetScriptHandler GET /env-scripts/:id
func GetScriptHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var s model.EnvScript
	if err := model.DB.First(&s, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, toScriptResponse(s))
}

func normalizeScript(req *scriptRequest) string {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return "脚本名不能为空"
	}
	req.Kind = strings.TrimSpace(req.Kind)
	if req.Kind != "script" && req.Kind != "sql" {
		req.Kind = "script"
	}
	req.Phase = strings.TrimSpace(req.Phase)
	if req.Phase != "pre" && req.Phase != "post" {
		req.Phase = "post"
	}
	if strings.TrimSpace(req.Content) == "" {
		return "脚本内容不能为空"
	}
	return ""
}

// CreateScriptHandler POST /env-scripts
func CreateScriptHandler(c *gin.Context) {
	var req scriptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := normalizeScript(&req); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	s := model.EnvScript{
		Name: req.Name, Kind: req.Kind, Phase: req.Phase,
		Description: req.Description, Content: req.Content,
	}
	if b, err := json.Marshal(normalizeParams(req.Params)); err == nil {
		s.Params = string(b)
	}
	if err := model.DB.Create(&s).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "创建失败（脚本名可能已存在）: " + err.Error()})
		return
	}
	c.JSON(http.StatusCreated, toScriptResponse(s))
}

// UpdateScriptHandler PUT /env-scripts/:id
func UpdateScriptHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var s model.EnvScript
	if err := model.DB.First(&s, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	if s.Builtin {
		c.JSON(http.StatusBadRequest, gin.H{"error": "内置脚本只读，不能修改"})
		return
	}
	var req scriptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if msg := normalizeScript(&req); msg != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": msg})
		return
	}
	s.Name, s.Kind, s.Phase = req.Name, req.Kind, req.Phase
	s.Description, s.Content = req.Description, req.Content
	if b, err := json.Marshal(normalizeParams(req.Params)); err == nil {
		s.Params = string(b)
	}
	if err := model.DB.Save(&s).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, toScriptResponse(s))
}

// DeleteScriptHandler DELETE /env-scripts/:id
func DeleteScriptHandler(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	var s model.EnvScript
	if err := model.DB.First(&s, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	if s.Builtin {
		c.JSON(http.StatusBadRequest, gin.H{"error": "内置脚本只读，不能删除"})
		return
	}
	if err := model.DB.Delete(&s).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
