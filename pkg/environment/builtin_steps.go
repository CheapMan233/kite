package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
)

// 内置动作的名字（模板步骤展示用）。
var builtinStepNames = map[string]string{
	"middleware":          "下发中间件（MySQL/ES/Kafka/Redis/TDengine）",
	"middleware-mysql":          "数据库（TiDB/MySQL）",
	"middleware-kafka":          "Kafka（KubeBlocks）",
	"middleware-redis":          "Redis 单实例 + 哨兵",
	"middleware-elasticsearch":  "Elasticsearch",
	"middleware-tdengine":       "TDengine",
	"mysql-root-password": "重置 MySQL root 密码",
	"init-databases":      "建业务库与 yjtbos 用户",
	"tbos-ddl":            "TBOS 库表初始化",
	"default-license":     "写入默认 license",
	"rbac":                "下发 RBAC",
	"kafka-topics":        "Kafka topic 预建",
	"host-aliases":        "注入中间件 hostAliases",
	"expose-ports":        "暴露 web-client / web 端口",
	"restart-deployments": "重启业务 Deployment",
	"sync-menus":          "同步菜单到 auth",
}

// builtinPreKeys 只依赖中间件、不碰业务 Pod/Service 的动作，排在业务 Helm 之前：
// 业务服务启动时库表/中间件已经就绪，避免起来就 CrashLoop。
var builtinPreKeys = []string{
	"middleware",
	"mysql-root-password",
	"init-databases",
	"tbos-ddl",
	"rbac",
	"kafka-topics",
}

// builtinPostKeys 依赖业务 Deployment/Service/Pod 的动作，只能排在业务 Helm 之后。
// default-license 放在最后：base.license 表由 auth 服务启动时自己建
//（init-databases.sh 只建空库、不含建表），等前面步骤把服务都拉起来、表确实存在后再写。
var builtinPostKeys = []string{
	"host-aliases",
	"expose-ports",
	"restart-deployments",
	"sync-menus",
	"default-license",
}

func builtinStep(key string) model.TemplateStep {
	return model.TemplateStep{Type: "builtin", Builtin: key, Name: builtinStepNames[key]}
}

// isolatedTemplateName 只有「PESS 隔离环境」会自动带上内置动作；
// 其它模板（PESS 独立 / 原版独立 / TBOS 独立）保持纯 Helm 步骤。
const isolatedTemplateName = "PESS 隔离环境"

func builtinPreSteps() []model.TemplateStep {
	out := make([]model.TemplateStep, 0, len(builtinPreKeys))
	for _, k := range builtinPreKeys {
		out = append(out, builtinStep(k))
	}
	return out
}

func builtinPostSteps() []model.TemplateStep {
	out := make([]model.TemplateStep, 0, len(builtinPostKeys))
	for _, k := range builtinPostKeys {
		out = append(out, builtinStep(k))
	}
	return out
}

