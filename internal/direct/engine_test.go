package direct

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	pkgdirect "github.com/devpilot-app/hook/pkg/direct"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/pion/stun/v3"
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
		// 注入干净地址表：本机若真有 fake-ip 接口（开发机上 Shadowrocket 的
		// utun），默认的 InterfaceAddrs 会让 proxy_detected 翻真，断言失去
		// 确定性——本用例要钉的是「正常环境不带该位」
		LocalAddrs: func() []net.Addr {
			return []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.1.134"), Mask: net.CIDRMask(24, 32)}}
		},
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
	if answer.ProxyDetected {
		t.Fatal("干净地址表不得带 proxy_detected")
	}

	// 手机按 answer 互拨（hook 侧的互拨 goroutine 也在跑，双方交叉收敛）
	hookTarget, err := answer.Target()
	if err != nil {
		t.Fatalf("hook target: %v", err)
	}
	// 测试环境注意（2026-12-08 根治恒定 5s 时序 flake）：libp2p 对含本地地址
	// 的拨号整体用 defaultDialTimeoutLocal=5s，且 Connect 要等**全部**候选
	// 拨完才返回——hook 在本机通告多条 v6 临时地址时，拨不通的那些会把它
	// 拖到 5s 边缘（基线此测试恒定耗时 5.07s，时序稍变即红；生产候选全在
	// 公网，无此形态）。本测试要验的是「连接建立后的流 + 管道」，所以拨号
	// 只要求尽快拿到**一条**可用连接：短超时重试，拿到即走。
	var conn network.Conn
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := pkgdirect.Dial(ctx, phone, hookTarget, 1500*time.Millisecond); err == nil {
			conn = c
			break
		}
	}
	if conn == nil {
		t.Fatal("phone dial to hook: no connection within 8s")
	}

	// 开流并做字节往返：窗口校验放行（offer 已开窗）→ 管道到假 sshd。
	//
	// 为何带重试（2026-12-08，全量并行 -race 下实证）：hook 侧的互拨协程在
	// 后台跑满 windowTTL=30s（每 8s 一拍），与本测试的拨号并发——双方各建
	// 一条连接时 swarm 的 SimultaneousConnect 仲裁会关掉其中一条。若流恰好
	// 开在「即将被仲裁掉」的连接上，它关闭后对端回 stateless reset
	// （单跑 10/10 绿、全量并行负载下才出现，即时序依赖的直接证据）。
	// 这是互拨语义的固有形态（生产同样两条连接竞争），不是产品缺陷：
	// 仲裁后总有一条连接存活。所以整段「开流→写→读」原样重试，落到存活
	// 连接上即成功；只在整体预算耗尽后才判负。
	var stream network.Stream
	payload := []byte("ssh-through-the-window")
	roundDeadline := time.Now().Add(8 * time.Second)
	for {
		stream, err = phone.OpenStream(ctx, hookTarget.ID)
		if err == nil {
			_ = stream.SetReadDeadline(time.Now().Add(3 * time.Second))
			if _, werr := stream.Write(payload); werr == nil {
				buf := make([]byte, len(payload))
				if _, rerr := io.ReadFull(stream, buf); rerr == nil {
					if string(buf) != string(payload) {
						_ = stream.Close()
						t.Fatalf("pipe mismatch: %q", buf)
					}
					_ = stream.Close()
					return // 字节往返成功
				}
			}
			_ = stream.Reset()
		}
		if time.Now().After(roundDeadline) {
			t.Fatalf("open stream + roundtrip: %v (8s 内未落到存活连接)", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestEngineAnswerCarriesProxyDetected answer 自报代理 TUN 在场：本端接口
// 表有 fake-ip 段（198.18/15）地址时 ProxyDetected 必须置位——手机端据此
// 把打洞失败文案指向 Mac 的代理（2026-12-09）。LocalAddrs 注入缝保证测试
// 不依赖真机环境（同 TestEngineOfferToPipe 的干净表对照，双向都钉）。
func TestEngineAnswerCarriesProxyDetected(t *testing.T) {
	echoAddr := newEchoTCPServer(t)
	now := time.Now()
	answers := make(chan wire.P2PSignal, 2)
	engine := NewEngine(Options{
		DaemonID:        "dd_proxy",
		SSHPort:         portOf(echoAddr),
		Logger:          testLogger(t),
		Now:             func() time.Time { return now },
		SSHFingerprints: func() []string { return nil },
		SendSignal:      func(s wire.P2PSignal) error { answers <- s; return nil },
		LocalAddrs: func() []net.Addr {
			// NE TUN 客户端在本机挂的 fake-ip 接口地址形态
			return []net.Addr{&net.IPNet{IP: net.ParseIP("198.18.0.1"), Mask: net.CIDRMask(16, 32)}}
		},
	})
	ctx := context.Background()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("engine start: %v", err)
	}
	defer engine.Stop()

	phone, err := pkgdirect.New(pkgdirect.Options{})
	if err != nil {
		t.Fatalf("phone host: %v", err)
	}
	defer func() { _ = phone.Close() }()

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
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: "offer-proxy",
		DaemonID: "dd_proxy", DeviceID: "dv_phone",
		Body: text, TS: now.Unix(),
	})

	select {
	case s := <-answers:
		parsed, err := pkgdirect.ParseSignal(s.Body)
		if err != nil {
			t.Fatalf("answer body: %v", err)
		}
		if !parsed.ProxyDetected {
			t.Fatal("fake-ip 接口在场时 answer 必须带 proxy_detected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("answer did not arrive")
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

// TestEngineStartBuildsHost 启动即建 host 且身份稳定：peer ID 换 = 手机侧
// 已知主机绑定全部失效（正确性事故）。窗口/授权链路照常工作。
func TestEngineStartBuildsHost(t *testing.T) {
	echoAddr := newEchoTCPServer(t)
	engine := NewEngine(Options{
		DaemonID: "dd_rebuild", SSHPort: portOf(echoAddr),
		Logger:          testLogger(t),
		SSHFingerprints: func() []string { return []string{"SHA256:fp"} },
		SendSignal:      func(wire.P2PSignal) error { return nil },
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

	// 授权链路照常：新 offer 开窗 → authorize 放行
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
		t.Fatal("窗口应正常放行新 offer")
	}
}

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newLocalSTUNResponder 在回环起一个最小 STUN Binding 响应器（internal 包
// 引用不到 pkg/direct 的测试助手）。返回 "host:port"。
func newLocalSTUNResponder(t *testing.T) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stun responder listen: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var m stun.Message
			m.Raw = append([]byte(nil), buf[:n]...)
			if m.Decode() != nil || m.Type != stun.BindingRequest {
				continue
			}
			ua, ok := addr.(*net.UDPAddr)
			if !ok {
				continue
			}
			out, err := stun.Build(
				stun.NewTransactionIDSetter(m.TransactionID),
				stun.BindingSuccess,
			)
			if err != nil {
				continue
			}
			xor := stun.XORMappedAddress{IP: ua.IP, Port: ua.Port}
			if xor.AddTo(out) != nil {
				continue
			}
			_, _ = conn.WriteTo(out.Raw, addr)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr)
}

// TestSetSTUNServersConcurrentWithKeepalive 回归钉（2026-12-08 review 实锤）：
// SetSTUNServers 在锁内整体替换 stunSrvs；startKeepalive 必须在锁内读它。
// 此前 startKeepalive 解锁后才拷贝切片（bypass 清理时把锁边界改坏——原版
// 是锁内取的），与本测试同形态的并发下 -race 报 engine.go DATA RACE。
// 用可达的本地 STUN 响应器，避免探测超时拖慢测试。
func TestSetSTUNServersConcurrentWithKeepalive(t *testing.T) {
	stun := newLocalSTUNResponder(t)
	echo := newEchoTCPServer(t)
	engine := NewEngine(Options{DaemonID: "dd_race", SSHPort: portOf(echo), Logger: testLogger(t),
		SSHFingerprints: func() []string { return nil }, SendSignal: func(wire.P2PSignal) error { return nil }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer engine.Stop()

	spec := "stun=" + stun.String()
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); engine.SetSTUNServers([]string{spec}) }()
		go func() { defer wg.Done(); engine.startKeepalive(ctx) }()
	}
	wg.Wait()

	// 并发段只负责触发 race 检测。收敛后断言状态自洽：STUN 列表 =
	// 归一化后的那一条。
	engine.mu.Lock()
	got := append([]string(nil), engine.stunSrvs...)
	engine.mu.Unlock()
	if len(got) != 1 || got[0] != stun.String() {
		t.Fatalf("并发后 stunSrvs 应为 [%s]，得 %v", stun.String(), got)
	}

	// 保活映射单独断言：并发段里 30 次调用互相 Stop 对方刚起的循环，「最后
	// 完成的不一定是最后调用的」——并发结束时可能没有存活的保活循环，这是
	// 测试构造的固有性质而非产品缺陷（生产中 SetSTUNServers 由单一 OnFeatures
	// 回调串行调用）。所以收敛后**确定性地**再起一次，断言它能探到映射。
	engine.startKeepalive(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := engine.Status(); s["public_mapping"] != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("收敛后启动的 STUN 保活未产出映射")
}
