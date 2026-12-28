package recommendations

import (
	"container/heap"
	"context"
	"slices"
	"sort"
	"strings"
)

// Default co-watch matrix parameters.
const (
	DefaultMinWatchers       = 5
	DefaultMinShared         = 3
	DefaultTopN              = 50
	DefaultMaxWatchesPerUser = 500
)

// cowatchPairs computes the co-watch matrix of watchers. Books are compared with
// books alone, and movies and series with each other: a list of similar titles
// never mixes the two, so a neighbor of the other kind would only take the place of
// one that the list can show.
func cowatchPairs(ctx context.Context, watchers ItemWatchers, minWatchers, minShared, topN int) ([]CowatchPair, error) {
	titles, err := computeCowatchMatrix(ctx, watchers.Titles, minWatchers, minShared, topN)
	if err != nil {
		return nil, err
	}
	books, err := computeCowatchMatrix(ctx, watchers.Books, minWatchers, minShared, topN)
	if err != nil {
		return nil, err
	}
	return append(titles, books...), nil
}

// computeCowatchMatrix builds a co-watch similarity matrix from per-item watcher
// lists. Watchers are profile identities, "userID:profileID". For every pair
// of items that each have at least minWatchers viewers, it computes the
// Jaccard similarity of their watcher sets. Pairs whose shared watchers come
// from fewer than minShared accounts are discarded: the profiles of one
// household would otherwise make a pair that reveals what that household
// watches to every other account. For each item only the topN
// most similar neighbors (by Jaccard score, then similar item ID) are
// retained, and only those are held while scanning. It stops with ctx's error
// when ctx ends.
func computeCowatchMatrix(ctx context.Context, watchers map[string][]string, minWatchers, minShared, topN int) ([]CowatchPair, error) {
	if topN <= 0 {
		return nil, nil
	}

	// Collect item IDs that meet the minimum-watchers threshold.
	eligible := make([]string, 0, len(watchers))
	for itemID, users := range watchers {
		if len(users) >= minWatchers {
			eligible = append(eligible, itemID)
		}
	}

	// Sort for deterministic iteration order.
	sort.Strings(eligible)

	// Pre-build watcher sets for O(1) membership tests.
	watcherSets := make(map[string]map[string]struct{}, len(eligible))
	for _, itemID := range eligible {
		set := make(map[string]struct{}, len(watchers[itemID]))
		for _, uid := range watchers[itemID] {
			set[uid] = struct{}{}
		}
		watcherSets[itemID] = set
	}

	// Per-item best neighbors, keyed by itemID.
	neighbors := make(map[string]*cowatchNeighbors, len(eligible))
	keep := func(itemID string, n cowatchNeighbor) {
		kept := neighbors[itemID]
		if kept == nil {
			kept = &cowatchNeighbors{}
			neighbors[itemID] = kept
		}
		kept.offer(n, topN)
	}

	// sharedAccounts collects the accounts of one pair's shared watchers.
	sharedAccounts := make(map[string]struct{})

	// Compare every pair once (i < j), then record from both sides.
	for i := 0; i < len(eligible); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		a := eligible[i]
		setA := watcherSets[a]

		for j := i + 1; j < len(eligible); j++ {
			b := eligible[j]
			setB := watcherSets[b]

			// Count intersection.
			shared := 0
			// Iterate over the smaller set for efficiency.
			small, big := setA, setB
			if len(setA) > len(setB) {
				small, big = setB, setA
			}
			clear(sharedAccounts)
			for uid := range small {
				if _, ok := big[uid]; ok {
					shared++
					sharedAccounts[watcherAccount(uid)] = struct{}{}
				}
			}

			if len(sharedAccounts) < minShared {
				continue
			}

			union := len(setA) + len(setB) - shared
			if union == 0 {
				continue
			}
			jaccard := float64(shared) / float64(union)

			keep(a, cowatchNeighbor{similarID: b, score: jaccard, shared: shared})
			keep(b, cowatchNeighbor{similarID: a, score: jaccard, shared: shared})
		}
	}

	// Emit each item's neighbors best first.
	var result []CowatchPair
	for _, itemID := range eligible {
		kept := neighbors[itemID]
		if kept == nil {
			continue
		}
		nbrs := *kept
		sort.Slice(nbrs, func(i, j int) bool { return nbrs[i].ranksAbove(nbrs[j]) })
		for _, n := range nbrs {
			result = append(result, CowatchPair{
				ItemID:        itemID,
				SimilarItemID: n.similarID,
				JaccardScore:  n.score,
				CowatchCount:  n.shared,
			})
		}
	}

	return result, nil
}

