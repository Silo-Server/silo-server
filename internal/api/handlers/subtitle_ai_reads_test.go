package handlers

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles/ai"
)

func TestSubtitleAIReadsAuthorizeBeforeJobs(t *testing.T) {
	// An empty repository would panic if a denied list reached persistence.
	h := NewSubtitleAIHandler(ai.NewService(t.Context(), ai.Config{}, nil, nil, nil, nil, nil, nil, nil, "", nil, nil))
	h.FileAuthorizer = &MediaFileAuthorizer{FileResolver: stubMediaFileResolver{file: &models.MediaFile{ID: 42, ContentID: "movie"}}, ItemAccess: stubItemAccessChecker{err: catalog.ErrItemNotFound}}
	_, err := h.ListSubtitleAIJobs(t.Context(), catalog.AccessFilter{UserID: 7}, 42)
	if e, ok := errors.AsType[*APIError](err); !ok || e.Status != 404 {
		t.Fatalf("access error: %v", err)
	}
}
