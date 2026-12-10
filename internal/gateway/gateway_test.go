package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/agent"
	"github.com/devpilot-app/hook/internal/agent/claude"
	"github.com/devpilot-app/hook/internal/agent/opencode"
	"github.com/devpilot-app/hook/internal/config"
	"github.com/devpilot-app/hook/internal/event"
	"github.com/devpilot-app/hook/internal/queue"
)

const testToken = "0123456789abcdef0123456789abcdef"

type fakePublisher struct {
	mu     sync.Mutex
	events []wire.Envelope
	ch     chan wire.Envelope
}

func (f *fakePublisher) Publish(_ context.Context, env wire.Envelope) error {
	f.mu.Lock()
	f.events = append(f.events, env)
	f.mu.Unlock()
	select {
	case f.ch <- env:
	default:
	}
	return nil
}

func (f *fakePublisher) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// eventsOfType 返回已上行事件中指定类型的快照。
func (f *fakePublisher) eventsOfType(typ wire.EventType) []wire.Envelope {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []wire.Envelope
	for _, env := range f.events {
		if env.Type == typ {
			out = append(out, env)
		}
	}
	return out
}

type testEnv struct {
	server  *Server
	http    *httptest.Server
	pub     *fakePublisher
	wal     *queue.WAL
	reg     *event.Registry
	timeout time.Duration
}

func newTestEnv(t *testing.T, timeout time.Duration, interval time.Duration) *testEnv {
	return newTestEnvOpts(t, timeout, interval, nil)
}

// newTestEnvOpts 允许覆盖额外 Params(HostInfo / Now 等新依赖)。
func newTestEnvOpts(t *testing.T, timeout time.Duration, interval time.Duration, extra func(*Params)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	wal, err := queue.Open(filepath.Join(dir, "queue.wal"), queue.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wal.Close() })

	pub := &fakePublisher{ch: make(chan wire.Envelope, 32)}
	reg := event.NewRegistry()
	p := Params{
		Addr:              "127.0.0.1:0",
		Token:             testToken,
		DaemonID:          "dd_test",
		ApprovalTimeout:   timeout,
		ToolEventInterval: interval,
		ApprovalMode:      config.ApprovalModePermissionRequest,
		Adapters:          map[wire.Agent]agent.Adapter{wire.AgentClaude: claude.Adapter{}},
		Registry:          reg,
		WAL:               wal,
		Publisher:         pub,
	}
	if extra != nil {
		extra(&p)
	}
	srv, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{server: srv, http: ts, pub: pub, wal: wal, reg: reg, timeout: timeout}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hooks", "claude", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type reqOpts struct {
	token      string
	origin     string
	host       string
	agent      string
	body       []byte
	method     string
	path       string
	noBody     bool
	tmux       string
	tmuxWin    string
	tmuxPane   string
	tmuxGuess  string
	projectDir string
}

