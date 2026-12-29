package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
)

type stubSectionEpisodeFetcher struct {
	calls int
	meta  map[string]sections.SectionItemMeta
}

func (s *stubSectionEpisodeFetcher) FetchEpisodesByContentIDs(_ context.Context, _ []string, _ catalog.AccessFilter) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error) {
	s.calls++
	return nil, s.meta, nil
}

type recordingBulkSectionRepo struct{ created []*sections.PageSection }

func (r *recordingBulkSectionRepo) CreateMany(_ context.Context, rows []*sections.PageSection) error {
	r.created = append(r.created, rows...)
	return nil
}

// Bulk create rejects what single-row create rejects, before any row is
// stored, and still stores a config single-row create accepts.
func TestBulkCreateAdminSectionsValidatesLikeSingleCreate(t *testing.T) {
	tests := []struct {
		name        string
		sectionType sections.SectionType
		config      string
		wantRows    int
	}{
		{"random sort", sections.SectionCustomFilter, `{"media_scope":"series","match":"all","groups":[],"sort":{"field":"random","order":"desc"}}`, 0},
		{"valid custom filter", sections.SectionCustomFilter, `{"media_scope":"series","match":"all","groups":[],"sort":{"field":"added_at","order":"desc"}}`, 2},
		{"New in 4K preset", sections.SectionFormatShowcase, `{"format":"4k","sort":"recent"}`, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &recordingBulkSectionRepo{}
			h := &SectionBulkHandler{Repo: repo}
			_, err := h.BulkCreateAdminSections(context.Background(), AdminSectionBulkCreate{
				Scope: adminSectionScopeLibrary, LibraryIDs: []int{1, 2}, SectionType: string(tt.sectionType),
				Title: "Row", Config: json.RawMessage(tt.config), Enabled: true,
			})
			if tt.wantRows == 0 {
				apiErr, ok := errors.AsType[*APIError](err)
				if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Code != "bad_request" {
					t.Fatalf("err = %v, want 400 bad_request", err)
				}
			} else if err != nil {
				t.Fatalf("bulk create failed: %v", err)
			}
			if len(repo.created) != tt.wantRows {
				t.Errorf("rows stored = %d, want %d", len(repo.created), tt.wantRows)
			}
		})
	}
}
