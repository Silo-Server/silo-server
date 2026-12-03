package abs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

type staticThrottleSettings map[string]string

func (s staticThrottleSettings) Get(_ context.Context, key string) (string, error) {
	return s[key], nil
}

type playbackTestAccessResolver struct {
	admin bool
}

func (r playbackTestAccessResolver) ResolveABSAccess(context.Context, string, string) (catalog.AccessFilter, error) {
	return catalog.AccessFilter{}, nil
}

func (r playbackTestAccessResolver) ResolveABSOwnerAccess(context.Context, string, string) (catalog.AccessFilter, bool, error) {
	return catalog.AccessFilter{}, r.admin, nil
}

type recordingReleasePlanner struct {
	*fakeNodePlanner
	mu       sync.Mutex
	released []string
}

func (p *recordingReleasePlanner) ReleaseSession(sid string) {
	p.mu.Lock()
	p.released = append(p.released, sid)
	p.mu.Unlock()
}

func (p *recordingReleasePlanner) wasReleased(sid string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.released, sid)
}

type failingSetTranscodeStore struct {
	*hlsSessionStore
	setErr error
}

func (s *failingSetTranscodeStore) SetTranscodePlaybackSession(_ context.Context, _ string, _ HLSExecutor) error {
	return s.setErr
}

// Fractional PreciseDuration values and sub-second parts (Duration==0,
// PreciseDuration>0) must be accepted for HLS and preserved in FFmpeg opts and
// remote node start requests rather than truncated to whole seconds.
func TestHLSFractionalPreciseDurationPreserved(t *testing.T) {
	node := newFakeNode(t, 1, true, true)
	fx, _, _ := newHLSNodeFixture(t, node)
	ms := fx.h.deps.MediaStore.(*hlsMediaStore)
	ms.files = []*models.MediaFile{
		{ID: 1, FilePath: "/books/opus/part1.opus", Duration: 9, PreciseDuration: 9.6, CodecAudio: "opus", AudioChannels: 2},
		{ID: 2, FilePath: "/books/opus/part2.opus", Duration: 0, PreciseDuration: 0.7, CodecAudio: "opus", AudioChannels: 2},
	}

	session := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)
	if session["playMethod"] != float64(PlayMethodTranscode) {
		t.Fatalf("playMethod = %v, want %d (sub-second PreciseDuration part must not disqualify HLS)", session["playMethod"], PlayMethodTranscode)
	}
	starts := node.startRequests()
	if len(starts) != 1 || len(starts[0].AudiobookFiles) != 2 {
		t.Fatalf("starts = %+v", starts)
	}
	if starts[0].AudiobookFiles[0].DurationSeconds != 9.6 || starts[0].AudiobookFiles[1].DurationSeconds != 0.7 {
		t.Fatalf("node start durations = %+v, want 9.6 and 0.7", starts[0].AudiobookFiles)
	}

	localFx := newHLSFixture(t, nil, 9, 6)
	localMS := localFx.h.deps.MediaStore.(*hlsMediaStore)
	localMS.files = ms.files
	localSess := localFx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)
	if localSess["playMethod"] != float64(PlayMethodTranscode) {
		t.Fatalf("local playMethod = %v, want 2", localSess["playMethod"])
	}
	started := localFx.startedOpts()
	if len(started) != 1 || started[0].AudiobookFiles[0].Duration != 9.6 || started[0].AudiobookFiles[1].Duration != 0.7 {
		t.Fatalf("local transcode opts = %+v, want 9.6 and 0.7", started)
	}
}

// HEAD /hls/{sid}/output-N.ts relayed from a transcode node must return 200
// with headers and an empty body without copying the segment bytes.
func TestHLSHeadSegmentWritesNoBody(t *testing.T) {
	node := newFakeNode(t, 1, true, true)
	fx, _, _ := newHLSNodeFixture(t, node)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)

	router := chi.NewRouter()
	fx.h.Mount(router)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodHead, "/hls/"+sid+"/output-1.ts", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != hlsSegmentMimeType {
		t.Fatalf("HEAD /hls segment = %d %q, want 200 %q", rec.Code, rec.Header().Get("Content-Type"), hlsSegmentMimeType)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD /hls segment wrote %d body bytes (%q), want 0", rec.Body.Len(), rec.Body.String())
	}
}

