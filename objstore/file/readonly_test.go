package file_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/file"
)

func TestHasStateAndOpenReadOnlyBoundaries(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	has, err := file.HasState(missing)
	if err != nil || has {
		t.Fatalf("HasState(absent) = (%v, %v), want (false, nil)", has, err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("HasState created absent dir: %v", err)
	}
	if _, err := file.OpenReadOnly(missing, file.ReadOnlyOptions{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenReadOnly(absent) = %v, want ErrNotExist", err)
	}

	// Empty private directory has no state yet and remains untouched.
	emptyDir := filepath.Join(t.TempDir(), "empty")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	has, err = file.HasStateWithOptions(emptyDir, file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	if err != nil || has {
		t.Fatalf("HasState(empty) = (%v, %v), want (false, nil)", has, err)
	}
	roEmpty, err := file.OpenReadOnly(emptyDir, file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	if err != nil {
		t.Fatalf("OpenReadOnly(empty): %v", err)
	}
	defer func() { _ = roEmpty.Close() }()
	if !objstore.IsReadOnly(roEmpty) {
		t.Fatal("IsReadOnly(OpenReadOnly) = false")
	}
	entries, err := os.ReadDir(emptyDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("OpenReadOnly created files in empty dir: %v %v", entries, err)
	}

	if runtime.GOOS != "windows" {
		looseDir := filepath.Join(t.TempDir(), "loose")
		if err := os.MkdirAll(looseDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := file.HasState(looseDir); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("HasState(0755) = %v, want ErrPermission", err)
		}
	}
}

func TestOpenReadOnlyConcurrentWithLiveWriterAndCompaction(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "live")
	writer, err := file.Open(dir, file.Options{CompactOps: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()

	kA := objstore.Key{Scope: "s", Kind: "pair", Name: "a"}
	kB := objstore.Key{Scope: "s", Kind: "pair", Name: "b"}
	if _, err := writer.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: kA, Data: []byte("gen-0")}},
		{Object: objstore.Object{Key: kB, Data: []byte("gen-0")}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, acquired, err := writer.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "maint", Holder: "daemon-1", TTL: 30 * time.Second,
	}); err != nil || !acquired {
		t.Fatalf("AcquireLease = (%v, %v)", acquired, err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 40; i++ {
			select {
			case <-stop:
				return
			default:
			}
			val := fmt.Appendf(nil, "gen-%d", i)
			if _, err := writer.Apply(ctx, []objstore.Change{
				{Unconditional: true, Object: objstore.Object{Key: kA, Data: val}},
				{Unconditional: true, Object: objstore.Object{Key: kB, Data: val}},
			}); err != nil {
				t.Errorf("writer Apply %d: %v", i, err)
				return
			}
			if i%5 == 0 {
				if err := writer.Compact(); err != nil {
					t.Errorf("writer Compact %d: %v", i, err)
					return
				}
			}
		}
	}()

	// Concurrently inspect while writer holds exclusive lock, writes, and compacts.
	for i := range 25 {
		has, err := file.HasStateWithOptions(dir, file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
		if err != nil || !has {
			t.Fatalf("iter %d HasState = (%v, %v)", i, has, err)
		}
		ro, err := file.OpenReadOnly(dir, file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
		if err != nil {
			t.Fatalf("iter %d OpenReadOnly: %v", i, err)
		}
		oA, errA := ro.Get(ctx, kA)
		oB, errB := ro.Get(ctx, kB)
		if errA != nil || errB != nil {
			_ = ro.Close()
			t.Fatalf("iter %d Get pair = (%v, %v)", i, errA, errB)
		}
		// Atomic multi-key invariant: both keys must belong to the same generation.
		if string(oA.Data) != string(oB.Data) {
			_ = ro.Close()
			t.Fatalf("iter %d torn snapshot: a=%q b=%q", i, oA.Data, oB.Data)
		}
		// Pure CheckOnly succeeds; mutations and lease writes fail with ErrReadOnly.
		if _, err := ro.Apply(ctx, []objstore.Change{
			{Object: objstore.Object{Key: kA, Revision: oA.Revision}, CheckOnly: true},
		}); err != nil {
			_ = ro.Close()
			t.Fatalf("iter %d CheckOnly Apply: %v", i, err)
		}
		if _, err := ro.Put(ctx, oA); !errors.Is(err, objstore.ErrReadOnly) {
			_ = ro.Close()
			t.Fatalf("iter %d ro.Put = %v, want ErrReadOnly", i, err)
		}
		ls, ok := objstore.LeaseStoreOf(ro)
		if !ok {
			_ = ro.Close()
			t.Fatalf("iter %d LeaseStoreOf(ro) = false", i)
		}
		lease, err := ls.GetLease(ctx, "maint")
		if err != nil || lease.Holder != "daemon-1" {
			_ = ro.Close()
			t.Fatalf("iter %d GetLease = (%+v, %v)", i, lease, err)
		}
		if _, _, err := ls.AcquireLease(ctx, objstore.LeaseRequest{Name: "maint", Holder: "other", TTL: time.Second}); !errors.Is(err, objstore.ErrReadOnly) {
			_ = ro.Close()
			t.Fatalf("iter %d ro AcquireLease = %v, want ErrReadOnly", i, err)
		}
		if err := ro.Close(); err != nil {
			t.Fatalf("iter %d Close: %v", i, err)
		}
	}

	close(stop)
	wg.Wait()
}

func TestOpenReadOnlyWithEncryptedWrapper(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "enc-live")
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 11)
	}
	kr, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": k})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kr.Close() }()

	rawWriter, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawWriter.Close() }()

	pol := encrypted.Policy{Scope: "cluster-1", ProtectAll: true, Keys: kr}
	encWriter, err := encrypted.Wrap(rawWriter, pol)
	if err != nil {
		t.Fatal(err)
	}
	key := objstore.Key{Scope: "default", Kind: "secret", Name: "item"}
	if _, err := encWriter.Create(ctx, objstore.Object{Key: key, Data: []byte("top-secret")}); err != nil {
		t.Fatal(err)
	}

	// Open read-only while rawWriter still holds the exclusive directory lock.
	rawRO, err := file.OpenReadOnly(dir, file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	if err != nil {
		t.Fatalf("OpenReadOnly(encrypted): %v", err)
	}
	defer func() { _ = rawRO.Close() }()

	encRO, err := encrypted.Wrap(rawRO, pol)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = encRO.Close() }()
	defer func() { _ = encWriter.Close() }()
	fenced := encRO.Fenced(nil)
	if _, ok := objstore.LeaseStoreOf(fenced); !ok || !objstore.IsReadOnly(fenced) || !objstore.SupportsResumeWatch(fenced) {
		t.Fatal("lost read-only capabilities")
	}
	if _, err := fenced.Put(ctx, objstore.Object{Key: key}); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("fenced put: %v", err)
	}
	if !objstore.IsReadOnly(encRO) {
		t.Fatal("IsReadOnly(encrypted(file.OpenReadOnly)) = false")
	}
	got, err := encRO.Get(ctx, key)
	if err != nil || string(got.Data) != "top-secret" {
		t.Fatalf("encRO.Get = (%q, %v)", got.Data, err)
	}
	if _, err := encRO.Put(ctx, got); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("encRO.Put = %v, want ErrReadOnly", err)
	}
}

