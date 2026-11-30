package model

import "time"

// RegistrySnapshot 缓存最近一次成功拉取的镜像仓数据（Harbor 抖动时兜底）。
type RegistrySnapshot struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	Key       string    `gorm:"uniqueIndex;size:64" json:"key"`
	Data      string    `gorm:"type:text" json:"-"`
	UpdatedAt time.Time `json:"updatedAt"`
}
