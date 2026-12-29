package recommendations

import (
	"math"
	"slices"
)

type mmrCandidate struct {
	item       int
	vector     candidateVector
	similarity float64
	compared   int
}

// applyMMR re-ranks candidates using Maximal Marginal Relevance to balance
// relevance against diversity. It selects up to limit items from candidates,
// choosing each successive item to maximize:
//
//	score = λ × normalizedRelevance - (1-λ) × maxSimilarityToSelected
//
// A candidate without an embedding (no entry, or an empty one) has no
// similarity to measure, so it takes the round's typical redundancy instead:
// the mean maxSimilarityToSelected of the embedded candidates still in the
// pool. It is weighed by λ like every other candidate, so it neither jumps
// ahead of embedded titles for lack of a penalty nor sinks below them for
// carrying the worst one. Picks without an embedding raise no candidate's
// similarity.
// Candidates whose score is NaN or infinite cannot be ranked and are left out;
// pgvector's cosine distance to a zero-norm embedding is NaN.
//
// A candidate's highest similarity only increases as we add picks. Until
// its score could win a round we can defer those dot products. Each pair
// is still evaluated at most once.
func applyMMR(candidates []ScoredItem, embeddings embeddingLookup, lambda float64, limit int) []ScoredItem {
	if len(candidates) == 0 || limit <= 0 {
		return nil
	}
	remaining := make([]mmrCandidate, 0, len(candidates))
	missing, best := 0, 0
	maxScore := 0.0
	for i, c := range candidates {
		if nonFiniteScore(c) {
			continue
		}
		if len(remaining) == 0 || c.Score > candidates[remaining[best].item].Score {
			best = len(remaining)
		}
		maxScore = max(maxScore, math.Abs(c.Score))
		v := embeddings(c.MediaItemID)
		if v.norm == 0 {
			missing++
		}
		remaining = append(remaining, mmrCandidate{item: i, vector: v})
	}
	limit = min(limit, len(remaining))
	if limit == 0 {
		return nil
	}
	if maxScore == 0 {
		maxScore = 1
	}
	selected := make([]ScoredItem, 0, limit)
	rankAll := limit == len(remaining)
	var deferred []candidateVector
	if !rankAll {
		deferred = make([]candidateVector, 0, limit)
	}
	for {
		pick := remaining[best]
		selected = append(selected, candidates[pick.item])
		if len(selected) == limit {
			return selected
		}
		remaining = slices.Delete(remaining, best, best+1)
		switch {
		case pick.vector.norm == 0:
			missing--
		case rankAll || missing > 0:
			// Full rankings need every pair. A missing vector also needs
			// exact scores to take their mean. Batch these comparisons.
			updateAllSimilarities(remaining, pick.vector)
		default:
			// No candidates join the pool after ranking starts. Once
			// all remaining titles have vectors we can defer updates
			// for the rest of this ranking.
			deferred = append(deferred, pick.vector)
		}

		// Until the last unembedded title leaves the pool its neutral
		// penalty needs every embedded candidate's exact similarity.
		neutral := 0.0
		if missing > 0 && missing < len(remaining) {
			for i := range remaining {
				c := &remaining[i]
				if c.vector.norm != 0 {
					neutral += c.similarity
				}
			}
			neutral /= float64(len(remaining) - missing)
		}
		best = 0
		highest := math.Inf(-1)
		for i := range remaining {
			c := &remaining[i]
			relevance := lambda * candidates[c.item].Score / maxScore
			sim := neutral
			if c.vector.norm != 0 {
				// Equality cannot displace the earlier candidate. For
				// lambda above 1 similarity would be a reward.
				if lambda <= 1 && relevance-(1-lambda)*c.similarity <= highest {
					continue
				}
				for _, v := range deferred[c.compared:] {
					c.observe(c.vector.cosine(v))
				}
				c.compared = len(deferred)
				sim = c.similarity
			}
			score := relevance - (1-lambda)*sim
			if score > highest {
				highest, best = score, i
			}
		}
	}
}

func (c *mmrCandidate) observe(sim float64) {
	if sim > c.similarity {
		c.similarity = sim
	}
}

func updateAllSimilarities(remaining []mmrCandidate, pick candidateVector) {
	// Missing or differently sized vectors need not split a batch.
	// Keep the candidate order for the mean and the next pick.
	var batch [4]int
	n := 0
	for i := range remaining {
		c := &remaining[i]
		if c.vector.norm == 0 {
			continue
		}
		if !pick.batchable(c.vector) {
			c.observe(c.vector.cosine(pick))
			continue
		}
		batch[n] = i
		n++
		if n == len(batch) {
			dots := pick.dots4(remaining[batch[0]].vector, remaining[batch[1]].vector,
				remaining[batch[2]].vector, remaining[batch[3]].vector)
			for j, dot := range dots {
				item := &remaining[batch[j]]
				item.observe(dot / (item.vector.norm * pick.norm))
			}
			n = 0
		}
	}
	for _, i := range batch[:n] {
		c := &remaining[i]
		c.observe(c.vector.cosine(pick))
	}
}

// nonFiniteScore reports whether item's Score is NaN or infinite. NaN fails
// every comparison, so MMR can neither scale relevance by it nor pick it.
func nonFiniteScore(item ScoredItem) bool {
	return math.IsNaN(item.Score) || math.IsInf(item.Score, 0)
}

// servedGenreShare is the largest share of the served window one genre may
// hold while the row has items of other genres to offer.
const servedGenreShare = 0.5

// applyGenreCap reorders a row ranked by MMR to keep any one genre to
// servedGenreShare of its served window, its first ServedRowSize positions or
// the whole row when shorter. It is greedy and keeps relevance order: it walks
// the row in order, an item enters the window only if none of its genres
// already holds that many places there, and the items it passes over fill the
// window's remaining places, in order, when the row runs out of others. It
// never revisits a title it let in, so with multi-genre titles a genre can
// exceed the share even when another choice of titles would meet it; the
// higher-ranked titles win. Everything after the window keeps its order, and
// no item is removed. Items without genre data are never counted.
func applyGenreCap(items []ScoredItem, genres map[string][]string) []ScoredItem {
	window := min(len(items), ServedRowSize)
	maxPerGenre := max(1, int(servedGenreShare*float64(window)))
	counts := make(map[string]int)
	out := make([]ScoredItem, 0, len(items))
	var skipped []ScoredItem
	next := 0
	for ; next < len(items) && len(out) < window; next++ {
		item := items[next]
		itemGenres := distinctStrings(genres[item.MediaItemID])
		if slices.ContainsFunc(itemGenres, func(g string) bool { return counts[g] >= maxPerGenre }) {
			skipped = append(skipped, item)
			continue
		}
		for _, g := range itemGenres {
			counts[g]++
		}
		out = append(out, item)
	}
	// The skipped items fill the window first, then precede the untouched
	// rest, which they came before.
	out = append(out, skipped...)
	return append(out, items[next:]...)
}

// distinctStrings returns values without blanks and repeats.
func distinctStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// cosineSimilarity computes the cosine similarity between two float32 vectors.
// Returns 0 if either vector is nil or empty.
func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}

	n := len(a)
	if len(b) < n {
		n = len(b)
	}

	var dot, normA, normB float64
	for i := 0; i < n; i++ {
		ai := float64(a[i])
		bi := float64(b[i])
		dot += ai * bi
		normA += ai * ai
		normB += bi * bi
	}

	if normA == 0 || normB == 0 {
		return 0
	}

	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