func (e *testEnv) do(t *testing.T, o reqOpts) (*http.Response, []byte) {
	t.Helper()
	if o.method == "" {
		o.method = http.MethodPost
	}
	if o.path == "" {
		o.path = "/v1/hook/" + o.agent
	}
	var body io.Reader
	if !o.noBody {
		body = bytes.NewReader(o.body)
	}
	req, err := http.NewRequest(o.method, e.http.URL+o.path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = o.host
	if req.Host == "" {
		req.Host = "127.0.0.1:24543"
	}
	if o.token != "" {
		req.Header.Set("Authorization", "Bearer "+o.token)
	}
	if o.origin != "" {
		req.Header.Set("Origin", o.origin)
	}
	if o.tmux != "" {
		req.Header.Set("X-DevPilot-Tmux-Session", o.tmux)
	}
	if o.tmuxWin != "" {
		req.Header.Set("X-DevPilot-Tmux-Window", o.tmuxWin)
	}
	if o.tmuxPane != "" {
		req.Header.Set("X-DevPilot-Tmux-Pane", o.tmuxPane)
	}
	if o.tmuxGuess != "" {
		req.Header.Set("X-DevPilot-Tmux-Guess", o.tmuxGuess)
	}
	if o.projectDir != "" {
		req.Header.Set("X-DevPilot-Project-Dir", o.projectDir)
	}
	resp, err := e.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

func TestAuthAndOrigin(t *testing.T) {
	e := newTestEnv(t, 2*time.Second, 0)

	resp, _ := e.do(t, reqOpts{path: "/v1/status", method: http.MethodGet, noBody: true})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401，实际 %d", resp.StatusCode)
	}

	resp, _ = e.do(t, reqOpts{path: "/v1/status", method: http.MethodGet, noBody: true, token: "wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("错误 token 应 401，实际 %d", resp.StatusCode)
	}

	resp, _ = e.do(t, reqOpts{path: "/v1/status", method: http.MethodGet, noBody: true, token: testToken, origin: "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("带 Origin 应 403，实际 %d", resp.StatusCode)
	}

	resp, _ = e.do(t, reqOpts{path: "/v1/status", method: http.MethodGet, noBody: true, token: testToken, host: "evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("非回环 Host 应 403，实际 %d", resp.StatusCode)
	}

	resp, data := e.do(t, reqOpts{path: "/v1/status", method: http.MethodGet, noBody: true, token: testToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法请求失败: %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "dd_test") {
		t.Fatalf("状态内容不符: %s", data)
	}
}

// 遥测三类停报(2026-12-04):tool_running 不入 WAL、不上行;本地应答链路
// (204 给 agent)不受影响。
func TestNonApprovalEventDropped(t *testing.T) {
	e := newTestEnv(t, 2*time.Second, 0)
	resp, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "pre_tool_use.json")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d %s", resp.StatusCode, body)
	}
	if e.wal.Len() != 0 || e.pub.count() != 0 {
		t.Fatalf("遥测事件应被停报: wal=%d pub=%d", e.wal.Len(), e.pub.count())
	}
}

func TestApprovalAllowRoundTrip(t *testing.T) {
	e := newTestEnv(t, 3*time.Second, 0)

	type result struct {
		status int
		body   []byte
	}
	done := make(chan result, 1)
	go func() {
		resp, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "permission_request.json")})
		done <- result{resp.StatusCode, body}
	}()

	env := waitEvent(t, e.pub.ch)
	if env.Type != wire.EventApprovalRequired || env.ApprovalID == "" {
		t.Fatalf("审批事件不符: %+v", env)
	}

	resp, body := e.do(t, reqOpts{
		path: "/v1/decisions", token: testToken,
		body: mustJSON(t, wire.Decision{
			V: wire.Version, Kind: wire.KindDecision, MsgID: "m1",
			ApprovalID: env.ApprovalID, Decision: wire.DecisionAllow, TS: time.Now().Unix(),
		}),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("决策提交失败: %d %s", resp.StatusCode, body)
	}

	r := <-done
	if r.status != http.StatusOK {
		t.Fatalf("hook 期望 200，实际 %d", r.status)
	}
	var out struct {
		HookSpecificOutput struct {
			HookEventName string `json:"hookEventName"`
			Decision      struct {
				Behavior string `json:"behavior"`
			} `json:"decision"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("hook 输出不是 JSON: %s", r.body)
	}
	if out.HookSpecificOutput.Decision.Behavior != "allow" {
		t.Fatalf("期望 allow: %s", r.body)
	}
}

func TestApprovalDenyAndDuplicate(t *testing.T) {
	e := newTestEnv(t, 3*time.Second, 0)

	done := make(chan []byte, 1)
	go func() {
		_, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "permission_request.json")})
		done <- body
	}()
	env := waitEvent(t, e.pub.ch)

	decision := func(d wire.DecisionKind) map[string]any {
		resp, body := e.do(t, reqOpts{
			path: "/v1/decisions", token: testToken,
			body: mustJSON(t, wire.Decision{
				V: wire.Version, Kind: wire.KindDecision, MsgID: string(d),
				ApprovalID: env.ApprovalID, Decision: d, TS: time.Now().Unix(),
			}),
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("决策提交失败: %d", resp.StatusCode)
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		return m
	}

	first := decision(wire.DecisionDeny)
	if first["accepted"] != true {
		t.Fatalf("首次决策应生效: %v", first)
	}
	second := decision(wire.DecisionAllow)
	if second["accepted"] != false || second["status"] != "denied" {
		t.Fatalf("重复决策必须 first-wins: %v", second)
	}

	body := <-done
	if !strings.Contains(string(body), `"behavior":"deny"`) {
		t.Fatalf("hook 应得到 deny: %s", body)
	}
}

func TestApprovalTimeoutReturnsEmpty(t *testing.T) {
	e := newTestEnv(t, 50*time.Millisecond, 0)

	start := time.Now()
	resp, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "permission_request.json")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("超时应 204，实际 %d %s", resp.StatusCode, body)
	}
	if len(body) != 0 {
		t.Fatalf("超时不得输出决策: %s", body)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时生效过慢: %v", elapsed)
	}
}

// 遥测三类停报(2026-12-04)取代了原节流器:连续 tool 事件一律不进 WAL/
// publisher,本地应答恒 204(agent 不受影响)。
func TestToolEventsDropped(t *testing.T) {
	e := newTestEnv(t, 2*time.Second, time.Hour)
	body := fixture(t, "pre_tool_use.json")

	for range 2 {
		resp, _ := e.do(t, reqOpts{agent: "claude", token: testToken, body: body})
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("期望 204，实际 %d", resp.StatusCode)
		}
	}
	if e.pub.count() != 0 || e.wal.Len() != 0 {
		t.Fatalf("遥测事件应被停报: pub=%d wal=%d", e.pub.count(), e.wal.Len())
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	e := newTestEnv(t, time.Second, 0)
	big := bytes.Repeat([]byte("a"), MaxBodyBytes+10)
	resp, _ := e.do(t, reqOpts{agent: "claude", token: testToken, body: big})
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求应 413，实际 %d", resp.StatusCode)
	}
}

func TestUnknownAgent(t *testing.T) {
	e := newTestEnv(t, time.Second, 0)
	resp, _ := e.do(t, reqOpts{agent: "other", token: testToken, body: []byte(`{}`)})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 agent 应 404，实际 %d", resp.StatusCode)
	}
}

func waitEvent(t *testing.T, ch <-chan wire.Envelope) wire.Envelope {
	t.Helper()
	select {
	case env := <-ch:
		return env
	case <-time.After(2 * time.Second):
		t.Fatal("等待事件超时")
		return wire.Envelope{}
	}
}

// waitClose 等待 close 事件;普通事件先到则跳过(顺序不保证)。
func waitClose(t *testing.T, ch <-chan wire.Envelope) wire.Envelope {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case env := <-ch:
			if env.Type == wire.EventApprovalClosed {
				return env
			}
		case <-deadline:
			t.Fatal("等待 approval_closed 超时")
			return wire.Envelope{}
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestHostContextStamped 验证主机身份/会话上下文/expires_at 盖章:
// approval_required 盖全量字段,普通工具事件只盖身份、不盖 expires_at/tmux。
func TestHostContextStamped(t *testing.T) {
	fixed := time.Unix(1_700_000_000, 0)
	e := newTestEnvOpts(t, 2*time.Minute, 0, func(p *Params) {
		p.Now = func() time.Time { return fixed }
		p.HostInfo = func() agent.HostInfo {
			return agent.HostInfo{Hostname: "eric-mbp.lan", PrimaryIP: "192.168.1.23",
				PublicIP: "52.95.10.7", User: "eric"}
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, body := e.do(t, reqOpts{
			agent: "claude", token: testToken, tmux: "main", tmuxWin: "2",
			body: fixture(t, "permission_request.json"),
		})
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("hook 状态 = %d %s", resp.StatusCode, body)
		}
	}()

	env := waitEvent(t, e.pub.ch)
	if env.Type != wire.EventApprovalRequired {
		t.Fatalf("事件类型 = %s", env.Type)
	}
	if env.Payload.Hostname != "eric-mbp.lan" || env.Payload.HostIP != "192.168.1.23" ||
		env.Payload.PublicIP != "52.95.10.7" || env.Payload.User != "eric" {
		t.Fatalf("主机身份缺失: %+v", env.Payload)
	}
	if env.Payload.Cwd != "/Users/eric/Dev/demo-app" {
		t.Fatalf("cwd = %q", env.Payload.Cwd)
	}
	if env.Payload.TmuxSession != "main" {
		t.Fatalf("tmux 会话 = %q", env.Payload.TmuxSession)
	}
	if env.Payload.TmuxWindow != "2" {
		t.Fatalf("tmux 窗口 = %q, want 2", env.Payload.TmuxWindow)
	}
	if env.ExpiresAt != fixed.Add(2*time.Minute).Unix() {
		t.Fatalf("expires_at = %d, want %d", env.ExpiresAt, fixed.Add(2*time.Minute).Unix())
	}
	<-done

	// 遥测三类停报(2026-12-04):tool 事件不再入 WAL/上行——身份盖章链路的
	// 回归由上面的 approval_required 载体承担;这里只钉「tool 事件确实被
	// 过滤,且本地应答仍是 204」。
	resp, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "pre_tool_use.json")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("工具事件状态 = %d %s", resp.StatusCode, body)
	}
	for _, env := range e.wal.Pending() {
		if env.Type == wire.EventToolRunning || env.Type == wire.EventToolFinished || env.Type == wire.EventSessionStarted {
			t.Fatalf("遥测事件应被停报: %+v", env)
		}
	}
}

// TestSessionAnchorCacheFallback 会话锚点缓存（2026-11-23 真机：同一条会话
// 第一条审批带坐标，agent 跑过 `cd 子目录` 之后第二条审批标题漂成子目录名、
// tmux 坐标全丢）。会话内后续事件即使没探到坐标、cwd 已漂走，也必须沿用
// 会话的项目根与 tmux 坐标。
func TestSessionAnchorCacheFallback(t *testing.T) {
	e := newTestEnv(t, 2*time.Minute, 0)
	body := func(sessionID, hookEvent, cwd string) []byte {
		return []byte(`{"session_id":"` + sessionID + `","hook_event_name":"` + hookEvent +
			`","tool_name":"Bash","cwd":"` + cwd + `"}`)
	}

	// 会话第一条事件(载体 = Stop→task_complete:不阻塞、不受遥测停报影响):
	// 带项目根与 tmux 坐标（含窗格 id）。
	resp, respBody := e.do(t, reqOpts{agent: "claude", token: testToken,
		tmux: "0", tmuxWin: "0", tmuxPane: "%0", projectDir: "/Users/eric/Desktop/DevPilot_App",
		body: body("sess_anchor", "Stop", "/Users/eric/Desktop/DevPilot_App")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("SessionStart 状态 = %d %s", resp.StatusCode, respBody)
	}
	first := e.wal.Pending()[e.wal.Len()-1]
	if first.Payload.TmuxSession != "0" || first.Payload.TmuxWindow != "0" || first.Payload.TmuxPane != "%0" {
		t.Fatalf("首事件应带全量 tmux 坐标: %+v", first.Payload)
	}
	if first.Payload.ProjectDir != "/Users/eric/Desktop/DevPilot_App" {
		t.Fatalf("project_dir = %q", first.Payload.ProjectDir)
	}

	// 同会话后续事件：探测落空（无 header）、cwd 已跟随 `cd` 漂到子目录。
	resp, respBody = e.do(t, reqOpts{agent: "claude", token: testToken,
		body: body("sess_anchor", "Stop", "/Users/eric/Desktop/DevPilot_App/DevPilot-Hook")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("后续事件状态 = %d %s", resp.StatusCode, respBody)
	}
	later := e.wal.Pending()[e.wal.Len()-1]
	if later.Payload.TmuxSession != "0" || later.Payload.TmuxWindow != "0" || later.Payload.TmuxPane != "%0" {
		t.Fatalf("探测落空应沿用会话锚点缓存的 tmux 坐标: %+v", later.Payload)
	}
	if later.Payload.ProjectDir != "/Users/eric/Desktop/DevPilot_App" {
		t.Fatalf("project_dir 应沿用缓存: %q", later.Payload.ProjectDir)
	}
	// 标题跟项目根走，不跟漂移后的 cwd；cwd 字段本身如实保留。
	if later.Payload.SessionTitle != "DevPilot_App" {
		t.Fatalf("标题漂移: %q, want DevPilot_App", later.Payload.SessionTitle)
	}
	if later.Payload.Cwd != "/Users/eric/Desktop/DevPilot_App/DevPilot-Hook" {
		t.Fatalf("cwd 应如实保留: %q", later.Payload.Cwd)
	}
}

// TestProjectDirHeaderDrivesTitle 没有 SessionStart（daemon 重启后接手老会话）
// 时，仅凭项目根 header 也要稳住标题与归属。
func TestProjectDirHeaderDrivesTitle(t *testing.T) {
	// PermissionRequest 会在网关里等决策：短超时让请求立刻以 204 收场。
	e := newTestEnv(t, 50*time.Millisecond, 0)
	resp, respBody := e.do(t, reqOpts{agent: "claude", token: testToken,
		projectDir: "/Users/eric/Desktop/DevPilot_App",
		body: []byte(`{"session_id":"sess_title","hook_event_name":"PermissionRequest","tool_name":"Bash",` +
			`"cwd":"/Users/eric/Desktop/DevPilot_App/DevPilot-APNS"}`)})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("状态 = %d %s", resp.StatusCode, respBody)
	}
	approvals := e.pub.eventsOfType(wire.EventApprovalRequired)
	if len(approvals) != 1 {
		t.Fatalf("approval_required 事件数 = %d, want 1", len(approvals))
	}
	env := approvals[0]
	if env.Payload.SessionTitle != "DevPilot_App" {
		t.Fatalf("标题 = %q, want 项目根目录名 DevPilot_App", env.Payload.SessionTitle)
	}
	if env.Payload.ProjectDir != "/Users/eric/Desktop/DevPilot_App" {
		t.Fatalf("project_dir = %q", env.Payload.ProjectDir)
	}
}

// TestAnchorIsolationAcrossSessions 锚点按 session_id 隔离：另一条会话不得
// 捡到本会话的坐标。
func TestAnchorIsolationAcrossSessions(t *testing.T) {
	e := newTestEnv(t, 2*time.Minute, 0)
	// 载体 = Stop(task_complete,停报豁免;SessionStart 遥测已停)。
	body := []byte(`{"session_id":"sess_owner","hook_event_name":"Stop","cwd":"/tmp/p"}`)
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "0", tmuxWin: "3", body: body})
	resp, respBody := e.do(t, reqOpts{agent: "claude", token: testToken,
		body: []byte(`{"session_id":"sess_other","hook_event_name":"Stop","cwd":"/tmp/q"}`)})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("状态 = %d %s", resp.StatusCode, respBody)
	}
	other := e.wal.Pending()[e.wal.Len()-1]
	if other.Payload.TmuxSession != "" || other.Payload.TmuxWindow != "" {
		t.Fatalf("别的会话不得继承本会话的 tmux 锚点: %+v", other.Payload)
	}
}