// A node recipe card built for audiobook HLS must include ThrottleSeconds so
// rebuilt streams keep the operator's forward-buffer throttle.
func TestHLSNodeCardCarriesThrottleSeconds(t *testing.T) {
	r := chi.NewRouter()
	r.Post("/transcode/start", func(w http.ResponseWriter, r *http.Request) {
		var req transcodenode.TranscodeStartRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(transcodenode.TranscodeStartResponse{
			SessionID:       req.SessionID,
			Status:          "started",
			AudiobookFiles:  len(req.AudiobookFiles),
			ThrottleSeconds: req.ThrottleSeconds,
		})
	})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	node := &fakeNode{id: 1, features: true, confirm: true, server: srv}
	fx, _, recipes := newHLSNodeFixture(t, node)
	fx.h.hls.throttle = staticThrottleSettings{
		playback.TranscodeThrottleEnabledSettingKey: "true",
		playback.TranscodeThrottleSecondsSettingKey: strconv.Itoa(120),
	}

	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	card, ok, err := recipes.Lookup(t.Context(), hlsTransportID(sid))
	if err != nil || !ok {
		t.Fatalf("Lookup = %v, %v", ok, err)
	}
	if card.ThrottleSeconds != 120 {
		t.Fatalf("card.ThrottleSeconds = %d, want 120", card.ThrottleSeconds)
	}
}

// When SetTranscodePlaybackSession fails after a remote node accepted a start,
// the recipe card and planner reservation must be cleaned up.
func TestHLSSetTranscodeFailureCleansUpCardAndReservation(t *testing.T) {
	node := newFakeNode(t, 1, true, true)
	fx, planner, recipes := newHLSNodeFixture(t, node)
	recPlanner := &recordingReleasePlanner{fakeNodePlanner: planner}
	fx.h.hls.nodes.Planner = recPlanner
	failStore := &failingSetTranscodeStore{hlsSessionStore: fx.store, setErr: errors.New("db write failed")}
	fx.h.deps.PlaybackSessionStore = failStore
	fx.h.hls.store = failStore

	sess := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)
	sid, _ := sess["id"].(string)
	if sess["playMethod"] != float64(PlayMethodDirectPlay) {
		t.Fatalf("playMethod = %v, want direct fallback", sess["playMethod"])
	}
	if _, ok, _ := recipes.Lookup(t.Context(), hlsTransportID(sid)); ok {
		t.Fatal("orphan recipe card remained in Redis after SetTranscodePlaybackSession error")
	}
	if !recPlanner.wasReleased(sid) {
		t.Fatal("planner reservation was not released after SetTranscodePlaybackSession error")
	}
}

// When a book's files change on rescan, an existing local HLS transcode for an
// open session must be replaced rather than serving stale concat segments.
func TestHLSFileChangeInvalidatesLocalTranscode(t *testing.T) {
	fx := newHLSFixture(t, nil, 9, 6)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)
	if len(fx.startedOpts()) != 1 {
		t.Fatalf("initial starts = %d, want 1", len(fx.startedOpts()))
	}

	ms := fx.h.deps.MediaStore.(*hlsMediaStore)
	ms.files = []*models.MediaFile{
		{ID: 10, FilePath: "/books/opus/part1-v2.opus", Duration: 12, CodecAudio: "opus", AudioChannels: 2},
	}
	status, _, _ := fx.get(t, "/hls/"+sid+"/output.m3u8")
	if status != http.StatusOK {
		t.Fatalf("playlist status = %d, want 200", status)
	}
	if started := fx.startedOpts(); len(started) != 2 || started[1].AudiobookFiles[0].MediaFileID != 10 {
		t.Fatalf("expected transcode restart with new files; starts = %+v", started)
	}
}

