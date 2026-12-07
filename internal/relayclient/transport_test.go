package relayclient

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devpilot-app/hook/internal/event"
)

// ---- 测试辅助 ----

// syncBuffer 并发安全的日志缓冲（waiter/sender/watcher 多协程同写）。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func newTestLogger(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// ---- 内置拨号器 / fake-ip 判定（纯结构）----

func TestBuiltinDialerKeepAlive(t *testing.T) {
	d := newCycleDialer(Config{})
	if d.Timeout != dialTimeout {
		t.Fatalf("默认拨号超时应为 %v，得到 %v", dialTimeout, d.Timeout)
	}
	ka := d.KeepAliveConfig
	if !ka.Enable || ka.Idle != keepAliveIdle || ka.Interval != keepAliveInterval || ka.Count != keepAliveCount {
		t.Fatalf("keepalive 定尺不符: %+v（期望 %v/%v×%d——默认 15s+9×15s≈150s 是 TUN 拆除卡死时长的来源）",
			ka, keepAliveIdle, keepAliveInterval, keepAliveCount)
	}
	d2 := newCycleDialer(Config{DialTimeout: 2 * time.Second})
	if d2.Timeout != 2*time.Second {
		t.Fatalf("DialTimeout 缝未生效: %v", d2.Timeout)
	}
}

func TestIsFakeIPTunnelAddr(t *testing.T) {
	cases := map[string]bool{
		"198.18.0.1":     true,  // fake-ip 段下界（utun 自身地址的典型形态）
		"198.19.255.255": true,  // /15 上界
		"198.17.0.1":     false, // 段前
		"198.20.0.1":     false, // 段后
		"10.0.0.5":       false,
		"127.0.0.1":      false,
	}
	for in, want := range cases {
		if got := isFakeIPTunnelAddr(net.ParseIP(in)); got != want {
			t.Fatalf("%s → %v，期望 %v", in, got, want)
		}
	}
	if isFakeIPTunnelAddr(net.ParseIP("::1")) {
		t.Fatal("IPv6 不应判为 fake-ip")
	}
	if isFakeIPTunnelAddr(nil) {
		t.Fatal("nil 不应判为 fake-ip")
	}
}

// TestAddrIPHandlesDialAddrs 钉死 v0.12.2 的重连风暴：拨号捕获的本地地址
// 是 *net.TCPAddr，addrIP 认不出会导致地址监视把每条连接都判成「消失」。
func TestAddrIPHandlesDialAddrs(t *testing.T) {
	tcp := &net.TCPAddr{IP: net.ParseIP("198.18.0.1"), Port: 64876}
	if got := addrIP(tcp); got == nil || got.String() != "198.18.0.1" {
		t.Fatalf("*net.TCPAddr 应解析出 IP，得到 %v", got)
	}
	udp := &net.UDPAddr{IP: net.ParseIP("192.168.1.1"), Port: 53}
	if got := addrIP(udp); got == nil {
		t.Fatal("*net.UDPAddr 应解析出 IP")
	}
	ipnet := &net.IPNet{IP: net.ParseIP("192.168.1.134"), Mask: net.CIDRMask(24, 32)}
	if got := addrIP(ipnet); got == nil {
		t.Fatal("*net.IPAddr/IPNet 应解析出 IP")
	}
}

// ---- 每周期全新客户端 + 周期回收 ----

type closeCountingTransport struct {
	inner  *http.Transport
	closes atomic.Int32
}

func (t *closeCountingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.inner.RoundTrip(r)
}

func (t *closeCountingTransport) CloseIdleConnections() {
	t.closes.Add(1)
	t.inner.CloseIdleConnections()
}

