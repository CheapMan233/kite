package cluster

import (
	"strings"
	"testing"
)

// 节点本地仓库的前提：containerd 配好 registry mirror + tls，系统能解析 registry.cnit.local。
func TestRenderContainerdSetupScript(t *testing.T) {
	s := renderContainerdSetupScript("192.168.173.86")

	// containerd 2.x 把 config_path 写在旧 plugin 段会让 CRI 服务注册失败，绝不能出现
	if strings.Contains(s, "config_path") {
		t.Error("不应写 config_path（containerd 2.x 旧 plugin 段会导致 CRI 不可用）")
	}
	if !strings.Contains(s, `registry.mirrors."registry.cnit.local:5000"`) {
		t.Error("缺少节点本地仓库的 mirror")
	}
	if !strings.Contains(s, `endpoint = ["http://registry.cnit.local:5000"]`) {
		t.Error("本地仓库未走明文 http")
	}
	if !strings.Contains(s, `registry.configs."registry.cnit.local:5000".tls`) {
		t.Error("缺少本地仓库的 tls insecure 配置")
	}
	if !strings.Contains(s, "echo '192.168.173.86 registry.cnit.local' >> /etc/hosts") {
		t.Error("缺少 /etc/hosts 解析，注册表域名在节点上无法解析")
	}
	if strings.Contains(s, "__HOSTS_LINE__") {
		t.Error("占位符未替换")
	}

	// 没有仓库 IP 时不应写 hosts（避免写错地址）
	s2 := renderContainerdSetupScript("")
	if strings.Contains(s2, "registry.cnit.local' >> /etc/hosts") {
		t.Error("registryIP 为空时不应写 /etc/hosts")
	}
	if strings.Contains(s2, "__HOSTS_LINE__") {
		t.Error("占位符未替换")
	}
}
