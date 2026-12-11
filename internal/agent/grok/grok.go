// Package grok 实现 Grok Build 的 hook 适配器。
//
// 官方 hooks 文档核实的语义(2026-12,v1.0.106 本机实证,10-hooks.md):
//
//   - 落点 ~/.grok/hooks/*.json 全局仍有效(owned 文件方案不变);
//   - 决策协议已扩展为 allow/deny/ask/defer + updatedInput,其中 allow
//     只是「不阻塞」,**不是代答**——原生权限弹窗照走(与 Gemini 同构),
//     deny 仍硬拒;ask 会强制弹原生窗。
//   - --always-approve(= bypassPermissions)下 PreToolUse hooks 照跑、
//     deny 规则仍生效(权限管线第 2 步之后 hooks 与 ask 规则都还在),
//     闸门模式语义不变;handler 新增 failClosed:true——hook 超时/崩溃/
//     输出不可读时 agent 侧直接 deny(安装器写进条目,比 daemon 单侧
//     fail-closed 多一道本地保险)。
//   - Notification 类型化:permission_prompt 只在权限弹窗真正等待时触发
//     (Profile 的 matcher 已按此过滤),idle_prompt/task_complete 不进链路。
//   - StopCancelled(reason=permission_rejected/user_interrupt/…)在回合被
//     中断时代替 Stop 触发:档案把它归一化为 SessionEnd——网关的
//     session_end_sweep 会把该会话所有 pending 审批与 notify 卡收成
//     close(cancelled),「终端里已答完」的卡不再等到超时。副作用
//     (清锚点缓存/清关联索引)都随下一事件重建,良性。
//   - folder trust:未信任目录下自家 hooks 静默跳过(interactive;headless
//     -p 豁免)——doctor/install 输出提示 /hooks-trust。
//
// Grok 会自动读取 ~/.claude/settings.json 的 hooks(Claude Code 兼容层,
// 另有 ~/.cursor/hooks.json),我们的 Claude 条目会在 Grok 会话里被触发
// ——运行期由 CLI 侧按 GROK_* 环境变量识别并静默退出(hookcmd),事件
// 归属不受污染。
package grok

import (
	"encoding/json"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// Adapter 是 Grok 适配器。
type Adapter struct{}

// Name 返回 wire 中的 agent 标识。
func (Adapter) Name() wire.Agent { return wire.AgentGrok }

// Normalize 把 Grok hook 事件映射为 wire 事件。
// 事件名已由 ParseInputAs 归一化(snake_case 与 Claude 形别名都收敛到
// 六规范名);载荷 camelCase 主键 + snake 别名双发,ParseInputAs 已回落填齐。
func (Adapter) Normalize(in agent.Input, daemonID string, now int64, mode config.ApprovalMode, answerQuestions bool) (*agent.Event, error) {
	switch in.HookEventName {
	case "SessionStart":
		env := agent.NewEnvelope(wire.AgentGrok, daemonID, in, wire.EventSessionStarted, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PreToolUse":
		// 闸门模式 + 可变工具:--always-approve 下 PreToolUse 是唯一闸门
		// (Gate=true,超时 fail-closed;条目带 failClosed 作本地保险丝)。
		// allow 在 grok 不是代答——默认模式不发阻塞审批,只作遥测。
		if mode == config.ApprovalModePreToolUse && profile.IsMutating(in.ToolName) {
			env := agent.NewApprovalEnvelope(wire.AgentGrok, daemonID, in, now)
			return &agent.Event{Envelope: env, HookEvent: in.HookEventName, NeedsApproval: true, Gate: true}, nil
		}
		env := agent.NewEnvelope(wire.AgentGrok, daemonID, in, wire.EventToolRunning, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PermissionRequest":
		// Notification(permission_prompt):权限弹窗真正等待时发「只通知
		// 不阻塞」等待卡。安装条目的 matcher 已按 notificationType 过滤,
		// 这里再兜一层(配置被手改/兼容层路径漏网时宁缺毋滥);摘要取
		// message(display text,官方明示其措辞会随版本变,只能当摘要
		// 不能当键控);details 结构未文档化,按隐私红线一律不透传。
		if t := in.NotificationType; t != "" && t != "permission_prompt" {
			return nil, nil
		}
		env := agent.NewNotifyApprovalEnvelope(wire.AgentGrok, daemonID, in, now)
		if env.Payload.ToolName == "" && in.Message != "" {
			env.Payload.CommandSummary = wire.Summarize(in.Message, wire.MaxCommandRunes)
		}
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PostToolUse":
		// PostToolUse 的 stdout 会被 grok 读(updatedToolOutput 等)——本
		// 适配器对 PostToolUse 决不输出,只发遥测事件,不影响模型所见。
		env := agent.NewEnvelope(wire.AgentGrok, daemonID, in, wire.EventToolFinished, agent.WithTool(agent.BasePayload(in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "Stop":
		// Stop 载荷自带 lastAssistantMessage(官方文档);1.0.106 实弹实证:
		// 回合完成与 session 拆除各发一次,拆除态的 Stop 带 reason=shutdown
		// (或 channel_closed)且无回复文本——只认真正的回合完成(reason
		// 为空兼容旧版 / end_turn),否则每会话退出都多一张空摘要完成卡。
		if r := in.Reason; r != "" && r != "end_turn" {
			return nil, nil
		}
		p := agent.BasePayload(in)
		p.ReplySummary = wire.Truncate(in.LastAssistantMessage, agent.ReplySummaryRunes)
		env := agent.NewEnvelope(wire.AgentGrok, daemonID, in, wire.EventTaskComplete, p, now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "SessionEnd":
		// 真正的 SessionEnd,以及 StopCancelled(用户中断/拒绝弹窗,档案
		// 别名归一到这里):后者借 session_end_sweep 收掉会话内 pending 卡,
		// 见包注释。
		env := agent.NewEnvelope(wire.AgentGrok, daemonID, in, wire.EventSessionEnded, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	default:
		// UserPromptSubmit / SubagentStart / PreCompact 等不上报。
		return nil, nil
	}
}

// RenderDecision 生成 Grok 期望的 hook 输出(只有闸门模式的 PreToolUse
// 会到达这里)。批准 = 不输出(exit 0 即放行;--always-approve 下无输出
// 就是原生放行路径);拒绝 = deny JSON。hookSpecificOutput.permissionDecision
// 亦被认,但顶层 decision 是文档首推形态。choice(选项型)防御位:答案
// 原样进理由文本。
func (Adapter) RenderDecision(hookEvent string, d wire.DecisionKind, choice, _ string, _ json.RawMessage) ([]byte, error) {
	if d == wire.DecisionAllow {
		return nil, nil
	}
	return json.Marshal(map[string]any{
		"decision": "deny",
		"reason":   agent.DenyReason(choice),
	})
}

// profile 是本包的工具名单来源。
var profile = mustProfile("grok")

func mustProfile(name string) agent.Profile {
	p, ok := agent.Lookup(name)
	if !ok {
		panic("grok: profile missing")
	}
	return p
}
