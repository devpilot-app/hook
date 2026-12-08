package relayclient

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/event"
	"github.com/devpilot-app/hook/internal/queue"
)

const credential = "dpd_dd_test_secret"

func openWAL(t *testing.T) *queue.WAL {
	t.Helper()
	w, err := queue.Open(filepath.Join(t.TempDir(), "queue.wal"), queue.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func approvalEnvelope() wire.Envelope {
	return wire.Envelope{
		V: wire.Version, Kind: wire.KindEvent, MsgID: "m1", EventID: "e1",
		ApprovalID: "apv_test", Type: wire.EventApprovalRequired, Agent: wire.AgentClaude,
		DaemonID: "dd_test", SessionID: "sess_test", TS: 100,
	}
}

// fakeRelay 是 HTTP 传输的假 relay：记录上行、按剧本回下行。
// 剧本耗尽后 wait 一律 204（生产形态：relay 挂起到超时）。
type fakeRelay struct {
	mu              sync.Mutex
	batches         [][]wire.Envelope
	acks            []wire.DecisionAck
	signals         []wire.P2PSignal
	eventsStatus    int          // 默认 200；500 模拟持续传输失败
	featuresHits    atomic.Int32 // /v1/features 实收请求数（节流回归钉断言用）
	failFirst       atomic.Bool  // 只失败第一个 events 批次(重发用例)
	eventAttempts   atomic.Int32 // 含失败的上报尝试数(重发断言用)
	waitStatus      int          // 默认按剧本；非 0 强制（404 用例）
	waitCount       atomic.Int32
	waitScript      []wire.WaitResponse
	featuresPayload []string // /v1/features 端点的应答（nil = 空能力位）
	authenticated   bool

	eventsSeen chan struct{}
	ackSeen    chan struct{}
	signalSeen chan wire.P2PSignal
}

func newFakeRelay() *fakeRelay {
	return &fakeRelay{
		eventsSeen: make(chan struct{}, 8),
		ackSeen:    make(chan struct{}, 8),
		signalSeen: make(chan wire.P2PSignal, 8),
	}
}

func (f *fakeRelay) serve(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+credential {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.authenticated = true
		switch r.URL.Path {
		case "/v1/events":
			f.eventAttempts.Add(1)
			if f.failFirst.Swap(false) {
				// 模拟单次传输失败:客户端退避重连后重发同一事件
				f.mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if f.eventsStatus != 0 {
				w.WriteHeader(f.eventsStatus)
				f.mu.Unlock()
				return
			}
			var req wire.EventsRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				f.mu.Unlock()
				return
			}
			f.batches = append(f.batches, req.Events)
			resp := wire.EventsResponse{}
			for _, env := range req.Events {
				resp.Acks = append(resp.Acks, wire.Ack{
					V: wire.Version, Kind: wire.KindAck, MsgID: "a_" + env.MsgID,
					RefMsgID: env.MsgID, EventID: env.EventID,
					Status: wire.AckAccepted, TS: 1,
				})
			}
			f.mu.Unlock()
			f.eventsSeen <- struct{}{}
			_ = json.NewEncoder(w).Encode(resp)
		case "/v1/daemon/wait":
			if f.waitStatus != 0 {
				code := f.waitStatus
				f.mu.Unlock()
				w.WriteHeader(code)
				return
			}
			n := int(f.waitCount.Add(1))
			if n <= len(f.waitScript) {
				resp := f.waitScript[n-1]
				f.mu.Unlock()
				_ = json.NewEncoder(w).Encode(resp)
				return
			}
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/v1/features":
			f.featuresHits.Add(1)
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(wire.FeaturesResponse{Features: f.featuresPayload, ServerTS: 1})
		case "/v1/daemon/acks":
			var req wire.AcksRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				f.mu.Unlock()
				return
			}
			f.acks = append(f.acks, req.Acks...)
			f.mu.Unlock()
			f.ackSeen <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		case "/v1/signal":
			var sig wire.P2PSignal
			if err := json.NewDecoder(r.Body).Decode(&sig); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				f.mu.Unlock()
				return
			}
			f.signals = append(f.signals, sig)
			f.mu.Unlock()
			f.signalSeen <- sig
			w.WriteHeader(http.StatusNoContent)
		default:
			f.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func (f *fakeRelay) snapshot() ([][]wire.Envelope, []wire.DecisionAck, []wire.P2PSignal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.batches, f.acks, append([]wire.P2PSignal(nil), f.signals...)
}

func TestEventsDecisionSignalRoundTrip(t *testing.T) {
	wal := openWAL(t)
	env := approvalEnvelope()
	if err := wal.Put(env); err != nil {
		t.Fatal(err)
	}
	reg := event.NewRegistry()
	reg.Add(env, time.Now(), time.Minute)

	fake := newFakeRelay()
	fake.waitScript = []wire.WaitResponse{{
		ServerTS: 1000,
		Features: []string{"direct", "stun=relay.example.com:443"},
		Decisions: []wire.Decision{{
			V: wire.Version, Kind: wire.KindDecision, MsgID: "d1",
			ApprovalID: "apv_test", Decision: wire.DecisionAllow, TS: 101,
		}},
		Signals: []wire.P2PSignal{{
			V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "sig_1",
			DaemonID: "dd_test", DeviceID: "dv_phone",
			Body: `{"version":1,"phase":"offer"}`, TS: 102,
		}},
	}}
	srv := fake.serve(t)
	defer srv.Close()

	signalCh := make(chan wire.P2PSignal, 1)
	featureCalls := make(chan []string, 4)
	client, err := New(Config{
		RelayURL:   srv.URL,
		Credential: credential,
		DaemonID:   "dd_test",
		WAL:        wal,
		Registry:   reg,
		OnP2PSignal: func(sig wire.P2PSignal) {
			signalCh <- sig
		},
		OnFeatures: func(f []string) { featureCalls <- f },
		BackoffMin: 10 * time.Millisecond,
		BackoffMax: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// ① WAL 里的审批事件批量上报并清账。
	select {
	case <-fake.eventsSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("等待事件上报超时")
	}
	waitFor(t, 3*time.Second, func() bool { return wal.Len() == 0 })

	// ② 决策落地 + 批量回执。
	select {
	case <-fake.ackSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("等待决策回执超时")
	}
	res := reg.Wait(context.Background(), "apv_test")
	if res.Status != event.StatusApproved || res.Decision != wire.DecisionAllow {
		t.Fatalf("审批状态不符: %+v", res)
	}
	_, acks, _ := fake.snapshot()
	if len(acks) != 1 || acks[0].ApprovalID != "apv_test" || acks[0].Status != wire.AckAccepted {
		t.Fatalf("决策回执不符: %+v", acks)
	}

	// ③ 信令 off-loop 派发。
	select {
	case sig := <-signalCh:
		if sig.DeviceID != "dv_phone" || sig.Body == "" {
			t.Fatalf("信令不符: %+v", sig)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待信令派发超时")
	}

	// ④ 能力位每连接周期只回调一次（后续 204 剧本无 features,不重复）。
	select {
	case f := <-featureCalls:
		if len(f) != 2 || f[0] != "direct" {
			t.Fatalf("features 不符: %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("等待 features 回调超时")
	}
	select {
	case f := <-featureCalls:
		t.Fatalf("features 不应重复回调: %v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestReconnectResendsUnacked(t *testing.T) {
	wal := openWAL(t)
	if err := wal.Put(approvalEnvelope()); err != nil {
		t.Fatal(err)
	}
	reg := event.NewRegistry()

	fake := newFakeRelay()
	fake.failFirst.Store(true) // 首个批次上报失败,退避重连后重发
	srv := fake.serve(t)
	defer srv.Close()

	client, err := New(Config{
		RelayURL:   srv.URL,
		Credential: credential,
		DaemonID:   "dd_test",
		WAL:        wal,
		Registry:   reg,
		BackoffMin: 10 * time.Millisecond,
		BackoffMax: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// 首批失败后退避重连,同一事件重发成功(WAL 清空 = 逐条 accepted)。
	waitFor(t, 5*time.Second, func() bool { return wal.Len() == 0 })
	attempts := fake.eventAttempts.Load()
	fake.mu.Lock()
	batches := len(fake.batches)
	fake.mu.Unlock()
	if attempts < 2 || batches < 1 {
		t.Fatalf("首批失败后应退避重发同一事件: attempts=%d batches=%d", attempts, batches)
	}
}

func TestFeaturesDedupedAcrossWaits(t *testing.T) {
	wal := openWAL(t)
	reg := event.NewRegistry()
	fake := newFakeRelay()
	fake.waitScript = []wire.WaitResponse{
		{ServerTS: 1, Features: []string{"direct"}},
		{ServerTS: 2, Features: []string{"direct"}},
		{ServerTS: 3, Features: []string{"direct"}},
		{ServerTS: 4, Features: []string{"direct", "stun=relay.example.com:443"}},
	}
	srv := fake.serve(t)
	defer srv.Close()

	featureCalls := make(chan []string, 8)
	client, err := New(Config{
		RelayURL:   srv.URL,
		Credential: credential,
		DaemonID:   "dd_test",
		WAL:        wal,
		Registry:   reg,
		OnFeatures: func(f []string) { featureCalls <- f },
		BackoffMin: 10 * time.Millisecond,
		BackoffMax: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// 同值三次只回调一次;变化后回调第二次。**不去重会每轮 wait 都重启
	// STUN 保活循环**——这正是这条纪律的存在理由。
	<-featureCalls
	select {
	case f := <-featureCalls:
		if len(f) != 2 {
			t.Fatalf("第二次回调应是变化后的 features: %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("features 变化未触发回调")
	}
	select {
	case f := <-featureCalls:
		t.Fatalf("回调次数超预期: %v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestFeaturesFetchedAtCycleStart 周期初主动拉能力位：relay 只在 wait 有
// 内容时随行 features，安静期 204——不主动拉，新起的 daemon 收不到能力位，
// STUN 保活不启动、直连无公网映射（2026-12-07 真机：重启后立即打洞必败）。
func TestFeaturesFetchedAtCycleStart(t *testing.T) {
	wal := openWAL(t)
	fake := newFakeRelay()
	fake.featuresPayload = []string{"direct", "stun=relay.example.com:443"} // wait 全 204，features 只能来自周期初拉取
	srv := fake.serve(t)
	defer srv.Close()

	featureCalls := make(chan []string, 4)
	client, err := New(Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: wal, Registry: event.NewRegistry(),
		OnFeatures: func(f []string) { featureCalls <- f },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	select {
	case f := <-featureCalls:
		if len(f) != 2 || f[0] != "direct" {
			t.Fatalf("features 不符: %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("周期初拉取未派发 features")
	}
	// 同值去重：短窗内不得重复回调
	select {
	case f := <-featureCalls:
		t.Fatalf("features 不应重复派发: %v", f)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestSendSignalPostsAnswer(t *testing.T) {
	fake := newFakeRelay()
	srv := fake.serve(t)
	defer srv.Close()

	client, err := New(Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: openWAL(t), Registry: event.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	answer := wire.P2PSignal{
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "a1",
		DaemonID: "dd_test", DeviceID: "dv_phone",
		Body: `{"version":1,"phase":"answer"}`, TS: 100,
	}
	if err := client.SendSignal(answer); err != nil {
		t.Fatalf("answer 上行不应报错(202/204 都算受理): %v", err)
	}
	select {
	case got := <-fake.signalSeen:
		if got.Body != answer.Body {
			t.Fatalf("answer 内容不符: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("answer 未到达 relay")
	}
}

func TestWait404SetsUnsupportedError(t *testing.T) {
	fake := newFakeRelay()
	fake.waitStatus = http.StatusNotFound // 旧 relay:无 wait 端点
	srv := fake.serve(t)
	defer srv.Close()

	client, err := New(Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: openWAL(t), Registry: event.NewRegistry(),
		BackoffMin: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	waitFor(t, 3*time.Second, func() bool {
		return strings.Contains(client.Status().LastError, "relay does not support HTTP transport")
	})
}

func TestEndpointURL(t *testing.T) {
	cases := map[string]string{
		"https://relay.example.com":                "https://relay.example.com/v1/daemon/wait",
		"http://127.0.0.1:8080":                    "http://127.0.0.1:8080/v1/daemon/wait",
		"https://relay.example.com/base/":          "https://relay.example.com/base/v1/daemon/wait",
		"wss://relay.example.com":                  "https://relay.example.com/v1/daemon/wait",
		"ws://127.0.0.1:8080":                      "http://127.0.0.1:8080/v1/daemon/wait",
		"https://relay.example.com/v1/daemon/wait": "https://relay.example.com/v1/daemon/wait",
	}
	for in, want := range cases {
		got, err := endpointURL(in, "/v1/daemon/wait")
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s -> %s，期望 %s", in, got, want)
		}
	}
	if _, err := endpointURL("ftp://x", "/v1/events"); err == nil {
		t.Fatal("不支持的 scheme 应报错")
	}
}

func TestJitterBounds(t *testing.T) {
	base := time.Second
	for range 100 {
		got := jitter(base)
		if got < 800*time.Millisecond || got >= 1200*time.Millisecond {
			t.Fatalf("抖动越界: %v", got)
		}
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("缺配置应报错: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// TestFeaturesDedupAcrossConcurrentPaths 回归钉（2026-12-08 review 实锤）：
// fetchFeatures（周期初主动拉）与 handleWaitResponse（wait 随行）是两条并发
// 路径，共用 seenFeatures 去重。此前 handleWaitResponse 在锁外读该字段——
// -race 报 client.go DATA RACE。本测试同时钉两件事：无竞态；同一份
// features 经两条路径并发到达时 OnFeatures 恰好触发一次（去重不被竞态击穿）。
func TestFeaturesDedupAcrossConcurrentPaths(t *testing.T) {
	var calls atomic.Int32
	last := make(chan []string, 64)
	c := &Client{
		cfg: Config{OnFeatures: func(f []string) { calls.Add(1); last <- f }},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	payload := []byte(`{"server_ts":1,"features":["direct","stun=relay.example.com:443"]}`)

	// 预置 seenFeatures = 同值（模拟 fetchFeatures 已先到）
	c.mu.Lock()
	c.seenFeatures = []string{"direct", "stun=relay.example.com:443"}
	c.mu.Unlock()

	// 并发：waiter 路径读 + fetchFeatures 路径的「同值早退」写形态
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = c.handleWaitResponse(payload) }()
		go func() {
			defer wg.Done()
			c.mu.Lock()
			c.seenFeatures = []string{"direct", "stun=relay.example.com:443"}
			c.mu.Unlock()
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 0 {
		t.Fatalf("同值 features 不得触发回调（去重被竞态击穿）：触发了 %d 次", n)
	}

	// 值变化时恰好触发一次
	_ = c.handleWaitResponse([]byte(`{"server_ts":2,"features":["direct","stun=other:443"]}`))
	if n := calls.Load(); n != 1 {
		t.Fatalf("值变化应恰好触发一次 OnFeatures，实际 %d 次", n)
	}
}
