// 主机身份探测:随事件上报 hostname / 内网 IP / 公网 IP(仅云) / 用户名,
// 供 App 收件箱把通知路由回 HostRecord 与 tmux 会话。
package agent

import (
	"net"
	"os/user"
	"runtime"
	"sync"
	"time"
)

// hostInfoRefreshInterval 是主机信息快照的刷新周期。
// 探测有系统调用成本,而网络环境(DHCP/VPN 切换)分钟级变化,
// 5 分钟足够新鲜;调用方是低频审批链路,同步重探可承受。
const hostInfoRefreshInterval = 5 * time.Minute

// HostInfo 是一次主机身份快照;全部字段尽力探测,失败留空,
// 绝不因此阻塞 hook 链路。
type HostInfo struct {
	Hostname  string // RoutableHostname()(内核 hostname 滤 bogon 伪值)
	PrimaryIP string // 首个非环回内网 IPv4(RFC1918)
	// PublicIP 是「可入站到达本机」的公网 IPv4,仅云服务器上报(网卡直绑
	// 公网或云实例元数据;darwin 平台闸恒空——Mac 只报内网地址,远程到 Mac
	// 走 Direct Link 打洞,不需要公网 IP)。由后台协程探测(RefreshPublicIP,
	// cloudmeta.go),Get 只读缓存、永不等待网络。
	PublicIP string
	User     string // 当前用户名
}

// HostInfoProvider 带 TTL 惰性刷新的主机信息快照(并发安全)。
type HostInfoProvider struct {
	interval time.Duration
	now      func() time.Time

	mu    sync.Mutex
	info  HostInfo
	stamp time.Time
	// metaIP 是云元数据后台协程写入的公网 IPv4(见 cloudmeta.go)。与 info
	// 分开存:TTL 重探会整体覆盖 info,放里面会被清空到下一拍才回填。
	metaIP string
}

// NewHostInfoProvider 启动时探测一次,之后按 TTL 惰性刷新。
func NewHostInfoProvider() *HostInfoProvider {
	p := &HostInfoProvider{interval: hostInfoRefreshInterval, now: time.Now}
	p.info = collectHostInfo()
	p.stamp = p.now()
	return p
}

// Get 返回快照;超过刷新周期时同步重探。PublicIP 空时回落云元数据缓存。
func (p *HostInfoProvider) Get() HostInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.now().Sub(p.stamp) >= p.interval {
		p.info = collectHostInfo()
		p.stamp = p.now()
	}
	h := p.info
	if h.PublicIP == "" {
		h.PublicIP = p.metaIP
	}
	return h
}

// setMetaIP 记录云元数据探测结果(cloudmeta.go 后台协程调用)。
func (p *HostInfoProvider) setMetaIP(ip string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.metaIP = ip
}

// snapshotMetaIP 读当前缓存值(EIP 换绑检测用)。
func (p *HostInfoProvider) snapshotMetaIP() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.metaIP
}

// collectHostInfo 一次性探测;任何一步失败都不影响其余字段。
// 纯系统调用,不做网络 I/O——公网 IP 由后台协程探测(cloudmeta.go),
// 审批链路的 Get 永不等待网络。
func collectHostInfo() HostInfo {
	var h HostInfo
	h.Hostname = RoutableHostname()
	h.PrimaryIP = primaryIPv4()
	h.PublicIP = boundPublicIPv4()
	if u, err := user.Current(); err == nil && u.Username != "" {
		h.User = u.Username
	}
	return h
}

// interfaceIPv4s 列出「接口已启用、非环回」的全部 IPv4(保持系统枚举序):
// primaryIPv4 与 boundPublicIPv4、IMDS local-ipv4 自证(cloudmeta.go)的
// 共用底座。变量供测试注入。
var interfaceIPv4s = func() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, ip4)
		}
	}
	return out
}

// privateIPv4Nets 判定「内网」的网段表:RFC1918。(曾包含 CGNAT 100.64/10——
// 那是 Tailscale 覆盖网时代的痕迹,P2P 直连方案落地后移除:100.x 不再是
// 任何可用路径,报出去只会误导路由。)
var privateIPv4Nets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			out = append(out, n)
		}
	}
	return out
}()

// nonPublicIPv4Nets 是「非公网」网段表:RFC1918、CGNAT、回环/链路本地、
// 未分配与保留段、组播与文档段。判定公网不能只靠 IsGlobalUnicast——它把
// CGNAT 100.64/10 与 198.18/15(代理 TUN 的 fake-ip 网段)都当公网。
var nonPublicIPv4Nets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, cidr := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8",
		"169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24",
		"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			out = append(out, n)
		}
	}
	return out
}()

// isPublicIPv4 报告 addr 是否公网可路由的 IPv4(不在 nonPublicIPv4Nets 内)。
func isPublicIPv4(addr net.IP) bool {
	ip4 := addr.To4()
	if ip4 == nil {
		return false
	}
	for _, n := range nonPublicIPv4Nets {
		if n.Contains(ip4) {
			return false
		}
	}
	return true
}

// publicProbeEnabled 是平台闸(2026-12-05 拍板):只有云服务器上报公网 IP,
// darwin 一律不探测——Mac 只报内网地址,远程到 Mac 走 Direct Link 打洞。
// 变量供测试注入(单测要在 darwin 开发机上驱动 linux 路径)。
var publicProbeEnabled = func() bool { return runtime.GOOS != "darwin" }

// primaryIPv4 取首个「接口已启用、非环回」的内网 IPv4。
// 按系统枚举序取第一个:macOS/Linux 的默认路由接口(en0/eth0)几乎总在前,
// 无需引入平台相关的路由表查询。容器/无内网环境返回空串。
func primaryIPv4() string {
	for _, ip := range interfaceIPv4s() {
		for _, n := range privateIPv4Nets {
			if n.Contains(ip) {
				return ip.String()
			}
		}
	}
	return ""
}

// boundPublicIPv4 取网卡上直绑的公网 IPv4(GCP/DigitalOcean/Hetzner 等 VPS
// 的形态;AWS 私有子网实例网卡上没有公网地址,由云元数据探测补足,
// 见 cloudmeta.go)。darwin 恒返回空(平台闸,见 publicProbeEnabled)。
func boundPublicIPv4() string {
	if !publicProbeEnabled() {
		return ""
	}
	for _, ip := range interfaceIPv4s() {
		if isPublicIPv4(ip) {
			return ip.String()
		}
	}
	return ""
}
