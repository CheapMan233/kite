package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/zxh326/kite/pkg/cluster"
	"github.com/zxh326/kite/pkg/model"
)

// builtinTemplateSteps 是一次下发真正会执行的前置/后置动作，按顺序作为模板步骤呈现。
// 每个动作的具体内容在「脚本管理」里可见（builtin 只读条目）。
func builtinTemplateSteps() []model.TemplateStep {
	return []model.TemplateStep{
		{Type: "builtin", Builtin: "middleware", Name: "下发中间件（MySQL/ES/Kafka/Redis/TDengine）"},
		{Type: "builtin", Builtin: "mysql-root-password", Name: "重置 MySQL root 密码"},
		{Type: "builtin", Builtin: "init-databases", Name: "建业务库与 yjtbos 用户"},
		{Type: "builtin", Builtin: "tbos-ddl", Name: "TBOS 库表初始化"},
		{Type: "builtin", Builtin: "default-license", Name: "写入默认 license"},
		{Type: "builtin", Builtin: "rbac", Name: "下发 RBAC"},
		{Type: "builtin", Builtin: "host-aliases", Name: "注入中间件 hostAliases"},
		{Type: "builtin", Builtin: "kafka-topics", Name: "Kafka topic 预建"},
		{Type: "builtin", Builtin: "expose-ports", Name: "暴露 web-client / web 端口"},
		{Type: "builtin", Builtin: "restart-deployments", Name: "重启业务 Deployment"},
		{Type: "builtin", Builtin: "sync-menus", Name: "同步菜单到 auth"},
	}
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

// ensureBuiltinSteps 给还没有内置步骤的模板补上，使「模板里看得见实际会跑什么」。
// 幂等：只要模板里已有任一 builtin 步骤就跳过。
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
		hasBuiltin := false
		for _, s := range steps {
			if s.Type == "builtin" {
				hasBuiltin = true
				break
			}
		}
		if hasBuiltin {
			continue
		}
		steps = append(steps, builtinTemplateSteps()...)
		b, err := json.Marshal(steps)
		if err != nil {
			continue
		}
		model.DB.Model(&model.EnvironmentTemplate{}).Where("id = ?", t.ID).Update("steps", string(b))
	}
}
