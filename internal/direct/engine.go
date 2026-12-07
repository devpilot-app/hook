// Package direct 是 daemon 侧的 P2P 直连引擎（Stage 3）：常驻 libp2p host、
// STUN 保活、信令窗口放行名单、「直连流 → 本机 sshd」管道。
//
// 生命周期：serve 时若已配对（relay 可用）且未 disable_direct 则 Start，
// 随进程 ctx 退出 Stop。安全模型（既定拍板）：临时身份不落盘；放行信任 =
// relay 已鉴权的 WSS 路由带来的 offer（窗口 TTL 30s）+ SSH 端到端 TOFU；
// 引擎唯一的管道目标是本机回环的 sshd，对端无权指定。
package direct

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devpilot-app/apns/pkg/wire"
	"github.com/devpilot-app/hook/internal/id"
	// 别名：本包与共享包同名（direct），共享包以 pkgdirect 引用
	pkgdirect "github.com/devpilot-app/hook/pkg/direct"
	crand "crypto/rand"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/connmgr"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// 窗口 TTL：收到 offer 后放行该 peer 的时限。手机发 offer 后立刻拨号，
// 30s 覆盖慢打洞（尖刺实测冷打洞最长 ~26s）；过期条目惰性清理。
const windowTTL = 30 * time.Second

// dialBudget 是 hook 收到 offer 后向手机候选主动拨号的预算。
// 互拨语义下 hook 必须也主动发包（严格 NAT 侧被动等 = 全灭，尖刺实证）。
const dialBudget = 8 * time.Second

// Options 是引擎构建参数。
type Options struct {
	// DaemonID 是本 daemon 的 relay 身份（answer 回包的路由键）。
	DaemonID string
	// SSHPort 是本机 sshd 端口（直连流管道的唯一转发目标）。
	SSHPort int
	// UDPPort 是 QUIC/STUN 共用的 UDP 端口；0 = 随机。
	UDPPort int
	Logger  *slog.Logger
	Now     func() time.Time
	// SSHFingerprints 注入本机 sshd 指纹读取（cli 层绑定
	// agent.ReadSSHFingerprints；引擎不直接依赖 agent 包，测试可注入假值）。
	SSHFingerprints func() []string
	// SendSignal 注入信令出口（cli 层绑定 relayclient.SendSignal，经 WSS 发出）。
	SendSignal func(wire.P2PSignal) error
	// —— 绕代理 TUN（阶段②）——
	// BindIfaceProbe 探测有默认路由的物理接口（fake-ip TUN 在场时调用）。
	// nil = 默认 pkgdirect.ProbeBindIface（darwin）。
	BindIfaceProbe func() (int, string, error)
	// FakeIPDetect 判定 fake-ip TUN 是否在场；nil = 默认接口表轮询（任一
	// 接口地址落在 198.18/15）。
	FakeIPDetect func() bool
	// FakeIPWatchInterval bypass 监视节拍；0 = 3s；负 = 禁用（测试）。
	FakeIPWatchInterval time.Duration
	// ResolveSTUNSpec bypass 模式下把 STUN "host:port" 在绑接口 scoped DNS
	// 上解析成 "ip:port"（生产是域名，fake-ip DNS 会答假地址）；返回空 =
	// 解析失败（沿用原 spec，keepalive 探测自行失败降级）。nil = 默认实现
	//（darwin scoped resolver；其他平台视为失败）。
	ResolveSTUNSpec func(spec string, ifaceIdx int) string
}

// Engine 是 daemon 侧直连引擎。
type Engine struct {
	opts     Options
	log      *slog.Logger
	stunSrvs []string

	mu      sync.Mutex
	host    *pkgdirect.Host
	ka      *pkgdirect.Keepalive
	window  map[string]time.Time // peer ID → 窗口到期时刻
	started bool

	// —— 身份（引擎生命周期恒定）——重建 host 复用：peer ID 换 = 手机侧
	// 已知主机绑定全部失效（正确性事故）。端口每次构建新探：**同端口重建
	// + 绑接口会让 QUIC 传输的地址整个消失（Addrs 只剩 TCP，无打洞候选）**
	// ——同端口 close→rebuild 尖刺实证，换端口全绿（2026-12-07）。端口变化
	// 无害：候选随 answer 动态下发，NAT 映射本就随 socket 重建重探。
	privKey crypto.PrivKey

	// —— bypass 态（fake-ip TUN 监视维护；mu 保护）——
	bypassActive   bool
	bypassIfaceIdx int
	bypassIface    string
	watchCancel    context.CancelFunc // bypass 监视协程的取消（Stop 收口）
}

