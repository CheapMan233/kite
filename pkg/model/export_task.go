package model

import "time"

// ExportTask 离线交付包导出任务：异步把模板依赖的镜像与 chart 落到包目录。
type ExportTask struct {
	ID           uint      `json:"id" gorm:"primarykey"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	TemplateID   uint      `json:"templateId" gorm:"index"`
	TemplateName string    `json:"templateName" gorm:"type:varchar(255)"`
	Cluster      string    `json:"cluster" gorm:"type:varchar(100)"`
	Status       string    `json:"status" gorm:"type:varchar(20);index"` // running / success / failed
	Dir          string    `json:"dir" gorm:"type:varchar(512)"`
	Log          string    `json:"log" gorm:"type:longtext"`
	// Deleted 表示产物已被手动删除（目录与 tar.gz 已清理，下载/删除按钮置灰）。
	Deleted bool `json:"deleted" gorm:"not null;default:false"`
	// Available 是运行时计算（不落库）：产物目录或 tar.gz 是否还在，页面据此置灰下载按钮。
	Available bool `json:"available" gorm:"-"`
}
