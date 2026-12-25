package recommendations

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

type canonicalContentKind string

const (
	canonicalKindMovie   canonicalContentKind = "movie"
	canonicalKindSeries  canonicalContentKind = "series"
	canonicalKindSeason  canonicalContentKind = "season"
	canonicalKindEpisode canonicalContentKind = "episode"
	canonicalKindBook    canonicalContentKind = "book"
)

const (
	maxSeasonSampleCount       = 10
	maxSeasonContributionShare = 0.35
)

// lowProgressThreshold is the progress below which a title left unfinished
// counts as abandoned, once it is older than abandonedProgressAge.
const lowProgressThreshold = 0.15

// abandonedProgressAge is how long a low-progress title must go untouched
// before it counts against the profile's taste. A title paused early tonight
// is more likely being watched than abandoned.
const abandonedProgressAge = 14 * 24 * time.Hour

// signalRedateAge is how much newer a write must make an item's progress for
// the date alone to count as a signal change (see ProgressChangesSignals).
// Smaller shifts reach the profile with the nightly taste job.
const signalRedateAge = 24 * time.Hour

// A series that has gone quiet for longer than seriesInactiveAge counts in
// proportion to how many of its episodes were watched with a positive weight:
// in full from seriesDepthEpisodes episodes, and at least seriesDepthFloor.
// A pilot or a show dropped after an episode or two was sampled, not liked.
// A series still being watched is not scaled, so a show started last night
// counts like a movie watched last night.
const (
	seriesInactiveAge   = 30 * 24 * time.Hour
	seriesDepthEpisodes = 5
	seriesDepthFloor    = 0.25
)

type canonicalContentRef struct {
	Kind         canonicalContentKind
	CanonicalID  string
	SeriesID     string
	SeasonNumber int
	HasSeason    bool
}

func (r canonicalContentRef) isCanonicalTasteItem() bool {
	return r.Kind == canonicalKindMovie || r.Kind == canonicalKindSeries || r.Kind == canonicalKindBook
}

func (r canonicalContentRef) seasonKey() string {
	if !r.HasSeason || r.SeriesID == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", r.SeriesID, r.SeasonNumber)
}

type canonicalWeightComponents struct {
	Rating         *int
	ExplicitWeight float64
	ImplicitWeight float64
	IntentWeight   float64
	Favorited      bool
	// NotInterested marks a title the profile marked Not interested: it
	// leaves the taste vector whatever else the profile did with it.
	NotInterested bool
	Genres        []string
}

// countsTowardLevel reports whether a title counts toward the profile's
// cold-start level: it was rated, favorited, or watched with a positive
// weight. A title that is only on the watchlist does not. Its weight is a
// small intent signal, and the watchlist stays recommendable, so a profile of
// a few watchlist adds would otherwise open on a row of its own watchlist.
func (s *canonicalWeightComponents) countsTowardLevel() bool {
	return s.Rating != nil || s.Favorited || s.ImplicitWeight > 0
}

type rawImplicitSignal struct {
	Ref       canonicalContentRef
	Weight    float64
	Timestamp time.Time
	Completed bool
}

type seasonAggregate struct {
	Score        float64
	SampleCount  int
	LastSignalAt time.Time
}

// allFavorites returns every favorite of the profile, newest first.
func allFavorites(ctx context.Context, store userstore.UserStore, profileID string) ([]userstore.Favorite, error) {
	return walkListPages(func(after *userstore.ListKey) ([]userstore.Favorite, error) {
		return store.ListFavoritesPage(ctx, profileID, after, signalPageSize)
	}, func(f userstore.Favorite) userstore.ListKey {
		return userstore.ListKey{AddedAt: f.AddedAt, MediaItemID: f.MediaItemID}
	})
}

