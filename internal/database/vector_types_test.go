package database

import (
	"math"
	"math/rand/v2"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

func unitVector3072(seed uint64) []float32 {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	vec := make([]float32, 3072)
	var sumSq float64
	for i := range vec {
		v := rng.NormFloat64()
		vec[i] = float32(v)
		sumSq += float64(vec[i]) * float64(vec[i])
	}
	invNorm := float32(1 / math.Sqrt(sumSq))
	for i := range vec {
		vec[i] *= invNorm
	}
	return vec
}

func cosineSimilarity32(a, b []float32) float64 {
	var dot, normA, normB float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / math.Sqrt(normA*normB)
}

func TestHalfVectorCodecBinaryWireAndNullSafety(t *testing.T) {
	const (
		vectorOID  uint32 = 50001
		halfvecOID uint32 = 50002
	)
	m := pgtype.NewMap()
	m.RegisterType(&pgtype.Type{Name: "vector", OID: vectorOID, Codec: nullSafeVectorCodec{pgxvec.VectorCodec{}}})
	m.RegisterType(&pgtype.Type{Name: "halfvec", OID: halfvecOID, Codec: nullSafeVectorCodec{pgxvec.HalfVectorCodec{}}})

	src := unitVector3072(1)
	vecBytes, err := m.Encode(vectorOID, pgx.BinaryFormatCode, pgvector.NewVector(src), nil)
	if err != nil {
		t.Fatalf("encode binary vector(3072): %v", err)
	}
	halfBytes, err := m.Encode(halfvecOID, pgx.BinaryFormatCode, pgvector.NewHalfVector(src), nil)
	if err != nil {
		t.Fatalf("encode binary halfvec(3072): %v", err)
	}

	const (
		wantVecPayload  = 4 + 4*3072 // 12,292 B (+4 B DataRow len = 12,296 B)
		wantHalfPayload = 4 + 2*3072 // 6,148 B (+4 B DataRow len = 6,152 B)
	)
	if len(vecBytes) != wantVecPayload {
		t.Fatalf("binary vector(3072) payload = %d B, want %d B", len(vecBytes), wantVecPayload)
	}
	if len(halfBytes) != wantHalfPayload {
		t.Fatalf("binary halfvec(3072) payload = %d B, want %d B", len(halfBytes), wantHalfPayload)
	}

	// Non-NULL decode into value and pointer targets.
	var decoded pgvector.HalfVector
	if err := m.Scan(halfvecOID, pgx.BinaryFormatCode, halfBytes, &decoded); err != nil {
		t.Fatalf("scan binary halfvec into value: %v", err)
	}
	if len(decoded.Slice()) != 3072 {
		t.Fatalf("decoded dims = %d, want 3072", len(decoded.Slice()))
	}

	var decodedPtr *pgvector.HalfVector
	if err := m.Scan(halfvecOID, pgx.BinaryFormatCode, halfBytes, &decodedPtr); err != nil {
		t.Fatalf("scan binary halfvec into pointer: %v", err)
	}
	if decodedPtr == nil || len(decodedPtr.Slice()) != 3072 {
		t.Fatalf("decoded pointer = %v, want 3072 dims", decodedPtr)
	}

	// NULL safety: value target errors cleanly without panicking; pointer
	// target (used by LEFT JOIN media_item_embeddings) sets nil with no error.
	var nonNullTarget pgvector.HalfVector
	if err := m.Scan(halfvecOID, pgx.BinaryFormatCode, nil, &nonNullTarget); err == nil {
		t.Fatal("scanning NULL into pgvector.HalfVector succeeded, want error")
	}
	optionalTarget := decodedPtr
	if err := m.Scan(halfvecOID, pgx.BinaryFormatCode, nil, &optionalTarget); err != nil || optionalTarget != nil {
		t.Fatalf("scanning NULL into *pgvector.HalfVector = %v, %v; want nil, nil", optionalTarget, err)
	}
}

func TestHalfVectorCosineAndBinaryQuantizationAccuracy(t *testing.T) {
	const halfvecOID uint32 = 50002
	m := pgtype.NewMap()
	m.RegisterType(&pgtype.Type{Name: "halfvec", OID: halfvecOID, Codec: nullSafeVectorCodec{pgxvec.HalfVectorCodec{}}})

	roundTrip := func(v []float32) []float32 {
		t.Helper()
		raw, err := m.Encode(halfvecOID, pgx.BinaryFormatCode, pgvector.NewHalfVector(v), nil)
		if err != nil {
			t.Fatalf("encode halfvec: %v", err)
		}
		var out pgvector.HalfVector
		if err := m.Scan(halfvecOID, pgx.BinaryFormatCode, raw, &out); err != nil {
			t.Fatalf("decode halfvec: %v", err)
		}
		return out.Slice()
	}

	const sampleCount = 32
	orig := make([][]float32, sampleCount)
	half := make([][]float32, sampleCount)
	signMismatches := 0
	for i := range sampleCount {
		orig[i] = unitVector3072(uint64(i + 100))
		half[i] = roundTrip(orig[i])
		for d := range orig[i] {
			if (orig[i][d] >= 0) != (half[i][d] >= 0) {
				signMismatches++
			}
		}
	}
	if signMismatches != 0 {
		t.Fatalf("binary quantization sign mismatches = %d across %d values, want 0", signMismatches, sampleCount*3072)
	}

	var maxCosineErr float64
	for i := range sampleCount {
		for j := i; j < sampleCount; j++ {
			want := cosineSimilarity32(orig[i], orig[j])
			got := cosineSimilarity32(half[i], half[j])
			if diff := math.Abs(want - got); diff > maxCosineErr {
				maxCosineErr = diff
			}
		}
	}
	if maxCosineErr >= 0.0005 {
		t.Fatalf("max pairwise cosine similarity error = %.6f, want < 0.0005", maxCosineErr)
	}

	// Verify weighted taste-profile centroid accuracy.
	origAvg := make([]float32, 3072)
	halfAvg := make([]float32, 3072)
	for i := range sampleCount {
		w := float32(1.0 / float64(i+1))
		for d := range 3072 {
			origAvg[d] += w * orig[i][d]
			halfAvg[d] += w * half[i][d]
		}
	}
	centroidSim := cosineSimilarity32(origAvg, halfAvg)
	if 1-centroidSim >= 0.0005 {
		t.Fatalf("taste centroid cosine drift = %.6f (sim %.6f), want < 0.0005", 1-centroidSim, centroidSim)
	}
}
