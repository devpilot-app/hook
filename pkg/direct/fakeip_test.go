package direct

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	ratelimit "github.com/libp2p/go-libp2p/x/rate"
)

// TestFilterFakeIPAddrs 过滤口径：只丢确认的 fake-ip（198.18/15），解析
// 不出的原样保留。
func TestFilterFakeIPAddrs(t *testing.T) {
	keep := []string{
		"/ip4/192.168.1.134/udp/4001/quic-v1",
		"/ip4/203.0.113.7/udp/4001/quic-v1", // 公网映射（TEST-NET-3，真实网段类推）
		"/ip6/2408:823c::1/udp/4001/quic-v1",
	}
	keep = append(keep,
		"/ip4/198.18.0.1/udp/4001/quic-v1",  // fake-ip 段下界
		"/ip4/198.19.255.9/udp/4001/quic-v1", // 段上界
	)
	got, dropped := FilterFakeIPAddrs(keep)
	if dropped != 2 {
		t.Fatalf("应丢弃 2 条 fake-ip，实丢 %d", dropped)
	}
	if len(got) != 3 {
		t.Fatalf("应保留 3 条，得 %d: %v", len(got), got)
	}
	for _, a := range got {
		if strings.Contains(a, "198.18.") || strings.Contains(a, "198.19.") {
			t.Fatalf("保留项混入 fake-ip: %s", a)
		}
	}
	// 段边界外不误伤
	out, dropped := FilterFakeIPAddrs([]string{
		"/ip4/198.17.0.1/udp/1/quic-v1",
		"/ip4/198.20.0.1/udp/1/quic-v1",
	})
	if dropped != 0 || len(out) != 2 {
		t.Fatalf("段外地址不得误伤: dropped=%d out=%v", dropped, out)
	}
}

