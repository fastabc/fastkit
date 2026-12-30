//go:build unix

package daemon

import (
	"fmt"
	"net"
	"strings"
	"time"
)

const notifyWriteTimeout = 2 * time.Second

func sendUnixgram(socketPath, state string) error {
	if !strings.HasPrefix(socketPath, "/") && !strings.HasPrefix(socketPath, "@") {
		return fmt.Errorf("daemon: invalid NOTIFY_SOCKET %q", socketPath)
	}
	addr := &net.UnixAddr{Name: socketPath, Net: "unixgram"}
	conn, err := net.DialUnix("unixgram", nil, addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetWriteDeadline(time.Now().Add(notifyWriteTimeout))
	_, err = conn.Write([]byte(state))
	return err
}
