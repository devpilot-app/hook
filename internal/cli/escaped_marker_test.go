package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// TestMergeHooksRemovesEscapedPathOrphans 路径带空格时 hook 命令序列化成
// `\"path\" hook claude`,整串 marker(`devpilot-hook hook claude`)被 `\" `
// 切断——旧实现认不出自家旧条目,换路径安装时孤儿化累积(2026-12-17 实机:
// 102 条僵尸条目,Claude 每次 Stop/SessionStart 都报 hook failed)。
// 归一化后:旧条目必须被识别并替换,不残留、不重复。
func TestMergeHooksRemovesEscapedPathOrphans(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	oldPath := `/Users/eric/Library/Application Support/devpilot-hook/bin/devpilot-hook`
	// 与实机一致:JSON 里命令带转义引号,marker 整串断裂
	original := `{
  "hooks": {
    "Stop": [
      {"matcher": "", "hooks": [{"type": "command", "command": "\"` + oldPath + `\" hook claude", "timeout": 1860}]},
      {"matcher": "", "hooks": [{"type": "command", "command": "\"` + oldPath + `\" hook claude", "timeout": 1860}]}
    ],
    "SessionStart": [
      {"hooks": [{"type": "command", "command": "\"` + oldPath + `\" hook claude", "timeout": 1860}]}
    ]
  }
}`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	prof, ok := agent.Lookup("claude")
	if !ok {
		t.Fatal("claude profile missing")
	}
	exe := "/Users/eric/.local/share/devpilot-hook/bin/devpilot-hook"
	if _, err := mergeHooksFile(path, prof, exe, config.ApprovalModePermissionRequest, true); err != nil {
		t.Fatalf("merge: %v", err)
	}

	data, _ := os.ReadFile(path)
	s := string(data)
	if strings.Contains(s, oldPath) {
		t.Fatalf("旧转义条目未被清理:\n%s", s)
	}
	// merge 按档案事件表逐事件重建:孤儿清除后,每事件恰好一条新条目
	want := len(prof.Events)
	if got := strings.Count(s, "hook claude"); got != want {
		t.Fatalf("新条目数 = %d, want %d(档案事件数):\n%s", got, want, s)
	}
	// 幂等:再跑一次不再有变化
	changed, err := mergeHooksFile(path, prof, exe, config.ApprovalModePermissionRequest, true)
	if err != nil || changed {
		t.Fatalf("第二次应无变化: changed=%v err=%v", changed, err)
	}
}

// TestMergeHermesRemovesQuotedPathOrphans hermes YAML 同病:单引号命令里的
// `"path" hook hermes` 切断 marker。归一化后同样要清干净。
func TestMergeHermesRemovesQuotedPathOrphans(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	oldPath := `/Users/eric/Library/Application Support/devpilot-hook/bin/devpilot-hook`
	original := `hooks:
  on_session_open:
    - command: '"` + oldPath + `" hook hermes'
      timeout: 300
    - command: '"` + oldPath + `" hook hermes'
      timeout: 300
  pre_tool_call:
    - command: '"` + oldPath + `" hook hermes'
      timeout: 300
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	prof, ok := agent.Lookup("hermes")
	if !ok {
		t.Fatal("hermes profile missing")
	}
	exe := "/Users/eric/.local/share/devpilot-hook/bin/devpilot-hook"
	if _, err := mergeHermesConfig(path, prof, exe, config.ApprovalModePermissionRequest, true); err != nil {
		t.Fatalf("merge: %v", err)
	}

	data, _ := os.ReadFile(path)
	s := string(data)
	if strings.Contains(s, oldPath) {
		t.Fatalf("旧带引号条目未被清理:\n%s", s)
	}
	want := len(prof.Events) // merge 为档案全部事件各建一条(缺席事件补建)
	if got := strings.Count(s, "hook hermes"); got != want {
		t.Fatalf("新条目数 = %d, want %d:\n%s", got, want, s)
	}
	changed, err := mergeHermesConfig(path, prof, exe, config.ApprovalModePermissionRequest, true)
	if err != nil || changed {
		t.Fatalf("第二次应无变化: changed=%v err=%v", changed, err)
	}
}
