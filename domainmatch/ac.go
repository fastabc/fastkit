package domainmatch

const (
	acMatchBit16 = uint16(1 << 15)
	acMaxStates  = 32767
)

// ACMatcher is a compact, cache-friendly 16-bit ASCII Aho-Corasick DFA for
// multi-keyword substring matching in a single O(len(s)) pass.
//
// Each transition target packs a match flag in its MSB (acMatchBit16). When
// built with trackIndex=true, matchIdx records the smallest 1-based pattern
// index matching at each state (highest priority under first-match semantics).
type ACMatcher struct {
	alpha    [128]uint8
	stride   uint32
	next     []uint16
	matchIdx []uint32
}

// BuildAC compiles ASCII patterns into a flat Aho-Corasick DFA.
// It returns the compiled matcher and the 0-based indices of any patterns that
// could not be compiled (non-ASCII bytes, fewer than 3 ASCII patterns, or DFA
// exceeding acMaxStates) so callers can scan only those linearly.
func BuildAC(patterns []string, trackIndex bool) (*ACMatcher, []int) {
	if len(patterns) < 3 {
		return nil, allIndices(len(patterns))
	}

	type indexedPattern struct {
		pat string
		idx uint32 // 1-based index into patterns
	}

	var ascii []indexedPattern
	var fallback []int
	var used [128]bool

	for i, pat := range patterns {
		if pat == "" {
			continue
		}
		isASCII := true
		for j := 0; j < len(pat); j++ {
			if pat[j] >= 128 {
				isASCII = false
				break
			}
		}
		if !isASCII {
			fallback = append(fallback, i)
			continue
		}
		ascii = append(ascii, indexedPattern{pat: pat, idx: uint32(i + 1)})
		for j := 0; j < len(pat); j++ {
			used[pat[j]] = true
		}
	}

	if len(ascii) < 3 {
		return nil, allIndices(len(patterns))
	}

	var alpha [128]uint8
	symCount := uint8(0)
	for c := 0; c < 128; c++ {
		if used[c] {
			symCount++
			alpha[c] = symCount
		}
	}
	stride := uint32(symCount) + 1

	next := make([]uint16, stride)
	matchIdx := make([]uint32, 1)
	numStates := 1

	for _, item := range ascii {
		state := 0
		for i := 0; i < len(item.pat); i++ {
			sym := uint32(alpha[item.pat[i]])
			pos := uint32(state)*stride + sym
			nxt := int(next[pos])
			if nxt == 0 {
				if numStates >= acMaxStates {
					return nil, allIndices(len(patterns))
				}
				nxt = numStates
				numStates++
				next = append(next, make([]uint16, stride)...)
				matchIdx = append(matchIdx, 0)
				next[pos] = uint16(nxt)
			}
			state = nxt
		}
		if matchIdx[state] == 0 || item.idx < matchIdx[state] {
			matchIdx[state] = item.idx
		}
	}

	fail := make([]uint16, numStates)
	queue := make([]int, 0, numStates)
	for sym := uint32(1); sym < stride; sym++ {
		if nxt := int(next[sym]); nxt != 0 {
			queue = append(queue, nxt)
		}
	}

	for head := 0; head < len(queue); head++ {
		u := queue[head]
		fu := int(fail[u])
		if matchIdx[fu] != 0 && (matchIdx[u] == 0 || matchIdx[fu] < matchIdx[u]) {
			matchIdx[u] = matchIdx[fu]
		}
		uBase := uint32(u) * stride
		fBase := uint32(fu) * stride
		for sym := uint32(1); sym < stride; sym++ {
			v := int(next[uBase+sym])
			if v != 0 {
				fail[v] = next[fBase+sym]
				queue = append(queue, v)
			} else {
				next[uBase+sym] = next[fBase+sym]
			}
		}
	}

	for i := range next {
		if matchIdx[next[i]] != 0 {
			next[i] |= acMatchBit16
		}
	}

	if !trackIndex {
		matchIdx = nil
	}

	return &ACMatcher{
		alpha:    alpha,
		stride:   stride,
		next:     next,
		matchIdx: matchIdx,
	}, fallback
}

// MatchAny reports whether any compiled ASCII pattern is a substring of s.
func (ac *ACMatcher) MatchAny(s string) bool {
	if ac == nil {
		return false
	}
	state := uint32(0)
	stride := ac.stride
	next := ac.next
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 128 {
			state = 0
			continue
		}
		sym := ac.alpha[c]
		if sym == 0 {
			state = 0
			continue
		}
		t := next[state*stride+uint32(sym)]
		if t&acMatchBit16 != 0 {
			return true
		}
		state = uint32(t)
	}
	return false
}

// MatchMin returns the smallest 0-based pattern index matching s, or (-1, false).
// Requires the matcher to have been built with trackIndex=true.
func (ac *ACMatcher) MatchMin(s string) (int, bool) {
	if ac == nil || len(ac.matchIdx) == 0 {
		return -1, false
	}
	state := uint32(0)
	stride := ac.stride
	next := ac.next
	best := uint32(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 128 {
			state = 0
			continue
		}
		sym := ac.alpha[c]
		if sym == 0 {
			state = 0
			continue
		}
		t := next[state*stride+uint32(sym)]
		if t&acMatchBit16 != 0 {
			st := uint32(t &^ acMatchBit16)
			if idx := ac.matchIdx[st]; idx != 0 && (best == 0 || idx < best) {
				best = idx
				if best == 1 {
					return 0, true
				}
			}
			state = st
			continue
		}
		state = uint32(t)
	}
	if best == 0 {
		return -1, false
	}
	return int(best - 1), true
}

func allIndices(n int) []int {
	if n == 0 {
		return nil
	}
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}
