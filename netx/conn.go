package netx

import (
	"errors"
	"net"
)

// UnwrapTCPConn walks up to 16 wrapper layers supporting either NetConn()
// (*tls.Conn, PeekConn, etc.) or Unwrap() to locate the underlying *net.TCPConn.
func UnwrapTCPConn(conn net.Conn) *net.TCPConn {
	type netConner interface{ NetConn() net.Conn }
	type unwrapper interface{ Unwrap() net.Conn }
	for range 16 {
		if conn == nil {
			return nil
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			return tc
		}
		var next net.Conn
		switch u := conn.(type) {
		case netConner:
			next = u.NetConn()
		case unwrapper:
			next = u.Unwrap()
		default:
			return nil
		}
		if next == nil || next == conn {
			return nil
		}
		conn = next
	}
	return nil
}

// CloseWrite sends a FIN without closing the read side, walking up to 16
// wrapper layers (NetConn() / Unwrap()) when the outermost conn does not
// implement CloseWrite directly.
func CloseWrite(conn net.Conn) error {
	type closeWriter interface{ CloseWrite() error }
	type netConner interface{ NetConn() net.Conn }
	type unwrapper interface{ Unwrap() net.Conn }
	for range 16 {
		if conn == nil {
			return errors.ErrUnsupported
		}
		if cw, ok := conn.(closeWriter); ok {
			return cw.CloseWrite()
		}
		var next net.Conn
		switch u := conn.(type) {
		case netConner:
			next = u.NetConn()
		case unwrapper:
			next = u.Unwrap()
		default:
			return errors.ErrUnsupported
		}
		if next == nil || next == conn {
			return errors.ErrUnsupported
		}
		conn = next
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
