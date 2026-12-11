package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devpilot-app/apns/pkg/wire"
)

// HookFormat 是 hooks 配置文件的条目形状。
//
// 同一份合并算法(保留外来条目、按 marker 删自家、原子写)服务所有
// merged 型文件;owned 型文件整文件归我们,卸载即删。
type HookFormat string

const (
	// FormatNestedMatcher 是 Claude Code 形:{hooks:{事件:[{matcher, hooks:[{type,command,timeout}]}]}}。
	// claude / codex / gemini 同形;grok 同形但独占文件。
	FormatNestedMatcher HookFormat = "nested"
	// FormatNamed 是 Antigravity CLI 形:{名字:{事件:[{matcher, hooks:[…]}]}}——
	// 顶层键是 hook 组名而非 "hooks" 包裹;自家条目占一个固定组名,合并时
	// 保留其余组,卸载删组。(Claude 形文件装进 agy 会被读成一个名叫
	// "hooks" 的坏组——官方 1.4.3 更新日志明示,绝不能混用。)
	FormatNamed HookFormat = "named"
	// FormatYaml 是 Hermes 形:~/.hermes/config.yaml 里的 hooks: 块(事件键
	// → 条目数组)。合并走 yaml.Node 保序保注释,见 cli/installyaml.go。
	FormatYaml HookFormat = "yaml"
)

// FileOwnership 描述配置文件的归属。
type FileOwnership string

const (
	// OwnershipMerged 与用户(及其他工具)的条目共存,合并写入。
	OwnershipMerged FileOwnership = "merged"
	// OwnershipOwned 整文件归 devpilot-hook(固定文件名),卸载即删。
	OwnershipOwned FileOwnership = "owned"
)

// TimeoutUnit 是该 agent 的 hook 超时字段单位。
type TimeoutUnit string

const (
	// TimeoutSeconds 按秒解释(claude / codex / grok / antigravity / hermes)。
	TimeoutSeconds TimeoutUnit = "s"
	// TimeoutMilliseconds 按毫秒解释(gemini 默认 60000)。
	TimeoutMilliseconds TimeoutUnit = "ms"
)

// HookFileSpec 描述一个 agent 的 hooks 配置落点。
type HookFileSpec struct {
	// Path 返回配置文件路径(CLI 相对 home 解析,便于测试注入)。
	Path func() (string, error)
	// Format 是条目形状(见 HookFormat)。
	Format HookFormat
	// Ownership 决定合并还是整文件接管。
	Ownership FileOwnership
	// TimeoutUnit 是超时字段单位(见 TimeoutUnit)。
	TimeoutUnit TimeoutUnit
}

// EventSpec 是要注册的一条 hook 事件。
type EventSpec struct {
	// Event 是该 agent 配置文件里的事件键(原样写入)。
	Event string
	// Matcher 是条目的 matcher 值;"" = 不写 matcher 键(生命周期事件)。
	Matcher string
}

