package direct

import (
	"context"
	"io"
	"log/slog"
	"net"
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
		SendSignal:  func(wire.P2PSignal) error { return nil },
		SSHFingerprints: func() []string { return nil },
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

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
