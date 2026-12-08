// transport.go：relay 链路的传输层构建与本地地址监视。
//
// 设计背景（2026-12-06 三段事故取证，见 Docs/bugs 案例文档）：Mac 侧 fake-ip
// TUN 拆除时，hook 的 HTTP/2 连接（本地地址 = utun 自身地址 198.18.0.x）黑洞
// 化；标准库连接池仍视其为可用，重连新建的连接被丢弃、请求继续塞进死连接，
// 直到内核 TCP keepalive（Go 默认 15s idle + 9×15s ≈ 150s）报错才自愈——期间
// relay 判 daemon 离线，手机端与「Mac 关机」无法区分。对策四件：
//  1. 每个连接周期一个全新 http.Client（独立连接池），周期结束回收——死连接
//     不跨周期存活；
//  2. TCP keepalive 5s idle / 3s×3：黑洞化 socket ~14s 内被内核报错；
//  3. HTTP/2 PING 健康检查：TCP 栈活着但上游已死的黑洞 ≤~25s 被关（挂起中的
//     长轮询每 15s 一发 PING，顺带防 NAT/代理空闲回收）；
//  4. 监视连接本地地址：接口表里消失（TUN 拆除 / DHCP 换址）→ 立刻取消当前
//     周期、不退避直启新周期——只盯本链路自己的地址，其他 utun 翻动不误触发。
package relayclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"time"
)

// 内置传输层的定尺参数。
const (
	keepAliveIdle     = 5 * time.Second  // TCP_KEEPALIVE：空闲 5s 起探
	keepAliveInterval = 3 * time.Second  // TCP_KEEPINTVL：探针间隔
	keepAliveCount    = 3                // TCP_KEEPCNT：3 发无应答判死（~14s）
	h2SendPing        = 15 * time.Second // 无帧 15s 发健康检查 PING
	h2PingTimeout     = 10 * time.Second // PING 无回应 10s 关连接
	defaultWatchEvery = time.Second      // 本地地址监视节拍
)

// errLocalAddrGone：链路本地地址从接口表消失（TUN 拆除 / DHCP 换址）。
// Run 捕获后不退避、立即重建周期；字符串进 LastError 供 doctor / 排障辨认。
var errLocalAddrGone = errors.New("relayclient: relay link local address no longer assigned (interface change)")

// isFakeIPTunnelAddr 判定地址是否落在 fake-ip 段（198.18.0.0/15，代理 TUN
// 的假地址网段）。判定与 internal/agent 的网段表口径一致；nil / 非 IPv4 恒 false。
func isFakeIPTunnelAddr(ip net.IP) bool {
	if ip == nil || len(ip.To4()) != 4 {
		return false
	}
	v4 := ip.To4()
	return v4[0] == 198 && v4[1] >= 18 && v4[1] <= 19
}

// addrIP 从 net.Addr 提取 IP。接口表给 *net.IPNet（InterfaceAddrs），拨号
// 捕获给 *net.TCPAddr（LocalAddr），DNS 形态给 *net.IPAddr——三者都要认，
// 认不出返回 nil（调用方按「不可判」跳过，不得当作消失）。
func addrIP(a net.Addr) net.IP {
	switch v := a.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	case *net.TCPAddr:
		return v.IP
	case *net.UDPAddr:
		return v.IP
	default:
		return nil
	}
}

// newCycleDialer 内置拨号器：显式 TCP keepalive 定尺 + 拨号超时。
// 默认拨号器的 15s+9×15s 在 TUN 拆除场景下要 ~150s 才判死，是三段事故卡死
// 时长的直接来源——这里压到 ~14s。
func newCycleDialer(cfg Config) *net.Dialer {
	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = dialTimeout
	}
	return &net.Dialer{
		Timeout: timeout,
		KeepAliveConfig: net.KeepAliveConfig{
			Enable:   true,
			Idle:     keepAliveIdle,
			Interval: keepAliveInterval,
			Count:    keepAliveCount,
		},
	}
}

// requestBudgetFor 单请求总预算：挂起窗 + 拨号余量（与既有语义一致）。
func requestBudgetFor(cfg Config) time.Duration {
	dt := cfg.DialTimeout
	if dt <= 0 {
		dt = dialTimeout
	}
	wt := cfg.WaitTimeout
	if wt <= 0 {
		wt = DefaultWaitTimeout
	}
	return wt + dt
}

// newBuiltinHTTPClient 内置连接周期客户端：全新连接池 + 拨号捕获 + h2 健康
// 检查。onDial 在每次成功拨号后回调（捕获本地地址供地址监视；nil 跳过）。
func newBuiltinHTTPClient(cfg Config, onDial func(local, remote net.Addr)) *http.Client {
	dialer := newCycleDialer(cfg)
	tr := &http.Transport{
		ForceAttemptHTTP2: true,
		IdleConnTimeout:   90 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err == nil && onDial != nil {
				onDial(conn.LocalAddr(), conn.RemoteAddr())
			}
			return conn, err
		},
	}
	sendPing, ping := cfg.h2SendPingTimeout, cfg.h2PingTimeout
	if sendPing <= 0 {
		sendPing = h2SendPing
	}
	if ping <= 0 {
		ping = h2PingTimeout
	}
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: sendPing, PingTimeout: ping}
	if cfg.tlsInsecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // 测试缝：同包 h2 测试服自签证书
	}
	return &http.Client{
		Timeout:   requestBudgetFor(cfg),
		Transport: tr,
	}
}