// NewEngine 创建引擎（不启动；Start 才真正起 host）。
func NewEngine(opts Options) *Engine {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Engine{opts: opts, log: opts.Logger, window: make(map[string]time.Time)}
}

// Start 构建 libp2p host、挂直连流服务并按需启动 STUN 保活；同时启动
// fake-ip TUN 监视（在场 → 引擎重建并绑物理接口，打洞 UDP 绕开代理；消失
// → 回全接口重建）。身份与端口只定一次，重建复用。
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return nil
	}
	if e.privKey == nil {
		priv, _, err := crypto.GenerateEd25519Key(crand.Reader)
		if err != nil {
			e.mu.Unlock()
			return fmt.Errorf("direct: generate identity: %w", err)
		}
		e.privKey = priv
	}
	e.mu.Unlock()

	if err := e.buildAndServe(ctx, 0, ""); err != nil {
		return fmt.Errorf("direct: build host: %w", err)
	}

	// ctx 收尾收敛到引擎级 Stop（幂等；重建不再逐 host 挂 Done 闭包——
	// 旧写法在重建后会关闭新 host，正是「重建路径需要新写」的原因之一）
	go func() {
		<-ctx.Done()
		e.Stop()
	}()
	// fake-ip TUN 监视（独立派生 ctx：Stop 收口时一并取消）
	watchCtx, cancel := context.WithCancel(ctx)
	e.mu.Lock()
	e.watchCancel = cancel
	e.mu.Unlock()
	e.startBypassWatch(watchCtx)
	return nil
}

// buildAndServe 构建一个 host 并挂流服务。ifaceIdx != 0 = 绑物理接口（绕
// fake-ip TUN）；首启与重建共用本路径。started 在此置位。每次构建探新
// UDP 端口（同端口重建 + 绑接口 = QUIC 地址消失，见字段注释）。
func (e *Engine) buildAndServe(ctx context.Context, ifaceIdx int, ifaceName string) error {
	c, err := net.ListenPacket("udp", "0.0.0.0:0")
	if err != nil {
		return fmt.Errorf("direct: probe udp port: %w", err)
	}
	udpPort := c.LocalAddr().(*net.UDPAddr).Port
	_ = c.Close()

	h, err := pkgdirect.New(pkgdirect.Options{
		UDPPort:        udpPort,
		PrivKey:        e.privKey,
		Gater:          (*windowGater)(e),
		BindIfaceIndex: ifaceIdx,
	})
	if err != nil {
		return err
	}
	pkgdirect.ServeDirect(h, pkgdirect.ServeOptions{
		Authorize: e.authorize,
		DialTarget: func() (string, error) {
			return netJoinHostPort("127.0.0.1", e.opts.SSHPort), nil
		},
		MaxStreams: 4,
	})

	e.mu.Lock()
	e.host = h
	e.started = true
	e.bypassActive = ifaceIdx != 0
	e.bypassIfaceIdx = ifaceIdx
	e.bypassIface = ifaceName
	e.mu.Unlock()

	if len(e.stunSrvs) > 0 {
		e.startKeepalive(ctx)
	}
	return nil
}

// rebuild 拆掉当前 host 换新（bypass 翻转触发）。窗口表随重建清空——30s
// TTL，手机侧重试窗覆盖重建间隙。绑定构建失败时退回全接口（可用性优先）。
func (e *Engine) rebuild(ctx context.Context, ifaceIdx int, ifaceName string) {
	e.mu.Lock()
	if !e.started {
		e.mu.Unlock()
		return
	}
	oldHost, oldKA := e.host, e.ka
	e.host, e.ka = nil, nil
	e.mu.Unlock()
	if oldKA != nil {
		oldKA.Stop()
	}
	if oldHost != nil {
		_ = oldHost.Close()
	}

	if err := e.buildAndServe(ctx, ifaceIdx, ifaceName); err != nil {
		if ifaceIdx == 0 {
			e.log.Error("direct: engine rebuild failed", "err", err)
			return
		}
		e.log.Warn("direct: bypass build failed, falling back to all-interface binding", "err", err)
		if err2 := e.buildAndServe(ctx, 0, ""); err2 != nil {
			e.log.Error("direct: engine rebuild failed", "err", err2)
		}
		return
	}
	e.mu.Lock()
	h := e.host
	e.mu.Unlock()
	if h != nil {
		e.log.Info("direct engine rebuilt", "iface", ifaceName, "iface_index", ifaceIdx,
			"peer_id", h.PeerID().String(), "udp_port", h.QUICPort())
	}
}

