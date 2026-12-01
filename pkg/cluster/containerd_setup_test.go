package cluster

import (
	"strings"
	"testing"
)

// 节点本地仓库的前提：containerd 开 config_path + 系统能解析 registry.cnit.local。
func TestRenderContainerdSetupScript(t *testing.T) {
	s := renderContainerdSetupScript("192.168.173.86")

	if !strings.Contains(s, `config_path = "/etc/containerd/certs.d"`) {
		t.Error("缺少 config_path，certs.d 下的 hosts.toml 不会生效")
	}
	if !strings.Contains(s, "/etc/containerd/certs.d/registry.cnit.local:5000/hosts.toml") {
		t.Error("缺少节点本地仓库的 hosts.toml")
	}
	if !strings.Contains(s, `server = "http://registry.cnit.local:5000"`) {
		t.Error("hosts.toml 未指向 http 的本地仓库")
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
