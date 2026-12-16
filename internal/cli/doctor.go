package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/localnet"
)

type checkResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok | warn | fail
	Detail string `json:"detail,omitempty"`
}

// checkDirect 报告 P2P 直连（Stage 3）的静态配置与 sshd 指纹状态。
// 运行时引擎状态走 /v1/status 的 extra.direct（网关在线时才有）。
func checkDirect(cfg *config.Config) checkResult {
	if cfg.DisableDirect {
		return checkResult{"direct", "warn", "disabled (disable_direct=true in config.json)"}
	}
	if cfg.DaemonCredential == "" || cfg.RelayURL == "" {
		return checkResult{"direct", "warn", "needs pairing — the signaling rides the relay channel"}
	}
	fps := agent.ReadSSHFingerprints()
	if len(fps) == 0 {
		return checkResult{"direct", "warn", "no sshd host keys in /etc/ssh — enable Remote Login once so host keys exist"}
	}
	return checkResult{"direct", "ok", fmt.Sprintf("ssh_port=%d fingerprints=%d first=%s…",
		cfg.SSHPort, len(fps), fps[0][:16])}
}

// localnetState / localnetStateOf 供 doctor 与测试替换(localnet 包读真实
// 策略库,单测不碰)。
var (
	localnetState   = localnet.CurrentState
	localnetStateOf = localnet.StateOf
)

// checkLocalNetwork 把 localnet 状态翻译成 doctor 行。Unknown 由调用方省行
// ——不确定的状态不输出,避免「一切正常」的误导。
func checkLocalNetwork(st localnet.State) (checkResult, bool) {
	switch st {
	case localnet.StateAllowed:
		return checkResult{"localnet", "ok", "allowed"}, true
	case localnet.StateDenied:
		return checkResult{"localnet", "warn",
			"denied — enable devpilot-hook in System Settings > Privacy & Security > Local Network (Direct Link on the same Wi-Fi needs it)"}, true
	case localnet.StateUndecided:
		return checkResult{"localnet", "warn",
			"not decided yet — macOS asks the first time the daemon needs the local network; LAN punching stays blocked until allowed"}, true
	}
	return checkResult{}, false
}

// checkDaemonLocalNetwork 诊断 **daemon 稳定副本**的授权状态(真正打洞的
// 文件是它,不是 doctor 进程自己——本地网络授权按真实路径记账,两者是
// 两条身份)。daemon 未按稳定副本形态安装(老版本 install)时省行。
func checkDaemonLocalNetwork(paths config.Paths) (checkResult, bool) {
	daemon := paths.DaemonPath()
	if _, err := os.Stat(daemon); err != nil {
		return checkResult{}, false
	}
	return checkLocalNetwork(localnetStateOf(daemon))
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var dir string
	var asJSON bool
	pathsFlag(fs, &dir)
	fs.BoolVar(&asJSON, "json", false, "output as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	paths, err := resolvePaths(dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	checks := []checkResult{}
	cfg, err := config.Load(paths)
	if err != nil {
		checks = append(checks, checkResult{"config", "fail", err.Error()})
	} else {
		checks = append(checks, checkResult{"config", "ok", paths.ConfigPath()})
	}

	if cfg != nil {
		if cfg.DaemonID == "" {
			checks = append(checks, checkResult{"daemon_id", "fail", "not generated yet, run install first"})
		} else {
			checks = append(checks, checkResult{"daemon_id", "ok", cfg.DaemonID})
		}
		if cfg.DaemonCredential == "" {
			checks = append(checks, checkResult{"pairing", "warn",
				"not paired yet, run devpilot-hook pair (default hosted relay " + config.DefaultRelayURL + ")"})
		} else {
			checks = append(checks, checkResult{"pairing", "ok", "paired with " + cfg.RelayURL})
		}
		checks = append(checks, checkClock(cfg))
		// 网关活着但 linger 未开（headless Linux 常见）：本次运行正常，
		// SSH 一断守护进程就死——doctor 要把这句话说在用户断线之前。
		gateway := checkGateway(cfg, paths)
		checks = append(checks, gateway)
		if gateway.Status == "ok" {
			if hint := lingerHint(); hint != "" {
				checks = append(checks, checkResult{"linger", "warn", hint})
			}
		}
		checks = append(checks, checkRelayHealth(cfg))
		checks = append(checks, checkDirect(cfg))
		// macOS 本地网络授权:被拒/未决定时打洞必被静默拦截(spike 定论),
		// 这行要说在用户对着网络白排查之前。诊断对象是 daemon 的稳定副本。
		if r, show := checkDaemonLocalNetwork(paths); show {
			checks = append(checks, r)
		}
	}

	// 逐档案检查全部 hooks 型 agent(未安装只 warn 不 fail——缺席不破坏
	// 其余链路);扩展形态(opencode/pi)走各自检查;闸门型 agent 追加启动
	// 参数与信任/同意提示。
	for _, name := range agent.Names() {
		switch name {
		case "opencode":
			checks = append(checks, checkOpenCodePlugin())
			continue
		case "pi":
			checks = append(checks, checkPiExtension())
			continue
		}
		checks = append(checks, checkHooks(name))
		if prof, ok := agent.Lookup(name); ok && prof.GateOnly && prof.LaunchHint != "" {
			mode := config.ApprovalModePermissionRequest
			if cfg != nil {
				mode = config.ApprovalMode(cfg.ApprovalMode)
			}
			if mode == config.ApprovalModePreToolUse {
				checks = append(checks, checkResult{"gate." + name, "warn",
					"gate mode needs `devpilot-hook hook " + name + " --gate` entries; launch the agent with `" + prof.LaunchHint + "`"})
			}
			// folder-trust(grok)/consent(hermes)缺位时 hooks 静默跳过:
			// 装了等于没装,这句话必须说在用户断线之前。
			if name == "grok" {
				checks = append(checks, checkResult{"trust.grok", "warn",
					"grok skips hooks in folders it does not trust — run `/hooks-trust` (or `grok --trust`) per project"})
			}
			if name == "hermes" {
				checks = append(checks, checkHermesAllowlist())
			}
		}
	}
	checks = append(checks, checkQueue(paths))

	failed := false
	for _, c := range checks {
		if c.Status == "fail" {
			failed = true
		}
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"ok": !failed, "checks": checks})
	} else {
		for _, c := range checks {
			symbol := map[string]string{"ok": "✓", "warn": "!", "fail": "✗"}[c.Status]
			fmt.Fprintf(stdout, "%s %-12s %s\n", symbol, c.Name, c.Detail)
		}
	}
	if failed {
		return 1
	}
	return 0
}

