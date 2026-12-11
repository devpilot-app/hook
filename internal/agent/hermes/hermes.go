// Package hermes 实现 Hermes Agent(Nous Research)的 hook 适配器。
//
// 官方源码核实的协议(2026-12,v1.0.x,shell_hooks.py):
//   - 事件 51 个,能阻塞工具的只有 pre_tool_call;决策解析认 Claude 形
//     {"decision":"block","reason":…} 与原生形 {"action":"block","message":…}。
//   - **不能批准**:{"action":"approve"} 是「升级到人工闸」,Claude 形
//     {"decision":"approve"}(自动放行)被刻意不映射。pre_approval_request
//     文档原文「cannot veto or pre-answer the approval」——只通知。
//   - hook timeout 字段被 clamp 到 300s(Profile.TimeoutCapSeconds 已写死;
//     CLI 客户端等待窗按档案封顶,见 hookcmd)。
//   - fail_closed: true 的 pre_tool_call 在 hook 失败时 block——闸门模式的
//     本地保险丝,安装器写进条目。
//
// 由此(与 gemini/grok 同款分级):
//   - 默认(permission-request)模式:pre_approval_request 发「只通知不阻塞」
//     等待卡(Answer at Terminal);pre_tool_call 作 tool_running 遥测。
//   - pre-tool-use(闸门)模式:用户以 `hermes --yolo` 启动(官方文档:yolo
//     与 hooks 刻意独立,hooks 照跑、block 仍生效),pre_tool_call 成为唯一
//     闸门——可变工具阻塞等手机,拒绝 = block,等待窗耗尽 fail-closed。
//
// 载荷字段(源码 _payload_fields):hook_event_name/session_id/cwd/tool_name/
// tool_input 顶层;tool_call_id 等其余 kwargs 在 extra 包络(ParseInputAs 已
// 按 hermes 档案回落 ToolUseID / LastAssistantMessage)。
package hermes

import (
	"encoding/json"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// Adapter 是 Hermes Agent 适配器。
type Adapter struct{}

// Name 返回 wire 中的 agent 标识。
func (Adapter) Name() wire.Agent { return wire.AgentHermes }

// Normalize 把 Hermes hook 事件映射为 wire 事件。
// 事件名已由 ParseInputAs 按 Profile.EventAliases 归一化(pre_tool_call→
// PreToolUse、post_tool_call→PostToolUse、on_session_open→SessionStart、
// post_llm_call→Stop、on_session_end→SessionEnd、pre_approval_request→
// PermissionRequest)。
func (Adapter) Normalize(in agent.Input, daemonID string, now int64, mode config.ApprovalMode, answerQuestions bool) (*agent.Event, error) {
	switch in.HookEventName {
	case "SessionStart":
		env := agent.NewEnvelope(wire.AgentHermes, daemonID, in, wire.EventSessionStarted, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PreToolUse":
		// 闸门模式:--yolo 下 pre_tool_call 是唯一闸门(Gate=true,超时
		// fail-closed;安装器已写 fail_closed:true 作本地保险丝)。
		if mode == config.ApprovalModePreToolUse {
			env := agent.NewApprovalEnvelope(wire.AgentHermes, daemonID, in, now)
			return &agent.Event{Envelope: env, HookEvent: in.HookEventName, NeedsApproval: true, Gate: true}, nil
		}
		env := agent.NewEnvelope(wire.AgentHermes, daemonID, in, wire.EventToolRunning, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PermissionRequest":
		// pre_approval_request:官方文档明确 cannot veto or pre-answer——
		// 只通知不阻塞,手机卡只负责告知 + Answer at Terminal。
		env := agent.NewNotifyApprovalEnvelope(wire.AgentHermes, daemonID, in, now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PostToolUse":
		env := agent.NewEnvelope(wire.AgentHermes, daemonID, in, wire.EventToolFinished, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "Stop":
		// post_llm_call:extra.assistant_response 是本轮最终回复
		// (ParseInputAs 已回落进 LastAssistantMessage)。
		p := agent.BasePayload(in)
		p.ReplySummary = wire.Truncate(in.LastAssistantMessage, agent.ReplySummaryRunes)
		env := agent.NewEnvelope(wire.AgentHermes, daemonID, in, wire.EventTaskComplete, p, now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "SessionEnd":
		env := agent.NewEnvelope(wire.AgentHermes, daemonID, in, wire.EventSessionEnded, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	default:
		// 其余 40+ 事件(transform_*/on_stream_*/kanban_* 等)不上报。
		return nil, nil
	}
}

// RenderDecision 生成 Hermes 期望的 hook 输出(只有闸门模式的 pre_tool_call
// 会到达这里)。
//
// 拒绝 = 原生形 {"action":"block","message"}——Claude 形 decision:block 也
// 认,用原生形少一层兼容解析。**没有批准输出**:hermes 的 approve 语义是
// 「升级人工闸」不是放行,而闸门模式下 agent 本就处于 --yolo,hook 无输出
// (exit 0)即放行——批准 = 空输出,返回 nil 由网关发 200 空体(与 gemini
// 的批准路径同款)。choice(选项型)防御位:答案原样进理由文本。
func (Adapter) RenderDecision(hookEvent string, d wire.DecisionKind, choice, _ string, _ json.RawMessage) ([]byte, error) {
	if d == wire.DecisionAllow {
		return nil, nil
	}
	return json.Marshal(map[string]any{
		"action":  "block",
		"message": agent.DenyReason(choice),
	})
}
