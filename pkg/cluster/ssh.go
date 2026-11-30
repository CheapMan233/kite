package cluster

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/model"
	"golang.org/x/crypto/ssh"
	"k8s.io/client-go/tools/clientcmd"
)

// AddClusterViaSSH 通过 SSH 到节点自动读取 kubeconfig 并纳管集群。
// 免去用户手动登录节点取 kubeconfig、再改 server 地址的步骤。
func (cm *ClusterManager) AddClusterViaSSH(c *gin.Context) {
	var req struct {
		Name     string `json:"name" binding:"required"`
		Host     string `json:"host" binding:"required"`
		Username string `json:"username" binding:"required"`
		Password string `json:"password" binding:"required"`
		Port     int    `json:"port"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if req.Port == 0 {
		req.Port = 22
	}

	if _, err := model.GetClusterByName(req.Name); err == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "cluster already exists"})
		return
	}

	kubeconfig, err := fetchKubeconfigViaSSH(req.Host, req.Port, req.Username, req.Password)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	kubeconfig, err = rewriteKubeconfigServer(kubeconfig, req.Host)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	cluster := &model.Cluster{
		Name:        req.Name,
		Config:      model.SecretString(kubeconfig),
		Enable:      true,
		SSHHost:     req.Host,
		SSHUser:     req.Username,
		SSHPassword: model.SecretString(req.Password),
	}
	if err := model.AddCluster(cluster); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	TriggerClusterSync()
	c.JSON(http.StatusCreated, gin.H{"id": cluster.ID, "message": "cluster created successfully"})
}

// fetchKubeconfigViaSSH 依次尝试节点上的常见 kubeconfig 路径。
func fetchKubeconfigViaSSH(host string, port int, username, password string) (string, error) {
	cfg := &ssh.ClientConfig{
		User:            username,
		Auth:            []ssh.AuthMethod{ssh.Password(password)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	client, err := ssh.Dial("tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)), cfg)
	if err != nil {
		return "", fmt.Errorf("SSH 连接 %s 失败: %w", host, err)
	}
	defer client.Close()

	for _, p := range []string{"/etc/kubernetes/admin.conf", "~/.kube/config", "/root/.kube/config"} {
		out, err := runSSHCommand(client, "cat "+p)
		if err == nil && strings.Contains(out, "apiVersion") && strings.Contains(out, "clusters:") {
			return out, nil
		}
	}
	return "", fmt.Errorf("未能从 %s 读取 kubeconfig（已尝试 /etc/kubernetes/admin.conf、~/.kube/config、/root/.kube/config）", host)
}

func runSSHCommand(client *ssh.Client, cmd string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	out, err := session.CombinedOutput(cmd)
	return string(out), err
}

// rewriteKubeconfigServer 把 kubeconfig 里所有 cluster 的 server 地址改为 SSH 主机 IP（保留原端口与 scheme）。
func rewriteKubeconfigServer(kubeconfig, host string) (string, error) {
	cfg, err := clientcmd.Load([]byte(kubeconfig))
	if err != nil {
		return "", fmt.Errorf("解析 kubeconfig 失败: %w", err)
	}
	for _, cluster := range cfg.Clusters {
		u, err := url.Parse(cluster.Server)
		if err != nil || u.Hostname() == "" {
			continue
		}
		port := u.Port()
		if port == "" {
			port = "6443"
		}
		u.Host = net.JoinHostPort(host, port)
		cluster.Server = u.String()
	}
	out, err := clientcmd.Write(*cfg)
	if err != nil {
		return "", fmt.Errorf("序列化 kubeconfig 失败: %w", err)
	}
	return string(out), nil
}
