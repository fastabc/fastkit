package objstore_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/memory"
)

// nonResumeWrapper implements Unwrapper without ResumeWatcher to verify
// SupportsResumeWatch and WatchFrom fail closed instead of returning false positives.
type nonResumeWrapper struct {
	objstore.Store
}

func (w nonResumeWrapper) Unwrap() objstore.Store { return w.Store }

type limitedWrapper struct {
	objstore.Store
	maxOps int
}

func (w limitedWrapper) Unwrap() objstore.Store     { return w.Store }
func (w limitedWrapper) MaxTransactionChanges() int { return w.maxOps }

// A host adapter can expose several optional capabilities while retaining
// uncomparable configuration such as an ordered list of labels.
type hostAdapter struct {
	objstore.Store
	objstore.LeaseStore
	objstore.ResumeWatcher
	labels []string
}

func (w hostAdapter) Unwrap() objstore.Store { return w.Store }

func TestHostAdapterCapabilitiesRespectInnerLayers(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	ro := objstore.NewReadOnly(mem)
	inner := hostAdapter{Store: ro, LeaseStore: mem, ResumeWatcher: mem, labels: []string{"inner"}}
	outer := hostAdapter{Store: inner, LeaseStore: mem, ResumeWatcher: mem, labels: []string{"outer"}}
	if !objstore.IsReadOnly(outer) || !objstore.SupportsResumeWatch(outer) || objstore.MaxTransactionChanges(outer) != 0 {
		t.Fatal("unexpected capabilities through host wrappers")
	}
	ls, ok := objstore.LeaseStoreOf(outer)
	if !ok {
		t.Fatal("missing read-only lease interface")
	}
	if _, _, err := ls.AcquireLease(ctx, objstore.LeaseRequest{Name: "job", Holder: "h", TTL: time.Minute}); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("AcquireLease = %v, want ErrReadOnly", err)
	}
}

func TestWrapperChainInvariants(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()

	// Wrapper lacking ResumeWatcher must NOT report SupportsResumeWatch == true.
	wrapped := nonResumeWrapper{Store: mem}
	if objstore.SupportsResumeWatch(wrapped) {
		t.Fatalf("SupportsResumeWatch(nonResumeWrapper) = true, want false")
	}
	if _, err := objstore.WatchFrom(ctx, wrapped, 0); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("WatchFrom(nonResumeWrapper) = %v, want ErrUnsupported", err)
	}

	// MaxTransactionChanges traverses Unwrapper and selects tightest positive limit.
	limOuter := limitedWrapper{Store: limitedWrapper{Store: mem, maxOps: 128}, maxOps: 32}
	if got := objstore.MaxTransactionChanges(limOuter); got != 32 {
		t.Fatalf("MaxTransactionChanges(nested) = %d, want 32", got)
	}
	if got := objstore.MaxTransactionChanges(objstore.NewReadOnly(limitedWrapper{Store: mem, maxOps: 16})); got != 16 {
		t.Fatalf("MaxTransactionChanges(NewReadOnly(limited)) = %d, want 16", got)
	}

	// Encrypted + ReadOnly in BOTH wrapping orders preserve IsReadOnly and read-only LeaseStore.
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 7)
	}
	kr, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": k})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kr.Close() }()
	pol := encrypted.Policy{Scope: "cluster-ro", ProtectAll: true, Keys: kr}

	encFirst, err := encrypted.Wrap(mem, pol)
	if err != nil {
		t.Fatal(err)
	}
	roOverEnc := objstore.NewReadOnly(encFirst)

	encOverRO, err := encrypted.Wrap(objstore.NewReadOnly(mem), pol)
	if err != nil {
		t.Fatal(err)
	}

	for name, st := range map[string]objstore.Store{
		"ReadOnly(Encrypted)": roOverEnc,
		"Encrypted(ReadOnly)": encOverRO,
	} {
		t.Run(name, func(t *testing.T) {
			if !objstore.IsReadOnly(st) {
				t.Fatalf("IsReadOnly(%s) = false", name)
			}
			ls, ok := objstore.LeaseStoreOf(st)
			if !ok {
				t.Fatalf("LeaseStoreOf(%s) = false", name)
			}
			if _, _, err := ls.AcquireLease(ctx, objstore.LeaseRequest{Name: "x", Holder: "h", TTL: time.Second}); !errors.Is(err, objstore.ErrReadOnly) {
				t.Fatalf("LeaseStore.AcquireLease(%s) = %v, want ErrReadOnly", name, err)
			}
			if _, err := st.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "n"}, Data: []byte("d")}); !errors.Is(err, objstore.ErrReadOnly) {
				t.Fatalf("Create(%s) = %v, want ErrReadOnly", name, err)
			}
		})
	}
}

