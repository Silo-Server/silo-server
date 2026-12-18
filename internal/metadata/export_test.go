package metadata

import (
	"context"

	"github.com/jackc/pgx/v5"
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

func GuardSplitMovieForTest(ctx context.Context, tx pgx.Tx, id, status, file string, folderID int) error {
	return guardSplitMovie(ctx, tx, id, &splitMovieRead{status: status, folderID: folderID, files: []string{file}})
}
