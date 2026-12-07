//go:build !darwin

// bind_other.go：非 darwin 平台的绑定占位。云主机 hook（Linux）没有 fake-ip
// TUN 场景，BindIfaceIndex 恒 0；误设时报错浮出而非静默忽略。
package direct

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

func bindSupported() bool { return false }

// BindUDPControl 非 darwin 占位：使用即报错（不应被调到）。
func BindUDPControl(ifaceIdx int) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		return errors.New("direct: bind_iface_index not supported on this platform")
	}
}

func ProbeBindIface() (int, string, error) {
	return 0, "", errors.New("direct: interface probe not implemented on this platform")
}

func makeBoundListenUDP(ifaceIdx int) func(network string, laddr *net.UDPAddr) (net.PacketConn, error) {
	return func(network string, laddr *net.UDPAddr) (net.PacketConn, error) {
		return nil, fmt.Errorf("direct: bind_iface_index not supported on this platform")
	}
}