// Profile 汇总一个 agent 的全部接入差异,是 hook 侧唯一的白名单与
// 分歧表:CLI 允许列表、argv 门、tmux 探测、安装器、doctor、self-heal
// 全部从 Profiles() 派生,不再各自硬编码。
type Profile struct {
	// Wire 是线上协议的 agent 标识(= 目录名 = `hook <name>` 的 argv)。
	Wire wire.Agent
	// ProcessNames 是 tmux 深探测认得的 argv0 basename 候选(含 node shim
	// 装法的裸名)。裸名过通用时配合 PathHints 消歧。
	ProcessNames []string
	// PathHints 是 argv 全文里的路径段提示(node/python shim 布局里
	// basename 是 index.js / main.py 的,只能靠段)。
	PathHints []string
	// EventAliases 把该 agent 原始 hook_event_name 归一化为六规范名
	// (SessionStart/PreToolUse/PermissionRequest/PostToolUse/Stop/SessionEnd)。
	// 适配器据此共用一套网关白名单(tmux 探测、节流、锚点)。
	EventAliases map[string]string
	// ProjectDirEnv 是会话项目根的环境变量候选,按优先级排列,取首个非空;
	// 空 = 该 CLI 不导出项目根环境变量,项目根回落 hook 输入的 cwd。
	ProjectDirEnv []string
	// ReadOnlyTools 是闸门模式不拦的只读工具(小写比较);不在表内的
	// 工具一律视为会改状态——未知工具按可变处理,方向是宁滥勿漏。
	// 空表 = 全拦(工具名未核实的 agent 先按最严走,实测后补名单)。
	ReadOnlyTools []string
	// GateOnly 为 true = 该 agent 的 hook 体系无法代答原生弹窗:默认模式
	// 只出通知;pre-tool-use 模式必须以免确认参数启动(或天然无弹窗),
	// 本 hook 是唯一闸门,失败必须 fail-closed。
	GateOnly bool
	// GateInPreToolUse 为 true = pre-tool-use 模式下安装命令带 --gate
	// (客户端失败路径也 deny)。GateOnly 家族语义上恒真(wantsGate 里
	// 并入);antigravity 需要显式置位——默认模式有原生弹窗兜底(空输出
	// fail-open 是设计底线),但 pre-tool-use(--dangerously-skip-permissions)
	// 下没有原生弹窗,客户端连不上 daemon 时静默退出 = 无闸执行。
	GateInPreToolUse bool
	// DropPRInPreToolUse 为 true = pre-tool-use 模式下安装器不注册
	// PermissionRequest(通道换成 PreToolUse,双注册会一调用两张卡)。
	// claude 为 true;codex 历史行为保留全集,不在此列。
	DropPRInPreToolUse bool
	// HookFile 是配置落点(opencode/pi 无此字段,走扩展文件)。
	HookFile *HookFileSpec
	// Events 是要注册的事件表(merged 文件的清理全集也由它派生)。
	Events []EventSpec
	// LaunchHint 是闸门模式的启动提示(doctor / install 输出用),空 =
	// 无需提示(pi 天然无权限系统,不需要)。
	LaunchHint string
	// TimeoutCapSeconds 是该 agent hook 超时的硬上限(0 = 无上限)。
	// hermes 的 timeout 字段被 clamp 到 300s:等待窗写 1860 会被掐到
	// 300,客户端等待窗也必须按档案封顶(hookcmd),否则 daemon 的
	// 「无决策」空响应永远追不上 agent 侧超时。
	TimeoutCapSeconds int
	// ExtraInstall 是安装期的一次性配套(hermes 的 consent allowlist):
	// hooks 配置写完后调用;失败按安装错误上报——allowlist 缺条目时
	// Hermes 会静默跳过 hook,装了等于没装。
	ExtraInstall func(exe string) error
	// ExtraUninstall 是卸载期的配套清理(hermes 同意名单里自家命令的
	// 条目):缺条目无害(只是遗留同意授权),但卸载就该删干净。
	ExtraUninstall func() error
	// FailClosed 为 true = 闸门条目带 "failClosed": true(grok 支持:
	// hook 进程超时/崩溃/输出不可读时 agent 侧直接 deny,比 daemon
	// 单侧 fail-closed 多一道本地保险)。仅支持的 agent 置位。
	FailClosed bool
}

// homeFile 返回 $HOME 下的相对路径;HOME 缺失时报错。
func homeFile(dir, name string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("agent: cannot locate home directory: %w", err)
	}
	return filepath.Join(home, dir, name), nil
}

