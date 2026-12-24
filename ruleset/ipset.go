package ruleset

import (
	"encoding/binary"
	"math"
	"net/netip"
	"slices"
)

type ip4Range struct {
	lo uint32
	hi uint32
}

type ip6Val struct {
	hi uint64
	lo uint64
}

type ip6Range struct {
	lo ip6Val
	hi ip6Val
}

// IPSet is an immutable, pointer-free (GC noscan) compiled set of IPv4 and IPv6
// prefixes backed by merged, non-overlapping sorted intervals with O(log N)
// zero-allocation binary search.
type IPSet struct {
	v4 []ip4Range
	v6 []ip6Range
}

// CompileIPSet compiles and merges prefixes into an immutable IPSet.
func CompileIPSet(prefixes []netip.Prefix) *IPSet {
	if len(prefixes) == 0 {
		return &IPSet{}
	}
	var v4 []ip4Range
	var v6 []ip6Range
	for _, p := range prefixes {
		if !p.IsValid() {
			continue
		}
		p = p.Masked()
		addr := p.Addr()
		if addr.Is4In6() && p.Bits() >= 96 {
			addr = addr.Unmap()
			p = netip.PrefixFrom(addr, p.Bits()-96).Masked()
		}
		if addr.Is4() {
			v4 = append(v4, prefixToV4Range(p))
		} else if addr.Is6() {
			v6 = append(v6, prefixToV6Range(p))
		}
	}
	return &IPSet{
		v4: mergeV4Ranges(v4),
		v6: mergeV6Ranges(v6),
	}
}

// Len returns the number of merged non-overlapping IPv4 and IPv6 ranges.
func (s *IPSet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.v4) + len(s.v6)
}

// Contains reports whether an unzoned addr falls within any prefix in s.
// IPv4-mapped IPv6 addresses match both their unmapped IPv4 prefix entries
// and any enclosing IPv6 prefixes shorter than /96 (such as ::/80).
func (s *IPSet) Contains(addr netip.Addr) bool {
	if s == nil || !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if addr.Is4() {
		if len(s.v4) == 0 {
			return false
		}
		b := addr.As4()
		v := binary.BigEndian.Uint32(b[:])
		return containsV4(s.v4, v)
	}
	if addr.Is4In6() && len(s.v4) > 0 {
		b := addr.Unmap().As4()
		v := binary.BigEndian.Uint32(b[:])
		if containsV4(s.v4, v) {
			return true
		}
	}
	if len(s.v6) == 0 {
		return false
	}
	b := addr.As16()
	v := ip6Val{
		hi: binary.BigEndian.Uint64(b[:8]),
		lo: binary.BigEndian.Uint64(b[8:]),
	}
	return containsV6(s.v6, v)
}

func prefixToV4Range(p netip.Prefix) ip4Range {
	b := p.Addr().As4()
	base := binary.BigEndian.Uint32(b[:])
	bits := p.Bits()
	if bits == 0 {
		return ip4Range{lo: 0, hi: math.MaxUint32}
	}
	hostMask := uint32(math.MaxUint32) >> uint(bits)
	lo := base &^ hostMask
	return ip4Range{lo: lo, hi: lo | hostMask}
}

func mergeV4Ranges(in []ip4Range) []ip4Range {
	if len(in) <= 1 {
		return in
	}
	slices.SortFunc(in, func(a, b ip4Range) int {
		if a.lo < b.lo {
			return -1
		}
		if a.lo > b.lo {
			return 1
		}
		if a.hi < b.hi {
			return -1
		}
		if a.hi > b.hi {
			return 1
		}
		return 0
	})
	out := in[:0]
	cur := in[0]
	for _, r := range in[1:] {
		if r.lo <= cur.hi || (cur.hi < math.MaxUint32 && r.lo == cur.hi+1) {
			if r.hi > cur.hi {
				cur.hi = r.hi
			}
			continue
		}
		out = append(out, cur)
		cur = r
	}
	return append(out, cur)
}

func containsV4(ranges []ip4Range, v uint32) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if ranges[mid].hi < v {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(ranges) && v >= ranges[lo].lo
}

func prefixToV6Range(p netip.Prefix) ip6Range {
	b := p.Addr().As16()
	hiWord := binary.BigEndian.Uint64(b[:8])
	loWord := binary.BigEndian.Uint64(b[8:])
	bits := p.Bits()
	switch {
	case bits == 0:
		return ip6Range{
			lo: ip6Val{0, 0},
			hi: ip6Val{math.MaxUint64, math.MaxUint64},
		}
	case bits < 64:
		mask := uint64(math.MaxUint64) >> uint(bits)
		baseHi := hiWord &^ mask
		return ip6Range{
			lo: ip6Val{hi: baseHi, lo: 0},
			hi: ip6Val{hi: baseHi | mask, lo: math.MaxUint64},
		}
	case bits == 64:
		return ip6Range{
			lo: ip6Val{hi: hiWord, lo: 0},
			hi: ip6Val{hi: hiWord, lo: math.MaxUint64},
		}
	default:
		mask := uint64(math.MaxUint64) >> uint(bits-64)
		baseLo := loWord &^ mask
		return ip6Range{
			lo: ip6Val{hi: hiWord, lo: baseLo},
			hi: ip6Val{hi: hiWord, lo: baseLo | mask},
		}
	}
}

func cmpV6(a, b ip6Val) int {
	if a.hi < b.hi {
		return -1
	}
	if a.hi > b.hi {
		return 1
	}
	if a.lo < b.lo {
		return -1
	}
	if a.lo > b.lo {
		return 1
	}
	return 0
}

func adjacentOrOverlapV6(curHi, nextLo ip6Val) bool {
	if cmpV6(nextLo, curHi) <= 0 {
		return true
	}
	if curHi.lo < math.MaxUint64 {
		return nextLo.hi == curHi.hi && nextLo.lo == curHi.lo+1
	}
	if curHi.hi < math.MaxUint64 {
		return nextLo.hi == curHi.hi+1 && nextLo.lo == 0
	}
	return false
}

func mergeV6Ranges(in []ip6Range) []ip6Range {
	if len(in) <= 1 {
		return in
	}
	slices.SortFunc(in, func(a, b ip6Range) int {
		if c := cmpV6(a.lo, b.lo); c != 0 {
			return c
		}
		return cmpV6(a.hi, b.hi)
	})
	out := in[:0]
	cur := in[0]
	for _, r := range in[1:] {
		if adjacentOrOverlapV6(cur.hi, r.lo) {
			if cmpV6(r.hi, cur.hi) > 0 {
				cur.hi = r.hi
			}
			continue
		}
		out = append(out, cur)
		cur = r
	}
	return append(out, cur)
}

func containsV6(ranges []ip6Range, v ip6Val) bool {
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if cmpV6(ranges[mid].hi, v) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(ranges) && cmpV6(v, ranges[lo].lo) >= 0
}
