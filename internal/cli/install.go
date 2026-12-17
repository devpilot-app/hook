package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// hookMarker 用于识别我们写入的 hook 条目，卸载时只删自己的。
const hookMarker = "devpilot-hook hook"

// namedGroupKey 是 Antigravity named-key 文件里自家 hook 组的组名:顶层键
// 即组名(非 "hooks" 包裹形),合并保留其余组,卸载删组。
const namedGroupKey = "devpilot"

type hookCommand struct {
	Type       string `json:"type,omitempty"`
	Command    string `json:"command"`
	Timeout    int    `json:"timeout,omitempty"`
	FailClosed bool   `json:"failClosed,omitempty"`
}

type hookMatcher struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []hookCommand `json:"hooks"`
}

// hookTimeout 按档案的超时单位换算等待窗(秒),并按档案硬上限封顶:
// gemini 是毫秒(×1000);hermes 的 timeout 字段被 clamp 到 300s,写更长
// 没有意义,客户端等待窗按同一档案上限联动(hookcmd)。
func hookTimeout(prof agent.Profile) int {
	seconds := config.DefaultApprovalTimeoutSeconds + 60
	if cap := prof.TimeoutCapSeconds; cap > 0 && seconds > cap {
		seconds = cap
	}
	switch prof.HookFile.TimeoutUnit {
	case agent.TimeoutMilliseconds:
		return seconds * 1000
	default:
		return seconds
	}
}

// commandLine 生成稳定的 hook 命令;路径含空格时加引号。闸门型 agent
// 的 pre-tool-use 模式带 --gate:客户端不读配置也知道要 fail-closed。
func commandLine(exe, agentName string, gate bool) string {
	if strings.ContainsAny(exe, " \t") {
		exe = `"` + exe + `"`
	}
	if gate {
		return exe + " hook --gate " + agentName
	}
	return exe + " hook " + agentName
}

// wantsGate 判断该 agent 在当前模式下是否是闸门:GateOnly(gemini/grok/
// hermes/pi,无原生弹窗可回落)或显式声明 GateInPreToolUse(antigravity:
// --dangerously-skip-permissions 下无原生弹窗,客户端失败路径必须
// fail-closed),且处于 pre-tool-use 模式。
func wantsGate(prof agent.Profile, mode config.ApprovalMode) bool {
	if mode != config.ApprovalModePreToolUse {
		return false
	}
	return prof.GateOnly || prof.GateInPreToolUse
}

