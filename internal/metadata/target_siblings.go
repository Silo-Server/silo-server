package metadata

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// newSiblings decides which other episodes of the season an episode refresh
// stores with its target. The providers answer with the whole season, so the
// episodes with no stored row yet, such as the next ones to air, are added.
// Stored episodes are left to their own refreshes. One value serves every
// language of a refresh, so a later language still translates the rows an
// earlier one added. A nil *newSiblings adds nothing.
type newSiblings struct {
	seriesID string
	// preferred is the provider that numbers the series.
	preferred string
	// added holds the episode numbers this refresh adds, stored the ones it
	// leaves alone.
	added, stored map[int]struct{}
	// open is true while a language that writes the rows' own text is fetched.
	// The other languages only translate the episodes already in added.
	open bool
}

func newSiblingsFor(seriesID, preferred string) *newSiblings {
	return &newSiblings{
		seriesID: seriesID, preferred: preferred,
		added: make(map[int]struct{}), stored: make(map[int]struct{}),
	}
}

// retainTarget removes every episode from results except the target and the
// siblings to add. A sibling must be listed by the series' numbering provider
// (defaultOrderListingFor), since another provider may number it differently.
func (s *MetadataService) retainTarget(ctx context.Context, results map[episodeResultKey]*EpisodeResult, structures *providerStructures, episodeNumber int, siblings *newSiblings) {
	if siblings != nil && siblings.open {
		if err := s.findNewSiblings(ctx, results, structures, episodeNumber, siblings); err != nil {
			slog.WarnContext(ctx, "metadata: checking a season for new episodes failed; refreshing only the target", "component", "metadata",
				"series_id", siblings.seriesID, "episode", episodeNumber, "error", err)
		}
	}
	for key := range results {
		if key.episodeNumber == episodeNumber {
			continue
		}
		if siblings != nil {
			if _, ok := siblings.added[key.episodeNumber]; ok {
				continue
			}
		}
		delete(results, key)
	}
}

// findNewSiblings records which episodes of results are stored and which can
// be added.
func (s *MetadataService) findNewSiblings(ctx context.Context, results map[episodeResultKey]*EpisodeResult, structures *providerStructures, episodeNumber int, siblings *newSiblings) error {
	listing, ok := defaultOrderListingFor(structures, siblings.preferred)
	if !ok {
		return nil
	}
	candidates := make(map[int]*EpisodeResult)
	var seasons, numbers []int32
	for _, listed := range listing.listed {
		number := listed.EpisodeNumber
		_, added := siblings.added[number]
		_, stored := siblings.stored[number]
		episode := results[episodeResultKey{seasonNumber: listed.SeasonNumber, episodeNumber: number}]
		if number == episodeNumber || added || stored || candidates[number] != nil || episode == nil ||
			!catalog.FitsPostgresInteger(listed.SeasonNumber) || !catalog.FitsPostgresInteger(number) {
			continue
		}
		candidates[number] = episode
		seasons = append(seasons, int32(listed.SeasonNumber)) //nolint:gosec // FitsPostgresInteger checked the range
		numbers = append(numbers, int32(number))              //nolint:gosec // FitsPostgresInteger checked the range
	}
	if len(candidates) == 0 {
		return nil
	}
	rows, err := s.episodeRepo.ListBySeriesAndNumbers(ctx, siblings.seriesID, seasons, numbers)
	if err != nil {
		return err
	}
	for _, row := range rows {
		siblings.stored[row.EpisodeNumber] = struct{}{}
		delete(candidates, row.EpisodeNumber)
	}
	held, err := s.heldEpisodeProviderIDs(ctx, candidates)
	if err != nil {
		return err
	}
	for number, episode := range candidates {
		if !held.holdsAny(episode.ProviderIDs) {
			siblings.added[number] = struct{}{}
		}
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
// Storing it under the new number would take the ID from the stored row, so
// it waits for a refresh of the whole season or series.
func (s *MetadataService) heldEpisodeProviderIDs(ctx context.Context, episodes map[int]*EpisodeResult) (episodeProviderIDSet, error) {
	if s.dbPool == nil || len(episodes) == 0 {
		return nil, nil
	}
	ids := make(map[string][]string, len(uniqueEpisodeProviderIDs))
	for _, episode := range episodes {
		for provider, id := range episode.ProviderIDs {
			if id != "" {
				ids[provider] = append(ids[provider], id)
			}
		}
	}
	// The <> '' tests let each lookup use its column's partial unique index.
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
