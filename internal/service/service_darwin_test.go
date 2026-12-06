//go:build darwin

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// errFakeEIO 模拟 launchctl bootstrap 的暂态失败——真机上的原始报错形如
// "Bootstrap failed: 5: Input/output error"。
var errFakeEIO = errors.New("exit status 5: Bootstrap failed: 5: Input/output error")

// errFakeNotFound 模拟 print 对未加载 job 的失败应答。
var errFakeNotFound = errors.New("Could not find service in gui domain")

// scriptedLauncher 假 launchctl:记录调用序列并按脚本应答。
// 未脚本化的动词直接 panic——桩漏装或 launchctl 用法漂移时必须响亮
// 失败,绝不能悄悄打到真实 launchctl。
type scriptedLauncher struct {
	calls []string // 依次记录的动词序列(print/bootout/bootstrap)

	printN     int
	bootstrapN int

	printScripted     func(n int) bool            // 第 n 次 print(1 起):true=已加载
	bootstrapScripted func(n int) (string, error) // 第 n 次 bootstrap 的结果
}

func newScriptedLauncher() *scriptedLauncher {
	l := &scriptedLauncher{}
	l.printScripted = func(int) bool { return true }
	l.bootstrapScripted = func(int) (string, error) { return "", nil }
	return l
}

func (l *scriptedLauncher) run(args ...string) (string, error) {
	verb := args[0]
	switch verb {
	case "print":
		l.printN++
		l.calls = append(l.calls, verb)
		if l.printScripted(l.printN) {
			return "pid = 4242\nstate = running", nil
		}
		return "Could not find service \"com.twotwoba.devpilot-hook\" in gui domain", errFakeNotFound
	case "bootout":
		l.calls = append(l.calls, verb)
		return "", nil
	case "bootstrap":
		l.bootstrapN++
		l.calls = append(l.calls, verb)
		return l.bootstrapScripted(l.bootstrapN)
	default:
		panic("scriptedLauncher: 未脚本化的 launchctl 动词: " + verb)
	}
}

// stubLaunchctl 安装假 launchctl 并把等待节奏换成即时桩,测试结束时恢复。
// 所有会触发 launchctl 的测试都必须先调它:桩的 run 对未脚本化动词
// panic,漏装桩会立刻响亮失败,而不是打到真实 launchctl。
func stubLaunchctl(t *testing.T, l *scriptedLauncher) *scriptedLauncher {
	t.Helper()
	origRun, origSleep := runLaunchctl, launchctlSleep
	origPoll, origGap := launchctlPoll, bootstrapRetryGap
	origSettle, origVerify := bootoutSettleTimeout, loadedVerifyTimeout
	runLaunchctl = l.run
	launchctlSleep = func(time.Duration) {}
	launchctlPoll, bootstrapRetryGap = 0, 0
	// 等待超时压到 100ms 兜底:脚本场景的循环都在微秒级内因 print
	// 失败提前退出,压低只为防意外场景拖慢(热旋)测试。
	bootoutSettleTimeout, loadedVerifyTimeout = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		runLaunchctl, launchctlSleep = origRun, origSleep
		launchctlPoll, bootstrapRetryGap = origPoll, origGap
		bootoutSettleTimeout, loadedVerifyTimeout = origSettle, origVerify
	})
	return l
}

func countVerb(calls []string, verb string) int {
	n := 0
	for _, c := range calls {
		if c == verb {
			n++
		}
	}
	return n
}

func indexOfVerb(calls []string, verb string) int {
	for i, c := range calls {
		if c == verb {
			return i
		}
	}
	return -1
}

func TestRenderPlist(t *testing.T) {
	data, err := renderPlist("/opt/homebrew/bin/devpilot-hook", "", osGetuid())
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{
		"<string>com.twotwoba.devpilot-hook</string>",
		"<string>/opt/homebrew/bin/devpilot-hook</string>",
		"<string>serve</string>",
		"<string>--foreground</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("plist 缺少 %q:\n%s", want, s)
		}
	}
}

func TestRenderPlistEscapesPath(t *testing.T) {
	data, err := renderPlist("/tmp/a&b/devpilot-hook", "", osGetuid())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "a&amp;b") {
		t.Fatalf("路径未转义:\n%s", data)
	}
}

// TestInstallWaitsForBootoutToSettle bootout 是异步的:必须持续轮询到
// launchd 确认移除后才允许 bootstrap。顺序应为 bootout → print×≥4
// (3 次仍在卸载 + 1 次确认移除)→ bootstrap,且 bootstrap 只打一次。
func TestInstallWaitsForBootoutToSettle(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	// print 脚本:第 1 次=wasLoaded(已加载),第 2~4 次=bootout 后仍在
	// 卸载,第 5 次=确认移除,第 6 次起=bootstrap 后 waitLoaded 见已加载。
	l.printScripted = func(n int) bool { return n != 5 }
	if err := Install("/opt/homebrew/bin/devpilot-hook", ""); err != nil {
		t.Fatalf("Install = %v", err)
	}
	if l.calls[0] != "print" || l.calls[1] != "bootout" {
		t.Fatalf("开头应为 print→bootout, 实际 %v", l.calls)
	}
	bi := indexOfVerb(l.calls, "bootstrap")
	if bi < 0 {
		t.Fatalf("缺少 bootstrap: %v", l.calls)
	}
	printsBetween := 0
	for _, c := range l.calls[2:bi] {
		if c != "print" {
			t.Fatalf("bootout 与 bootstrap 之间不应有其他调用: %v", l.calls)
		}
		printsBetween++
	}
	if printsBetween < 4 {
		t.Fatalf("bootstrap 前应至少轮询 4 次 print, 实际 %d 次: %v", printsBetween, l.calls)
	}
	if got := countVerb(l.calls, "bootstrap"); got != 1 {
		t.Fatalf("bootstrap 应只调用 1 次, 实际 %d 次: %v", got, l.calls)
	}
}

