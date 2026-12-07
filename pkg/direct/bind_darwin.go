//go:build darwin

// bind_darwin.go：直连 UDP 绕开代理 TUN 的 darwin 绑定与接口探测。
//
// 原理：fake-ip TUN（Shadowrocket 等）靠「DNS 答假地址 + 198.18/15 路由进
// utun」捕获流量，默认路由通常仍在物理网卡。给 UDP socket 设 IP_BOUND_IF /
// IPV6_BOUND_IF 后，内核按该接口的作用域路由转发——流量回到物理网卡直出，
// 与 TUN 的存在无关（kill switch 类全局捕获除外，如实报不可达）。
//
// 接口探测（真机尖刺 2026-12-07 实证）：遍历 en*/eth*，逐个绑接口对可达性
// 哨兵做 UDP connect（不发包），第一个成功者即有默认路由的物理接口；无路由
// 的接口干净地报 network is unreachable。
package direct

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"time"
)

// darwin sockopt 常量（syscall 包未导出；zerrors 已核验 darwin arm64/amd64）
const (
	ipBoundIfSockopt  = 0x19 // IP_BOUND_IF
	ip6BoundIfSockopt = 0x7d // IPV6_BOUND_IF
)

// probeTarget 是接口可达性哨兵（只验「有出网路由」，不是流量目的地）。
// 选任一稳定公网 IP 即可，端口号无关紧要——UDP connect 不发包。
const probeTarget = "1.1.1.1:443"

// bindSupported 报告当前平台是否实现 BindIfaceIndex。
func bindSupported() bool { return true }

// BindUDPControl 返回把 socket 绑到指定接口的 Control 函数，供
// net.ListenConfig / net.Dialer 使用。sockopt 按**目标地址族**选择（v4 用
// IP_BOUND_IF、v6 用 IPV6_BOUND_IF）——调用方的 network 形态不统一（有
// "udp4" 也有裸 "udp"），地址族才是稳定判据。
func BindUDPControl(ifaceIdx int) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		host, _, splitErr := net.SplitHostPort(address)
		ip := net.ParseIP(host)
		v4 := splitErr != nil || ip == nil || ip.To4() != nil
		var serr error
		cerr := c.Control(func(fd uintptr) {
			if v4 {
				serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipBoundIfSockopt, ifaceIdx)
			} else {
				serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, ip6BoundIfSockopt, ifaceIdx)
			}
		})
		if cerr != nil {
			return cerr
		}
		return serr
	}
}

// makeBoundListenUDP 供 quicreuse.OverrideListenUDP 使用：QUIC/STUN 共享池
// 的每一个 UDP socket（监听 + 拨号两侧）都经此创建并绑接口。
func makeBoundListenUDP(ifaceIdx int) func(network string, laddr *net.UDPAddr) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: BindUDPControl(ifaceIdx)}
	return func(network string, laddr *net.UDPAddr) (net.PacketConn, error) {
		return lc.ListenPacket(context.Background(), network, laddr.String())
	}
}

// ProbeBindIface 找有默认路由的物理接口。返回 (index, name, error)。
// 判定纪律：只探 en*/eth* 且 UP 的非回环接口；UDP connect（不发包）成功
// = 该接口作用域内可达哨兵 = 有出网路由。
func ProbeBindIface() (int, string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, "", fmt.Errorf("direct: enumerate interfaces: %w", err)
	}
	for i := range ifaces {
		ifc := ifaces[i]
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if !isPhysIfaceName(ifc.Name) {
			continue
		}
		d := net.Dialer{
			Timeout: 3 * time.Second,
			Control: BindUDPControl(ifc.Index),
		}
		conn, derr := d.Dial("udp4", probeTarget)
		if derr != nil {
			continue
		}
		conn.Close()
		return ifc.Index, ifc.Name, nil
	}
	return 0, "", fmt.Errorf("direct: no physical interface with a default route (probed %s)", probeTarget)
}

// isPhysIfaceName 物理网卡候选名（darwin en*；兼容 linux eth*）。
func isPhysIfaceName(name string) bool {
	return len(name) >= 2 && (name[:2] == "en" || (len(name) >= 3 && name[:3] == "eth"))
}
