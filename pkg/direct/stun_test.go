package direct

import (
	"net"
	"testing"
	"time"

	"github.com/pion/stun/v3"
)

// newSTUNResponder 起一个最小 STUN Binding responder（仅测试用）：对每个
// BindingRequest 回 BindingSuccess，XOR-MAPPED-ADDRESS 填请求方地址。
func newSTUNResponder(t *testing.T) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stun responder listen: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var m stun.Message
			m.Raw = append([]byte(nil), buf[:n]...)
			if m.Decode() != nil || m.Type != stun.BindingRequest {
				continue
			}
			ua, ok := addr.(*net.UDPAddr)
			if !ok {
				continue
			}
			out, err := stun.Build(
				stun.NewTransactionIDSetter(m.TransactionID),
				stun.BindingSuccess,
			)
			if err != nil {
				continue
			}
			xor := stun.XORMappedAddress{IP: ua.IP, Port: ua.Port}
			if xor.AddTo(out) != nil {
				continue
			}
			_, _ = conn.WriteTo(out.Raw, addr)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr)
}

func TestProbeReturnsRequesterMapping(t *testing.T) {
	server := newSTUNResponder(t)
	h, err := New(Options{})
	if err != nil {
		t.Fatalf("new host: %v", err)
	}
	defer func() { _ = h.Close() }()

	pc, err := h.SharedUDPConn()
	if err != nil {
		t.Fatalf("shared udp conn: %v", err)
	}
	defer func() { _ = pc.Close() }()

	mp, err := Probe(pc, server, 2*time.Second)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	// 回环 responder 场景：映射的端口应等于本端 socket 端口（loopback 无 NAT）
	local := pc.LocalAddr().(*net.UDPAddr)
	if mp.Port != local.Port {
		t.Fatalf("mapped port %d != local port %d", mp.Port, local.Port)
	}
}

func TestProbeTimeoutOnSilentServer(t *testing.T) {
	// 指向一个不回包的端口（握着但只收不发）
	blackHole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("black hole listen: %v", err)
	}
	defer func() { _ = blackHole.Close() }()

	h, err := New(Options{})
	if err != nil {
		t.Fatalf("new host: %v", err)
	}
	defer func() { _ = h.Close() }()
	pc, err := h.SharedUDPConn()
	if err != nil {
		t.Fatalf("shared udp conn: %v", err)
	}
	defer func() { _ = pc.Close() }()

	started := time.Now()
	if _, err := Probe(pc, blackHole.LocalAddr().(*net.UDPAddr), 300*time.Millisecond); err == nil {
		t.Fatal("probe should fail against silent server")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("probe took %v, SetReadDeadline not effective", elapsed)
	}
}

func TestKeepaliveUpdatesLatest(t *testing.T) {
	server := newSTUNResponder(t)
	h, err := New(Options{})
	if err != nil {
		t.Fatalf("new host: %v", err)
	}
	defer func() { _ = h.Close() }()

	k := StartKeepalive(t.Context(), h, []string{server.String()}, 100*time.Millisecond)
	defer k.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if k.Latest() != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("keepalive never produced a mapping")
}
