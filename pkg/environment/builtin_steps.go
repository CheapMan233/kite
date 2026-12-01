package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
)

// 内置动作的名字（模板步骤展示用）。
var builtinStepNames = map[string]string{
	"middleware":          "下发中间件（MySQL/ES/Kafka/Redis/TDengine）",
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
// 注意 default-license：base.license 表是 auth 服务启动时自己建的（init-databases.sh 只建空库，
// 不含建表），所以必须在 auth 起来之后写，否则会 table doesn't exist。
var builtinPostKeys = []string{
	"default-license",
	"host-aliases",
	"expose-ports",
	"restart-deployments",
	"sync-menus",
}

func builtinStep(key string) model.TemplateStep {
	return model.TemplateStep{Type: "builtin", Builtin: key, Name: builtinStepNames[key]}
}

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

// runBuiltinStep 执行一个内置动作。
func runBuiltinStep(ctx context.Context, cs *cluster.ClientSet, ns, key string, log io.Writer) error {
	switch key {
	case "middleware":
		return applyManifests(ctx, cs, ns, middlewareManifests(ns))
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

// reorderSteps 把内置步骤归位：前置动作放到最前、后置动作放到最后，业务步骤保持相对顺序。
// 只重排模板里「已经存在」的内置动作，用户删掉的不会被重新加回来。
func reorderSteps(steps []model.TemplateStep) []model.TemplateStep {
	present := map[string]bool{}
	for _, s := range steps {
		if s.Type == "builtin" && s.Builtin != "" {
			present[s.Builtin] = true
		}
	}
	if len(present) == 0 {
		return steps
	}
	out := make([]model.TemplateStep, 0, len(steps)+len(builtinPreKeys)+len(builtinPostKeys))
	for _, k := range builtinPreKeys {
		if present[k] {
			out = append(out, builtinStep(k))
		}
	}
	for _, s := range steps {
		if s.Type == "builtin" {
			continue
		}
		out = append(out, s)
	}
	for _, k := range builtinPostKeys {
		if present[k] {
			out = append(out, builtinStep(k))
		}
	}
	return out
}

// isolatedTemplateName 只有「PESS 隔离环境」需要内置的前置/后置动作；
// 其它模板（PESS 独立 / 原版独立 / TBOS 独立）保持纯 Helm 步骤。
const isolatedTemplateName = "PESS 隔离环境"

// ensureBuiltinSteps 维护内置步骤：
//   - 「PESS 隔离环境」：补齐 + 归位（前置放最前、后置放最后）；
//   - 其它模板：移除内置步骤（它们不走隔离环境那套中间件/建库流程）。
//
// 幂等：结果与库里一致时不写。
func ensureBuiltinSteps() {
	var list []model.EnvironmentTemplate
	if err := model.DB.Find(&list).Error; err != nil {
		return
	}
	for _, t := range list {
		var steps []model.TemplateStep
		if err := json.Unmarshal([]byte(t.Steps), &steps); err != nil {
			continue
		}
		var next []model.TemplateStep
		if t.Name == isolatedTemplateName {
			hasBuiltin := false
			for _, s := range steps {
				if s.Type == "builtin" {
					hasBuiltin = true
					break
				}
			}
			if !hasBuiltin {
				next = append(append(builtinPreSteps(), steps...), builtinPostSteps()...)
			} else {
				next = reorderSteps(steps)
			}
		} else {
			// 非隔离环境模板：剔除内置步骤
			next = make([]model.TemplateStep, 0, len(steps))
			removed := false
			for _, s := range steps {
				if s.Type == "builtin" {
					removed = true
					continue
				}
				next = append(next, s)
			}
			if !removed {
				continue
			}
		}
		b, err := json.Marshal(next)
		if err != nil {
			continue
		}
		if string(b) == t.Steps {
			continue
		}
		model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", t.ID).Update("steps", string(b))
	}
}
