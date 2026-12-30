// Package etcdtest provides reusable local etcd cluster and store helpers
// for integration, conformance, and failover chaos tests across modules.
package etcdtest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type memberProc struct {
	cmd     *exec.Cmd
	output  *bytes.Buffer
	done    chan error
	stopped atomic.Bool
}

// Cluster manages a disposable local etcd cluster of 1 or more members.
type Cluster struct {
	members   []*memberProc
	endpoints []string
}

// Endpoints returns a copy of the cluster's client endpoint URLs.
func (c *Cluster) Endpoints() []string {
	return append([]string(nil), c.endpoints...)
}

// KillMember abruptly kills the member at idx and waits for process exit.
func (c *Cluster) KillMember(idx int) {
	if idx < 0 || idx >= len(c.members) {
		return
	}
	m := c.members[idx]
	if m.stopped.Swap(true) {
		return
	}
	if m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
	}
	<-m.done
}

// StopAll gracefully terminates all remaining cluster members.
func (c *Cluster) StopAll() {
	for _, m := range c.members {
		if m.stopped.Swap(true) {
			continue
		}
		if m.cmd.Process != nil {
			_ = m.cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-m.done:
		case <-time.After(3 * time.Second):
			if m.cmd.Process != nil {
				_ = m.cmd.Process.Kill()
			}
			<-m.done
		}
	}
}

