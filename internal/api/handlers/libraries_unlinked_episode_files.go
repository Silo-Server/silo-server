package handlers

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// UnlinkedEpisodeFileView is one file that belongs to a series but to no episode.
type UnlinkedEpisodeFileView = scanner.UnlinkedEpisodeFile

// ListUnlinkedEpisodeFiles answers one page of the files that belong to a
// series but to no episode, plus the total matching the search across every
// page.
func (h *LibraryHandler) ListUnlinkedEpisodeFiles(ctx context.Context, search string, limit, offset int) ([]UnlinkedEpisodeFileView, int, error) {
	failed := apiError(http.StatusInternalServerError, "internal_error", "Failed to list unlinked episode files")
	if h.pool == nil {
		return nil, 0, failed
	}
	repo := scanner.NewFileRepository(h.pool)
	files, err := repo.ListUnlinkedEpisodeFiles(ctx, search, limit, offset)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "listing unlinked episode files", "component", "api", "error", err)
		return nil, 0, failed
	}
	total, err := repo.CountUnlinkedEpisodeFiles(ctx, search)
	if err != nil {
		slog.Log(ctx, ctxerr.LogLevel(ctx, err, slog.LevelError), "counting unlinked episode files", "component", "api", "error", err)
		return nil, 0, failed
	}
	return files, total, nil
}
