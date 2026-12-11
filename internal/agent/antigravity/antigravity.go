// Package antigravity 实现 Antigravity CLI(agy)的 hook 适配器。
//
// 官方 hooks 文档核实的协议(2026-12,v1.5.x):
//   - 事件只有 6 个,无 SessionEnd;本适配器只用 SessionStart/PreToolUse/
//     PostToolUse/Stop。
//   - PreToolUse 的决策集是 deny / ask / auto_approve / allow,其中:
//     deny       硬拒;
//     auto_approve **同步代答原生弹窗**(批准语义,默认策略本要弹窗时
//     直接放行,仍尊重用户显式规则);
//     allow      只是「不阻塞」,委给下一环节/默认策略,不是批准;
//     ask        转原生弹窗(headless -p 下被拒)。
//   - 1.5.25 起 hook 失败(超时/崩溃/坏 JSON)**fail-open**——空输出等
//     于交回默认策略。所以:
//     默认(permission-request)模式:批准 = auto_approve,拒绝 = deny,
//     等待窗耗尽 = 空输出(网关 204)→ 原生弹窗兜底,Gate=false;
//     pre-tool-use 模式(用户以 --dangerously-skip-permissions 启动,
//     无原生弹窗可回落):批准 = auto_approve,拒绝/超时 = deny,
//     Gate=true fail-closed——否则无闸执行。
//
// agy 不导出项目根环境变量,hook 进程 cwd 也不是项目根(全局 hooks 时是
// ~/.gemini/config):项目根与 tmux 归属一律以载荷 cwd 为准(Profile 的
// ProjectDirEnv 为空,CLI 侧回落 in.Cwd)。
package antigravity

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// Adapter 是 Antigravity CLI 适配器。
type Adapter struct{}

// Name 返回 wire 中的 agent 标识。
func (Adapter) Name() wire.Agent { return wire.AgentAntigravity }

// Normalize 把 agy hook 事件映射为 wire 事件。
// 事件名即规范名(官方 PascalCase),ParseInputAs 已把 conversationId /
// toolCall.* 摘平进 SessionID / ToolName / ToolInput / ToolUseID。
func (Adapter) Normalize(in agent.Input, daemonID string, now int64, mode config.ApprovalMode, answerQuestions bool) (*agent.Event, error) {
	switch in.HookEventName {
	case "SessionStart":
		env := agent.NewEnvelope(wire.AgentAntigravity, daemonID, in, wire.EventSessionStarted, agent.BasePayload(in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "PreToolUse":
		env := agent.NewApprovalEnvelope(wire.AgentAntigravity, daemonID, in, now)
		// 共享 toolLead 只认小写键,agy 的 PascalCase 入参会落整串 JSON 兜底:
		// 换成人话短语(与 PostToolUse/卡面同源)。
		env.Payload = withAgySummary(env.Payload, in)
		if mode == config.ApprovalModePreToolUse {
			// --dangerously-skip-permissions 下无原生弹窗可回落:唯一闸门,
			// 等待窗耗尽必须 fail-closed。
			return &agent.Event{Envelope: env, HookEvent: in.HookEventName, NeedsApproval: true, Gate: true}, nil
		}
		// 默认模式:阻塞等手机(auto_approve 代答原生弹窗);超时空响应由
		// agy 的 fail-open 交回默认策略 → 原生弹窗兜底。
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName, NeedsApproval: true}, nil
	case "PostToolUse":
		env := agent.NewEnvelope(wire.AgentAntigravity, daemonID, in, wire.EventToolFinished, withAgySummary(agent.WithTool(agent.BasePayload(in), in), in), now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	case "Stop":
		p := withAgySummary(agent.BasePayload(in), in)
		// agy 的 Stop 载荷没有最终回复文本字段(官方文档无 last_assistant_
		// message,README 级别的证据源也缺):summary 恒空,字段保留与其他
		// 通道同构。真机抓样若证实有等价字段(Phase 4),在此回落。
		env := agent.NewEnvelope(wire.AgentAntigravity, daemonID, in, wire.EventTaskComplete, p, now)
		return &agent.Event{Envelope: env, HookEvent: in.HookEventName}, nil
	default:
		// PreInvocation / PostInvocation(每次 agent 调用的外层事件)不上报;
		// SessionEnd 不存在。
		return nil, nil
	}
}

// RenderDecision 生成 agy 期望的 hook 输出。
//
// 批准必须用 auto_approve——allow 在 agy 语义里是「委给默认策略」,原生
// 弹窗照走(官方 issue #1053)。拒绝 = deny;choice(选项型)防御位:答案
// 原样进理由文本。headless(-p)下 ask 被拒,本函数也不产生 ask。
func (Adapter) RenderDecision(hookEvent string, d wire.DecisionKind, choice, _ string, _ json.RawMessage) ([]byte, error) {
	if d == wire.DecisionAllow {
		return json.Marshal(map[string]any{
			"decision": "auto_approve",
			"reason":   "Approved from phone",
		})
	}
	return json.Marshal(map[string]any{
		"decision": "deny",
		"reason":   agent.DenyReason(choice),
	})
}

// withAgySummary 用 agy 的 PascalCase 入参键补卡面摘要:SummarizeToolInput
// 认小写键(command/file_path),agy 的 CommandLine/Path 会落进「整串 JSON
// 单行」的兜底,可读性差。这里在共享摘要之后按工具名换人话短语;前缀
// 「Antigravity wants to …」与 relay 侧 ApprovalBody 的透传闸对齐。
// 未识别的键位原样保留共享摘要。
func withAgySummary(p wire.Payload, in agent.Input) wire.Payload {
	key := ""
	verb := ""
	switch in.ToolName {
	case "run_command":
		key, verb = "CommandLine", "run"
	case "write_file", "edit_file", "replace_file_content", "write_to_file":
		key, verb = "Path", "edit"
	case "read_file", "view_file":
		key, verb = "Path", "read"
	default:
		return p
	}
	var m map[string]any
	if err := json.Unmarshal(in.ToolInput, &m); err != nil {
		return p
	}
	raw, _ := m[key].(string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return p
	}
	lead := wire.Truncate("Antigravity wants to "+verb+": "+filepath.Base(raw), wire.MaxCommandRunes)
	if lead != "" {
		p.CommandSummary = lead
	}
	return p
}