// OpenStore opens an *etcd.Store targeting the cluster under prefix and
// registers Close cleanup with t.
func (c *Cluster) OpenStore(t testing.TB, ctx context.Context, prefix string) *etcd.Store {
	t.Helper()
	st, err := etcd.Open(ctx, etcd.Config{
		Endpoints:   c.endpoints,
		Prefix:      prefix,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("etcd.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// AllocLoopbackPorts reserves count distinct free TCP loopback ports and
// releases their listeners for immediate reuse.
func AllocLoopbackPorts(t testing.TB, count int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	ports := make([]int, 0, count)
	for range count {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			t.Fatalf("allocate loopback port: %v", err)
		}
		listeners = append(listeners, ln)
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}
	return ports
}

// RandomHexToken returns a cryptographically random hex string of 2*nBytes characters.
func RandomHexToken(t testing.TB, nBytes int) string {
	t.Helper()
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(buf)
}

// ConfiguredEndpoints parses FASTKIT_ETCD_ENDPOINTS into trimmed endpoint URLs.
func ConfiguredEndpoints() []string {
	return ConfiguredEndpointsFrom("FASTKIT_ETCD_ENDPOINTS")
}

// ConfiguredEndpointsFrom returns the first non-empty comma-separated endpoint
// list found among envKeys.
func ConfiguredEndpointsFrom(envKeys ...string) []string {
	for _, key := range envKeys {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		parts := strings.Split(raw, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// Endpoints returns configured endpoints if set, or starts a disposable
// single-node local etcd process (skipping the test if etcd is not in PATH).
func Endpoints(t testing.TB) []string {
	t.Helper()
	if eps := ConfiguredEndpoints(); len(eps) > 0 {
		return eps
	}
	return StartSingle(t).Endpoints()
}

// StartSingle starts a disposable single-node local etcd server.
func StartSingle(t testing.TB) *Cluster {
	t.Helper()
	return StartCluster(t, 1)
}

// StartCluster starts a disposable local etcd cluster with memberCount nodes,
// waits until quorum accepts a write, and registers StopAll via t.Cleanup.
func StartCluster(t testing.TB, memberCount int) *Cluster {
	t.Helper()
	if memberCount <= 0 {
		t.Fatalf("invalid etcd member count: %d", memberCount)
	}
	etcdBin, err := exec.LookPath("etcd")
	if err != nil {
		t.Skipf("etcd binary not found in PATH (%v); skipping local etcd test", err)
	}

	ports := AllocLoopbackPorts(t, memberCount*2)
	baseDir := t.TempDir()
	clusterToken := "fastkit-test-" + RandomHexToken(t, 6)

	initialParts := make([]string, 0, memberCount)
	peerURLs := make([]string, memberCount)
	clientURLs := make([]string, memberCount)
	names := make([]string, memberCount)
	for i := range memberCount {
		names[i] = fmt.Sprintf("etcd-%d", i)
		peerURLs[i] = fmt.Sprintf("http://127.0.0.1:%d", ports[i*2])
		clientURLs[i] = fmt.Sprintf("http://127.0.0.1:%d", ports[i*2+1])
		initialParts = append(initialParts, fmt.Sprintf("%s=%s", names[i], peerURLs[i]))
	}
	initialCluster := strings.Join(initialParts, ",")

	cluster := &Cluster{
		members:   make([]*memberProc, 0, memberCount),
		endpoints: append([]string(nil), clientURLs...),
	}
	for i := range memberCount {
		dataDir := filepath.Join(baseDir, names[i])
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dataDir, err)
		}
		var out bytes.Buffer
		args := []string{
			"--name=" + names[i],
			"--data-dir=" + dataDir,
			"--listen-peer-urls=" + peerURLs[i],
			"--initial-advertise-peer-urls=" + peerURLs[i],
			"--listen-client-urls=" + clientURLs[i],
			"--advertise-client-urls=" + clientURLs[i],
			"--initial-cluster=" + initialCluster,
			"--initial-cluster-token=" + clusterToken,
			"--initial-cluster-state=new",
			"--log-level=error",
			"--quota-backend-bytes=67108864",
		}
		if memberCount > 1 {
			args = append(args, "--heartbeat-interval=50", "--election-timeout=500")
		}
		cmd := exec.Command(etcdBin, args...)
		cmd.Stdout = &out
		cmd.Stderr = &out
		if err := cmd.Start(); err != nil {
			cluster.StopAll()
			t.Fatalf("start %s: %v", names[i], err)
		}
		m := &memberProc{cmd: cmd, output: &out, done: make(chan error, 1)}
		go func(proc *memberProc) { proc.done <- proc.cmd.Wait() }(m)
		cluster.members = append(cluster.members, m)
	}
	t.Cleanup(cluster.StopAll)

	probeClient, err := clientv3.New(clientv3.Config{
		Endpoints:   cluster.endpoints,
		DialTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("etcd probe client: %v", err)
	}
	defer func() { _ = probeClient.Close() }()

	deadline := time.Now().Add(20 * time.Second)
	var lastErr error
	for {
		callCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ml, mlErr := probeClient.MemberList(callCtx)
		var putErr error
		if mlErr == nil && len(ml.Members) == memberCount {
			_, putErr = probeClient.Put(callCtx, "/fastkit-etcdtest-probe", "ok")
		}
		cancel()
		if mlErr == nil && len(ml.Members) == memberCount && putErr == nil {
			return cluster
		}
		lastErr = mlErr
		if lastErr == nil {
			lastErr = putErr
		}
		for i, m := range cluster.members {
			select {
			case exitErr := <-m.done:
				m.stopped.Store(true)
				t.Fatalf("local etcd member %d exited early (%v): %s", i, exitErr, m.output.String())
			default:
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d-node etcd cluster did not become ready (%v)", memberCount, lastErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// OpenIsolatedStore connects to endpoints with a unique random prefix under
// prefixBase (default "/fastkit-test") and registers prefix cleanup + Close.
func OpenIsolatedStore(t testing.TB, endpoints []string, prefixBase string) (*etcd.Store, *clientv3.Client, string) {
	t.Helper()
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("etcd client: %v", err)
	}
	if prefixBase == "" {
		prefixBase = "/fastkit-test"
	}
	prefix := strings.TrimRight(prefixBase, "/") + "/" + rand.Text()
	store := etcd.NewBorrowed(client, prefix)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = store.Close()
		_, _ = client.Delete(ctx, prefix, clientv3.WithPrefix())
		_ = client.Close()
	})
	return store, client, prefix
}

// CrashableStore wraps *etcd.Store so chaos tests can simulate an abrupt
// leader crash without revoking its etcd lease, forcing real server-side TTL expiry.
type CrashableStore struct {
	*etcd.Store
	crashed atomic.Bool
}

// NewCrashableStore returns a CrashableStore wrapping s.
func NewCrashableStore(s *etcd.Store) *CrashableStore {
	return &CrashableStore{Store: s}
}

// Crash blocks subsequent lease renewals and releases on this wrapper.
func (s *CrashableStore) Crash() { s.crashed.Store(true) }

func (s *CrashableStore) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	if s.crashed.Load() {
		return context.Canceled
	}
	return s.Store.ReleaseLease(ctx, req)
}

func (s *CrashableStore) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if s.crashed.Load() {
		return objstore.Lease{}, false, context.Canceled
	}
	return s.Store.RenewLease(ctx, req)
}