// runBuiltinStep 执行一个内置动作。params 是模板步骤上配置的参数（如中间件的 db=mysql|tidb）。
func runBuiltinStep(ctx context.Context, cs *cluster.ClientSet, ns, key string, params map[string]string, log io.Writer) error {
	switch key {
	case "base":
		return fmt.Errorf("基础底座由离线包 install.sh 安装（K8s + Longhorn），不支持在集群内下发")
	case "middleware":
		db := strings.ToLower(strings.TrimSpace(params["db"]))
		if db == "" {
			db = "mysql"
		}
		return applyMiddleware(ctx, cs, ns, db, log)
	case "middleware-mysql", "middleware-kafka", "middleware-redis", "middleware-elasticsearch", "middleware-tdengine":
		comp, ok := middlewareComponentByKey(key)
		if !ok {
			return fmt.Errorf("未知的中间件组件: %s", key)
		}
		if key == "middleware-mysql" {
			db := strings.ToLower(strings.TrimSpace(params["db"]))
			if db == "tidb" {
				logf(log, "  数据库类型: TiDB（跳过 KubeBlocks MySQL）")
				return installTiDB(ctx, cs, ns, log)
			}
		}
		mfs := selectDocs(middlewareManifests(ns), comp.Objects)
		mfs = replaceImageTag(mfs, comp.ImageRepos, params["version"])
		return applyManifests(ctx, cs, ns, mfs)
	case "mysql-root-password":
		return initMySQL(ctx, cs, ns, log)
	case "init-databases":
		return initDatabases(ctx, cs, ns, log)
	case "tbos-ddl":
		return applyTbosDDL(ctx, cs, ns, log)
	case "default-license":
		return writeDefaultLicense(ctx, cs, ns, log)
	case "rbac":
		return applyManifests(ctx, cs, ns, rbacManifests(ns))
	case "host-aliases":
		return injectHostAliases(ctx, cs, ns, log)
	case "kafka-topics":
		createKafkaTopics(ctx, cs, ns, log)
		return nil
	case "expose-ports":
		exposeServices(ctx, cs, ns, "", log)
		return nil
	case "restart-deployments":
		restartDeployments(ctx, cs, ns, log)
		return nil
	case "sync-menus":
		syncMenus(ctx, cs, ns, log)
		return nil
	default:
		return fmt.Errorf("未知的内置动作: %s", key)
	}
}

// ensureBuiltinSteps 只在「PESS 隔离环境」还没有内置步骤时补齐一次：
// 前置放最前、后置放最后。补齐之后不再干预顺序，用户可以随意拖动/删除（模板不做前置后置限制）。
func ensureBuiltinSteps() {
	var list []model.EnvironmentTemplate
	if err := model.DB.Find(&list).Error; err != nil {
		return
	}
	for _, t := range list {
		if t.Name != isolatedTemplateName {
			continue
		}
		var steps []model.TemplateStep
		if err := json.Unmarshal([]byte(t.Steps), &steps); err != nil {
			continue
		}
		hasBuiltin := false
		for _, s := range steps {
			if s.Type == "builtin" {
				hasBuiltin = true
				break
			}
		}
		if !hasBuiltin {
			next := append(append(builtinPreSteps(), steps...), builtinPostSteps()...)
			steps = next
		}
		// Redis：隔离环境用单实例清单步骤（Deployment + Service redis，不带哨兵）；
		// 老的 helm redis 步骤（bitnami 1主2从）会被替换成这个 builtin 步骤。
		hasRedis := false
		insertAt := -1
		for i, s := range steps {
			if s.Builtin == "middleware-redis" {
				hasRedis = true
			}
			if s.Type == "builtin" && s.Builtin == "middleware" {
				insertAt = i + 1
			}
		}
		if !hasRedis {
			redisStep := model.TemplateStep{Type: "builtin", Builtin: "middleware-redis", Name: builtinStepNames["middleware-redis"]}
			// 去掉已存在的 helm redis 步骤，避免两套 Redis 并存
			filtered := make([]model.TemplateStep, 0, len(steps))
			for _, s := range steps {
				if s.Type == "helm" && s.Chart == "redis" {
					continue
				}
				filtered = append(filtered, s)
			}
			steps = filtered
			if insertAt < 0 || insertAt > len(steps) {
				steps = append(steps, redisStep)
			} else {
				steps = append(steps[:insertAt], append([]model.TemplateStep{redisStep}, steps[insertAt:]...)...)
			}
		}
		// 内置步骤的显示名跟随代码更新（如 Redis 从哨兵改单实例）
		for i, s := range steps {
			if s.Type == "builtin" && s.Builtin != "" {
				if want := builtinStepNames[s.Builtin]; want != "" && want != s.Name {
					steps[i].Name = want
				}
			}
		}
		b, err := json.Marshal(steps)
		if err != nil {
			continue
		}
		if string(b) == t.Steps {
			continue
		}
		model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", t.ID).Update("steps", string(b))
	}
}
