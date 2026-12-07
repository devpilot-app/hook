package direct

import (
	"context"
	"io"
	"log/slog"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	pkgdirect "github.com/devpilot-app/hook/pkg/direct"
)

// newEchoTCPServer 起回环 TCP echo（扮演 sshd 的字节回环；引擎管道的测试
// 对端永远是一个回环 TCP 服务）。
func newEchoTCPServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// TestEngineOfferToPipe 端到端：手机侧 host 发 offer → 引擎开窗并回 answer
//（带指纹）→ 手机按 answer 候选互拨 → 开流 → 管道到假 sshd 回环。
func TestEngineOfferToPipe(t *testing.T) {
	echoAddr := newEchoTCPServer(t)
	now := time.Now()

	answers := make(chan wire.P2PSignal, 4)
	engine := NewEngine(Options{
		DaemonID:        "dd_test_daemon",
		SSHPort:         portOf(echoAddr),
		Logger:          testLogger(t),
		Now:             func() time.Time { return now },
		SSHFingerprints: func() []string { return []string{"SHA256:fakefp"} },
		SendSignal:      func(s wire.P2PSignal) error { answers <- s; return nil },
		// bypass 监视关掉：本机 TUN 开着时默认监视会把测试引擎重建绑到物理
		// 网卡，同机回环路径的拨号进不了绑定 socket（2026-12-07 真机 TUN 实证）
		FakeIPWatchInterval: -1,
	})
	ctx := context.Background()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("engine start: %v", err)
	}
	defer engine.Stop()

	// 手机侧：临时 host（同尖刺纪律）
	phone, err := pkgdirect.New(pkgdirect.Options{})
	if err != nil {
		t.Fatalf("phone host: %v", err)
	}
	defer func() { _ = phone.Close() }()

	// 发 offer（Body 即 pkg/direct.Signal 的 JSON，与产品信令同构）
	offer := pkgdirect.Signal{
		Version: pkgdirect.SignalVersion,
		Phase:   pkgdirect.PhaseOffer,
		PeerID:  phone.PeerID().String(),
		Addrs:   phone.Addrs(),
		TS:      now.Unix(),
	}
	text, err := offer.Marshal()
	if err != nil {
		t.Fatalf("marshal offer: %v", err)
	}
	engine.HandleOffer(wire.P2PSignal{
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "offer-1",
		DaemonID: "dd_test_daemon", DeviceID: "dv_phone",
		Body: text, TS: now.Unix(),
	})

	// 等 answer：开窗 + 候选 + 指纹都应在里面
	var answer *pkgdirect.Signal
	select {
	case s := <-answers:
		if s.DeviceID != "dv_phone" {
			t.Fatalf("answer routed to %q, want dv_phone", s.DeviceID)
		}
		parsed, err := pkgdirect.ParseSignal(s.Body)
		if err != nil {
			t.Fatalf("answer body: %v", err)
		}
		answer = parsed
	case <-time.After(5 * time.Second):
		t.Fatal("answer did not arrive")
	}
	if answer.Phase != pkgdirect.PhaseAnswer {
		t.Fatalf("phase = %q", answer.Phase)
	}
	if len(answer.SSHFingerprints) != 1 || answer.SSHFingerprints[0] != "SHA256:fakefp" {
		t.Fatalf("fingerprints mismatch: %v", answer.SSHFingerprints)
	}

	// 手机按 answer 互拨（hook 侧的互拨 goroutine 也在跑，双方交叉收敛）
	hookTarget, err := answer.Target()
	if err != nil {
		t.Fatalf("hook target: %v", err)
	}
	if _, err := pkgdirect.Dial(ctx, phone, hookTarget, 8*time.Second); err != nil {
		t.Fatalf("phone dial to hook: %v", err)
	}

	// 开流：窗口校验放行（offer 已开窗）→ 管道到假 sshd → 字节往返
	stream, err := phone.OpenStream(ctx, hookTarget.ID)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	payload := []byte("ssh-through-the-window")
	if _, err := stream.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != string(payload) {
		t.Fatalf("pipe mismatch: %q", buf)
	}
}

