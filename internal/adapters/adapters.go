// Package adapters 汇总全部 hooks 型适配器。
//
// serve / gateway / e2e 共用同一张表,新增 agent 只改这里 + agent 包;
// opencode / pi 是扩展文件形态,不在此表(cli 的扩展安装路径处理,
// OpenCode()/Pi() 单独暴露)。
package adapters

import (
	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/agent/antigravity"
	"github.com/devpilot-app/hook/internal/agent/claude"
	"github.com/devpilot-app/hook/internal/agent/codex"
	"github.com/devpilot-app/hook/internal/agent/gemini"
	"github.com/devpilot-app/hook/internal/agent/grok"
	"github.com/devpilot-app/hook/internal/agent/hermes"
	"github.com/devpilot-app/hook/internal/agent/opencode"
	"github.com/devpilot-app/hook/internal/agent/pi"
)

// All 返回 hooks 型适配器表(opencode / pi 除外)。
func All() map[wire.Agent]agent.Adapter {
	return map[wire.Agent]agent.Adapter{
		wire.AgentClaude:      claude.Adapter{},
		wire.AgentCodex:       codex.Adapter{},
		wire.AgentGemini:      gemini.Adapter{},
		wire.AgentGrok:        grok.Adapter{},
		wire.AgentAntigravity: antigravity.Adapter{},
		wire.AgentHermes:      hermes.Adapter{},
	}
}

// OpenCode 是插件型适配器,单独暴露(serve 注册、e2e 使用)。
func OpenCode() agent.Adapter { return opencode.Adapter{} }

// Pi 是扩展型适配器,单独暴露(serve 注册、e2e 使用)。
func Pi() agent.Adapter { return pi.Adapter{} }