// Admin DELETE /api/sessions/{id} on an open remote HLS session must stop the
// remote transcode and delete its Redis recipe card.
func TestDeleteOpenTranscodeSessionStopsRemoteNodeAndDeletesCard(t *testing.T) {
	node := newFakeNode(t, 1, true, true)
	fx, _, recipes := newHLSNodeFixture(t, node)
	sid, _ := fx.play(t, `{"supportedMimeTypes":["audio/mpeg"]}`)["id"].(string)

	openSess := fx.store.sessions[sid]
	openSess.PlayMethod = PlayMethodTranscode
	adminStore := &deleteReturningAdminStore{
		memAdminStore: &memAdminStore{},
		deletedRows:   []ABSPlaybackSession{openSess},
	}
	fx.h.deps.Admin = adminStore
	fx.h.deps.AccessResolver = playbackTestAccessResolver{admin: true}

	rec := dispatchABSWithParams(http.MethodDelete, "/api/sessions/"+sid, map[string]string{"id": sid}, nil, "7", "p-1", fx.h.handleDeleteSession)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/sessions/%s = %d %s", sid, rec.Code, rec.Body)
	}
	if stops := node.stopQueries(); len(stops) != 1 {
		t.Fatalf("remote node stops = %v, want 1 stop on admin session delete", stops)
	}
	if _, ok, _ := recipes.Lookup(t.Context(), hlsTransportID(sid)); ok {
		t.Fatal("recipe card still exists after admin deleted the open HLS session")
	}
}

type deleteReturningAdminStore struct {
	*memAdminStore
	deletedRows []ABSPlaybackSession
}

func (s *deleteReturningAdminStore) DeleteSessions(_ context.Context, _ []string) ([]ABSPlaybackSession, error) {
	return slices.Clone(s.deletedRows), nil
}

// Client-supplied lastUpdate values far in the future or overflowing int64 must
// be clamped to <= now so clients cannot poison progress ordering.
func TestProgressLastUpdateFutureClampedAndOverflowSafe(t *testing.T) {
	now := time.Now()
	huge := 1e30
	future := float64(now.Add(365 * 24 * time.Hour).UnixMilli())
	for _, tc := range []struct {
		name string
		val  float64
	}{
		{"float overflow 1e30", huge},
		{"far future +1y", future},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := progressBody{LastUpdate: &tc.val}
			p := b.patch(ctxAuth{UserID: "1", ProfileID: "p1"}, "book-1")
			if p.LastUpdate.IsZero() {
				t.Fatalf("LastUpdate was zero for %s", tc.name)
			}
			if p.LastUpdate.After(time.Now().Add(2 * time.Second)) {
				t.Fatalf("LastUpdate = %v, exceeds now (future poisoning)", p.LastUpdate)
			}
			if p.LastUpdate.Before(now.Add(-2 * time.Second)) {
				t.Fatalf("LastUpdate = %v, underflowed/wrapped around", p.LastUpdate)
			}
		})
	}
}

// When ApplyProgress fails during offline sync, the response must report
// success:false so the client retries instead of dropping its offline session.
func TestLocalSyncFailureReturnsErrorResult(t *testing.T) {
	c := newABSRouterClient(t)
	c.h.deps.ProgressStore = &failingProgressStore{ProgressStore: c.progress, applyErr: errors.New("db down")}

	body := `{"sessions":[{"id":"off-1","libraryItemId":"book","currentTime":120,"timeListening":30}]}`
	respBody := c.expect(http.MethodPost, "/api/session/local-all", body, http.StatusOK, "")
	var out struct {
		Results []localSyncResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(respBody), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || out.Results[0].Success {
		t.Fatalf("local-all on ApplyProgress failure = %+v, want success:false", out.Results)
	}
}

type failingProgressStore struct {
	ProgressStore
	applyErr error
}

func (s *failingProgressStore) ApplyProgress(_ context.Context, _ ProgressPatch) (*ProgressRow, error) {
	return nil, s.applyErr
}

// Year-in-review numBooksListened must count distinct books by content ID even
// when two books share a title.
func TestYearStatsCountsDistinctBooksByIDNotTitle(t *testing.T) {
	t0 := time.Date(2025, time.March, 10, 12, 0, 0, 0, time.UTC)
	sessions := []ABSPlaybackSession{
		{ID: "s1", ContentID: "book-a", TimeListeningSeconds: 120, StartedAt: t0},
		{ID: "s2", ContentID: "book-b", TimeListeningSeconds: 180, StartedAt: t0},
	}
	items := map[string]*models.MediaItem{
		"book-a": {ContentID: "book-a", Title: "Collected Essays"},
		"book-b": {ContentID: "book-b", Title: "Collected Essays"},
	}
	stats := yearStats(sessions, nil, items)
	if stats.NumBooksListened != 2 {
		t.Fatalf("NumBooksListened = %d, want 2 distinct books with identical titles", stats.NumBooksListened)
	}
}

// Removing a series whose name contains percent escapes from Continue Listening
// must not double-URL-decode the chi path parameter.
func TestContinueSeriesDoesNotDoubleUnescape(t *testing.T) {
	var seenName string
	ms := &seriesCaptureMediaStore{onSeries: func(name string) { seenName = name }}
	h := New(Dependencies{
		MediaStore:     ms,
		ProgressStore:  &fakeProgressStore{},
		AccessResolver: playbackTestAccessResolver{},
	})
	router := chi.NewRouter()
	router.Get("/api/me/series/{id}/remove-from-continue-listening", func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), ctxKey{}, ctxAuth{UserID: "1", ProfileID: "p1"})
		h.handleRemoveSeriesFromContinueListening(w, r.WithContext(ctx))
	})
	// "%2520" decodes once in chi to "%20"; a second PathUnescape turns it into " ".
	req := httptest.NewRequest(http.MethodGet, "/api/me/series/Foo%2520Bar/remove-from-continue-listening", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if seenName != "Foo%20Bar" {
		t.Fatalf("GetSeriesByName received %q, want %q (double unescaped)", seenName, "Foo%20Bar")
	}
}

