package model

import "time"

// EnvScript 是「服务部署 / 脚本管理」里的一条脚本或 SQL。
// 两个来源：
//   - Builtin=true：服务端下发时内置执行的前置/后置动作，只读展示，让用户看得见做了什么；
//   - Builtin=false：用户自建的脚本，可被模板的「脚本 / SQL」步骤直接引用。
type EnvScript struct {
	ID   uint   `gorm:"primaryKey" json:"id"`
	Name string `gorm:"uniqueIndex;size:128" json:"name"`
	// Kind: script（shell）| sql
	Kind string `gorm:"size:16;index" json:"kind"`
	// Phase: pre（下发前）| post（下发后）
	Phase       string `gorm:"size:16;index" json:"phase"`
	Description string `json:"description"`
	Content     string `gorm:"type:longtext" json:"content"`
	// Params 声明脚本参数：JSON 数组 [{"key","label","default","required"}]。
	// 内容里用 {{key}} 占位，下发时由模板步骤填值替换。
	Params string `gorm:"type:text" json:"-"`
	// Builtin=true 只读：由服务端内置执行，不可编辑/删除
	Builtin   bool      `gorm:"index" json:"builtin"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}
