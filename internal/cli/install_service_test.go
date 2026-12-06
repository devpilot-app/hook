package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/service"
)

// stubService 把 service 注册与 linger 提示换成桩，返回恢复函数。
// 不打桩的话 install 会真的往开发机的 launchd 注册 LaunchAgent。
func stubService(t *testing.T, installErr error, hint string) {
	t.Helper()
	origInstall, origLinger := installService, lingerHint
	installService = func(_, _ string) error { return installErr }
	lingerHint = func() string { return hint }
	t.Cleanup(func() { installService, lingerHint = origInstall, origLinger })
}

// TestInstallAutoRegistersService install 收编 service install：成功时打
// 确认行，原「then: devpilot-hook service install」尾行不再出现——
// App 配对卡片只教三条命令，单独一步会被漏掉（EC2 实锤）。
func TestInstallAutoRegistersService(t *testing.T) {
	inHome(t)
	stubService(t, nil, "")

	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "registered auto-start service") {
		t.Fatalf("缺少注册确认行:\n%s", out)
	}
	if strings.Contains(out, "devpilot-hook service install") {
		t.Fatalf("自动注册成功不应再提示手动命令:\n%s", out)
	}
}

// TestInstallServiceRegistrationNonFatal 注册失败（容器 / CI 没有
// systemd user 会话）不算失败：note 提示挪到 stderr（不与正常输出
// 混在一起被埋掉），退出码仍 0，stdout 不出现该提示。
func TestInstallServiceRegistrationNonFatal(t *testing.T) {
	inHome(t)
	stubService(t, fmt.Errorf("systemctl enable failed: fork/exec: no such file or directory"), "")

	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
		t.Fatalf("注册失败不应影响退出码，exit = %d, stderr: %s", code, stderr.String())
	}
	if out := stdout.String(); strings.Contains(out, "note: auto-start service not registered") {
		t.Fatalf("note 不应再走 stdout:\n%s", out)
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "note: auto-start service not registered") {
		t.Fatalf("缺少失败提示:\n%s", errOut)
	}
	if !strings.Contains(errOut, "devpilot-hook service install") {
		t.Fatalf("失败提示应带手动命令:\n%s", errOut)
	}
}

// TestInstallRegistersServiceKilledDaemon 注册前服务在跑、被 install
// 打断且未恢复（RegisterError.WasLoaded=true）:必须显著报错并以
// 非零退出,绝不能再打印「next: pair」装作一切正常。
func TestInstallRegistersServiceKilledDaemon(t *testing.T) {
	inHome(t)
	stubService(t, &service.RegisterError{
		Err:       fmt.Errorf("launchctl bootstrap failed: exit status 5: Bootstrap failed: 5: Input/output error"),
		WasLoaded: true,
	}, "")

	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 1 {
		t.Fatalf("打断在跑服务且未恢复应退出 1, exit = %d", code)
	}
	errOut := stderr.String()
	if !strings.Contains(errOut, "error:") {
		t.Fatalf("stderr 应以 error: 开头的报错行:\n%s", errOut)
	}
	if !strings.Contains(errOut, "devpilot-hook service install") {
		t.Fatalf("报错应带恢复命令:\n%s", errOut)
	}
	if !strings.Contains(errOut, "Input/output error") {
		t.Fatalf("报错应包含根因:\n%s", errOut)
	}
	if out := stdout.String(); strings.Contains(out, "next: devpilot-hook pair") {
		t.Fatalf("守护进程已死,不应再打印 next: pair:\n%s", out)
	}
}

// TestInstallRegisterSuccessLine 注册成功:确认行走 stdout。
func TestInstallRegisterSuccessLine(t *testing.T) {
	inHome(t)
	stubService(t, nil, "")

	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
	}
	if out := stdout.String(); !strings.Contains(out, "registered auto-start service") {
		t.Fatalf("缺少注册确认行:\n%s", out)
	}
}

// TestInstallSurfacesLingerHint headless Linux 的 linger 提示必须透出：
// 不开 linger，SSH 一断 user manager 就被回收，守护进程随之死亡。
func TestInstallSurfacesLingerHint(t *testing.T) {
	inHome(t)
	stubService(t, nil, "run `sudo loginctl enable-linger $USER` so the daemon survives logout (headless servers)")

	var stdout, stderr bytes.Buffer
	if code := runInstall([]string{}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "loginctl enable-linger") {
		t.Fatalf("缺少 linger 提示:\n%s", stdout.String())
	}
}

// TestDoctorGatewayHintOnUnreachable 网关连不上时，警告里要带修法
// （devpilot-hook service install）——doctor 是用户出问题时的第一站。
func TestDoctorGatewayHintOnUnreachable(t *testing.T) {
	paths, _ := newTestPaths(t, 1) // 端口 1 无监听，必拒连
	cfg, err := config.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	got := checkGateway(cfg, paths)
	if got.Status != "warn" {
		t.Fatalf("status = %q, want warn", got.Status)
	}
	if !strings.Contains(got.Detail, "devpilot-hook service install") {
		t.Fatalf("警告应带修法: %+v", got)
	}
}

// TestDoctorLingerRow 网关活着但 linger 未开（headless 常见态）：
// doctor 追加 linger 警告行；已开启则不产生该行。
func TestDoctorLingerRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			_ = json.NewEncoder(w).Encode(map[string]any{"queue_depth": 0, "pending_approvals": 0})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name      string
		hint      string
		wantRow   bool
		wantWarns string
	}{
		{"linger 未开", "run `sudo loginctl enable-linger $USER` so the daemon survives logout (headless servers)", true, "warn"},
		{"linger 已开", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inHome(t) // hooks 检查读 $HOME，不能碰真机配置
			paths, _ := newTestPaths(t, portOf(t, srv.URL))
			stubService(t, nil, tc.hint)

			var stdout, stderr bytes.Buffer
			if code := runDoctor([]string{"--dir", paths.Dir, "--json"}, &stdout, &stderr); code != 0 {
				t.Fatalf("exit = %d, stderr: %s", code, stderr.String())
			}
			var report struct {
				Checks []checkResult `json:"checks"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatalf("解析 JSON 失败: %v\n%s", err, stdout.String())
			}
			var linger *checkResult
			for i, c := range report.Checks {
				if c.Name == "linger" {
					linger = &report.Checks[i]
				}
			}
			if tc.wantRow {
				if linger == nil {
					t.Fatalf("缺少 linger 检查行: %s", stdout.String())
				}
				if linger.Status != tc.wantWarns || !strings.Contains(linger.Detail, "enable-linger") {
					t.Fatalf("linger 检查 = %+v", *linger)
				}
			} else if linger != nil {
				t.Fatalf("linger 已开不应产生检查行: %+v", *linger)
			}
		})
	}
}