// allWatchlist returns every watchlist entry of the profile, newest first.
func allWatchlist(ctx context.Context, store userstore.UserStore, profileID string) ([]userstore.WatchlistEntry, error) {
	return walkListPages(func(after *userstore.ListKey) ([]userstore.WatchlistEntry, error) {
		return store.ListWatchlistPage(ctx, profileID, after, signalPageSize)
	}, func(w userstore.WatchlistEntry) userstore.ListKey {
		return userstore.ListKey{AddedAt: w.AddedAt, MediaItemID: w.MediaItemID}
	})
}

// walkListPages reads a keyset-paged list to its end, signalPageSize rows a
// page: page reads the rows after a key, key gives a row's key.
func walkListPages[E any](page func(after *userstore.ListKey) ([]E, error), key func(E) userstore.ListKey) ([]E, error) {
	var all []E
	var after *userstore.ListKey
	for {
		rows, err := page(after)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < signalPageSize {
			return all, nil
		}
		last := key(rows[len(rows)-1])
		after = &last
	}
}

func parseSignalTime(raw string, fallback time.Time) time.Time {
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed
	}
	return fallback
}

// implicitWatchWeight returns the taste weight of one progress row at now,
// and false when the row carries none. Progress below lowProgressThreshold is
// negative only once the row is older than abandonedProgressAge; a row with no
// timestamp counts as recent, as it does for time decay.
func implicitWatchWeight(wp WatchProgressRow, now time.Time) (float64, bool) {
	var progressPct float64
	if wp.Completed {
		progressPct = 1.0
	} else if wp.DurationSeconds > 0 && wp.PositionSeconds > 0 {
		progressPct = wp.PositionSeconds / wp.DurationSeconds
	} else {
		// No position and not watched: a cleared resume position or a play that
		// never got going, which says nothing either way.
		return 0, false
	}

	switch {
	case progressPct >= 0.9:
		return WeightWatchHigh, true
	case progressPct >= 0.5:
		return WeightWatchMed, true
	case progressPct < lowProgressThreshold:
		if wp.UpdatedAt.IsZero() || now.Sub(wp.UpdatedAt) < abandonedProgressAge {
			return 0, false
		}
		return WeightWatchLow, true
	default:
		return 0, false
	}
}

// ProgressChangesSignals reports whether a write that took an item's watch
// progress from before to after can change the profile's recommendations: the
// item now weighs differently, became completed, or carries a weight whose
// date moved by over signalRedateAge, as when an old favorite is watched
// again. Decay, series activity and the Because You Watched anchors go by that
// date. A player that saves its position every few seconds changes none of
// these with most saves. before is empty for an item without progress.
func ProgressChangesSignals(before, after userstore.WatchProgress, now time.Time) bool {
	prior, next := watchProgressRow(before), watchProgressRow(after)
	priorWeight, _ := implicitWatchWeight(prior, now)
	weight, weighs := implicitWatchWeight(next, now)
	return weight != priorWeight || next.Completed != prior.Completed ||
		(weighs && next.UpdatedAt.Sub(prior.UpdatedAt) > signalRedateAge)
}

func combineCanonicalWeight(rating *int, explicitWeight, implicitWeight, intentWeight float64) float64 {
	if rating == nil {
		return implicitWeight + intentWeight
	}

	switch {
	case *rating >= 4:
		total := explicitWeight + implicitWeight + intentWeight
		if total < 0 {
			return 0
		}
		return total
	case *rating == 3:
		// "Meh" halves what watching and intent say, so a 3-star completion
		// weighs less than an unrated one; the rating adds nothing itself.
		return 0.5 * (implicitWeight + intentWeight)
	default:
		total := explicitWeight
		if implicitWeight < 0 {
			total += implicitWeight
		}
		return total
	}
}

