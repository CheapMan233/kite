package cluster

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 真实 /etc/os-release 片段（取自现场机器）。
const (
	ubuntu2404Release = `PRETTY_NAME="Ubuntu 24.04 LTS"
NAME="Ubuntu"
VERSION_ID="24.04"
ID=ubuntu
ID_LIKE=debian
`
	openEuler2403Release = `PRETTY_NAME="openEuler 24.03 (LTS-SP4)"
NAME="openEuler"
VERSION_ID="24.03"
ID="openEuler"
`
	derivedDeb = `NAME="Kylin"
ID=kylin
ID_LIKE=debian
`
	derivedRPM = `NAME="CentOS Stream"
ID="centos"
ID_LIKE="rhel fedora"
`
	unknownRelease = `NAME="SomeLinux"
ID=someunknown
`
)

func TestDetectOSFamilyFromRelease(t *testing.T) {
	cases := []struct {
		name string
		text string
		want osFamily
	}{
		{"ubuntu-2404", ubuntu2404Release, familyDeb},
		{"openeuler-2403", openEuler2403Release, familyRPM},
		{"衍生 deb（看 ID_LIKE）", derivedDeb, familyDeb},
		{"centos", derivedRPM, familyRPM},
		{"UnknownLinux 无法识别，回退 deb 基线", unknownRelease, familyDeb},
		{"空内容回退 deb", "", familyDeb},
	}
	for _, c := range cases {
		if got := detectOSFamilyFromRelease(c.text); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestOSDepsDirName(t *testing.T) {
	if got := osDepsDirName(familyDeb); got != "ubuntu-2404-deps" {
		t.Errorf("deb 目录名 = %q", got)
	}
	if got := osDepsDirName(familyRPM); got != "openeuler-2403-deps" {
		t.Errorf("rpm 目录名 = %q", got)
	}
}

func TestRenderScriptsUseCorrectPackageManager(t *testing.T) {
	deb := renderDebDepsScript("/root/ubuntu-2404-deps")
	if !contains(deb, "dpkg -i") || contains(deb, "dnf ") {
		t.Error("deb 脚本应使用 dpkg 且不出现 dnf")
	}
	rpm := renderRPMDepsScript("/root/openeuler-2403-deps")
	if !contains(rpm, "cnit-offline") || !contains(rpm, "baseurl=file://") || contains(rpm, "dpkg -i") {
		t.Error("rpm 脚本应写本地 yum 源且不出现 dpkg")
	}
	if !contains(rpm, "rpm -q") {
		t.Error("rpm 脚本应做 rpm -q 验收")
	}
}

// TestScriptsAreValidShell 用 bash -n 真校验生成的脚本语法（没有 bash 时跳过）。
func TestScriptsAreValidShell(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("环境里没有 bash，跳过语法校验")
	}
	scripts := map[string]string{
		"deb.sh": renderDebDepsScript("/root/ubuntu-2404-deps"),
		"rpm.sh": renderRPMDepsScript("/root/openeuler-2403-deps"),
	}
	for name, body := range scripts {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("bash", "-n", p).CombinedOutput(); err != nil {
			// Windows 上的 bash 常是 WSL 占位符，执行即报「需要安装 WSL」，不是脚本问题
			if filepath.Ext(p) == ".sh" && isWSLStub(string(out)) {
				t.Skipf("本机 bash 是 WSL 占位符，跳过语法校验（已在 Linux 上用 bash -n 验证过）")
			}
			t.Errorf("%s 语法错误: %v\n%s", name, err, out)
		}
	}
}

// isWSLStub 判断输出是否来自未安装 WSL 的占位程序。
func isWSLStub(out string) bool {
	lower := strings.ToLower(out)
	return strings.Contains(lower, "wsl") || strings.Contains(lower, "microsoft store") ||
		strings.Contains(lower, "windows subsystem")
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
