package direct

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"net"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	rcmgr "github.com/libp2p/go-libp2p/p2p/host/resource-manager"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	// 别名：与 quic-go 的包名 quic 冲突，显式分开（尖刺踩过）
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/quicreuse"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/quic-go/quic-go"
	ratelimit "github.com/libp2p/go-libp2p/x/rate"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// Options 是 New 的构建参数，零值可用（临时身份、随机端口、全接口、无闸门）。
type Options struct {
	// PrivKey 本端 libp2p 身份私钥；nil = 每次随机生成。既定设计是临时身份
	//（不落盘不注册，放行信任来自信令窗口 + SSH TOFU，不依赖长期身份）。
	PrivKey crypto.PrivKey
	// ListenAddrs 显式监听地址；nil = 默认 TCP+QUIC 全接口随机端口。
	// 对端候选只暴露 QUIC（同时拨号语义定义在 QUIC transport 上），
	// TCP 传输保留作直连兜底，不进候选。
	ListenAddrs []string
	// NoIPv6 跳过 :: 监听。无 IPv6 的机器上带 v6 地址会让 libp2p.New 硬失败，
	// 调用方探测到无 v6 时置位兜底。
	NoIPv6 bool
	// UDPPort QUIC 与 STUN 共用的 UDP 端口；0 = 随机。hook 常驻侧建议固定
	// 端口。注意 quicreuse 的共享表按 laddr 字符串查条目，0 端口占位查不到，
	// New 内部先把 0 解析成真实端口再显式监听。
	UDPPort int
	// BindIfaceIndex 把全部 UDP socket（QUIC 监听/拨号 + STUN 共用 socket）
	// 绑定到该接口（darwin IP_BOUND_IF/IPV6_BOUND_IF）——打洞 UDP 绕开代理
	// TUN 直出物理网卡（fake-ip TUN 在场时由引擎置位；见 internal/direct 的
	// bypass 监视）。0 = 现行为（全接口，按系统路由）。重建 host 时传入同一
	// PrivKey 与 UDPPort 才能保持 peer ID 与端口稳定。
	// 非 darwin 平台设非 0 值：New 返回错误（如实浮出，不静默降级）。
	BindIfaceIndex int
	// Gater 连接闸门：hook 侧注入「信令窗口放行名单」，对入站连接在握手层
	// 前置拒绝。nil = 全放行（测试用；生产必须注入）。
	Gater connmgr.ConnectionGater
}

// Host 包装 libp2p host 与从 fx 图里取出的 quicreuse.ConnManager（STUN 共用
// socket 的唯一入口），并持有显式选定的 QUIC 端口。
type Host struct {
	h         host.Host
	quicReuse *quicreuse.ConnManager
	quicPort  int
}

// PeerID 返回本端 libp2p 身份（临时身份，进程生命周期内稳定）。
func (h *Host) PeerID() peer.ID { return h.h.ID() }

// Addrs 返回本端全部通告地址（含 loopback，调用方按需过滤）。
func (h *Host) Addrs() []string {
	out := make([]string, 0, len(h.h.Addrs()))
	for _, a := range h.h.Addrs() {
		out = append(out, a.String())
	}
	return out
}

// QUICPort 返回显式选定的 QUIC 监听端口（共享表查表的键之一）。
func (h *Host) QUICPort() int { return h.quicPort }

// SharedUDPConn 返回与 QUIC 监听同一本地端口的非 QUIC PacketConn（STUN 验活
// 与探测的入口）。前提：QUIC 监听已建立——New 返回后即满足。
// 用完必须 Close（归还 wrapper 引用计数；底层 transport 继续服务 QUIC）。
// 注意：并发探测会互相抢包（ReadNonQUICPacket 是运输层单一队列），调用方
// 必须串行使用。
func (h *Host) SharedUDPConn() (net.PacketConn, error) {
	return h.quicReuse.SharedNonQUICPacketConn("udp", &net.UDPAddr{IP: net.IPv4zero, Port: h.quicPort})
}

// Close 关闭 host 与其全部监听。
func (h *Host) Close() error { return h.h.Close() }

// OpenStream 打开到对端的直连流（协议 ID 见 proto.go 常量）。
func (h *Host) OpenStream(ctx context.Context, id peer.ID) (network.Stream, error) {
	return h.h.NewStream(ctx, id, ProtocolID)
}

