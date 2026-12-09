package recommendations

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"
)

func TestCandidateDetailUsesHalfvecAndHandlesNull(t *testing.T) {
	if !strings.Contains(candidateDetailColumns, "e.embedding::halfvec AS embedding") ||
		strings.Contains(candidateDetailColumns, "halfvec(3072)") {
		t.Fatalf("candidateDetailColumns should cast embedding to untyped halfvec: %s", candidateDetailColumns)
	}

	// Non-NULL halfvec populates CandidateDetails.Embedding.
	var withEmb CandidateDetails
	dest, finish := candidateDetailDest(&withEmb)
	if len(dest) != 7 {
		t.Fatalf("candidateDetailDest count = %d, want 7", len(dest))
	}
	hv := pgvector.NewHalfVector([]float32{0.5, -0.25, 0.125})
	quality := 8.2
	now := time.Now().UTC()
	vals := []any{"Dune", 2021, []string{"Sci-Fi"}, "movie", now, &quality, &hv}
	for i, v := range vals {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(v))
	}
	finish()
	if len(withEmb.Embedding) != 3 || withEmb.Embedding[0] != 0.5 || withEmb.Embedding[1] != -0.25 {
		t.Fatalf("Embedding = %v, want [0.5 -0.25 0.125]", withEmb.Embedding)
	}

	// NULL halfvec (LEFT JOIN miss) leaves CandidateDetails.Embedding nil.
	var withoutEmb CandidateDetails
	destNil, finishNil := candidateDetailDest(&withoutEmb)
	if _, ok := destNil[6].(**pgvector.HalfVector); !ok {
		t.Fatalf("dest[6] type = %T, want **pgvector.HalfVector", destNil[6])
	}
	nilVals := []any{"NoVec", 2024, []string{"Drama"}, "movie", now, (*float64)(nil), (*pgvector.HalfVector)(nil)}
	for i, v := range nilVals {
		dstVal := reflect.ValueOf(destNil[i])
		if v == nil {
			dstVal.Elem().SetZero()
			continue
		}
		dstVal.Elem().Set(reflect.ValueOf(v))
	}
	finishNil()
	if withoutEmb.Embedding != nil {
		t.Fatalf("NULL halfvec produced non-nil embedding: %v", withoutEmb.Embedding)
	}
}
