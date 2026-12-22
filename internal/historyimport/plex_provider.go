package historyimport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

type PlexServerProvider struct {
	client   *PlexClient
	baseURLs []string
	// baseURL is the connection that answered first, fixed for the rest of
	// the run once fetchLibrarySections picks it.
	baseURL      string
	token        string
	accountToken string
}

// NewPlexServerProvider takes the advertised connections in preference order,
// already normalized by plexBaseURLCandidates. The slice is copied so a
// caller's later mutation cannot reorder a run's fallbacks mid-flight.
func NewPlexServerProvider(client *PlexClient, baseURLs []string, token string) *PlexServerProvider {
	return &PlexServerProvider{client: client, baseURLs: slices.Clone(baseURLs), token: token}
}

// WithAccountToken enables account-level fetches (the watchlist). Empty
// disables them: server-token-only imports still work, minus the watchlist.
func (p *PlexServerProvider) WithAccountToken(token string) *PlexServerProvider {
	p.accountToken = token
	return p
}

type plexConnectionProbe struct {
	index    int
	baseURL  string
	sections []struct{ Key, Type, Title string }
	err      error
}

// fetchLibrarySections races the advertised connections and keeps the first
// that returns a Plex library listing. Racing rather than trying them in turn
// matters because the common failure is a connection that hangs: a serial walk
// would spend the whole run budget on it before reaching a reachable address.
func (p *PlexServerProvider) fetchLibrarySections(ctx context.Context) ([]struct{ Key, Type, Title string }, error) {
	if len(p.baseURLs) == 0 {
		return nil, fmt.Errorf("selected Plex server has no usable address")
	}

	probeCtx, cancelProbes := context.WithCancel(ctx)
	defer cancelProbes()
	results := make(chan plexConnectionProbe, len(p.baseURLs))
	for i, baseURL := range p.baseURLs {
		go func() {
			sections, err := p.client.FetchLibrarySections(probeCtx, baseURL, p.token)
			results <- plexConnectionProbe{index: i, baseURL: baseURL, sections: sections, err: err}
		}()
	}

	connectionErrors := make([]error, len(p.baseURLs))
	for range p.baseURLs {
		var result plexConnectionProbe
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result = <-results:
		}
		// A probe can finish in the same instant the run is canceled; the
		// cancellation wins so a stopped run never starts importing.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if result.err == nil {
			p.baseURL = result.baseURL
			return result.sections, nil
		}
		connectionErrors[result.index] = fmt.Errorf("connection %d: %w", result.index+1, result.err)
	}
	return nil, fmt.Errorf("all advertised Plex connections failed: %w", errors.Join(connectionErrors...))
}

// Plex library section types that hold watch state.
const (
	plexSectionMovie = "movie"
	plexSectionShow  = "show"
)

// Plex item nouns, as run warnings name what a section listing held.
const (
	plexNounMovies   = "movies"
	plexNounEpisodes = "episodes"
	plexNounShows    = "shows"
)

// plexSectionMediaTypes maps a library section type to the PMS media type
// whose items carry watch state: movies, and episodes rather than shows.
var plexSectionMediaTypes = map[string]struct {
	mediaType int
	noun      string
}{
	plexSectionMovie: {mediaType: 1, noun: plexNounMovies},
	plexSectionShow:  {mediaType: 4, noun: plexNounEpisodes},
}

// Stages of a Plex server listing: each section's watched pages, then what is
// only in progress in that section, then the account watchlist, and last each
// section's rated movies and shows.
const (
	plexStageWatched   = "watched"
	plexStageRemainder = "in-progress"
	plexStageWatchlist = "watchlist"
	plexStageRated     = "rated"
)

// plexRatedMediaTypes maps a library section type to the PMS media types whose
// ratings Silo imports: movies, and shows rather than their episodes.
var plexRatedMediaTypes = map[string]struct {
	mediaType int
	noun      string
}{
	plexSectionMovie: {mediaType: 1, noun: plexNounMovies},
	plexSectionShow:  {mediaType: 2, noun: plexNounShows},
}

// plexListing names one of a section's listings by its stage.
type plexListing struct{ section, stage string }

