package spa

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/fastabc/fastkit/iox"
)

// AssetLimits bounds the trusted UI distribution at construction and each
// individual response afterwards. Zero fields select the documented defaults.
// MaxBytes is the aggregate on-disk bytes across Dist and SharedFS at the
// startup scan; MaxDecompressedBytes is their aggregate gzip expansion budget.
// Mutable FS replacements and dynamically selected modules are revalidated
// per asset with MaxFileBytes and MaxDecompressedBytes; recreate the static
// handler to recheck aggregate budgets and the index after a distribution
// change. Large legitimate distributions can opt into larger limits.
type AssetLimits struct {
	MaxFiles             int   // default 4096; traversed directories are independently bounded by this count
	MaxBytes             int64 // default 128 MiB
	MaxFileBytes         int64 // default 32 MiB raw
	MaxDecompressedBytes int64 // default 256 MiB
	MaxIndexBytes        int64 // default 2 MiB (raw or rewritten index)
	MaxIndexCacheBytes   int64 // default 8 MiB total cached index bodies and keys
}

var ErrAssetLimit = errors.New("spa: asset budget exceeded")
var ErrInvalidAsset = errors.New("spa: invalid asset")

func normalizeLimits(l AssetLimits) (AssetLimits, error) {
	if l.MaxFiles < 0 || l.MaxBytes < 0 || l.MaxFileBytes < 0 || l.MaxDecompressedBytes < 0 || l.MaxIndexBytes < 0 || l.MaxIndexCacheBytes < 0 {
		return l, ErrAssetLimit
	}
	if l.MaxFiles == 0 {
		l.MaxFiles = 4096
	}
	if l.MaxBytes == 0 {
		l.MaxBytes = 128 << 20
	}
	if l.MaxFileBytes == 0 {
		l.MaxFileBytes = 32 << 20
	}
	if l.MaxDecompressedBytes == 0 {
		l.MaxDecompressedBytes = 256 << 20
	}
	if l.MaxIndexBytes == 0 {
		l.MaxIndexBytes = 2 << 20
	}
	if l.MaxIndexCacheBytes == 0 {
		l.MaxIndexCacheBytes = 8 << 20
	}
	l.MaxFileBytes = min(l.MaxFileBytes, l.MaxBytes)
	return l, nil
}

type assetMeta struct {
	size     int64
	expanded int64 // -1 for raw asset
	digest   [sha256.Size]byte
}
type assetBudget struct {
	limits        AssetLimits
	files, dirs   int
	raw, expanded int64
}

// copyBounded reads through EOF (including a compressed stream's trailer)
// and refuses excess bytes without copying past the limit.
func copyBounded(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	r := &io.LimitedReader{R: src, N: limit}
	n, err := io.Copy(dst, r)
	if err != nil {
		return n, err
	}
	if r.N == 0 {
		var extra [1]byte
		_, err = io.ReadFull(src, extra[:])
		if err == nil {
			return n, ErrAssetLimit
		}
		if !errors.Is(err, io.EOF) {
			return n, err
		}
	}
	return n, nil
}
func measureGzip(src io.Reader, limit int64) (int64, error) {
	gr, err := gzip.NewReader(src)
	if err != nil {
		return 0, ErrInvalidAsset
	}
	defer func() { _ = gr.Close() }()
	n, err := copyBounded(io.Discard, gr, limit)
	if errors.Is(err, ErrAssetLimit) {
		return n, err
	}
	if err != nil {
		return n, ErrInvalidAsset
	}
	return n, nil
}