// TestSessionEndForgetsAnchor 会话结束后锚点清掉：同一个 session id 日后
// 若被复用，不得捡到旧坐标。
func TestSessionEndForgetsAnchor(t *testing.T) {
	e := newTestEnv(t, 2*time.Minute, 0)
	body := []byte(`{"session_id":"sess_end","hook_event_name":"Stop","cwd":"/tmp/p"}`)
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "0", tmuxWin: "1", body: body})
	e.do(t, reqOpts{agent: "claude", token: testToken,
		body: []byte(`{"session_id":"sess_end","hook_event_name":"SessionEnd","cwd":"/tmp/p"}`)})
	e.do(t, reqOpts{agent: "claude", token: testToken, body: body})
	again := e.wal.Pending()[e.wal.Len()-1]
	if again.Payload.TmuxSession != "" {
		t.Fatalf("会话结束后锚点应清除，实际仍带 tmux=%q", again.Payload.TmuxSession)
	}
}

// TestAnchorGuessNeverOverwritesCached 深探推断（X-DevPilot-Tmux-Guess）不
// 覆盖已有会话锚点：推断随 tmux 客户端附着情况漂（2026-12-10 真机：同项目
// 多 pane 时卡片在「错的/没有」之间摆），缓存里的锚点可能来自 tty 锚等确凿
// 证据，两者冲突时信缓存；缓存为空时推断照收，后续确凿证据仍可覆盖。
func TestAnchorGuessNeverOverwritesCached(t *testing.T) {
	e := newTestEnv(t, 2*time.Minute, 0)
	body := []byte(`{"session_id":"sess_guess","hook_event_name":"Stop","cwd":"/tmp/p"}`)
	stamped := func() (string, string, string) {
		t.Helper()
		env := e.wal.Pending()[e.wal.Len()-1]
		return env.Payload.TmuxSession, env.Payload.TmuxWindow, env.Payload.TmuxPane
	}

	// ① 确凿证据建锚。
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "0", tmuxWin: "0", tmuxPane: "%0", body: body})
	if s, w, p := stamped(); s != "0" || w != "0" || p != "%0" {
		t.Fatalf("确凿建锚 = %s/%s/%s, want 0/0/%%0", s, w, p)
	}
	// ② 同会话推断给出不同 pane → 沿用缓存。
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "9", tmuxWin: "5", tmuxPane: "%9",
		tmuxGuess: "1", body: body})
	if s, w, p := stamped(); s != "0" || w != "0" || p != "%0" {
		t.Fatalf("推断不得覆盖缓存 = %s/%s/%s, want 0/0/%%0", s, w, p)
	}
	// ③ 确凿证据（无 guess 标记）→ 覆盖。
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "2", tmuxWin: "1", tmuxPane: "%2", body: body})
	if s, w, p := stamped(); s != "2" || w != "1" || p != "%2" {
		t.Fatalf("确凿证据应覆盖 = %s/%s/%s, want 2/1/%%2", s, w, p)
	}
	// ④ 另一条会话缓存为空 → 推断照收。
	other := []byte(`{"session_id":"sess_guess2","hook_event_name":"Stop","cwd":"/tmp/q"}`)
	e.do(t, reqOpts{agent: "claude", token: testToken, tmux: "7", tmuxWin: "3", tmuxPane: "%7",
		tmuxGuess: "1", body: other})
	if s, w, p := stamped(); s != "7" || w != "3" || p != "%7" {
		t.Fatalf("空缓存时推断应照收 = %s/%s/%s, want 7/3/%%7", s, w, p)
	}
}

