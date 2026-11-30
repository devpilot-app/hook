package direct

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pion/stun/v3"
)

// Probe 从给定 PacketConn 向 STUN 服务器发 Binding 请求，返回公网映射
//（XOR-MAPPED-ADDRESS）。
//
// 关键约束：pc 必须与 QUIC 监听/拨号共用同一本地端口（Host.SharedUDPConn），
// 否则测到的映射对打洞无意义——NAT 映射按 socket 粒度分配，换 socket 测出来
// 的 ip:port 不是 QUIC 会话将使用的那个。
//
// 超时走 SetReadDeadline（nonQUICPacketConn 以 context deadline 实现，真支持），
// 不用后台 goroutine 竞速——并发探测会互相抢包（ReadNonQUICPacket 是运输层
// 单一队列），探测必须串行。
func Probe(pc net.PacketConn, server *net.UDPAddr, timeout time.Duration) (*net.UDPAddr, error) {
	req := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if _, err := pc.WriteTo(req.Raw, server); err != nil {
			return nil, fmt.Errorf("stun write: %w", err)
		}
		buf := make([]byte, 1500)
		_ = pc.SetReadDeadline(time.Now().Add(timeout))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			lastErr = err
			continue
		}
		var m stun.Message
		m.Raw = buf[:n]
		if err := m.Decode(); err != nil {
			lastErr = err
			continue
		}
		if m.Type != stun.BindingSuccess || m.TransactionID != req.TransactionID {
			lastErr = errors.New("stun: not a matching binding response")
			continue
		}
		var xor stun.XORMappedAddress
		if err := xor.GetFrom(&m); err != nil {
			lastErr = err
			continue
		}
		return &net.UDPAddr{IP: xor.IP, Port: xor.Port}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("stun: no response")
	}
	return nil, lastErr
}

// ResolveServer 解析 "host:port" 形式的 STUN 服务器为 UDP 地址。
func ResolveServer(spec string) (*net.UDPAddr, error) {
	return net.ResolveUDPAddr("udp", spec)
}

// CollectMappings 串行探测一组 STUN 服务器，返回全部成功映射。
// 探测必须串行（运输层单一队列，并发互相抢包）。
func CollectMappings(pc net.PacketConn, servers []string, timeout time.Duration) []*net.UDPAddr {
	var mappings []*net.UDPAddr
	for _, spec := range servers {
		srv, err := ResolveServer(spec)
		if err != nil {
			continue
		}
		mp, err := Probe(pc, srv, timeout)
		if err != nil {
			continue
		}
		mappings = append(mappings, mp)
	}
	return mappings
}

// Keepalive 是 hook 常驻侧的 STUN 保活循环：周期性从 QUIC 共用 socket 探测
// 公网映射——既刷新 NAT 绑定（打洞窗口外的 idle 期映射不会过期），也让
// hook 对外通告的候选始终是当前真实映射。
type Keepalive struct {
	mu     sync.Mutex
	latest *net.UDPAddr
	cancel context.CancelFunc
	done   chan struct{}
}

// StartKeepalive 启动保活循环：立即探一次，此后按 interval 重探直到 ctx
// 取消或 Stop。探测失败保留上一次结果（NAT 短时抖动不该清掉已知映射）。
func StartKeepalive(ctx context.Context, h *Host, servers []string, interval time.Duration) *Keepalive {
	ctx, cancel := context.WithCancel(ctx)
	k := &Keepalive{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(k.done)
		probe := func() {
			pc, err := h.SharedUDPConn()
			if err != nil {
				return
			}
			defer func() { _ = pc.Close() }()
			for _, spec := range servers {
				srv, err := ResolveServer(spec)
				if err != nil {
					continue
				}
				mp, err := Probe(pc, srv, 4*time.Second)
				if err != nil {
					continue
				}
				k.mu.Lock()
				k.latest = mp
				k.mu.Unlock()
				return
			}
		}
		probe()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				probe()
			}
		}
	}()
	return k
}

// Latest 返回最近一次探测到的 v4 公网映射；尚无结果时返回 nil。
func (k *Keepalive) Latest() *net.UDPAddr {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.latest
}

// Stop 停止保活循环（幂等）。
func (k *Keepalive) Stop() {
	k.cancel()
	<-k.done
}
