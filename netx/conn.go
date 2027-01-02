package netx

import (
	"errors"
	"net"
)

type (
	connNetConner interface{ NetConn() net.Conn }
	connUnwrapper interface{ Unwrap() net.Conn }
)

func unwrapConnStep(conn net.Conn) net.Conn {
	switch u := conn.(type) {
	case connNetConner:
		return u.NetConn()
	case connUnwrapper:
		return u.Unwrap()
	default:
		return nil
	}
}

// Interface equality is not safe for arbitrary net.Conn implementations. The
// hop limit also terminates self-references and longer wrapper cycles.
func findConn[T any](conn net.Conn) (found T) {
	for depth := 0; conn != nil; depth++ {
		if v, ok := conn.(T); ok {
			return v
		}
		if depth == 16 {
			break
		}
		conn = unwrapConnStep(conn)
	}
	return found
}

// UnwrapTCPConn walks up to 16 wrapper layers supporting either NetConn()
// (*tls.Conn, PeekConn, etc.) or Unwrap() to locate the underlying *net.TCPConn.
func UnwrapTCPConn(conn net.Conn) *net.TCPConn {
	return findConn[*net.TCPConn](conn)
}

// CloseWrite sends a FIN without closing the read side, walking up to 16
// wrapper layers (NetConn() / Unwrap()) when the outermost conn does not
// implement CloseWrite directly.
func CloseWrite(conn net.Conn) error {
	type closeWriter interface{ CloseWrite() error }
	if cw := findConn[closeWriter](conn); cw != nil {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// TuneTCP enables TCP_NODELAY on the underlying *net.TCPConn if present.
func TuneTCP(conn net.Conn) {
	if tc := UnwrapTCPConn(conn); tc != nil {
		_ = tc.SetNoDelay(true)
	}
}

// ApplySocketBuffers applies OS SO_RCVBUF / SO_SNDBUF sizes when > 0.
func ApplySocketBuffers(conn net.Conn, readBytes, writeBytes int) {
	if readBytes <= 0 && writeBytes <= 0 {
		return
	}
	if tc := UnwrapTCPConn(conn); tc != nil {
		if readBytes > 0 {
			_ = tc.SetReadBuffer(readBytes)
		}
		if writeBytes > 0 {
			_ = tc.SetWriteBuffer(writeBytes)
		}
	}
}

// ApplyPacketBuffers applies OS SO_RCVBUF / SO_SNDBUF sizes on a UDP socket when > 0.
func ApplyPacketBuffers(pc net.PacketConn, readBytes, writeBytes int) {
	if pc == nil || (readBytes <= 0 && writeBytes <= 0) {
		return
	}
	type bufSetter interface {
		SetReadBuffer(int) error
		SetWriteBuffer(int) error
	}
	if bs, ok := pc.(bufSetter); ok {
		if readBytes > 0 {
			_ = bs.SetReadBuffer(readBytes)
		}
		if writeBytes > 0 {
			_ = bs.SetWriteBuffer(writeBytes)
		}
	}
}
