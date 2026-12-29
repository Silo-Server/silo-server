package recommendations

import (
	"context"
	"math"
	"slices"
)

// Before MMR, a candidate's score is nudged by what its embedding does not
// say. Every nudge is scale-free: it is measured in the pool's own spread of
// scores, which varies several-fold between embedding models, so one set of
// weights fits any model. Signals are compared only within one media type,
// because series rate higher than movies and are voted on less. The weights
// were chosen with silo-embedbench, which replays this package over MovieLens
// histories.
const (
	// qualityPriorWeight is how far one standard deviation of rating moves a
	// title, in standard deviations of the pool's scores. Raising it finds
	// more of what profiles go on to like, but nearly all of that is popular
	// titles, and it pushes profiles away from genres that rate low.
	qualityPriorWeight = 0.5
	// voteWeight is the same for the logarithm of the vote count. A row
	// ranked by it alone would only be more popular.
	voteWeight = 0.2
	// creditWeight, for each of director, cast and writers, and keywordWeight
	// are the same for how well a title's terms match the profile's (see
	// tasteTerms).
	creditWeight  = 0.2
	keywordWeight = 0.3
	// maxSignalZ bounds one signal, so a lone match in a pool cannot decide
	// the row.
	maxSignalZ = 5
	// qualityMinRated is the fewest candidates of a media type with a signal
	// it takes to standardize it.
	qualityMinRated = 10
	// qualityMinSmallPool is the smallest cluster or Because You Watched pool
	// the nudges apply to; smaller pools give noisy statistics.
	qualityMinSmallPool = 30
)

// signalNudges adds nudges to a pool's scores.
type signalNudges struct {
	pool       []ScoredItem // the scores so far
	mediaTypes map[string]string
	scoreSD    float64 // of the pool's scores before any nudge
}

func newSignalNudges(pool []ScoredItem, details map[string]CandidateDetails) signalNudges {
	return signalNudges{slices.Clone(pool), candidateMediaTypes(details), scoreSD(pool)}
}

// add moves each candidate's score by
//
//	weight × sd(scores) × clamp(z, −maxZ, maxZ)
//
// where z is its value standardized among the pool's candidates of the same
// media type that have one. A candidate without a value, or of a type with
// fewer than qualityMinRated values or no spread in them, keeps its score.
func (n signalNudges) add(weight, maxZ float64, value func(id string) (float64, bool)) {
	byType := make(map[string][]float64)
	for _, c := range n.pool {
		if v, ok := value(c.MediaItemID); ok {
			mediaType := n.mediaTypes[c.MediaItemID]
			byType[mediaType] = append(byType[mediaType], v)
		}
	}
	type stats struct{ mean, sd float64 }
	typeStats := make(map[string]stats, len(byType))
	for mediaType, values := range byType {
		// Equal values are tested as such: rounding can leave them a tiny
		// spread, which would score every one of them as far from the mean.
		if len(values) < qualityMinRated || slices.Min(values) == slices.Max(values) {
			continue
		}
		if mean, sd := meanSD(values); sd > 0 {
			typeStats[mediaType] = stats{mean, sd}
		}
	}
	for i, c := range n.pool {
		s, ok := typeStats[n.mediaTypes[c.MediaItemID]]
		if !ok {
			continue
		}
		if v, ok := value(c.MediaItemID); ok {
			n.pool[i].Score += weight * n.scoreSD * max(-maxZ, min(maxZ, (v-s.mean)/s.sd))
		}
	}
}

// scoreSD is the standard deviation of a pool's scores, less any that cannot
// be ranked (see nonFiniteScore), which would leave the whole pool unranked.
func scoreSD(pool []ScoredItem) float64 {
	scores := make([]float64, 0, len(pool))
	for _, c := range pool {
		if !nonFiniteScore(c) {
			scores = append(scores, c.Score)
		}
	}
	_, sd := meanSD(scores)
	return sd
}

// meanSD returns the mean and population standard deviation of values.
func meanSD(values []float64) (mean, sd float64) {
	if len(values) == 0 {
		return 0, 0
	}
	for _, v := range values {
		mean += v
	}
	mean /= float64(len(values))
	for _, v := range values {
		sd += (v - mean) * (v - mean)
	}
	return mean, math.Sqrt(sd / float64(len(values)))
}

// rating is a candidate's quality rating, if it has one.
func rating(details map[string]CandidateDetails) func(id string) (float64, bool) {
	return func(id string) (float64, bool) {
		if d := details[id]; d.Quality != nil {
			return *d.Quality, true
		}
		return 0, false
	}
}

// withQualityPrior lets a title's public rating break near-ties in
// similarity, by at most qualityPriorWeight standard deviations, in a pool of
// at least minPool candidates. The candidates keep their order. Lists built
// around one title use it alone; the rows built from a profile's taste weigh
// more (see rowBuilder.withSignals).
func withQualityPrior(pool []ScoredItem, details map[string]CandidateDetails, minPool int) []ScoredItem {
	if len(pool) == 0 || len(pool) < minPool {
		return pool
	}
	nudges := newSignalNudges(pool, details)
	nudges.add(qualityPriorWeight, 1, rating(details))
	return nudges.pool
}

// withSignals nudges each candidate of a pool of at least minPool by its
// rating, how many people voted on it, and how well its credits and keywords
// match the profile's. Score is then a relevance score, not a raw cosine. The
// candidates keep their order.
func (b rowBuilder) withSignals(ctx context.Context, pool []ScoredItem, details map[string]CandidateDetails, minPool int) ([]ScoredItem, error) {
	if len(pool) == 0 || len(pool) < minPool {
		return pool, nil
	}
	ids := make([]string, len(pool))
	for i, c := range pool {
		ids[i] = c.MediaItemID
	}
	titles, err := b.store.readTitleTerms(ctx, ids)
	if err != nil {
		return nil, err
	}
	nudges := newSignalNudges(pool, details)
	nudges.add(qualityPriorWeight, maxSignalZ, rating(details))
	nudges.add(voteWeight, maxSignalZ, func(id string) (float64, bool) {
		if votes := titles[id].votes; votes != nil {
			return math.Log1p(float64(max(0, *votes))), true
		}
		return 0, false
	})
	for field := range termFieldCount {
		weight := creditWeight
		if field == fieldKeyword {
			weight = keywordWeight
		}
		nudges.add(weight, maxSignalZ, func(id string) (float64, bool) { return b.terms.match(field, titles[id]), true })
	}
	return nudges.pool, nil
}
