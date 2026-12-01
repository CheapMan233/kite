package model

import "time"

// EnvironmentTemplate 是一个可复用的环境下发模板（工作流）：
// 有序步骤列表，每一步可以是 helm 部署 / shell 脚本 / SQL 脚本。
type EnvironmentTemplate struct {
	ID          uint      `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"uniqueIndex;size:128" json:"name"`
	Description string    `json:"description"`
	// Steps 以 JSON 数组存储，元素结构见 TemplateStep。
	Steps     string    `gorm:"type:text" json:"-"`
	// Locked=true 时禁止修改/删除该模板（防止误操作），仍可下发、复制
	Locked    bool      `gorm:"not null;default:false" json:"locked"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// TemplateStep 是模板中的一步。
type TemplateStep struct {
	// Type: helm | script | sql | builtin
	Type string `json:"type"`
	// Builtin 是内置动作的 key（Type=builtin 时使用），由服务端执行，内容见「脚本管理」
	Builtin string `json:"builtin"`
	Name    string `json:"name"`
	// helm 字段
	Project   string `json:"project"`
	Chart     string `json:"chart"`
	Version   string `json:"version"`
	Namespace string `json:"namespace"`
	// script / sql 字段
	Script string `json:"script"`
	// Params 是 script/sql 步骤的占位符取值：内容里的 {{key}} 会被替换成对应值
	Params map[string]string `json:"params,omitempty"`
}

// DeployTask 是一次模板下发工单：记录目标集群、命名空间、状态、日志。
type DeployTask struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	TemplateID   uint      `json:"templateId"`
	TemplateName string    `json:"templateName"`
	Cluster      string    `json:"cluster"`
	Namespace    string    `json:"namespace"`
	Status       string    `json:"status"` // running | success | failed
	Log          string    `gorm:"type:text" json:"log"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}
