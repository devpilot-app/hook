//go:build darwin

// scopeddns_darwin.go：bypass 模式下的 STUN 地址解析。
//
// STUN 服务器由 relay 下发（STUN_PUBLIC_ADDR，生产是域名
// relay.devpilot.app:443）。fake-ip TUN 在场时系统 DNS 会把它答成 198.18.x
// 假地址——QUIC socket 即使绑了物理网卡，往假地址发包也出不了网。
// 解法：往**物理接口的 scoped resolver**（scutil --dns 里 if_index 匹配的
// nameserver）发 DNS 查询，socket 绑同一物理接口——解析与 STUN 探测同路，
// 都绕开 TUN。
package direct

import (
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	pkgdirect "github.com/devpilot-app/hook/pkg/direct"
)

// resolveSTUNSpec 把 "host:port" 在绑接口的 scoped DNS 上解析成 "ip:port"。
// IP 字面量原样返回（免解析）；任何失败返回空串（调用方沿用原 spec，
// keepalive 探测自行失败降级为无公网映射——LAN 候选与打洞不受影响）。
func resolveSTUNSpec(spec string, ifaceIdx int) string {
	host, port, err := net.SplitHostPort(spec)
	if err != nil || host == "" {
		return ""
	}
	if net.ParseIP(host) != nil {
		return spec // 字面量无需解析
	}
	servers := scopedDNSServers(ifaceIdx)
	if len(servers) == 0 {
		return ""
	}
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// 目标固定为 scoped resolver：忽略系统给的地址，绑接口直连
			d := net.Dialer{Timeout: 3 * time.Second, Control: pkgdirect.BindUDPControl(ifaceIdx)}
			return d.DialContext(ctx, network, net.JoinHostPort(servers[0], "53"))
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ips, err := resolver.LookupHost(ctx, host)
	if err != nil || len(ips) == 0 {
		return ""
	}
	pick := ips[0]
	for _, ip := range ips {
		if net.ParseIP(ip).To4() != nil {
			pick = ip // 优先 v4（与 STUN 哨兵路径同族）
			break
		}
	}
	return net.JoinHostPort(pick, port)
}

// scopedDNSServers 从 scutil --dns 提取指定 if_index 的 nameserver 列表。
// macOS 的 scoped resolver 按 if_index 挂在接口上——TUN 会把**全局** resolver
// 换成自己的 DNS，但接口 scoped 项仍指向物理网络的 DNS（本机实证：
// utun 在场时 en0 的 scoped nameserver 仍是路由器 192.168.1.1）。
func scopedDNSServers(ifaceIdx int) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "scutil", "--dns").Output()
	if err != nil {
		return nil
	}
	return parseScopedDNS(string(out), ifaceIdx)
}

// parseScopedDNS 解析 scutil --dns 文本（纯函数，表驱动单测）。输出形如：
//
//	resolver #1
//	  nameserver[0] : 192.168.1.1
//	  if_index : 11 (en0)
//
// 只收「带 if_index 且匹配」的 resolver 块；nameserver 解析不出 IP 的跳过
//（IPv6 link-local 带区，如 fe80::1%en0，ParseIP 不认，不适用绑接口直连）。
func parseScopedDNS(out string, ifaceIdx int) []string {
	var servers []string
	curIf, haveIf := -1, false
	var cur []string
	flush := func() {
		if haveIf && curIf == ifaceIdx {
			servers = append(servers, cur...)
		}
		cur, haveIf = nil, false
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "resolver #") {
			flush()
			continue
		}
		if rest, ok := strings.CutPrefix(line, "if_index : "); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				if n, err := strconv.Atoi(fields[0]); err == nil {
					curIf, haveIf = n, true
				}
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "nameserver["); ok {
			if _, addr, ok2 := strings.Cut(rest, " : "); ok2 {
				if ip := net.ParseIP(strings.TrimSpace(addr)); ip != nil {
					cur = append(cur, ip.String())
				}
			}
		}
	}
	flush()
	return servers
}
