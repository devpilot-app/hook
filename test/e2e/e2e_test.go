//go:build e2e

// Package e2e 用真实二进制跑通「hook → daemon → relay → 假 App → 决策回流」。
//
// 运行方式（需要 DevPilot-APNS 源码同级或设置 DEVPILOT_APNS_DIR）：
//
//	go test -tags=e2e ./test/e2e -v
//
// 测试会现场编译 devpilot-hook 与 relay，不依赖预装产物。
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/config"
)

// approvalTimeout 是测试里的审批等待窗口；足够覆盖一次人工决策。
const approvalTimeout = 4 * time.Second

// harness 保存一次端到端环境的所有手柄。
type harness struct {
	t             *testing.T
	hookBin       string
	hookDir       string
	relayURL      string
	gatewayURL    string
	appCredential string
	token         string
	deviceID      string

	relayLog *lockedBuffer
	serveLog *lockedBuffer
}

// pollEvents 轮询 GET /v1/pending（对账口，WS resync 的等价物）直到匹配
// 事件出现。2b：假 App 不再连 WSS——App 的事件面 = APNs + 对账拉取。
func (h *harness) pollEvents(t *testing.T, timeout time.Duration, what string, match func(wire.Envelope) bool) wire.Envelope {
	t.Helper()
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 5 * time.Second}
	var count int
	for time.Now().Before(deadline) {
		req, err := http.NewRequest(http.MethodGet, h.relayURL+"/v1/pending", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+h.appCredential)
		resp, err := client.Do(req)
		if err == nil {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var rs wire.ResyncResult
				if err := json.Unmarshal(data, &rs); err == nil {
					all := append(append([]wire.Envelope{}, rs.Pending...), rs.Events...)
					count = len(all)
					for _, env := range all {
						if match(env) {
							return env
						}
					}
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("未等到 %s（窗口内 %d 条事件）\nrelay 日志:\n%s\ndaemon 日志:\n%s",
		what, count, h.relayLog.String(), h.serveLog.String())
	return wire.Envelope{}
}

// lockedBuffer 让命令输出可以被测试与 exec goroutine 安全并发访问。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestApprovalRoundTrip(t *testing.T) {
	h := newHarness(t)
	defer h.close()

	t.Run("allow", func(t *testing.T) {
		h.runApproval(t, "toolu_e2e_allow", wire.DecisionAllow, `"behavior":"allow"`)
	})
	t.Run("deny", func(t *testing.T) {
		h.runApproval(t, "toolu_e2e_deny", wire.DecisionDeny, `"behavior":"deny"`)
	})
	t.Run("timeout 无输出 + close(expired)", func(t *testing.T) {
		h.runTimeout(t, "toolu_e2e_timeout")
	})
	t.Run("REST 决策(LA 锁屏按钮通道)", func(t *testing.T) {
		h.runRESTDecision(t, "toolu_e2e_rest", wire.DecisionAllow, `"behavior":"allow"`)
	})
	t.Run("新 agent 全链路(antigravity/hermes/pi)", func(t *testing.T) {
		h.runNewAgentRoundTrip(t)
	})
}

// newHarness 编译两个二进制、启动 relay、完成配对并拉起 daemon。
func newHarness(t *testing.T) *harness {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("缺少 go 命令: %v", err)
	}
	hookRoot := moduleRoot(t)
	apnsRoot := os.Getenv("DEVPILOT_APNS_DIR")
	if apnsRoot == "" {
		apnsRoot = filepath.Join(filepath.Dir(hookRoot), "DevPilot-APNS")
	}
	if _, err := os.Stat(filepath.Join(apnsRoot, "go.mod")); err != nil {
		t.Skipf("未找到 DevPilot-APNS 源码（可用 DEVPILOT_APNS_DIR 指定）: %v", err)
	}

	tmp := t.TempDir()
	h := &harness{
		t:        t,
		hookBin:  filepath.Join(tmp, "devpilot-hook"),
		relayLog: &lockedBuffer{},
		serveLog: &lockedBuffer{},
	}
	buildBin(t, hookRoot, h.hookBin, "./cmd/devpilot-hook")
	relayBin := filepath.Join(tmp, "devpilot-relay")
	buildBin(t, apnsRoot, relayBin, "./cmd/relay")

	// relay 使用随机端口与临时数据目录；APNs 走 Mock，避免依赖真机凭据。
	relayPort := freePort(t)
	h.relayURL = fmt.Sprintf("http://127.0.0.1:%d", relayPort)
	relayCmd := exec.Command(relayBin, "serve")
	relayCmd.Env = append(os.Environ(),
		fmt.Sprintf("LISTEN_ADDR=127.0.0.1:%d", relayPort),
		"DATA_DIR="+filepath.Join(tmp, "relay-data"),
		"APNS_MOCK=1",
		"LOG_LEVEL=error",
	)
	relayCmd.Stdout = h.relayLog
	relayCmd.Stderr = h.relayLog
	if err := relayCmd.Start(); err != nil {
		t.Fatalf("启动 relay 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = relayCmd.Process.Kill()
		_, _ = relayCmd.Process.Wait()
	})
	waitHTTP(t, h.relayURL+"/healthz", 20*time.Second, h.relayLog)

	// 用真实 pair 命令注册配对会话，再以假 App 身份完成配对。
	h.hookDir = filepath.Join(tmp, "hook")
	code := h.pair(h.hookDir)
	h.pairAsApp(code)
	h.configure(h.hookDir)

	// 拉起 daemon（serve 同时负责网关与 WSS 上行）。
	serveCmd := exec.Command(h.hookBin, "serve", "--dir", h.hookDir, "--foreground")
	serveCmd.Stdout = h.serveLog
	serveCmd.Stderr = h.serveLog
	if err := serveCmd.Start(); err != nil {
		t.Fatalf("启动 devpilot-hook serve 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = serveCmd.Process.Kill()
		_, _ = serveCmd.Process.Wait()
	})

	cfg, err := config.Load(config.NewPaths(h.hookDir))
	if err != nil {
		t.Fatalf("读取 daemon 配置失败: %v", err)
	}
	h.gatewayURL = fmt.Sprintf("http://127.0.0.1:%d", cfg.GatewayPort)
	waitHTTP(t, h.gatewayURL+"/healthz", 20*time.Second, h.serveLog)
	h.token = readToken(t, h.hookDir)
	h.waitDaemonConnected()
	return h
}