func TestCycleClientRecycledBetweenCycles(t *testing.T) {
	fake := newFakeRelay()
	fake.waitStatus = http.StatusInternalServerError // 每个周期一拍即败，驱动 Run 快速换周期
	srv := fake.serve(t)
	defer srv.Close()

	var factoryCalls atomic.Int32
	var lastTransport atomic.Pointer[closeCountingTransport]
	client, err := New(Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: openWAL(t), Registry: event.NewRegistry(),
		BackoffMin: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
		NewHTTPClient: func() *http.Client {
			factoryCalls.Add(1)
			tr := &closeCountingTransport{inner: &http.Transport{}}
			lastTransport.Store(tr)
			return &http.Client{Transport: tr}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// ≥2 个周期各建一次客户端，且失败周期的连接池被回收——死连接不跨周期存活。
	waitFor(t, 3*time.Second, func() bool {
		return factoryCalls.Load() >= 2 && lastTransport.Load() != nil && lastTransport.Load().closes.Load() >= 1
	})
}

// ---- 本地地址监视：地址消失 → 不退避立即重建 ----

func TestLocalAddrGoneRestartsImmediately(t *testing.T) {
	fake := newFakeRelay()
	srv := fake.serve(t)
	defer srv.Close()

	var alive atomic.Bool
	alive.Store(true)
	var logBuf syncBuffer
	logger := newTestLogger(&logBuf)

	client, err := New(Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: openWAL(t), Registry: event.NewRegistry(),
		Logger: logger,
		// 请求预算拉大到 10s：若地址监视失灵，周期要等 10s 超时才换——
		// 断言窗口 2.5s 内出现新周期即可证明是监视在起作用。
		WaitTimeout:      10 * time.Second,
		BackoffMin:       10 * time.Millisecond,
		BackoffMax:       20 * time.Millisecond,
		NetWatchInterval: 50 * time.Millisecond,
		InterfaceAddrs: func() ([]net.Addr, error) {
			if alive.Load() {
				return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(32, 32)}}, nil
			}
			return []net.Addr{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	// 首周期起来并捕获到链路本地地址。
	waitFor(t, 3*time.Second, func() bool {
		return client.cycleLocalAddrs() != nil && fake.waitCount.Load() >= 1
	})
	waitFor(t, 3*time.Second, func() bool { return strings.Count(logBuf.String(), "connected to relay") == 1 })

	// 地址从接口表消失（TUN 拆除形态）→ 周期应被立刻取消、不退避直启新周期。
	alive.Store(false)
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		n := strings.Count(logBuf.String(), "connected to relay")
		if n >= 2 && strings.Contains(logBuf.String(), "local address no longer assigned") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("地址消失后 2.5s 内未重建周期。\n日志：\n%s", logBuf.String())
}

// ---- h2 黑洞测试服：门控 conn 模拟「TCP 栈在、读侧死」的真实黑洞 ----
//
// handler 挂起不算黑洞——http2.Server 的帧读取循环独立于 handler，PING 照样
// 有 PONG，连接依然健康。生产形态（TUN 拆除）是整条路径死掉：对端什么都收
// 不到。门控 conn 在 Read 上永久阻塞，精确复刻该形态。

type gatedConn struct {
	net.Conn
	poisoned atomic.Bool
	release  chan struct{} // 关闭即退出黑洞——否则 srv.Close 的 WaitGroup 永不归零
}

func (c *gatedConn) Read(b []byte) (int, error) {
	if c.poisoned.Load() {
		<-c.release // 阻塞模拟上游死掉的路径（无 FIN/RST）；测试收尾时放行
	}
	return c.Conn.Read(b)
}

type gatedListener struct {
	net.Listener
	mu             sync.Mutex
	first          *gatedConn
	all            []*gatedConn
	holdAfterFirst atomic.Bool    // 拉闸后扣住后续 Accept（复刻「换路前无处可拨」）
	resume         chan struct{}  // 关闭 = 放行一个被扣住的 Accept（周期 2 的拨号）
	released       chan struct{}  // 测试收尾，卡在 Accept 里的协程退场
}

func (l *gatedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		gc := &gatedConn{Conn: c, release: make(chan struct{})}
		l.mu.Lock()
		if l.first == nil {
			l.first = gc
		}
		l.all = append(l.all, gc)
		l.mu.Unlock()
		if !l.holdAfterFirst.Load() {
			return gc, nil
		}
		select {
		case <-l.resume:
			// 换路完成：随 resume 到来的这个连接直接放行（周期 2 的拨号）。
			l.holdAfterFirst.Store(false)
			return gc, nil
		default:
			// 仍被扣住：立即关闭（客户端 TLS 握手立刻 EOF = 快败），
			// 继续循环；resume 之后的新连接不再进这个分支。
			_ = gc.Close()
		}
	}
}

// poisonFirst 把第一条连接黑洞化并扣住后续 Accept——复刻 TUN 拆除形态：
// 既有连接死掉、新拨号无处可去（h2 传输层会为死连接透明重拨，只毒连接
// 挡不住周期内自愈）。
func (l *gatedListener) poisonFirst() {
	l.holdAfterFirst.Store(true)
	l.mu.Lock()
	f := l.first
	l.mu.Unlock()
	if f != nil {
		f.poisoned.Store(true)
	}
}

// resumeAccept 放行一个被扣住的拨号（换路完成，周期 2 的新连接可进来）。
func (l *gatedListener) resumeAccept() {
	if l.resume != nil {
		close(l.resume)
	}
}

// releaseAll 放行所有黑洞里的 Read 并解散 Accept（测试收尾用，先于 srv.Close 执行）。
func (l *gatedListener) releaseAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, gc := range l.all {
		select {
		case <-gc.release: // 已放行
		default:
			close(gc.release)
		}
	}
	select {
	case <-l.released: // 已放行
	default:
		close(l.released)
	}
}

// newGatedH2Server 起 TLS+HTTP/2 测试服，返回 (server, 拉闸函数, wait 计数)。
// handler 对每次 wait 回 204。
func newGatedH2Server(t *testing.T) (*httptest.Server, *gatedListener, *atomic.Int32) {
	t.Helper()
	var waits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		waits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gl := &gatedListener{Listener: raw, resume: make(chan struct{}), released: make(chan struct{})}
	srv.Listener = gl
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// Cleanup 后进先出：先放行黑洞里的 Read，srv.Close 的 WaitGroup 才能收敛。
	t.Cleanup(gl.releaseAll)
	return srv, gl, &waits
}

// gatedH2Config 是走 h2 测试服的最小客户端配置。
func gatedH2Config(t *testing.T, srv *httptest.Server, waitTimeout time.Duration) Config {
	t.Helper()
	return Config{
		RelayURL: srv.URL, Credential: credential, DaemonID: "dd_test",
		WAL: openWAL(t), Registry: event.NewRegistry(),
		WaitTimeout:           waitTimeout,
		h2SendPingTimeout:     300 * time.Millisecond,
		h2PingTimeout:         200 * time.Millisecond,
		tlsInsecureSkipVerify: true,
		NetWatchInterval:      -1, // 关闭地址监视，单独验传输层机制
	}
}

// TestH2HealthCheckClosesSilentConn：黑洞化后健康检查应在秒级判死，
// 而不是耗满 40s 请求预算（修复前形态：3×40s ≈ 两分钟假死）。
func TestH2HealthCheckClosesSilentConn(t *testing.T) {
	srv, gl, waits := newGatedH2Server(t)
	client, err := New(gatedH2Config(t, srv, 25*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		// 等首个 204 落到客户端后拉闸——waiter 立即重试的下一拍写进死连接。
		waitFor(t, 5*time.Second, func() bool { return waits.Load() >= 1 })
		time.Sleep(50 * time.Millisecond)
		gl.poisonFirst()
	}()

	start := time.Now()
	err = client.runOnce(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("黑洞化连接应导致周期失败（健康检查关闭连接），而不是静默挂着")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("周期以请求超时收场——h2 健康检查未生效（耗时 %v）：%v", elapsed, err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("健康检查判死应在秒级，实际 %v：%v", elapsed, err)
	}
}
