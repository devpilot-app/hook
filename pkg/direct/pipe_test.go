package direct

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// newEchoTCPServer 起一个本地 TCP echo（模拟 sshd 的字节回环；直连管道的
// 对端在本包测试里永远是一个回环 TCP 服务）。
func newEchoTCPServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

func TestServeDirectEcho(t *testing.T) {
	a, b := newTestHosts(t)
	echoAddr := newEchoTCPServer(t)

	ServeDirect(b, ServeOptions{
		DialTarget: func() (string, error) { return echoAddr, nil },
		Authorize:  func(peer.ID) bool { return true },
		MaxStreams: 4,
	})

	ctx := context.Background()
	if _, err := Dial(ctx, a, mustTarget(t, b), 8*time.Second); err != nil {
		t.Fatalf("dial: %v", err)
	}
	stream, err := a.OpenStream(ctx, b.PeerID())
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))

	payload := []byte("ssh-bytes-through-the-direct-pipe")
	if _, err := stream.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != string(payload) {
		t.Fatalf("pipe round trip mismatch: %q", buf)
	}
}

func TestServeDirectAuthorizeRejects(t *testing.T) {
	a, b := newTestHosts(t)

	ServeDirect(b, ServeOptions{
		DialTarget: func() (string, error) { return "127.0.0.1:1", nil },
		Authorize:  func(peer.ID) bool { return false }, // 全拒
		MaxStreams: 4,
	})

	ctx := context.Background()
	if _, err := Dial(ctx, a, mustTarget(t, b), 8*time.Second); err != nil {
		t.Fatalf("dial: %v", err)
	}
	stream, err := a.OpenStream(ctx, b.PeerID())
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))

	// 被拒流会被 Reset：读/写任一方向必须报错，且不能读到任何数据
	if _, err := stream.Write([]byte("x")); err == nil {
		// 写入可能成功进缓冲，读必须失败
		buf := make([]byte, 8)
		if _, err := stream.Read(buf); err == nil {
			t.Fatal("unauthorized stream should be reset, but read succeeded")
		}
	}
}

func TestServeDirectMaxStreams(t *testing.T) {
	a, b := newTestHosts(t)
	echoAddr := newEchoTCPServer(t)

	const maxStreams = 2
	ServeDirect(b, ServeOptions{
		DialTarget: func() (string, error) { return echoAddr, nil },
		Authorize:  func(peer.ID) bool { return true },
		MaxStreams: maxStreams,
	})

	ctx := context.Background()
	if _, err := Dial(ctx, a, mustTarget(t, b), 8*time.Second); err != nil {
		t.Fatalf("dial: %v", err)
	}

	// 占满配额：每条 holder 先完成一次回环往返——证明服务端 handler 已在
	// 运行并持有信号量（比盲等 sleep 确定性高）
	holders := make([]network.Stream, 0, maxStreams)
	for i := 0; i < maxStreams; i++ {
		s, err := a.OpenStream(ctx, b.PeerID())
		if err != nil {
			t.Fatalf("open holder %d: %v", i, err)
		}
		_ = s.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := s.Write([]byte("hold")); err != nil {
			t.Fatalf("holder %d write: %v", i, err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatalf("holder %d read: %v", i, err)
		}
		holders = append(holders, s)
	}
	defer func() {
		for _, s := range holders {
			_ = s.Close()
		}
	}()

	extra, err := a.OpenStream(ctx, b.PeerID())
	if err != nil {
		t.Fatalf("open extra stream: %v", err)
	}
	defer func() { _ = extra.Close() }()
	_ = extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = extra.Write([]byte("overflow"))
	if err == nil {
		buf := make([]byte, 8)
		_, err = extra.Read(buf)
	}
	if err == nil {
		t.Fatal("stream beyond MaxStreams should be reset, but it stayed alive")
	}
}

func TestDialTargetError(t *testing.T) {
	a, b := newTestHosts(t)
	ServeDirect(b, ServeOptions{
		DialTarget: func() (string, error) { return "", context.Canceled },
		Authorize:  func(peer.ID) bool { return true },
		MaxStreams: 4,
	})

	ctx := context.Background()
	if _, err := Dial(ctx, a, mustTarget(t, b), 8*time.Second); err != nil {
		t.Fatalf("dial: %v", err)
	}
	stream, err := a.OpenStream(ctx, b.PeerID())
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = stream.Write([]byte("x"))
	buf := make([]byte, 8)
	if _, err := stream.Read(buf); err == nil {
		t.Fatal("dial target failure should reset the stream, but read succeeded")
	}
}

// mustTarget 统一组装拨号目标（测试辅助）。
func mustTarget(t *testing.T, h *Host) peer.AddrInfo {
	t.Helper()
	s := Signal{PeerID: h.PeerID().String(), Addrs: h.Addrs()}
	pi, err := s.Target()
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	return pi
}