// TestInstallBootstrapRetriesThenSucceeds bootstrap 前两次失败、第三次
// 成功:必须重试并最终返回 nil。
func TestInstallBootstrapRetriesThenSucceeds(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	l.bootstrapScripted = func(n int) (string, error) {
		if n <= 2 {
			return "Bootstrap failed: 5: Input/output error", errFakeEIO
		}
		return "", nil
	}
	printN := 0
	l.printScripted = func(int) bool {
		printN++
		if printN == 1 {
			return true // wasLoaded 检测:服务在跑
		}
		return l.bootstrapN >= 3 // 第 3 次 bootstrap 成功后 print 才报已加载
	}
	if err := Install("/opt/homebrew/bin/devpilot-hook", ""); err != nil {
		t.Fatalf("重试后应成功, Install = %v", err)
	}
	if got := countVerb(l.calls, "bootstrap"); got != 3 {
		t.Fatalf("bootstrap 应调用 3 次, 实际 %d 次: %v", got, l.calls)
	}
}

// TestInstallBootstrapExhaustedOnLoadedJob 服务原本在跑、bootstrap 15 次
// 全部失败:必须返回 *RegisterError{WasLoaded:true},且恰好 15 次后
// 收手(不得无限循环),错误链应保留根因。
func TestInstallBootstrapExhaustedOnLoadedJob(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	l.bootstrapScripted = func(int) (string, error) {
		return "Bootstrap failed: 5: Input/output error", errFakeEIO
	}
	printN := 0
	l.printScripted = func(int) bool {
		printN++
		return printN == 1 // 仅 wasLoaded 报已加载,此后恒未加载
	}
	err := Install("/opt/homebrew/bin/devpilot-hook", "")
	var regErr *RegisterError
	if !errors.As(err, &regErr) {
		t.Fatalf("应返回 *RegisterError, 实际 %v", err)
	}
	if !regErr.WasLoaded {
		t.Fatal("WasLoaded 应为 true(注册前服务在跑)")
	}
	if !errors.Is(err, errFakeEIO) {
		t.Fatalf("错误链应保留根因: %v", err)
	}
	if got := countVerb(l.calls, "bootstrap"); got != bootstrapMaxAttempts {
		t.Fatalf("bootstrap 应恰好尝试 %d 次, 实际 %d 次", bootstrapMaxAttempts, got)
	}
}

// TestInstallFreshJobNoBootout 服务未加载(全新机器 / 容器)时:无需
// bootout 与等待循环,bootstrap 一次即成功。
func TestInstallFreshJobNoBootout(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	l.printScripted = func(n int) bool { return n >= 2 } // 首次 print:未加载
	if err := Install("/opt/homebrew/bin/devpilot-hook", ""); err != nil {
		t.Fatalf("Install = %v", err)
	}
	if countVerb(l.calls, "bootout") != 0 {
		t.Fatalf("未加载时不应 bootout: %v", l.calls)
	}
	if got := countVerb(l.calls, "bootstrap"); got != 1 {
		t.Fatalf("bootstrap 应恰好 1 次, 实际 %d 次: %v", got, l.calls)
	}
}

// TestInstallWritesPlistAtomically Install 后 plist 落盘、权限 0600、
// Label 正确,且目录里不留临时文件(原子写:临时文件 + rename)。
func TestInstallWritesPlistAtomically(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	l.printScripted = func(n int) bool { return n >= 2 } // 未加载 → 走全新安装路径
	if err := Install("/opt/homebrew/bin/devpilot-hook", ""); err != nil {
		t.Fatalf("Install = %v", err)
	}
	path := Path()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("plist 未落盘: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("plist 权限 = %v, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "<string>com.twotwoba.devpilot-hook</string>") {
		t.Fatalf("Label 缺失:\n%s", data)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("目录应只剩 plist 本身, 实际 %d 个条目", len(entries))
	}
}

// TestInstallBootoutTimeoutDoesNotBootstrap bootout 始终不落账(旧实例
// 仍在,极端病态):必须返回 *RegisterError{WasLoaded:true} 且不冒险
// bootstrap——绝不在旧实例还活着时叠加加载动作。
func TestInstallBootoutTimeoutDoesNotBootstrap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := stubLaunchctl(t, newScriptedLauncher())
	// print 恒成功 = job 永远"已加载":等待循环只能靠超时退出。
	err := Install("/opt/homebrew/bin/devpilot-hook", "")
	var regErr *RegisterError
	if !errors.As(err, &regErr) {
		t.Fatalf("应返回 *RegisterError, 实际 %v", err)
	}
	if !regErr.WasLoaded {
		t.Fatal("WasLoaded 应为 true")
	}
	if countVerb(l.calls, "bootstrap") != 0 {
		t.Fatalf("卸载未落账时不得 bootstrap: %v", l.calls)
	}
}

func osGetuid() int { return currentUID() }
