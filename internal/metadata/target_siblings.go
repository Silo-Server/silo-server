package metadata

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/models"
)

// episodeSourceSeasonList is the metadata source of an episode stored by a
// refresh of another episode in its season. It lasts until the episode's own,
// season's or series' refresh, which it is due once a library holds its file
// (EpisodeHasActionableMetadataDebt).
const episodeSourceSeasonList = "season_list"

// siblingWrite is what an episode refresh does with another episode.
type siblingWrite int

const (
	siblingNone siblingWrite = iota
	// siblingAdd stores an episode that has no row.
	siblingAdd
	// siblingTranslate writes only the localization of a row siblingAdd stored.
	siblingTranslate
)

// skips reports whether existing, the stored row or nil, is not this write's
// to change: another refresh or a scan stored it in the meantime.
func (w siblingWrite) skips(existing *models.Episode) bool {
	switch w {
	case siblingAdd:
		return existing != nil
	case siblingTranslate:
		return existing == nil || existing.MetadataSource != episodeSourceSeasonList
	default:
		return false
	}
}

// newSiblings are the other episodes of the season that an episode refresh
// stores with its target. The providers answer with the whole season, so the
// episodes with no stored row yet, such as the next ones to air, are added.
// Stored episodes are left to their own refreshes. One value serves every
// language of a refresh, so a later language still translates the rows an
// earlier one added. A nil *newSiblings adds nothing.
type newSiblings struct {
	seriesID string
	// preferred is the provider that numbers the series.
	preferred string
	// added holds the episode numbers this refresh adds, and what the current
	// language does with them.
	added map[int]siblingWrite
	// canAdd is true while a language that writes the rows' own text is
	// fetched. The other languages only translate the episodes in added.
	canAdd bool
}

func newSiblingsFor(seriesID, preferred string) *newSiblings {
	return &newSiblings{seriesID: seriesID, preferred: preferred, added: make(map[int]siblingWrite)}
}

// keepStored drops the episodes the last write did not add after all, because
// another writer stored theirs first: a later language must not translate those.
// It reports whether it dropped any.
func (n *newSiblings) keepStored(created seriesChildWrites) (lost bool) {
	if n == nil {
		return false
	}
	stored := make(map[int]bool, len(created.episodes))
	for key := range created.episodes {
		stored[key.episodeNumber] = true
	}
	for number, write := range n.added {
		if write == siblingAdd && !stored[number] {
			delete(n.added, number)
			lost = true
		}
	}
	return lost
}

// retainTarget returns the target and the siblings to add from a season's
// episodes. A sibling must be listed by the series' numbering provider
// (defaultOrderListingFor) in this language, to be translated too, since
// another provider may number it differently.
func (s *MetadataService) retainTarget(ctx context.Context, episodes []EpisodeResult, structures *providerStructures, episodeNumber int, siblings *newSiblings) []EpisodeResult {
	listed := make(map[int]bool)
	if siblings != nil {
		for number := range siblings.added {
			siblings.added[number] = siblingTranslate
		}
		listing, _ := defaultOrderListingFor(structures, siblings.preferred)
		for i := range listing.listed {
			listed[listing.listed[i].EpisodeNumber] = true
		}
		if siblings.canAdd && len(listed) > 0 {
			if err := s.findNewSiblings(ctx, episodes, listing, episodeNumber, siblings); err != nil {
				slog.WarnContext(ctx, "metadata: checking a season for new episodes failed; refreshing only the target", "component", "metadata",
					"series_id", siblings.seriesID, "episode", episodeNumber, "error", err)
			}
		}
	}
	kept := episodes[:0]
	for _, episode := range episodes {
		if episode.EpisodeNumber != episodeNumber {
			if !listed[episode.EpisodeNumber] || siblings.added[episode.EpisodeNumber] == siblingNone {
				continue
			}
			episode.sibling = siblings.added[episode.EpisodeNumber]
			if episode.sibling == siblingTranslate {
				// The row keeps the IDs it was added with. Another language's
				// could be ones a stored episode holds.
				episode.ProviderIDs = nil
			}
		}
		kept = append(kept, episode)
	}
	return kept
}

