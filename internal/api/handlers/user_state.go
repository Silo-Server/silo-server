package handlers

import (
	"context"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type itemUserStateResponse struct {
	Played      bool `json:"played"`
	IsFavorite  bool `json:"is_favorite"`
	InWatchlist bool `json:"in_watchlist"`
	// NotInterested is served by v2 only; the frozen v1 shape leaves it out.
	NotInterested bool `json:"-"`
	// WatchedCount and UnplayedCount are served by v2 only, on a series or
	// season the profile has not finished, so a card can say how many
	// episodes are left. Nil everywhere else.
	WatchedCount  *int `json:"-"`
	UnplayedCount *int `json:"-"`
}

type itemUserStateOptions struct {
	UserID             int
	EbookProgressStore EbookReaderProgressLister
	// Books finds the editions that decide whether a book is played.
	Books *BookEditions
}

func resolveItemUserStatesWithOptions(
	ctx context.Context,
	store userstore.UserStore,
	profileID string,
	episodeRepo *catalog.EpisodeRepository,
	items []*models.MediaItem,
	options itemUserStateOptions,
) (map[string]*itemUserStateResponse, error) {
	result := make(map[string]*itemUserStateResponse, len(items))
	if store == nil || profileID == "" || len(items) == 0 {
		return result, nil
	}

	contentIDs := make([]string, 0, len(items))
	// Played reads an item's own watch progress unless the item is a series or
	// season, decided by its episodes, an ebook, decided by reading progress, or
	// a book, decided by its editions.
	progressIDs := make([]string, 0, len(items))
	ebookIDs := make([]string, 0)
	seriesIDs := make([]string, 0)
	seasonIDs := make([]string, 0)
	bookIDs := make([]string, 0)
	editionIDs := make([]string, 0)
	seenContent := make(map[string]struct{}, len(items))
	seenSeries := make(map[string]struct{})
	seenSeason := make(map[string]struct{})

	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		if _, ok := seenContent[item.ContentID]; ok {
			continue
		}
		seenContent[item.ContentID] = struct{}{}
		contentIDs = append(contentIDs, item.ContentID)
		if item.Type == itemTypeAudiobook || item.Type == itemTypeEbook {
			editionIDs = append(editionIDs, item.ContentID)
		}
		switch item.Type {
		case "series":
			if _, ok := seenSeries[item.ContentID]; !ok {
				seenSeries[item.ContentID] = struct{}{}
				seriesIDs = append(seriesIDs, item.ContentID)
			}
		case "season":
			if _, ok := seenSeason[item.ContentID]; !ok {
				seenSeason[item.ContentID] = struct{}{}
				seasonIDs = append(seasonIDs, item.ContentID)
			}
		case itemTypeEbook:
			ebookIDs = append(ebookIDs, item.ContentID)
		case itemTypeBook:
			bookIDs = append(bookIDs, item.ContentID)
		default:
			progressIDs = append(progressIDs, item.ContentID)
		}
	}

	// Series and season state comes from one rollup per kind, which gives
	// each parent's episode counts; Played is every available episode watched.
	// When the store has no rollup or it fails, the episodes are listed and
	// their played state read separately, after the page's own reads. A failure
	// on that path leaves only its own parents unplayed and without counts; the
	// page's other state is still returned.
	var seriesCounts, seasonCounts map[string]userstore.SeriesWatchCounts
	if rollup, ok := store.(userstore.SeriesEpisodeRollupStore); ok {
		seriesCounts = loadEpisodeCounts(ctx, "series", rollup.SeriesEpisodeWatchCounts, profileID, seriesIDs)
		seasonCounts = loadEpisodeCounts(ctx, "season", rollup.SeasonEpisodeWatchCounts, profileID, seasonIDs)
	}
	var seriesEpisodes, seasonEpisodes map[string][]string
	if episodeRepo != nil {
		if len(seriesIDs) > 0 && seriesCounts == nil {
			seriesEpisodes = listParentEpisodes(ctx, "series", episodeRepo.ListIDsBySeriesIDs, seriesIDs)
		}
		if len(seasonIDs) > 0 && seasonCounts == nil {
			seasonEpisodes = listParentEpisodes(ctx, "season", episodeRepo.ListIDsBySeasonIDs, seasonIDs)
		}
	}

	// A book is finished when any of its editions is.
	editions, err := options.Books.editionsOf(ctx, bookIDs)
	if err != nil {
		return nil, err
	}
	for _, of := range editions {
		for _, edition := range of {
			if edition.Type == itemTypeEbook {
				ebookIDs = append(ebookIDs, edition.ContentID)
			} else {
				progressIDs = append(progressIDs, edition.ContentID)
			}
		}
	}

	flags, err := readItemUserFlags(ctx, store, profileID, contentIDs, progressIDs, editionIDs)
	if err != nil {
		return nil, err
	}
	episodePlayed := readEpisodesPlayed(ctx, store, profileID, seriesEpisodes, seasonEpisodes)
	ebookProgressMap, err := resolveEbookProgressForUserStates(ctx, options, profileID, ebookIDs)
	if err != nil {
		return nil, err
	}

	readEbook := func(id string) bool {
		return ebookProgressMap[id].Progress >= models.EbookFinishedProgressThreshold
	}
	for _, item := range items {
		if item == nil || item.ContentID == "" {
			continue
		}
		state := &itemUserStateResponse{
			IsFavorite:    flags.favorite[item.ContentID],
			InWatchlist:   flags.watchlist[item.ContentID],
			NotInterested: flags.notInterested[item.ContentID],
		}
		switch item.Type {
		case "series":
			if seriesCounts != nil {
				applyEpisodeCounts(state, seriesCounts[item.ContentID])
			} else {
				state.Played = allEpisodesCompleted(seriesEpisodes[item.ContentID], episodePlayed)
			}
		case "season":
			if seasonCounts != nil {
				applyEpisodeCounts(state, seasonCounts[item.ContentID])
			} else {
				state.Played = allEpisodesCompleted(seasonEpisodes[item.ContentID], episodePlayed)
			}
		case itemTypeEbook:
			state.Played = readEbook(item.ContentID)
		case itemTypeBook:
			state.Played = slices.ContainsFunc(editions[item.ContentID], func(edition catalog.BookEdition) bool {
				return flags.played[edition.ContentID] || readEbook(edition.ContentID)
			})
		default:
			state.Played = flags.played[item.ContentID]
		}
		result[item.ContentID] = state
	}
	return result, nil
}

