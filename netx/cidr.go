package netx

import (
	"math/bits"
	"net/netip"
	"slices"
)

// CoalescePrefixes merges overlapping and adjacent IPv4/IPv6 CIDR prefixes into
// a minimal equivalent set of supernets without changing membership semantics.
func CoalescePrefixes(in []netip.Prefix) []netip.Prefix {
	switch len(in) {
	case 0:
		return in
	case 1:
		if !in[0].IsValid() {
			return nil
		}
		if masked := in[0].Masked(); masked != in[0] {
			return []netip.Prefix{masked}
		}
		return in
	}

	type v4Range struct{ start, end uint32 }
	type v6Range struct{ startHi, startLo, endHi, endLo uint64 }

	var v4 []v4Range
	var v6 []v6Range
	for _, p := range in {
		if !p.IsValid() {
			continue
		}
		p = p.Masked()
		addr := p.Addr()
		if addr.Is4() {
			a := addr.As4()
			start := uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3])
			hostBits := 32 - p.Bits()
			var mask uint32
			if hostBits == 32 {
				mask = ^uint32(0)
			} else {
				mask = (uint32(1) << hostBits) - 1
			}
			v4 = append(v4, v4Range{start: start, end: start | mask})
		} else {
			a := addr.As16()
			hi := uint64(a[0])<<56 | uint64(a[1])<<48 | uint64(a[2])<<40 | uint64(a[3])<<32 |
				uint64(a[4])<<24 | uint64(a[5])<<16 | uint64(a[6])<<8 | uint64(a[7])
			lo := uint64(a[8])<<56 | uint64(a[9])<<48 | uint64(a[10])<<40 | uint64(a[11])<<32 |
				uint64(a[12])<<24 | uint64(a[13])<<16 | uint64(a[14])<<8 | uint64(a[15])
			hostBits := 128 - p.Bits()
			endHi, endLo := hi, lo
			switch {
			case hostBits == 128:
				endHi, endLo = ^uint64(0), ^uint64(0)
			case hostBits >= 64:
				endLo = ^uint64(0)
				endHi |= (uint64(1) << (hostBits - 64)) - 1
			case hostBits > 0:
				endLo |= (uint64(1) << hostBits) - 1
			}
			v6 = append(v6, v6Range{startHi: hi, startLo: lo, endHi: endHi, endLo: endLo})
		}
	}

	out := make([]netip.Prefix, 0, len(in))

	if len(v4) > 0 {
		slices.SortFunc(v4, func(a, b v4Range) int {
			if a.start != b.start {
				if a.start < b.start {
					return -1
				}
				return 1
			}
			if a.end < b.end {
				return -1
			}
			if a.end > b.end {
				return 1
			}
			return 0
		})
		flushV4 := func(r v4Range) {
			s := r.start
			for {
				rem := uint64(r.end) - uint64(s) + 1
				var maxAlign int
				if s == 0 {
					maxAlign = 32
				} else {
					maxAlign = bits.TrailingZeros32(s)
				}
				maxSize := bits.Len64(rem) - 1
				shift := min(maxAlign, maxSize)
				addr := netip.AddrFrom4([4]byte{byte(s >> 24), byte(s >> 16), byte(s >> 8), byte(s)})
				out = append(out, netip.PrefixFrom(addr, 32-shift))
				next := uint64(s) + (uint64(1) << shift)
				if next > uint64(r.end) {
					break
				}
				s = uint32(next)
			}
		}
		cur := v4[0]
		for _, r := range v4[1:] {
			if uint64(r.start) <= uint64(cur.end)+1 {
				if r.end > cur.end {
					cur.end = r.end
				}
			} else {
				flushV4(cur)
				cur = r
			}
		}
		flushV4(cur)
	}

	if len(v6) > 0 {
		cmp128 := func(aHi, aLo, bHi, bLo uint64) int {
			if aHi != bHi {
				if aHi < bHi {
					return -1
				}
				return 1
			}
			if aLo < bLo {
				return -1
			}
			if aLo > bLo {
				return 1
			}
			return 0
		}
		addOne128 := func(hi, lo uint64) (uint64, uint64, bool) {
			lo++
			if lo == 0 {
				hi++
				if hi == 0 {
					return 0, 0, true
				}
			}
			return hi, lo, false
		}
		slices.SortFunc(v6, func(a, b v6Range) int {
			if c := cmp128(a.startHi, a.startLo, b.startHi, b.startLo); c != 0 {
				return c
			}
			return cmp128(a.endHi, a.endLo, b.endHi, b.endLo)
		})
		flushV6 := func(r v6Range) {
			sHi, sLo := r.startHi, r.startLo
			for {
				var maxAlign int
				if sLo != 0 {
					maxAlign = bits.TrailingZeros64(sLo)
				} else if sHi != 0 {
					maxAlign = 64 + bits.TrailingZeros64(sHi)
				} else {
					maxAlign = 128
				}
				shift := maxAlign
				for shift > 0 {
					var bHi, bLo uint64
					if shift == 128 {
						bHi, bLo = ^uint64(0), ^uint64(0)
					} else if shift >= 64 {
						bLo = ^uint64(0)
						bHi = sHi | ((uint64(1) << (shift - 64)) - 1)
					} else {
						bHi = sHi
						bLo = sLo | ((uint64(1) << shift) - 1)
					}
					if cmp128(bHi, bLo, r.endHi, r.endLo) <= 0 {
						break
					}
					shift--
				}
				var raw [16]byte
				raw[0], raw[1], raw[2], raw[3] = byte(sHi>>56), byte(sHi>>48), byte(sHi>>40), byte(sHi>>32)
				raw[4], raw[5], raw[6], raw[7] = byte(sHi>>24), byte(sHi>>16), byte(sHi>>8), byte(sHi)
				raw[8], raw[9], raw[10], raw[11] = byte(sLo>>56), byte(sLo>>48), byte(sLo>>40), byte(sLo>>32)
				raw[12], raw[13], raw[14], raw[15] = byte(sLo>>24), byte(sLo>>16), byte(sLo>>8), byte(sLo)
				out = append(out, netip.PrefixFrom(netip.AddrFrom16(raw), 128-shift))
				if shift == 128 {
					break
				}
				if shift < 64 {
					prevLo := sLo
					sLo += uint64(1) << shift
					if sLo < prevLo {
						prevHi := sHi
						sHi++
						if sHi < prevHi {
							break
						}
					}
				} else {
					prevHi := sHi
					sHi += uint64(1) << (shift - 64)
					if sHi < prevHi {
						break
					}
				}
				if cmp128(sHi, sLo, r.endHi, r.endLo) > 0 {
					break
				}
			}
		}
		cur := v6[0]
		for _, r := range v6[1:] {
			nextHi, nextLo, overflow := addOne128(cur.endHi, cur.endLo)
			if overflow || cmp128(r.startHi, r.startLo, nextHi, nextLo) <= 0 {
				if cmp128(r.endHi, r.endLo, cur.endHi, cur.endLo) > 0 {
					cur.endHi, cur.endLo = r.endHi, r.endLo
				}
			} else {
				flushV6(cur)
				cur = r
			}
		}
		flushV6(cur)
	}
	return out
}
