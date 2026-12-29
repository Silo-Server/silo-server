package recommendations

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

// applyMMRQuadratic is applyMMR before it kept a running maximum similarity
// per candidate: every round re-scores each remaining candidate against every
// pick so far. It is the oracle the incremental version must match exactly.
func applyMMRQuadratic(candidates []ScoredItem, embeddings map[string][]float32, lambda float64, limit int) []ScoredItem {
	if len(candidates) == 0 || limit <= 0 {
		return nil
	}
	if limit > len(candidates) {
		limit = len(candidates)
	}

	maxScore := 0.0
	for _, c := range candidates {
		maxScore = max(maxScore, math.Abs(c.Score))
	}
	if maxScore == 0 {
		maxScore = 1
	}
	// A zero vector has no direction and counts as no embedding.
	embeddingOf := func(item ScoredItem) []float32 {
		if emb := embeddings[item.MediaItemID]; slices.ContainsFunc(emb, func(x float32) bool { return x != 0 }) {
			return emb
		}
		return nil
	}

	remaining := make([]int, len(candidates))
	for i := range remaining {
		remaining[i] = i
	}

	selected := make([]ScoredItem, 0, limit)
	selectedEmbeddings := make([][]float32, 0, limit)

	bestIdx := 0
	for i, ri := range remaining {
		if candidates[ri].Score > candidates[remaining[bestIdx]].Score {
			bestIdx = i
		}
	}
	first := remaining[bestIdx]
	selected = append(selected, candidates[first])
	if emb := embeddingOf(candidates[first]); len(emb) > 0 {
		selectedEmbeddings = append(selectedEmbeddings, emb)
	}
	remaining = append(remaining[:bestIdx], remaining[bestIdx+1:]...)

	for len(selected) < limit && len(remaining) > 0 {
		bestMMRIdx := -1
		bestMMRScore := math.Inf(-1)

		sims := make([]float64, len(remaining))
		var embeddedSimSum float64
		embedded := 0
		for i, ri := range remaining {
			candidateEmb := embeddingOf(candidates[ri])
			if len(candidateEmb) == 0 {
				continue
			}
			for _, selEmb := range selectedEmbeddings {
				sims[i] = max(sims[i], cosineSimilarity(candidateEmb, selEmb))
			}
			embeddedSimSum += sims[i]
			embedded++
		}
		for i, ri := range remaining {
			if len(embeddingOf(candidates[ri])) == 0 && embedded > 0 {
				sims[i] = embeddedSimSum / float64(embedded)
			}
			mmrScore := lambda*candidates[ri].Score/maxScore - (1-lambda)*sims[i]
			if mmrScore > bestMMRScore {
				bestMMRScore = mmrScore
				bestMMRIdx = i
			}
		}

		pick := remaining[bestMMRIdx]
		selected = append(selected, candidates[pick])
		if emb := embeddingOf(candidates[pick]); len(emb) > 0 {
			selectedEmbeddings = append(selectedEmbeddings, emb)
		}
		remaining = append(remaining[:bestMMRIdx], remaining[bestMMRIdx+1:]...)
	}

	return selected
}

// The incremental applyMMR picks exactly what the quadratic version picks, in
// the same order, over random pools that include tied scores, candidates
// without an embedding, nil, empty and zero embeddings, all-negative scores,
// and every lambda edge.
func TestApplyMMRMatchesQuadraticOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261003, 47))
	for trial := range 400 {
		n := 1 + rng.IntN(90)
		dims := 1 + rng.IntN(12)
		candidates := make([]ScoredItem, n)
		embeddings := make(map[string][]float32, n)
		for i := range candidates {
			id := fmt.Sprintf("item-%03d", i)
			score := rng.Float64()
			if rng.IntN(5) == 0 {
				// Coarse scores make ties common.
				score = float64(rng.IntN(4)) / 4
			}
			candidates[i] = ScoredItem{MediaItemID: id, Score: score}
			switch rng.IntN(10) {
			case 0:
				// No embedding: it takes the round's mean similarity.
			case 1:
				embeddings[id] = nil
			case 2:
				embeddings[id] = []float32{}
			case 3:
				embeddings[id] = make([]float32, dims)
			default:
				vec := make([]float32, dims)
				for d := range vec {
					vec[d] = float32(rng.NormFloat64())
				}
				if rng.IntN(8) == 0 && i > 0 {
					// A near-duplicate of an earlier vector.
					copy(vec, embeddings[candidates[rng.IntN(i)].MediaItemID])
				}
				embeddings[id] = vec
			}
		}
		switch rng.IntN(20) {
		case 0:
			// All-zero relevance takes the division-by-zero guard.
			for i := range candidates {
				candidates[i].Score = 0
			}
		case 1, 2:
			// An all-negative pool is scaled by its largest magnitude.
			for i := range candidates {
				candidates[i].Score -= 1.25
			}
		}
		lambda := []float64{0, 0.3, 0.5, 0.7, 1, rng.Float64()}[rng.IntN(6)]
		limit := rng.IntN(n + 5)

		want := applyMMRQuadratic(candidates, embeddings, lambda, limit)
		got := applyMMR(candidates, floatEmbeddings(embeddings), lambda, limit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("trial %d (n=%d limit=%d lambda=%v): applyMMR = %v, want %v", trial, n, limit, lambda, mmrItemIDs(got), mmrItemIDs(want))
		}
	}
}

