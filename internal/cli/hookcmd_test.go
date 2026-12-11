package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/config"
)

// newTestPaths 构造带配置与 token 的临时状态目录。
func newTestPaths(t *testing.T, port int) (config.Paths, string) {
	t.Helper()
	paths := config.NewPaths(t.TempDir())
	cfg := config.Default()
	cfg.DaemonID = "dd_test"
	cfg.GatewayPort = port
	if err := cfg.Save(paths); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("a", 64)
	if err := os.WriteFile(paths.TokenPath(), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return paths, token
}

func portOf(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestHookRelaysDecision(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hookSpecificOutput":{"hookEventName":"PermissionRequest"}}`))
	}))
	defer srv.Close()

	paths, token := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	code := runHook([]string{"--dir", paths.Dir, "claude"}, strings.NewReader(`{"session_id":"s1"}`), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("退出码 = %d，want 0", code)
	}
	if gotPath != "/v1/hook/claude" {
		t.Fatalf("路径 = %q", gotPath)
	}
	if gotAuth != "Bearer "+token {
		t.Fatalf("鉴权头 = %q", gotAuth)
	}
	if gotBody != `{"session_id":"s1"}` {
		t.Fatalf("请求体 = %q", gotBody)
	}
	if !strings.Contains(stdout.String(), "hookSpecificOutput") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestHookSilentOnNoDecision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		_, _ = w.Write([]byte(`{"kind":"decision"}`))
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	code := runHook([]string{"--dir", paths.Dir, "claude"}, strings.NewReader(`{}`), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("退出码 = %d", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("204 不应输出任何内容，得到 %q", stdout.String())
	}
}

func TestHookSilentWhenDaemonDown(t *testing.T) {
	// 先占一个端口再释放，使请求必然失败。
	srv := httptest.NewServer(http.NotFoundHandler())
	port := portOf(t, srv.URL)
	srv.Close()

	paths, _ := newTestPaths(t, port)
	var stdout, stderr bytes.Buffer
	code := runHook([]string{"--dir", paths.Dir, "claude"}, strings.NewReader(`{}`), &stdout, &stderr)

	if code != 0 {
		t.Fatalf("退出码 = %d", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("daemon 不在时不应输出，得到 %q", stdout.String())
	}
}

func TestHookIgnoresUnknownAgent(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	if code := runHook([]string{"--dir", paths.Dir, "other"}, strings.NewReader(`{}`), &stdout, &stderr); code != 0 {
		t.Fatalf("退出码 = %d", code)
	}
	if hits != 0 {
		t.Fatalf("未知 agent 不应请求网关，hits = %d", hits)
	}
}

func TestHookMissingConfigSilent(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runHook([]string{"--dir", dir, "codex"}, strings.NewReader(`{}`), &stdout, &stderr)
	if code != 0 || stdout.Len() != 0 {
		t.Fatalf("code=%d stdout=%q", code, stdout.String())
	}
}

func TestDoctorJSON(t *testing.T) {
	var statusHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			statusHits++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"queue_depth": 3, "pending_approvals": 1,
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	code := runDoctor([]string{"--dir", paths.Dir, "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("退出码 = %d, stderr=%s", code, stderr.String())
	}
	if statusHits != 1 {
		t.Fatalf("status 命中 %d 次", statusHits)
	}

	var report struct {
		OK     bool          `json:"ok"`
		Checks []checkResult `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("解析 JSON 失败: %v\n%s", err, stdout.String())
	}
	if !report.OK {
		t.Fatalf("期望 ok=true: %s", stdout.String())
	}
	byName := map[string]checkResult{}
	for _, c := range report.Checks {
		byName[c.Name] = c
	}
	if got := byName["gateway"]; got.Status != "ok" || !strings.Contains(got.Detail, "queue_depth=3") {
		t.Fatalf("gateway 检查 = %+v", got)
	}
	if got := byName["pairing"]; got.Status != "warn" {
		t.Fatalf("pairing 检查 = %+v", got)
	}
	// 未设置 RelayURL 时不应发起网络请求。
	if got := byName["relay"]; got.Status != "warn" {
		t.Fatalf("relay 检查 = %+v", got)
	}
}

func TestDoctorCorruptConfigFails(t *testing.T) {
	dir := t.TempDir()
	paths := config.NewPaths(dir)
	if err := os.WriteFile(paths.ConfigPath(), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runDoctor([]string{"--dir", dir}, &stdout, &stderr); code != 1 {
		t.Fatalf("退出码 = %d，want 1", code)
	}
	if !strings.Contains(stdout.String(), "config") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

// TestHookClientTimeoutDerivation 锁住超时派生关系:
// 客户端超时(+50)必须严格小于 install 写入的 hook timeout(+60),
// daemon 的空 204 才能先于 Agent 侧超时到达。
func TestHookClientTimeoutDerivation(t *testing.T) {
	cfg := config.Default()
	if cfg.ApprovalTimeout != config.DefaultApprovalTimeoutSeconds {
		t.Fatalf("默认等待窗 = %d, want %d", cfg.ApprovalTimeout, config.DefaultApprovalTimeoutSeconds)
	}
	if d := hookClientTimeout(cfg); d != time.Duration(cfg.ApprovalTimeout+50)*time.Second {
		t.Fatalf("默认派生 = %v", d)
	}

	cfg.ApprovalTimeout = 60 // 用户自定义短窗同样满足约束
	d := hookClientTimeout(cfg)
	installTimeout := time.Duration(cfg.ApprovalTimeout+60) * time.Second
	if d >= installTimeout {
		t.Fatalf("客户端超时 %v 必须小于 install timeout %v", d, installTimeout)
	}
}

// fakeTmux 在 PATH 前插一个记录调用次数的 tmux 桩,返回计数文件路径。
// 同时放宽探测超时:整套 -race 并行时 fork/exec 可能被 CPU 饿超过生产 2s 兜底。
func fakeTmux(t *testing.T) string {
	t.Helper()
	oldTimeout := tmuxProbeTimeout
	tmuxProbeTimeout = 10 * time.Second
	t.Cleanup(func() { tmuxProbeTimeout = oldTimeout })

	bin := t.TempDir()
	counter := filepath.Join(bin, "calls")
	script := filepath.Join(bin, "tmux")
	// 输出带空白,顺带验证 TrimSpace;会话名 + 窗口号同取(v0.3.1)。
	// 每次调用追加一行到计数文件。
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ' main 2 '\necho x >> "+counter+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "/tmp/tmux-501/default,123,0")
	return counter
}

func tmuxCalls(t *testing.T, counter string) int {
	t.Helper()
	data, err := os.ReadFile(counter)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(bytes.Split(data, []byte("\n"))) - 1
}

func TestHookTmuxHeaderInjected(t *testing.T) {
	counter := fakeTmux(t)
	var gotSession, gotWindow string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("X-DevPilot-Tmux-Session")
		gotWindow = r.Header.Get("X-DevPilot-Tmux-Window")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"s1","hook_event_name":"PermissionRequest"}`), &stdout, &stderr)

	if gotSession != "main" {
		t.Fatalf("tmux session header = %q, want main", gotSession)
	}
	if gotWindow != "2" {
		t.Fatalf("tmux window header = %q, want 2", gotWindow)
	}
	// 探测次数 1~2:有控制 tty 祖先时先 list-panes 锚定,桩无 tab 输出
	// 不命中再回落 display-message;无 tty 祖先时只走 display-message。
	// 合同是「有限次数」,两环境都不得越界。
	if n := tmuxCalls(t, counter); n < 1 || n > 2 {
		t.Fatalf("tmux 探测次数 = %d, want 1~2", n)
	}
}

// TestParseTmuxDisplay display-message 输出（"#S #{window_index} #{pane_id}"）：
// 行尾窗格 id 先摘掉再按会话名+窗口号解析；没有窗格段时与 parseTmuxInfo 等价。
func TestParseTmuxDisplay(t *testing.T) {
	cases := []struct {
		name    string
		line    string
		session string
		window  string
		pane    string
	}{
		{"带窗格 id", "0 0 %0", "0", "0", "%0"},
		{"会话名含空格 + 窗格 id", "my session 3 %12", "my session", "3", "%12"},
		{"旧 tmux 无窗格 id", " main 2 ", "main", "2", ""},
		// 形态不符的尾段走 parseTmuxInfo 既有规则：非数字尾段不算窗口号，
		// 余下保留为会话名。
		{"窗格段形态不符不摘", "main 2 %x", "main 2", "", ""},
		{"只有会话名与窗格 id 不摘", "%3", "%3", "", ""},
		{"空行", "", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTmuxDisplay(tc.line)
			if got.session != tc.session || got.window != tc.window || got.pane != tc.pane {
				t.Fatalf("parseTmuxDisplay(%q) = {%q %q %q}, want {%q %q %q}",
					tc.line, got.session, got.window, got.pane, tc.session, tc.window, tc.pane)
			}
		})
	}
}