type seriesCaptureMediaStore struct {
	noopMediaStore
	onSeries func(string)
}

func (s *seriesCaptureMediaStore) GetSeriesByName(_ context.Context, name string, _ catalog.AccessFilter) (Series, error) {
	s.onSeries(name)
	return Series{}, ErrNotFound
}

// PATCH /api/collections/{id} must reject an empty cleaned name (400), and
// public collection mutations must broadcast to SocketToLibrary rather than
// only the actor's principal audience.
func TestCollectionUpdateRejectsEmptyNameAndBroadcastsToLibrary(t *testing.T) {
	hb := newLibraryContentHarness(t, newCatalogStub("One", "Two"))
	code, created := hb.doJSON("1", http.MethodPost, "/api/collections", `{"name":"Favs","libraryId":"1","books":["b1"]}`)
	if code != http.StatusOK {
		t.Fatalf("create = %d %v", code, created)
	}
	id := created["id"].(string)

	msgs := hb.pub.messages()
	if len(msgs) == 0 || msgs[0].To.Kind != SocketToLibrary || msgs[0].To.LibraryID != "1" {
		t.Fatalf("collection_added audience = %+v, want SocketToLibrary(1)", msgs)
	}

	if code, _ := hb.do("1", http.MethodPatch, "/api/collections/"+id, `{"name":"<b>  </b>"}`); code != http.StatusBadRequest {
		t.Fatalf("PATCH empty HTML-only name = %d, want 400", code)
	}
}