// findNewSiblings records which of episodes, those in listing, can be added.
func (s *MetadataService) findNewSiblings(ctx context.Context, episodes []EpisodeResult, listing defaultOrderListing, episodeNumber int, siblings *newSiblings) error {
	seasons, numbers, _ := listing.numbers()
	rows, err := s.episodeRepo.ListBySeriesAndNumbers(ctx, siblings.seriesID, seasons, numbers)
	if err != nil {
		return err
	}
	missing := make(map[int]bool, len(numbers))
	for _, number := range numbers {
		missing[int(number)] = true
	}
	missing[episodeNumber] = false
	for _, row := range rows {
		missing[row.EpisodeNumber] = false
	}
	for number := range siblings.added {
		missing[number] = false
	}
	var candidates []EpisodeResult
	for _, episode := range episodes {
		if missing[episode.EpisodeNumber] {
			candidates = append(candidates, episode)
		}
	}
	held, err := s.heldEpisodeProviderIDs(ctx, candidates)
	if err != nil {
		return err
	}
	for _, episode := range candidates {
		if held.holdsAny(episode.ProviderIDs) {
			slog.DebugContext(ctx, "metadata: new episode left out; another episode holds its provider ID", "component", "metadata",
				"series_id", siblings.seriesID, "season", episode.SeasonNumber, "episode", episode.EpisodeNumber)
			continue
		}
		siblings.added[episode.EpisodeNumber] = siblingAdd
	}
	return nil
}

// episodeProviderID is one provider's ID of an episode.
type episodeProviderID struct{ provider, id string }

type episodeProviderIDSet map[episodeProviderID]struct{}

func (held episodeProviderIDSet) holdsAny(ids map[string]string) bool {
	for provider, id := range ids {
		if _, ok := held[episodeProviderID{provider, id}]; ok {
			return true
		}
	}
	return false
}

// heldEpisodeProviderIDs returns the provider IDs of episodes that a stored
// episode already has. The provider moved such an episode to another number.
// Only a refresh of the whole season or series moves the ID, so the episode
// waits for one. InsertMissing holds to this when a row takes the ID later.
func (s *MetadataService) heldEpisodeProviderIDs(ctx context.Context, episodes []EpisodeResult) (episodeProviderIDSet, error) {
	if s.dbPool == nil || len(episodes) == 0 {
		return nil, nil
	}
	ids := make(map[string][]string)
	for _, episode := range episodes {
		for provider, id := range episode.ProviderIDs {
			if id != "" {
				ids[provider] = append(ids[provider], id)
			}
		}
	}
	// The columns are those of uniqueEpisodeProviderIDs. The <> '' tests let
	// each lookup use its column's partial unique index.
	rows, err := s.dbPool.Query(ctx, `
		SELECT 'imdb', imdb_id FROM episodes WHERE imdb_id <> '' AND imdb_id = ANY($1::text[])
		UNION ALL
		SELECT 'tmdb', tmdb_id FROM episodes WHERE tmdb_id <> '' AND tmdb_id = ANY($2::text[])
		UNION ALL
		SELECT 'tvdb', tvdb_id FROM episodes WHERE tvdb_id <> '' AND tvdb_id = ANY($3::text[])`,
		ids["imdb"], ids["tmdb"], ids["tvdb"])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := make(episodeProviderIDSet)
	for rows.Next() {
		var key episodeProviderID
		if err := rows.Scan(&key.provider, &key.id); err != nil {
			return nil, err
		}
		held[key] = struct{}{}
	}
	return held, rows.Err()
}

// listsEpisode reports whether episodes has the one a refresh is for. With
// episodeNumber 0 the target is the season, and any episode counts.
func listsEpisode(episodes []EpisodeResult, episodeNumber int) bool {
	for i := range episodes {
		if episodeNumber <= 0 || episodes[i].EpisodeNumber == episodeNumber {
			return true
		}
	}
	return false
}
