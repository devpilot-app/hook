package agent_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/agent/antigravity"
	"github.com/devpilot-app/hook/internal/agent/gemini"
	"github.com/devpilot-app/hook/internal/agent/grok"
	"github.com/devpilot-app/hook/internal/agent/hermes"
	"github.com/devpilot-app/hook/internal/agent/pi"
	"github.com/devpilot-app/hook/internal/config"
)

// loadInputAs 用 ParseInputAs 读取 fixture(与生产一致:事件名按档案归一化)。
// 老的 loadInput 走 ParseInput(无归一化),claude/codex/opencode 的身份映射
// 是恒等,两者等价;新 agent 的事件名(BeforeTool / pre_tool_use)必须走
// 归一化路径。
func loadInputAs(t *testing.T, agentName, file string) agent.Input {
	t.Helper()
	in, err := agent.ParseInputAs(agentName, loadFixture(t, agentName, file))
	if err != nil {
		t.Fatalf("解析 %s/%s 失败: %v", agentName, file, err)
	}
	return in
}

func loadFixture(t *testing.T, agentName, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hooks", agentName, file))
	if err != nil {
		t.Fatalf("读取 fixture 失败: %v", err)
	}
	return data
}

// TestNewAgentsEventMapping 三家新 agent 的核心事件映射 + wire.Validate()。
func TestNewAgentsEventMapping(t *testing.T) {
	// antigravity:conversationId/toolCall 嵌套摘平;默认模式 = 阻塞审批
	// (auto_approve 代答,原生弹窗兜底 → Gate=false);pre-tool-use =
	// 唯一闸门(Gate=true)。
	a := antigravity.Adapter{}
	in := loadInputAs(t, "antigravity", "pre_tool_use.json")
	if in.SessionID != "ec33ebf9-0cba-4100-8142-c61503f6c587" ||
		in.ToolName != "run_command" || in.ToolUseID != "toolu_01" {
		t.Fatalf("antigravity conversationId/toolCall 摘平失败: %+v", in)
	}
	ev, err := a.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if err != nil {
		t.Fatal(err)
	}
	if !ev.NeedsApproval || ev.Gate || ev.Envelope.Type != wire.EventApprovalRequired ||
		ev.Envelope.Agent != wire.AgentAntigravity {
		t.Fatalf("antigravity 默认模式应为普通审批(原生弹窗兜底): %+v", ev)
	}
	if err := ev.Envelope.Validate(); err != nil {
		t.Fatalf("wire 校验失败: %v", err)
	}
	if ev.Envelope.Payload.CommandSummary != "Antigravity wants to run: npm test" {
		t.Fatalf("PascalCase 入参摘要不符: %q", ev.Envelope.Payload.CommandSummary)
	}
	ev, _ = a.Normalize(in, "dd_1", 1, config.ApprovalModePreToolUse, false)
	if !ev.NeedsApproval || !ev.Gate {
		t.Fatalf("antigravity pre-tool-use(--dangerously-skip)应为 Gate 审批: %+v", ev)
	}
	in = loadInputAs(t, "antigravity", "stop.json")
	ev, _ = a.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.Envelope.Type != wire.EventTaskComplete {
		t.Fatalf("antigravity Stop 应映射为完成卡: %+v", ev)
	}

	// hermes:on_session_open→SessionStart;pre_tool_call 默认遥测/闸门
	// Gate;extra.tool_call_id 回落;post_llm_call 的 assistant_response →
	// 完成卡摘要;pre_approval_request → notify-only 等待卡。
	h := hermes.Adapter{}
	in = loadInputAs(t, "hermes", "session_open.json")
	if in.HookEventName != "SessionStart" || in.SessionID != "20260305_091523_a1b2c3d4" {
		t.Fatalf("hermes on_session_open 归一化失败: %+v", in)
	}
	in = loadInputAs(t, "hermes", "pre_tool_call.json")
	if in.ToolUseID != "tc_91ba77" {
		t.Fatalf("hermes extra.tool_call_id 应回落 ToolUseID: %q", in.ToolUseID)
	}
	ev, _ = h.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.NeedsApproval || ev.Envelope.Type != wire.EventToolRunning {
		t.Fatalf("hermes 默认模式 pre_tool_call 应为遥测: %+v", ev)
	}
	ev, _ = h.Normalize(in, "dd_1", 1, config.ApprovalModePreToolUse, false)
	if !ev.NeedsApproval || !ev.Gate {
		t.Fatalf("hermes 闸门模式应为 Gate 审批: %+v", ev)
	}
	if err := ev.Envelope.Validate(); err != nil {
		t.Fatalf("wire 校验失败: %v", err)
	}
	in = loadInputAs(t, "hermes", "post_llm_call.json")
	if in.LastAssistantMessage != "Done — 2 tests fixed." {
		t.Fatalf("hermes extra.assistant_response 应回落: %q", in.LastAssistantMessage)
	}
	ev, _ = h.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.Envelope.Type != wire.EventTaskComplete || ev.Envelope.Payload.ReplySummary == "" {
		t.Fatalf("post_llm_call 应映射为带摘要的完成卡: %+v", ev.Envelope.Payload)
	}
	in = loadInputAs(t, "hermes", "approval_request.json")
	ev, _ = h.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.NeedsApproval || !ev.Envelope.Payload.NotifyOnly {
		t.Fatalf("hermes pre_approval_request 应为 notify-only 等待卡: %+v", ev)
	}

	// pi:扩展发同构 JSON;pre-tool-use 可变工具 = Gate 审批,默认模式 =
	// notify-only 等待卡,只读工具 = 遥测。
	p := pi.Adapter{}
	in = loadInputAs(t, "pi", "pre_tool_use.json")
	ev, _ = p.Normalize(in, "dd_1", 1, config.ApprovalModePreToolUse, false)
	if !ev.NeedsApproval || !ev.Gate {
		t.Fatalf("pi 闸门模式可变工具应为 Gate 审批: %+v", ev)
	}
	if err := ev.Envelope.Validate(); err != nil {
		t.Fatalf("wire 校验失败: %v", err)
	}
	ev, _ = p.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.NeedsApproval || !ev.Envelope.Payload.NotifyOnly {
		t.Fatalf("pi 默认模式可变工具应为 notify-only 等待卡: %+v", ev)
	}
	in.ToolName = "read"
	ev, _ = p.Normalize(in, "dd_1", 1, config.ApprovalModePreToolUse, false)
	if ev.NeedsApproval || ev.Envelope.Type != wire.EventToolRunning {
		t.Fatalf("pi 只读工具应恒为遥测: %+v", ev)
	}
	in = loadInputAs(t, "pi", "stop.json")
	ev, _ = p.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.Envelope.Type != wire.EventTaskComplete || ev.Envelope.Payload.ReplySummary == "" {
		t.Fatalf("pi turn_end 应映射为带摘要的完成卡: %+v", ev.Envelope.Payload)
	}
}