func (h *harness) close() {
}

// pair 运行真实 pair 命令并提取配对码。
func (h *harness) pair(hookDir string) string {
	h.t.Helper()
	out, err := exec.Command(h.hookBin, "pair", "--dir", hookDir, "--relay", h.relayURL).CombinedOutput()
	if err != nil {
		h.t.Fatalf("pair 失败: %v\n%s", err, out)
	}
	re := regexp.MustCompile(`^[A-Z2-7]{16,}$`)
	for _, field := range strings.Fields(string(out)) {
		if re.MatchString(field) {
			return field
		}
	}
	h.t.Fatalf("pair 输出中未找到配对码:\n%s", out)
	return ""
}

// pairAsApp 模拟 iOS App 用配对码换取设备凭据。
func (h *harness) pairAsApp(code string) string {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{
		"code": code, "apns_token": "e2e-apns-token", "device_name": "E2E iPhone",
	})
	resp, err := http.Post(h.relayURL+"/v1/pair", "application/json", bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("配对请求失败: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		h.t.Fatalf("配对失败 HTTP %d: %s", resp.StatusCode, data)
	}
	var out struct {
		DeviceID         string `json:"device_id"`
		DeviceCredential string `json:"device_credential"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		h.t.Fatalf("解析配对响应失败: %v", err)
	}
	h.deviceID = out.DeviceID
	// 设备凭据只在内存中使用，不落盘。
	h.appCredential = out.DeviceCredential
	return out.DeviceID
}

// configure 调整 daemon 配置：固定网关端口并缩短审批等待。
func (h *harness) configure(hookDir string) {
	h.t.Helper()
	paths := config.NewPaths(hookDir)
	cfg, err := config.Load(paths)
	if err != nil {
		h.t.Fatalf("读取配置失败: %v", err)
	}
	cfg.GatewayPort = freePort(h.t)
	cfg.ApprovalTimeout = int(approvalTimeout.Seconds())
	if err := cfg.Save(paths); err != nil {
		h.t.Fatalf("写入配置失败: %v", err)
	}
}

// runApproval 跑一次 hook 子进程，并在假 App 侧下发指定决策。
func (h *harness) runApproval(t *testing.T, toolUseID string, decision wire.DecisionKind, wantOut string) {
	t.Helper()
	cmd, stdout, stderr := h.startHook(t, toolUseID)
	env := h.waitApproval(t, toolUseID)
	h.assertEnriched(t, env)
	if status := h.restDecision(t, env.ApprovalID, decision, h.appCredential); status != string(wire.AckAccepted) {
		t.Fatalf("决策状态 = %s，期望 accepted", status)
	}
	h.waitHookExit(t, cmd, 20*time.Second)

	// 重复决策必须 first-wins：第二次只返回 already_decided，不改变结果。
	h.sendDecisionExpect(t, env.ApprovalID, decision, wire.AckAlreadyDecided)

	got := stdout.String()
	if !strings.Contains(got, wantOut) {
		t.Fatalf("hook 输出缺少 %s，实际: %s（stderr: %s）", wantOut, got, stderr.String())
	}
	if !strings.Contains(got, `"hookEventName":"PermissionRequest"`) {
		t.Fatalf("hook 输出事件名不匹配: %s", got)
	}
	// relay 受理即合成 approval_closed：决策路径的收场广播。
	reason := wire.CloseReasonApproved
	if decision == wire.DecisionDeny {
		reason = wire.CloseReasonDenied
	}
	h.waitClose(t, env.ApprovalID, reason)
	h.waitQueueDrained(t)
}

// runRESTDecision 走 POST /v1/decisions（LA 锁屏按钮/通知快捷钮的通道，
// 无 WSS 依赖）：受理语义与 WSS 决策完全一致，close 广播同源。
func (h *harness) runRESTDecision(t *testing.T, toolUseID string, decision wire.DecisionKind, wantOut string) {
	t.Helper()
	cmd, stdout, stderr := h.startHook(t, toolUseID)
	env := h.waitApproval(t, toolUseID)
	h.assertEnriched(t, env)

	if status := h.restDecision(t, env.ApprovalID, decision, h.appCredential); status != string(wire.AckAccepted) {
		t.Fatalf("REST 决策状态 = %s，期望 %s", status, wire.AckAccepted)
	}
	h.waitHookExit(t, cmd, 20*time.Second)
	if got := stdout.String(); !strings.Contains(got, wantOut) {
		t.Fatalf("hook 输出缺少 %s，实际: %s（stderr: %s）", wantOut, got, stderr.String())
	}
	reason := wire.CloseReasonApproved
	if decision == wire.DecisionDeny {
		reason = wire.CloseReasonDenied
	}
	h.waitClose(t, env.ApprovalID, reason)

	// 无效凭据必须 401：REST 入口走设备认证，不是匿名端点。
	if code, _ := h.restDecisionRaw(t, env.ApprovalID, decision, "dpa_bogus"); code != http.StatusUnauthorized {
		t.Fatalf("无效凭据 HTTP = %d，期望 401", code)
	}
	// 未知审批不泄露存在性，统一 unknown（与 WSS ack 同语义）。
	if status := h.restDecision(t, "apv_rest_unknown_"+toolUseID, decision, h.appCredential); status != string(wire.AckUnknown) {
		t.Fatalf("未知审批 REST 状态 = %s，期望 %s", status, wire.AckUnknown)
	}
	h.waitQueueDrained(t)
}

// runTimeout 验证超时只会产生「无决策」，且 daemon 自发 close(expired)
// 抵达 App——等待窗耗尽的收场不是静默消失。
func (h *harness) runTimeout(t *testing.T, toolUseID string) {
	t.Helper()
	cmd, stdout, stderr := h.startHook(t, toolUseID)
	env := h.waitApproval(t, toolUseID)
	h.assertEnriched(t, env)
	// 不下发任何决策，等待网关按 ApprovalTimeout 放弃。
	h.waitHookExit(t, cmd, 20*time.Second)
	if got := strings.TrimSpace(stdout.String()); got != "" {
		t.Fatalf("超时必须无输出（绝不超时放行），实际: %q", got)
	}
	if strings.TrimSpace(stderr.String()) != "" {
		t.Fatalf("hook 不应向 stderr 输出: %s", stderr.String())
	}
	h.waitClose(t, env.ApprovalID, wire.CloseReasonExpired)
	h.waitQueueDrained(t)
}

// assertEnriched 钉死 v0.3.0 审批信封增量：主机身份（hostname/user/cwd）
// 与按次等待窗（expires_at ≈ ts + ApprovalTimeout）——App 端路由与
// 锁屏倒计时的依据，字段缺失即三端契约破了。
func (h *harness) assertEnriched(t *testing.T, env *wire.Envelope) {
	t.Helper()
	if env.Payload.Hostname == "" {
		t.Fatalf("审批事件缺 hostname（App 无法路由主机）: %+v", env.Payload)
	}
	if env.Payload.User == "" {
		t.Fatalf("审批事件缺 user: %+v", env.Payload)
	}
	if env.Payload.Cwd != "/Users/e2e/demo" {
		t.Fatalf("cwd = %q，期望 /Users/e2e/demo", env.Payload.Cwd)
	}
	wantWindow := int64(approvalTimeout.Seconds())
	window := env.ExpiresAt - env.TS
	if window < wantWindow-1 || window > wantWindow+1 {
		t.Fatalf("expires_at 窗口 = %ds，期望 ≈%ds（ts=%d expires=%d）",
			window, wantWindow, env.TS, env.ExpiresAt)
	}
}

// waitClose 等待 approval_closed 广播：决策（approved/denied）、超时
// （expired）、终端取消（cancelled）三路收场的统一断言面。确定性
// event_id "close-<id>" 保证 daemon 自发与 relay 合成两路收敛不重复。
func (h *harness) waitClose(t *testing.T, approvalID, wantReason string) {
	t.Helper()
	wantEventID := "close-" + approvalID
	env := h.pollEvents(t, 10*time.Second, "approval_closed "+approvalID, func(env wire.Envelope) bool {
		return env.Type == wire.EventApprovalClosed && env.EventID == wantEventID
	})
	if env.Payload.StatusText != wantReason {
		t.Fatalf("close 原因 = %q，期望 %q", env.Payload.StatusText, wantReason)
	}
	if env.Payload.Hostname == "" {
		t.Fatalf("close 事件丢失主机路由字段: %+v", env.Payload)
	}
}

// restDecision POST /v1/decisions 并返回响应 status 字段。
func (h *harness) restDecision(t *testing.T, approvalID string, decision wire.DecisionKind, credential string) string {
	t.Helper()
	code, body := h.restDecisionRaw(t, approvalID, decision, credential)
	if code != http.StatusOK {
		t.Fatalf("REST 决策 HTTP %d: %s", code, body)
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析 REST 决策响应失败: %v (%s)", err, body)
	}
	return out.Status
}

func (h *harness) restDecisionRaw(t *testing.T, approvalID string, decision wire.DecisionKind, credential string) (int, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"approval_id": approvalID,
		"decision":    string(decision),
	})
	req, err := http.NewRequest(http.MethodPost, h.relayURL+"/v1/decisions", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("构造 REST 请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("REST 决策请求失败: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (h *harness) startHook(t *testing.T, toolUseID string) (*exec.Cmd, *lockedBuffer, *lockedBuffer) {
	t.Helper()
	payload := fmt.Sprintf(`{
		"session_id": "sess_e2e_%s",
		"transcript_path": "/tmp/sess_e2e.jsonl",
		"cwd": "/Users/e2e/demo",
		"hook_event_name": "PermissionRequest",
		"tool_name": "Bash",
		"tool_input": {"command": "printf e2e-%s"},
		"tool_use_id": %q
	}`, toolUseID, toolUseID, toolUseID)
	return h.startHookAgent(t, "claude", payload)
}

// startHookAgent 以指定 agent 身份起 hook 子进程(载荷按各家的原生形状;
// ParseInputAs 在客户端归一化,网关白名单按规范名放行)。注意:flag 包在
// 遇到第一个位置参数后停止解析,--dir 必须放在 agent 之前。
func (h *harness) startHookAgent(t *testing.T, agentName, payload string) (*exec.Cmd, *lockedBuffer, *lockedBuffer) {
	t.Helper()
	cmd := exec.Command(h.hookBin, "hook", "--dir", h.hookDir, agentName)
	cmd.Stdin = strings.NewReader(payload)
	stdout, stderr := &lockedBuffer{}, &lockedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动 hook 子进程失败: %v", err)
	}
	return cmd, stdout, stderr
}

// runNewAgentRoundTrip 三家新 agent(antigravity/hermes/pi)的全链路:
// 各家原生载荷形状 → 客户端归一化 → 网关/relay → 假 App 决策 → 决策回注
// 的输出形状(auto_approve / action block / decision deny)。
// hermes 的 on_session_open 无 tool_use_id,独立走 SessionStart 只验证受理。
func (h *harness) runNewAgentRoundTrip(t *testing.T) {
	t.Helper()
	cases := []struct {
		name      string
		agent     string
		sessionID string
		payload   string
		decision  wire.DecisionKind
		wantOut   string
	}{
		{
			name:      "antigravity auto_approve 形状",
			agent:     "antigravity",
			sessionID: "ec33ebf9-0cba-4100-8142-c61503f6c587",
			payload: fmt.Sprintf(`{
				"toolCall": {"id": "toolu_e2e_agy", "name": "run_command", "args": {"CommandLine": "printf e2e-agy"}},
				"hookEventName": "PreToolUse",
				"cwd": "/Users/e2e/demo",
				"conversationId": "ec33ebf9-0cba-4100-8142-c61503f6c587"
			}`),
			decision: wire.DecisionAllow,
			wantOut:  `"decision":"auto_approve"`,
		},
		{
			name:      "hermes action block 形状",
			agent:     "hermes",
			sessionID: "20260305_091523_e2e1a2b3",
			payload: fmt.Sprintf(`{
				"hook_event_name": "pre_tool_call",
				"session_id": "20260305_091523_e2e1a2b3",
				"cwd": "/Users/e2e/demo",
				"tool_name": "terminal",
				"tool_input": {"command": "printf e2e-hermes"},
				"extra": {"tool_call_id": "toolu_e2e_hermes"}
			}`),
			decision: wire.DecisionDeny,
			wantOut:  `"action":"block"`,
		},
		{
			name:      "pi decision deny 形状",
			agent:     "pi",
			sessionID: "0192f0c4-0000-7000-8000-00000000e2e7",
			payload: fmt.Sprintf(`{
				"hook_event_name": "PreToolUse",
				"session_id": "0192f0c4-0000-7000-8000-00000000e2e7",
				"cwd": "/Users/e2e/demo",
				"tool_name": "bash",
				"tool_use_id": "toolu_e2e_pi",
				"tool_input": {"command": "printf e2e-pi"}
			}`),
			decision: wire.DecisionDeny,
			wantOut:  `"decision":"deny"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, stdout, stderr := h.startHookAgent(t, tc.agent, tc.payload)
			wantSession := tc.sessionID
			env := h.pollEvents(t, 20*time.Second, tc.agent+" 审批事件", func(env wire.Envelope) bool {
				return env.Type == wire.EventApprovalRequired &&
					env.ApprovalID != "" && env.SessionID == wantSession
			})
			if env.Agent != wire.Agent(tc.agent) {
				t.Fatalf("agent 归属 = %s, want %s", env.Agent, tc.agent)
			}
			if status := h.restDecision(t, env.ApprovalID, tc.decision, h.appCredential); status != string(wire.AckAccepted) {
				t.Fatalf("决策状态 = %s, 期望 accepted", status)
			}
			h.waitHookExit(t, cmd, 20*time.Second)
			got := stdout.String()
			if !strings.Contains(got, tc.wantOut) {
				t.Fatalf("%s 输出缺少 %s, 实际: %s (stderr: %s)", tc.agent, tc.wantOut, got, stderr.String())
			}
			reason := wire.CloseReasonApproved
			if tc.decision == wire.DecisionDeny {
				reason = wire.CloseReasonDenied
			}
			h.waitClose(t, env.ApprovalID, reason)
			h.waitQueueDrained(t)
		})
	}
}

