//go:build darwin

// 本地网络弹窗的主动触发(TN3179 官方手法的 Go 版):对 broadcast-capable
// 接口上的链路本地地址做 UDP connect——connect 本身不产生任何流量,但足以
// 让系统弹出授权弹窗(FB8711182:没有主动弹窗 API,这是文档钦定的隐式触发法)。
// 地址 host 部分随机化,确保即使实现语义变化真的发包,也落不到真实主机。
package localnet

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// udpConn 是触发所需的 socket 能力子集。
type udpConn interface {
	Write([]byte) (int, error)
	Close() error
}

// 测试缝:注入假接口表/拨号函数/系统版本/重试节奏,不碰真实网络。
var (
	interfaces     = net.Interfaces
	interfaceAddrs = func(ifi net.Interface) ([]net.Addr, error) { return ifi.Addrs() }
	dialUDP        = func(network string, laddr, raddr *net.UDPAddr) (udpConn, error) {
		return net.DialUDP(network, laddr, raddr)
	}
	osProductVersion = sysctlOSProductVersion
	requestDelays    = []time.Duration{0, 5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
	trigger          = triggerOnce
)

// sysctlOSProductVersion 读 kern.osproductversion(形如 "26.6.2")。
func sysctlOSProductVersion() (string, error) {
	v, err := syscall.Sysctl("kern.osproductversion")
	if err != nil {
		return "", err
	}
	return strings.TrimRight(v, "\x00"), nil
}

// supported 报告 darwin 且 macOS >= 15(本地网络隐私的引入版本)。
func supported() bool {
	v, err := osProductVersion()
	if err != nil || v == "" {
		return false
	}
	return versionMajor(v) >= 15
}

// versionMajor 取版本字符串的主版本号,解析失败返回 0。
func versionMajor(v string) int {
	n := 0
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			break
		}
		d, _ := strconv.Atoi(string(v[i]))
		n = n*10 + d
	}
	return n
}

// requestOnStart 按预设节奏尝试触发,拿到非零候选地址即收工。
func requestOnStart(ctx context.Context, log *slog.Logger) {
	if !supported() {
		log.Info("local network privacy not applicable")
		return
	}
	for i, d := range requestDelays {
		if d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(d):
			}
		}
		if n := trigger(); n > 0 {
			log.Info("local network privacy prompt triggered", "attempt", i+1, "candidates", n)
			return
		}
		log.Warn("no LAN interface yet for local network privacy prompt", "attempt", i+1)
	}
}

// triggerOnce 执行一轮触发,返回成功 connect 的地址数(0 = 接口未就绪)。
// 包级变量 trigger 指向此实现,测试可替换。
func triggerOnce() int {
	n := 0
	for _, t := range collectTargets() {
		conn, err := dialUDP(t.network, nil, t.addr)
		if err != nil {
			continue // 目标不可达/接口半就绪:触发面已覆盖其余候选
		}
		_, _ = conn.Write([]byte{0}) // TN3179 保证 connect 即触发;写失败无碍
		_ = conn.Close()
		n++
	}
	return n
}

// udpTarget 是一次 connect 的目标。
type udpTarget struct {
	network string
	addr    *net.UDPAddr
}

// collectTargets 枚举 broadcast-capable 接口的触发地址:每个链路本地 IPv6
// 随机化出 2 个变体;没有 v6 链路本地地址的接口在其 IPv4 前缀内取随机
// 主机地址补位(登录早期的 Wi-Fi 也可能只拿到 v4)。
func collectTargets() []udpTarget {
	ifs, err := interfaces()
	if err != nil {
		return nil
	}
	var out []udpTarget
	for _, ifi := range ifs {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := interfaceAddrs(ifi)
		if err != nil {
			continue
		}
		var v4 *net.IPNet
		gotV6 := false
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip4 := ipn.IP.To4(); ip4 != nil {
				if v4 == nil {
					v4 = &net.IPNet{IP: ip4, Mask: ipn.Mask}
				}
				continue
			}
			if ip6 := ipn.IP.To16(); ip6 != nil && isV6LinkLocal(ip6) {
				gotV6 = true
				for i := 0; i < 2; i++ {
					out = append(out, udpTarget{"udp6", &net.UDPAddr{
						IP: randomizedV6(ip6), Port: discardPort, Zone: ifi.Name,
					}})
				}
			}
		}
		// awdl0/llw0 等苹果私有接口也有 v6 链路本地地址但通常不可路由,
		// connect 会报 no route to host——无害,best-effort 语义覆盖。
		if !gotV6 && v4 != nil {
			if ip := randomV4Host(v4); ip != nil {
				out = append(out, udpTarget{"udp4", &net.UDPAddr{IP: ip, Port: discardPort}})
			}
		}
	}
	return out
}

// discardPort 是 discard 服务(TN3179 样例同款):即便意外发包也会被丢弃。
const discardPort = 9

func isV6LinkLocal(ip net.IP) bool {
	return ip[0] == 0xfe && ip[1]&0xc0 == 0x80
}

// randomizedV6 保留前 64 位前缀,后 64 位换随机数(TN3179 同款)。
func randomizedV6(ip net.IP) net.IP {
	out := make(net.IP, 16)
	copy(out, ip)
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	copy(out[8:], rnd[:])
	return out
}

// randomV4Host 在前缀内取随机主机位,跳过网络地址/广播地址/本机地址;
// 前缀过小或过大(>/30)时放弃。
func randomV4Host(ipn *net.IPNet) net.IP {
	ip := ipn.IP.To4()
	mask := ipn.Mask
	if ip == nil || len(mask) != 4 {
		return nil
	}
	ones, bits := ipn.Mask.Size()
	if bits != 32 || ones < 8 || ones > 30 {
		return nil
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	hostBits := 32 - ones
	rndUint := uint32(rnd[0])<<24 | uint32(rnd[1])<<16 | uint32(rnd[2])<<8 | uint32(rnd[3])
	host := rndUint & ((1 << hostBits) - 1)
	if host == 0 || host == (1<<hostBits)-1 {
		host = 1
	}
	self := uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
	maskUint := uint32(0xffffffff) << hostBits
	out := (self & maskUint) | host
	if out == self {
		out++
	}
	res := make(net.IP, 4)
	res[0] = byte(out >> 24)
	res[1] = byte(out >> 16)
	res[2] = byte(out >> 8)
	res[3] = byte(out)
	return res
}