// Profiles 返回 hooks 型 agent 的接入档案(opencode / pi 是扩展文件形态,
// 没有 hooks 配置文件,由 cli 的扩展安装路径处理)。
func Profiles() map[string]Profile {
	return map[string]Profile{
		"claude": {
			Wire:          wire.AgentClaude,
			ProcessNames:  []string{"claude"},
			EventAliases:  map[string]string{},
			ProjectDirEnv: []string{"CLAUDE_PROJECT_DIR"},
			ReadOnlyTools: claudeReadOnlyTools,
			// pre-tool-use 模式下 PreToolUse 就是审批通道,PermissionRequest
			// 不再注册(2026-11 前的既有行为)。
			DropPRInPreToolUse: true,
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".claude", "settings.json") },
				Format:      FormatNestedMatcher,
				Ownership:   OwnershipMerged,
				TimeoutUnit: TimeoutSeconds,
			},
			Events: []EventSpec{
				{"SessionStart", "*"},
				{"PreToolUse", "*"},
				{"PermissionRequest", "*"},
				{"PostToolUse", "*"},
				{"Stop", ""},
				{"SessionEnd", ""},
			},
		},
		"codex": {
			Wire:          wire.AgentCodex,
			ProcessNames:  []string{"codex"},
			EventAliases:  map[string]string{},
			ProjectDirEnv: []string{"CODEX_PROJECT_DIR", "CLAUDE_PROJECT_DIR"},
			ReadOnlyTools: claudeReadOnlyTools,
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".codex", "hooks.json") },
				Format:      FormatNestedMatcher,
				Ownership:   OwnershipMerged,
				TimeoutUnit: TimeoutSeconds,
			},
			Events: []EventSpec{
				{"SessionStart", "*"},
				{"PreToolUse", "*"},
				{"PermissionRequest", "*"},
				{"PostToolUse", "*"},
				{"Stop", ""},
			},
		},
		"gemini": {
			Wire:         wire.AgentGemini,
			ProcessNames: []string{"gemini"},
			PathHints:    []string{"/@google/gemini-cli/"},
			EventAliases: map[string]string{
				"BeforeTool":   "PreToolUse",
				"AfterTool":    "PostToolUse",
				"AfterAgent":   "Stop",
				"Notification": "PermissionRequest",
			},
			ProjectDirEnv: []string{"GEMINI_PROJECT_DIR", "CLAUDE_PROJECT_DIR"},
			ReadOnlyTools: geminiReadOnlyTools,
			GateOnly:      true,
			// Gemini 的原生弹窗在 BeforeTool 之前决策,hook 无法代答;
			// 闸门模式必须 --approval-mode yolo 启动,hook 是唯一闸门。
			LaunchHint: "gemini --approval-mode yolo",
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".gemini", "settings.json") },
				Format:      FormatNestedMatcher,
				Ownership:   OwnershipMerged,
				TimeoutUnit: TimeoutMilliseconds,
			},
			Events: []EventSpec{
				{"SessionStart", "*"},
				{"BeforeTool", "*"},
				{"AfterTool", "*"},
				{"AfterAgent", ""},
				{"SessionEnd", "*"},
				{"Notification", "*"},
			},
		},
		"grok": {
			Wire:         wire.AgentGrok,
			ProcessNames: []string{"grok", "agent"},
			PathHints:    []string{"/.grok/", "grok-build"},
			EventAliases: map[string]string{
				"pre_tool_use":   "PreToolUse",
				"post_tool_use":  "PostToolUse",
				"stop":           "Stop",
				"session_start":  "SessionStart",
				"session_end":    "SessionEnd",
				"notification":   "PermissionRequest",
				"stop_cancelled": "SessionEnd",
				// Grok 亦接受 Claude 形别名,一并归一。
				"PreToolUse":   "PreToolUse",
				"PostToolUse":  "PostToolUse",
				"Stop":         "Stop",
				"SessionStart": "SessionStart",
				"SessionEnd":   "SessionEnd",
				"Notification": "PermissionRequest",
			},
			ProjectDirEnv: []string{"GROK_WORKSPACE_ROOT", "CLAUDE_PROJECT_DIR"},
			ReadOnlyTools: grokReadOnlyTools,
			GateOnly:      true,
			// Grok 的 PreToolUse allow 不是代答(原生弹窗照走);闸门模式必须
			// --always-approve 启动(该模式下 deny 规则与 PreToolUse hooks 仍
			// 生效,官方文档明写)。安装器独占 ~/.grok/hooks/devpilot.json,与
			// Grok 自动读取的 ~/.claude/settings.json 互不干扰(运行期由
			// GROK_* 环境变量识别并抑制 Claude 条目)。failClosed=true:hook
			// 超时/崩溃时 agent 侧直接 deny,yolo 下无闸执行的窗口再收一格。
			LaunchHint: "grok --always-approve",
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".grok", filepath.Join("hooks", "devpilot.json")) },
				Format:      FormatNestedMatcher,
				Ownership:   OwnershipOwned,
				TimeoutUnit: TimeoutSeconds,
			},
			Events: []EventSpec{
				{"SessionStart", ""},
				{"PreToolUse", ""},
				{"PostToolUse", ""},
				{"Stop", ""},
				{"StopCancelled", ""},
				{"SessionEnd", ""},
				// matcher 按 notificationType 过滤:自家 hook 只在权限弹窗
				// 真正等待时触发(idle_prompt/task_complete 不进我们的链路)。
				{"Notification", "permission_prompt"},
			},
			FailClosed: true,
		},
		"antigravity": {
			Wire:         wire.AgentAntigravity,
			ProcessNames: []string{"agy", "antigravity"},
			PathHints:    []string{"/antigravity-cli/", "/Caskroom/antigravity-cli/"},
			// agy 的 6 个事件键本身就是 Pascal 规范名(SessionStart/PreToolUse/
			// PostToolUse/Stop/PreInvocation/PostInvocation),无需别名。
			EventAliases: map[string]string{},
			// agy 不导出项目根环境变量(官方 hooks 文档:hook 进程 cwd 是
			// 全局 hooks 时为 ~/.gemini/config,载荷里才有 cwd/workspacePaths),
			// 项目根回落 hook 输入的 cwd。
			ProjectDirEnv: nil,
			ReadOnlyTools: agyReadOnlyTools,
			// 非闸门:agy 的 PreToolUse 支持 auto_approve(同步代答原生弹窗)。
			// 默认模式超时 = 空输出 → agy 1.5.25 起 fail-open → 原生弹窗兜底,
			// 正是全链路的兜底底线;用户以 --dangerously-skip-permissions 启动
			// 时才需要闸门语义(适配器按 permission_mode/无弹窗形态处理),
			// 安装命令带 --gate 保证客户端失败路径也 deny。
			GateOnly:         false,
			GateInPreToolUse: true,
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".gemini", filepath.Join("config", "hooks.json")) },
				Format:      FormatNamed,
				Ownership:   OwnershipMerged,
				TimeoutUnit: TimeoutSeconds,
			},
			Events: []EventSpec{
				{"SessionStart", ""},
				{"PreToolUse", ""},
				{"PostToolUse", ""},
				{"Stop", ""},
			},
		},
		"hermes": {
			Wire:         wire.AgentHermes,
			ProcessNames: []string{"hermes"},
			PathHints:    []string{"/.hermes/", "hermes-agent"},
			EventAliases: map[string]string{
				"pre_tool_call":        "PreToolUse",
				"post_tool_call":       "PostToolUse",
				"on_session_open":      "SessionStart",
				"on_session_start":     "SessionStart",
				"on_session_end":       "SessionEnd",
				"on_session_finalize":  "SessionEnd",
				"post_llm_call":        "Stop",
				"pre_approval_request": "PermissionRequest",
			},
			// hermes 不导出项目根环境变量(hook 进程继承 hermes 的 cwd),
			// 项目根回落 hook 输入的 cwd。
			ProjectDirEnv: nil,
			// 工具名未核实(研报只确认有 terminal 类工具):先全拦(宁滥勿漏),
			// Phase 4 真机抓样后补名单。
			ReadOnlyTools: nil,
			GateOnly:      true,
			// Hermes 不能批准(approve=升级人工闸):闸门模式 --yolo 启动,
			// hooks 照跑、block 仍生效,本 hook 是唯一闸门。
			LaunchHint: "hermes --yolo",
			// timeout 字段被 clamp 到 300s:等待窗/客户端窗都必须按此封顶。
			TimeoutCapSeconds: 300,
			HookFile: &HookFileSpec{
				Path:        func() (string, error) { return homeFile(".hermes", "config.yaml") },
				Format:      FormatYaml,
				Ownership:   OwnershipMerged,
				TimeoutUnit: TimeoutSeconds,
			},
			Events: []EventSpec{
				{"on_session_open", ""},
				{"pre_tool_call", ""},
				{"post_tool_call", ""},
				{"post_llm_call", ""},
				{"on_session_end", ""},
				{"pre_approval_request", ""},
			},
			// consent 门:每对 (event, command) 首次要 TTY 确认;allowlist 缺
			// 条目时 Hermes 静默跳过 hook——装了等于没装。安装器随 hooks 配置
			// 一起写精确条目(shell-hooks-allowlist.json,命令串全等匹配)。
			ExtraInstall:   writeHermesAllowlist,
			ExtraUninstall: removeHermesAllowlistEntries,
		},
		"pi": {
			Wire:         wire.AgentPi,
			ProcessNames: []string{"pi"},
			PathHints:    []string{"/@earendil-works/", "/pi-coding-agent/"},
			// pi 的扩展发同构 JSON(hook_event_name 用规范名),无需别名。
			EventAliases:  map[string]string{},
			ProjectDirEnv: nil,
			// 内置四工具 read/write/edit/bash(官方 docs);只读 = read。
			ReadOnlyTools: []string{"read"},
			// pi 天然无权限系统(官方定位「no sandbox by default」),没有
			// 原生弹窗可代答也无从回落——扩展就是唯一闸门,语义同 GateOnly,
			// 只是不需要启动旗标。
			GateOnly:   true,
			LaunchHint: "",
			// 无 hooks 配置文件:全局扩展文件,由 cli 的扩展安装路径处理
			// (与 opencode 同形态)。
		},
	}
}