// Stream reads every section's watched pages, merging each section's held
// in-progress list into them, then emits what was only in progress. A rewatch
// appears in both listings and imports as played. The watchlist follows, and
// then the rated movies and shows, which also reach the titles the account
// rated without watching.
func (p *PlexServerProvider) Stream(ctx context.Context, from *StreamPosition, sink RecordSink) error {
	sink = markSinkErrors(sink)
	sections, err := p.fetchLibrarySections(ctx)
	if err != nil {
		return err
	}
	// The sections stay in memory until the rated stage has read them again.
	sectionBytes := int64(len(sections)) * sizeOf[struct{ Key, Type, Title string }]()
	for _, section := range sections {
		sectionBytes += stringBytes(section.Key, section.Type, section.Title)
	}
	if err := retainBytes(ctx, sectionBytes); err != nil {
		return err
	}
	defer releaseBytes(ctx, sectionBytes)
	series := newPlexSeriesLookup(p.client, p.baseURL, p.token)
	defer series.cache.release(ctx)
	// failed holds the watch listings that failed in this run, so the rated
	// stage does not count a title they never delivered as a repeat. A listing
	// that failed part way may have delivered the title, which then counts
	// twice; that beats leaving it out. A run resumed past a section's watch
	// listings has no record of them, and the rated stage takes them as read.
	failed := map[plexListing]bool{}
	if from == nil || (from.Stage != plexStageWatchlist && from.Stage != plexStageRated) {
		if err := p.streamSections(ctx, sections, series, from, failed, sink); err != nil {
			return err
		}
	}
	if warning := series.warning(); warning != "" {
		if err := sink(RecordBatch{Warnings: []string{warning}}); err != nil {
			return err
		}
	}
	if from != nil && from.Stage == plexStageRated {
		return p.streamRated(ctx, sections, from, failed, sink)
	}
	if err := p.streamWatchlist(ctx, sink); err != nil {
		return err
	}
	return p.streamRated(ctx, sections, nil, failed, sink)
}

// sectionsFrom orders sections by key and starts at from's section. Walking
// in key order, not the server's listing order, means a resume that continues
// from its section never skips one listed earlier this time. Plex gives new
// sections higher keys, so one added since lands after. A section that is gone
// restarts the listing; re-applying is safe.
func sectionsFrom(sections []struct{ Key, Type, Title string }, from *StreamPosition) []struct{ Key, Type, Title string } {
	sections = slices.Clone(sections)
	slices.SortStableFunc(sections, func(a, b struct{ Key, Type, Title string }) int { return comparePlexKeys(a.Key, b.Key) })
	if from == nil {
		return sections
	}
	first := max(0, slices.IndexFunc(sections, func(s struct{ Key, Type, Title string }) bool { return s.Key == from.Section }))
	return sections[first:]
}

func (p *PlexServerProvider) streamSections(ctx context.Context, sections []struct{ Key, Type, Title string }, series *plexSeriesLookup, from *StreamPosition, failed map[plexListing]bool, sink RecordSink) error {
	for i, section := range sectionsFrom(sections, from) {
		kind, ok := plexSectionMediaTypes[section.Type]
		if !ok {
			continue
		}
		var resume *StreamPosition
		if i == 0 && from != nil && from.Section == section.Key {
			resume = from
		}
		if err := p.streamSection(ctx, section.Key, section.Title, kind.mediaType, kind.noun, series, resume, failed, sink); err != nil {
			return err
		}
	}
	return nil
}

// streamRated delivers each section's rated movies and shows as records that
// carry only their rating. Episodes are left out: Silo rates only movies and
// series, and a watched episode's record already carries its rating. A section
// that cannot be read adds a warning, as in the watch listings. failed names
// the watch listings that failed in this run.
func (p *PlexServerProvider) streamRated(ctx context.Context, sections []struct{ Key, Type, Title string }, from *StreamPosition, failed map[plexListing]bool, sink RecordSink) error {
	for i, section := range sectionsFrom(sections, from) {
		kind, ok := plexRatedMediaTypes[section.Type]
		if !ok {
			continue
		}
		watchedRead := !failed[plexListing{section.Key, plexStageWatched}]
		inProgressRead := !failed[plexListing{section.Key, plexStageRemainder}]
		offset := 0
		if i == 0 && from != nil && from.Section == section.Key {
			offset = from.Offset
		}
		err := p.client.forEachSectionPage(ctx, p.baseURL, p.token, section.Key, kind.mediaType, plexFilterRated, offset, func(page []PlexItem, start int) error {
			records := make([]Record, 0, len(page))
			for _, item := range page {
				// Plex may ignore the filter; only rated items are delivered either way.
				if record, ok := plexRatingRecord(item, watchedRead, inProgressRead); ok {
					records = append(records, record)
				}
			}
			return sink(RecordBatch{Records: records, Resume: StreamPosition{Stage: plexStageRated, Section: section.Key, Offset: start}})
		})
		if err == nil {
			continue
		}
		if isFatalListingError(ctx, err) {
			return err
		}
		if err := sink(RecordBatch{Warnings: []string{fmt.Sprintf(warnPlexSectionUnavailable, "rated", kind.noun, section.Title, err)}}); err != nil {
			return err
		}
	}
	return nil
}