// startBypassWatch 监视 fake-ip TUN 的出现/消失并触发重建。去抖：连续两拍
// 同值才认——TUN 快速重拉不折腾引擎。
func (e *Engine) startBypassWatch(ctx context.Context) {
	interval := e.opts.FakeIPWatchInterval
	if interval == 0 {
		interval = 3 * time.Second
	}
	if interval < 0 {
		return
	}
	go func() {
		detect := e.detectFakeIP
		if e.opts.FakeIPDetect != nil {
			detect = e.opts.FakeIPDetect
		}
		last := detect()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cur := detect()
				if cur != last {
					last = cur // 变动中：等下一拍确认
					continue
				}
				e.mu.Lock()
				applied := e.bypassActive
				e.mu.Unlock()
				if cur == applied {
					continue
				}
				if cur {
					probe := e.opts.BindIfaceProbe
					if probe == nil {
						probe = pkgdirect.ProbeBindIface
					}
					idx, name, err := probe()
					if err != nil {
						e.log.Warn("direct: fake-ip tunnel detected but no bindable interface, keeping current binding", "err", err)
						continue
					}
					e.log.Info("direct: fake-ip tunnel detected, binding direct UDP to physical interface", "iface", name)
					e.rebuild(ctx, idx, name)
				} else {
					e.log.Info("direct: fake-ip tunnel gone, reverting to all-interface binding")
					e.rebuild(ctx, 0, "")
				}
			}
		}
	}()
}

// headStrs 取前 n 个字符串（诊断日志截断用）。
func headStrs(list []string, n int) []string {
	if len(list) > n {
		return list[:n]
	}
	return list
}

// bypassIfaceName 当前 bypass 绑定的接口名（未绑定返回空串）。
func (e *Engine) bypassIfaceName() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bypassIface
}

// detectFakeIP 默认的 fake-ip TUN 在场判定：任一接口地址落在 198.18/15。
// 与 iOS 端 LANProbePolicy.hasFakeIPTunnel 同判据。
func (e *Engine) detectFakeIP() bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		e.mu.Lock()
		keep := e.bypassActive
		e.mu.Unlock()
		return keep // 读不到接口表：保持现状，等下一拍
	}
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && pkgdirect.IsFakeIPTunnelIP(ipn.IP) {
			return true
		}
	}
	return false
}

// SetSendSignal 注入信令出口（serve 在 relayclient 构造后接线；
// 引擎构造早于 relay 客户端，故用 setter 而非 Options）。
func (e *Engine) SetSendSignal(f func(wire.P2PSignal) error) {
	e.opts.SendSignal = f
}

// SetSTUNServers 注入 STUN 服务器（serve 接线 relayclient OnFeatures）。
// relay 的 features 形如 ["direct", "stun=host:port"]——在此归一化：只留
// stun= 条目并剥前缀。此前不做归一化是个被掩盖的潜伏 bug：裸 "direct" 与
// 带前缀的条目一路进 keepalive，靠 fake-ip DNS 通配劫持「歪打正着」（怪
// 域名解析成假地址、经代理转发到真 STUN，映射回来的是境外出口 IP——12-05
// 记录的污染形态）；阶段② 的 scoped 解析器对怪域名如实失败，才暴露出来。
// 重复调用以最新为准并重启保活循环。
func (e *Engine) SetSTUNServers(servers []string) {
	e.mu.Lock()
	e.stunSrvs = normalizeSTUNSpecs(servers)
	started := e.started
	e.mu.Unlock()
	if started && len(e.stunSrvs) > 0 {
		e.startKeepalive(context.Background())
	}
}

// normalizeSTUNSpecs 从能力位提取 STUN 服务器（"stun=host:port" →
// "host:port"）；无前缀条目（如 "direct"）丢弃。
func normalizeSTUNSpecs(features []string) []string {
	var out []string
	for _, f := range features {
		if spec, ok := strings.CutPrefix(f, "stun="); ok && spec != "" {
			out = append(out, spec)
		}
	}
	return out
}