// Lookup 按 CLI/argv 名取档案;未登记返回 false——调用方一律静默退出
// (hook 客户端)或 404(网关),绝不猜测。
func Lookup(name string) (Profile, bool) {
	p, ok := Profiles()[name]
	return p, ok
}

// HookAgents 返回 hooks 配置型档案的名字(安装器/doctor 遍历用)。
// 扩展文件形态的 opencode/pi 不在此表,由各自安装路径处理。
func HookAgents() []string {
	return []string{"claude", "codex", "gemini", "grok", "antigravity", "hermes"}
}

// Names 返回全部受支持的名字(HookAgents + 两个扩展形态;安装器
// --agent 白名单与 doctor 遍历用)。
func Names() []string {
	return []string{"claude", "codex", "opencode", "gemini", "grok", "antigravity", "hermes", "pi"}
}

// CanonicalEvent 把原始 hook_event_name 归一化为六规范名;未知事件原样
// 返回(适配器的 default 分支丢弃)。
func (p Profile) CanonicalEvent(raw string) string {
	if c, ok := p.EventAliases[raw]; ok {
		return c
	}
	return raw
}

// IsMutating 判断工具是否需要闸门:只读名单内的工具放行,名单外(含
// 未知工具)一律按可变处理。比较不分大小写——各家工具名有 Bash/bash、
// Read/read 两种拼写。空名单 = 全拦(宁滥勿漏)。
func (p Profile) IsMutating(tool string) bool {
	if tool == "" {
		return true
	}
	for _, t := range p.ReadOnlyTools {
		if strings.EqualFold(t, tool) {
			return false
		}
	}
	return true
}