// watchLocalAddrs 监视当前周期的链路本地地址：一旦全部从接口表消失，取消
// 周期（不退避重建）。只盯本链路自己拨出的地址——其他接口/utun 翻动、TUN
// 拉起都不触发；接口表读失败跳过该拍交给下一拍。Run 生命周期内常驻。
func (c *Client) watchLocalAddrs(ctx context.Context) {
	interval := c.cfg.NetWatchInterval
	if interval == 0 {
		interval = defaultWatchEvery
	}
	if interval < 0 {
		return // 测试缝：负值关闭监视
	}
	listAddrs := c.cfg.InterfaceAddrs
	if listAddrs == nil {
		listAddrs = net.InterfaceAddrs
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			addrs := c.cycleLocalAddrs()
			if len(addrs) == 0 {
				continue // 无在飞周期或注入客户端（无捕获），不动作
			}
			cur, err := listAddrs()
			if err != nil {
				continue
			}
			assigned := make(map[string]bool, len(cur))
			for _, a := range cur {
				if ip := addrIP(a); ip != nil {
					assigned[ip.String()] = true
				}
			}
			// 只对「解析得出 IP」的捕获地址做判定：解析不出（不可判）的
			// 条目不得当作消失——误判会造成秒级重连风暴（v0.12.2 实证）。
			alive := false
			seen := 0
			for _, a := range addrs {
				ip := addrIP(a)
				if ip == nil {
					continue
				}
				seen++
				if assigned[ip.String()] {
					alive = true
					break
				}
			}
			if seen > 0 && !alive {
				c.cancelCycle(errLocalAddrGone)
			}
		}
	}
}

// cycleLocalAddrs 返回当前周期已捕获的本地地址快照。
func (c *Client) cycleLocalAddrs() []net.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]net.Addr(nil), c.cycleAddrs...)
}

// beginCycle 开启连接周期：选定本周期客户端（注入 > 工厂缝 > 内置）并重置
// 周期态（状态位、捕获地址、features 去重、在飞事件表）。
func (c *Client) beginCycle() *http.Client {
	var cli *http.Client
	switch {
	case c.cfg.HTTPClient != nil:
		cli = c.cfg.HTTPClient
	case c.cfg.NewHTTPClient != nil:
		cli = c.cfg.NewHTTPClient()
	default:
		cli = newBuiltinHTTPClient(c.cfg, c.noteDial)
	}
	c.mu.Lock()
	c.cli = cli
	c.cycleAddrs = nil
	c.firstDialLogged = false
	c.status.Connected = true
	c.status.LastError = ""
	c.status.LastConnectedAt = c.cfg.Now().Unix()
	c.seenFeatures = nil               // 连接周期重置：能力位变化只在新周期首拍回调
	c.inFlight = make(map[string]bool) // 未确认的事件在新周期重发（原 WSS 同款）
	c.mu.Unlock()
	return cli
}

// endCycle 收敛连接周期：丢弃客户端引用并回收连接池。注入的 HTTPClient
// 不回收（归注入方管理）；死连接因此不跨周期存活——2026-12-06 案例「死
// ClientConn 吞掉所有重连」的跨周期面由此关闭。
func (c *Client) endCycle(cli *http.Client) {
	c.mu.Lock()
	if c.cli == cli {
		c.cli = nil
	}
	c.cycleAddrs = nil
	c.mu.Unlock()
	if cli != nil && cli != c.cfg.HTTPClient {
		cli.CloseIdleConnections()
	}
}

// noteDial 拨号捕获：记录本地地址供地址监视；周期首拨打一行链路诊断日志
// （via= 本地->远端；本地落在 fake-ip 段时附 fake_ip_tunnel=true——代理 TUN
// 在场的直接证据，2026-12-06 案例的取证锚点）。
func (c *Client) noteDial(local, remote net.Addr) {
	c.mu.Lock()
	c.cycleAddrs = append(c.cycleAddrs, local)
	first := !c.firstDialLogged
	c.firstDialLogged = true
	c.mu.Unlock()
	if first {
		attrs := []any{"via", local.String() + "->" + remote.String()}
		if isFakeIPTunnelAddr(addrIP(local)) {
			attrs = append(attrs, "fake_ip_tunnel", true)
		}
		c.log.Info("relay link established", attrs...)
	}
}

// cancelCycle 以给定原因取消当前连接周期（无周期时是 no-op）。
func (c *Client) cancelCycle(cause error) {
	c.mu.Lock()
	cancel := c.cycleCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

// currentClient 返回当前周期的 HTTP 客户端；无在飞周期（SendSignal 在周期
// 外触发）时临时构建一个——能拨新连接，用后随 GC 释放。
func (c *Client) currentClient() *http.Client {
	c.mu.Lock()
	cli := c.cli
	// 先取快照再解锁；注入客户端恒直接返回
	if cli == nil && c.cfg.HTTPClient != nil {
		cli = c.cfg.HTTPClient
	}
	c.mu.Unlock()
	if cli != nil {
		return cli
	}
	return newBuiltinHTTPClient(c.cfg, nil)
}
