//go:build darwin

package localnet

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"
)

func stubVersion(t *testing.T, v string, err error) {
	t.Helper()
	old := osProductVersion
	osProductVersion = func() (string, error) { return v, err }
	t.Cleanup(func() { osProductVersion = old })
}

// stubInterfaces 造假接口表与其地址(net.Interface.Addrs 是真实系统调用,
// 经 interfaceAddrs 缝注入)。
func stubInterfaces(t *testing.T, ifs []net.Interface, addrs map[string][]net.Addr) {
	t.Helper()
	oldIfs, oldAddrs := interfaces, interfaceAddrs
	interfaces = func() ([]net.Interface, error) { return ifs, nil }
	interfaceAddrs = func(ifi net.Interface) ([]net.Addr, error) {
		return addrs[ifi.Name], nil
	}
	t.Cleanup(func() { interfaces, interfaceAddrs = oldIfs, oldAddrs })
}

func stubDial(t *testing.T, dialed *[]string) {
	t.Helper()
	old := dialUDP
	dialUDP = func(network string, laddr, raddr *net.UDPAddr) (udpConn, error) {
		*dialed = append(*dialed, network+"|"+raddr.String())
		return fakeConn{}, nil
	}
	t.Cleanup(func() { dialUDP = old })
}

func stubTrigger(t *testing.T, f func() int) {
	t.Helper()
	old := trigger
	trigger = f
	t.Cleanup(func() { trigger = old })
}

type fakeConn struct{}

func (fakeConn) Write(b []byte) (int, error) { return len(b), nil }
func (fakeConn) Close() error                { return nil }

func ipnet(cidr string) *net.IPNet {
	_, n, _ := net.ParseCIDR(cidr)
	return n
}