func TestMMRDeferredPaddedVectors(t *testing.T) {
	// Picking b lets us defer c's comparison with a. In the next
	// round c loses as a duplicate of a. Tied d and e only beat c if
	// their fifth component counts towards their norm. Ranking the
	// entire list also compares b, c, x and y with a in one batch.
	items := []ScoredItem{
		{MediaItemID: "a", Score: 1}, {MediaItemID: "b", Score: .95},
		{MediaItemID: "c", Score: .90}, {MediaItemID: "x", Score: .10},
		{MediaItemID: "y", Score: .10}, {MediaItemID: "d", Score: .80},
		{MediaItemID: "e", Score: .80},
	}
	vectors := map[string][]float32{
		"a": {1, 0, 0, 0, 0, 0, 0, 0},
		"b": {0, 1, 0, 0, 0, 0, 0, 0},
		"c": {1, 0, 0, 0, 0, 0, 0, 0},
		"x": {-1, 0, 0, 0, 0, 0, 0, 0},
		"y": {0, -1, 0, 0, 0, 0, 0, 0},
		"d": {1, 0, 0, 0, 1, 0, 0, 0},
		"e": {1, 0, 0, 0, -1, 0, 0, 0},
	}
	encode := pgxvec.HalfVectorCodec{}.PlanEncode(nil, 0, 1, pgvector.HalfVector{})
	details := map[string]CandidateDetails{}
	for id, vec := range vectors {
		raw, err := encode.Encode(pgvector.NewHalfVector(vec), nil)
		if err != nil {
			t.Fatal(err)
		}
		v, err := decodeCandidateVector(raw)
		if err != nil {
			t.Fatal(err)
		}
		details[id] = CandidateDetails{embedding: v}
	}
	for _, limit := range []int{3, len(items)} {
		want := applyMMRQuadratic(items, vectors, .7, limit)
		got := applyMMR(items, candidateEmbeddings(details), .7, limit)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: got %v, want %v", limit, mmrItemIDs(got), mmrItemIDs(want))
		}
	}
}

func mmrItemIDs(items []ScoredItem) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.MediaItemID
	}
	return out
}

// A corrupt binary column must fail the read instead of affecting the row's
// redundancy scores. A SQL NULL is different: it takes the neutral penalty.
func TestCandidateVectorValidation(t *testing.T) {
	// [1, 0, 0, 0, 0] as halfvec. The fifth component of a longer query
	// contributes to its norm, the sixth does not. Neither contributes to
	// the dot product. pgx may reuse the input after decoding.
	row := []byte{0, 5, 0, 0, 0x3c, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	v, err := decodeCandidateVector(row)
	if err != nil {
		t.Fatal(err)
	}
	clear(row)
	query := floatVector([]float32{1, 0, 0, 0, 1, 2})
	if got, want := v.cosine(query), 1/math.Sqrt(2); got != want {
		t.Errorf("cosine with padded vector = %v, want %v", got, want)
	}

	for name, b := range map[string][]byte{
		"header":    {0, 1, 0},
		"reserved":  {0, 1, 0, 1, 0, 0},
		"length":    {0, 2, 0, 0, 0, 0},
		"nonfinite": {0, 1, 0, 0, 0x7c, 0},
	} {
		if _, err := decodeCandidateVector(b); err == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
	if _, err := decodeCandidateVector(nil); err != nil {
		t.Fatal(err)
	}
}
