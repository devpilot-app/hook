//go:build darwin

package service

// 真机 launchd 集成测试:会反复重启用户的真实守护进程,必须显式 opt-in——
//
//	DEPILOT_HOOK_LIVE_LAUNCHD=1           跑 Test A:新序列连续 Install 12 次
//	DEPILOT_HOOK_LIVE_LAUNCHD_CONTROL=1   跑 Test B:旧序列对照(只测量,不断言)
//
// 只对 Homebrew 安装位 /opt/homebrew/bin/devpilot-hook 生效,保证写入的
// plist 内容与现网逐字节一致(ProgramArguments = serve --foreground)。

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const liveExe = "/opt/homebrew/bin/devpilot-hook"

func liveJob() (domain, job string) {
	domain = "gui/" + strconv.Itoa(os.Getuid())
	return domain, domain + "/" + label
}

// livePrintOutput 执行真实 launchctl print。
func livePrintOutput() (string, error) {
	_, job := liveJob()
	out, err := exec.Command("launchctl", "print", job).CombinedOutput()
	return string(out), err
}

// liveLoaded job 是否已加载。
func liveLoaded() bool {
	_, err := livePrintOutput()
	return err == nil
}

// liveServeRunning 是否存在 devpilot-hook serve 进程。
func liveServeRunning() bool {
	out, err := exec.Command("pgrep", "-fl", "devpilot-hook serve").CombinedOutput()
	return err == nil && strings.Contains(string(out), "devpilot-hook serve")
}

// liveTCPAccepts TCP 127.0.0.1:24543 是否可连。
func liveTCPAccepts() bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:24543", time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// waitLiveHealthy 轮询至三项全齐(8s 上限):launchd 报 running+pid、
// serve 进程在、TCP 可连;超时即 t.Fatalf 并附最后一次观测。
func waitLiveHealthy(t *testing.T, trial int) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last string
	for {
		out, err := livePrintOutput()
		running := err == nil && strings.Contains(out, "state = running") && strings.Contains(out, "pid = ")
		serve := liveServeRunning()
		tcp := liveTCPAccepts()
		if running && serve && tcp {
			return
		}
		last = fmt.Sprintf("launchctl err=%v running=%v serve=%v tcp=%v\n%s", err, running, serve, tcp, out)
		if !time.Now().Before(deadline) {
			t.Fatalf("trial %d: 8s 内服务未恢复健康: %s", trial, last)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestLiveInstallKeepsServiceRunning 对在跑的服务连续 Install 12 次,
// 每次之后服务都必须完整恢复(running + 进程 + 端口)——这是本次
// 修复的核心验收:旧序列 3 连装曾 2 次把守护进程留在死亡态。
func TestLiveInstallKeepsServiceRunning(t *testing.T) {
	if os.Getenv("DEPILOT_HOOK_LIVE_LAUNCHD") != "1" {
		t.Skip("需要 DEPILOT_HOOK_LIVE_LAUNCHD=1 才跑真机 launchd 测试")
	}
	if _, err := os.Stat(liveExe); err != nil {
		t.Fatalf("缺少 %s: %v", liveExe, err)
	}
	for trial := 1; trial <= 12; trial++ {
		if err := Install(liveExe, ""); err != nil {
			t.Fatalf("trial %d: Install = %v", trial, err)
		}
		waitLiveHealthy(t, trial)
		t.Logf("trial %d/12 ok", trial)
	}
}

// TestLiveLegacySequenceControl 旧序列对照(只测量,不断言失败数):
// 复现旧代码全序列——在位 truncate 重写 plist → bootout → 立刻
// bootstrap(不等不重试)——统计多少轮把 job 留在未加载态。每轮结束
// 用 bootstrap 重试循环(≤20 次 × 300ms)恢复,保证下一轮从已加载态
// 开始;收尾必须回到 loaded+running。plist 内容与现网逐字节一致,
// 重写无副作用。
func TestLiveLegacySequenceControl(t *testing.T) {
	if os.Getenv("DEPILOT_HOOK_LIVE_LAUNCHD_CONTROL") != "1" {
		t.Skip("需要 DEPILOT_HOOK_LIVE_LAUNCHD_CONTROL=1 才跑旧序列对照")
	}
	domain, job := liveJob()
	path := Path()
	plist, err := renderPlist(liveExe, "", currentUID())
	if err != nil {
		t.Fatal(err)
	}

	failures := 0
	for trial := 1; trial <= 8; trial++ {
		if err := os.WriteFile(path, plist, 0o600); err != nil {
			t.Fatalf("trial %d: 写 plist = %v", trial, err)
		}
		_ = exec.Command("launchctl", "bootout", job).Run()
		bout, berr := exec.Command("launchctl", "bootstrap", domain, path).CombinedOutput()
		if berr != nil || !liveLoaded() {
			failures++
			t.Logf("trial %d/8: 旧序列后 job 未加载 (bootstrap err=%v out=%s)",
				trial, berr, strings.TrimSpace(string(bout)))
		} else {
			t.Logf("trial %d/8: 旧序列后 job 已加载", trial)
		}
		// 恢复:bootstrap 重试循环,确保下一轮从已加载态开始。
		restored := false
		for i := 0; i < 20 && !restored; i++ {
			if liveLoaded() {
				restored = true
				break
			}
			if _, err := exec.Command("launchctl", "bootstrap", domain, path).CombinedOutput(); err == nil && liveLoaded() {
				restored = true
			}
			time.Sleep(300 * time.Millisecond)
		}
		if !restored {
			t.Fatalf("trial %d: 恢复失败,job 仍未加载", trial)
		}
	}
	t.Logf("旧序列对照:8 轮中 %d 轮结束后 job 未加载", failures)
	// 收尾:必须回到 loaded + running + 端口可连。
	waitLiveHealthy(t, 99)
}
