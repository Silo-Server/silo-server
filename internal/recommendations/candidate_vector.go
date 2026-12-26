package recommendations

import (
	"encoding/binary"
	"errors"
	"math"
	"sync"

	"github.com/x448/float16"
)

// candidateVector keeps binary halfvec results at their wire precision. The
// text protocol and collaborative rows already have float32s, which must not
// be rounded again. width includes any zero padding omitted from half.
type candidateVector struct {
	half   []uint16
	values []float32
	width  int
	norm   float64
}

func floatVector(values []float32) candidateVector {
	v := candidateVector{values: values, width: len(values)}
	v.norm = v.prefixNorm(v.width)
	return v
}

type embeddingLookup func(id string) candidateVector

func floatEmbeddings(embeddings map[string][]float32) embeddingLookup {
	return func(id string) candidateVector { return floatVector(embeddings[id]) }
}

// Binary halfvec starts with two big-endian int16s: dimensions and a reserved
// zero. Copy before pgx advances to the next row, skipping only verified padding.
func decodeCandidateVector(src []byte) (candidateVector, error) {
	if src == nil {
		return candidateVector{}, nil
	}
	if len(src) < 4 || binary.BigEndian.Uint16(src[2:]) != 0 {
		return candidateVector{}, errors.New("invalid halfvec header")
	}
	width := int(binary.BigEndian.Uint16(src))
	src = src[4:]
	if width < 1 || width > CanonicalEmbeddingDimensions || len(src) != 2*width {
		return candidateVector{}, errors.New("invalid halfvec length")
	}
	for len(src) >= 8 && binary.BigEndian.Uint64(src[len(src)-8:]) == 0 {
		src = src[:len(src)-8]
	}
	n := len(src) / 2
	v := candidateVector{width: width, half: make([]uint16, n)}
	values := halfValues()
	var sum float64
	for i := range v.half {
		h := binary.BigEndian.Uint16(src[2*i:])
		if h&0x7c00 == 0x7c00 {
			return candidateVector{}, errors.New("non-finite halfvec component")
		}
		x := values[h]
		v.half[i] = h
		sum += x * x
	}
	v.norm = math.Sqrt(sum)
	return v, nil
}

// The same values appear in many dot products. Decode each possible
// half once to the float64 we multiply in, via pgvector's float32 precision.
var halfValues = sync.OnceValue(func() *[1 << 16]float64 {
	var values [1 << 16]float64
	for i := range values {
		values[i] = float64(float16.Frombits(uint16(i)).Float32())
	}
	return &values
})

func (v candidateVector) prefixNorm(n int) float64 {
	var sum float64
	if v.half != nil {
		values := halfValues()
		for _, h := range v.half[:min(n, len(v.half))] {
			x := values[h]
			sum += x * x
		}
	}
	for _, x := range v.values[:min(n, len(v.values))] {
		sum += float64(x) * float64(x)
	}
	return math.Sqrt(sum)
}

func (v candidateVector) dot(other candidateVector) float64 {
	var sum float64
	switch {
	case v.half != nil && other.half != nil:
		values := halfValues()
		n := min(len(v.half), len(other.half))
		for i, x := range v.half[:n] {
			sum += values[x] * values[other.half[i]]
		}
	case v.half == nil && other.half == nil:
		n := min(len(v.values), len(other.values))
		for i, x := range v.values[:n] {
			sum += float64(x) * float64(other.values[i])
		}
	default:
		values := halfValues()
		if v.half == nil {
			v, other = other, v
		}
		for i, x := range v.half[:min(len(v.half), len(other.values))] {
			sum += values[x] * float64(other.values[i])
		}
	}
	return sum
}

func (v candidateVector) cosine(other candidateVector) float64 {
	// Cosines use the common prefix for truly different widths. Storage
	// padding omitted from one vector still counts towards the other's norm.
	a, b := v.norm, other.norm
	if v.width > other.width {
		a = v.prefixNorm(other.width)
	}
	if other.width > v.width {
		b = other.prefixNorm(v.width)
	}
	if a == 0 || b == 0 {
		return 0
	}
	return v.dot(other) / (a * b)
}

// A batch needs the same physical storage as well as the same logical
// width. A vector with all its padding removed has no direction.
func (v candidateVector) batchable(x candidateVector) bool {
	return x.norm != 0 && v.width == x.width &&
		len(v.half) == len(x.half) && len(v.values) == len(x.values)
}

// Four independent dot products can proceed together, each summing
// in exactly the order dot would. Callers check batchable first.
func (v candidateVector) dots4(a, b, c, d candidateVector) [4]float64 {
	var dotA, dotB, dotC, dotD float64
	if v.half != nil {
		n := len(v.half)
		aa, bb, cc, dd := a.half[:n], b.half[:n], c.half[:n], d.half[:n]
		values := halfValues()
		for i, h := range v.half {
			x := values[h]
			dotA += x * values[aa[i]]
			dotB += x * values[bb[i]]
			dotC += x * values[cc[i]]
			dotD += x * values[dd[i]]
		}
	} else {
		n := len(v.values)
		aa, bb, cc, dd := a.values[:n], b.values[:n], c.values[:n], d.values[:n]
		for i, f := range v.values {
			x := float64(f)
			dotA += x * float64(aa[i])
			dotB += x * float64(bb[i])
			dotC += x * float64(cc[i])
			dotD += x * float64(dd[i])
		}
	}
	return [4]float64{dotA, dotB, dotC, dotD}
}
