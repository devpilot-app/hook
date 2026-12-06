//go:build darwin

package service

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const label = "com.twotwoba.devpilot-hook"

// launchctl 调用与等待节奏的注入缝:单测替换成桩以验证调用序列,
// 真实路径走 realLaunchctl。等待参数置零后单测即时跑完。
var (
	runLaunchctl = realLaunchctl
	// launchctlPoll 是轮询 launchctl print 的间隔。
	launchctlPoll = 50 * time.Millisecond
	// launchctlSleep 是等待实现,单测换成计数桩避免真实睡眠。
	launchctlSleep = func(d time.Duration) { time.Sleep(d) }
	// bootstrapRetryGap 是 bootstrap 相邻两次尝试的间隔。
	bootstrapRetryGap = 200 * time.Millisecond
	// bootoutSettleTimeout 是等待 bootout 落账的上限。
	bootoutSettleTimeout = 5 * time.Second
	// loadedVerifyTimeout 是确认 job 已加载的上限。
	loadedVerifyTimeout = 3 * time.Second
)

func realLaunchctl(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	return string(out), err
}

// Path 返回 LaunchAgent plist 路径。
func Path() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

// jobLoaded 通过 `launchctl print` 是否成功判定 job 是否已加载。
// 注意:对已加载的 job 调 bootstrap 也会报 5: Input/output error,
// 所以「已加载」只能用 print 判,不能拿 bootstrap 的报错反推。
func jobLoaded() bool {
	_, err := runLaunchctl("print", "gui/"+strconv.Itoa(currentUID())+"/"+label)
	return err == nil
}

// waitBootoutApplied 等待 launchd 确认 job 已被移除。bootout 是异步的:
// 命令返回时旧实例常还在卸载中,立刻 bootstrap 会间歇性撞
// 5: Input/output error 并把 job 留在未加载态。每 50ms 探一次,
// 最多等 bootoutSettleTimeout(5s);超时返回 false(此时旧实例多半
// 仍在,不冒险继续)。
func waitBootoutApplied() bool {
	deadline := time.Now().Add(bootoutSettleTimeout)
	for {
		if !jobLoaded() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		launchctlSleep(launchctlPoll)
	}
}

// bootstrapMaxAttempts 是 bootstrap 的最大尝试次数。EIO 可能是暂态
// (同一命令时败时成),重试直到 launchd 接管或次数用尽。
const bootstrapMaxAttempts = 15

// bootstrapWithRetry 加载 job,带重试。某次 bootstrap 失败后若
// print 显示已加载,说明 launchd 其实完成了接管,视为成功——
// 对已加载 job 的 bootstrap 恒报 5: Input/output error,该消息
// 本身不能作为失败依据。
func bootstrapWithRetry(domain, path string) error {
	var lastErr error
	for i := 0; i < bootstrapMaxAttempts; i++ {
		out, err := runLaunchctl("bootstrap", domain, path)
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("launchctl bootstrap failed: %w: %s", err, strings.TrimSpace(out))
		if jobLoaded() {
			return nil
		}
		launchctlSleep(bootstrapRetryGap)
	}
	return lastErr
}

// waitLoaded 确认 job 真正被 launchd 接管。bootstrap 返回 0 不代表
// 状态已可见,轮询最多 loadedVerifyTimeout(3s)给 launchd 落账时间。
func waitLoaded() bool {
	deadline := time.Now().Add(loadedVerifyTimeout)
	for {
		if jobLoaded() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		launchctlSleep(launchctlPoll)
	}
}

// writePlistAtomic 原子写入 plist:同目录临时文件 + rename,避免
// truncate 在位改写让读到半截文件;权限恒 0600。失败时清理临时文件。
func writePlistAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), label+".plist-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	// rename 成功后这里只是清理一个已不存在的路径,无害。
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// Install 写入 LaunchAgent 并加载。
//
// 若 job 原本已加载(服务在跑),本函数必须保证要么把它完整重新拉起、
// 要么返回 *RegisterError{WasLoaded: true} 让调用方显著报错——
// 绝不能把在跑的服务杀掉后静默离开(2026-12-06 实测旧序列 3 次
// install 有 2 次把守护进程留在死亡态)。
func Install(exe, dir string) error {
	plist, err := renderPlist(exe, dir, currentUID())
	if err != nil {
		return err
	}
	path := Path()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	// 任何破坏性动作之前先记录 job 是否在跑:失败时据此区分
	// 「打断了在跑的服务」(必须显著报错)与「全新机器装不上」(尽力而为)。
	wasLoaded := jobLoaded()

	if err := writePlistAtomic(path, plist); err != nil {
		return fmt.Errorf("failed to write LaunchAgent plist: %w", err)
	}

	domain := "gui/" + strconv.Itoa(currentUID())
	if wasLoaded {
		// 重复安装时先卸载旧实例;bootout 失败说明尚未加载,可忽略。
		// 但必须等 launchd 确认移除后再 bootstrap,否则间歇性撞 EIO。
		_, _ = runLaunchctl("bootout", domain+"/"+label)
		if !waitBootoutApplied() {
			// 卸载 5s 未落账:旧实例大概率仍在跑,不冒险动它,
			// 交给用户显式重试。
			return &RegisterError{
				Err:       fmt.Errorf("launchctl bootout did not settle within 5s: %s", domain+"/"+label),
				WasLoaded: true,
			}
		}
	}
	if err := bootstrapWithRetry(domain, path); err != nil {
		return &RegisterError{Err: err, WasLoaded: wasLoaded}
	}
	if !waitLoaded() {
		return &RegisterError{
			Err:       fmt.Errorf("launchctl accepted bootstrap but %s is not loaded", label),
			WasLoaded: wasLoaded,
		}
	}
	return nil
}

// Uninstall 卸载并删除 plist。
func Uninstall() error {
	domain := "gui/" + strconv.Itoa(currentUID())
	_, _ = runLaunchctl("bootout", domain+"/"+label)
	err := os.Remove(Path())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Status 返回 launchctl 的状态输出。
func Status() (string, error) {
	domain := "gui/" + strconv.Itoa(currentUID())
	out, err := runLaunchctl("print", domain+"/"+label)
	if err != nil {
		return "not loaded (run service install)", nil
	}
	lines := strings.Split(out, "\n")
	if len(lines) > 12 {
		lines = lines[:12]
	}
	return strings.Join(lines, "\n"), nil
}

// LingerHint 是 Linux 专属概念（logind linger），macOS 无此问题，
// 恒返回空串；launchd 的 KeepAlive 已覆盖会话结束后的存活。
func LingerHint() string { return "" }

func currentUID() int { return os.Getuid() }

// renderPlist 生成 LaunchAgent 内容。
func renderPlist(exe, dir string, uid int) ([]byte, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(home, "Library", "Logs", "devpilot-hook.log")
	args := make([]string, 0, 5)
	args = append(args, exe)
	args = append(args, serviceArgs(dir)...)

	var argXML strings.Builder
	for _, a := range args {
		argXML.WriteString("<string>")
		if err := xml.EscapeText(&argXML, []byte(a)); err != nil {
			return nil, err
		}
		argXML.WriteString("</string>\n            ")
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
            %s</array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <dict>
        <key>SuccessfulExit</key>
        <false/>
    </dict>
    <key>ProcessType</key>
    <string>Background</string>
    <key>StandardOutPath</key>
    <string>%s</string>
    <key>StandardErrorPath</key>
    <string>%s</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>HOME</key>
        <string>%s</string>
    </dict>
</dict>
</plist>
`, label, argXML.String(), logPath, logPath, home)
	_ = uid
	return buf.Bytes(), nil
}