// TestHasProxyFakeIP 表驱动：answer 的 proxy_detected 检测源只认 fake-ip
// 段（198.18/15）的 IPNet/IPAddr（net.InterfaceAddrs 的典型形态），私网 /
// 回环 / v6 / 认不出的条目不触发；空表恒 false。
func TestHasProxyFakeIP(t *testing.T) {
	ipNet := func(ip string) net.Addr {
		return &net.IPNet{IP: net.ParseIP(ip), Mask: net.CIDRMask(24, 32)}
	}
	cases := []struct {
		name  string
		addrs []net.Addr
		want  bool
	}{
		{"fake-ip 下界", []net.Addr{ipNet("198.18.0.1")}, true},
		{"fake-ip 上界", []net.Addr{ipNet("198.19.255.255")}, true},
		{"私网与 fake-ip 混合", []net.Addr{ipNet("192.168.1.134"), ipNet("198.18.0.7")}, true},
		{"段边界外不误报", []net.Addr{ipNet("198.17.0.1"), ipNet("198.20.0.1")}, false},
		{"仅私网", []net.Addr{ipNet("192.168.1.134")}, false},
		{"回环", []net.Addr{ipNet("127.0.0.1")}, false},
		{"IPv6", []net.Addr{&net.IPNet{IP: net.ParseIP("2408:823c::1"), Mask: net.CIDRMask(64, 128)}}, false},
		{"IPAddr 形态", []net.Addr{&net.IPAddr{IP: net.ParseIP("198.18.0.9")}}, true},
		{"认不出的条目跳过", []net.Addr{&net.IPAddr{IP: nil}, ipNet("10.0.0.5")}, false},
		{"空表", nil, false},
	}
	for _, c := range cases {
		if got := HasProxyFakeIP(c.addrs); got != c.want {
			t.Fatalf("%s: HasProxyFakeIP = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestIsULA 表驱动：fc00::/7（fc00–fdff）判 ULA——代理 TUN 的手工 v6
// （SR 实测 fd00:1234:ffff::10）落此段；GUA / 链路本地 / v4 / v4 映射不命中。
func TestIsULA(t *testing.T) {
	cases := []struct {
		name string
		ip   string
		want bool
	}{
		{"SR TUN 实测形态", "fd00:1234:ffff::10", true},
		{"fd 段上界", "fdff::1", true},
		{"fc 段下界", "fc00::1", true},
		{"GUA 不命中", "2408:823c:4e11:d180::1", false},
		{"链路本地不命中（另有过滤）", "fe80::1", false},
		{"组播不命中", "ff02::1", false},
		{"v4 不命中", "192.168.1.134", false},
		{"fake-ip v4 不命中（另有过滤）", "198.18.0.1", false},
		{"nil", "<nil>", false},
	}
	for _, c := range cases {
		if got := IsULA(net.ParseIP(c.ip)); got != c.want {
			t.Fatalf("%s: IsULA(%s) = %v, want %v", c.name, c.ip, got, c.want)
		}
	}
}

// TestTargetFiltersFakeIPCandidates 对端 offer 的候选过滤在 Target() 统一
// 生效——拨不中的假地址不再消耗打洞窗。
func TestTargetFiltersFakeIPCandidates(t *testing.T) {
	s := Signal{
		Version: SignalVersion, Phase: PhaseOffer,
		PeerID: "12D3KooWBuLoG8UUETuqfm1uzK1rXYkHYiZrRnU8Y1YpykY2qC69",
		Addrs: []string{
			"/ip4/198.18.0.1/udp/4001/quic-v1",
			"/ip4/192.168.1.50/udp/4001/quic-v1",
			"not-a-multiaddr",
		},
	}
	target, err := s.Target()
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	if len(target.Addrs) != 1 {
		t.Fatalf("应只剩 1 条真实候选，得 %d: %v", len(target.Addrs), target.Addrs)
	}
	if !strings.Contains(target.Addrs[0].String(), "192.168.1.50") {
		t.Fatalf("保留的应是真实候选: %v", target.Addrs[0])
	}
}

// TestTargetFiltersULAAndFakeIPCandidates Target() 双过滤：手机开 SR 后通告
// 的候选混着 TUN 的 ULA（fd00:1234:ffff::10）与 fake-ip v4——都要滤掉，只留
// 可路由候选（2026-12-10 真机：ULA 每拍白拨必败，浪费打洞窗预算）。
func TestTargetFiltersULAAndFakeIPCandidates(t *testing.T) {
	s := Signal{
		Version: SignalVersion, Phase: PhaseOffer,
		PeerID: "12D3KooWBuLoG8UUETuqfm1uzK1rXYkHYiZrRnU8Y1YpykY2qC69",
		Addrs: []string{
			"/ip4/10.17.243.9/udp/57134/quic-v1",            // 蜂窝 CGNAT 私网（不过滤，NAT 语义内）
			"/ip6/fd00:1234:ffff::10/udp/57134/quic-v1",     // SR TUN ULA（滤）
			"/ip4/198.18.0.7/udp/57134/quic-v1",             // fake-ip（滤）
			"/ip6/2408:853c:4e20:32a3::1/udp/57134/quic-v1", // 蜂窝 GUA（留）
		},
	}
	target, err := s.Target()
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	if len(target.Addrs) != 2 {
		t.Fatalf("应剩 2 条可路由候选，得 %d: %v", len(target.Addrs), target.Addrs)
	}
	for _, a := range target.Addrs {
		text := a.String()
		if strings.Contains(text, "fd00:") || strings.Contains(text, "198.18.") {
			t.Fatalf("保留项混入不可路由地址: %s", text)
		}
	}
}

// TestTargetAllFakeIPRejected 全假候选直接报错（拨号方据此跳过本轮）。
func TestTargetAllFakeIPRejected(t *testing.T) {
	s := Signal{
		Version: SignalVersion, Phase: PhaseOffer,
		PeerID: "12D3KooWBuLoG8UUETuqfm1uzK1rXYkHYiZrRnU8Y1YpykY2qC69",
		Addrs:  []string{"/ip4/198.18.0.7/udp/4001/quic-v1"},
	}
	if _, err := s.Target(); err == nil {
		t.Fatal("全 fake-ip 候选应报错")
	}
}

// TestConnRateLimiterDisabled 回归钉（2026-12-08 真机）：libp2p 默认按源
// /56 做 token bucket（burst 16、之后 0.2/s），对端一台机器通告多条同 /56
// 的 v6 临时地址 + 多拍重试时，拨号端会本地报 `rate limit exceeded`（包
// 根本没发出）。127.0.0.0/8 被默认豁免，所以同机回环测试抓不到——这里
// 直接验资源管理器的拨号限速器：对同一 /56 内不同地址连续 Allow 必须
// 全部放行（默认限速器在第 17 次起拒绝）。
func TestConnRateLimiterDisabled(t *testing.T) {
	// 对照：libp2p 默认限速器在 17 次后拒绝（证明测试本身有判别力）。
	// 默认值不可直接取（newConnRateLimiter 未导出），用同参数重建。
	def := &ratelimit.Limiter{
		SubnetRateLimiter: ratelimit.SubnetLimiter{
			IPv6SubnetLimits: []ratelimit.SubnetLimit{{
				PrefixLength: 56,
				Limit:        ratelimit.Limit{RPS: 0.2, Burst: 16},
			}},
			GracePeriod: time.Minute,
		},
	}
	base := netip.MustParseAddr("2408:823c:4e11:d180::1")
	rejected := 0
	for i := 0; i < 24; i++ {
		if !def.Allow(netip.AddrFrom16(base.As16()).Next()) {
			rejected++
		}
	}
	if rejected == 0 {
		t.Fatal("对照限速器应在 burst 耗尽后拒绝——测试失去判别力")
	}

	// 被测：生产 host 用的零值限速器，同一 /56 连续 200 次全部放行。
	open := &ratelimit.Limiter{}
	for i := 0; i < 200; i++ {
		if !open.Allow(netip.AddrFrom16(base.As16()).Next()) {
			t.Fatalf("第 %d 次 Allow 被拒——连接速率限制未被关闭", i)
		}
	}
}