// watcherAccount returns the account part of a "userID:profileID" watcher.
func watcherAccount(watcher string) string {
	account, _, _ := strings.Cut(watcher, ":")
	return account
}

// cowatchNeighbor is one co-watched item and its similarity to another.
type cowatchNeighbor struct {
	similarID string
	score     float64
	shared    int
}

// ranksAbove orders neighbors by Jaccard score, highest first, then by
// similar item ID. An item sees each neighbor once, so the order is total.
func (n cowatchNeighbor) ranksAbove(other cowatchNeighbor) bool {
	if n.score != other.score {
		return n.score > other.score
	}
	return n.similarID < other.similarID
}

// cowatchNeighbors keeps an item's best neighbors as a heap whose root is
// the lowest-ranked one kept, so a better neighbor replaces it in O(log n).
type cowatchNeighbors []cowatchNeighbor

func (h cowatchNeighbors) Len() int           { return len(h) }
func (h cowatchNeighbors) Less(i, j int) bool { return h[j].ranksAbove(h[i]) }
func (h cowatchNeighbors) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *cowatchNeighbors) Push(x any) {
	if n, ok := x.(cowatchNeighbor); ok {
		*h = append(*h, n)
	}
}
func (h *cowatchNeighbors) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

// offer keeps n if fewer than limit neighbors are kept or n ranks above the
// lowest kept one, which it then replaces.
func (h *cowatchNeighbors) offer(n cowatchNeighbor, limit int) {
	if h.Len() < limit {
		heap.Push(h, n)
		return
	}
	if n.ranksAbove((*h)[0]) {
		(*h)[0] = n
		heap.Fix(h, 0)
	}
}

// blendScores merges embedding-based item scores with co-watch Jaccard scores
// using the given weights (typically 0.7 embedding, 0.3 co-watch). Items that
// appear in only one source still surface with their single weighted score;
// callers first give co-watch neighbors the embedding search missed their
// real similarity with withCowatchSimilarity, so only a neighbor without an
// embedding is left with its co-watch share alone. The result is sorted by
// blended score descending.
func blendScores(embeddingItems []ScoredItem, cowatchItems map[string]float64, embeddingWeight, cowatchWeight float64) []ScoredItem {
	blended := make(map[string]ScoredItem, len(embeddingItems)+len(cowatchItems))

	// Start with embedding items.
	for _, item := range embeddingItems {
		score := embeddingWeight * item.Score
		if jaccardScore, ok := cowatchItems[item.MediaItemID]; ok {
			score += cowatchWeight * jaccardScore
		}
		blended[item.MediaItemID] = ScoredItem{
			MediaItemID: item.MediaItemID,
			Score:       score,
			Reason:      item.Reason,
		}
	}

	// Add co-watch-only items that were not in the embedding set.
	for itemID, jaccardScore := range cowatchItems {
		if _, exists := blended[itemID]; exists {
			continue
		}
		blended[itemID] = ScoredItem{
			MediaItemID: itemID,
			Score:       cowatchWeight * jaccardScore,
			Reason:      "cowatch",
		}
	}

	// Flatten to a slice and sort by score descending.
	result := make([]ScoredItem, 0, len(blended))
	for _, item := range blended {
		result = append(result, item)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].Score != result[j].Score {
			return result[i].Score > result[j].Score
		}
		return result[i].MediaItemID < result[j].MediaItemID
	})

	return result
}

// withCowatchSimilarity returns embCandidates followed by each co-watch
// neighbor they lack that has an embedding, scored by its cosine similarity
// to source like the embedding search's candidates. A neighbor falls outside
// the search when it is farther than its limit, yet it is still that close
// to the source; without this, blendScores would give it the co-watch share
// alone and rank it below every embedding candidate however often the two
// are watched together. A neighbor without an embedding, or with a zero
// vector, is left out here and keeps its co-watch score.
func withCowatchSimilarity(embCandidates []ScoredItem, cowatch map[string]float64, source []float32, embeddings embeddingLookup) []ScoredItem {
	found := make(map[string]struct{}, len(embCandidates))
	for _, item := range embCandidates {
		found[item.MediaItemID] = struct{}{}
	}
	out := slices.Clip(embCandidates)
	query := floatVector(source)
	for id := range cowatch {
		if _, ok := found[id]; ok {
			continue
		}
		if emb := embeddings(id); emb.norm != 0 {
			out = append(out, ScoredItem{MediaItemID: id, Score: emb.cosine(query), Reason: "cowatch"})
		}
	}
	return out
}