// aggregateSeriesImplicitScore combines a series' season scores into its
// implicit weight. Recent, well-sampled seasons get larger shares of the mean,
// and the mean decays once by the series' most recent signal, as a movie
// decays by its last watch. Decay inside the shares alone cancels out, since
// the shares always sum to 1. A positive score of a series inactive for
// longer than seriesInactiveAge is scaled by seriesDepth(positiveEpisodes);
// a negative one is not, so a dislike keeps its weight.
func aggregateSeriesImplicitScore(seasons []seasonAggregate, positiveEpisodes int, now time.Time, halfLife float64) float64 {
	if len(seasons) == 0 {
		return 0
	}

	rawWeights := make([]float64, len(seasons))
	var latest time.Time
	for i, season := range seasons {
		sampleCount := season.SampleCount
		if sampleCount <= 0 {
			continue
		}
		if sampleCount > maxSeasonSampleCount {
			sampleCount = maxSeasonSampleCount
		}
		lastSignalAt := season.LastSignalAt
		if lastSignalAt.IsZero() {
			lastSignalAt = now
		}
		if lastSignalAt.After(latest) {
			latest = lastSignalAt
		}
		rawWeights[i] = float64(sampleCount) * timeDecay(lastSignalAt, now, halfLife)
	}
	if latest.IsZero() {
		return 0
	}

	shares := cappedNormalizedWeights(rawWeights, maxSeasonContributionShare)
	score := 0.0
	for i, share := range shares {
		score += share * seasons[i].Score
	}
	score *= timeDecay(latest, now, halfLife)
	if score > 0 && now.Sub(latest) > seriesInactiveAge {
		score *= seriesDepth(positiveEpisodes)
	}
	return score
}

// seriesDepth is the share of its weight an inactive series keeps for
// positiveEpisodes episodes watched with a positive weight.
func seriesDepth(positiveEpisodes int) float64 {
	return min(1, max(seriesDepthFloor, float64(positiveEpisodes)/seriesDepthEpisodes))
}

func cappedNormalizedWeights(rawWeights []float64, cap float64) []float64 {
	shares := make([]float64, len(rawWeights))

	total := 0.0
	positiveCount := 0
	for _, weight := range rawWeights {
		if weight <= 0 {
			continue
		}
		total += weight
		positiveCount++
	}
	if total == 0 {
		return shares
	}
	if cap <= 0 || float64(positiveCount)*cap < 1 {
		for i, weight := range rawWeights {
			if weight > 0 {
				shares[i] = weight / total
			}
		}
		return shares
	}

	remaining := make([]int, 0, positiveCount)
	for i, weight := range rawWeights {
		if weight > 0 {
			remaining = append(remaining, i)
		}
	}

	remainingShare := 1.0
	for len(remaining) > 0 {
		remainingRaw := 0.0
		for _, idx := range remaining {
			remainingRaw += rawWeights[idx]
		}
		if remainingRaw == 0 {
			return shares
		}

		nextRemaining := make([]int, 0, len(remaining))
		cappedAny := false
		for _, idx := range remaining {
			proposed := remainingShare * rawWeights[idx] / remainingRaw
			if proposed > cap {
				shares[idx] = cap
				remainingShare -= cap
				cappedAny = true
				continue
			}
			nextRemaining = append(nextRemaining, idx)
		}

		if !cappedAny {
			for _, idx := range remaining {
				shares[idx] = remainingShare * rawWeights[idx] / remainingRaw
			}
			return shares
		}

		remaining = nextRemaining
		if remainingShare <= 0 {
			return shares
		}
	}

	return shares
}

// implicitSignalBuilder folds a profile's watches into what they say about
// each canonical title.
type implicitSignalBuilder struct {
	now      time.Time
	halfLife float64

	// pending holds, by source ID, what the profile's ebooks and rewatches say
	// until the item's watch progress joins it or finish takes it alone.
	pending map[string]*rawImplicitSignal
	// strongest is each title's strongest watch, and rewatched the titles
	// watched again, for the signal counts.
	strongest map[string]float64
	rewatched map[string]struct{}

	signals          map[string]float64
	completed        map[string]struct{}
	series           map[string]map[string]*seasonBuilder
	positiveEpisodes map[string]int
	// editions is the edition of each book that the profile used last.
	editions map[string]usedEdition
}

