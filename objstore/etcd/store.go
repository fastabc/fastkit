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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/fastabc/fastkit/objstore"
	mvccpb "go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const (
	defaultPrefix = "/fastkit/objstore"
	// txnOpLimit matches etcd's default --max-txn-ops (128).
	txnOpLimit = 128
)

// Config controls etcd Store construction.
type Config struct {
	Endpoints   []string
	Prefix      string
	DialTimeout time.Duration
	CAFile      string
	CertFile    string
	KeyFile     string
	Username    string
	Password    string
	MaxTxnOps   int // zero selects etcd's default of 128
}

// Store persists versioned objects and leases in etcd v3.
type Store struct {
	client    *clientv3.Client
	prefix    string
	maxTxnOps int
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
)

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
	tlsConfig, err := loadTLSConfig(cfg.CAFile, cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		DialTimeout: cfg.DialTimeout,
		TLS:         tlsConfig,
		Username:    cfg.Username,
		Password:    cfg.Password,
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
		if cfg.MaxTxnOps < 2 {
			_ = client.Close()
			return nil, errors.New("objstore/etcd: MaxTxnOps must be at least 2")
		}
		st.maxTxnOps = cfg.MaxTxnOps
	}
	return st, nil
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
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("objstore/etcd: read CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("objstore/etcd: CA file contains no certificates")
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if certFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("objstore/etcd: load client key pair: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// New wraps an existing etcd client. The caller retains client ownership.
func New(client *clientv3.Client, prefix string) *Store {
	trimmed := strings.TrimRight(prefix, "/")
	if trimmed == "" {
		trimmed = defaultPrefix
	}
	return &Store{client: client, prefix: trimmed, maxTxnOps: txnOpLimit}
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

// Close closes the underlying etcd client.
func (s *Store) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

// Fenced returns an etcd-native fenced Store view validating lease ownership
// and object CAS inside the same etcd transaction.
func (s *Store) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedStore{Store: s, source: source}
}

func (s fencedStore) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedStore{Store: s.Store, source: source}
}

func (s *Store) getLeaseWithRevision(ctx context.Context, key string) (objstore.Lease, int64, error) {
	resp, err := s.client.Get(ctx, key)
	if err != nil {
		return objstore.Lease{}, 0, err
	}
	if len(resp.Kvs) == 0 {
		return objstore.Lease{}, 0, objstore.ErrNotFound
	}
	lease, err := decodeLeaseValue(resp.Kvs[0].Value)
	if err != nil {
		return objstore.Lease{}, 0, err
	}
	return lease, resp.Kvs[0].ModRevision, nil
}

func (s fencedStore) fenceToken(ctx context.Context) (objstore.FenceToken, error) {
	if s.source == nil {
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	token := s.source(ctx)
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
	if err == nil && (lease.Holder != token.Holder || lease.Token != token.Token) {
		return &objstore.FenceError{Metadata: lease.Metadata}
	}
	if errors.Is(err, objstore.ErrNotFound) {
		return &objstore.FenceError{}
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
	var stored storedObject
	if err := json.Unmarshal(kv.Value, &stored); err != nil {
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
	var stored storedObjectMeta
	if err := json.Unmarshal(kv.Value, &stored); err != nil {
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
