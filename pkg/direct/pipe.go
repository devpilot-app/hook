package direct

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// ServeOptions 是 ServeDirect 的服务端参数。
type ServeOptions struct {
	// Authorize 流级复验：对刚建流的远端 peer ID 做二次校验（hook 侧实现为
	// 「信令窗口放行名单」——gater 是连接级前置，窗口是流级时效）。nil = 全放行
	//（仅测试用；生产必须注入）。
	Authorize func(peer.ID) bool
	// DialTarget 返回本机管道目标（hook 侧 = "127.0.0.1:<ssh_port>"，来自
	// config.json）。目标永远取自本端配置，绝不取自对端请求——这是「不是
	// 代理/VPN」的结构性保证。
	DialTarget func() (string, error)
	// MaxStreams 并发直连流上限（hook 建议 4）。超限的流立即 Reset。
	MaxStreams int
}

// ServeDirect 在 host 上挂直连流服务：每条流先过 Authorize，再字节级管道到
// DialTarget()。阻塞无碍——libp2p 的 stream handler 天然并发。
func ServeDirect(h *Host, opts ServeOptions) {
	if opts.MaxStreams <= 0 {
		opts.MaxStreams = 4
	}
	sem := make(chan struct{}, opts.MaxStreams)
	h.h.SetStreamHandler(ProtocolID, func(s network.Stream) {
		remote := s.Conn().RemotePeer()
		if opts.Authorize != nil && !opts.Authorize(remote) {
			_ = s.Reset()
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = s.Reset()
			return
		}
		defer func() { <-sem }()
		serveOne(s, opts)
	})
}

// serveOne 单条流的管道生命周期。
func serveOne(s network.Stream, opts ServeOptions) {
	defer func() { _ = s.Close() }()
	target, err := opts.DialTarget()
	if err != nil {
		_ = s.Reset()
		return
	}
	up, err := net.Dial("tcp", target)
	if err != nil {
		_ = s.Reset()
		return
	}
	defer func() { _ = up.Close() }()

	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(up, s)
		_ = up.(*net.TCPConn).CloseWrite()
		done <- err
	}()
	go func() {
		_, err := io.Copy(s, up)
		_ = s.CloseWrite()
		done <- err
	}()
	// 任一方向结束即收尾（CloseWrite 半关让对端排空，随后双向关闭）
	<-done
	_ = s.Close()
}

// DialAndPipe 是手机桥视角的便捷封装：打洞 + 打开直连流，返回流供 SSH 使用。
// 打洞失败/流建立失败都返回错误；调用方按重试窗自行编排（iOS 侧 45s 预算）。
func DialAndPipe(ctx context.Context, h *Host, target peer.AddrInfo, timeout time.Duration) (network.Stream, network.Conn, error) {
	conn, err := Dial(ctx, h, target, timeout)
	if err != nil {
		return nil, nil, err
	}
	stream, err := h.OpenStream(ctx, target.ID)
	if err != nil {
		return nil, conn, err
	}
	return stream, conn, nil
}