// TestEngineWindowExpiry 窗口过期后同 peer 的流必须被拒（TTL 纪律）。
func TestEngineWindowExpiry(t *testing.T) {
	echoAddr := newEchoTCPServer(t)
	now := time.Now()
	clock := now
	engine := NewEngine(Options{
		DaemonID: "dd_test_daemon", SSHPort: portOf(echoAddr),
		Logger: testLogger(t), Now: func() time.Time { return clock },
		SendSignal:      func(wire.P2PSignal) error { return nil },
		SSHFingerprints: func() []string { return nil },
		FakeIPWatchInterval: -1, // 同上：不受本机 TUN 状态影响
	})
	if err := engine.Start(context.Background()); err != nil {
		t.Fatalf("engine start: %v", err)
	}
	defer engine.Stop()

	phone, err := pkgdirect.New(pkgdirect.Options{})
	if err != nil {
		t.Fatalf("phone host: %v", err)
	}
	defer func() { _ = phone.Close() }()

	// 直接验证 authorize 语义（开窗 → 过期 → 拒绝），不开流
	phoneID := phone.PeerID().String()
	offer := pkgdirect.Signal{Version: pkgdirect.SignalVersion, Phase: pkgdirect.PhaseOffer, PeerID: phoneID, Addrs: phone.Addrs()}
	text, _ := offer.Marshal()
	engine.HandleOffer(wire.P2PSignal{
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "o", DaemonID: "dd", DeviceID: "dv", Body: text, TS: 1,
	})
	if !engine.authorize(phone.PeerID()) {
		t.Fatal("peer should be authorized right after offer")
	}
	clock = clock.Add(31 * time.Second) // 越过 30s TTL
	if engine.authorize(phone.PeerID()) {
		t.Fatal("peer still authorized after window expiry")
	}
}

func portOf(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n := 0
	for _, c := range port {
		n = n*10 + int(c-'0')
	}
	return n
}

// TestNormalizeSTUNSpecs relay 能力位归一化：剥 stun= 前缀、丢裸 "direct"。
// 潜伏 bug 回归钉：不归一化时 scoped 解析器拿到怪域名如实失败 → bypass 下
// 无公网映射 → 蜂窝侧无可拨候选（2026-12-07 真机实证）。
func TestNormalizeSTUNSpecs(t *testing.T) {
	got := normalizeSTUNSpecs([]string{"direct", "stun=relay.devpilot.app:443", "stun=1.2.3.4:3478", "other"})
	if len(got) != 2 || got[0] != "relay.devpilot.app:443" || got[1] != "1.2.3.4:3478" {
		t.Fatalf("归一化结果不符: %v", got)
	}
	if got := normalizeSTUNSpecs([]string{"direct", "stun="}); len(got) != 0 {
		t.Fatalf("空 spec 应被丢弃: %v", got)
	}
}