// itemUserFlagReads holds a profile's list memberships for a page of items and
// which of its played IDs are completed.
type itemUserFlagReads struct {
	favorite, watchlist, notInterested, played map[string]bool
}

// readItemUserFlags reads the list memberships of contentIDs and the played
// state of playedIDs in one round trip when the store supports it. When it
// does not, or that read fails, it makes the per-table reads, whose separate
// failure handling the combined read cannot tell apart.
func readItemUserFlags(ctx context.Context, store userstore.UserStore, profileID string, contentIDs, playedIDs, editionIDs []string) (itemUserFlagReads, error) {
	if reader, ok := store.(userstore.ItemUserFlagStore); ok {
		if flags, ok, err := reader.ItemUserFlags(ctx, profileID, contentIDs, playedIDs, editionIDs); ok && err == nil {
			reads := itemUserFlagReads{
				favorite:      map[string]bool{},
				watchlist:     map[string]bool{},
				notInterested: map[string]bool{},
				played:        map[string]bool{},
			}
			for id, flag := range flags {
				reads.favorite[id] = flag.Favorite
				reads.watchlist[id] = flag.InWatchlist
				reads.notInterested[id] = flag.NotInterested
				reads.played[id] = flag.Played
			}
			return reads, nil
		}
	}

	var reads itemUserFlagReads
	var err error
	if reads.favorite, err = store.ListFavoritesByMediaItems(ctx, profileID, contentIDs); err != nil {
		return reads, err
	}
	if reads.watchlist, err = store.ListWatchlistByMediaItems(ctx, profileID, contentIDs); err != nil {
		return reads, err
	}
	if reads.notInterested, err = store.ListNotInterestedByMediaItems(ctx, profileID, contentIDs); err != nil {
		return reads, err
	}
	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, playedIDs)
	if err != nil {
		return reads, err
	}
	reads.played = make(map[string]bool, len(progressMap))
	for id, progress := range progressMap {
		reads.played[id] = progress.Completed
	}
	return reads, nil
}

