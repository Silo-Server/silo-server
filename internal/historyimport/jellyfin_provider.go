package historyimport

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

type JellyfinProvider struct {
	client *JellyfinClient
	auth   jellyfinLocalAuth
	// playedSince, when set, limits the played-history read to items last
	// played at or after it. Resume positions, favorites, and liked items are
	// still read in full: they are short lists, and none carries a play date to
	// filter on. Ratings below a like are not read at all (see sideListings).
	playedSince *time.Time
}

func NewJellyfinProvider(client *JellyfinClient, auth jellyfinLocalAuth) *JellyfinProvider {
	return &JellyfinProvider{client: client, auth: auth}
}

// WithPlayedSince limits the played-history read to items last played at or
// after since. A nil since keeps the full read.
func (p *JellyfinProvider) WithPlayedSince(since *time.Time) *JellyfinProvider {
	p.playedSince = since
	return p
}

// Stages of a Jellyfin listing, in order. A lookback restarts from its first
// page on resume: it is short, and its order checks need the whole read. New
// stages go last, so a checkpoint saved before they existed still resumes.
const (
	jellyfinStageLookback  = "played-since"
	jellyfinStagePlayed    = "played"
	jellyfinStageRemainder = "resumable"
	jellyfinStageFavorites = "favorites"
	jellyfinStageLiked     = "liked"
	jellyfinStageDisliked  = "disliked"
)

var jellyfinStages = []string{jellyfinStageLookback, jellyfinStagePlayed, jellyfinStageRemainder, jellyfinStageFavorites, jellyfinStageLiked, jellyfinStageDisliked}

// jellyfinSideListing is a listing read for what it adds to items besides
// their watch state, favorites or ratings, so its records carry no watch state.
type jellyfinSideListing struct {
	name, stage, filter, types string
	// favorite marks each record a favorite. keep, set on the rating
	// listings, picks the rated items the listing delivers.
	favorite bool
	keep     func(jellyfinUserData) bool
	// unavailable and seriesUnavailable are the run warnings for a failed
	// listing and a failed series lookup.
	unavailable, seriesUnavailable string
}

// The listings that follow the watch history. Every record carries the item's
// rating, so a rating listing leaves out favorites once the favorites listing
// delivered them with theirs: one item counts once and keeps both (see
// streamSide). Jellyfin's Likes filter lists ratings of 6.5 and up (a thumbs up
// stores 10). No filter lists the rest on every version: Dislikes also lists
// every unrated item on 10.9, 10.10, and 12, and lists liked items on 10.11. So
// ratings below a like come from a read of every movie and show, keeping the
// rated ones the Likes filter would not have listed.
var (
	jellyfinFavorites = jellyfinSideListing{
		name: "favorites", stage: jellyfinStageFavorites, filter: "IsFavorite", types: jellyfinFavoriteItemTypes, favorite: true,
		unavailable: warnJellyfinFavoritesUnavailable, seriesUnavailable: warnJellyfinFavoriteSeriesUnavailable,
	}
	jellyfinLiked = jellyfinSideListing{
		name: "liked items", stage: jellyfinStageLiked, filter: "Likes", types: jellyfinLikedItemTypes,
		keep:        func(data jellyfinUserData) bool { return data.score() > 0 && data.liked() },
		unavailable: warnJellyfinRatingsUnavailable, seriesUnavailable: warnJellyfinRatingSeriesUnavailable,
	}
	jellyfinDisliked = jellyfinSideListing{
		name: "ratings below a like", stage: jellyfinStageDisliked, types: jellyfinDislikedItemTypes,
		keep:        func(data jellyfinUserData) bool { return data.score() > 0 && !data.liked() },
		unavailable: warnJellyfinRatingsUnavailable, seriesUnavailable: warnJellyfinRatingSeriesUnavailable,
	}
)

// jellyfinDelivered records which earlier listings of one Stream call reached
// the run, so a favorite or rating record counts once: it repeats a watch
// record only when one was delivered (see deliveredAsWatch), and a rating
// listing leaves out a favorite only when the favorites listing delivered it.
// A failed listing clears its flag. A run resumed past a listing cannot tell
// whether it failed before the restart. Past the resume list the flag stays
// set, as after a successful read: it only decides what counts as a repeat.
// Past the favorites listing it is cleared, because leaving out a favorite
// that listing never delivered would lose the favorite's rating.
type jellyfinDelivered struct {
	// inProgress: every unplayed item in progress came as a watch record. Only
	// the resume list delivers those, and it is read whole or not at all.
	inProgress bool
	// favorites: the favorites listing delivered every favorite. When it
	// fails, or the run resumed past it, the rating listings deliver rated
	// favorites, favorite included; a favorite delivered before then counts
	// twice rather than losing its rating.
	favorites bool
}

