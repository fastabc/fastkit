package etcd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	defaultPrefix      = "/fastkit/objstore"
	defaultWatchBuffer = 1024
	maxTLSFileBytes    = 1 << 20 // 1 MiB
	// txnOpLimit matches etcd's default --max-txn-ops (128).
	txnOpLimit = 128
)

// Config controls etcd Store construction.
type Config struct {
	Endpoints            []string
	Prefix               string
	DialTimeout          time.Duration
	DialKeepAliveTime    time.Duration
	DialKeepAliveTimeout time.Duration
	AutoSyncInterval     time.Duration
	TLSConfig            *tls.Config // mutually exclusive with CAFile/CertFile/KeyFile
	CAFile               string
	CertFile             string
	KeyFile              string
	Username             string
	Password             string
	MaxTxnOps            int // zero selects etcd's default of 128
	WatchBuffer          int // zero selects defaultWatchBuffer (1024)
}

// Store persists versioned objects and leases in etcd v3.
type Store struct {
	lifecycle   *storeLifetime
	client      *clientv3.Client
	prefix      string
	maxTxnOps   int
	watchBuffer int
}

// Kept behind a pointer: the published Store type is comparable, and handles
// copying a Store value must observe the same lifecycle and idempotent Close.
type storeLifetime struct {
	borrowed  bool
	ctx       context.Context
	stop      context.CancelFunc
	closeOnce sync.Once
	closeErr  error
}

type fencedStore struct {
	*Store
	source objstore.FenceTokenSource
}

var (
	_ objstore.Store              = (*Store)(nil)
	_ objstore.Store              = fencedStore{}
	_ objstore.MetaLister         = (*Store)(nil)
	_ objstore.MetaLister         = fencedStore{}
	_ objstore.LeaseStore         = (*Store)(nil)
	_ objstore.TransactionLimiter = (*Store)(nil)
	_ objstore.TransactionLimiter = fencedStore{}
	_ objstore.ResumeWatcher      = (*Store)(nil)
	_ objstore.ResumeWatcher      = fencedStore{}
	_ objstore.Unwrapper          = fencedStore{}
)

func (f fencedStore) Unwrap() objstore.Store { return f.Store }

type storedObject struct {
	UpdatedAt time.Time         `json:"updatedAt"`
	Labels    map[string]string `json:"labels,omitempty"`
	Data      []byte            `json:"data,omitempty"`
}

type storedObjectMeta struct {
	UpdatedAt time.Time         `json:"updatedAt"`
	Labels    map[string]string `json:"labels,omitempty"`
}