// waitApproval 从 App 连接读取直到拿到本次审批事件。
func (h *harness) waitApproval(t *testing.T, toolUseID string) *wire.Envelope {
	t.Helper()
	wantSession := "sess_e2e_" + toolUseID
	env := h.pollEvents(t, 20*time.Second, "审批事件 "+toolUseID, func(env wire.Envelope) bool {
		return env.Type == wire.EventApprovalRequired &&
			env.ApprovalID != "" && env.SessionID == wantSession
	})
	return &env
}

// sendDecisionExpect 走 POST /v1/decisions（与 WSS 决策在 relay 共路
// first-wins）并校验返回状态——REST 响应内联 status，无 ack 帧。
func (h *harness) sendDecisionExpect(t *testing.T, approvalID string, decision wire.DecisionKind, want wire.AckStatus) {
	t.Helper()
	if status := h.restDecision(t, approvalID, decision, h.appCredential); status != string(want) {
		t.Fatalf("决策状态 = %s，期望 %s", status, want)
	}
}

func (h *harness) waitHookExit(t *testing.T, cmd *exec.Cmd, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("hook 子进程异常退出: %v", err)
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		t.Fatalf("hook 子进程未在 %s 内退出\ndaemon 日志:\n%s", timeout, h.serveLog.String())
	}
}

