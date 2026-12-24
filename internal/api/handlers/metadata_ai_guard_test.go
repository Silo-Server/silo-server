package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

type guardItemAccess struct{}

func (guardItemAccess) GetByID(_ context.Context, contentID string) (*models.MediaItem, error) {
	return &models.MediaItem{ContentID: contentID, Overview: "An overview."}, nil
}

func (guardItemAccess) EnsureAccessible(context.Context, string, catalog.AccessFilter) error {
	return nil
}

type guardPending struct{ language string }

func (p guardPending) PendingTranslationLanguageChecked(context.Context, *models.MediaItem, catalog.AccessFilter) (string, error) {
	return p.language, nil
}

func (p guardPending) PendingSeasonTranslationLanguageChecked(context.Context, *models.Season, catalog.AccessFilter) (string, error) {
	return p.language, nil
}

func (p guardPending) PendingEpisodeTranslationLanguageChecked(context.Context, *models.Episode, catalog.AccessFilter) (string, error) {
	return p.language, nil
}

type denyLimiter struct{}

func (denyLimiter) Allow(context.Context, string, ratelimit.Rate) ratelimit.AllowResult {
	return ratelimit.AllowResult{Allowed: false}
}
func (denyLimiter) Close() {}

// guardJobs is the translation job store behind the guard tests. active is
// the job a retry coalesces onto; RequestOnView's first read counts in
// reached and fails with errGuardPassed, so a request that passes every
// guard ends in a 500.
type guardJobs struct {
	translation.JobRepository
	active  *translation.Job
	reached int
}

var errGuardPassed = errors.New("passed every guard")

func (j *guardJobs) GetActiveJobByIdempotencyKey(context.Context, string) (*translation.Job, error) {
	return j.active, nil
}

func (j *guardJobs) ListJobsByContent(context.Context, string) ([]translation.Job, error) {
	j.reached++
	return nil, errGuardPassed
}

// guardContent reads every item as a movie, which has no children.
type guardContent struct{ translation.ContentReader }

func (guardContent) ItemText(_ context.Context, contentID string) (*translation.ItemText, error) {
	return &translation.ItemText{ContentID: contentID, Type: "movie"}, nil
}

var guardConfig = translation.Config{Enabled: true, Configured: true, ChatModel: "test-model", OnView: "auto"}

func newGuardHandlerWith(cfg translation.Config, jobs *guardJobs, pending string, limiter ratelimit.RateLimiter) *MetadataAIHandler {
	svc := translation.NewService(context.Background(), cfg, jobs, guardContent{}, nil, nil, nil, nil)
	h := NewMetadataAIHandler(svc)
	h.ItemAccess = guardItemAccess{}
	h.Pending = guardPending{language: pending}
	h.Limiter = limiter
	return h
}

func TestTranslateOnViewOnlyQueuesTheViewersPendingLanguage(t *testing.T) {
	userID := 7
	cases := []struct {
		name       string
		pending    string
		requested  string
		limiter    ratelimit.RateLimiter
		wantStatus int
		wantField  string
		reaches    bool
	}{
		{name: "nothing missing", pending: "", requested: "de", wantStatus: http.StatusBadRequest, wantField: "target_language"},
		{name: "another language", pending: "de", requested: "ja", wantStatus: http.StatusBadRequest, wantField: "target_language"},
		{name: "rate limited", pending: "de", requested: "de", limiter: denyLimiter{}, wantStatus: http.StatusTooManyRequests},
		{name: "matching language reaches the service", pending: "de", requested: "DE", wantStatus: http.StatusInternalServerError, reaches: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := &guardJobs{}
			h := newGuardHandlerWith(guardConfig, jobs, tc.pending, tc.limiter)
			_, err := h.TranslateOnView(context.Background(), catalog.AccessFilter{}, "item1", tc.requested, &userID)
			if (jobs.reached > 0) != tc.reaches {
				t.Fatalf("reached the service = %t, want %t", jobs.reached > 0, tc.reaches)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v, want *APIError", err)
			}
			if apiErr.Status != tc.wantStatus || apiErr.Field != tc.wantField {
				t.Fatalf("got status %d field %q (%s), want %d field %q", apiErr.Status, apiErr.Field, apiErr.Message, tc.wantStatus, tc.wantField)
			}
		})
	}
}

// Another account's job, or a job in a language this profile does not
// read, is never handed out in place of the refusal.
func TestTranslateOnViewKeepsOtherJobsToThemselves(t *testing.T) {
	userID, otherID := 7, 8
	cases := []struct {
		name      string
		pending   string
		requested string
		owner     *int
	}{
		{name: "another account's job", pending: "", requested: "de", owner: &otherID},
		{name: "a job nobody requested", pending: "", requested: "de"},
		{name: "a language the profile does not read", pending: "de", requested: "fr", owner: &userID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			active := &translation.Job{ID: 9, TargetKind: translation.TargetItem, ContentID: "item1", TargetLanguage: tc.requested, RequestedBy: tc.owner}
			h := newGuardHandlerWith(guardConfig, &guardJobs{active: active}, tc.pending, nil)
			job, err := h.TranslateOnView(context.Background(), catalog.AccessFilter{}, "item1", tc.requested, &userID)
			var apiErr *APIError
			if job != nil || !errors.As(err, &apiErr) || apiErr.Field != "target_language" {
				t.Fatalf("job = %#v, err = %v, want a target_language refusal", job, err)
			}
		})
	}
}
