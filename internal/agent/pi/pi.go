// Package pi 实现 Pi coding agent(pi.dev)的扩展适配器。
//
// Pi 没有 hooks 配置体系(官方定位「no sandbox / no permission system」),
// 接入形态与 OpenCode 同款:daemon 安装全局扩展文件
// ~/.pi/agent/extensions/devpilot-hook.ts(jiti 直载 TS),扩展把事件组装成
// 与 Claude hook 输入同构的 JSON(session_id / hook_event_name / tool_name /
// tool_input / tool_use_id / cwd),经 `devpilot-hook hook pi` 发到本地网关,
// 所以本适配器直接复用 agent.ParseInput 解析。
//
// 审批点是扩展的 tool_call 钩子:官方 agent-loop 在执行前 await 扩展 handler,
// 无超时;返回 {block:true,reason} 拒绝、返回 undefined 放行、handler 抛错
// = block(fail-safe)。pi 天然无原生弹窗——pre-tool-use 模式下扩展就是唯一
// 闸门(安装命令带 --gate,无决策/失败一律 block,pi 没有「回落原生询问」
// 的概念,fail-open 等于无闸执行);默认模式不改 pi 的原生行为(无决策即
// 放行,只有通知卡),与 gemini/grok 的模式契约同构。
//
// 事件映射(扩展侧):
//
//	session_start        → SessionStart       → session_started
//	tool_call            → PreToolUse         → 审批/遥测(见下)
//	tool_execution_end   → PostToolUse        → tool_finished(节流在网关)
//	turn_end             → Stop               → task_complete(event.message)
//	session_shutdown     → SessionEnd         → session_ended
package pi

import (
	"encoding/json"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// Adapter 是 Pi 适配器。
type Adapter struct{}

// Name 返回 wire 中的 agent 标识。
func (Adapter) Name() wire.Agent { return wire.AgentPi }

// Normalize 把扩展上报的 hook 事件映射为 wire 事件。
func (Adapter) Normalize(in agent.Input, daemonID string, now int64, mode config.ApprovalMode, answerQuestions bool) (*agent.Event, error) {
	switch in.HookEventName {
	case "SessionStart":
		env := agent.NewEnvelope(wire.AgentPi, daemonID, in, wire.EventSessionStarted, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PreToolUse":
		// 与 gemini/grok 同款模式契约:pre-tool-use 模式下扩展是唯一闸门
		// (pi 无原生弹窗,Gate=true 超时 fail-closed,客户端条目带 --gate);
		// 默认模式不改 pi 的原生行为(工具照跑),可变工具发「只通知不阻塞」
		// 等待卡(工具完成时由网关 notify 对账收卡),只读工具纯遥测。
		if mode == config.ApprovalModePreToolUse && profile.IsMutating(in.ToolName) {
			env := agent.NewApprovalEnvelope(wire.AgentPi, daemonID, in, now)
			return &agent.Event{Envelope: env, HookEvent: in.HookEventName, NeedsApproval: true, Gate: true}, nil
		}
		if profile.IsMutating(in.ToolName) {
			env := agent.NewNotifyApprovalEnvelope(wire.AgentPi, daemonID, in, now)
			return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
		}
		env := agent.NewEnvelope(wire.AgentPi, daemonID, in, wire.EventToolRunning, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PostToolUse":
		env := agent.NewEnvelope(wire.AgentPi, daemonID, in, wire.EventToolFinished, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "Stop":
		// turn_end 的 event.message 是本轮最终回复(扩展侧已填
		// last_assistant_message)。
		p := agent.BasePayload(in)
		p.ReplySummary = wire.Truncate(in.LastAssistantMessage, agent.ReplySummaryRunes)
		env := agent.NewEnvelope(wire.AgentPi, daemonID, in, wire.EventTaskComplete, p, now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "SessionEnd":
		env := agent.NewEnvelope(wire.AgentPi, daemonID, in, wire.EventSessionEnded, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	default:
		return nil, nil
	}
}

// RenderDecision 生成扩展期望的决策 JSON(网关 200 响应体):
//
//	{"decision":"allow"}
//	{"decision":"deny","message":"..."}
//
// 扩展读到 allow/deny 后放行/返回 {block:true,reason};无决策时的兜向由
// 安装命令的 --gate 旗标决定(闸门模式 block,默认模式放行),见扩展模板。
// choice(选项型)的「答案喂回」语义无消费点(pi 无 AskUserQuestion),
// deny+choice 的理由文本保留,防御 App 侧扩展。
func (Adapter) RenderDecision(hookEvent string, d wire.DecisionKind, choice, _ string, _ json.RawMessage) ([]byte, error) {
	if d == wire.DecisionDeny {
		// 理由文案与 claude/codex/opencode 适配器共用一份(agent.DenyReason)。
		return json.Marshal(map[string]any{"decision": "deny", "message": agent.DenyReason(choice)})
	}
	return json.Marshal(map[string]any{"decision": "allow"})
}

// profile 是本包的工具名单来源(只读判断与 Normalize 的闸门分支共用)。
var profile = mustProfile("pi")

func mustProfile(name string) agent.Profile {
	p, ok := agent.Lookup(name)
	if !ok {
		panic("pi: profile missing")
	}
	return p
}
