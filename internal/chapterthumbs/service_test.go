package chapterthumbs

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type testFileRepo struct {
	file           *models.MediaFile
	updateErr      error
	updateCalls    int
	failureUpdates []struct {
		retryAfter   time.Time
		failureCount int
		lastError    string
	}
}

func (r *testFileRepo) cloneFile() *models.MediaFile {
	if r.file == nil {
		return nil
	}
	cp := *r.file
	cp.Chapters = append([]models.MediaChapter(nil), r.file.Chapters...)
	return &cp
}

func (r *testFileRepo) GetByID(_ context.Context, id int) (*models.MediaFile, error) {
	if r.file == nil || r.file.ID != id {
		return nil, nil
	}
	return r.cloneFile(), nil
}

func (r *testFileRepo) TryLockChapterThumbnails(ctx context.Context, _ int) (context.Context, func(), bool, error) {
	return ctx, func() {}, true, nil
}

func (r *testFileRepo) ListMissingChapterThumbnails(context.Context, int, string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (r *testFileRepo) ListChapterThumbnailsAtOtherWidths(context.Context, int, string, int, bool) ([]*models.MediaFile, time.Time, error) {
	return nil, time.Time{}, nil
}

func (r *testFileRepo) ChapterThumbnailLibraryKey(context.Context) (string, error) {
	return "test-libraries", nil
}

func (r *testFileRepo) UpdateChapterThumbnailState(
	_ context.Context,
	fileID int,
	_ scanner.FileRevision,
	chapters []models.MediaChapter,
	fileFailure *scanner.ChapterThumbnailFailureState,
) (*models.MediaFile, error) {
	if r.file == nil || r.file.ID != fileID {
		return nil, nil
	}
	if r.updateErr != nil {
		return nil, r.updateErr
	}

	cp := *r.file
	cp.Chapters = append([]models.MediaChapter(nil), chapters...)
	if fileFailure != nil && fileFailure.Apply {
		cp.ChapterThumbnailRetryAfter = fileFailure.RetryAfter
		cp.ChapterThumbnailFailureCount = fileFailure.FailureCount
		cp.ChapterThumbnailLastError = fileFailure.LastError
	}
	r.file = &cp
	r.updateCalls++
	return r.cloneFile(), nil
}

func (r *testFileRepo) SetChapterThumbnailFailure(
	_ context.Context,
	fileID int,
	_ scanner.FileRevision,
	retryAfter time.Time,
	failureCount int,
	lastError string,
) error {
	if r.file == nil || r.file.ID != fileID {
		return nil
	}
	r.file.ChapterThumbnailRetryAfter = &retryAfter
	r.file.ChapterThumbnailFailureCount = failureCount
	r.file.ChapterThumbnailLastError = lastError
	r.failureUpdates = append(r.failureUpdates, struct {
		retryAfter   time.Time
		failureCount int
		lastError    string
	}{
		retryAfter:   retryAfter,
		failureCount: failureCount,
		lastError:    lastError,
	})
	return nil
}

type testFolderRepo struct {
	folder *models.MediaFolder
}

func (r *testFolderRepo) GetByID(context.Context, int) (*models.MediaFolder, error) {
	if r.folder == nil {
		return nil, nil
	}
	cp := *r.folder
	return &cp, nil
}

type testSettingsReader struct {
	values map[string]string
}

func (r testSettingsReader) Get(_ context.Context, key string) (string, error) {
	return r.values[key], nil
}