// TestApprovalTimeoutEmitsClose 超时路径:hook 拿空 204 的同时,
// close(expired) 经 WAL/上行发出,EventID 确定性派生。
func TestApprovalTimeoutEmitsClose(t *testing.T) {
	e := newTestEnv(t, 50*time.Millisecond, 0)

	resp, body := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "permission_request.json")})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("超时应 204，实际 %d %s", resp.StatusCode, body)
	}

	closed := waitClose(t, e.pub.ch)
	if closed.EventID != "close-"+closed.ApprovalID {
		t.Fatalf("close EventID = %q (approval=%s)", closed.EventID, closed.ApprovalID)
	}
	if closed.Payload.StatusText != wire.CloseReasonExpired {
		t.Fatalf("close 原因 = %q", closed.Payload.StatusText)
	}
	if closed.ExpiresAt != 0 {
		t.Fatalf("close 不应带 expires_at: %d", closed.ExpiresAt)
	}
	if closed.MsgID == "" || closed.Type != wire.EventApprovalClosed {
		t.Fatalf("close 信封不完整: %+v", closed)
	}
}

// TestApprovalCancelEmitsClose 终端 Ctrl-C 路径:hook 客户端断开
// → ctx 取消 → cancelled close 仍要上行(独立 context)。
func TestApprovalCancelEmitsClose(t *testing.T) {
	e := newTestEnv(t, time.Minute, 0)

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		e.http.URL+"/v1/hook/claude", bytes.NewReader(fixture(t, "permission_request.json")))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "127.0.0.1:24543"
	req.Header.Set("Authorization", "Bearer "+testToken)
	go func() { _, _ = e.http.Client().Do(req) }()

	env := waitEvent(t, e.pub.ch)
	cancel()

	closed := waitClose(t, e.pub.ch)
	if closed.EventID != "close-"+env.ApprovalID {
		t.Fatalf("close EventID = %q (approval=%s)", closed.EventID, env.ApprovalID)
	}
	if closed.Payload.StatusText != wire.CloseReasonCancelled {
		t.Fatalf("close 原因 = %q", closed.Payload.StatusText)
	}
}

