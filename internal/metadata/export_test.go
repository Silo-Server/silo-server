package metadata

import (
	"context"
	"sync"

	"github.com/Silo-Server/silo-server/internal/models"
)

// ProcessMovieClaimForTest runs a claimed job on the test goroutine so
// callbacks can use fixture helpers that call testing.T.Fatal.
func (w *MatchWorker) ProcessMovieClaimForTest(ctx context.Context, job models.MovieMatchJob) bool {
	defer w.releaseMovieLeases([]models.MovieMatchJob{job})
	return w.processQueuedMovieFile(w.withSearchIndexProvider(ctx), job, &sync.Map{})
}

// MatchWithProvidersForTest makes Process match against providers instead of
// the installed plugin chain, so tests outside the package can run the real
// scan and match path with stub providers.
func MatchWithProvidersForTest(s *MetadataService, language string, providers ...Provider) {
	s.hooks.process = func(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
		req.Language = language
		return s.ProcessWithProviders(ctx, req, providers)
	}
}

func SetFileContentUpdaterForTest(s *MetadataService, files FileContentUpdater) {
	s.fileRepo = files
}