// startKeepalive 启动（或替换）STUN 保活循环。旧循环经 Stop 收敛，避免泄漏。
// servers 走 effectiveSTUN()：bypass 模式下先经绑接口 scoped DNS 解析成
// IP 字面量（域名会被 fake-ip DNS 答成假地址）。
func (e *Engine) startKeepalive(ctx context.Context) {
	e.mu.Lock()
	old := e.ka
	h := e.host
	e.mu.Unlock()
	if h == nil {
		return
	}
	servers := e.effectiveSTUN()
	if len(servers) == 0 {
		return
	}
	if old != nil {
		old.Stop()
	}
	ka := pkgdirect.StartKeepalive(ctx, h, servers, 20*time.Second)
	e.mu.Lock()
	e.ka = ka
	e.mu.Unlock()
}

// effectiveSTUN 当前生效的 STUN 服务器列表：非 bypass = 原样；bypass = 逐条
// 经 scoped DNS 解析成 IP 字面量，解析失败的条目沿用原值（keepalive 探测
// 会自行失败，映射缺失降级为仅 LAN/接口候选——如实降级，不阻塞直连）。
func (e *Engine) effectiveSTUN() []string {
	e.mu.Lock()
	raw := append([]string(nil), e.stunSrvs...)
	active, idx := e.bypassActive, e.bypassIfaceIdx
	e.mu.Unlock()
	if !active || len(raw) == 0 {
		return raw
	}
	resolve := e.opts.ResolveSTUNSpec
	if resolve == nil {
		resolve = resolveSTUNSpec
	}
	out := make([]string, 0, len(raw))
	for _, spec := range raw {
		if r := resolve(spec, idx); r != "" {
			out = append(out, r)
			e.log.Info("direct: stun server resolved via scoped dns", "spec", spec, "resolved", r)
			continue
		}
		e.log.Warn("direct: stun host resolve failed under bypass, keeping original spec", "spec", spec)
		out = append(out, spec)
	}
	return out
}

// HandleOffer 处理手机发来的 offer 信令（relayclient readLoop 回调）：
// 开窗 → 异步互拨 → 回 answer（携带 hook 候选 + sshd 指纹）。
// 任何解析/形态问题静默丢弃并打日志——信令不可存，错过的 offer 由手机重试。
func (e *Engine) HandleOffer(sig wire.P2PSignal) {
	payload, err := pkgdirect.ParseSignal(sig.Body)
	if err != nil {
		e.log.Warn("direct: bad offer body", "err", err)
		return
	}
	if payload.Phase != pkgdirect.PhaseOffer {
		e.log.Warn("direct: unexpected phase", "phase", payload.Phase)
		return
	}
	target, err := payload.Target()
	if err != nil {
		e.log.Warn("direct: bad offer target", "err", err)
		return
	}

	// 开窗：该 peer 的入站连接/流在 TTL 内放行
	e.mu.Lock()
	e.pruneLocked()
	e.window[payload.PeerID] = e.opts.Now().Add(windowTTL)
	e.mu.Unlock()
	e.log.Info("direct: offer received, window opened", "peer", payload.PeerID,
		"phone_candidates", len(payload.Addrs))

	h := e.currentHost()
	if h == nil {
		e.log.Warn("direct: engine not started, offer dropped")
		return
	}

	// 异步互拨：hook 主动向手机候选发包（开 hook 侧 NAT 方向 + 与手机侧
	// 的拨号交叉完成握手）。重试窗 = 窗口 TTL（30s）：打洞需要**双方拍窗
	// 重叠**才有交叉流——单发 8s 的重叠概率太低（真机蜂窝格多次全灭实证，
	// 尖刺时代的 45s/180s 双端重试窗才是成功形态）。每拍预算 8s，拍间 2s，
	// 拍到窗口关闭为止。
	go func() {
		deadline := time.Now().Add(windowTTL)
		beat := 0
		for time.Now().Before(deadline) {
			beat++
			ctx, cancel := context.WithTimeout(context.Background(), dialBudget)
			_, err := pkgdirect.Dial(ctx, h, target, dialBudget)
			cancel()
			if err == nil {
				e.log.Info("direct: mutual dial connected", "beat", beat)
				return // 交叉流建立，收工
			}
			e.log.Info("direct: dial beat failed", "beat", beat, "err", err)
			time.Sleep(2 * time.Second)
		}
	}()

	// 回 answer：hook 候选 + sshd 指纹（手机端 HostRecord 绑定依据）
	mappings := e.latestMappings()
	addrs, stunNotes := pkgdirect.Collect(h, mappings)
	hostAddrs := h.Addrs()
	e.log.Info("direct: answer assembled", "addrs", len(addrs), "mappings", len(mappings),
		"stun", stunNotes, "iface", e.bypassIfaceName(),
		"host_addrs", len(hostAddrs), "host_addrs_head", headStrs(hostAddrs, 3))
	answer := pkgdirect.Signal{
		Version:         pkgdirect.SignalVersion,
		Phase:           pkgdirect.PhaseAnswer,
		PeerID:          h.PeerID().String(),
		Addrs:           addrs,
		SSHFingerprints: e.opts.SSHFingerprints(),
		TS:              e.opts.Now().Unix(),
	}
	text, err := answer.Marshal()
	if err != nil {
		e.log.Warn("direct: marshal answer failed", "err", err)
		return
	}
	if e.opts.SendSignal == nil {
		e.log.Warn("direct: no signal sender wired, answer dropped")
		return
	}
	if err := e.opts.SendSignal(wire.P2PSignal{
		V: wire.Version, Kind: wire.KindP2PSignal, MsgID: id.New(),
		DaemonID: e.opts.DaemonID, DeviceID: sig.DeviceID,
		Body: text, TS: e.opts.Now().Unix(),
	}); err != nil {
		e.log.Warn("direct: send answer failed", "err", err)
	}
}