// sideListings are the listings Stream reads after the watch history. A
// lookback skips ratings below a like: they need a read of every movie and
// show, which would make a short lookback as long as a full import. A full
// import brings them in.
func (p *JellyfinProvider) sideListings() []jellyfinSideListing {
	if p.playedSince != nil {
		return []jellyfinSideListing{jellyfinFavorites, jellyfinLiked}
	}
	return []jellyfinSideListing{jellyfinFavorites, jellyfinLiked, jellyfinDisliked}
}

// Stream reads played and resumable movies and episodes, then favorite and
// rated movies, shows, and episodes. Jellyfin records a whole-show or
// whole-season "mark played" on each episode, so episode leaves carry those
// markers too. The resumable list is held and merged into the played pages;
// favorites and ratings follow on their own, because they only add a favorite
// or a rating to the item.
func (p *JellyfinProvider) Stream(ctx context.Context, from *StreamPosition, sink RecordSink) error {
	sink = markSinkErrors(sink)
	// Resume positions are secondary to the played history: a slow or failing
	// resume query must not discard it. Cancellation still ends the run, and so
	// does a source over the size limits. Warnings store fixed text: v1 returns
	// them verbatim, and upstream errors can carry the server's response body.
	resumable, err := p.client.FetchResumableItems(ctx, p.auth)
	delivered := jellyfinDelivered{
		inProgress: err == nil || !stageReached(from, jellyfinStages, jellyfinStageRemainder),
		favorites:  stageReached(from, jellyfinStages, jellyfinStageFavorites),
	}
	if err != nil {
		if isFatalListingError(ctx, err) {
			return err
		}
		slog.WarnContext(ctx, "jellyfin history import: resume positions unavailable", "component", "historyimport", "error", jellyfinWarningLogError(err))
		if err := sink(RecordBatch{Warnings: []string{warnJellyfinResumeUnavailable}}); err != nil {
			return err
		}
		resumable = nil
	}
	held := holdItems(resumable, func(item jellyfinItem) string { return item.ID })
	defer held.release(ctx)

	series := newLookupCache(seriesLookupCacheEntries, jellyfinItem.retainedSize)
	defer series.release(ctx)
	readFull := true
	if p.playedSince != nil && (from == nil || from.Stage == jellyfinStageLookback) {
		if readFull, err = p.streamLookback(ctx, held, series, sink); err != nil {
			return err
		}
	}
	if readFull && stageReached(from, jellyfinStages, jellyfinStagePlayed) {
		err := p.client.forEachItemsPage(ctx, p.auth, "IsPlayed", jellyfinPlayableItemTypes, stageOffset(from, jellyfinStagePlayed), func(page []jellyfinItem, start int) error {
			return p.emitWatched(ctx, page, held, series, StreamPosition{Stage: jellyfinStagePlayed, Offset: start}, sink)
		})
		if err != nil {
			return err
		}
	}
	if stageReached(from, jellyfinStages, jellyfinStageRemainder) {
		for page := range slices.Chunk(held.remaining(), jellyfinPageSize) {
			if err := p.emitWatched(ctx, page, nil, series, StreamPosition{Stage: jellyfinStageRemainder}, sink); err != nil {
				return err
			}
		}
	}
	for _, listing := range p.sideListings() {
		if err := p.streamSide(ctx, from, listing, series, &delivered, sink); err != nil {
			return err
		}
	}
	return nil
}

// streamLookback reads the played-since window and reports whether the full
// played listing is still needed.
func (p *JellyfinProvider) streamLookback(ctx context.Context, held *heldItems[jellyfinItem], series *lookupCache[jellyfinItem], sink RecordSink) (bool, error) {
	sorted, err := p.client.streamPlayedSince(ctx, p.auth, *p.playedSince, func(page []jellyfinItem) error {
		return p.emitWatched(ctx, page, held, series, StreamPosition{Stage: jellyfinStageLookback}, sink)
	})
	if err != nil || sorted {
		return false, err
	}
	// The server ignored the newest-first sort, or the list kept moving during
	// the read, so the early stop could miss recent plays. Read the whole
	// played history instead.
	slog.WarnContext(ctx, "jellyfin history import: played items not newest first or kept moving; reading the full played history", "component", "historyimport")
	return true, sink(RecordBatch{Warnings: []string{warnJellyfinLookbackUnsorted}})
}