// listParentEpisodes lists the episode IDs of parentIDs for the fallback
// played check. A failed listing is logged and returns nil, leaving those
// parents unplayed: a partial list could mark a parent played on its first
// episodes.
func listParentEpisodes(
	ctx context.Context,
	kind string,
	list func(context.Context, []string) (map[string][]string, error),
	parentIDs []string,
) map[string][]string {
	// A canceled request fails the page's own reads next; listing episodes
	// for it would only be wasted work.
	if ctx.Err() != nil {
		return nil
	}
	episodes, err := list(ctx, parentIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "listing episodes failed", "component", "api", "kind", kind, "error", err)
		return nil
	}
	return episodes
}

// readEpisodesPlayed reads which of the listed episodes the profile has
// completed. It is a separate read from the page's own so that its failure
// only costs the fallback parents their Played state: it logs and returns nil.
// With no episodes to read it returns an empty map.
func readEpisodesPlayed(ctx context.Context, store userstore.UserStore, profileID string, episodeLists ...map[string][]string) map[string]bool {
	seen := make(map[string]struct{})
	episodeIDs := make([]string, 0)
	for _, lists := range episodeLists {
		for _, episodes := range lists {
			for _, episodeID := range episodes {
				if episodeID == "" {
					continue
				}
				if _, ok := seen[episodeID]; ok {
					continue
				}
				seen[episodeID] = struct{}{}
				episodeIDs = append(episodeIDs, episodeID)
			}
		}
	}
	played := make(map[string]bool, len(episodeIDs))
	if len(episodeIDs) == 0 {
		return played
	}
	progressMap, err := userstore.ListProgressWithCompletedHistory(ctx, store, profileID, episodeIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "reading episode played state failed", "component", "api", "error", err)
		return nil
	}
	for id, progress := range progressMap {
		played[id] = progress.Completed
	}
	return played
}

// loadEpisodeCounts reads the episode rollup of parentIDs. It returns nil when
// there is nothing to read or the read failed, which sends the caller to the
// episode-list path for Played and leaves the counts absent.
func loadEpisodeCounts(
	ctx context.Context,
	kind string,
	load func(context.Context, string, []string) (map[string]userstore.SeriesWatchCounts, error),
	profileID string,
	parentIDs []string,
) map[string]userstore.SeriesWatchCounts {
	if len(parentIDs) == 0 {
		return nil
	}
	counts, err := load(ctx, profileID, parentIDs)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelWarn), "episode counts failed", "component", "api", "kind", kind, "error", err)
		return nil
	}
	if counts == nil {
		counts = map[string]userstore.SeriesWatchCounts{}
	}
	return counts
}

// applyEpisodeCounts sets a series or season's state from its rollup. It is
// Played when it has available episodes and the profile watched all of them,
// as allEpisodesCompleted decides from the episode list. One the profile has
// not finished gets WatchedCount and UnplayedCount instead, so a card can say
// how many episodes are left.
func applyEpisodeCounts(state *itemUserStateResponse, counts userstore.SeriesWatchCounts) {
	if counts.TotalEpisodes == 0 {
		return
	}
	if counts.WatchedCount >= counts.TotalEpisodes {
		state.Played = true
		return
	}
	watched, unplayed := counts.WatchedCount, counts.TotalEpisodes-counts.WatchedCount
	state.WatchedCount, state.UnplayedCount = &watched, &unplayed
}

func resolveEbookProgressForUserStates(
	ctx context.Context,
	options itemUserStateOptions,
	profileID string,
	contentIDs []string,
) (map[string]EbookReaderProgress, error) {
	if options.EbookProgressStore == nil || options.UserID <= 0 || profileID == "" || len(contentIDs) == 0 {
		return nil, nil
	}
	return options.EbookProgressStore.ListByContentIDs(ctx, options.UserID, profileID, contentIDs)
}

func allEpisodesCompleted(episodes []string, played map[string]bool) bool {
	if len(episodes) == 0 {
		return false
	}
	for _, episodeID := range episodes {
		if episodeID == "" || !played[episodeID] {
			return false
		}
	}
	return true
}