// Status 返回 doctor / gateway ExtraStatus 用的状态快照。
func (e *Engine) Status() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]any{
		"enabled":  e.started,
		"ssh_port": e.opts.SSHPort,
	}
	if e.host != nil {
		out["peer_id"] = e.host.PeerID().String()
		out["udp_port"] = e.host.QUICPort()
	}
	if e.ka != nil && e.ka.Latest() != nil {
		out["public_mapping"] = e.ka.Latest().String()
	}
	if e.bypassActive {
		out["bypass_iface"] = e.bypassIface
		out["bypass_iface_index"] = e.bypassIfaceIdx
	}
	out["windows"] = len(e.pruneLocked())
	return out
}

// Stop 停止引擎（幂等；host 也挂了 ctx.Done 双保险）。
func (e *Engine) Stop() {
	e.mu.Lock()
	h := e.host
	ka := e.ka
	watch := e.watchCancel
	e.host = nil
	e.started = false
	e.watchCancel = nil
	e.mu.Unlock()
	if watch != nil {
		watch()
	}
	if ka != nil {
		ka.Stop()
	}
	if h != nil {
		_ = h.Close()
	}
}

// ---- 内部 ----

func (e *Engine) currentHost() *pkgdirect.Host {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.host
}

func (e *Engine) latestMappings() []*net.UDPAddr {
	e.mu.Lock()
	ka := e.ka
	e.mu.Unlock()
	if ka == nil || ka.Latest() == nil {
		return nil
	}
	return []*net.UDPAddr{ka.Latest()}
}

// pruneLocked 清理过期窗口并返回现存窗口表（调用方须持 mu）。
func (e *Engine) pruneLocked() map[string]time.Time {
	now := e.opts.Now()
	for id, until := range e.window {
		if now.After(until) {
			delete(e.window, id)
		}
	}
	return e.window
}

// authorize 管道流级复验：peer 必须在有效窗口内。
func (e *Engine) authorize(id peer.ID) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pruneLocked()
	until, ok := e.window[id.String()]
	return ok && e.opts.Now().Before(until)
}

// windowGater 把窗口校验前置到 libp2p 连接握手层（与流级 Authorize 同一份
// 窗口，双保险）。只拦入站；本端主动拨号（InterceptPeerDial / AddrDial）不
// 受窗口约束——hook 收到 offer 后要主动回拨手机，拨号方向无需放行依据。
type windowGater Engine

func (g *windowGater) InterceptPeerDial(peer.ID) bool { return true }

func (g *windowGater) InterceptAddrDial(peer.ID, ma.Multiaddr) bool { return true }

func (g *windowGater) InterceptAccept(network.ConnMultiaddrs) bool {
	// 握手前拿不到对端 peer ID（ConnMultiaddrs 只有地址），放行；
	// 身份校验由 InterceptSecured（握手后）承担
	return true
}

func (g *windowGater) InterceptSecured(_ network.Direction, id peer.ID, _ network.ConnMultiaddrs) bool {
	return (*Engine)(g).authorize(id)
}

func (g *windowGater) InterceptUpgraded(c network.Conn) (bool, control.DisconnectReason) {
	return (*Engine)(g).authorize(c.RemotePeer()), 0
}

var _ connmgr.ConnectionGater = (*windowGater)(nil)

func netJoinHostPort(host string, port int) string {
	return host + ":" + strconv.Itoa(port)
}