func (p *JellyfinProvider) emitWatched(ctx context.Context, page []jellyfinItem, held *heldItems[jellyfinItem], series *lookupCache[jellyfinItem], resume StreamPosition, sink RecordSink) error {
	meta, err := p.resolveSeries(ctx, page, series)
	if err != nil {
		return err
	}
	defer series.releasePage(ctx, meta)
	records := make([]Record, 0, len(page))
	for _, item := range page {
		expanded := jellyfinWatchedRecords(item, meta[item.SeriesID])
		if progress, ok := held.take(item.ID); ok {
			expanded = mergeWatchedRecords(expanded, jellyfinWatchedRecords(progress, meta[progress.SeriesID]))
		}
		records = append(records, expanded...)
	}
	return sink(RecordBatch{Records: records, Resume: resume})
}

// streamSide reads one side listing. Like the resume list, it is secondary to
// the watch history: a failed read leaves a warning, and the run goes on.
func (p *JellyfinProvider) streamSide(ctx context.Context, from *StreamPosition, listing jellyfinSideListing, series *lookupCache[jellyfinItem], delivered *jellyfinDelivered, sink RecordSink) error {
	if !stageReached(from, jellyfinStages, listing.stage) {
		return nil
	}
	seriesFailed := false
	err := p.client.forEachItemsPage(ctx, p.auth, listing.filter, listing.types, stageOffset(from, listing.stage), func(page []jellyfinItem, start int) error {
		if listing.keep != nil {
			page = slices.DeleteFunc(page, func(item jellyfinItem) bool {
				return !listing.keep(item.UserData) || (item.UserData.IsFavorite && delivered.favorites)
			})
		}
		meta, warnings, err := p.resolveSideSeries(ctx, page, series, listing, &seriesFailed)
		if err != nil {
			return err
		}
		defer series.releasePage(ctx, meta)
		records := make([]Record, 0, len(page))
		for _, item := range page {
			record := normalizeJellyfinItem(item, meta[item.SeriesID])
			record.Favorite = record.Favorite || listing.favorite
			record.NoWatchState = true
			if item.IndexNumberEnd > item.IndexNumber {
				// The watch records own a multi-episode file's runtime: its full
				// runtime must not replace the first episode's share.
				record.DurationSeconds = 0
			}
			record.RepeatOfWatch = p.deliveredAsWatch(record, item.UserData, delivered.inProgress)
			records = append(records, record)
		}
		return sink(RecordBatch{Records: records, Warnings: warnings, Resume: StreamPosition{Stage: listing.stage, Offset: start}})
	})
	if err != nil {
		if isFatalListingError(ctx, err) {
			return err
		}
		slog.WarnContext(ctx, "jellyfin history import: side listing unavailable", "component", "historyimport", "listing", listing.name, "error", jellyfinWarningLogError(err))
		if listing.favorite {
			delivered.favorites = false
		}
		return sink(RecordBatch{Warnings: []string{listing.unavailable}})
	}
	return nil
}

// deliveredAsWatch reports whether a favorite or rated item was already
// delivered as a watch record, so it counts once. An item in progress was when
// the resume list was read (see jellyfinDelivered). A played one was when the
// played read covered its last play, which a lookback does only inside its
// window; a failed played read ends the run, so none gets here unread. A
// lookback that fell back to the full read delivered older plays too; those
// count twice rather than not at all.
func (p *JellyfinProvider) deliveredAsWatch(record Record, data jellyfinUserData, inProgress bool) bool {
	played := data.Played
	if p.playedSince != nil {
		played = played && data.LastPlayedDate != nil && !data.LastPlayedDate.Before(*p.playedSince)
	}
	position := data.PlaybackPositionTicks
	if !inProgress {
		position = 0
	}
	return repeatsWatch(record, played, position)
}

