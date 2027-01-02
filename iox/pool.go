package iox

import (
	"bytes"
	"sync"
	"sync/atomic"
)

// DefaultMaxPoolCap (64 KiB) discards oversized buffers on Put so sync.Pool
// never pins large transient allocations in memory.
const DefaultMaxPoolCap = 64 << 10

// BufferPool wraps sync.Pool for *bytes.Buffer with a strict capacity ceiling.
type BufferPool struct {
	discarded atomic.Uint64
	initCap   int
	maxCap    int
	pool      sync.Pool
}

// NewBufferPool constructs a BufferPool with initial capacity initCap and
// maximum retained capacity maxCap (defaults to DefaultMaxPoolCap when <= 0).
func NewBufferPool(initCap, maxCap int) *BufferPool {
	if initCap < 0 {
		initCap = 0
	}
	if maxCap <= 0 {
		maxCap = DefaultMaxPoolCap
	}
	if initCap > maxCap {
		initCap = maxCap
	}
	bp := &BufferPool{initCap: initCap, maxCap: maxCap}
	bp.pool.New = func() any {
		return bytes.NewBuffer(make([]byte, 0, bp.initCap))
	}
	return bp
}

// Discarded returns how many oversized buffers were dropped rather than pooled.
func (p *BufferPool) Discarded() uint64 {
	if p == nil {
		return 0
	}
	return p.discarded.Load()
}

// Get acquires a reset *bytes.Buffer from the pool.
func (p *BufferPool) Get() *bytes.Buffer {
	b := p.pool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// Put resets b and returns it to the pool unless b.Cap() exceeds maxCap.
func (p *BufferPool) Put(b *bytes.Buffer) {
	if p == nil || b == nil {
		return
	}
	if b.Cap() > p.maxCap {
		p.discarded.Add(1)
		return
	}
	b.Reset()
	p.pool.Put(b)
}

// BytesPool wraps sync.Pool for *[]byte with a strict capacity ceiling and
// pointer reuse (avoiding slice-header boxing allocations on Put).
type BytesPool struct {
	discarded atomic.Uint64
	initCap   int
	maxCap    int
	pool      sync.Pool
}

// NewBytesPool constructs a BytesPool with initial capacity initCap and maximum
// retained capacity maxCap (defaults to DefaultMaxPoolCap when <= 0).
func NewBytesPool(initCap, maxCap int) *BytesPool {
	if initCap <= 0 {
		initCap = 512
	}
	if maxCap <= 0 {
		maxCap = DefaultMaxPoolCap
	}
	if initCap > maxCap {
		initCap = maxCap
	}
	bp := &BytesPool{initCap: initCap, maxCap: maxCap}
	bp.pool.New = func() any {
		b := make([]byte, 0, bp.initCap)
		return &b
	}
	return bp
}

// Discarded returns how many oversized byte slices were dropped rather than pooled.
func (p *BytesPool) Discarded() uint64 {
	if p == nil {
		return 0
	}
	return p.discarded.Load()
}

// Get acquires a *[]byte with length size (or length 0 with capacity >= initCap when size <= 0).
func (p *BytesPool) Get(size int) *[]byte {
	bufp := p.pool.Get().(*[]byte)
	buf := *bufp
	if size <= 0 {
		*bufp = buf[:0]
		return bufp
	}
	if cap(buf) < size {
		buf = make([]byte, size)
	} else {
		buf = buf[:size]
	}
	*bufp = buf
	return bufp
}

// Put retains buffers with capacity in [initCap, maxCap]. Callers may replace
// or reslice the buffer; smaller returns cannot satisfy the next Get(0).
func (p *BytesPool) Put(bufp *[]byte) {
	if p == nil || bufp == nil {
		return
	}
	buf := *bufp
	if cap(buf) < p.initCap || cap(buf) > p.maxCap {
		if cap(buf) > p.maxCap {
			p.discarded.Add(1)
		}
		return
	}
	*bufp = buf[:0]
	p.pool.Put(bufp)
}

var defaultTierSizes = [4]int{4 << 10, 16 << 10, 64 << 10, 128 << 10}

// TieredBytesPool provides four fixed size-class pools (4 KiB, 16 KiB, 64 KiB,
// 128 KiB) suitable for relay/streaming data paths.
type TieredBytesPool struct {
	tiers     [4]sync.Pool
	discarded atomic.Uint64
}

// NewTieredBytesPool constructs a ready-to-use 4-tier byte slice pool.
func NewTieredBytesPool() *TieredBytesPool {
	tp := &TieredBytesPool{}
	for i, sz := range defaultTierSizes {
		size := sz
		tp.tiers[i].New = func() any {
			b := make([]byte, size)
			return &b
		}
	}
	return tp
}

// Discarded returns how many oversized slices were dropped on Put.
func (p *TieredBytesPool) Discarded() uint64 {
	if p == nil {
		return 0
	}
	return p.discarded.Load()
}

// Get returns a *[]byte of length size. Requests larger than 128 KiB allocate
// directly and are discarded on Put.
func (p *TieredBytesPool) Get(size int) *[]byte {
	if size <= 0 {
		size = defaultTierSizes[0]
	}
	for i, capSz := range defaultTierSizes {
		if size <= capSz {
			bp := p.tiers[i].Get().(*[]byte)
			*bp = (*bp)[:size]
			return bp
		}
	}
	b := make([]byte, size)
	return &b
}

// Put returns bp into the matching size class pool, discarding slices smaller
// than 4 KiB or larger than 128 KiB.
func (p *TieredBytesPool) Put(bp *[]byte) {
	if p == nil || bp == nil {
		return
	}
	c := cap(*bp)
	for i, capSz := range defaultTierSizes {
		if c == capSz {
			*bp = (*bp)[:capSz]
			p.tiers[i].Put(bp)
			return
		}
	}
	if c > defaultTierSizes[len(defaultTierSizes)-1] {
		p.discarded.Add(1)
	}
}