// waitQueueDrained 确认事件已被 relay ack、WAL 清空。
func (h *harness) waitQueueDrained(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		depth, err := h.queueDepth()
		if err == nil && depth == 0 {
			return
		}
		last = fmt.Sprintf("depth=%d err=%v", depth, err)
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("WAL 未清空: %s", last)
}

func (h *harness) queueDepth() (int, error) {
	req, err := http.NewRequest(http.MethodGet, h.gatewayURL+"/v1/status", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var st struct {
		QueueDepth float64 `json:"queue_depth"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return 0, err
	}
	return int(st.QueueDepth), nil
}

// waitDaemonConnected 轮询 relay 指标，确保 daemon 上行已就绪。
// WSS 退役过渡期两种形态都认：WS 连接（devpilot_daemon_connections）
// 或 HTTP 长轮询在场（devpilot_daemon_http_presence）——hook 2a 起走 HTTP。
func (h *harness) waitDaemonConnected() {
	h.t.Helper()
	waitFor(h.t, 20*time.Second, "daemon 连接 relay", func() error {
		resp, err := http.Get(h.relayURL + "/metrics")
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "devpilot_daemon_connections 1") ||
			strings.Contains(string(data), "devpilot_daemon_http_presence 1") {
			return nil
		}
		return fmt.Errorf("指标中尚无在线 daemon")
	})
}

// ---------- 基础设施 ----------

func buildBin(t *testing.T, dir, out, pkg string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, pkg)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建 %s 失败: %v\n%s", pkg, err, data)
	}
}

// moduleRoot 从当前测试目录向上寻找 go.mod。
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("获取工作目录失败: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("未找到 go.mod")
		}
		dir = parent
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitHTTP(t *testing.T, url string, timeout time.Duration, diag *lockedBuffer) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for {
		client := &http.Client{Timeout: time.Second}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		last = err
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时: %v\n进程输出:\n%s", url, last, diag.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if err := fn(); err == nil {
			return
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 %s 超时: %v", what, last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readToken(t *testing.T, hookDir string) string {
	t.Helper()
	data, err := os.ReadFile(config.NewPaths(hookDir).TokenPath())
	if err != nil {
		t.Fatalf("读取网关 token 失败: %v", err)
	}
	return strings.TrimSpace(string(data))
}