// ProjectDir 按优先级取第一个非空的项目根环境变量。
func (p Profile) ProjectDir(getenv func(string) string) string {
	for _, k := range p.ProjectDirEnv {
		if v := getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// claudeReadOnlyTools 是 Claude / Codex 共用的只读工具名单。
var claudeReadOnlyTools = []string{
	"read", "glob", "grep", "todowrite", "todoread", "notebookread",
	"webfetch", "websearch", "listmcpresources", "readmcpresource",
}

// geminiReadOnlyTools 是 Gemini CLI 的只读工具名单(存小写,IsMutating
// 统一大小写不敏感比较)。
var geminiReadOnlyTools = []string{
	"read_file", "read_many_files", "glob_search", "search_file_content",
	"ls", "list_directory", "grep_search", "web_fetch", "google_web_fetch",
	"web_search", "google_web_search", "todo_read", "memory", "save_memory",
}

// grokReadOnlyTools 是 Grok Build 的只读工具名单。1.0.106 二进制实证:
// read_file(3 处带引号)/web_search/web_fetch 在,run_terminal_command 是
// shell 工具(可变,不进名单);README 表里的 grep_search/list_dir/todo_read
// 在二进制里查无实据——保留未知工具按可变处理的纪律(宁滥勿漏),宁可
// 闸门模式多问一次,不漏放写类工具。
var grokReadOnlyTools = []string{
	"read_file", "web_search", "web_fetch",
}

// agyReadOnlyTools 是 Antigravity CLI 的只读工具名单(官方 hooks 文档
// 的当前名 read_file;legacy 名 view_file 一并收录——headless 文档仍在
// 用旧名,两代 CLI 都可能上报)。
var agyReadOnlyTools = []string{
	"read_file", "view_file",
}

// HookCommand 生成稳定的 hook 客户端命令串(`devpilot-hook hook [--gate] <agent>`)。
// 与 cli 包的 commandLine 同构:路径含空格加引号;agent 包内自持一份是
// 为了 ExtraInstall(hermes 同意名单)不反向依赖 cli(会成环)。cli 侧的
// 扩展安装(pi)也经它取命令串,单一事实源。
func (p Profile) HookCommand(exe string, gate bool) string {
	if strings.ContainsAny(exe, " \t") {
		exe = `"` + exe + `"`
	}
	if gate {
		return exe + " hook --gate " + string(p.Wire)
	}
	return exe + " hook " + string(p.Wire)
}