// desiredHookEvents 返回某个 Agent 在当前模式下需要注册的事件。
//
// claude 在 pre-tool-use 模式下丢弃 PermissionRequest(通道换成
// PreToolUse,双注册会一调用两张卡);其余 agent 的通道不受模式影响,
// 事件表保持全集。
func desiredHookEvents(prof agent.Profile, mode config.ApprovalMode) []agent.EventSpec {
	out := make([]agent.EventSpec, 0, len(prof.Events))
	for _, ev := range prof.Events {
		if ev.Event == "PermissionRequest" && prof.DropPRInPreToolUse && mode != config.ApprovalModePermissionRequest {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// installAgentHooks 把 devpilot-hook 条目装进 Agent 的 hooks 配置。
// 渲染与合并按档案格式分派:nested(Claude 形,合并)、named(agy 形,
// 合并)、yaml(hermes,合并);owned 文件整文件接管。
func installAgentHooks(name, exe string, mode config.ApprovalMode) (bool, error) {
	prof, ok := agent.Lookup(name)
	if !ok || prof.HookFile == nil {
		return false, fmt.Errorf("unknown agent: %s", name)
	}
	path, err := prof.HookFile.Path()
	if err != nil {
		return false, err
	}
	var changed bool
	switch {
	case prof.HookFile.Format == agent.FormatYaml:
		changed, err = mergeHermesConfig(path, prof, exe, mode, true)
	case prof.HookFile.Format == agent.FormatNamed && prof.HookFile.Ownership == agent.OwnershipMerged:
		changed, err = mergeNamedHooksFile(path, prof, exe, mode, true)
	case prof.HookFile.Ownership == agent.OwnershipOwned:
		changed, err = writeOwnedHooksFile(path, prof, exe, mode)
	default:
		changed, err = mergeHooksFile(path, prof, exe, mode, true)
	}
	if err != nil {
		return false, err
	}
	// 安装期一次性配套(hermes 的 consent allowlist):hooks 配置写完后
	// 调用;失败按安装错误上报——allowlist 缺条目时 Hermes 会静默跳过
	// hook,装了等于没装。
	if prof.ExtraInstall != nil {
		if err := prof.ExtraInstall(exe); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// uninstallAgentHooks 只删除自家条目;owned 文件整文件删除。
func uninstallAgentHooks(name string) (bool, error) {
	prof, ok := agent.Lookup(name)
	if !ok || prof.HookFile == nil {
		return false, fmt.Errorf("unknown agent: %s", name)
	}
	path, err := prof.HookFile.Path()
	if err != nil {
		return false, err
	}
	changed, err := func() (bool, error) {
		switch {
		case prof.HookFile.Format == agent.FormatYaml:
			return mergeHermesConfig(path, prof, "", config.ApprovalModePermissionRequest, false)
		case prof.HookFile.Format == agent.FormatNamed && prof.HookFile.Ownership == agent.OwnershipMerged:
			return mergeNamedHooksFile(path, prof, "", config.ApprovalModePermissionRequest, false)
		case prof.HookFile.Ownership == agent.OwnershipOwned:
			return removeOwnedHooksFile(path, string(prof.Wire))
		default:
			return mergeHooksFile(path, prof, "", config.ApprovalModePermissionRequest, false)
		}
	}()
	if err == nil && prof.ExtraUninstall != nil {
		if err := prof.ExtraUninstall(); err != nil {
			return changed, err
		}
	}
	return changed, err
}

// agentConfigPath 返回 Agent hooks 配置文件路径(doctor 用)。
func agentConfigPath(agentName string) (string, error) {
	prof, ok := agent.Lookup(agentName)
	if !ok || prof.HookFile == nil {
		return "", fmt.Errorf("unknown agent: %s", agentName)
	}
	return prof.HookFile.Path()
}

// writeOwnedHooksFile 整文件写入自家的 hooks 配置(grok):
// 内容一致时不落盘(幂等);目标已存在且不含自家 marker 时拒绝覆盖
// (绝不吞掉别人的文件)。卸载见 removeOwnedHooksFile。
func writeOwnedHooksFile(path string, prof agent.Profile, exe string, mode config.ApprovalMode) (bool, error) {
	timeout := hookTimeout(prof)
	gate := wantsGate(prof, mode)
	hooks := map[string][]json.RawMessage{}
	for _, ev := range desiredHookEvents(prof, mode) {
		entry := hookMatcher{
			Matcher: ev.Matcher,
			Hooks: []hookCommand{{
				Type:       "command",
				Command:    commandLine(exe, string(prof.Wire), gate),
				Timeout:    timeout,
				FailClosed: gate && prof.FailClosed,
			}},
		}
		data, err := json.Marshal(entry)
		if err != nil {
			return false, err
		}
		hooks[ev.Event] = []json.RawMessage{data}
	}
	data, err := json.MarshalIndent(map[string]any{"hooks": hooks}, "", "  ")
	if err != nil {
		return false, err
	}
	rootData := append(data, '\n')

	original, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if exists {
		if bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(rootData)) {
			return false, nil
		}
		if !containsAnyMarker(original, string(prof.Wire)) {
			return false, fmt.Errorf("%s exists and is not managed by devpilot-hook; refusing to overwrite", path)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if err := config.WriteAtomic(path, rootData, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// removeOwnedHooksFile 删除自家 owned 文件:含自家 marker 才删,外人文件
// 不动。
func removeOwnedHooksFile(path, agentName string) (bool, error) {
	original, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if !containsAnyMarker(original, agentName) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, fmt.Errorf("failed to remove %s: %w", path, err)
	}
	return true, nil
}

// markerFor 是条目级 marker(owned 文件用整文件 marker)。
func markerFor(agentName string) string {
	return hookMarker + " " + agentName
}

// entryMarkers 是识别自家条目的全部命令串:普通安装与闸门安装(--gate
// 中缀)各一条,识别/卸载/doctor 必须两条都认,否则切模式后旧条目孤儿化。
func entryMarkers(agentName string) []string {
	return []string{
		hookMarker + " " + agentName,
		hookMarker + " --gate " + agentName,
	}
}

// containsAnyMarker 判断内容里是否出现任一自家 marker。
func containsAnyMarker(content []byte, agentName string) bool {
	for _, m := range entryMarkers(agentName) {
		if bytes.Contains(content, []byte(m)) {
			return true
		}
	}
	return false
}

// mergeNamedHooksFile 把 devpilot 组合并进 Antigravity 的 named-key hooks
// 文件(顶层键 = hook 组名,非 Claude 的 "hooks" 包裹形)。
//
// 自家条目占固定组名 namedGroupKey;其余组(用户的 / 其他工具的)原样
// 保留,卸载只删自家组。组内容 = {事件: [条目]},工具事件带 matcher/hooks
// 包装,生命周期事件直接放 handler(官方两种形态都认)。组里不含自家
// marker 时拒绝覆盖——组名撞车时绝不吞掉别人的组。
func mergeNamedHooksFile(path string, prof agent.Profile, exe string, mode config.ApprovalMode, install bool) (bool, error) {
	root := map[string]json.RawMessage{}
	original, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if exists && len(bytes.TrimSpace(original)) > 0 {
		if err := json.Unmarshal(original, &root); err != nil {
			return false, fmt.Errorf("%s is not valid JSON; refusing to modify: %w", path, err)
		}
	}

	gate := wantsGate(prof, mode)
	if install {
		timeout := hookTimeout(prof)
		group := map[string][]json.RawMessage{}
		for _, ev := range desiredHookEvents(prof, mode) {
			var entry any
			if isNamedToolEvent(ev.Event) {
				// 工具事件:{matcher, hooks:[handler]};matcher 留空 = 全匹配。
				entry = hookMatcher{
					Matcher: ev.Matcher,
					Hooks: []hookCommand{{
						Type:    "command",
						Command: commandLine(exe, string(prof.Wire), gate),
						Timeout: timeout,
					}},
				}
			} else {
				// 生命周期事件(SessionStart/Stop/…):handler 直接放数组。
				entry = hookCommand{
					Type:    "command",
					Command: commandLine(exe, string(prof.Wire), gate),
					Timeout: timeout,
				}
			}
			data, err := json.Marshal(entry)
			if err != nil {
				return false, err
			}
			group[ev.Event] = []json.RawMessage{data}
		}
		data, err := json.Marshal(group)
		if err != nil {
			return false, err
		}
		if raw, ok := root[namedGroupKey]; ok && !containsAnyMarker(raw, string(prof.Wire)) {
			return false, fmt.Errorf("%s already has a %q group that is not managed by devpilot-hook; refusing to overwrite", path, namedGroupKey)
		}
		root[namedGroupKey] = data
	} else {
		if _, ok := root[namedGroupKey]; ok {
			delete(root, namedGroupKey)
		}
	}

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	if exists && bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(data)) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if exists {
		bak := path + ".devpilot.bak"
		if err := os.WriteFile(bak, original, 0o600); err != nil {
			return false, fmt.Errorf("failed to back up %s: %w", path, err)
		}
	}
	if err := config.WriteAtomic(path, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// isNamedToolEvent 判 agy 事件是否工具事件(条目带 matcher/hooks 包装)。
// 官方文档:PreToolUse/PostToolUse 按 matcher 过滤工具名,其余事件
// (SessionStart/PreInvocation/PostInvocation/Stop)matcher 被忽略。
func isNamedToolEvent(event string) bool {
	return event == "PreToolUse" || event == "PostToolUse"
}

// mergeHooksFile 把 devpilot-hook 条目合并进 Agent 的 hooks 配置文件
// (Claude nested 形)。
//
// 只增改自家条目：其余 key、其余 hook 条目按原始 JSON 保留；
// 解析失败时拒绝写入，避免破坏用户配置。条目形状按档案格式渲染
// (nested),marker 识别统一按「原始 JSON 含 devpilot-hook hook <agent>」。
func mergeHooksFile(path string, prof agent.Profile, exe string, mode config.ApprovalMode, install bool) (bool, error) {
	root := map[string]json.RawMessage{}
	original, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if exists && len(bytes.TrimSpace(original)) > 0 {
		if err := json.Unmarshal(original, &root); err != nil {
			return false, fmt.Errorf("%s is not valid JSON; refusing to modify: %w", path, err)
		}
	}

	hooks := map[string][]json.RawMessage{}
	if raw, ok := root["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return false, fmt.Errorf("malformed hooks field in %s; refusing to modify: %w", path, err)
		}
	}

	marker := string(prof.Wire)
	desired := make(map[string]bool)
	for _, ev := range desiredHookEvents(prof, mode) {
		desired[ev.Event] = true
	}

	gate := wantsGate(prof, mode)
	timeout := hookTimeout(prof)
	for _, ev := range prof.Events {
		kept := make([]json.RawMessage, 0, len(hooks[ev.Event])+1)
		for _, entry := range hooks[ev.Event] {
			if !isOurEntry(entry, marker) {
				kept = append(kept, entry)
			}
		}
		if install && desired[ev.Event] {
			entry, err := renderEntry(prof, ev, commandLine(exe, string(prof.Wire), gate), timeout, gate)
			if err != nil {
				return false, err
			}
			kept = append(kept, entry)
		}
		if len(kept) == 0 {
			delete(hooks, ev.Event)
		} else {
			hooks[ev.Event] = kept
		}
	}

	if len(hooks) == 0 {
		delete(root, "hooks")
	} else {
		data, err := json.Marshal(hooks)
		if err != nil {
			return false, err
		}
		root["hooks"] = data
	}

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	if exists && bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(data)) {
		return false, nil
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	if exists {
		bak := path + ".devpilot.bak"
		if err := os.WriteFile(bak, original, 0o600); err != nil {
			return false, fmt.Errorf("failed to back up %s: %w", path, err)
		}
	}
	if err := config.WriteAtomic(path, data, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// renderEntry 按档案格式渲染一条 nested 事件条目;failClosed 由档案与
// 闸门形态决定(grok 支持:hook 进程失败时 agent 侧直接 deny)。
func renderEntry(prof agent.Profile, ev agent.EventSpec, command string, timeout int, gate bool) (json.RawMessage, error) {
	return json.Marshal(hookMatcher{
		Matcher: ev.Matcher,
		Hooks: []hookCommand{{
			Type:       "command",
			Command:    command,
			Timeout:    timeout,
			FailClosed: gate && prof.FailClosed,
		}},
	})
}

// isOurEntry 判断一条条目是否由本工具写入:原始 JSON 含任一自家 marker
// (普通安装 / --gate 闸门安装)即认——条目把命令串原样写进 JSON,嵌套
// 形状无关。
func isOurEntry(raw json.RawMessage, agentName string) bool {
	return containsAnyMarker(normalizeMarkerText(raw), agentName)
}

// normalizeMarkerText 剥掉 JSON 转义层面的 `\` 与 `"`。安装路径带空格时,
// hook 命令必须带引号,序列化成 `\"path\" hook claude`——整串 marker
// (`devpilot-hook hook claude`)被 `\" ` 切断,自家旧条目认不出来,换路径
// 就孤儿化累积(2026-12-17 本机实机:102 条僵尸条目,Claude 每次 Stop 都
// 报 hook failed)。剥掉这两个字符后转义形态归一,新旧条目都能识别。
// 这两个字符不出现在 marker 串本身,剥离不产生误匹配。
func normalizeMarkerText(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	for _, c := range raw {
		if c == '\\' || c == '"' {
			continue
		}
		out = append(out, c)
	}
	return out
}

// findStableExecutable 优先返回不在版本目录里的稳定路径。
//
// Homebrew 的 bin 链接在升级后继续有效；直接使用 Cellar/Caskroom
// 版本目录里的真实路径会在升级后失效。
func findStableExecutable() (string, error) {
	if p, err := exec.LookPath("devpilot-hook"); err == nil && !isVersionedPath(p) {
		// 保留 bin 下的符号链接本身，不要 EvalSymlinks 到 Cellar 版本目录。
		return p, nil
	}
	// launchd/systemd 拉起的 serve PATH 很窄，LookPath 往往失败；
	// argv[0] 与常见 bin 目录是同一份稳定链接的可靠兜底。
	if p := os.Args[0]; filepath.IsAbs(p) && !isVersionedPath(p) {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		"/opt/homebrew/bin/devpilot-hook",
		"/usr/local/bin/devpilot-hook",
		filepath.Join(home, ".local", "bin", "devpilot-hook"),
	} {
		if p == "" || isVersionedPath(p) {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if isVersionedPath(exe) {
		return "", fmt.Errorf("executable is in a versioned directory %s; run install from a stable Homebrew path (e.g. /opt/homebrew/bin/devpilot-hook)", exe)
	}
	return exe, nil
}

// isVersionedPath 判断路径是否落在会随升级消失的版本目录中。
func isVersionedPath(p string) bool {
	slashed := filepath.ToSlash(p)
	return strings.Contains(slashed, "/Cellar/") || strings.Contains(slashed, "/Caskroom/")
}
