package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devpilot-app/hook/internal/config"
)

// hermesAllowlistFile 是 Hermes 的 hook 同意名单:每对 (event, command) 首次
// 使用要 TTY 确认,名单里有精确条目才静默放行——缺条目时 Hermes 静默跳过
// hook(装了等于没装),所以安装器随 hooks 配置一起把条目写齐。
// 文件形态(官方 shell_hooks.py):{"approvals":[{"event":…,"command":…}]}。
const hermesAllowlistFile = "shell-hooks-allowlist.json"

// HermesAllowlistPath 返回 $HERMES_HOME(缺省 ~/.hermes)下的同意名单路径。
// HERMES_HOME 是 hermes 官方的家目录环境变量,测试注入也走它;doctor(cli)
// 的 consent 检查也经它取路径。
func HermesAllowlistPath() (string, error) {
	if home := os.Getenv("HERMES_HOME"); home != "" {
		return filepath.Join(home, hermesAllowlistFile), nil
	}
	return homeFile(".hermes", hermesAllowlistFile)
}

// writeHermesAllowlist 把本安装注册的全部 (event, command) 对并进同意名单:
// 既有条目(我们或用户的)原样保留,去重后追加缺失项;原子写。profile 里
// 挂在 ExtraInstall,installAgentHooks 写完 config.yaml 后调用——allowlist
// 写失败按安装错误上报,绝不静默(hooks 会被 Hermes 跳过)。
func writeHermesAllowlist(exe string) error {
	prof, ok := Lookup("hermes")
	if !ok {
		return fmt.Errorf("hermes: profile missing")
	}
	path, err := HermesAllowlistPath()
	if err != nil {
		return err
	}
	// 同意名单按配置里的命令串全等匹配——普通与 --gate 闸门两种安装形态
	// 各登记一条(与 cli.entryMarkers 的同款纪律)。
	commands := []string{prof.HookCommand(exe, false), prof.HookCommand(exe, true)}

	var root struct {
		Approvals []struct {
			Event   string `json:"event"`
			Command string `json:"command"`
		} `json:"approvals"`
	}
	if original, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(original)) > 0 {
		if err := json.Unmarshal(original, &root); err != nil {
			return fmt.Errorf("%s is not valid JSON; refusing to modify: %w", path, err)
		}
	}
	type pair struct{ event, command string }
	seen := map[pair]bool{}
	for _, a := range root.Approvals {
		seen[pair{a.Event, a.Command}] = true
	}
	added := false
	for _, ev := range prof.Events {
		for _, command := range commands {
			if !seen[pair{ev.Event, command}] {
				seen[pair{ev.Event, command}] = true
				added = true
				root.Approvals = append(root.Approvals, struct {
					Event   string `json:"event"`
					Command string `json:"command"`
				}{ev.Event, command})
			}
		}
	}
	if !added {
		return nil
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return config.WriteAtomic(path, data, 0o600)
}

// removeHermesAllowlistEntries 从同意名单摘掉自家命令的条目(卸载配套):
// 名单文件缺失/无自家条目时静默返回。名单是精确命令串匹配,普通与
// --gate 两形态都按 marker 认。
func removeHermesAllowlistEntries() error {
	prof, ok := Lookup("hermes")
	if !ok {
		return nil
	}
	path, err := HermesAllowlistPath()
	if err != nil {
		return nil
	}
	original, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", path, err)
	}
	var root struct {
		Approvals []struct {
			Event   string `json:"event"`
			Command string `json:"command"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal(original, &root); err != nil {
		// 名单不是合法 JSON:不动它(可能是用户手写),警告交给调用方语境。
		return nil
	}
	kept := root.Approvals[:0]
	removed := false
	for _, a := range root.Approvals {
		if containsAny(a.Command, prof.entryMarkers()) {
			removed = true
			continue
		}
		kept = append(kept, a)
	}
	if !removed {
		return nil
	}
	root.Approvals = kept
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(path, append(data, '\n'), 0o600)
}

// containsAny 判 s 是否含任一 marker(strings.Contains 的多模式版)。
func containsAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// entryMarkers 是 hermes 自家命令串的识别标记(与 cli.entryMarkers 同构,
// agent 包内自持避免反向依赖)。
func (p Profile) entryMarkers() []string {
	return []string{hookMarkerPrefix + " " + string(p.Wire), hookMarkerPrefix + " --gate " + string(p.Wire)}
}

// hookMarkerPrefix 与 cli 包的 hookMarker 同值;agent 包内自持。
const hookMarkerPrefix = "devpilot-hook hook"
