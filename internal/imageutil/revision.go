package imageutil

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"sort"
)

// Revision names the content of a variant set: the hex SHA-256 of the format
// and of every variant's key and encoded bytes, in key order. Identical
// encoded bytes give the same revision, so a repeated upload lands on the
// same keys, and any change in bytes gives a new one. The bytes it hashes
// must not change: every stored catalog key carries a revision made this way.
func (r *VariantResult) Revision() string {
	h := sha256.New()
	_, _ = io.WriteString(h, "silo-artwork-v1\x00")
	_, _ = io.WriteString(h, r.Ext)
	_, _ = h.Write([]byte{0})
	variants := append([]Variant(nil), r.Variants...)
	sort.Slice(variants, func(i, j int) bool { return variants[i].Key < variants[j].Key })
	var size [8]byte
	for _, variant := range variants {
		_, _ = io.WriteString(h, variant.Key)
		_, _ = h.Write([]byte{0})
		binary.BigEndian.PutUint64(size[:], uint64(len(variant.Data)))
		_, _ = h.Write(size[:])
		_, _ = h.Write(variant.Data)
	}
	return hex.EncodeToString(h.Sum(nil))
}
