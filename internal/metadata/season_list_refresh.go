package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A running show's next episodes reach the calendar only while something keeps
// reading its season's list. An episode refresh queues a season refresh when
// that list has an episode with no row, and so does the file of an episode that
// was stored ahead of it.

// episodeSourceAwaitingFile is the metadata source of a recent, upcoming or
// undated episode that a provider listed before a library held its file.
// queueSeasonsForArrivedEpisodes clears it when the file arrives.
const episodeSourceAwaitingFile = "provider_awaiting_file"

// errSeasonListUnread reports a season refresh that stored other providers'
// answers without one from the provider that numbers the series. A scheduled
// refresh fails with it, which keeps its retry.
var errSeasonListUnread = errors.New("no episode list")

// awaitsFile reports whether the row about to be written keeps or gets
// episodeSourceAwaitingFile. A row a provider creates usually has no file yet.
// When it does, on a first import or for a by-date file, its season is queued
// once without need. Undated specials are too common to do that for.
func awaitsFile(existing, episode *models.Episode) bool {
	if existing != nil {
		return existing.MetadataSource == episodeSourceAwaitingFile
	}
	if episode.AirDate == nil {
		return episode.SeasonNumber > 0
	}
	return episode.AirDate.After(time.Now().Add(-EpisodeRecentStillWindow))
}

// queueSeasonForNewEpisodes queues a season refresh when the provider that
// numbers the series lists an episode of the season that has no row, and
// reports whether it did. Another provider may number the season differently.
func (s *MetadataService) queueSeasonForNewEpisodes(ctx context.Context, seriesID string, seasonNumber int, scoped scopedDefaultOrder, structures *providerStructures) (bool, error) {
	if scoped.preferred == "" {
		return false, nil
	}
	listing, ok := defaultOrderListingFor(structures, scoped.preferred)
	if !ok {
		return false, nil
	}
	seasons, numbers, _ := listing.numbers()
	stored, err := s.episodeRepo.ListBySeriesAndNumbers(ctx, seriesID, seasons, numbers)
	if err != nil {
		return false, fmt.Errorf("checking a season for new episodes: %w", err)
	}
	have := make(map[int32]bool, len(stored))
	for _, episode := range stored {
		have[int32(episode.EpisodeNumber)] = true //nolint:gosec // an integer column
	}
	if !slices.ContainsFunc(numbers, func(number int32) bool { return !have[number] }) {
		return false, nil
	}
	return true, s.requestSeasonListRefresh(ctx, seriesID, seasonNumber)
}

// queueSeasonsForArrivedEpisodes queues a refresh of each season where one of
// episodes, the series' episodes with a file, was stored ahead of its file. The
// provider may have listed later ones since. Each episode does so once.
func (s *MetadataService) queueSeasonsForArrivedEpisodes(ctx context.Context, seriesID string, episodes []*models.Episode) {
	if s.dbPool == nil {
		return
	}
	arrived := make(map[int][]string)
	for _, episode := range episodes {
		if episode.MetadataSource == episodeSourceAwaitingFile {
			arrived[episode.SeasonNumber] = append(arrived[episode.SeasonNumber], episode.ContentID)
		}
	}
	for seasonNumber, ids := range arrived {
		err := s.requestSeasonListRefresh(ctx, seriesID, seasonNumber)
		if err == nil {
			_, err = s.dbPool.Exec(ctx, `UPDATE episodes SET metadata_source = 'provider'
				WHERE content_id = ANY($1::text[]) AND metadata_source = $2`, ids, episodeSourceAwaitingFile)
		}
		if err != nil {
			slog.WarnContext(ctx, "metadata: queueing a season refresh for arrived episodes failed; the next sync retries", "component", "metadata",
				"series_id", seriesID, "season", seasonNumber, "error", err)
		}
	}
}

// requestSeasonListRefresh queues a refresh of the season, which stores its
// whole list. It has no cooldown: it also wakes debt parked for episodes the
// provider couldn't complete.
func (s *MetadataService) requestSeasonListRefresh(ctx context.Context, seriesID string, seasonNumber int) error {
	if s.refreshDebtRepo == nil {
		return nil
	}
	season, err := s.seasonRepo.GetBySeriesAndNumber(ctx, seriesID, seasonNumber)
	if errors.Is(err, catalog.ErrSeasonNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("loading season %d: %w", seasonNumber, err)
	}
	reasonMask := RefreshDebtReasonEpisodeIncomplete
	return s.refreshDebtRepo.RequestDue(ctx, RefreshTargetSeason, season.ContentID, refreshDebtPriority(reasonMask), reasonMask, time.Now().UTC(), 0)
}
