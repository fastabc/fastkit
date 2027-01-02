package cryptox

import (
	"context"
	"sync"
	"time"
)

const (
	defaultKeyCacheTTL  = 5 * time.Second
	maxCachedKeyEntries = 64
)

type cachedKeyEntry struct {
	key       [32]byte
	expiresAt time.Time
}

// CachedKeyRing caches Active and Lookup results from an underlying KeyRing
// for a bounded TTL to avoid repeated disk I/O and HKDF derivations on hot paths.
// Call Close when finished to zeroize cached key material.
type CachedKeyRing struct {
	inner KeyRing
	ttl   time.Duration
	now   func() time.Time

	mu           sync.RWMutex
	closed       bool
	epoch        uint64 // invalidation barrier for in-flight fills
	activeID     string
	activeExpiry time.Time
	keys         map[string]cachedKeyEntry
}

var (
	_ KeyRing          = (*CachedKeyRing)(nil)
	_ KeyRingUnwrapper = (*CachedKeyRing)(nil)
)

// NewCachedKeyRing wraps inner with a bounded TTL cache (default 5s when ttl <= 0).
func NewCachedKeyRing(inner KeyRing, ttl time.Duration) (*CachedKeyRing, error) {
	if inner == nil {
		return nil, ErrInvalidKeyConfig
	}
	if ttl <= 0 {
		ttl = defaultKeyCacheTTL
	}
	return &CachedKeyRing{
		inner: inner,
		ttl:   ttl,
		now:   time.Now,
		keys:  make(map[string]cachedKeyEntry),
	}, nil
}

// Unwrap returns the underlying KeyRing.
func (c *CachedKeyRing) Unwrap() KeyRing {
	if c == nil {
		return nil
	}
	return c.inner
}

// Invalidate clears cached entries; reads already in flight may complete but
// cannot refill the invalidated cache. Subsequent calls reload from inner.
func (c *CachedKeyRing) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.clearCacheLocked()
}

// Close zeroizes cached key bytes and rejects future lookups. It does not close
// the wrapped KeyRing. Idempotent.
func (c *CachedKeyRing) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.clearCacheLocked()
	return nil
}

func (c *CachedKeyRing) clearCacheLocked() {
	for id, ent := range c.keys {
		clear(ent.key[:])
		c.keys[id] = cachedKeyEntry{}
		delete(c.keys, id)
	}
	c.activeID = ""
	c.activeExpiry = time.Time{}
}

// Active returns the cached active keyID and key, refreshing from inner on TTL expiry.
func (c *CachedKeyRing) Active(ctx context.Context) (string, [32]byte, error) {
	if err := ctx.Err(); err != nil {
		return "", [32]byte{}, err
	}
	if c == nil {
		return "", [32]byte{}, ErrKeyRingClosed
	}
	now := c.now()
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return "", [32]byte{}, ErrKeyRingClosed
	}
	if c.activeID != "" && now.Before(c.activeExpiry) {
		if ent, ok := c.keys[c.activeID]; ok && now.Before(ent.expiresAt) {
			id, k := c.activeID, ent.key
			c.mu.RUnlock()
			return id, k, nil
		}
	}
	epoch := c.epoch
	c.mu.RUnlock()

	id, key, err := c.inner.Active(ctx)
	if err != nil {
		return "", [32]byte{}, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		clear(key[:])
		return "", [32]byte{}, ErrKeyRingClosed
	}
	if epoch != c.epoch {
		c.mu.Unlock()
		return id, key, nil // result is for this caller only
	}
	exp := c.now().Add(c.ttl)
	if len(c.keys) >= maxCachedKeyEntries {
		c.clearCacheLocked()
	}
	c.activeID = id
	c.activeExpiry = exp
	c.keys[id] = cachedKeyEntry{key: key, expiresAt: exp}
	c.mu.Unlock()
	return id, key, nil
}

// Lookup returns the cached key for keyID, refreshing from inner on cache miss or TTL expiry.
func (c *CachedKeyRing) Lookup(ctx context.Context, keyID string) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	if !ValidKeyID(keyID) {
		return [32]byte{}, ErrInvalidKeyID
	}
	if c == nil {
		return [32]byte{}, ErrKeyRingClosed
	}
	now := c.now()
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return [32]byte{}, ErrKeyRingClosed
	}
	if ent, ok := c.keys[keyID]; ok && now.Before(ent.expiresAt) {
		k := ent.key
		c.mu.RUnlock()
		return k, nil
	}
	epoch := c.epoch
	c.mu.RUnlock()

	key, err := c.inner.Lookup(ctx, keyID)
	if err != nil {
		return [32]byte{}, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		clear(key[:])
		return [32]byte{}, ErrKeyRingClosed
	}
	if epoch != c.epoch {
		c.mu.Unlock()
		return key, nil // do not refill a generation invalidated during I/O
	}
	if len(c.keys) >= maxCachedKeyEntries {
		c.clearCacheLocked()
	}
	c.keys[keyID] = cachedKeyEntry{key: key, expiresAt: c.now().Add(c.ttl)}
	c.mu.Unlock()
	return key, nil
}
