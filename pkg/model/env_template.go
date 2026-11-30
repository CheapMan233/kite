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
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// TemplateStep 是模板中的一步。
type TemplateStep struct {
	// Type: helm | script | sql
	Type string `json:"type"`
	Name string `json:"name"`
	// helm 字段
	Project   string `json:"project"`
	Chart     string `json:"chart"`
	Version   string `json:"version"`
	Namespace string `json:"namespace"`
	// script / sql 字段
	Script string `json:"script"`
}
