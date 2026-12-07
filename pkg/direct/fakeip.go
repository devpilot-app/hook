package direct

import (
	"net"

	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// isFakeIPTunnelIP 判定 IP 是否落在 fake-ip 段（198.18.0.0/15）——代理 TUN
// 的假地址网段。两端共用同一判定：本端通告（ReachableAddrs）与对端候选
// （Signal.Target）都必须过滤，否则打洞窗被假地址污染——真机台账的验收
// 标准就是「候选里不得再出现 198.18.0.1」。
func IsFakeIPTunnelIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 198 && v4[1] >= 18 && v4[1] <= 19
}

// FilterFakeIPAddrs 过滤 multiaddr 候选里的 fake-ip 条目。返回保留的条目
// 与丢弃数（调用方用于诊断日志）。解析不出 IP 的条目原样保留——过滤只针对
// 确认的 fake-ip 地址，不做超范围清洗。
func FilterFakeIPAddrs(addrs []string) (kept []string, dropped int) {
	for _, a := range addrs {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			kept = append(kept, a)
			continue
		}
		ip, err := manet.ToIP(m)
		if err != nil || !IsFakeIPTunnelIP(ip) {
			kept = append(kept, a)
			continue
		}
		dropped++
	}
	return kept, dropped
}
