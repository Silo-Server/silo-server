package plugins

import (
	"crypto/sha256"
	"hash"
	"sync/atomic"
)

// countingHash is a sha256 that adds the length of everything it hashes to n.
type countingHash struct {
	hash.Hash
	n *atomic.Int64
}

func (h countingHash) Write(p []byte) (int, error) {
	h.n.Add(int64(len(p)))
	return h.Hash.Write(p)
}

// countHashedBytes makes cache count the binary bytes it hashes.
func countHashedBytes(cache *ArchiveCache) *atomic.Int64 {
	var n atomic.Int64
	cache.newHash = func() hash.Hash { return countingHash{Hash: sha256.New(), n: &n} }
	return &n
}
