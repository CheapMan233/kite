package model

import "time"

// ProvisionTask 记录一次「下发 K8s 集群底座」任务。
// 之前任务状态只在内存里：页面一关就找不到、kite 重启就丢，这里落到库里便于列表查看。
type ProvisionTask struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	Name      string `gorm:"size:128" json:"name"`
	Nodes     string `gorm:"type:text" json:"nodes"` // JSON: [{address,user,password}]
	Status    string `gorm:"size:32" json:"status"`  // running / success / failed / interrupted
	Dir       string `gorm:"size:512" json:"dir"`    // /data/clusterone/provision-<ts>
	PackageDir string `gorm:"size:512" json:"packageDir"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}
