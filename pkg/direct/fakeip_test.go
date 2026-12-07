package direct

import (
	"strings"
	"testing"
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