// TestGrokNotificationAndCancel grok 1.0.106 契约:Notification 只认
// permission_prompt;StopCancelled 归一化为 SessionEnd(借 session_end_sweep
// 收掉终端里已处置的卡)。
func TestGrokNotificationAndCancel(t *testing.T) {
	k := grok.Adapter{}
	in := loadInputAs(t, "grok", "notification.json")
	if in.HookEventName != "PermissionRequest" || in.NotificationType != "permission_prompt" {
		t.Fatalf("grok Notification 归一化失败: %+v", in)
	}
	ev, _ := k.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev == nil || !ev.Envelope.Payload.NotifyOnly {
		t.Fatalf("grok permission_prompt 应为等待卡: %+v", ev)
	}
	if ev.Envelope.Payload.CommandSummary == "" {
		t.Fatalf("grok 等待卡应带 message 摘要: %+v", ev.Envelope.Payload)
	}
	in.NotificationType = "idle_prompt"
	if ev, _ = k.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false); ev != nil {
		t.Fatalf("非 permission_prompt 通知应丢弃")
	}
	// 拆除态的 companion Stop(reason=shutdown,1.0.106 实弹实证):不发
	// 完成卡,否则每会话退出多一张空摘要卡。
	in = loadInputAs(t, "grok", "stop_shutdown.json")
	if in.HookEventName != "Stop" || in.Reason != "shutdown" {
		t.Fatalf("grok 拆除 Stop 载荷归一化失败: %+v", in)
	}
	if ev, _ = k.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false); ev != nil {
		t.Fatalf("拆除态 Stop 应丢弃: %+v", ev)
	}
	in = loadInputAs(t, "grok", "stop_cancelled.json")
	if in.HookEventName != "SessionEnd" {
		t.Fatalf("grok StopCancelled 应归一化为 SessionEnd: %q", in.HookEventName)
	}
	ev, _ = k.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.Envelope.Type != wire.EventSessionEnded {
		t.Fatalf("grok StopCancelled 应映射为会话结束(sweep 收卡): %+v", ev)
	}
}