// comparePlexKeys orders section keys numerically, as Plex assigns them, and
// falls back to text for a key that is not a number.
func comparePlexKeys(a, b string) int {
	x, errA := strconv.Atoi(a)
	y, errB := strconv.Atoi(b)
	if errA == nil && errB == nil {
		return cmp.Compare(x, y)
	}
	return cmp.Compare(a, b)
}

func (p *PlexServerProvider) streamSection(ctx context.Context, key, title string, mediaType int, noun string, series *plexSeriesLookup, from *StreamPosition, failed map[plexListing]bool, sink RecordSink) error {
	// unavailable reports a listing that failed. Its stage names the listing
	// in the warning.
	unavailable := func(stage string, err error) error {
		// A source over the size limits fails the run rather than importing
		// without the section.
		if err == nil || isFatalListingError(ctx, err) {
			return err
		}
		failed[plexListing{key, stage}] = true
		return sink(RecordBatch{Warnings: []string{fmt.Sprintf(warnPlexSectionUnavailable, stage, noun, title, err)}})
	}

	items, err := p.client.fetchInProgressItems(ctx, p.baseURL, p.token, key, mediaType)
	if err := unavailable(plexStageRemainder, err); err != nil {
		return err
	}
	held := holdItems(items, func(item PlexItem) string { return item.RatingKey })
	defer held.release(ctx)

	if from == nil || from.Stage == plexStageWatched {
		err := p.streamWatchedPages(ctx, key, mediaType, stageOffset(from, plexStageWatched), held, series, sink)
		if err := unavailable(plexStageWatched, err); err != nil {
			return err
		}
	}

	for page := range slices.Chunk(held.remaining(), plexPageSize) {
		if err := p.emitWatched(ctx, page, nil, series, StreamPosition{Stage: plexStageRemainder, Section: key}, sink); err != nil {
			return err
		}
	}
	return nil
}

func (p *PlexServerProvider) streamWatchedPages(ctx context.Context, key string, mediaType, offset int, held *heldItems[PlexItem], series *plexSeriesLookup, sink RecordSink) error {
	return p.client.forEachSectionPage(ctx, p.baseURL, p.token, key, mediaType, plexFilterWatched, offset, func(page []PlexItem, start int) error {
		return p.emitWatched(ctx, page, held, series, StreamPosition{Stage: plexStageWatched, Section: key, Offset: start}, sink)
	})
}

// emitWatched normalizes one page of watch items, merging held in-progress
// state, and hands it to sink.
func (p *PlexServerProvider) emitWatched(ctx context.Context, page []PlexItem, held *heldItems[PlexItem], series *plexSeriesLookup, resume StreamPosition, sink RecordSink) error {
	keys := make([]string, 0, len(page))
	for _, item := range page {
		if item.Type == KindEpisode {
			keys = append(keys, item.GrandparentRatingKey)
		}
	}
	meta, err := series.resolve(ctx, keys)
	if err != nil {
		return err
	}
	defer series.cache.releasePage(ctx, meta)
	records := make([]Record, 0, len(page))
	for _, item := range page {
		record := NormalizePlexItem(item, meta[item.GrandparentRatingKey])
		if progress, ok := held.take(item.RatingKey); ok {
			record = mergeRecords(record, NormalizePlexItem(progress, meta[progress.GrandparentRatingKey]))
		}
		if record.Played || record.PositionSeconds > 0 {
			records = append(records, record)
		}
	}
	return sink(RecordBatch{Records: records, Resume: resume})
}

// streamWatchlist delivers the account watchlist, which rides along with the
// history import. Best effort: a fetch failure downgrades to a warning so the
// watch-history import still completes (issue #245).
func (p *PlexServerProvider) streamWatchlist(ctx context.Context, sink RecordSink) error {
	if p.accountToken == "" {
		return nil
	}
	items, warnings, err := p.client.FetchWatchlist(ctx, p.accountToken)
	if errors.Is(err, ErrUpstreamResponseTooLarge) {
		return err
	}
	if err != nil {
		return sink(RecordBatch{Warnings: []string{warnPlexWatchlistUnavailablePrefix + err.Error()}})
	}
	records := make([]Record, 0, len(items))
	for _, item := range items {
		records = append(records, NormalizePlexWatchlistItem(item))
	}
	return sink(RecordBatch{Records: records, Warnings: warnings, Resume: StreamPosition{Stage: plexStageWatchlist}})
}
