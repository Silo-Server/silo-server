package jellycompat

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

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

func TestPlayedItemsPagination(t *testing.T) {
	userData := &resumeFilteringUserData{}
	items := map[string]*models.MediaItem{"series-1": {ContentID: "series-1", Type: "series", TvdbID: "999"}}
	episodes := &mixedBrowseEpisodes{}
	content := &equivalencePageContent{details: make(map[string]*upstreamItemDetail)}
	var names []string
	for i := range 210 {
		id := fmt.Sprintf("movie-%d", i)
		if i == 199 || i == 200 {
			id = fmt.Sprintf("episode-%d", i)
			episodes.all = append(episodes.all, &models.Episode{ContentID: id, SeriesID: "series-1", Title: id, TvdbID: strconv.Itoa(i)})
			detail := richTestDetail(id, "episode", id)
			detail.TvdbID = strconv.Itoa(i)
			content.details[id] = &detail
		} else {
			items[id] = &models.MediaItem{ContentID: id, Type: "movie", Title: id, ImdbID: fmt.Sprintf("tt%d", i)}
			detail := richTestDetail(id, "movie", id)
			detail.ImdbID = items[id].ImdbID
			content.details[id] = &detail
		}
		userData.entries = append(userData.entries, upstreamProgress{MediaItemID: id, Completed: true})
		names = append(names, id)
	}
	h := resumeTestHandler(userData, items)
	h.episodeRepo = episodes
	h.content = content
	// The catalog detail carries the profile's localized title.
	content.details["movie-0"].Title = "Le film"
	names[0] = "Le film"
	for _, tc := range []struct {
		params            string
		start, end, total int
	}{
		{"", 0, 210, 210},
		{"&Limit=0", 0, 0, 210},
		{"&StartIndex=3", 3, 210, 210},
		{"&StartIndex=3&Limit=2", 3, 5, 210},
		{"&StartIndex=3&EnableTotalRecordCount=false", 3, 210, 0},
		{"&StartIndex=3&Limit=2&EnableTotalRecordCount=false", 3, 5, 0},
	} {
		got := performItemsRequest(t, h, "/Items?recursive=true&IsPlayed=true&fields=ProviderIds"+tc.params)
		if got.StartIndex != tc.start || got.TotalRecordCount != tc.total || !slices.Equal(dtoNames(got.Items), names[tc.start:tc.end]) {
			t.Fatalf("%q: got %d items at %d, total %d; want items [%d:%d], total %d", tc.params, len(got.Items), got.StartIndex, got.TotalRecordCount, tc.start, tc.end, tc.total)
		}
		if tc.params == "" {
			if content.batchCalls != 2 || content.perItemCalls != 0 {
				t.Errorf("210 watched items: %d batches, %d single lookups", content.batchCalls, content.perItemCalls)
			}
			limited := performItemsRequest(t, h, "/Items?recursive=true&IsPlayed=true&fields=ProviderIds&Limit=24")
			movie := got.Items[0]
			if !movie.CanDownload || !movie.HasSubtitles || movie.Container != "mkv" || marshalItemJSON(t, movie) != marshalItemJSON(t, limited.Items[0]) {
				t.Errorf("watched movie differs from playable paged item: %s", marshalItemJSON(t, movie))
			}
			for _, check := range []struct {
				index     int
				key, want string
			}{{198, "Imdb", "tt198"}, {199, "Tvdb", "199"}, {200, "Tvdb", "200"}, {201, "Imdb", "tt201"}} {
				if ids := got.Items[check.index].ProviderIDs; ids[check.key] != check.want {
					t.Errorf("item %d: ProviderIds = %v, want %s=%s", check.index, ids, check.key, check.want)
				}
			}
		}
	}
	got := performItemsRequest(t, h, "/Items?IsPlayed=true&Fields=ProviderIds,People")
	for _, i := range []int{198, 201} {
		if len(got.Items) <= i || len(got.Items[i].People) == 0 {
			t.Errorf("item %d missing requested People", i)
		}
	}
}

func TestPlayedItemsDetailFailure(t *testing.T) {
	userData := &resumeFilteringUserData{}
	items := make(map[string]*models.MediaItem)
	for i := range 210 {
		id := fmt.Sprintf("movie-%d", i)
		items[id] = &models.MediaItem{ContentID: id, Type: "movie", Title: id}
		userData.entries = append(userData.entries, upstreamProgress{MediaItemID: id, Completed: true})
	}
	h := resumeTestHandler(userData, items)
	content := newEquivalenceContent(true)
	h.content = content
	const path = "/Items?IsPlayed=true&Fields=MediaSources"
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, collectionsTestSession()))
	rec := httptest.NewRecorder()
	h.HandleItems(rec, req)
	if rec.Code != http.StatusBadGateway || content.batchCalls != 1 || content.perItemCalls != 0 {
		t.Errorf("failed import: HTTP %d, %d batches, %d single lookups", rec.Code, content.batchCalls, content.perItemCalls)
	}
	page := performItemsRequest(t, h, path+"&Limit=2")
	if len(page.Items) != 2 || !page.Items[1].CanDownload {
		t.Error("explicit page lost playable fallback")
	}
}

// A rewatch moves the last row ahead of the first batch after the read returns.
type rewatchingUserData struct {
	resumeFilteringUserData
}

func (s *rewatchingUserData) ListProgress(ctx context.Context, session *Session, status string, limit, offset int) ([]upstreamProgress, error) {
	rows, err := s.resumeFilteringUserData.ListProgress(ctx, session, status, limit, offset)
	if offset == 0 {
		last := len(s.entries) - 1
		s.entries = append([]upstreamProgress{s.entries[last]}, s.entries[:last]...)
	}
	return rows, err
}

func TestWatchedImportDuringRewatch(t *testing.T) {
	data := &rewatchingUserData{}
	items := make(map[string]*models.MediaItem)
	var want []string
	for i := range 210 {
		id := fmt.Sprintf("movie-%d", i)
		items[id] = &models.MediaItem{ContentID: id, Type: "movie", Title: id}
		data.entries = append(data.entries, upstreamProgress{MediaItemID: id, Completed: true})
		want = append(want, id)
	}
	h := resumeTestHandler(data, items)
	got := performItemsRequest(t, h, "/Items?IsPlayed=true")
	if len(got.Items) != len(want) || got.TotalRecordCount != len(want) {
		t.Fatalf("got %d items, total %d, want %d", len(got.Items), got.TotalRecordCount, len(want))
	}
	for i, name := range dtoNames(got.Items) {
		if name != want[i] {
			t.Fatalf("item %d = %q, want %q", i, name, want[i])
		}
	}
}