// resolveSideSeries resolves the series of a side listing page. Like the
// listing, a failed lookup cannot discard the watch history: it leaves a
// warning, and the listing's episodes keep only their own IDs from then on.
func (p *JellyfinProvider) resolveSideSeries(ctx context.Context, page []jellyfinItem, series *lookupCache[jellyfinItem], listing jellyfinSideListing, failed *bool) (map[string]jellyfinItem, []string, error) {
	if *failed {
		return nil, nil, nil
	}
	meta, err := p.resolveSeries(ctx, page, series)
	switch {
	case err == nil:
		return meta, nil, nil
	case isFatalListingError(ctx, err):
		return nil, nil, err
	}
	slog.WarnContext(ctx, "jellyfin history import: series metadata unavailable", "component", "historyimport", "listing", listing.name, "error", jellyfinWarningLogError(err))
	*failed = true
	return nil, []string{listing.seriesUnavailable}, nil
}

func jellyfinWarningLogError(err error) string {
	return warningLogError("jellyfin", err)
}

// warningLogError renders a non-fatal fetch error from source for the log. An
// HTTP error keeps only its status: its body is up to 2 KB of server text that
// can echo credentials in forms logredact.SanitizeText doesn't recognize, such
// as JSON-escaped quotes.
func warningLogError(source string, err error) string {
	if status := UpstreamHTTPStatus(err); status != 0 {
		return fmt.Sprintf("%s http %d", source, status)
	}
	return logredact.SanitizeText(logredact.SanitizeURLError(err).Error())
}

// resolveSeries returns the series of a page's episodes, through the cache. The
// caller ends the page with releasePage.
func (p *JellyfinProvider) resolveSeries(ctx context.Context, items []jellyfinItem, cache *lookupCache[jellyfinItem]) (map[string]jellyfinItem, error) {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		if strings.EqualFold(item.Type, "episode") && strings.TrimSpace(item.SeriesID) != "" {
			keys = append(keys, item.SeriesID)
		}
	}
	result, ids, err := cache.startPage(ctx, keys)
	if err != nil || len(ids) == 0 {
		return result, err
	}
	seriesItems, err := p.client.FetchItemsByIDs(ctx, p.auth, ids, "Series")
	if err != nil {
		cache.releasePage(ctx, result)
		return nil, err
	}
	defer releaseItems(ctx, seriesItems)
	for _, item := range seriesItems {
		if err := cache.put(ctx, result, item.ID, item); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// jellyfinWatchedRecords expands a played multi-episode file (S01E04-E05)
// into one record per episode, as Emby's import does (episodeRangeRecords).
func jellyfinWatchedRecords(item jellyfinItem, series jellyfinItem) []Record {
	return episodeRangeRecords(normalizeJellyfinItem(item, series), item.ID, item.IndexNumber, item.IndexNumberEnd)
}

func normalizeJellyfinItem(item jellyfinItem, series jellyfinItem) Record {
	// A missing LastPlayedDate leaves UpdatedAt zero, which the import treats
	// as older than any local activity instead of as "now".
	// Jellyfin keeps no rating time, so RatedAt stays nil.
	record := Record{ExternalID: item.ID, Title: item.Name, Year: item.ProductionYear, Played: item.UserData.Played, PlayCount: item.UserData.PlayCount, PositionSeconds: ticksToSeconds(item.UserData.PlaybackPositionTicks), DurationSeconds: ticksToSeconds(item.RunTimeTicks), Favorite: item.UserData.IsFavorite, Rating: item.UserData.score()}
	if item.UserData.LastPlayedDate != nil {
		record.LastPlayedAt = item.UserData.LastPlayedDate
		record.UpdatedAt = item.UserData.LastPlayedDate.UTC()
	}
	record.IMDbID = providerID(item.ProviderIDs, "imdb")
	record.TMDBID = providerID(item.ProviderIDs, "tmdb")
	record.TVDBID = providerID(item.ProviderIDs, "tvdb")
	switch strings.ToLower(item.Type) {
	case "movie":
		record.Kind = KindMovie
	case "episode":
		record.Kind = KindEpisode
		record.SeriesTitle = item.SeriesName
		if record.SeriesTitle == "" {
			record.SeriesTitle = series.Name
		}
		record.SeriesIMDbID = providerID(series.ProviderIDs, "imdb")
		record.SeriesTMDBID = providerID(series.ProviderIDs, "tmdb")
		record.SeriesTVDBID = providerID(series.ProviderIDs, "tvdb")
		record.SeriesYear = series.ProductionYear
		record.SeasonNumber = item.ParentIndexNumber
		record.EpisodeNumber = item.IndexNumber
	default:
		record.Kind = strings.ToLower(item.Type)
	}
	return record
}