func TestFrozenObjectLease(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "db")
	st, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	const ttl = 250 * time.Millisecond
	id, err := st.GrantLease(ctx, ttl)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := st.CreateWithLease(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "a"}, Labels: map[string]string{"a": "b"}, Data: []byte("data")}, id)
	if err != nil {
		t.Fatal(err)
	}
	fromWAL, err := file.OpenReadOnly(dir, file.ReadOnlyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fromWAL.Close() }()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	digest := func() map[string][32]byte {
		files := make(map[string][32]byte)
		if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				files[path] = [32]byte{}
				return nil
			}
			b, err := os.ReadFile(path)
			files[path] = sha256.Sum256(b)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	before := digest()
	ro, err := file.OpenReadOnly(dir, file.ReadOnlyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := ro.Watch(watchCtx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
		t.Fatal("snapshot emitted an expiry")
	case <-time.After(ttl + 50*time.Millisecond):
	}
	for _, r := range []*file.ReadOnlyStore{fromWAL, ro} {
		v, err := r.View(ctx, []objstore.Range{{}})
		if err != nil || v.Revision != obj.Revision || !reflect.DeepEqual(v.Objects[objstore.Range{}], []objstore.Object{obj}) {
			t.Fatalf("snapshot changed: rev %d, %v", v.Revision, err)
		}
		if rev, err := r.Apply(ctx, []objstore.Change{{Object: objstore.Object{Key: obj.Key, Revision: obj.Revision}, CheckOnly: true}}); rev != obj.Revision || err != nil {
			t.Fatal(rev, err)
		}
	}
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expiry on cancel")
		}
	case <-time.After(time.Second):
		t.Fatal("watch leaked")
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, digest()) {
		t.Fatal("read-only modified directory")
	}
}