// TestGeminiContractAnchor gemini 契约锚(0.71.1 官方 hooks reference 复核,
// 原样保留防止回归):BeforeTool 归一化、闸门 Gate、Notification 白名单摘要。
func TestGeminiContractAnchor(t *testing.T) {
	g := gemini.Adapter{}
	in := loadInputAs(t, "gemini", "before_tool.json")
	if in.HookEventName != "PreToolUse" || in.ToolName != "run_shell_command" {
		t.Fatalf("gemini BeforeTool 应归一化为 PreToolUse: %+v", in)
	}
	ev, _ := g.Normalize(in, "dd_1", 1, config.ApprovalModePreToolUse, false)
	if !ev.NeedsApproval || !ev.Gate {
		t.Fatalf("gemini 闸门模式可变工具应为 Gate 审批: %+v", ev)
	}
	ev, _ = g.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.NeedsApproval || ev.Envelope.Type != wire.EventToolRunning {
		t.Fatalf("gemini 默认模式 BeforeTool 应为遥测: %+v", ev)
	}
	in = loadInputAs(t, "gemini", "notification_tool_permission.json")
	ev, _ = g.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false)
	if ev.NeedsApproval || !ev.Envelope.Payload.NotifyOnly {
		t.Fatalf("gemini 弹窗通知应为 notify-only 等待卡: %+v", ev)
	}
	in.NotificationType = "agent_idle"
	if ev, _ = g.Normalize(in, "dd_1", 1, config.ApprovalModePermissionRequest, false); ev != nil {
		t.Fatalf("非权限类通知应丢弃")
	}
}

// TestNewAgentsRenderDecisions 三家新 agent 的决策输出形状:
// antigravity 批准 = auto_approve(allow 在 agy 语义里只是「委默认策略」),
// hermes 批准 = 空输出(approve 语义是升级人工闸),pi = allow/deny JSON。
func TestNewAgentsRenderDecisions(t *testing.T) {
	input := json.RawMessage(`{"command":"npm test"}`)

	a := antigravity.Adapter{}
	out, _ := a.RenderDecision("PreToolUse", wire.DecisionAllow, "", "run_command", input)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil || m["decision"] != "auto_approve" {
		t.Fatalf("antigravity allow 应为 auto_approve: %s", out)
	}
	out, _ = a.RenderDecision("PreToolUse", wire.DecisionDeny, "", "run_command", input)
	if err := json.Unmarshal(out, &m); err != nil || m["decision"] != "deny" || m["reason"] == "" {
		t.Fatalf("antigravity deny 形状不符: %s", out)
	}

	h := hermes.Adapter{}
	if out, _ := h.RenderDecision("PreToolUse", wire.DecisionAllow, "", "terminal", input); out != nil {
		t.Fatalf("hermes allow 应为空输出,实际 %s", out)
	}
	out, _ = h.RenderDecision("PreToolUse", wire.DecisionDeny, "", "terminal", input)
	if err := json.Unmarshal(out, &m); err != nil || m["action"] != "block" || m["message"] == "" {
		t.Fatalf("hermes deny 应为原生 action 形: %s", out)
	}

	p := pi.Adapter{}
	out, _ = p.RenderDecision("PreToolUse", wire.DecisionAllow, "", "bash", input)
	if err := json.Unmarshal(out, &m); err != nil || m["decision"] != "allow" {
		t.Fatalf("pi allow 形状不符: %s", out)
	}
	out, _ = p.RenderDecision("PreToolUse", wire.DecisionDeny, "", "bash", input)
	if err := json.Unmarshal(out, &m); err != nil || m["decision"] != "deny" || m["message"] == "" {
		t.Fatalf("pi deny 形状不符: %s", out)
	}
	if !strings.Contains(string(out), agent.DenyReason("")) {
		t.Fatalf("pi deny 应携带共用理由文案: %s", out)
	}
}
