//go:build unix

package daemon

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSendUnixgramRealSocket(t *testing.T) {
	t.Parallel()
	// Keep socket path short to stay well within macOS 104-byte sockaddr_un limit.
	dir, err := os.MkdirTemp("/tmp", "fk-sd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "n.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	if err := sendUnixgram("relative.sock", "READY=1"); err == nil {
		t.Fatal("expected relative NOTIFY_SOCKET to be rejected")
	}
	want := formatNotifyReady("ready")
	if err := sendUnixgram(sock, want); err != nil {
		t.Fatalf("sendUnixgram: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 128)
	n, _, err := conn.ReadFromUnix(buf)
	if err != nil {
		t.Fatalf("ReadFromUnix: %v", err)
	}
	if got := string(buf[:n]); got != want {
		t.Fatalf("received %q, want %q", got, want)
	}
}
