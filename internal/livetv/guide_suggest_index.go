package livetv

import (
	"hash/maphash"
	"math/bits"
)

// indexCandidates groups channel indices by a hash of each way their
// names might resemble another. A collision only costs a call to closest.
// Spend only what packing saved, so the index cannot force a guide
// out of the cache and leave the caller with a partial answer.
func (x *GuideNames) indexCandidates(saved int64) {
	n := len(x.channels)
	size := int64(n+1) * (bits.UintSize / 8)
	if n == 0 || size > saved {
		return
	}
	buckets := make([]int, n+1)
	walk := func(add func(int, int32)) {
		for i, g := range x.channels {
			for k, p := range g.offered {
				if !g.stray[k] {
					candidateKeys(p, false, func(h uint64) {
						add(int(h%uint64(n)), int32(i)) //nolint:gosec // Both indices are below n, a positive count bounded by MaxGuideChannels.
					})
				}
			}
		}
	}
	walk(func(b int, _ int32) { buckets[b]++ })
	for i := 1; i <= n; i++ {
		buckets[i] += buckets[i-1]
	}
	// A small guide with many long aliases can put more entries in one
	// average bucket than there are channels. Scan it once instead of
	// walking that many entries for every word in the query.
	if buckets[n]/n >= n {
		return
	}
	size += int64(buckets[n]) * 4
	if size > saved {
		return
	}
	x.buckets = buckets
	x.candidates = make([]int32, buckets[n])
	walk(func(b int, i int32) {
		x.buckets[b]--
		x.candidates[x.buckets[b]] = i
	})
	x.bytes += size
}

func (x *GuideNames) eachCandidate(p parsedName, visit func(int32)) {
	if x.buckets == nil {
		for i, g := range x.channels {
			if len(g.offered) > 0 {
				visit(int32(i))
			}
		}
		return
	}
	// Several names or keys can find the same channel. Visit each once
	// in guide order. One bit per channel fits a whole guide on the
	// stack. Larger inputs to NewGuideNames take another pass.
	for start := 0; start < len(x.channels); start += MaxGuideChannels {
		var hits [(MaxGuideChannels + 63) / 64]uint64
		n := min(len(x.channels)-start, MaxGuideChannels)
		candidateKeys(p, true, func(h uint64) {
			b := h % uint64(len(x.channels))
			for _, i := range x.candidates[x.buckets[b]:x.buckets[b+1]] {
				if j := int(i) - start; j >= 0 && j < n {
					hits[j/64] |= 1 << (j % 64)
				}
			}
		})
		for block, mask := range hits[:(n+63)/64] {
			for ; mask != 0; mask &= mask - 1 {
				visit(int32(start + block*64 + bits.TrailingZeros64(mask))) //nolint:gosec // Only channel indices below MaxGuideChannels set bits.
			}
		}
	}
}

var candidateSeed = maphash.MakeSeed()

// candidateKeys covers the paths through resembleAs. Always compare
// equal cores, even "Alpha 12" and "Alpha 1 2". Otherwise two numbered
// names must share a number, even for extends, since the shorter core
// contains a number. Count only numbers still present without a code.
func candidateKeys(p parsedName, query bool, add func(uint64)) {
	hash := func(s string) uint64 { return maphash.String(candidateSeed, s) }
	if p.core != "" {
		add(hash(p.core))
	}
	for _, number := range p.numbers {
		if number != p.core {
			add(hash(number))
		}
	}
	// Put numbered offers' words in separate buckets. An unnumbered
	// query probes both sets, a numbered query just the unnumbered one.
	numbered := len(p.numbers) > 0 && (p.bare == nil || len(p.bare.numbers) > 0)
	word := func(h uint64) {
		if !query && numbered {
			add(^h)
			return
		}
		add(h)
		if query && !numbered {
			add(^h)
		}
	}
	// An extension shares the first core token even when the shorter
	// name's only distinctive word was a code outside its core.
	var first string
	if len(p.words) > 0 && len(p.coreTokens) > 0 {
		first = p.coreTokens[0]
		word(hash(first))
	}
	for _, w := range p.words {
		if w != first && !guideGenericWords[w] {
			word(hash(w))
		}
	}
	spellingKeys(p, query, word)
	if p.bare != nil {
		spellingKeys(*p.bare, query, word)
	}
}

// spellingKeys covers sameRaw and spelledAlike, including initials in
// either direction and a leading token initialsOf can skip.
func spellingKeys(p parsedName, query bool, word func(uint64)) {
	if len(p.words) == 0 {
		if len(p.numbers) == 0 && len(p.raw) != 0 {
			word(0) // sameRaw ignores order.
		}
		return
	}
	if onlyUnspaced(p) {
		word(1) // One name can be a substring of the other.
	}
	var joined maphash.Hash
	joined.SetSeed(candidateSeed)
	for _, w := range p.words {
		joined.WriteString(w)
	}
	word(joined.Sum64())

	// Probe the initialism with its expansion and vice versa. Two
	// expansions with the same initials need not compare.
	short, long := uint64(1), uint64(2)
	if query {
		short, long = long, short
	}
	first := p.raw[0]
	if len(first) >= 2 && len(first) <= 5 && isASCIILetters(first) {
		word(maphash.String(candidateSeed, first) ^ short)
	}
	for lead := 0; lead <= 1; lead++ {
		raw := p.raw[lead:]
		if len(raw) < 2 || len(raw) > 5 || lead == 1 && len(first) > 3 {
			continue
		}
		var initials [5]byte
		for i, w := range raw {
			initials[i] = w[0]
		}
		word(maphash.Bytes(candidateSeed, initials[:len(raw)]) ^ long)
	}
}
