package direct

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
)

// newTestHosts 起两个仅回环监听的直连 host（测试零外网依赖）。
func newTestHosts(t *testing.T) (*Host, *Host) {
	t.Helper()
	loopback := []string{"/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"}
	a, err := New(Options{ListenAddrs: loopback})
	if err != nil {
		t.Fatalf("host a: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := New(Options{ListenAddrs: loopback})
	if err != nil {
		t.Fatalf("host b: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

func TestSignalRoundTrip(t *testing.T) {
	orig := &Signal{
		Version:         SignalVersion,
		Phase:           PhaseAnswer,
		PeerID:          "12D3KooWDemoPeerIDPlaceholder00000000000000000000000000",
		Addrs:           []string{"/ip4/1.2.3.4/udp/64158/quic-v1"},
		SSHFingerprints: []string{"SHA256:abc"},
		ProxyDetected:   true,
		TS:              1700000000,
	}
	text, err := orig.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, err := ParseSignal(text)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.Phase != orig.Phase || got.PeerID != orig.PeerID || len(got.Addrs) != 1 {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if len(got.SSHFingerprints) != 1 || got.SSHFingerprints[0] != "SHA256:abc" {
		t.Fatalf("fingerprints mismatch: %+v", got.SSHFingerprints)
	}
	if !got.ProxyDetected {
		t.Fatal("proxy_detected 往返丢失")
	}
	// omitempty 纪律：false 不落键（offer 载荷保持既有形态，旧端零感知）
	plain, err := (&Signal{Version: SignalVersion, Phase: PhaseOffer,
		PeerID: "12D3KooWDemoPeerIDPlaceholder00000000000000000000000000",
		Addrs:  []string{"/ip4/1.2.3.4/udp/64158/quic-v1"}}).Marshal()
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	if strings.Contains(plain, "proxy_detected") {
		t.Fatalf("false 不得落键: %s", plain)
	}

	if _, err := ParseSignal(`{"v":99}`); err == nil {
		t.Fatal("wrong version should be rejected")
	}
	if _, err := ParseSignal(`{"v":1}`); err == nil {
		t.Fatal("missing peer_id/addrs should be rejected")
	}
}

func TestCollectFiltersLoopbackAndKeepsQuic(t *testing.T) {
	// 回环-only host：候选应为空（loopback 永不对外通告——生产语义）
	loopOnly, _ := newTestHosts(t)
	if addrs, _ := Collect(loopOnly, nil); len(addrs) != 0 {
		t.Fatalf("loopback-only host must advertise nothing, got %v", addrs)
	}

	// 全接口 host：过滤掉 loopback，保留带 quic-v1 的真实地址。
	// GitHub runner / 本机都有非回环接口；极端环境（无网）下退化跳过。
	wild, err := New(Options{})
	if err != nil {
		t.Fatalf("wild host: %v", err)
	}
	defer func() { _ = wild.Close() }()
	addrs, _ := Collect(wild, nil)
	for _, a := range addrs {
		if strings.Contains(a, "127.0.0.1") || strings.Contains(a, "/ip6/::1") {
			t.Fatalf("candidate %q contains loopback", a)
		}
		if !strings.Contains(a, "quic-v1") {
			t.Fatalf("candidate %q is not quic-v1", a)
		}
	}
}

// TestDialTwoHostsMutual 端到端：双向互拨（glare 仲裁）→ 建连 → 开流回环。
func TestDialTwoHostsMutual(t *testing.T) {
	a, b := newTestHosts(t)

	// 处理器必须先于 OpenStream 注册——多流协商在开流时就发生
	b.h.SetStreamHandler(ProtocolID, func(s network.Stream) {
		buf := make([]byte, 64)
		n, _ := s.Read(buf)
		if n > 0 {
			_, _ = s.Write(buf[:n])
		}
		_ = s.Close()
	})

	ctx := context.Background()
	targetB, err := (&Signal{PeerID: b.PeerID().String(), Addrs: b.Addrs()}).Target()
	if err != nil {
		t.Fatalf("target b: %v", err)
	}
	targetA, err := (&Signal{PeerID: a.PeerID().String(), Addrs: a.Addrs()}).Target()
	if err != nil {
		t.Fatalf("target a: %v", err)
	}

	// 同时互拨：任意方向先完成即算建连（另一方向的 Connect 由 swarm
	// 去重/仲裁，失败是正常路径）
	errCh := make(chan error, 2)
	go func() {
		_, err := Dial(ctx, a, targetB, 8*time.Second)
		errCh <- err
	}()
	go func() {
		_, err := Dial(ctx, b, targetA, 8*time.Second)
		errCh <- err
	}()
	failed := 0
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			failed++
		}
	}
	if failed == 2 {
		t.Fatal("mutual dial: both directions failed (glare not arbitrated?)")
	}

	// 建连后开流做一次字节往返。互拨后可能存在两条方向相反的连接——先看清
	// swarm 的收敛状态再开流（诊断用日志，稳定后移除）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(a.h.Network().ConnsToPeer(b.PeerID())) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, c := range a.h.Network().ConnsToPeer(b.PeerID()) {
		t.Logf("conn a→b: dir=%v local=%s remote=%s", c.Stat().Direction, c.LocalMultiaddr(), c.RemoteMultiaddr())
	}

	payload := []byte("devpilot-direct-handshake")
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		stream, err := a.OpenStream(ctx, b.PeerID())
		if err != nil {
			lastErr = err
			time.Sleep(200 * time.Millisecond)
			continue
		}
		_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := stream.Write(payload); err != nil {
			lastErr = err
			_ = stream.Close()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		buf := make([]byte, len(payload))
		n, readErr := stream.Read(buf)
		_ = stream.Close()
		// 服务端写完即关流：末次 Read 常见「数据 + EOF」同帧返回，是流的
		// 正常收尾形态——只要数据齐了就不算失败
		if readErr != nil && readErr != io.EOF {
			lastErr = readErr
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if n != len(payload) || string(buf[:n]) != string(payload) {
			t.Fatalf("attempt %d round trip mismatch: n=%d %q", attempt, n, buf[:n])
		}
		return // 成功
	}
	t.Fatalf("stream round trip failed after retries: %v", lastErr)
}
