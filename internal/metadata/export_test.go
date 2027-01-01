package metadata

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// MatchWithProvidersForTest makes Process match against providers instead of
// the installed plugin chain, so tests outside the package can run the real
// scan and match path with stub providers.
func MatchWithProvidersForTest(s *MetadataService, language string, providers ...Provider) {
	s.hooks.process = func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
		req.Language = language
		return s.ProcessWithProviders(ctx, req, providers)
	}
}

// ResolveProvidersForTest makes every library's provider chain providers.
// Unlike MatchWithProvidersForTest, it also reaches the scan's check of
// changed NFO files, and Process itself runs.
func ResolveProvidersForTest(s *MetadataService, providers ...Provider) {
	s.hooks.process = nil
	s.staticProviders = providers
}

// contextRefreshDebtRepo refuses to record a failure on a finished context, as
// the database does.
type contextRefreshDebtRepo struct{ *fakeRefreshDebtRepo }

func (r contextRefreshDebtRepo) MarkFailure(ctx context.Context, contentID string, priority int, reasonMask int64, nextRefreshAt time.Time, attemptCount int, lastError string) error {
	return r.MarkTargetFailure(ctx, RefreshTargetItem, contentID, priority, reasonMask, nextRefreshAt, attemptCount, lastError)
}

func (r contextRefreshDebtRepo) MarkTargetFailure(ctx context.Context, targetType, contentID string, priority int, reasonMask int64, nextRefreshAt time.Time, attemptCount int, lastError string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.fakeRefreshDebtRepo.MarkTargetFailure(ctx, targetType, contentID, priority, reasonMask, nextRefreshAt, attemptCount, lastError)
}

// failingEpisodeProvider answers every episode request with fail's error.
type failingEpisodeProvider struct {
	*targetRefreshProvider
	fail func(context.Context) error
}

func (p failingEpisodeProvider) GetEpisodes(ctx context.Context, _ EpisodesRequest) ([]EpisodeResult, error) {
	return nil, p.fail(ctx)
}

// NewFailingRefreshForTest returns a service whose refreshes of the movie
// "movie-1" and the episode "episode-s05e03" fail with fail's error. Both owe a
// refresh now, at their fourth attempt. The returned function reads the debt of
// a target.
func NewFailingRefreshForTest(fail func(context.Context) error) (*MetadataService, func(targetType, contentID string) *models.MetadataRefreshDebt) {
	provider := &targetRefreshProvider{}
	h, _, _, episodeID := seedTargetRefreshHarness(provider)
	h.service.chainCache["0:episode"] = chainCacheEntry{
		providers: []Provider{failingEpisodeProvider{provider, fail}},
		expiresAt: time.Now().Add(time.Hour),
	}
	h.itemRepo.items["movie-1"] = &models.MediaItem{ContentID: "movie-1", Type: "movie", Status: "matched"}
	h.service.hooks.process = func(ctx context.Context, _ ProcessRequest) (*ProcessResult, error) {
		return nil, fail(ctx)
	}
	debts := newFakeRefreshDebtRepo()
	for _, target := range []models.MetadataRefreshDebt{
		{TargetType: RefreshTargetItem, ContentID: "movie-1", ReasonMask: RefreshDebtReasonCoreMetadataIncomplete},
		{TargetType: RefreshTargetEpisode, ContentID: episodeID, ReasonMask: RefreshDebtReasonEpisodeIncomplete},
	} {
		target.NextRefreshAt = time.Now()
		target.AttemptCount = 4
		debts.debts[fakeRefreshDebtKey(target.TargetType, target.ContentID)] = &target
	}
	h.service.refreshDebtRepo = contextRefreshDebtRepo{debts}
	return h.service, func(targetType, contentID string) *models.MetadataRefreshDebt {
		debt, _ := debts.GetTarget(context.Background(), targetType, contentID)
		return debt
	}
}