// TestApprovalDecisionEmitsNoClose 决策路径不发自产 close:
// relay 落地决策时会合成,再发就是重复(靠下游去重兜底不如源头不发)。
func TestApprovalDecisionEmitsNoClose(t *testing.T) {
	e := newTestEnv(t, 3*time.Second, 0)

	done := make(chan int, 1)
	go func() {
		resp, _ := e.do(t, reqOpts{agent: "claude", token: testToken, body: fixture(t, "permission_request.json")})
		done <- resp.StatusCode
	}()
	env := waitEvent(t, e.pub.ch)

	resp, body := e.do(t, reqOpts{
		path: "/v1/decisions", token: testToken,
		body: mustJSON(t, wire.Decision{
			V: wire.Version, Kind: wire.KindDecision, MsgID: "m1",
			ApprovalID: env.ApprovalID, Decision: wire.DecisionAllow, TS: time.Now().Unix(),
		}),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("决策提交失败: %d %s", resp.StatusCode, body)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("hook 期望 200，实际 %d", code)
	}
	// Wait 已返回、响应已发完,事件列表定格:只有 approval_required。
	if got := e.pub.eventsOfType(wire.EventApprovalClosed); len(got) != 0 {
		t.Fatalf("决策路径不应发 close: %+v", got)
	}
}

// TestOpenCodeApprovalRoundTrip 钉住 OpenCode 插件的审批契约：POST
// /v1/hook/opencode 收到 PermissionRequest → 登记审批 → 决策回流时
// 响应体是插件消费的 {"decision":"allow"}（不是 Claude 的 hookSpecificOutput）。
func TestOpenCodeApprovalRoundTrip(t *testing.T) {
	e := newTestEnvOpts(t, 3*time.Second, 0, func(p *Params) {
		p.Adapters = map[wire.Agent]agent.Adapter{wire.AgentOpenCode: opencode.Adapter{}}
	})

	body := []byte(`{"session_id":"ses_oc_1","hook_event_name":"PermissionRequest",` +
		`"tool_name":"bash","tool_use_id":"call_1","tool_input":{"command":"git push"},` +
		`"cwd":"/tmp/proj"}`)

	type result struct {
		status int
		body   []byte
	}
	done := make(chan result, 1)
	go func() {
		resp, b := e.do(t, reqOpts{agent: "opencode", token: testToken, body: body})
		done <- result{resp.StatusCode, b}
	}()

	env := waitEvent(t, e.pub.ch)
	if env.Type != wire.EventApprovalRequired {
		t.Fatalf("事件类型 = %s, 期望 approval_required", env.Type)
	}
	if env.Agent != wire.AgentOpenCode || env.ApprovalID == "" {
		t.Fatalf("审批信封不符: %+v", env)
	}

	resp, respBody := e.do(t, reqOpts{
		path: "/v1/decisions", token: testToken,
		body: mustJSON(t, wire.Decision{
			V: wire.Version, Kind: wire.KindDecision, MsgID: "m1",
			ApprovalID: env.ApprovalID, Decision: wire.DecisionAllow, TS: time.Now().Unix(),
		}),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("决策提交失败: %d %s", resp.StatusCode, respBody)
	}

	r := <-done
	if r.status != http.StatusOK {
		t.Fatalf("hook 期望 200，实际 %d", r.status)
	}
	var out map[string]any
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("hook 输出不是 JSON: %s", r.body)
	}
	if out["decision"] != "allow" {
		t.Fatalf("期望插件契约 {\"decision\":\"allow\"}，实际 %s", r.body)
	}
	if _, ok := out["hookSpecificOutput"]; ok {
		t.Fatalf("OpenCode 响应不应带 Claude 的 hookSpecificOutput: %s", r.body)
	}
}