// TestParseTmuxInfo 解析规则:会话名可含空格——行尾最后一个空格分隔
// token 为窗口号(全数字校验),其余全量保留。
func TestParseTmuxInfo(t *testing.T) {
	cases := []struct {
		name    string
		line    string
		session string
		window  string
	}{
		{"普通", "main 2", "main", "2"},
		{"会话名含空格", "my session 3", "my session", "3"},
		{"带首尾空白", "  dev session 12  ", "dev session", "12"},
		{"窗口非数字置空(余下段保留)", "main x", "main", ""},
		{"无 token 视作纯会话名", "solo", "solo", ""},
		{"空行", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTmuxInfo(tc.line)
			if got.session != tc.session || got.window != tc.window {
				t.Fatalf("parseTmuxInfo(%q) = {%q %q}, want {%q %q}",
					tc.line, got.session, got.window, tc.session, tc.window)
			}
		})
	}
}

// TestParsePaneList list-panes -a 输出按 pane tty 精确匹配:
// 会话名可含空格、行尾 token 为窗口号; tty 归一化(/dev/ 前缀、"?"/"??" 不算)。
func TestParsePaneList(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		tty     string
		session string
		window  string
	}{
		{"命中窗口0", "/dev/ttys019\tDevPilot\t0\ndev/null\n", "ttys019", "DevPilot", "0"},
		{"多行选对 pane", "/dev/ttys001\t0\t0\n/dev/ttys019\tmy work\t3\n/dev/ttys010\tDevPilot\t1\n", "ttys019", "my work", "3"},
		{"无 /dev 前缀也命中", "ttys011\tbug\t2\n", "ttys011", "bug", "2"},
		{"tty 不匹配落空", "/dev/ttys001\tmain\t5\n", "ttys999", "", ""},
		{"无 tty 行不算命中", "?\tmain\t5\n??\tmain\t6\n", "?", "", ""},
		{"窗口非数字置空会话保留", "/dev/ttys019\tmain\tx\n", "ttys019", "main", ""},
		{"缺字段行跳过", "onlytty\n", "onlytty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePaneList(tc.out, tc.tty)
			if got.session != tc.session || got.window != tc.window {
				t.Fatalf("parsePaneList(tty=%q) = {%q %q}, want {%q %q}",
					tc.tty, got.session, got.window, tc.session, tc.window)
			}
		})
	}
}

// TestHookTmuxPaneTTYPreferred 有控制 tty 的环境下,窗口号取 agent pane
// 真位置(list-panes 精确锚定),而非 display-message 回落的「会话当前
// 激活窗」。桩让两条路径输出不同窗口号,断言取的是 pane 那份。
func TestHookTmuxPaneTTYPreferred(t *testing.T) {
	tty := ancestorTTY()
	if tty == "" {
		t.Skip("测试进程自身无控制 tty(如 CI),tty 精确锚定无从验证")
	}

	bin := t.TempDir()
	script := filepath.Join(bin, "tmux")
	// list-panes:真 pane(ttys 命中本测试 tty,窗口 2)+ 两行 decoy;
	// display-message:激活窗回落,故意输出不同窗口号 9。
	// decoy 的 ttys 由真 tty 加字母后缀派生,绝不与本进程 tty 撞名——
	// 早期硬编码 ttys001/ttys010,测试跑在新终端的首个 pty(ttys001)时
	// 诱饵行与真行双重命中,parsePaneList 取到诱饵(2026-11-16 本机复现)。
	stub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf '/dev/" + tty + "A\\t0\\t0\\n/dev/" + tty + "\\tmain\\t2\\n/dev/" + tty + "B\\tmain\\t9\\n';;" +
		"*)echo ' main 9 ';;\nesac\n"
	if err := os.WriteFile(script, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "/tmp/tmux-501/default,123,0")

	var gotSession, gotWindow string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("X-DevPilot-Tmux-Session")
		gotWindow = r.Header.Get("X-DevPilot-Tmux-Window")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`), &stdout, &stderr)

	if gotSession != "main" {
		t.Fatalf("tmux session header = %q, want main", gotSession)
	}
	if gotWindow != "2" {
		t.Fatalf("tmux window header = %q, want 2(pane 真位置,非激活窗 9)", gotWindow)
	}
}

// TestHookTmuxProbeEventWhitelist 探测名单外的事件不探测:
// 高频工具 hook 不能被 tmux 服务端卡死拖累;Stop(回合结束 relay)
// 低频且收件箱路由需要,在名单内;AskUserQuestion 问题卡(2026-11-22
// 实锤)是唯一纯导航卡,Answer at Terminal 全靠坐标,任何审批模式都在
// 名单内;普通工具 PreToolUse 遥测保持名单外。
func TestHookTmuxProbeEventWhitelist(t *testing.T) {
	cases := []struct {
		name      string
		eventName string
		toolName  string
		mode      string // 空 = 默认 permission-request
		probe     bool
	}{
		{"permission_request 默认模式", "PermissionRequest", "", "", true},
		{"session_start 建会话锚点", "SessionStart", "", "", true},
		{"stop 回合结束 relay", "Stop", "", "", true},
		{"pre_tool_use 审批模式", "PreToolUse", "", string(config.ApprovalModePreToolUse), true},
		{"问题卡 permission_request 模式", "PreToolUse", "AskUserQuestion", "", true},
		{"问题卡 pre_tool_use 审批模式", "PreToolUse", "AskUserQuestion", string(config.ApprovalModePreToolUse), true},
		{"post_tool_use 不探测", "PostToolUse", "", "", false},
		{"pre_tool_use 非审批模式不探测", "PreToolUse", "", "", false},
		{"普通工具 pre_tool_use 遥测不探测", "PreToolUse", "Bash", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := fakeTmux(t)
			var session, window string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				session = r.Header.Get("X-DevPilot-Tmux-Session")
				window = r.Header.Get("X-DevPilot-Tmux-Window")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			paths, _ := newTestPaths(t, portOf(t, srv.URL))
			if tc.mode != "" {
				cfg := config.Default()
				cfg.GatewayPort = portOf(t, srv.URL)
				cfg.ApprovalMode = tc.mode
				if err := cfg.Save(paths); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			body := `{"session_id":"s1","hook_event_name":"` + tc.eventName + `"`
			if tc.toolName != "" {
				body += `,"tool_name":"` + tc.toolName + `"`
			}
			body += `}`
			runHook([]string{"--dir", paths.Dir, "claude"}, strings.NewReader(body), &stdout, &stderr)

			if tc.probe {
				if session != "main" {
					t.Fatalf("session header = %q, want main", session)
				}
				if window != "2" {
					t.Fatalf("window header = %q, want 2", window)
				}
			} else {
				if session != "" || window != "" {
					t.Fatalf("不应带 tmux header,得到 session=%q window=%q", session, window)
				}
				if n := tmuxCalls(t, counter); n != 0 {
					t.Fatalf("不应探测 tmux,实际 %d 次", n)
				}
			}
		})
	}
}

// TestHookTmuxEnvMissingStaysConservative 无 $TMUX(引擎被后台化/非 tmux
// 环境):绝不走 display-message——无身份时它报「最近活跃会话」,纯瞎猜;
// 只允许 cwd 深探锚(list-panes)。桩输出无 tab(探不出归属)→ 不带
// header,行为与旧「跳过探测」对外一致,但探测面已扩展。
func TestHookTmuxEnvMissingStaysConservative(t *testing.T) {
	counter := fakeTmux(t)
	t.Setenv("TMUX", "")
	// 显式给项目根:没有 $TMUX 时探测只剩 cwd/项目深探。若项目根为空,
	// 深探会直接短路,次数取决于本机有没有控制 tty(本地有、CI 无),用例
	// 就成了环境依赖。清掉环境变量,锚点只由 body 的 cwd 提供。
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header.Get("X-DevPilot-Tmux-Session")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"s1","hook_event_name":"PermissionRequest","cwd":"/tmp/devpilot-env-missing"}`), &stdout, &stderr)

	if header != "" {
		t.Fatalf("探不出归属不应带 header,得到 %q", header)
	}
	// list-panes(tty 锚或 cwd 深探)跑了;display-message 一次都不能有。
	// fakeTmux 的桩对所有子命令同输出,只能数总量:上限 2(tty 锚 + 深探),
	// display-message 若被调总量会到 3+。
	if n := tmuxCalls(t, counter); n < 1 || n > 2 {
		t.Fatalf("无 TMUX 探测次数 = %d, want 1~2(仅 list-panes)", n)
	}
}