// New 构建直连 host：只含 TCP+QUIC 传输、无 relay/AutoNAT/mDNS、关闭 UDP
// 黑洞探测器（三个尖刺实战纪律见包注释）。
func New(opts Options) (*Host, error) {
	udpPort := opts.UDPPort
	if udpPort == 0 {
		// 先向内核要一个空闲端口再显式监听：quicreuse 共享表按 laddr 字符串
		// 查条目，0 端口占位查不到。探测后立即释放存在极小的竞窗，实测
		// 未触发过；QUICReuse 的 reuseport 池对端口占用有兜底。
		c, err := net.ListenPacket("udp", "0.0.0.0:0")
		if err != nil {
			return nil, fmt.Errorf("direct: probe udp port: %w", err)
		}
		udpPort = c.LocalAddr().(*net.UDPAddr).Port
		_ = c.Close()
	}

	priv := opts.PrivKey
	if priv == nil {
		generated, _, err := crypto.GenerateEd25519Key(crand.Reader)
		if err != nil {
			return nil, fmt.Errorf("direct: generate identity: %w", err)
		}
		priv = generated
	}

	listen := opts.ListenAddrs
	if len(listen) == 0 {
		listen = []string{
			fmt.Sprintf("/ip4/0.0.0.0/udp/%d/quic-v1", udpPort),
			"/ip4/0.0.0.0/tcp/0",
		}
		if !opts.NoIPv6 {
			listen = append(listen,
				fmt.Sprintf("/ip6/::/udp/%d/quic-v1", udpPort),
				"/ip6/::/tcp/0",
			)
		}
	}

	// 包装 ConnManager 构造器把实例从 fx 图里取出来（STUN 共用 socket 的
	// 唯一入口）。签名必须与 quicreuse.NewConnManager 一致，fx 才能按类型
	// 供给前两个参数（由 PrivKeyTo* providers 提供）。
	var stashed *quicreuse.ConnManager
	ctor := func(sr quic.StatelessResetKey, tk quic.TokenGeneratorKey, quicOpts ...quicreuse.Option) (*quicreuse.ConnManager, error) {
		cm, err := quicreuse.NewConnManager(sr, tk, quicOpts...)
		if err == nil {
			stashed = cm
		}
		return cm, err
	}

	libp2pOpts := []libp2p.Option{
		libp2p.Identity(priv),
		libp2p.ListenAddrStrings(listen...),
		libp2p.ChainOptions(
			libp2p.Transport(tcp.NewTCPTransport),
			libp2p.Transport(libp2pquic.NewTransport),
		),
		libp2p.QUICReuse(ctor),
		libp2p.DisableRelay(),
		libp2p.DisableMetrics(),
		// UDP 黑洞探测器必须关：重试窗打洞天然连续零响应，默认探测器
		//（100 拨 0 中）会锁死后续拨号（真机蜂窝格第 21 拍实证）。
		// N 拉到天文数字 = 永不触发评估。
		libp2p.UDPBlackHoleSuccessCounter(&swarm.BlackHoleSuccessCounter{N: 1 << 40, MinSuccesses: 5, Name: "UDP"}),
		libp2p.IPv6BlackHoleSuccessCounter(&swarm.BlackHoleSuccessCounter{N: 1 << 40, MinSuccesses: 5, Name: "IPv6"}),
	}
	if opts.BindIfaceIndex != 0 {
		if !bindSupported() {
			return nil, fmt.Errorf("direct: bind_iface_index not supported on this platform")
		}
		// 绑接口：经 quicreuse 注入 UDP socket 工厂（监听与拨号共用该函数，
		// STUN 走 SharedUDPConn 同源）——一处注入全绿。TCP 传输不绑（打洞
		// 语义只在 QUIC 上定义；TCP 仅作兜底不进候选）。
		bound := makeBoundListenUDP(opts.BindIfaceIndex)
		base := ctor
		ctor = func(sr quic.StatelessResetKey, tk quic.TokenGeneratorKey, quicOpts ...quicreuse.Option) (*quicreuse.ConnManager, error) {
			return base(sr, tk, append([]quicreuse.Option{quicreuse.OverrideListenUDP(bound)}, quicOpts...)...)
		}
	}
	if opts.Gater != nil {
		libp2pOpts = append(libp2pOpts, libp2p.ConnectionGater(opts.Gater))
	}
	// 连接速率限制必须关（2026-12-08 真机实证）：libp2p 默认按源 /56 做
	// token bucket（burst 16、之后 0.2/s = 5s 回 1 个）——防「同一 /56 扫端口」
	// 的 DoS 防护。打洞场景精准踩中：对端一台机器通告 6 条临时 v6（同一 /56）、
	// 每拍全拨 → 3 拍打光 burst → 之后每拍 6 次里拒 5 次（桥日志 168 次
	// `rate limit exceeded`，**拨号端本地错误，包根本没发出**）。同 LAN 靠
	// burst 冷启动侥幸命中，跨网需要多拍重叠几乎必败。点对点打洞没有扫端口
	// 面（对端地址来自 relay 鉴权的信令，另有窗口 TTL + gater 把关），关掉对
	// 安全模型零影响。内存/FD 的系统级保护保留默认值。
	rcmgrOpts := []rcmgr.Option{
		rcmgr.WithConnRateLimiters(&ratelimit.Limiter{}), // 零值 = 不限速
		rcmgr.WithMetricsDisabled(),
	}
	rm, err := rcmgr.NewResourceManager(
		rcmgr.NewFixedLimiter(rcmgr.DefaultLimits.AutoScale()),
		rcmgrOpts...,
	)
	if err != nil {
		return nil, fmt.Errorf("direct: resource manager: %w", err)
	}
	libp2pOpts = append(libp2pOpts, libp2p.ResourceManager(rm))

	h, err := libp2p.New(libp2pOpts...)
	if err != nil {
		return nil, err
	}
	if stashed == nil {
		_ = h.Close()
		return nil, errors.New("direct: quicreuse ConnManager was not constructed (QUICReuse hook did not fire)")
	}
	return &Host{h: h, quicReuse: stashed, quicPort: udpPort}, nil
}

// ReachableAddrs 过滤出可对外通告的地址：去 loopback / link-local / fake-ip
// 段（198.18/15 代理 TUN 假地址），只保留含 quic-v1 的 multiaddr（打洞语义
// 只在 QUIC 上定义）。
func ReachableAddrs(h *Host) []string {
	out := make([]string, 0, len(h.h.Addrs()))
	for _, m := range h.h.Addrs() {
		ip, err := manet.ToIP(m)
		if err != nil {
			continue
		}
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || IsFakeIPTunnelIP(ip) {
			continue
		}
		hasQuic := false
		ma.ForEach(m, func(c ma.Component) bool {
			if c.Protocol().Code == ma.P_QUIC_V1 {
				hasQuic = true
				return false
			}
			return true
		})
		if hasQuic {
			out = append(out, m.String())
		}
	}
	return out
}
