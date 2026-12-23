package iox

import "testing"

func TestBufferAndBytesPool(t *testing.T) {
	bp := NewBufferPool(64, 256)
	b := bp.Get()
	b.WriteString("hello")
	bp.Put(b)
	big := bp.Get()
	big.Grow(512)
	bp.Put(big)
	if bp.Discarded() != 1 {
		t.Fatalf("BufferPool Discarded = %d, want 1", bp.Discarded())
	}

	sp := NewBytesPool(64, 256)
	p := sp.Get(32)
	if len(*p) != 32 {
		t.Fatalf("len = %d, want 32", len(*p))
	}
	sp.Put(p)
	over := make([]byte, 512)
	sp.Put(&over)
	if sp.Discarded() != 1 {
		t.Fatalf("BytesPool Discarded = %d, want 1", sp.Discarded())
	}

	tp := NewTieredBytesPool()
	s1 := tp.Get(100)
	if len(*s1) != 100 || cap(*s1) != 4<<10 {
		t.Fatalf("tier 0 mismatch: len=%d cap=%d", len(*s1), cap(*s1))
	}
	tp.Put(s1)
	s2 := tp.Get(20 << 10)
	if len(*s2) != 20<<10 || cap(*s2) != 64<<10 {
		t.Fatalf("tier 2 mismatch: len=%d cap=%d", len(*s2), cap(*s2))
	}
	tp.Put(s2)
	huge := tp.Get(200 << 10)
	tp.Put(huge)
	if tp.Discarded() != 1 {
		t.Fatalf("TieredBytesPool Discarded = %d, want 1", tp.Discarded())
	}
}