// waitForLocal 条件轮询（本包测试用；超时 Fatal）。
func waitForLocal(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// TestEngineRebuildKeepsIdentity 重建复用身份：peer ID 换 = 手机侧已知主机
// 绑定全部失效（正确性事故）。UDP 端口**允许变化**（同端口重建 + 绑接口
// 会让 QUIC 地址消失——TCP-only 无打洞候选，2026-12-07 尖刺实证），候选随
// answer 动态下发，端口漂移无害。重建后新 host 的窗口/授权链路必须照常。
func TestEngineRebuildKeepsIdentity(t *testing.T) {
	echoAddr := newEchoTCPServer(t)
	engine := NewEngine(Options{
		DaemonID: "dd_rebuild", SSHPort: portOf(echoAddr),
		Logger: testLogger(t),
		SSHFingerprints: func() []string { return []string{"SHA256:fp"} },
		SendSignal:      func(wire.P2PSignal) error { return nil },
		// 禁用 bypass 监视：本测试手动触发 rebuild
		FakeIPWatchInterval: -1,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer engine.Stop()

	pid, _ := engine.Status()["peer_id"].(string)
	if pid == "" {
		t.Fatalf("首启状态缺 peer_id: %v", engine.Status())
	}

	engine.rebuild(ctx, 0, "")
	after := engine.Status()
	if after["peer_id"] != pid {
		t.Fatalf("重建后 peer ID 不得变化: before=%v after=%v", pid, after["peer_id"])
	}
	if p, _ := after["udp_port"].(int); p == 0 {
		t.Fatalf("重建后应有新 UDP 端口: %v", after)
	}

	// 新 host 的授权链路照常：新 offer 开窗 → authorize 放行
	phone, err := pkgdirect.New(pkgdirect.Options{})
	if err != nil {
		t.Fatalf("phone host: %v", err)
	}
	defer func() { _ = phone.Close() }()
	offer := pkgdirect.Signal{
		Version: pkgdirect.SignalVersion, Phase: pkgdirect.PhaseOffer,
		PeerID: phone.PeerID().String(), Addrs: phone.Addrs(), TS: 1,
	}
	text, _ := offer.Marshal()
	engine.HandleOffer(wire.P2PSignal{
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "o2",
		DaemonID: "dd", DeviceID: "dv", Body: text, TS: 1,
	})
	if !engine.authorize(phone.PeerID()) {
		t.Fatal("重建后窗口应正常放行新 offer")
	}
}

// TestEngineBypassToggleRebuilds fake-ip TUN 出现/消失 → 引擎重建绑/解绑，
// 身份与端口贯穿不变（阶段②核心行为）。
func TestEngineBypassToggleRebuilds(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("bypass 绑定仅 darwin 实现")
	}
	lo, err := net.InterfaceByName("lo0")
	if err != nil {
		t.Fatalf("lo0: %v", err)
	}
	echoAddr := newEchoTCPServer(t)
	var tunOn atomic.Bool
	var probeCalls atomic.Int32
	engine := NewEngine(Options{
		DaemonID: "dd_bypass", SSHPort: portOf(echoAddr),
		Logger: testLogger(t),
		SSHFingerprints: func() []string { return nil },
		SendSignal:      func(wire.P2PSignal) error { return nil },
		FakeIPDetect:    func() bool { return tunOn.Load() },
		BindIfaceProbe: func() (int, string, error) {
			probeCalls.Add(1)
			return lo.Index, "lo0", nil // 绑回环：socket 级验证重建链路，不依赖外网
		},
		FakeIPWatchInterval: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer engine.Stop()

	pid, _ := engine.Status()["peer_id"].(string)

	// TUN 出现 → 重建绑接口
	tunOn.Store(true)
	waitForLocal(t, 3*time.Second, func() bool {
		s := engine.Status()
		return s["bypass_iface"] == "lo0"
	})
	if probeCalls.Load() < 1 {
		t.Fatal("绑接口探测未被调用")
	}
	s := engine.Status()
	if s["peer_id"] != pid {
		t.Fatalf("bypass 重建不得换身份: %v", s)
	}
	// 回归钉（2026-12-07 同端口重建事故）：重建后的 host 必须有可通告候选
	// ——同端口 + 绑接口会让 QUIC 地址消失（TCP-only，Reachable=0）。
	engine.mu.Lock()
	h := engine.host
	engine.mu.Unlock()
	if h == nil || len(pkgdirect.ReachableAddrs(h)) == 0 {
		t.Fatal("bypass 重建后候选为空——QUIC 地址消失回归")
	}

	// TUN 消失 → 回全接口
	tunOn.Store(false)
	waitForLocal(t, 3*time.Second, func() bool {
		_, ok := engine.Status()["bypass_iface"]
		return !ok
	})
	if engine.Status()["peer_id"] != pid {
		t.Fatal("回退重建仍不得换身份")
	}
}

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