// TestHookTmuxProjectProbeWhenEngineDetached 后台化引擎($TMUX 空、无 tty
// 祖先)的 cwd 深探:同项目 tmux pane 里跑着同 agent 的接入进程 → 按卡上
// 的 session/window 恢复归属;display-message 绝不被调。
func TestHookTmuxProjectProbeWhenEngineDetached(t *testing.T) {
	bin := t.TempDir()
	counter := filepath.Join(bin, "calls")
	tmuxStub := "#!/bin/sh\necho \"$*\" >> " + counter + "\n" +
		"case \"$*\" in\n" +
		"*list-panes*)" +
		"printf 'other\\t8\\t/elsewhere\\t1\\t1\\t99\\t99999\\n" +
		"1\\t2\\t/tmp/proj-x\\t1\\t1\\t50\\t4242\\n';;" +
		"*display-message*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	// ps 终验桩:全表形态——4242 = pane 外壳 zsh,孩子 4243 = claude
	// (子树命中路径);其余子树无 claude。
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4243    4242 claude\n" +
		"  99999       1 -zsh\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")

	var gotSession, gotWindow string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("X-DevPilot-Tmux-Session")
		gotWindow = r.Header.Get("X-DevPilot-Tmux-Window")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop","cwd":"/tmp/proj-x"}`),
		&stdout, &stderr)

	if gotSession != "1" {
		t.Fatalf("tmux session header = %q, want 1(cwd 深探命中)", gotSession)
	}
	if gotWindow != "2" {
		t.Fatalf("tmux window header = %q, want 2", gotWindow)
	}
	for _, line := range readLines(t, counter) {
		if strings.Contains(line, "display-message") {
			t.Fatalf("无 TMUX 绝不应走 display-message,实际调用 %q", line)
		}
	}
}

// TestHookTmuxProjectProbeSessionIDHit session id 精确归属:同项目两个
// pane 同分并列(旧收敛规则会放弃),但其中一个 pane 的子树跑着
// `claude attach <session id>` → 唯一命中,不再依赖权重猜。
func TestHookTmuxProjectProbeSessionIDHit(t *testing.T) {
	const sid = "cc07dd44-94e3-40d3-8e1a-5119769ecf6b"
	bin := t.TempDir()
	tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf '1\\t2\\t/tmp/proj-x\\t1\\t0\\t50\\t4242\\n" +
		"DevPilot\\t1\\t/tmp/proj-x\\t1\\t0\\t50\\t4244\\n';;" +
		"*display-message*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4243    4242 claude\n" +
		"  4244       1 -zsh\n" +
		"  4245    4244 claude attach " + sid + "\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")

	var gotSession, gotWindow string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("X-DevPilot-Tmux-Session")
		gotWindow = r.Header.Get("X-DevPilot-Tmux-Window")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"`+sid+`","hook_event_name":"Stop","cwd":"/tmp/proj-x"}`),
		&stdout, &stderr)

	if gotSession != "DevPilot" || gotWindow != "1" {
		t.Fatalf("session/window header = %q:%q, want DevPilot:1(session id 精确归属)", gotSession, gotWindow)
	}
}

// TestParsePaneListPaneID list-panes 第 4 列是窗格 id：命中行带上它；缺列
// 或形态不符时窗格为空，会话名/窗口号照常。
func TestParsePaneListPaneID(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		tty     string
		session string
		window  string
		pane    string
	}{
		{"带窗格 id", "/dev/ttys019\tmain\t2\t%7\n", "ttys019", "main", "2", "%7"},
		{"无窗格 id 列(旧输出)", "/dev/ttys019\tmain\t2\n", "ttys019", "main", "2", ""},
		{"窗格段形态不符", "/dev/ttys019\tmain\t2\tx7\n", "ttys019", "main", "2", ""},
		{"会话名含空格 + 窗格 id", "ttys004\tmy work\t0\t%0\n", "ttys004", "my work", "0", "%0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePaneList(tc.out, tc.tty)
			if got.session != tc.session || got.window != tc.window || got.pane != tc.pane {
				t.Fatalf("parsePaneList = {%q %q %q}, want {%q %q %q}",
					got.session, got.window, got.pane, tc.session, tc.window, tc.pane)
			}
		})
	}
}

// TestSameProjectPath cwd 预筛的路径规则：全等，或 pane 目录位于项目根之下
// （分量边界）；pane 目录是项目根的祖先不算（防上层目录的 claude 冒领）。
func TestSameProjectPath(t *testing.T) {
	cases := []struct {
		name    string
		pane    string
		project string
		want    bool
	}{
		{"全等", "/repo", "/repo", true},
		{"pane 在项目根的子目录", "/repo/packages/app", "/repo", true},
		{"macOS realpath 归一", "/private/repo/sub/", "/repo/sub", true},
		{"pane 是项目根的祖先不算", "/repo", "/repo/packages/app", false},
		{"分量前缀相同不算", "/repo-other", "/repo", false},
		{"无关目录", "/elsewhere", "/repo", false},
		{"空目标", "/repo", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameProjectPath(tc.pane, tc.project); got != tc.want {
				t.Fatalf("sameProjectPath(%q, %q) = %v, want %v", tc.pane, tc.project, got, tc.want)
			}
		})
	}
}

// TestParsePaneProjectRowsPaneAndSubdir 深探预筛带上窗格 id 列，并接受
// 「pane 目录在项目根之下」的命中（agent 从仓库子目录启动）。
func TestParsePaneProjectRowsPaneAndSubdir(t *testing.T) {
	out := "main\t2\t/repo/packages/app\t1\t1\t50\t4242\t%3\n" +
		"other\t0\t/elsewhere\t1\t1\t60\t9\t%9\n"
	rows := parsePaneProjectRows(out, "/repo")
	if len(rows) != 1 {
		t.Fatalf("候选数 = %d, want 1（只有项目根之下的 pane）: %+v", len(rows), rows)
	}
	if rows[0].info != (tmuxInfo{session: "main", window: "2", pane: "%3"}) {
		t.Fatalf("候选 = %+v, want main:2 pane %%3", rows[0].info)
	}
}

// TestHookTmuxPaneHeaderInjected 窗格 id 随会话名/窗口号一起经 header 透传。
func TestHookTmuxPaneHeaderInjected(t *testing.T) {
	bin := t.TempDir()
	stub := "#!/bin/sh\necho ' main 2 %7 '\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "/tmp/tmux-501/default,123,0")

	var session, window, pane string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session = r.Header.Get("X-DevPilot-Tmux-Session")
		window = r.Header.Get("X-DevPilot-Tmux-Window")
		pane = r.Header.Get("X-DevPilot-Tmux-Pane")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "claude"},
		strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`), &stdout, &stderr)

	// 有控制 tty 祖先时先走 list-panes（桩输出无 tab，不命中）再回落
	// display-message；两条路径都出同一个窗格 id。
	if session != "main" || window != "2" {
		t.Fatalf("session/window header = %q:%q, want main:2", session, window)
	}
	if pane != "%7" {
		t.Fatalf("tmux pane header = %q, want %%7", pane)
	}
}