func TestVersionMajor(t *testing.T) {
	cases := map[string]int{"26.6.2": 26, "15.1": 15, "14.7.1": 14, "10": 10, "": 0, "beta": 0}
	for in, want := range cases {
		if got := versionMajor(in); got != want {
			t.Fatalf("versionMajor(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestSupported(t *testing.T) {
	stubVersion(t, "14.7.1", nil)
	if supported() {
		t.Fatal("macOS 14 不受本地网络隐私管辖")
	}
	stubVersion(t, "15.0", nil)
	if !supported() {
		t.Fatal("macOS 15 起受管辖")
	}
	stubVersion(t, "", errors.New("boom"))
	if supported() {
		t.Fatal("sysctl 失败应视为不支持")
	}
}

// TestCollectTargetsV6 每个链路本地 v6 随机化 2 个变体:前缀保留、host 随机;
// 无广播位的接口不产生目标。
func TestCollectTargetsV6(t *testing.T) {
	ll := "fe80::1234:5678:9abc:def0/64"
	addrs := map[string][]net.Addr{
		"en0":   {ipnet(ll)},
		"awdl0": {ipnet(ll)},
	}
	stubInterfaces(t, []net.Interface{
		{Name: "en0", Index: 1, Flags: net.FlagUp | net.FlagBroadcast},
		{Name: "awdl0", Index: 2, Flags: net.FlagUp | net.FlagBroadcast}, // connect 可能失败,但目标应生成
		{Name: "utun5", Index: 3, Flags: net.FlagUp},                     // 无广播位:排除
		{Name: "lo0", Index: 4, Flags: net.FlagUp | net.FlagBroadcast},   // 无地址:不产生
	}, addrs)

	targets := collectTargets()
	if len(targets) != 4 { // en0 ×2 + awdl0 ×2
		t.Fatalf("targets = %d, want 4", len(targets))
	}
	prefixSeen, hostSeen := map[string]bool{}, map[string]bool{}
	for _, tg := range targets {
		if tg.network != "udp6" || tg.addr.Port != discardPort || tg.addr.Zone == "" {
			t.Fatalf("bad target %+v", tg)
		}
		ip := tg.addr.IP
		if !isV6LinkLocal(ip) {
			t.Fatalf("not link-local: %s", ip)
		}
		prefixSeen[string(ip[:8])] = true
		hostSeen[string(ip[8:])] = true
	}
	if len(prefixSeen) != 1 {
		t.Fatalf("/64 前缀应保留, got %d 种", len(prefixSeen))
	}
	if len(hostSeen) < 2 {
		t.Fatalf("host 部分应随机化, got %d 种", len(hostSeen))
	}
}

// TestCollectTargetsV4Fallback 无 v6 链路本地的接口在其 IPv4 前缀内补位,
// 且不得落在网络地址/广播地址/本机地址上。
func TestCollectTargetsV4Fallback(t *testing.T) {
	addrs := map[string][]net.Addr{"en0": {ipnet("192.168.1.134/24")}}
	stubInterfaces(t, []net.Interface{{Name: "en0", Index: 1, Flags: net.FlagUp | net.FlagBroadcast}}, addrs)

	targets := collectTargets()
	if len(targets) != 1 {
		t.Fatalf("targets = %d, want 1", len(targets))
	}
	ip := targets[0].addr.IP.To4()
	if ip == nil || targets[0].network != "udp4" || targets[0].addr.Port != discardPort {
		t.Fatalf("bad target %+v", targets[0])
	}
	if ip[0] != 192 || ip[1] != 168 || ip[2] != 1 {
		t.Fatalf("应落在 /24 前缀内: %s", ip)
	}
	if ip[3] == 0 || ip[3] == 255 || ip.Equal(net.IPv4(192, 168, 1, 134)) {
		t.Fatalf("不得命中网络/广播/本机地址: %s", ip)
	}
}

func TestTriggerCountsDialed(t *testing.T) {
	addrs := map[string][]net.Addr{"en0": {ipnet("fe80::aaaa:bbbb:cccc:dddd/64")}}
	stubInterfaces(t, []net.Interface{{Name: "en0", Index: 1, Flags: net.FlagUp | net.FlagBroadcast}}, addrs)
	var dialed []string
	stubDial(t, &dialed)
	if n := trigger(); n != 2 {
		t.Fatalf("trigger = %d, want 2(每 LL 地址 2 个变体)", n)
	}
	if len(dialed) != 2 {
		t.Fatalf("dialed = %d, want 2", len(dialed))
	}
}

func TestTriggerDialFailureIgnored(t *testing.T) {
	addrs := map[string][]net.Addr{"en0": {ipnet("fe80::aaaa:bbbb:cccc:dddd/64")}}
	stubInterfaces(t, []net.Interface{{Name: "en0", Index: 1, Flags: net.FlagUp | net.FlagBroadcast}}, addrs)
	old := dialUDP
	dialUDP = func(string, *net.UDPAddr, *net.UDPAddr) (udpConn, error) {
		return nil, errors.New("no route to host")
	}
	t.Cleanup(func() { dialUDP = old })
	if n := trigger(); n != 0 {
		t.Fatalf("connect 全败时 trigger = %d, want 0", n)
	}
}

// TestRequestOnStart 首轮成功即收工;全失败试满节奏;取消路径立即返回。
func TestRequestOnStart(t *testing.T) {
	stubVersion(t, "26.0", nil)
	oldDelays := requestDelays
	requestDelays = []time.Duration{0, 0, 0}
	t.Cleanup(func() { requestDelays = oldDelays })

	t.Run("firstTryWins", func(t *testing.T) {
		calls := 0
		stubTrigger(t, func() int { calls++; return 3 })
		var buf bytes.Buffer
		requestOnStart(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)))
		if calls != 1 {
			t.Fatalf("首轮成功不应重试, calls = %d", calls)
		}
		if !bytes.Contains(buf.Bytes(), []byte("candidates=3")) {
			t.Fatalf("成功行应带 candidates: %s", buf.String())
		}
	})

	t.Run("exhaustsSchedule", func(t *testing.T) {
		calls := 0
		stubTrigger(t, func() int { calls++; return 0 })
		var buf bytes.Buffer
		requestOnStart(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)))
		if calls != len(requestDelays) {
			t.Fatalf("全失败应试满 %d 轮, got %d", len(requestDelays), calls)
		}
	})

	t.Run("ctxCancelled", func(t *testing.T) {
		calls := 0
		stubTrigger(t, func() int { calls++; return 0 })
		// 第一拍零延迟先跑掉,第二拍长延迟等在已取消的 ctx 上
		oldDelays := requestDelays
		requestDelays = []time.Duration{0, time.Hour, 0}
		defer func() { requestDelays = oldDelays }()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		requestOnStart(ctx, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
		if calls != 1 {
			t.Fatalf("取消后不应继续, calls = %d", calls)
		}
	})
}

func TestRequestOnStartUnsupported(t *testing.T) {
	stubVersion(t, "14.7.1", nil)
	var buf bytes.Buffer
	requestOnStart(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)))
	if !bytes.Contains(buf.Bytes(), []byte("not applicable")) {
		t.Fatalf("应记一行 not applicable: %s", buf.String())
	}
}