// checkGateway 通过本地 token 查询运行中的网关。
func checkGateway(cfg *config.Config, paths config.Paths) checkResult {
	token, err := os.ReadFile(paths.TokenPath())
	if err != nil {
		return checkResult{"gateway", "warn",
			"local token not found (daemon may not be running yet) — start it: devpilot-hook service install"}
	}
	req, err := http.NewRequest(http.MethodGet, statusURL(cfg)+"/v1/status", nil)
	if err != nil {
		return checkResult{"gateway", "fail", err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+string(token))
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return checkResult{"gateway", "warn",
			"not running or unreachable: " + err.Error() + " — start it: devpilot-hook service install"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return checkResult{"gateway", "fail", fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return checkResult{"gateway", "warn", "could not parse status response"}
	}
	// public_ip 来自云元数据探测(仅云服务器;Mac 恒 "-"):EC2 上不触发
	// 审批也能核对探测结果,与 IMDS 手查对得上才算通。
	detail := fmt.Sprintf("queue_depth=%v pending=%v",
		status["queue_depth"], status["pending_approvals"])
	if host, ok := status["host"].(map[string]any); ok {
		pip, _ := host["public_ip"].(string)
		if pip == "" {
			pip = "-"
		}
		detail += " public_ip=" + pip
	}
	return checkResult{"gateway", "ok", detail}
}

// checkRelayHealth 顺带用 HTTP Date 估算时钟偏差（JWT iat 对时钟敏感）。
// 再探一次 HTTP 传输能力（/v1/daemon/wait）：旧 relay（< v0.9）404，
// hook 的 WAL 会只进不出——doctor 必须把这句话说在前面。
func checkRelayHealth(cfg *config.Config) checkResult {
	if cfg.RelayURL == "" {
		return checkResult{"relay", "warn", "relay not configured (written after pair, default " + config.DefaultRelayURL + ")"}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(strings.TrimRight(cfg.RelayURL, "/") + "/healthz")
	if err != nil {
		return checkResult{"relay", "warn", "unreachable: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return checkResult{"relay", "fail", fmt.Sprintf("/healthz HTTP %d", resp.StatusCode)}
	}
	// 能力探针:timeout=1 的 wait 在健康 relay 上挂起 1s 后 204。
	probe, err := http.NewRequest(http.MethodGet,
		strings.TrimRight(cfg.RelayURL, "/")+"/v1/daemon/wait?timeout=1", nil)
	if err == nil {
		probe.Header.Set("Authorization", "Bearer "+cfg.DaemonCredential)
		probeResp, perr := client.Do(probe)
		if perr == nil {
			probeResp.Body.Close()
			switch {
			case probeResp.StatusCode == http.StatusNotFound || probeResp.StatusCode == http.StatusMethodNotAllowed:
				return checkResult{"relay", "fail", "relay too old for this hook version (needs relay >= v0.9)"}
			case probeResp.StatusCode == http.StatusUnauthorized:
				return checkResult{"relay", "warn", "HTTP transport probe unauthorized (credential stale?)"}
			}
		}
	}
	return checkResult{"relay", "ok", cfg.RelayURL}
}

func checkClock(cfg *config.Config) checkResult {
	if cfg.RelayURL == "" {
		return checkResult{"clock", "warn", "relay not configured, clock skew unavailable (available after pair)"}
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Head(strings.TrimRight(cfg.RelayURL, "/") + "/healthz")
	if err != nil {
		return checkResult{"clock", "warn", "could not read relay time"}
	}
	defer resp.Body.Close()
	serverTime, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return checkResult{"clock", "warn", "relay did not return a Date header"}
	}
	skew := time.Since(serverTime)
	if skew < 0 {
		skew = -skew
	}
	status := "ok"
	if skew > 30*time.Second {
		status = "warn"
	}
	return checkResult{"clock", status, "skew " + skew.Round(time.Second).String()}
}

func checkHooks(agentName string) checkResult {
	path, err := agentConfigPath(agentName)
	if err != nil {
		return checkResult{"hooks." + agentName, "fail", err.Error()}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return checkResult{"hooks." + agentName, "warn", "not installed (" + path + ")"}
	}
	if !containsAnyMarker(data, agentName) {
		return checkResult{"hooks." + agentName, "warn", "devpilot-hook entry not found in agent config"}
	}
	return checkResult{"hooks." + agentName, "ok", path}
}

// checkOpenCodePlugin 检查 OpenCode 全局插件文件；OpenCode 未装插件
// 只是 warn 不 fail——opencode 是可选接入，缺席不破坏其余链路。
// 装了但与本机 opencode 版本不匹配（0.x 读到 v2 插件或反之）同样 warn：
// OpenCode 会静默跳过错误格式，用户只会看到「手机没反应」。
func checkOpenCodePlugin() checkResult {
	st := inspectOpenCodePlugin()
	version := st.DetectedVersion
	if version == "" {
		version = "unknown version"
	}
	switch {
	case st.Installed && st.Detected && st.InstalledVariant != st.ExpectedVariant:
		return checkResult{"plugin.opencode", "warn", fmt.Sprintf(
			"installed for OpenCode %s (%s) but detected %s; reinstall: devpilot-hook install --agent opencode",
			st.InstalledVariant, st.InstalledPath, version)}
	case st.Installed:
		detail := st.InstalledPath
		if st.LegacyPath != "" {
			detail += " (stale legacy " + st.LegacyPath + ")"
		}
		return checkResult{"plugin.opencode", "ok", detail}
	case st.LegacyPath != "":
		return checkResult{"plugin.opencode", "warn", "legacy .mjs plugin is not loaded by OpenCode; reinstall: devpilot-hook install --agent opencode"}
	default:
		return checkResult{"plugin.opencode", "warn", "not installed (" + st.ExpectedPath + ")"}
	}
}

func checkQueue(paths config.Paths) checkResult {
	info, err := os.Stat(paths.WALPath())
	if err != nil {
		return checkResult{"queue", "ok", "empty (no events yet)"}
	}
	return checkResult{"queue", "ok", fmt.Sprintf("%d bytes", info.Size())}
}

// checkPiExtension 检查 Pi 全局扩展文件;未装只是 warn 不 fail——缺席
// 不破坏其余链路。
func checkPiExtension() checkResult {
	path, err := piExtensionPath()
	if err != nil {
		return checkResult{"extension.pi", "warn", err.Error()}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return checkResult{"extension.pi", "warn", "not installed (" + path + ")"}
	}
	if !isManagedPiExtension(data) {
		return checkResult{"extension.pi", "warn", "devpilot-hook extension not found at " + path}
	}
	return checkResult{"extension.pi", "ok", path}
}

// checkHermesAllowlist 检查 hermes 同意名单是否覆盖本次安装的命令串:
// 缺条目 = hooks 被静默跳过。重跑一次 `devpilot-hook install --agent hermes`
// 即可补齐。
func checkHermesAllowlist() checkResult {
	path, ok := agent.Lookup("hermes")
	if !ok {
		return checkResult{"consent.hermes", "warn", "profile missing"}
	}
	allowPath, err := agent.HermesAllowlistPath()
	if err != nil {
		return checkResult{"consent.hermes", "warn", err.Error()}
	}
	data, err := os.ReadFile(allowPath)
	if err != nil {
		return checkResult{"consent.hermes", "warn",
			"consent allowlist missing (" + allowPath + "); rerun `devpilot-hook install --agent hermes`"}
	}
	command, _ := findStableExecutable()
	want := path.HookCommand(command, false)
	if !bytes.Contains(data, []byte(want)) {
		return checkResult{"consent.hermes", "warn",
			"allowlist has no entry for this command; rerun `devpilot-hook install --agent hermes`"}
	}
	return checkResult{"consent.hermes", "ok", allowPath}
}
