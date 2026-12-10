package direct

import (
	"net"

	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// isProxyFakeIP 判定 IP 是否落在 fake-ip 段（198.18.0.0/15）——代理 TUN
// 的假地址网段。两端共用同一判定：本端通告（ReachableAddrs）与对端候选
// （Signal.Target）都必须过滤，否则打洞窗被假地址污染——真机台账的验收
// 标准就是「候选里不得再出现 198.18.0.1」。
func IsProxyFakeIP(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 198 && v4[1] >= 18 && v4[1] <= 19
}

// HasProxyFakeIP 判定地址表里有没有 fake-ip 段（198.18/15）地址——代理
// TUN 在场的直接证据（NE TUN 客户端都会在本机挂一块 198.18.x 的 utun）。
// hook 的 answer 据此带 proxy_detected，手机端把「Mac 的代理拦截了直连」
// 从泛化打洞失败里分出来（2026-12-09）。认不出 IP 的条目跳过；空表恒 false。
func HasProxyFakeIP(addrs []net.Addr) bool {
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if IsProxyFakeIP(ip) {
			return true
		}
	}
	return false
}

// IsULA 判定是否 IPv6 唯一本地地址（fc00::/7，fc00–fdff）。代理客户端会
// 给 TUN 配手工 ULA（2026-12-10 真机实测：SR 的 TUN 带 fd00:1234:ffff::10），
// 这种地址不属于任何可路由网段——通告它、拨它都只会白耗一拍。与 fake-ip
// 段并列的候选双侧过滤（ReachableAddrs / Target）。nil / v4 / v4 映射
// 形态恒 false。
func IsULA(ip net.IP) bool {
	v6 := ip.To16()
	if v6 == nil {
		return false
	}
	// 首字节 0xFC–0xFD；v4 映射地址（::ffff:a.b.c.d）首字节为 0，天然不命中
	return v6[0]&0xFE == 0xFC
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
		if err != nil || !IsProxyFakeIP(ip) {
			kept = append(kept, a)
			continue
		}
		dropped++
	}
	return kept, dropped
}