// PATCH /api/playlists/{id} must validate reorder items before persisting
// name/description changes, and batch-add must reject books from another library.
func TestPlaylistUpdateAtomicAndBatchAddChecksLibrary(t *testing.T) {
	media := &crossLibCatalogStub{catalogStub: newCatalogStub("One", "Two")}
	media.books["b3"] = &models.MediaItem{ContentID: "b3", Type: "audiobook", Title: "Other Library Book"}
	media.otherLib = map[string]bool{"b3": true}

	hb := newLibraryContentHarness(t, media.catalogStub)
	// Replace media store on a dedicated router using crossLibCatalogStub.
	h := New(Dependencies{
		Config:          hb.cfg,
		TokenStore:      hb.tokens,
		MediaStore:      media,
		CollectionStore: hb.colls,
		PlaylistStore:   hb.plays,
		Publisher:       hb.pub,
		AccessResolver:  hb.owners,
	})
	r := chi.NewRouter()
	h.Mount(r)
	hb.router = r

	code, created := hb.doJSON("2", http.MethodPost, "/api/playlists", `{"name":"Roadtrip","libraryId":"1","items":[{"libraryItemId":"b1"}]}`)
	if code != http.StatusOK {
		t.Fatalf("create = %d %v", code, created)
	}
	id := created["id"].(string)

	// Send a rename alongside an invalid reorder (wrong length: 2 items vs 1).
	code, _ = hb.do("2", http.MethodPatch, "/api/playlists/"+id,
		`{"name":"ShouldNotPersist","items":[{"libraryItemId":"b1"},{"libraryItemId":"b2"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH invalid reorder = %d, want 400", code)
	}
	stored, err := hb.plays.GetPlaylist(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != "Roadtrip" {
		t.Fatalf("playlist name changed to %q despite 400 reorder rejection", stored.Name)
	}

	// b3 exists in the catalog (GetAudiobooksByIDs finds it) but is not in library 1.
	code, _ = hb.do("2", http.MethodPost, "/api/playlists/"+id+"/batch/add", `{"items":[{"libraryItemId":"b3"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("batch/add cross-library book = %d, want 400", code)
	}
}

type crossLibCatalogStub struct {
	*catalogStub
	otherLib map[string]bool
}

func (s *crossLibCatalogStub) AudiobooksInLibrary(_ context.Context, libraryID int64, ids []string, _ catalog.AccessFilter) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		if s.books[id] != nil && libraryID == 1 && !s.otherLib[id] {
			out[id] = true
		}
	}
	return out, nil
}

// Large page and itemsPerPage/limit parameters must be bounded without int
// overflow across session and library endpoints.
func TestPaginationOverflowAndHugeLimitBounds(t *testing.T) {
	c := newABSRouterClient(t)
	body := c.expect(http.MethodGet, "/api/me/listening-sessions?itemsPerPage=5000000&page=1000000000", "", http.StatusOK, "")
	var lsPage listeningSessionsPage
	if err := json.Unmarshal([]byte(body), &lsPage); err != nil {
		t.Fatal(err)
	}
	if lsPage.ItemsPerPage > 1000 {
		t.Fatalf("me listening sessions ItemsPerPage = %d, want <= 1000", lsPage.ItemsPerPage)
	}

	adminStore := &memAdminStore{}
	h := New(Dependencies{
		MediaStore:     &hlsMediaStore{filesMediaStore: filesMediaStore{contentID: "b1"}},
		Admin:          adminStore,
		AccessResolver: playbackTestAccessResolver{admin: true},
	})
	rec := dispatchABSWithParams(http.MethodGet, "/api/sessions?itemsPerPage=5000000&page=1000000000", nil, nil, "1", "p1", h.handleListSessions)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions = %d %s", rec.Code, rec.Body)
	}
	var adminPage adminSessionsPage
	if err := json.Unmarshal(rec.Body.Bytes(), &adminPage); err != nil {
		t.Fatal(err)
	}
	if adminPage.ItemsPerPage > 1000 {
		t.Fatalf("admin sessions ItemsPerPage = %d, want <= 1000", adminPage.ItemsPerPage)
	}
	if adminStore.query.Offset < 0 {
		t.Fatalf("admin sessions query.Offset = %d, overflowed to negative", adminStore.query.Offset)
	}

	// libraryPagingChecked must bound huge explicit limits.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/api/libraries/7/collections?limit=2000000000&page=0", nil)
	limit, _, ok := libraryPagingChecked(rec2, req2)
	if !ok {
		t.Fatalf("libraryPagingChecked unexpectedly failed: %d", rec2.Code)
	}
	if limit > 10000 {
		t.Fatalf("libraryPagingChecked limit = %d, want <= 10000", limit)
	}
}