type storedLease struct {
	Name      string    `json:"name"`
	Holder    string    `json:"holder"`
	Metadata  string    `json:"metadata,omitempty"`
	Token     int64     `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Open connects a new etcd client and returns a Store. Call Close when done.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if len(cfg.Endpoints) == 0 {
		return nil, errors.New("objstore/etcd: missing endpoints")
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 5 * time.Second
	}
	tlsConfig, err := resolveTLSConfig(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.MaxTxnOps > 0 && cfg.MaxTxnOps < 2 {
		return nil, errors.New("objstore/etcd: MaxTxnOps must be at least 2")
	}
	client, err := clientv3.New(clientv3.Config{
		Endpoints:            cfg.Endpoints,
		DialTimeout:          cfg.DialTimeout,
		DialKeepAliveTime:    cfg.DialKeepAliveTime,
		DialKeepAliveTimeout: cfg.DialKeepAliveTimeout,
		AutoSyncInterval:     cfg.AutoSyncInterval,
		TLS:                  tlsConfig,
		Username:             cfg.Username,
		Password:             cfg.Password,
	})
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		_ = client.Close()
		return nil, ctx.Err()
	default:
	}
	st := New(client, cfg.Prefix)
	if cfg.MaxTxnOps > 0 {
		st.maxTxnOps = cfg.MaxTxnOps
	}
	if cfg.WatchBuffer > 0 {
		st.watchBuffer = cfg.WatchBuffer
	}
	return st, nil
}

func resolveTLSConfig(cfg Config) (*tls.Config, error) {
	hasFiles := cfg.CAFile != "" || cfg.CertFile != "" || cfg.KeyFile != ""
	if cfg.TLSConfig != nil {
		if hasFiles {
			return nil, errors.New("objstore/etcd: TLSConfig is mutually exclusive with CAFile/CertFile/KeyFile")
		}
		cloned := cfg.TLSConfig.Clone()
		if cloned.MinVersion < tls.VersionTLS12 {
			cloned.MinVersion = tls.VersionTLS12
		}
		return cloned, nil
	}
	return loadTLSConfig(cfg.CAFile, cfg.CertFile, cfg.KeyFile)
}

func readProtectedTLSFile(path string, policy fsx.PermissionPolicy) ([]byte, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return fsx.ReadProtectedFile(filepath.Clean(abs), fsx.ReadPolicy{
		MaxBytes:        maxTLSFileBytes,
		Permissions:     policy,
		RequireNonEmpty: true,
	})
}

func loadTLSConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	if caFile == "" && certFile == "" && keyFile == "" {
		return nil, nil
	}
	if caFile == "" {
		return nil, errors.New("objstore/etcd: CA file is required when client TLS is configured")
	}
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("objstore/etcd: client certificate and key must be set together")
	}
	caPEM, err := readProtectedTLSFile(caFile, fsx.OperatorManaged)
	if err != nil {
		return nil, fmt.Errorf("objstore/etcd: read CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("objstore/etcd: CA file contains no certificates")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if certFile != "" {
		certPEM, err := readProtectedTLSFile(certFile, fsx.OperatorManaged)
		if err != nil {
			return nil, fmt.Errorf("objstore/etcd: read client certificate: %w", err)
		}
		keyPEM, err := readProtectedTLSFile(keyFile, fsx.GroupReadable)
		if err != nil {
			return nil, fmt.Errorf("objstore/etcd: read client key: %w", err)
		}
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		clear(keyPEM)
		if err != nil {
			return nil, fmt.Errorf("objstore/etcd: load client key pair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// New transfers ownership of the client to the store (the historical Close
// behavior). Use NewBorrowed to share one client across stores.
func New(client *clientv3.Client, prefix string) *Store {
	return newStore(client, prefix, false)
}

// NewBorrowed wraps a caller-owned client. Close cancels this wrapper's operations
// and watches without closing the shared client. The caller must close the client.
func NewBorrowed(client *clientv3.Client, prefix string) *Store {
	return newStore(client, prefix, true)
}

func newStore(client *clientv3.Client, prefix string, borrowed bool) *Store {
	trimmed := strings.TrimRight(prefix, "/")
	if trimmed == "" {
		trimmed = defaultPrefix
	}
	parent := context.Background()
	if client != nil && client.Ctx() != nil {
		parent = client.Ctx()
	}
	life, stop := context.WithCancel(parent)
	return &Store{lifecycle: &storeLifetime{ctx: life, stop: stop, borrowed: borrowed},
		client:      client,
		prefix:      trimmed,
		maxTxnOps:   txnOpLimit,
		watchBuffer: defaultWatchBuffer,
	}
}

// MaxTransactionChanges returns the maximum Change entries in one atomic etcd
// transaction, reserving one compare slot for a lease fence.
func (s *Store) MaxTransactionChanges() int {
	if s.maxTxnOps < 2 {
		return txnOpLimit - 1
	}
	return s.maxTxnOps - 1
}

func (s *Store) deleteBatchSize() int {
	if s.maxTxnOps < 1 {
		return txnOpLimit
	}
	return s.maxTxnOps
}

func (s fencedStore) MaxTransactionChanges() int {
	return s.Store.MaxTransactionChanges()
}

// Client returns the underlying etcd client.
func (s *Store) Client() *clientv3.Client { return s.client }

// Prefix returns the root key prefix for this store's objects and leases.
func (s *Store) Prefix() string { return s.prefix }

// Close cancels the store's operations. It closes the underlying client when
// created with Open or New, but not with NewBorrowed.
func (s *Store) Close() error {
	life := s.lifecycle
	if life == nil {
		return nil // zero-value Store has no client
	}
	life.closeOnce.Do(func() {
		life.stop()
		if !life.borrowed && s.client != nil {
			life.closeErr = s.client.Close()
		}
	})
	return life.closeErr
}

// requestContext wires the lifetime of a borrowed store into each outbound
// operation. An owned client's own Close already cancels its RPCs.
func (s *Store) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.lifecycle == nil || !s.lifecycle.borrowed {
		return ctx, func() {}
	}
	return s.lifetimeContext(ctx)
}

func (s *Store) lifetimeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	merged, cancel := context.WithCancel(ctx)
	if s.lifecycle == nil {
		return merged, cancel
	}
	stop := context.AfterFunc(s.lifecycle.ctx, cancel)
	if s.lifecycle.ctx.Err() != nil {
		cancel()
	}
	return merged, func() { stop(); cancel() }
}

// Fenced returns an etcd-native fenced Store view validating lease ownership
// and object CAS inside the same etcd transaction.
func (s *Store) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedStore{Store: s, source: source}
}

func (s fencedStore) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedStore{Store: s.Store, source: source}
}

// observedLease separates the public fencing term from the underlying etcd
// TTL handle. The KV's Lease attachment is authoritative for keepalive/revoke.
type observedLease struct {
	objstore.Lease
	revision int64
	nativeID clientv3.LeaseID
}

func (s *Store) readLease(ctx context.Context, key string) (observedLease, error) {
	resp, err := s.client.Get(ctx, key)
	if err != nil {
		return observedLease{}, err
	}
	if len(resp.Kvs) == 0 {
		return observedLease{}, objstore.ErrNotFound
	}
	kv := resp.Kvs[0]
	lease, err := decodeLeaseValue(kv.Value)
	if err != nil {
		return observedLease{}, err
	}
	return observedLease{Lease: lease, revision: kv.ModRevision, nativeID: clientv3.LeaseID(kv.Lease)}, nil
}

func (s fencedStore) fenceToken(ctx context.Context) (objstore.FenceToken, error) {
	ctx, done := s.lifetimeContext(ctx)
	defer done()
	if err := ctx.Err(); err != nil {
		return objstore.FenceToken{}, err
	}
	if s.source == nil {
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	token := s.source(ctx)
	if err := ctx.Err(); err != nil {
		return objstore.FenceToken{}, err
	}
	if token.Name == "" || token.Holder == "" || token.Token <= 0 {
		if token.Name != "" {
			if lease, err := s.GetLease(ctx, token.Name); err == nil {
				return objstore.FenceToken{}, &objstore.FenceError{Metadata: lease.Metadata}
			}
		}
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	return token, nil
}

func (s *Store) conflictError(ctx context.Context, token objstore.FenceToken) error {
	lease, err := s.GetLease(ctx, token.Name)
	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			return &objstore.FenceError{}
		}
		return err
	}
	if lease.Holder != token.Holder || lease.Token != token.Token {
		return &objstore.FenceError{Metadata: lease.Metadata}
	}
	return objstore.ErrConflict
}

func decodeLeaseValue(value []byte) (objstore.Lease, error) {
	var stored storedLease
	if err := json.Unmarshal(value, &stored); err != nil {
		return objstore.Lease{}, err
	}
	return objstore.Lease(stored), nil
}

func (s *Store) decodeObjectKV(kv *mvccpb.KeyValue) (objstore.Object, error) {
	key, err := s.parseObjectKey(string(kv.Key))
	if err != nil {
		return objstore.Object{}, err
	}
	stored, err := decodeStoredObject(kv.Value)
	if err != nil {
		return objstore.Object{}, err
	}
	var labels map[string]string
	if len(stored.Labels) > 0 {
		labels = maps.Clone(stored.Labels)
	}
	return objstore.Object{
		Key:       key,
		Revision:  kv.ModRevision,
		UpdatedAt: stored.UpdatedAt,
		Data:      append([]byte(nil), stored.Data...),
		Labels:    labels,
		Lease:     objstore.LeaseID(kv.Lease),
	}, nil
}

func (s *Store) decodeObjectMetaKV(kv *mvccpb.KeyValue) (objstore.ObjectMeta, error) {
	key, err := s.parseObjectKey(string(kv.Key))
	if err != nil {
		return objstore.ObjectMeta{}, err
	}
	stored, err := decodeStoredObjectMeta(kv.Value)
	if err != nil {
		return objstore.ObjectMeta{}, err
	}
	var labels map[string]string
	if len(stored.Labels) > 0 {
		labels = maps.Clone(stored.Labels)
	}
	return objstore.ObjectMeta{
		Key:       key,
		Revision:  kv.ModRevision,
		UpdatedAt: stored.UpdatedAt,
		Labels:    labels,
		Lease:     objstore.LeaseID(kv.Lease),
	}, nil
}

func (s *Store) mapWatchEvent(ev *clientv3.Event) (objstore.Event, error) {
	key, err := s.parseObjectKey(string(ev.Kv.Key))
	if err != nil {
		return objstore.Event{}, err
	}
	switch ev.Type {
	case mvccpb.PUT:
		obj, err := s.decodeObjectKV(ev.Kv)
		if err != nil {
			return objstore.Event{}, err
		}
		return objstore.Event{Type: objstore.EventPut, Object: obj}, nil
	case mvccpb.DELETE:
		return objstore.Event{
			Type: objstore.EventDelete,
			Object: objstore.Object{
				Key:       key,
				Revision:  ev.Kv.ModRevision,
				UpdatedAt: time.Now().UTC(),
			},
		}, nil
	default:
		return objstore.Event{}, fmt.Errorf("objstore/etcd: unknown watch event type %v", ev.Type)
	}
}

// Physical key layout uses {prefix}/objects/{kind}/{scope}/{name} without
// path.Join so cross-scope kind queries and watches stay tightly prefix-scoped
// and "." / ".." segments never collapse or collide.
func (s *Store) objectsRoot() string {
	return s.prefix + "/objects/"
}

func (s *Store) objectKey(key objstore.Key) string {
	return s.objectsRoot() + escape(key.Kind) + "/" + escape(key.Scope) + "/" + escape(key.Name)
}

func (s *Store) objectListPrefix(r objstore.Range) string {
	switch {
	case r.Kind != "" && r.Scope != "" && r.NamePrefix != "":
		return s.objectsRoot() + escape(r.Kind) + "/" + escape(r.Scope) + "/" + escape(r.NamePrefix)
	case r.Kind != "" && r.Scope != "":
		return s.objectsRoot() + escape(r.Kind) + "/" + escape(r.Scope) + "/"
	case r.Kind != "":
		return s.objectsRoot() + escape(r.Kind) + "/"
	default:
		return s.objectsRoot()
	}
}

func (s *Store) leaseKey(name string) string {
	return s.prefix + "/leases/" + escape(name)
}

func (s *Store) leaseFenceKey(name string) string {
	return s.prefix + "/lease-fences/" + escape(name)
}

func leaseFenceValue(holder string, token int64) string {
	return strconv.FormatInt(token, 10) + "\x00" + holder
}

func (s *Store) fenceCompare(token objstore.FenceToken) clientv3.Cmp {
	return clientv3.Compare(
		clientv3.Value(s.leaseFenceKey(token.Name)),
		"=",
		leaseFenceValue(token.Holder, token.Token),
	)
}

func (s *Store) parseObjectKey(raw string) (objstore.Key, error) {
	root := s.objectsRoot()
	if !strings.HasPrefix(raw, root) {
		return objstore.Key{}, fmt.Errorf("objstore/etcd: invalid object key %q", raw)
	}
	parts := strings.Split(raw[len(root):], "/")
	if len(parts) != 3 {
		return objstore.Key{}, fmt.Errorf("objstore/etcd: invalid object key %q", raw)
	}
	kind, err := unescape(parts[0])
	if err != nil {
		return objstore.Key{}, fmt.Errorf("objstore/etcd: invalid kind in %q: %w", raw, err)
	}
	scope, err := unescape(parts[1])
	if err != nil {
		return objstore.Key{}, fmt.Errorf("objstore/etcd: invalid scope in %q: %w", raw, err)
	}
	name, err := unescape(parts[2])
	if err != nil {
		return objstore.Key{}, fmt.Errorf("objstore/etcd: invalid name in %q: %w", raw, err)
	}
	return objstore.Key{Scope: scope, Kind: kind, Name: name}, nil
}

func ttlSeconds(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 1
	}
	return int64(math.Ceil(ttl.Seconds()))
}

func escape(value string) string { return url.PathEscape(value) }

func unescape(value string) (string, error) { return url.PathUnescape(value) }
