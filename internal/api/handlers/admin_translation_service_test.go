package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/ai/jobrunner"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/models"
)

type adminTranslationRepo struct {
	translation.JobRepository
	job       translation.Job
	cancelled int
}

func (r *adminTranslationRepo) GetJob(context.Context, int64) (*translation.Job, error) {
	return &r.job, nil
}
func (r *adminTranslationRepo) FailJob(_ context.Context, _ int64, status translation.JobStatus, _ string) error {
	r.cancelled++
	r.job.Status = status
	return nil
}

// A cancellation names the item it was authorized for, so a job ID from
// another item is not found and nothing is canceled.
func TestAdminTranslationCancelBindsAuthorizedItem(t *testing.T) {
	repo := &adminTranslationRepo{job: translation.Job{ID: 7, ContentID: "owned", Status: jobrunner.StatusPending}}
	service := translation.NewService(t.Context(), translation.Config{}, repo, nil, nil, nil, make(chan struct{}, 1), nil)
	h := NewMetadataAIHandler(service)

	err := h.CancelAdminMetadataTranslation(t.Context(), "other", 7)
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != 404 || repo.cancelled != 0 {
		t.Fatalf("cross-item cancellation: %v calls=%d", err, repo.cancelled)
	}
	if err := h.CancelAdminMetadataTranslation(t.Context(), "owned", 7); err != nil || repo.cancelled != 1 || repo.job.Status != jobrunner.StatusCancelled {
		t.Fatalf("cancel: %v %#v", err, repo)
	}
}

type stubTranslationLibraryLookup struct{}

func (stubTranslationLibraryLookup) GetByID(_ context.Context, id int) (*models.MediaFolder, error) {
	return &models.MediaFolder{ID: id}, nil
}

type recordingAdminTranslationRepo struct {
	translation.JobRepository
	inserts int
}

func (*recordingAdminTranslationRepo) GetActiveJobByIdempotencyKey(context.Context, string) (*translation.Job, error) {
	return nil, nil
}

func (r *recordingAdminTranslationRepo) InsertJob(_ context.Context, job *translation.Job) error {
	r.inserts++
	job.ID = int64(r.inserts)
	return nil
}

func (*recordingAdminTranslationRepo) FailJob(context.Context, int64, translation.JobStatus, string) error {
	return nil
}

func TestAdminMetadataTranslationRejectsSyntheticLanguageTags(t *testing.T) {
	for _, tag := range []string{"en-x-1", "x-foo", "en-u-co-phonebk"} {
		repo := &recordingAdminTranslationRepo{}
		sem := make(chan struct{}, 1)
		sem <- struct{}{}
		svc := translation.NewService(t.Context(), guardConfig, repo, guardContent{}, nil, nil, sem, nil)
		h := NewMetadataAIHandler(svc)
		h.ItemAccess = guardItemAccess{}
		h.Libraries = stubTranslationLibraryLookup{}

		_, err := h.TranslateAdminMetadata(t.Context(), "item1", TranslateMetadataRequest{TargetLanguage: tag}, 7)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
			t.Errorf("TranslateAdminMetadata(%q) err = %v, want 400 APIError", tag, err)
		}

		_, err = h.TranslateLibraryMetadata(t.Context(), 3, tag, 7)
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Field != "target_language" {
			t.Errorf("TranslateLibraryMetadata(%q) err = %v, want 400 target_language APIError", tag, err)
		}
		if repo.inserts != 0 {
			t.Errorf("synthetic tag %q inserted %d job(s), want 0", tag, repo.inserts)
		}
	}
}
