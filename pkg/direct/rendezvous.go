package direct

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// Signal 是经信令通道（WSS p2p_signal，Stage 2/3 接线）交换的载荷本体。
// wire 层只做信封与路由，不解释字段；两端按本结构 JSON 序列化。
// 手机发 offer（附自己候选 + 发起请求），hook 回 answer（附自己候选）。
type Signal struct {
	Version int    `json:"v"`
	Phase   string `json:"phase"` // offer | answer（proto.go 常量）
	PeerID  string `json:"peer_id"`
	// Addrs 是发送方的 QUIC 候选（multiaddr 字符串，见 Collect）
	Addrs []string `json:"addrs"`
	// SSHFingerprints 是 hook 侧 sshd 主机公钥指纹（"SHA256:…"，全部算法），
	// 手机用它把 HostRecord 绑定到 daemon（KnownHostsStore 指纹匹配）。
	// 仅 answer 携带；offer 恒空。
	SSHFingerprints []string `json:"ssh_fps,omitempty"`
	// ProxyDetected 自报「本端接口表有 fake-ip 段地址（198.18/15）」——代理
	// TUN 在场。仅 answer 携带（offer 恒 false，omitempty 不落键）；手机端
	// 打洞窗耗尽时据此把失败文案指向 Mac 的代理（2026-12-09）。加性演进：
	// 旧端忽略未知键（proto.go 版本纪律）。
	ProxyDetected bool  `json:"proxy_detected,omitempty"`
	TS            int64 `json:"ts"`
}

// Marshal 序列化为信令载荷文本。
func (s *Signal) Marshal() (string, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ParseSignal 解析信令载荷文本并校验基本形态。
func ParseSignal(text string) (*Signal, error) {
	var s Signal
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return nil, fmt.Errorf("direct: bad signal json: %w", err)
	}
	if s.Version != SignalVersion {
		return nil, fmt.Errorf("direct: unsupported signal version %d (want %d)", s.Version, SignalVersion)
	}
	if s.PeerID == "" || len(s.Addrs) == 0 {
		return nil, errors.New("direct: signal missing peer_id or addrs")
	}
	return &s, nil
}

// Target 把 Signal 转成拨号目标。对端候选里的 fake-ip 条目（198.18/15，
// 代理 TUN 假地址）与 ULA（fc00::/7，代理客户端给 TUN 配的手工 v6，如 SR
// 的 fd00:1234:ffff::10——2026-12-10 真机实证每拍白拨必败）在此统一过滤
// ——拨不中只会白耗打洞窗，两端共用本入口同时免疫。
func (s *Signal) Target() (peer.AddrInfo, error) {
	id, err := peer.Decode(s.PeerID)
	if err != nil {
		return peer.AddrInfo{}, fmt.Errorf("direct: bad peer id: %w", err)
	}
	addrs := make([]ma.Multiaddr, 0, len(s.Addrs))
	for _, a := range s.Addrs {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			continue
		}
		if ip, err := manet.ToIP(m); err == nil && (IsProxyFakeIP(ip) || IsULA(ip)) {
			continue
		}
		addrs = append(addrs, m)
	}
	if len(addrs) == 0 {
		return peer.AddrInfo{}, errors.New("direct: no usable candidate addresses")
	}
	return peer.AddrInfo{ID: id, Addrs: addrs}, nil
}

// Collect 组装本端候选：QUIC 直连候选（过滤 loopback / link-local）+ STUN
// 映射候选（v4 公网映射转成 quic-v1 multiaddr）。stunNotes 仅供诊断展示。
func Collect(h *Host, mappings []*net.UDPAddr) (addrs []string, stunNotes []string) {
	addrs = ReachableAddrs(h)
	for _, mp := range mappings {
		if mp == nil || mp.IP == nil {
			continue
		}
		addrs = append(addrs, fmt.Sprintf("/ip4/%s/udp/%d/quic-v1", mp.IP.String(), mp.Port))
		stunNotes = append(stunNotes, fmt.Sprintf("%s:%d", mp.IP, mp.Port))
	}
	// 去重保序
	seen := make(map[string]bool, len(addrs))
	out := addrs[:0]
	for _, a := range addrs {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out, stunNotes
}

// Dial 执行打洞/直连：向对端全部候选发起 Connect（mutual dialing），并带
// SimultaneousConnect 仲裁。
//
// 三个版本的真机实证（蜂窝↔家宽格，尖刺台账）：
//   - v1 角色分工（一方真拨一方守门等入站）：严格 CGNAT 一侧被动等包时其
//     NAT 过滤器根本没朝对端开洞，对端入站全被丢 → 全灭；
//   - v2 裸互拨（无 SimultaneousConnect）：两侧同时完成的连接互相当作重复
//     关闭（glare），双方都拿不到 conn → 裸 deadline 全灭；
//   - v3（本版）：双方都当 client 主动发包（严格侧 NAT 真正开洞），同时
//     SimultaneousConnect 标记让 swarm 在 glare 时优先保留入站连接仲裁。
//
// 调用方（hook / 手机桥）两侧都调用本函数，重试节奏由调用方控制。
// DisableRelay 下没有 relay conn，返回的即直连。
func Dial(ctx context.Context, h *Host, target peer.AddrInfo, timeout time.Duration) (network.Conn, error) {
	pctx := network.WithSimultaneousConnect(ctx, true, "devpilot-direct")
	pctx = network.WithForceDirectDial(pctx, "devpilot-direct")
	actx, cancel := context.WithTimeout(pctx, timeout)
	defer cancel()
	if err := h.h.Connect(actx, target); err != nil {
		return nil, err
	}
	conns := h.h.Network().ConnsToPeer(target.ID)
	if len(conns) == 0 {
		return nil, errors.New("direct: connect returned but no conn")
	}
	return conns[0], nil
}
