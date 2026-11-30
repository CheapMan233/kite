package cluster

import (
	"time"

	"github.com/zxh326/kite/pkg/model"
	"k8s.io/klog/v2"
)

// StartPatrol 启动巡检纳管：周期检测带 SSH 凭据的集群，不可达则自动重新取 kubeconfig 并更新。
func (cm *ClusterManager) StartPatrol(interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			cm.patrolOnce()
		}
	}()
}

// patrolOnce 执行一轮巡检：对不可达且带 SSH 凭据的集群重新纳管。
func (cm *ClusterManager) patrolOnce() {
	clusters, err := model.ListClusters()
	if err != nil {
		klog.Warningf("巡检纳管: 列出集群失败: %v", err)
		return
	}
	for _, c := range clusters {
		if !c.Enable || c.SSHHost == "" || string(c.SSHPassword) == "" {
			continue
		}
		// 可达则跳过（buildClientSet 会做 server groups 探测，证书失效会返回错误）。
		if _, err := buildClientSet(c); err == nil {
			continue
		}
		klog.Infof("巡检纳管: 集群 %s 不可达，尝试重新纳管", c.Name)
		kubeconfig, err := fetchKubeconfigViaSSH(c.SSHHost, 22, c.SSHUser, string(c.SSHPassword))
		if err != nil {
			klog.Warningf("巡检纳管: 集群 %s 取 kubeconfig 失败: %v", c.Name, err)
			continue
		}
		kubeconfig, err = rewriteKubeconfigServer(kubeconfig, c.SSHHost)
		if err != nil {
			klog.Warningf("巡检纳管: 集群 %s 重写 server 失败: %v", c.Name, err)
			continue
		}
		if err := model.UpdateCluster(c, map[string]interface{}{"config": model.SecretString(kubeconfig)}); err != nil {
			klog.Warningf("巡检纳管: 集群 %s 更新失败: %v", c.Name, err)
			continue
		}
		klog.Infof("巡检纳管: 集群 %s 已重新纳管", c.Name)
	}
	TriggerClusterSync()
}