// handlePlayStart must record the book's actual library ID (not the default
// first library), and buildSiloPlayMediaMetadata must populate subtitle,
// publishedDate, and seriesName sequence.
func TestPlayStartUsesBookLibraryAndPopulatesMetadata(t *testing.T) {
	relDate := "2022-05-14"
	seq := 2.0
	item := &models.MediaItem{
		ContentID:   "book-9",
		Title:       "Dune Messiah",
		Tagline:     "Chronicles of Arrakis",
		Year:        2022,
		ReleaseDate: &relDate,
		AudiobookSeries: []models.AudiobookSeriesMembership{
			{Name: "Dune", Index: &seq},
		},
	}
	store := &fakePlaybackSessionStore{}
	ms := &multiLibPlayMediaStore{
		libs: []AudiobookLibrary{
			{ID: 7, Name: "First"},
			{ID: 9, Name: "Second"},
		},
		item: item,
		files: []*models.MediaFile{
			{ID: 99, MediaFolderID: 9, FilePath: "/lib9/book.m4b", Duration: 600, CodecAudio: "aac"},
		},
	}
	h := New(Dependencies{
		MediaStore:           ms,
		PlaybackSessionStore: store,
		AccessResolver:       playbackTestAccessResolver{},
	})
	rec := dispatchABSWithParams(http.MethodPost, "/api/items/book-9/play", map[string]string{"libraryItemId": "book-9"},
		[]byte(`{"forceDirectPlay":true}`), "7", "p-1", h.handlePlayStart)
	if rec.Code != http.StatusOK {
		t.Fatalf("play = %d %s", rec.Code, rec.Body)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["libraryId"] != "9" {
		t.Fatalf("session libraryId = %v, want \"9\"", resp["libraryId"])
	}
	meta := buildSiloPlayMediaMetadata(item)
	if meta["subtitle"] != "Chronicles of Arrakis" {
		t.Fatalf("subtitle = %v, want %q", meta["subtitle"], "Chronicles of Arrakis")
	}
	if meta["publishedDate"] != "2022-05-14" {
		t.Fatalf("publishedDate = %v, want %q", meta["publishedDate"], "2022-05-14")
	}
	if sName, _ := meta["seriesName"].(string); !strings.Contains(sName, "#2") {
		t.Fatalf("seriesName = %q, want sequence #2", sName)
	}
}

type multiLibPlayMediaStore struct {
	noopMediaStore
	libs  []AudiobookLibrary
	item  *models.MediaItem
	files []*models.MediaFile
}

func (s *multiLibPlayMediaStore) ListAudiobookLibraries(_ context.Context, _ catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return s.libs, nil
}

func (s *multiLibPlayMediaStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	if id == s.item.ContentID {
		return s.item, nil
	}
	return nil, nil
}

func (s *multiLibPlayMediaStore) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	if id == s.item.ContentID {
		return s.files, nil
	}
	return nil, nil
}

// TestHLSReapMissingDoesNotKillReplacementTranscode guards S13: when shouldReap
// observes a missing transcode (ts == nil) and a concurrent segment request
// starts a fresh transcode before reapOne acquires the lifecycle lock, reapOne
// must not close the replacement transcode.
func TestHLSReapMissingDoesNotKillReplacementTranscode(t *testing.T) {
	fx := newHLSFixture(t, &fakeProgressStore{}, 600, 300)
	s := fx.h.hls
	const sid = "sess-reap-replacement"
	now := time.Now()
	s.mu.Lock()
	s.used[sid] = now
	s.mu.Unlock()

	reason := s.shouldReap(t.Context(), fx.store, sid, now, now)
	if reason != hlsReapMissing {
		t.Fatalf("shouldReap = %v, want hlsReapMissing", reason)
	}

	// Simulate a concurrent segment request starting a fresh transcode before
	// reapOne takes the lifecycle lock.
	files := []*models.MediaFile{
		{ID: 1, FilePath: "/books/opus/part1.opus", Duration: 600, CodecAudio: "opus", AudioChannels: 2},
		{ID: 2, FilePath: "/books/opus/part2.opus", Duration: 300, CodecAudio: "opus", AudioChannels: 2},
	}
	replacement, err := s.stream(t.Context(), sid, files, 0)
	if err != nil {
		t.Fatalf("start replacement stream: %v", err)
	}
	t.Cleanup(func() { s.end(sid) })

	s.reapOne(sid, now, reason)
	if got := s.tm.GetTranscodeSession(sid); got != replacement {
		t.Fatalf("replacement transcode was closed by stale hlsReapMissing reapOne (got=%v)", got)
	}
}

// TestBatchTaskConcurrentCloseNoPanic guards G7: Handler.Close racing with
// tryStartBatchTask must serialize WaitGroup.Add against WaitGroup.Wait.
func TestBatchTaskConcurrentCloseNoPanic(t *testing.T) {
	for range 25 {
		h := New(Dependencies{MediaStore: noopMediaStore{}})
		start := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			<-start
			h.Close()
		}()
		close(start)
		rec := httptest.NewRecorder()
		h.tryStartBatchTask(rec, func(context.Context) {})
		<-done
	}
}
