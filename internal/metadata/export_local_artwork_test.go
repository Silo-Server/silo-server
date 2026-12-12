package metadata

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Test seam of the multi-library local artwork write that the external test
// package drives.

// SetArtworkCommitHookForTest makes a write's commit of its observations call
// hook with the target type ("item", "season" or "episode") first; a non-nil
// error fails the commit. The returned function removes the hook.
func SetArtworkCommitHookForTest(hook func(targetType string) error) (restore func()) {
	testHookLocalArtworkCommit = hook
	return func() { testHookLocalArtworkCommit = nil }
}

// failingSeasonRepo and failingEpisodeRepo fail the writes of rows while fail is
// set and pass every call on otherwise.
type failingSeasonRepo struct {
	metadataSeasonRepo
	fail *atomic.Bool
}

func (r failingSeasonRepo) Upsert(ctx context.Context, season *models.Season) error {
	if r.fail.Load() {
		return errors.New("the season rows are down")
	}
	return r.metadataSeasonRepo.Upsert(ctx, season)
}

func (r failingSeasonRepo) BulkUpsert(ctx context.Context, seasons []*models.Season) error {
	if r.fail.Load() {
		return errors.New("the season rows are down")
	}
	return r.metadataSeasonRepo.BulkUpsert(ctx, seasons)
}

type failingEpisodeRepo struct {
	metadataEpisodeRepo
	fail *atomic.Bool
}

func (r failingEpisodeRepo) Upsert(ctx context.Context, episode *models.Episode) error {
	if r.fail.Load() {
		return errors.New("the episode rows are down")
	}
	return r.metadataEpisodeRepo.Upsert(ctx, episode)
}

func (r failingEpisodeRepo) BulkUpsert(ctx context.Context, seriesID string, episodes []*models.Episode) error {
	if r.fail.Load() {
		return errors.New("the episode rows are down")
	}
	return r.metadataEpisodeRepo.BulkUpsert(ctx, seriesID, episodes)
}

// FailChildRowWritesForTest makes the service's season and episode upserts fail
// while the returned flag is set.
func FailChildRowWritesForTest(s *MetadataService) *atomic.Bool {
	fail := new(atomic.Bool)
	s.seasonRepo = failingSeasonRepo{s.seasonRepo, fail}
	s.episodeRepo = failingEpisodeRepo{s.episodeRepo, fail}
	return fail
}

// EpisodeOrderWritesLockHeldForTest reports whether a session other than the
// caller's holds the series' episode order writes lock. It tries the lock on
// a connection of its own and gives it back at once.
func EpisodeOrderWritesLockHeldForTest(ctx context.Context, pool *pgxpool.Pool, seriesID string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, episodeOrderWritesLock(seriesID)).Scan(&got); err != nil {
		return false, err
	}
	return !got, nil
}

// StoreEmptyChildObservationsForTest stores, for each library in folders, the
// observation of a write that read the library's files and found no poster for
// the season and no still for the episode.
func StoreEmptyChildObservationsForTest(ctx context.Context, repo *LocalSidecarRepository, seriesID, seasonID, episodeID string, folders []int) error {
	for _, folder := range folders {
		for _, commit := range []artworkCommit{
			{ContentID: seasonID, TargetType: RefreshTargetSeason, ItemID: seriesID, Folder: folder,
				Slots: LocalArtworkView{ArtworkSlotPoster: {Known: true}}, Members: folders},
			{ContentID: episodeID, TargetType: RefreshTargetEpisode, ItemID: seriesID, Folder: folder,
				Slots: LocalArtworkView{ArtworkSlotStill: {Known: true}}, Members: folders},
		} {
			if err := repo.CommitArtworkObservations(ctx, commit); err != nil {
				return err
			}
		}
	}
	return nil
}

// PersistRemoteChildArtForTest runs the write of a refresh of the series in
// library folderID, which searched for local season and episode art, with a
// provider's remote poster for the season and still for the episode.
func PersistRemoteChildArtForTest(ctx context.Context, s *MetadataService, series *models.MediaItem, folderID, seasonNumber, episodeNumber int, posterURL, stillURL string) error {
	ctx = withLocalArtworkSearched(withChildArtworkViews(ctx, folderID), localArtworkSeason|localArtworkEpisode)
	_, _, err := s.persistSeasonAndEpisodeRows(ctx, series, canonicalIdentityProviderIDs(storedIdentityProviderIDs(series)), "en", "en",
		[]SeasonResult{{SeasonNumber: seasonNumber, Title: "Season 1", PosterPath: posterURL}},
		[]EpisodeResult{{SeasonNumber: seasonNumber, EpisodeNumber: episodeNumber, Title: "Pilot", StillPath: stillURL}},
		MergeReplaceUnlocked)
	return err
}
