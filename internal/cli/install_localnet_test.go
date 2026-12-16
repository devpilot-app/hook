package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/localnet"
)

// TestInstallLocalNetworkNote darwin 上 install 要在注册服务之前把「会弹
// 本地网络授权、为何要允许」说在屏幕上(spike:弹窗在 daemon 拉起后 1–3 秒
// 内出现,说明必须先出);非 darwin / DisableDirect / 不受管辖时不打印。
func TestInstallLocalNetworkNote(t *testing.T) {
	inHome(t)
	stubService(t, nil, "")

	oldGoos, oldSupported := goos, localnetSupported
	t.Cleanup(func() { goos, localnetSupported = oldGoos, oldSupported })

	t.Run("darwinPrintsBeforeRegistration", func(t *testing.T) {
		goos, localnetSupported = "darwin", func() bool { return true }
		var stdout, stderr bytes.Buffer
		if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, `Local Network permission prompt`) ||
			!strings.Contains(out, `choose "Allow"`) ||
			!strings.Contains(out, "Direct Link") {
			t.Fatalf("缺少本地网络说明:\n%s", out)
		}
		if !strings.Contains(out, "Privacy & Security > Local Network") {
			t.Fatalf("缺少错过弹窗的恢复路径:\n%s", out)
		}
		// 说明必须出现在注册确认行之前(弹窗随后就来)
		if strings.Index(out, "Local Network permission prompt") > strings.Index(out, "registered auto-start service") {
			t.Fatalf("说明应在注册行之前:\n%s", out)
		}
	})

	t.Run("linuxSilent", func(t *testing.T) {
		goos, localnetSupported = "linux", func() bool { return false }
		var stdout bytes.Buffer
		if code := runInstall([]string{}, &stdout, io.Discard); code != 0 {
			t.Fatalf("exit = %d", code)
		}
		if strings.Contains(stdout.String(), "Local Network permission prompt") {
			t.Fatalf("linux 不应打印说明:\n%s", stdout.String())
		}
	})

	t.Run("disableDirectSilent", func(t *testing.T) {
		goos, localnetSupported = "darwin", func() bool { return true }
		var stdout, stderr bytes.Buffer
		if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
			t.Fatalf("first install exit = %d, stderr: %s", code, stderr.String())
		}
		paths, err := resolvePaths("")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(paths)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DisableDirect = true
		if err := cfg.Save(paths); err != nil {
			t.Fatal(err)
		}
		var out2 bytes.Buffer
		if code := runInstall([]string{}, &out2, &stderr); code != 0 {
			t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
		}
		if strings.Contains(out2.String(), "Local Network permission prompt") {
			t.Fatalf("disable_direct 不应打印说明:\n%s", out2.String())
		}
	})
}

// TestInstallServiceTracksStableCopy 服务注册应指向状态目录下的稳定真实
// 文件而非安装源(本地网络授权按真实路径记账的根修)。
func TestInstallServiceTracksStableCopy(t *testing.T) {
	inHome(t)
	stubService(t, nil, "")
	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
	}
	paths, _ := resolvePaths("")
	if _, err := os.Stat(paths.DaemonPath()); err != nil {
		t.Fatalf("稳定副本应存在: %v", err)
	}
}

// TestDoctorLocalNetworkLine doctor 按 spike 三态判定表输出;Unknown 省行。
func TestDoctorLocalNetworkLine(t *testing.T) {
	oldOf := localnetStateOf
	t.Cleanup(func() { localnetStateOf = oldOf })

	paths, _ := resolvePaths("")
	daemon := paths.DaemonPath()
	// daemon 稳定副本不存在时省行(老版本 install 形态)
	if _, err := os.Stat(daemon); err == nil {
		t.Skip("开发机已装稳定副本,跳过缺失分支")
	}

	t.Run("allowed", func(t *testing.T) {
		localnetStateOf = func(string) localnet.State { return localnet.StateAllowed }
		r, show := checkLocalNetwork(localnet.StateAllowed)
		if !show || r.Status != "ok" {
			t.Fatalf("allowed 应 ok 且展示: %+v %v", r, show)
		}
	})
	t.Run("denied", func(t *testing.T) {
		r, show := checkLocalNetwork(localnet.StateDenied)
		if !show || r.Status != "warn" || !strings.Contains(r.Detail, "System Settings") {
			t.Fatalf("denied 应 warn 带修法: %+v %v", r, show)
		}
	})
	t.Run("undecided", func(t *testing.T) {
		r, show := checkLocalNetwork(localnet.StateUndecided)
		if !show || r.Status != "warn" || !strings.Contains(r.Detail, "not decided yet") {
			t.Fatalf("undecided 应 warn 说明拦截在生效: %+v %v", r, show)
		}
	})
	t.Run("unknownOmitted", func(t *testing.T) {
		if _, show := checkLocalNetwork(localnet.StateUnknown); show {
			t.Fatal("unknown 不应输出该行")
		}
	})
}

// TestDoctorLocalNetworkDaemonIdentity doctor 诊断的是 daemon 稳定副本的
// 授权状态,不是 doctor 进程自身(本地网络授权按真实路径记账,两者是两条
// 身份;2026-12-16 本机实测:daemon 已允许而 doctor 自身未决定)。
func TestDoctorLocalNetworkDaemonIdentity(t *testing.T) {
	oldOf := localnetStateOf
	t.Cleanup(func() { localnetStateOf = oldOf })

	paths, _ := resolvePaths("")
	daemon := paths.DaemonPath()
	if err := os.MkdirAll(filepath.Dir(daemon), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(daemon) })

	var got string
	localnetStateOf = func(exe string) localnet.State {
		got = exe
		return localnet.StateAllowed
	}
	if _, show := checkDaemonLocalNetwork(paths); !show {
		t.Fatal("daemon 存在时应输出该行")
	}
	if got != daemon {
		t.Fatalf("诊断路径 = %s, want %s", got, daemon)
	}
	// 副本缺失 → 省行
	os.Remove(daemon)
	if _, show := checkDaemonLocalNetwork(paths); show {
		t.Fatal("daemon 缺失时应省行")
	}
}