type usedEdition struct {
	id string
	at time.Time
}

type seasonBuilder struct {
	sumWeight    float64
	sampleCount  int
	lastSignalAt time.Time
}

// newImplicitSignalBuilder starts from the profile's ebook progress and
// rewatches, with refs for both.
func newImplicitSignalBuilder(ebooks []WatchProgressRow, rewatches []RewatchCount, refs map[string]canonicalContentRef, now time.Time, halfLife float64) *implicitSignalBuilder {
	b := &implicitSignalBuilder{
		now: now, halfLife: halfLife,
		pending:          make(map[string]*rawImplicitSignal, len(ebooks)+len(rewatches)),
		strongest:        make(map[string]float64),
		rewatched:        make(map[string]struct{}),
		signals:          make(map[string]float64),
		completed:        make(map[string]struct{}),
		series:           make(map[string]map[string]*seasonBuilder),
		positiveEpisodes: make(map[string]int),
		editions:         make(map[string]usedEdition),
	}
	pending := func(sourceID string, ref canonicalContentRef) *rawImplicitSignal {
		signal := b.pending[sourceID]
		if signal == nil {
			signal = &rawImplicitSignal{Ref: ref}
			b.pending[sourceID] = signal
		}
		return signal
	}
	for _, wp := range ebooks {
		if weight, ok := b.watchWeight(wp, refs[wp.MediaItemID]); ok {
			pending(wp.MediaItemID, refs[wp.MediaItemID]).addWatch(wp, weight)
		}
	}
	for _, rc := range rewatches {
		ref := refs[rc.MediaItemID]
		if rc.Count < 2 || ref.CanonicalID == "" {
			continue
		}
		b.rewatched[ref.CanonicalID] = struct{}{}
		signal := pending(rc.MediaItemID, ref)
		signal.Weight += WeightRewatch
		lastWatchedAt := rc.LastWatchedAt
		if lastWatchedAt.IsZero() {
			lastWatchedAt = now
		}
		if lastWatchedAt.After(signal.Timestamp) {
			signal.Timestamp = lastWatchedAt
		}
		b.useEdition(rc.MediaItemID, ref, lastWatchedAt)
	}
	return b
}

// useEdition notes that the profile used the item id at the given time, if it is
// an edition of a book.
func (b *implicitSignalBuilder) useEdition(id string, ref canonicalContentRef, at time.Time) {
	if ref.Kind != canonicalKindBook || id == ref.CanonicalID {
		return
	}
	if last, used := b.editions[ref.CanonicalID]; !used || at.After(last.at) {
		b.editions[ref.CanonicalID] = usedEdition{id: id, at: at}
	}
}

// watchWeight is a watch's weight, and false when it says nothing or its item
// is gone. It records the title's strongest watch and a book's edition.
func (b *implicitSignalBuilder) watchWeight(wp WatchProgressRow, ref canonicalContentRef) (float64, bool) {
	if ref.CanonicalID == "" {
		return 0, false
	}
	weight, ok := implicitWatchWeight(wp, b.now)
	if !ok {
		return 0, false
	}
	if best, seen := b.strongest[ref.CanonicalID]; !seen || weight > best {
		b.strongest[ref.CanonicalID] = weight
	}
	b.useEdition(wp.MediaItemID, ref, wp.UpdatedAt)
	return weight, true
}

func (s *rawImplicitSignal) addWatch(wp WatchProgressRow, weight float64) {
	s.Weight += weight
	s.Completed = s.Completed || wp.Completed
	if wp.UpdatedAt.After(s.Timestamp) {
		s.Timestamp = wp.UpdatedAt
	}
}