// scriptedFollowStore simulates a non-resumable store whose first watch stream
// closes (forcing reconnect), plus a lagging replica View that must be rejected.
type scriptedFollowStore struct {
	objstore.Store
	mu          sync.Mutex
	viewCount   int
	watchCount  int
	lagOnce     bool
	dropFirstCh bool
	ch1         chan objstore.RevisionBatch
}

func (s *scriptedFollowStore) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	s.mu.Lock()
	s.watchCount++
	n := s.watchCount
	drop := s.dropFirstCh && n == 1
	s.mu.Unlock()
	if drop {
		ch := make(chan objstore.RevisionBatch, 4)
		s.mu.Lock()
		s.ch1 = ch
		s.mu.Unlock()
		return ch, nil
	}
	return s.Store.Watch(ctx, ranges...)
}

func (s *scriptedFollowStore) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	v, err := s.Store.View(ctx, ranges)
	if err != nil {
		return v, err
	}
	s.mu.Lock()
	s.viewCount++
	if s.lagOnce && s.viewCount == 2 {
		s.lagOnce = false
		v.Revision-- // simulate lagging replica below high-water mark
	}
	s.mu.Unlock()
	return v, nil
}

func TestFollowReconnectsAndRejectsLaggingViews(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mem := memory.New()
	key := objstore.Key{Scope: "default", Kind: "route", Name: "r1"}
	o1, err := mem.Create(ctx, objstore.Object{Key: key, Data: []byte("v1")})
	if err != nil {
		t.Fatal(err)
	}
	// Create a second commit so View.Revision >= 2 and lagging view is still >= 1.
	o1.Data = []byte("v2")
	o2, err := mem.Put(ctx, o1)
	if err != nil {
		t.Fatal(err)
	}

	scripted := &scriptedFollowStore{Store: mem, lagOnce: true, dropFirstCh: true}
	var resets atomic.Int32
	var disconnects atomic.Int32
	gotV3 := make(chan struct{}, 1)
	firstReset := make(chan struct{}, 1)
	secondReset := make(chan struct{}, 1)

	done := make(chan error, 1)
	go func() {
		done <- objstore.Follow(ctx, scripted, objstore.FollowOptions{
			Ranges:      []objstore.Range{{Kind: "route"}},
			BackoffBase: 5 * time.Millisecond,
			BackoffMax:  20 * time.Millisecond,
			OnReset: func(_ context.Context, v objstore.View) error {
				if v.Revision < o2.Revision {
					t.Errorf("OnReset received regressed revision %d < %d", v.Revision, o2.Revision)
				}
				switch resets.Add(1) {
				case 1:
					select {
					case firstReset <- struct{}{}:
					default:
					}
				case 2:
					select {
					case secondReset <- struct{}{}:
					default:
					}
				}
				return nil
			},
			OnBatch: func(_ context.Context, b objstore.RevisionBatch) error {
				for _, ev := range b.Events {
					if ev.Object.Key == key && string(ev.Object.Data) == "v3" {
						select {
						case gotV3 <- struct{}{}:
						default:
						}
					}
				}
				return nil
			},
			OnDisconnect: func(error) {
				disconnects.Add(1)
			},
		})
	}()

	select {
	case <-firstReset:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first OnReset")
	}

	// Send an older-than-baseline duplicate batch (must be ignored harmlessly),
	// then close stream 1 to force disconnect -> lagging View rejection -> clean reconnect.
	scripted.mu.Lock()
	ch1 := scripted.ch1
	scripted.mu.Unlock()
	ch1 <- objstore.RevisionBatch{Revision: o2.Revision, Events: []objstore.Event{{Type: objstore.EventPut, Object: o2}}}
	close(ch1)

	select {
	case <-secondReset:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect OnReset after lagging view")
	}
	if disconnects.Load() < 2 {
		t.Fatalf("expected >=2 disconnect signals (stream close + lagging view), got %d", disconnects.Load())
	}

	o2.Data = []byte("v3")
	if _, err := mem.Put(ctx, o2); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gotV3:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for v3 after reconnect")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Follow exit = %v, want context.Canceled", err)
	}
}