// scanFile streams hashing and gzip validation without retaining asset bytes.
func scanFile(fsys fs.FS, name string, rawLimit, expandedLimit int64, compressed bool) (assetMeta, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return assetMeta{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 {
		return assetMeta{}, ErrInvalidAsset
	}
	if info.Size() > rawLimit {
		return assetMeta{}, ErrAssetLimit
	}
	rawLimit = info.Size()
	raw := &io.LimitedReader{R: f, N: rawLimit}
	hasher := sha256.New()
	m := assetMeta{expanded: -1}
	if compressed {
		m.expanded, err = measureGzip(io.TeeReader(raw, hasher), expandedLimit)
	} else {
		_, err = io.Copy(hasher, raw)
	}
	if err != nil {
		return assetMeta{}, err
	}
	if raw.N == 0 {
		var extra [1]byte
		if _, e := io.ReadFull(f, extra[:]); e == nil {
			return assetMeta{}, ErrAssetLimit
		} else if !errors.Is(e, io.EOF) {
			return assetMeta{}, e
		}
	}
	m.size = rawLimit - raw.N
	if m.size != info.Size() {
		return assetMeta{}, ErrInvalidAsset
	}
	copy(m.digest[:], hasher.Sum(nil))
	return m, nil
}

// scanTree bounds metadata indexing as well as raw and expanded bytes. Read
// directories in batches rather than fs.WalkDir's whole-directory sorting.
func scanTree(fsys fs.FS, prefix string, precompressed bool, b *assetBudget, out map[string]assetMeta) error {
	dirs := []string{"."}
	for len(dirs) > 0 {
		dir := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		f, err := fsys.Open(dir)
		if err != nil {
			return err
		}
		reader, ok := f.(fs.ReadDirFile)
		if !ok {
			_ = f.Close()
			return fmt.Errorf("%w: asset directory must support bounded fs.ReadDirFile reads", ErrInvalidAsset)
		}
		for {
			entries, e := reader.ReadDir(64)
			for _, entry := range entries {
				name := entry.Name()
				if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
					_ = f.Close()
					return ErrInvalidAsset
				}
				full := path.Join(dir, name)
				if !fs.ValidPath(full) || entry.Type()&fs.ModeSymlink != 0 {
					_ = f.Close()
					return ErrInvalidAsset
				}
				if entry.IsDir() {
					if b.dirs >= b.limits.MaxFiles {
						_ = f.Close()
						return ErrAssetLimit
					}
					b.dirs++
					dirs = append(dirs, full)
					continue
				}
				if b.files >= b.limits.MaxFiles {
					_ = f.Close()
					return ErrAssetLimit
				}
				b.files++
				m, err := scanFile(fsys, full, min(b.limits.MaxFileBytes, b.limits.MaxBytes-b.raw), b.limits.MaxDecompressedBytes-b.expanded, precompressed && strings.HasSuffix(full, ".gz"))
				if err != nil {
					_ = f.Close()
					return fmt.Errorf("spa: inspect asset %q: %w", full, err)
				}
				b.raw += m.size
				if m.expanded >= 0 {
					b.expanded += m.expanded
				}
				out[prefix+full] = m
			}
			if errors.Is(e, io.EOF) {
				break
			}
			if e != nil {
				_ = f.Close()
				return e
			}
			if len(entries) == 0 {
				_ = f.Close()
				return ErrInvalidAsset
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func readAsset(fsys fs.FS, name string, limit int64) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fs.ErrNotExist
	}
	if !info.Mode().IsRegular() || info.Size() < 0 {
		return nil, ErrInvalidAsset
	}
	if info.Size() > limit {
		return nil, ErrAssetLimit
	}
	// Allocate exactly the already bounded metadata length, not a growing
	// read-all buffer. Read one extra byte to catch size changes/lying FS.
	size := info.Size()
	if int64(int(size)) != size {
		return nil, ErrAssetLimit
	}
	data := make([]byte, int(size))
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, ErrInvalidAsset
	}
	var extra [1]byte
	if _, err := io.ReadFull(f, extra[:]); err == nil {
		return nil, ErrInvalidAsset
	} else if !errors.Is(err, io.EOF) {
		return nil, err
	}
	return data, nil
}

func gunzipBounded(data []byte, limit int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, ErrInvalidAsset
	}
	defer func() { _ = gr.Close() }()
	plain, err := iox.ReadAllMax(gr, limit)
	if errors.Is(err, iox.ErrLimitExceeded) {
		return nil, ErrAssetLimit
	}
	if err != nil {
		return nil, ErrInvalidAsset
	}
	return plain, nil
}