// addProgress folds in an item's one watch progress row. The zero ref is an
// item the catalog no longer has.
func (b *implicitSignalBuilder) addProgress(wp WatchProgressRow, ref canonicalContentRef) {
	weight, ok := b.watchWeight(wp, ref)
	if !ok {
		return
	}
	signal := b.pending[wp.MediaItemID]
	if signal == nil {
		signal = &rawImplicitSignal{Ref: ref}
	} else {
		delete(b.pending, wp.MediaItemID)
	}
	signal.addWatch(wp, weight)
	b.fold(signal)
}

// fold adds a source item's whole signal to its title, or to its season when
// it is part of a series.
func (b *implicitSignalBuilder) fold(signal *rawImplicitSignal) {
	if signal.Weight == 0 || signal.Ref.CanonicalID == "" {
		return
	}

	timestamp := signal.Timestamp
	if timestamp.IsZero() {
		timestamp = b.now
	}

	if signal.Completed {
		b.completed[signal.Ref.CanonicalID] = struct{}{}
	}

	switch signal.Ref.Kind {
	case canonicalKindEpisode, canonicalKindSeason:
		seasonKey := signal.Ref.seasonKey()
		if seasonKey == "" {
			return
		}
		bySeason := b.series[signal.Ref.CanonicalID]
		if bySeason == nil {
			bySeason = make(map[string]*seasonBuilder)
			b.series[signal.Ref.CanonicalID] = bySeason
		}
		builder := bySeason[seasonKey]
		if builder == nil {
			builder = &seasonBuilder{}
			bySeason[seasonKey] = builder
		}
		builder.sumWeight += signal.Weight
		builder.sampleCount++
		if signal.Ref.Kind == canonicalKindEpisode && signal.Weight > 0 {
			b.positiveEpisodes[signal.Ref.CanonicalID]++
		}
		if timestamp.After(builder.lastSignalAt) {
			builder.lastSignalAt = timestamp
		}
	case canonicalKindMovie, canonicalKindSeries:
		b.signals[signal.Ref.CanonicalID] += signal.Weight * timeDecay(timestamp, b.now, b.halfLife)
	case canonicalKindBook:
		// Reader progress rows carry progress as position with duration 1, so a
		// finished book weighs what a finished movie does. Of several editions
		// the one that says most in the book's favor counts: a book both heard
		// and read is one book, and leaving the ebook for the audiobook is not
		// leaving the book.
		weight := signal.Weight * timeDecay(timestamp, b.now, b.halfLife)
		if best, seen := b.signals[signal.Ref.CanonicalID]; !seen || weight > best {
			b.signals[signal.Ref.CanonicalID] = weight
		}
	}
}

// finish returns each title's implicit weight and the titles completed, and
// adds the watch and rewatch signal counts to counts, once per canonical
// title: a series counts as one title however many of its episodes were
// watched, in the bucket of its strongest watch.
func (b *implicitSignalBuilder) finish(counts map[string]int) (map[string]float64, map[string]struct{}) {
	for _, signal := range b.pending {
		b.fold(signal)
	}
	b.pending = nil

	for _, weight := range b.strongest {
		switch weight {
		case WeightWatchHigh:
			counts["watch_high"]++
		case WeightWatchMed:
			counts["watch_med"]++
		case WeightWatchLow:
			counts[signalKindWatchLow]++
		}
	}
	if len(b.rewatched) > 0 {
		counts["rewatch"] += len(b.rewatched)
	}

	for canonicalID, bySeason := range b.series {
		seasons := make([]seasonAggregate, 0, len(bySeason))
		for _, season := range bySeason {
			seasons = append(seasons, seasonAggregate{
				Score:        season.sumWeight / float64(season.sampleCount),
				SampleCount:  season.sampleCount,
				LastSignalAt: season.lastSignalAt,
			})
		}
		b.signals[canonicalID] += aggregateSeriesImplicitScore(seasons, b.positiveEpisodes[canonicalID], b.now, b.halfLife)
	}

	return b.signals, b.completed
}
