package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestResumeMovieAfterNewerEpisodeDB(t *testing.T) {
	f := newLatestParityFixture(t, 1, 1, 2)
	f.handler.sectionsFetcher = sections.NewFetcher(f.pool)
	f.handler.sectionsFetcher.StoreProvider = pgstore.NewPostgresProvider(f.pool)

	second := f.series[0] + "-e2"
	if err := f.store.SetProgressAt(t.Context(), f.session.ProfileID, second, 300, 2700, false, f.seededAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/UserItems/Resume?Limit=1&IncludeItemTypes=Movie", nil)
	rec := httptest.NewRecorder()
	f.handler.HandleResume(rec, req.WithContext(context.WithValue(req.Context(), compatSessionKey, f.session)))
	var page queryResultDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != f.handler.codec.EncodeStringID(EncodedIDItem, f.movies[0]) {
		t.Fatalf("expected one resume point for the movie, got %s", rec.Body)
	}
}

// resumeFilteringUserData serves a fixed in-progress list and hides a chosen
// set of media item IDs from FilterResumeProgress, recording how often the
// filter ran.
type resumeFilteringUserData struct {
	mockUserDataService
	entries     []upstreamProgress
	hidden      map[string]bool
	filterCalls int
	maxScanned  int // highest row index read across ListProgress pages
}

func (s *resumeFilteringUserData) ListProgress(_ context.Context, _ *Session, _ string, limit, offset int) ([]upstreamProgress, error) {
	if offset >= len(s.entries) {
		return nil, nil
	}
	end := min(offset+limit, len(s.entries))
	if end > s.maxScanned {
		s.maxScanned = end
	}
	return s.entries[offset:end], nil
}

func (s *resumeFilteringUserData) ListProgressFiltered(_ context.Context, _ *Session, _ string, _ []string, _ *int, limit, offset int) ([]upstreamProgress, error) {
	if offset >= len(s.entries) {
		return nil, nil
	}
	end := min(offset+limit, len(s.entries))
	return s.entries[offset:end], nil
}

func (s *resumeFilteringUserData) FilterResumeProgress(_ context.Context, _ *Session, entries []upstreamProgress) ([]upstreamProgress, error) {
	s.filterCalls++
	kept := make([]upstreamProgress, 0, len(entries))
	for _, entry := range entries {
		if s.hidden[entry.MediaItemID] {
			continue
		}
		kept = append(kept, entry)
	}
	return kept, nil
}

func resumeTestHandler(userData UserDataService, itemsByID map[string]*models.MediaItem) *ItemsHandler {
	codec := NewResourceIDCodec()
	return &ItemsHandler{
		content:  &stubContentService{detail: &upstreamItemDetail{}},
		userData: userData,
		itemRepo: &countingItemRepo{itemsByID: itemsByID},
		codec:    codec,
		mapper:   newMapper(codec, &config.Config{}),
	}
}

func dtoNames(dtos []baseItemDTO) []string {
	names := make([]string, 0, len(dtos))
	for _, dto := range dtos {
		names = append(names, dto.Name)
	}
	return names
}

// TestLoadProgressPage_BoundsScanForSparseVisibleSet pins the resumeScanMaxRows
// cap: a heavy watcher whose in-progress rows are almost all hidden by
// FilterResumeProgress must not page through the entire history looking to fill
// the visible page. Before the cap was made unconditional, the scan only stopped
// once len(items) >= limit, so a page that never fills walked every row.
//
// The general loop and the raw-offset fast path (default Continue Watching
// shape: no type/library filter, EnableTotalRecordCount=false, StartIndex=0)
// have separate scan loops, so each needs its own cap. The fast path is the
// branch the sections fallback hits in production.
func TestLoadProgressPage_BoundsScanForSparseVisibleSet(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query itemsQuery
	}{
		// EnableTotalRecordCount=true is the shape that previously forced the
		// full O(history) scan.
		{name: "general loop", query: itemsQuery{limit: 20, enableTotalRecordCount: true}},
		// Default shape → the raw-offset fast path (loop A), not the general loop.
		{name: "raw-offset fast path", query: itemsQuery{limit: 20}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const total = 5000
			entries := make([]upstreamProgress, 0, total)
			items := make(map[string]*models.MediaItem, total)
			hidden := make(map[string]bool, total)
			for i := 0; i < total; i++ {
				id := fmt.Sprintf("movie-%d", i)
				entries = append(entries, upstreamProgress{MediaItemID: id, PositionSeconds: 10, DurationSeconds: 100})
				items[id] = &models.MediaItem{ContentID: id, Type: "movie", Title: id}
				hidden[id] = true // everything dismissed → visible page never fills
			}
			userData := &resumeFilteringUserData{entries: entries, hidden: hidden}
			h := resumeTestHandler(userData, items)

			session := &Session{StreamAppUserID: 1, ProfileID: "profile-1"}
			_, _, err := h.loadProgressPage(context.Background(), session, "in_progress", tc.query, nil, nil)
			if err != nil {
				t.Fatalf("loadProgressPage: %v", err)
			}

			// The scan must stop near the cap, not walk all `total` rows. Allow one
			// extra batch of overshoot (the break fires after offset crosses the cap).
			const oneBatchOvershoot = 200
			if userData.maxScanned > resumeScanMaxRows+oneBatchOvershoot {
				t.Fatalf("scan not bounded: read %d rows, want <= %d", userData.maxScanned, resumeScanMaxRows+oneBatchOvershoot)
			}
			if userData.maxScanned >= total {
				t.Fatalf("scanned the entire history (%d rows); cap did not engage", userData.maxScanned)
			}
		})
	}
}

// TestLoadProgressPage_HugeLimitDoesNotPreallocate pins that a client-supplied
// Limit far beyond the profile's progress rows sizes nothing by Limit. Both
// scan loops used Limit as the result slice's capacity, so
// /Items?IsPlayed=true&Limit=100000000 asked for about 120 GB and crashed the
// server. Limit=math.MaxInt, which parseItemsQuery accepts, makes the unfixed
// make() panic at once, so the test catches a revert without measuring memory.
// The page must still hold every row.
func TestLoadProgressPage_HugeLimitDoesNotPreallocate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query itemsQuery
	}{
		{name: "raw-offset fast path", query: itemsQuery{limit: math.MaxInt}},
		{name: "general loop", query: itemsQuery{limit: math.MaxInt, enableTotalRecordCount: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := map[string]*models.MediaItem{
				"movie-1": {ContentID: "movie-1", Type: "movie", Title: "Movie One"},
				"movie-2": {ContentID: "movie-2", Type: "movie", Title: "Movie Two"},
			}
			userData := &resumeFilteringUserData{entries: []upstreamProgress{
				{MediaItemID: "movie-1", PositionSeconds: 100, DurationSeconds: 100, Completed: true},
				{MediaItemID: "movie-2", PositionSeconds: 100, DurationSeconds: 100, Completed: true},
			}}
			h := resumeTestHandler(userData, items)
			session := &Session{StreamAppUserID: 1, ProfileID: "profile-1"}

			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("loadProgressPage sized an allocation by Limit: %v", r)
				}
			}()
			dtos, _, err := h.loadProgressPage(context.Background(), session, "completed", tc.query, nil, nil)
			if err != nil {
				t.Fatalf("loadProgressPage: %v", err)
			}
			if got := dtoNames(dtos); len(got) != 2 || got[0] != "Movie One" || got[1] != "Movie Two" {
				t.Fatalf("names = %v, want [Movie One Movie Two]", got)
			}
		})
	}
}