// TestHookProjectDirHeaderInjected CLAUDE_PROJECT_DIR 随每个事件带给网关
// （标题与会话归属以它为准）；环境变量缺席时不带 header，网关回落 cwd。
func TestHookProjectDirHeaderInjected(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		project string
	}{
		{"在位", "/Users/eric/Desktop/DevPilot_App", "/Users/eric/Desktop/DevPilot_App"},
		{"带空白被修剪", "  /Users/eric/Desktop/DevPilot_App\t", "/Users/eric/Desktop/DevPilot_App"},
		{"缺席", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_PROJECT_DIR", tc.env)
			var project string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				project = r.Header.Get("X-DevPilot-Project-Dir")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			paths, _ := newTestPaths(t, portOf(t, srv.URL))
			var stdout, stderr bytes.Buffer
			runHook([]string{"--dir", paths.Dir, "claude"},
				strings.NewReader(`{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"Bash"}`),
				&stdout, &stderr)
			if project != tc.project {
				t.Fatalf("project dir header = %q, want %q", project, tc.project)
			}
		})
	}
}

// TestHookCwdDriftKeepsTmuxAnchor 2026-11-23 真机复刻：引擎后台化（$TMUX 空、
// 无 tty 祖先），agent 跑过 `cd 子目录` 之后 hook 输入的 cwd 已漂走。有
// CLAUDE_PROJECT_DIR 时深探仍按项目根命中 pane；没有它就只能回落漂移后的
// cwd、探不出归属（旧行为）。
func TestHookCwdDriftKeepsTmuxAnchor(t *testing.T) {
	driftedCwd := "/tmp/proj-root/packages/app"
	run := func(t *testing.T, projectDirEnv string) string {
		t.Helper()
		bin := t.TempDir()
		tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
			"*list-panes*)" +
			"printf '0\\t0\\t/tmp/proj-root\\t1\\t1\\t50\\t4242\\t%%0\\n';;\n" +
			"*)echo 'WRONG';;\nesac\n"
		if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
			t.Fatal(err)
		}
		psStub := "#!/bin/sh\ncat <<'EOF'\n  4242       1 -zsh\n  4243    4242 claude\nEOF\n"
		if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("TMUX", "")
		t.Setenv("CLAUDE_PROJECT_DIR", projectDirEnv)

		var session, window, pane, project string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session = r.Header.Get("X-DevPilot-Tmux-Session")
			window = r.Header.Get("X-DevPilot-Tmux-Window")
			pane = r.Header.Get("X-DevPilot-Tmux-Pane")
			project = r.Header.Get("X-DevPilot-Project-Dir")
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		paths, _ := newTestPaths(t, portOf(t, srv.URL))
		var stdout, stderr bytes.Buffer
		runHook([]string{"--dir", paths.Dir, "claude"},
			strings.NewReader(`{"session_id":"s1","hook_event_name":"PermissionRequest","cwd":"`+driftedCwd+`"}`),
			&stdout, &stderr)
		if project != projectDirEnv {
			t.Fatalf("project dir header = %q, want %q", project, projectDirEnv)
		}
		return session + ":" + window + ":" + pane
	}

	if got := run(t, "/tmp/proj-root"); got != "0:0:%0" {
		t.Fatalf("有 CLAUDE_PROJECT_DIR 时 cwd 漂移不得丢锚点，实际 session:window:pane = %q", got)
	}
	if got := run(t, ""); got != "::" {
		t.Fatalf("无 CLAUDE_PROJECT_DIR 且 cwd 已漂走时探不出归属（预期），实际 %q", got)
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

// TestParsePaneProjectRows cwd 预筛(纯函数):/private 归一、残缺行跳过、
// 窗口号非数字保留会话名、收敛字段落位。
func TestParsePaneProjectRows(t *testing.T) {
	cases := []struct {
		name string
		out  string
		cwd  string
		want []paneProjectRow
	}{
		{"单命中", "main\t2\t/tmp/p\t1\t1\t50\t4242\n", "/tmp/p",
			[]paneProjectRow{{info: tmuxInfo{session: "main", window: "2"}, active: true, attached: true, activity: 50, pid: "4242"}}},
		{"macOS realpath 归一", "main\t2\t/private/tmp/p/\t0\t0\t9\t1\n", "/tmp/p",
			[]paneProjectRow{{info: tmuxInfo{session: "main", window: "2"}, activity: 9, pid: "1"}}},
		{"cwd 不匹配不命中", "main\t2\t/elsewhere\t1\t1\t50\t7\n", "/tmp/p", nil},
		{"cwd 线索缺位不猜", "main\t2\t/tmp/p\t1\t1\t50\t7\n", "", nil},
		{"attached 零值判否", "main\t2\t/tmp/p\t0\t0\t50\t7\n", "/tmp/p",
			[]paneProjectRow{{info: tmuxInfo{session: "main", window: "2"}, activity: 50, pid: "7"}}},
		{"残缺行跳过其余照常", "garbage-no-tabs\ns\t1\t/tmp/p\t0\t0\t10\t3\n", "/tmp/p",
			[]paneProjectRow{{info: tmuxInfo{session: "s", window: "1"}, activity: 10, pid: "3"}}},
		{"窗口号非数字保留会话名", "s\txx\t/tmp/p\t1\t1\t50\t7\n", "/tmp/p",
			[]paneProjectRow{{info: tmuxInfo{session: "s"}, active: true, attached: true, activity: 50, pid: "7"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parsePaneProjectRows(tc.out, tc.cwd)
			if len(got) != len(tc.want) {
				t.Fatalf("候选数 = %d, want %d: %+v", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("候选[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestConvergePaneRows 收敛规则(纯函数):active > attached > activity
// 三级排序,仍并列放弃(错路由比缺线索糟)。
func TestConvergePaneRows(t *testing.T) {
	row := func(session, window string, active, attached bool, activity int64) paneProjectRow {
		return paneProjectRow{info: tmuxInfo{session: session, window: window}, active: active, attached: attached, activity: activity}
	}
	cases := []struct {
		name    string
		rows    []paneProjectRow
		session string
		window  string
	}{
		{"空候选放弃", nil, "", ""},
		{"单候选直取", []paneProjectRow{row("main", "2", false, false, 1)}, "main", "2"},
		{"active 胜 attached", []paneProjectRow{row("a", "0", false, true, 50), row("b", "3", true, false, 9)}, "b", "3"},
		{"attached 胜 activity", []paneProjectRow{row("a", "0", false, true, 99), row("b", "3", false, false, 50)}, "a", "0"},
		{"activity 决胜同分", []paneProjectRow{row("a", "0", false, true, 10), row("b", "3", false, true, 99)}, "b", "3"},
		{"全同分放弃", []paneProjectRow{row("a", "0", false, true, 50), row("b", "3", false, true, 50)}, "", ""},
		{"双 active 同 activity 并列放弃", []paneProjectRow{row("a", "0", true, true, 50), row("b", "3", true, true, 50)}, "", ""},
		{"三候选唯一最优", []paneProjectRow{row("x", "0", true, true, 10), row("y", "1", true, true, 99), row("z", "2", false, true, 500)}, "y", "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := convergePaneRows(tc.rows)
			if got.session != tc.session || got.window != tc.window {
				t.Fatalf("convergePaneRows = %+v, want session=%q window=%q", got, tc.session, tc.window)
			}
		})
	}
}

// TestPaneSubtreeMatch ps 子树终验:pane_pid 是外壳 zsh,agent 在后代;
// argv 全文含 session id = 本会话 attach 视图(最强);argv0 basename
// 精确等值,前缀子串不误中;短 session id 不参与 argv 匹配;限深 4 层。
func TestPaneSubtreeMatch(t *testing.T) {
	bin := t.TempDir()
	// 全表:100=外壳 zsh + 孩子 200 claude attach cc07dd44(session 命中);
	// 300 链式 zsh→login→zsh→claude --resume x(仅 agent);700 链深 5 越限;
	// 900=claude-router 前缀子串;99=zombie。
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  100     1 -zsh\n" +
		"  200   100 claude attach cc07dd44-94e3-40d3-8e1a-5119769ecf6b\n" +
		"  300     1 -zsh\n" +
		"  400   300 login -fp eric\n" +
		"  500   400 -zsh\n" +
		"  600   500 claude --resume x\n" +
		"  700     1 -zsh\n" +
		"  705   700 a\n" +
		"  710   705 b\n" +
		"  715   710 c\n" +
		"  720   715 d\n" +
		"  725   720 claude\n" +
		"  900     1 claude-router serve\n" +
		"   99     1 (zombie)\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	for _, tc := range []struct {
		pid, agent, sessionID string
		want                  subtreeMatch
		note                  string
	}{
		{"100", "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", subtreeSession, "argv 含 session id = attach 视图"},
		{"300", "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", subtreeAgent, "agent 在但无会话证据"},
		{"300", "claude", "", subtreeAgent, "session id 缺位降级 agent 判定"},
		{"300", "claude", "s1", subtreeAgent, "短串不参与 argv 匹配(防误撞)"},
		{"700", "claude", "", subtreeNone, "深 5 越限"},
		{"900", "claude", "", subtreeNone, "根自身前缀子串不误中"},
		{"99", "claude", "", subtreeNone, "zombie 无 argv0"},
		{"4242", "claude", "", subtreeNone, "表外 pid 淘汰"},
		{"", "claude", "", subtreeNone, "pid 缺位"},
		{"abc", "claude", "", subtreeNone, "非数字 pid"},
	} {
		prof, ok := agent.Lookup(tc.agent)
		if !ok {
			t.Fatalf("档案缺位: %s", tc.agent)
		}
		if got := paneSubtreeMatch(ctx, tc.pid, prof, tc.sessionID); got != tc.want {
			t.Fatalf("%s: paneSubtreeMatch(%q,%q) = %v, want %v", tc.note, tc.pid, tc.sessionID, got, tc.want)
		}
	}
}

// --- pane 标题精锚(2026-12-10):引擎后台化的 Claude 会话定位 ---

// writeTranscript 落一份含标题记录的假 transcript,返回路径。
func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// bgPaneStubs 是「引擎后台化」形态的 tmux/ps 桩:两个同项目 pane,pane 里
// 只有 zsh→claude bg-spare 子树(argv 无 session id,现有 argv 精锚打不中),
// 标题各不相同。activities 用参数控制(同分并列 / 分出胜负)。
func bgPaneStubs(t *testing.T, activityA, activityB string, titleA, titleB string) {
	t.Helper()
	// 放宽探测超时(同 fakeTmux 的理由):首次 fork/exec 在 -race 整套并行
	// 时可能被 CPU 饿超过生产 2s 兜底,ctx 到期探测直接落空 → 偶发 flake。
	oldTimeout := tmuxProbeTimeout
	tmuxProbeTimeout = 10 * time.Second
	t.Cleanup(func() { tmuxProbeTimeout = oldTimeout })
	bin := t.TempDir()
	tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf 'alpha\\t0\\t/tmp/proj-x\\t1\\t1\\t" + activityA + "\\t4242\\t%%0\\t" + titleA + "\\n" +
		"beta\\t0\\t/tmp/proj-x\\t1\\t1\\t" + activityB + "\\t4244\\t%%1\\t" + titleB + "\\n';;" +
		"*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4243    4242 claude bg-spare --bg-spare /tmp/cc-daemon-501/d848199c/spare/d4ca5da3.claim.sock\n" +
		"  4244       1 -zsh\n" +
		"  4245    4244 claude bg-spare --bg-spare /tmp/cc-daemon-501/d848199c/spare/e4ee7412.claim.sock\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
}

// hookStopPost 以 Stop 事件跑一遍 runHook,抓回 tmux 相关 header。agent 为空
// 按 claude 处理。
func hookStopPost(t *testing.T, agent, sessionID, transcriptPath string) (session, window, pane, guess string) {
	t.Helper()
	if agent == "" {
		agent = "claude"
	}
	var sessionH, windowH, paneH, guessH string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionH = r.Header.Get("X-DevPilot-Tmux-Session")
		windowH = r.Header.Get("X-DevPilot-Tmux-Window")
		paneH = r.Header.Get("X-DevPilot-Tmux-Pane")
		guessH = r.Header.Get("X-DevPilot-Tmux-Guess")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	body := `{"session_id":"` + sessionID + `","hook_event_name":"Stop","cwd":"/tmp/proj-x"`
	if transcriptPath != "" {
		body += `,"transcript_path":"` + transcriptPath + `"`
	}
	body += `}`
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, agent}, strings.NewReader(body), &stdout, &stderr)
	return sessionH, windowH, paneH, guessH
}

// TestHookTmuxTitleAnchorBgWorker 引擎后台化(claude bg,argv 无 session id)
// 的会话靠 pane 标题精锚:pane 标题(= Claude Code 写的会话标题)与 transcript
// 里最后一条标题记录唯一相等 → 直接命中该 pane,且不带 guess 标记(确凿证据)。
func TestHookTmuxTitleAnchorBgWorker(t *testing.T) {
	bgPaneStubs(t, "50", "50", "Alpha card", "Beta card")
	transcript := writeTranscript(t,
		`{"type":"ai-title","aiTitle":"Alpha card","sessionId":"aaa"}`,
		`{"type":"some-record","data":"filler"}`,
		`{"type":"ai-title","aiTitle":"Beta card","sessionId":"bbb"}`)
	session, window, pane, guess := hookStopPost(t, "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", transcript)
	if session != "beta" || window != "0" || pane != "%1" {
		t.Fatalf("session/window/pane = %q/%q/%q, want beta/0/%%1(标题精锚)", session, window, pane)
	}
	if guess != "" {
		t.Fatalf("标题精锚是确凿证据,不应带 guess 标记")
	}
}

// TestHookTmuxTitleAnchorAgentNameFallback transcript 只有 agent-name 记录
// (无 ai-title)时同样精锚。
func TestHookTmuxTitleAnchorAgentNameFallback(t *testing.T) {
	bgPaneStubs(t, "50", "50", "Alpha card", "Beta card")
	transcript := writeTranscript(t, `{"type":"agent-name","agentName":"Beta card","sessionId":"bbb"}`)
	session, _, _, guess := hookStopPost(t, "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", transcript)
	if session != "beta" {
		t.Fatalf("session = %q, want beta(agent-name 回落)", session)
	}
	if guess != "" {
		t.Fatalf("不应带 guess 标记")
	}
}

// TestHookTmuxTitleAnchorAmbiguous 两个 pane 标题相同 → 证据不唯一,回落
// 推断级;同分并列时推断级也放弃 → 不带任何 tmux header。
func TestHookTmuxTitleAnchorAmbiguous(t *testing.T) {
	bgPaneStubs(t, "50", "50", "Same card", "Same card")
	transcript := writeTranscript(t, `{"type":"ai-title","aiTitle":"Same card","sessionId":"aaa"}`)
	session, _, _, guess := hookStopPost(t, "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", transcript)
	if session != "" || guess != "" {
		t.Fatalf("session/guess = %q/%q, want 都为空(标题并列 + 推断并列,放弃)", session, guess)
	}
}

// TestHookTmuxTitleAnchorNeedsSubtreeAgent 标题命中的 pane 子树里没有 agent
// 进程时不得采纳(ps 终验在前);另一 pane 有 agent 但标题不符 → 只剩单候选,
// 走推断级(带 guess 标记)。
func TestHookTmuxTitleAnchorNeedsSubtreeAgent(t *testing.T) {
	oldTimeout := tmuxProbeTimeout
	tmuxProbeTimeout = 10 * time.Second
	t.Cleanup(func() { tmuxProbeTimeout = oldTimeout })
	bin := t.TempDir()
	tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf 'alpha\\t0\\t/tmp/proj-x\\t1\\t1\\t50\\t4242\\t%%0\\tAlpha card\\n" +
		"beta\\t0\\t/tmp/proj-x\\t1\\t1\\t99\\t4244\\t%%1\\tBeta card\\n';;" +
		"*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	// 4242(标题命中 pane)子树无 agent;4244 有 claude。
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4244       1 -zsh\n" +
		"  4245    4244 claude bg-spare --bg-spare /tmp/cc.sock\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")

	transcript := writeTranscript(t, `{"type":"ai-title","aiTitle":"Alpha card","sessionId":"aaa"}`)
	session, _, _, guess := hookStopPost(t, "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", transcript)
	if session != "beta" {
		t.Fatalf("session = %q, want beta(无 agent 子树的标题命中不采纳,回落推断)", session)
	}
	if guess == "" {
		t.Fatalf("推断级结果应带 guess 标记")
	}
}

// TestHookTmuxGuessHeaderOnConverge 无标题证据(transcript_path 缺席)时走
// 原推断级收敛:header 照带,但必须带 guess 标记——daemon 据此不覆盖已有锚点。
func TestHookTmuxGuessHeaderOnConverge(t *testing.T) {
	bgPaneStubs(t, "50", "99", "Alpha card", "Beta card")
	session, _, pane, guess := hookStopPost(t, "claude", "cc07dd44-94e3-40d3-8e1a-5119769ecf6b", "")
	if session != "beta" || pane != "%1" {
		t.Fatalf("session/pane = %q/%q, want beta/%%1(activity 决胜)", session, pane)
	}
	if guess != "1" {
		t.Fatalf("推断级结果应带 guess=1 标记,实际 %q", guess)
	}
}

// TestHookTmuxTitleAnchorClaudeOnly 标题证据仅对 claude 生效:codex 的
// transcript 没有这套记录,即使 pane 标题碰巧相同也不采纳(回落推断级)。
func TestHookTmuxTitleAnchorClaudeOnly(t *testing.T) {
	oldTimeout := tmuxProbeTimeout
	tmuxProbeTimeout = 10 * time.Second
	t.Cleanup(func() { tmuxProbeTimeout = oldTimeout })
	bin := t.TempDir()
	tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf 'alpha\\t0\\t/tmp/proj-x\\t1\\t1\\t50\\t4242\\t%%0\\tAlpha card\\n" +
		"beta\\t0\\t/tmp/proj-x\\t1\\t1\\t99\\t4244\\t%%1\\tBeta card\\n';;" +
		"*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4243    4242 codex\n" +
		"  4244       1 -zsh\n" +
		"  4245    4244 codex\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")

	transcript := writeTranscript(t, `{"type":"ai-title","aiTitle":"Beta card","sessionId":"bbb"}`)
	var session, guess string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session = r.Header.Get("X-DevPilot-Tmux-Session")
		guess = r.Header.Get("X-DevPilot-Tmux-Guess")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	paths, _ := newTestPaths(t, portOf(t, srv.URL))
	body := `{"session_id":"cc07dd44-94e3-40d3-8e1a-5119769ecf6b","hook_event_name":"Stop","cwd":"/tmp/proj-x","transcript_path":"` + transcript + `"}`
	var stdout, stderr bytes.Buffer
	runHook([]string{"--dir", paths.Dir, "codex"}, strings.NewReader(body), &stdout, &stderr)
	if session != "beta" || guess != "1" {
		t.Fatalf("session/guess = %q/%q, want beta/1(codex 不吃标题证据,走推断级)", session, guess)
	}
}

// TestNormalizePaneTitle pane 标题归一:剥行首装饰字符(含旋转指示符字形
// 变体)后比较。
func TestNormalizePaneTitle(t *testing.T) {
	cases := []struct{ in, want string }{
		{"固定UDP端口绕过relay方案", "固定UDP端口绕过relay方案"},
		{"✳ Toast对齐", "Toast对齐"},
		{"✻ Toast对齐", "Toast对齐"},
		{"· star", "star"},
		{"  ✳ spaced  ", "spaced"},
		{"[bracketed]", "bracketed]"},
		{"", ""},
		{"   ", ""},
		{"···", ""},
	}
	for _, tc := range cases {
		if got := normalizePaneTitle(tc.in); got != tc.want {
			t.Fatalf("normalizePaneTitle(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSessionDisplayTitles transcript 标题提取:最后一条记录为准、损坏行
// 跳过、agent-name 回落、去重保序;文件缺失返回空。
func TestSessionDisplayTitles(t *testing.T) {
	p := writeTranscript(t,
		`{"type":"ai-title","aiTitle":"old title","sessionId":"a"}`,
		`not json at all`,
		`{"type":"ai-title","aiTitle":"","sessionId":"b"}`,
		`{"type":"agent-name","agentName":"named","sessionId":"c"}`,
		`{"type":"ai-title","aiTitle":"new title","sessionId":"d"}`,
		`{"type":"agent-name","agentName":"new title","sessionId":"e"}`)
	got := sessionDisplayTitles(p)
	if len(got) != 1 || got[0] != "new title" {
		t.Fatalf("titles = %q, want [new title](最后一条为准,同值去重)", got)
	}

	p2 := writeTranscript(t, `{"type":"agent-name","agentName":"only agent","sessionId":"x"}`)
	got2 := sessionDisplayTitles(p2)
	if len(got2) != 1 || got2[0] != "only agent" {
		t.Fatalf("titles = %q, want [only agent]", got2)
	}

	if got := sessionDisplayTitles(filepath.Join(t.TempDir(), "missing.jsonl")); got != nil {
		t.Fatalf("缺失文件应返回 nil,实际 %q", got)
	}
}

// TestParsePaneProjectRowsTitle 第 9 列 pane 标题随行解析;老 8 列输出
// (无标题列)照常工作,标题为空。
func TestParsePaneProjectRowsTitle(t *testing.T) {
	nine := "main\t2\t/tmp/p\t1\t1\t50\t4242\t%3\t✳ My card\n"
	rows := parsePaneProjectRows(nine, "/tmp/p")
	if len(rows) != 1 {
		t.Fatalf("候选数 = %d, want 1", len(rows))
	}
	if rows[0].title != "✳ My card" || rows[0].info.pane != "%3" {
		t.Fatalf("9 列解析 = %+v", rows[0])
	}
	eight := "main\t2\t/tmp/p\t1\t1\t50\t4242\t%3\n"
	rows = parsePaneProjectRows(eight, "/tmp/p")
	if len(rows) != 1 || rows[0].title != "" {
		t.Fatalf("8 列兼容解析 = %+v, want title 空", rows)
	}
}

// TestPaneByTitle 纯函数:唯一命中才采纳(exact 全等 / substring 子串两模式);
// 零命中 / 多命中 / 空标题不猜。
func TestPaneByTitle(t *testing.T) {
	row := func(session, title string) paneProjectRow {
		return paneProjectRow{info: tmuxInfo{session: session}, title: title}
	}
	rows := []paneProjectRow{row("alpha", "✳ A card"), row("beta", "B card")}
	if hit, ok := paneByTitle(rows, []string{"A card"}, false); !ok || hit.info.session != "alpha" {
		t.Fatalf("全等唯一命中 = %+v %v, want alpha", hit, ok)
	}
	if _, ok := paneByTitle(rows, []string{"nope"}, false); ok {
		t.Fatalf("零命中不应命中")
	}
	if _, ok := paneByTitle([]paneProjectRow{row("a", "same"), row("b", "same")}, []string{"same"}, false); ok {
		t.Fatalf("多命中不应命中")
	}
	if _, ok := paneByTitle([]paneProjectRow{row("a", "")}, []string{""}, false); ok {
		t.Fatalf("空标题不参与匹配")
	}

	// 子串模式(codex:pane_title 是「名字 | 项目」组合串)。
	composed := []paneProjectRow{row("alpha", "A card | proj"), row("beta", "B card | proj")}
	if hit, ok := paneByTitle(composed, []string{"A card"}, true); !ok || hit.info.session != "alpha" {
		t.Fatalf("子串唯一命中 = %+v %v, want alpha", hit, ok)
	}
	if _, ok := paneByTitle(composed, []string{"card"}, true); ok {
		t.Fatalf("子串多命中不应命中(两个标题都含 card)")
	}
	if _, ok := paneByTitle(composed, []string{"C card"}, false); ok {
		t.Fatalf("全等模式不应用子串命中")
	}
	if _, ok := paneByTitle(composed, []string{"zzz"}, true); ok {
		t.Fatalf("子串零命中不应命中")
	}
}

// TestCodexThreadName codex 会话索引查询:按 id 取 thread_name,同 id 多行
// 以最后一条为准;损坏行跳过、缺文件返回空、CODEX_HOME 路径生效。
func TestCodexThreadName(t *testing.T) {
	dir := t.TempDir()
	oldPath := codexIndexPath
	codexIndexPath = func() string { return filepath.Join(dir, "session_index.jsonl") }
	t.Cleanup(func() { codexIndexPath = oldPath })

	index := "" +
		`{"id":"aaa","thread_name":"old name","updated_at":"1"}` + "\n" +
		`garbage line` + "\n" +
		`{"id":"bbb","thread_name":" Beta card ","updated_at":"2"}` + "\n" +
		`{"id":"aaa","thread_name":"new name","updated_at":"3"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "session_index.jsonl"), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := codexThreadName("aaa"); got != "new name" {
		t.Fatalf("thread_name = %q, want new name(最后一条为准)", got)
	}
	if got := codexThreadName("bbb"); got != " Beta card " {
		t.Fatalf("thread_name = %q, want 原值(归一交给匹配端)", got)
	}
	if got := codexThreadName("missing"); got != "" {
		t.Fatalf("未知 id 应返回空,实际 %q", got)
	}
	if got := codexThreadName(""); got != "" {
		t.Fatalf("空 id 应返回空,实际 %q", got)
	}
	codexIndexPath = func() string { return filepath.Join(dir, "missing.jsonl") }
	if got := codexThreadName("aaa"); got != "" {
		t.Fatalf("缺文件应返回空,实际 %q", got)
	}
}

// TestLiveTmuxPaneByProject 是 opt-in 真环境用例(DEVPILOT_HOOK_LIVE_TMUX=1,
// 只读:tmux list-panes + ps + 读 transcript):对本机 ~/.claude/projects 下
// 指定项目目录的每个会话跑真实 paneByProject,断言返回的 tmux 会话名都真实
// 存在,并打印「会话 → pane」映射供人工核对(2026-12-10 后台会话锚点修复的
// 真机验证入口)。用法:
//
//	DEVPILOT_HOOK_LIVE_TMUX=1 \
//	DEVPILOT_HOOK_LIVE_PROJECT=/Users/eric/Desktop/DevPilot_App \
//	GOWORK=off go test ./internal/cli -run TestLiveTmuxPaneByProject -v
func TestLiveTmuxPaneByProject(t *testing.T) {
	if os.Getenv("DEVPILOT_HOOK_LIVE_TMUX") == "" {
		t.Skip("需 DEVPILOT_HOOK_LIVE_TMUX=1(真环境只读探测)")
	}
	project := os.Getenv("DEVPILOT_HOOK_LIVE_PROJECT")
	if project == "" {
		t.Skip("需 DEVPILOT_HOOK_LIVE_PROJECT=<项目根>")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".claude", "projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	found := 0
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, dir.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			sid := strings.TrimSuffix(name, ".jsonl")
			if len(sid) < 8 {
				continue
			}
			path := filepath.Join(root, dir.Name(), name)
			info := paneByProject(ctx, project, "claude", sid, path)
			if info.session == "" {
				continue
			}
			found++
			guessMark := ""
			if info.guessed {
				guessMark = " (guess)"
			}
			t.Logf("%s → session=%q window=%q pane=%q%s", sid[:8], info.session, info.window, info.pane, guessMark)
			// 返回的会话名必须真实存在(list-panes 全集),防止解析漂移。
			out, err := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output()
			if err != nil {
				t.Fatalf("tmux list-sessions: %v", err)
			}
			if !slices.Contains(strings.Split(strings.TrimSpace(string(out)), "\n"), info.session) {
				t.Fatalf("探到的会话名 %q 不在 list-sessions 输出里", info.session)
			}
		}
	}
	if found == 0 {
		t.Log("本机当前没有可归属的同项目 pane(可能都探空)——人工核对 tmux 状态")
	}

	// codex 段:session_index.jsonl 里每个 thread 跑一遍真实 paneByProject。
	// 索引不带 cwd,跨项目会话会被 cwd 预筛自然跳过。
	home, err = os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	indexData, err := os.ReadFile(filepath.Join(home, ".codex", "session_index.jsonl"))
	if err != nil {
		t.Log("无 codex 会话索引,跳过 codex 段:", err)
		return
	}
	for line := range strings.SplitSeq(string(indexData), "\n") {
		var rec struct {
			ID         string `json:"id"`
			ThreadName string `json:"thread_name"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil || rec.ID == "" || len(rec.ID) < 8 {
			continue
		}
		info := paneByProject(ctx, project, "codex", rec.ID, "")
		if info.session == "" {
			continue
		}
		found++
		guessMark := ""
		if info.guessed {
			guessMark = " (guess)"
		}
		t.Logf("codex %s (%s) → session=%q window=%q pane=%q%s",
			rec.ID[:8], rec.ThreadName, info.session, info.window, info.pane, guessMark)
		out, err := exec.Command("tmux", "list-sessions", "-F", "#{session_name}").Output()
		if err != nil {
			t.Fatalf("tmux list-sessions: %v", err)
		}
		if !slices.Contains(strings.Split(strings.TrimSpace(string(out)), "\n"), info.session) {
			t.Fatalf("探到的 codex 会话名 %q 不在 list-sessions 输出里", info.session)
		}
	}
}

// codexPaneStubs 是 codex 后台化形态的 tmux/ps 桩:两个同项目 pane,pane 里
// 跑 zsh→codex 子树(argv 无 session id),标题为「会话名 | 项目」组合串。
func codexPaneStubs(t *testing.T, titleA, titleB, activityA, activityB string) {
	t.Helper()
	// 放宽探测超时(同 fakeTmux):fork/exec 冷启动在负载下会超生产 2s 兜底。
	oldTimeout := tmuxProbeTimeout
	tmuxProbeTimeout = 10 * time.Second
	t.Cleanup(func() { tmuxProbeTimeout = oldTimeout })
	bin := t.TempDir()
	tmuxStub := "#!/bin/sh\ncase \"$*\" in\n" +
		"*list-panes*)" +
		"printf 'alpha\\t0\\t/tmp/proj-x\\t1\\t1\\t" + activityA + "\\t4242\\t%%0\\t" + titleA + "\\n" +
		"beta\\t0\\t/tmp/proj-x\\t1\\t1\\t" + activityB + "\\t4244\\t%%1\\t" + titleB + "\\n';;" +
		"*)echo 'WRONG 9';;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(tmuxStub), 0o755); err != nil {
		t.Fatal(err)
	}
	psStub := "#!/bin/sh\ncat <<'EOF'\n" +
		"  4242       1 -zsh\n" +
		"  4243    4242 codex agents\n" +
		"  4244       1 -zsh\n" +
		"  4245    4244 codex resume 01a2650d\n" +
		"EOF\n"
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte(psStub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMUX", "")
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	t.Setenv("CODEX_PROJECT_DIR", "")
}

// writeCodexIndex 落一份 codex 会话索引,并把 codexIndexPath 指过去。
func writeCodexIndex(t *testing.T, lines ...string) {
	t.Helper()
	dir := t.TempDir()
	oldPath := codexIndexPath
	codexIndexPath = func() string { return filepath.Join(dir, "session_index.jsonl") }
	t.Cleanup(func() { codexIndexPath = oldPath })
	if err := os.WriteFile(filepath.Join(dir, "session_index.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestHookTmuxTitleAnchorCodex codex 后台化会话标题精锚:session_index 的
// thread_name ⊂ pane_title(「名字 | 项目」组合串)唯一命中即确定性归属,
// 不带 guess 标记。
func TestHookTmuxTitleAnchorCodex(t *testing.T) {
	codexPaneStubs(t, "回复收到 | proj-x", "别的会话 | proj-x", "50", "50")
	writeCodexIndex(t, `{"id":"01a2650d-96d0-7812-a80a-7f3d9fd4e39b","thread_name":"回复收到","updated_at":"1"}`)
	session, window, pane, guess := hookStopPost(t, "codex", "01a2650d-96d0-7812-a80a-7f3d9fd4e39b", "")
	if session != "alpha" || window != "0" || pane != "%0" {
		t.Fatalf("session/window/pane = %q/%q/%q, want alpha/0/%%0(codex 标题精锚)", session, window, pane)
	}
	if guess != "" {
		t.Fatalf("标题精锚是确凿证据,不应带 guess 标记")
	}
}

// TestHookTmuxTitleAnchorCodexAmbiguous 两个 pane 标题都含同名 → 证据不唯一,
// 回落推断级;同分并列时放弃 → 不带任何 header。
func TestHookTmuxTitleAnchorCodexAmbiguous(t *testing.T) {
	codexPaneStubs(t, "回复收到 | proj-x", "回复收到续 | proj-x", "50", "50")
	writeCodexIndex(t, `{"id":"01a2650d-96d0-7812-a80a-7f3d9fd4e39b","thread_name":"回复收到","updated_at":"1"}`)
	session, _, _, guess := hookStopPost(t, "codex", "01a2650d-96d0-7812-a80a-7f3d9fd4e39b", "")
	if session != "" || guess != "" {
		t.Fatalf("session/guess = %q/%q, want 都为空(子串多命中 + 推断并列,放弃)", session, guess)
	}
}

// TestHookTmuxTitleAnchorCodexUnnamed index 里查无此 id(命名前窗口期/老会话)
// → 无标题证据,走推断级(带 guess 标记)。
func TestHookTmuxTitleAnchorCodexUnnamed(t *testing.T) {
	codexPaneStubs(t, "proj-x", "别的会话 | proj-x", "50", "99")
	writeCodexIndex(t, `{"id":"someone-else","thread_name":"别人的会话","updated_at":"1"}`)
	session, _, _, guess := hookStopPost(t, "codex", "01a2650d-96d0-7812-a80a-7f3d9fd4e39b", "")
	if session != "beta" {
		t.Fatalf("session = %q, want beta(查无名字回落推断级)", session)
	}
	if guess != "1" {
		t.Fatalf("推断级结果应带 guess=1 标记,实际 %q", guess)
	}
}
