package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

// fakeLibraryAdmin is the seam double: it answers from fixed views, records
// the last command it received and fails wholesale when err is set.
type fakeLibraryAdmin struct {
	err       error
	libraries []handlers.LibraryView
	roots     []handlers.LibraryRootView
	unmatched []handlers.UnmatchedItemView
	// lastCreate, lastUpdate, lastReorder, lastOverride record commands.
	lastCreate      *handlers.LibraryCreateRequest
	lastUpdate      *handlers.LibraryUpdateRequest
	lastUpdateID    int
	lastUserID      int
	lastRootsQ      [4]int // libraryID, limit, offset, len(state)
	lastRootsSearch string
	lastSearch      string
	lastLimit       int
	lastOffset      int
	lastIgnored     bool
	// stage B commands.
	lastRefreshMode adminjob.LibraryRefreshMode
	lastPosterType  string
	lastPosterSize  int
}

func libraryFixture(id int, name string) handlers.LibraryView {
	warnAt := fixedTime()
	code := "empty_root"
	return handlers.LibraryView{
		ID: id, Paths: []string{"/media/" + strings.ToLower(name)}, Type: "movies", Name: name, Enabled: true,
		MetadataLanguage: "en", ChapterThumbnailsSupported: true, TrickplaySupported: true, TrailerKinds: []string{"trailer"}, RealtimeMonitoring: true, SortOrder: id - 1,
		PosterURL: "https://s3.example.test/poster.jpg", LastScannedAt: ptr(fixedTime()),
		ScanWarningCode: &code, ScanWarningMessage: ptr("Root is empty"), ScanWarningAt: &warnAt,
	}
}

func notFoundLibrary() error {
	return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Library not found"}
}

func (f *fakeLibraryAdmin) ListLibraries(context.Context) ([]handlers.LibraryView, error) {
	return f.libraries, f.err
}

func (f *fakeLibraryAdmin) CreateLibrary(_ context.Context, req handlers.LibraryCreateRequest) (handlers.LibraryView, error) {
	if f.err != nil {
		return handlers.LibraryView{}, f.err
	}
	f.lastCreate = &req
	v := libraryFixture(3, req.Name)
	v.Paths = req.Paths
	v.Type = req.Type
	v.DialogueProcessingEnabled = req.DialogueProcessingEnabled
	return v, nil
}

func (f *fakeLibraryAdmin) UpdateLibrary(_ context.Context, id, userID int, req handlers.LibraryUpdateRequest) (handlers.LibraryView, error) {
	if f.err != nil {
		return handlers.LibraryView{}, f.err
	}
	f.lastUpdate, f.lastUpdateID, f.lastUserID = &req, id, userID
	for i, v := range f.libraries {
		if v.ID == id {
			if req.Name != nil {
				v.Name = *req.Name
			}
			// The opt-in is the one member the double keeps, so a later list
			// shows what an update saved.
			if req.DialogueProcessingEnabled != nil {
				f.libraries[i].DialogueProcessingEnabled = *req.DialogueProcessingEnabled
				v.DialogueProcessingEnabled = *req.DialogueProcessingEnabled
			}
			return v, nil
		}
	}
	return handlers.LibraryView{}, notFoundLibrary()
}

func (f *fakeLibraryAdmin) DeleteLibrary(_ context.Context, id, userID int) (*models.AdminJob, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.lastUserID = userID
	for _, v := range f.libraries {
		if v.ID != id {
			continue
		}
		if v.Name == "Busy" {
			return nil, &handlers.APIError{Status: http.StatusConflict, Code: "conflict", Message: "A library deletion is already queued or running"}
		}
		return &models.AdminJob{ID: "job-1", JobType: "delete_library", Status: "queued", CreatedByUserID: userID,
			RequestPayload: json.RawMessage(`{"library_id":1}`), Message: "Queued library deletion", RequestedAt: fixedTime()}, nil
	}
	return nil, notFoundLibrary()
}

func (f *fakeLibraryAdmin) CheckLibraryMount(_ context.Context, id int) (handlers.LibraryMountCheckView, error) {
	if f.err != nil {
		return handlers.LibraryMountCheckView{}, f.err
	}
	for _, v := range f.libraries {
		if v.ID == id {
			return handlers.LibraryMountCheckView{Status: "healthy", LibraryID: id, LibraryName: v.Name, Healthy: true, CheckedAt: fixedTime(), Summary: "All 1 roots reachable",
				Roots: []handlers.LibraryMountCheckRootView{{Path: v.Paths[0], Reachable: true}}}, nil
		}
	}
	return handlers.LibraryMountCheckView{}, notFoundLibrary()
}

func (f *fakeLibraryAdmin) ConfirmEmptyRootCleanup(context.Context, int) error { return f.err }

func (f *fakeLibraryAdmin) ListMetadataMatchQueues(context.Context) ([]handlers.MetadataMatchQueueStatusView, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([]handlers.MetadataMatchQueueStatusView, 0, len(f.libraries))
	for _, v := range f.libraries {
		out = append(out, handlers.MetadataMatchQueueStatusView{LibraryID: v.ID, MovieCount: 2, TotalCount: 2, PendingCount: 1, ParkedCount: 1})
	}
	return out, nil
}

func (f *fakeLibraryAdmin) LibraryProviderDefaults(_ context.Context, libraryType string) (map[string][]handlers.ChainLevelEntryView, error) {
	if f.err != nil {
		return nil, f.err
	}
	return map[string][]handlers.ChainLevelEntryView{
		"movie": {{PluginInstallationID: 3, CapabilityID: "tmdb", ProviderSlug: "tmdb", Priority: 0, Enabled: true}},
	}, nil
}

func (f *fakeLibraryAdmin) ReorderLibraries(_ context.Context, entries []catalogpkg.FolderReorderEntry) error {
	panic("unused")
}

func (f *fakeLibraryAdmin) ListLibraryRoots(_ context.Context, libraryID int, state, search string, limit, offset int) ([]handlers.LibraryRootView, int, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	f.lastRootsQ = [4]int{libraryID, limit, offset, len(state)}
	f.lastRootsSearch = search
	roots := f.roots
	end := min(offset+limit, len(roots))
	return roots[offset:end], len(roots), nil
}

func (f *fakeLibraryAdmin) SetRootOverride(_ context.Context, userID int, req handlers.RootOverrideUpsertRequest) error {
	panic("unused")
}

func (f *fakeLibraryAdmin) DeleteRootOverride(_ context.Context, req handlers.RootOverrideDeleteRequest) error {
	panic("unused")
}

func (f *fakeLibraryAdmin) ListSkippedRoots(_ context.Context, search string, limit, offset int) ([]handlers.SkippedRootView, int, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	all := []handlers.SkippedRootView{{LibraryID: 1, LibraryName: "Movies", RootPath: "/media/movies/Extras", Reason: "no_media_files", SampleFilePath: "/media/movies/Extras/a.txt", FileCount: 3, FirstSeenAt: fixedTime(), LastSeenAt: fixedTime()}}
	f.lastSearch, f.lastLimit, f.lastOffset = search, limit, offset
	for i := range 2 {
		root := all[0]
		root.RootPath += strconv.Itoa(i)
		all = append(all, root)
	}
	return all[min(offset, len(all)):min(offset+limit, len(all))], len(all), nil
}

func (f *fakeLibraryAdmin) ListStaleIDs(_ context.Context, search string, limit, offset int) ([]handlers.StaleMediaIDView, int, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	f.lastLimit, f.lastOffset, f.lastSearch = limit, offset, search
	all := []handlers.StaleMediaIDView{
		{ContentID: "movie:heat-1995", LibraryID: 1, LibraryName: "Movies", Title: "Heat", Year: 1995, ContentType: "movie", Provider: "tmdb", ProviderID: "949",
			FirstSeenAt: "2026-01-02T03:04:05Z", LastSeenAt: "2026-01-02T03:04:05Z", FirstSeen: fixedTime(), LastSeen: fixedTime()},
		{ContentID: "movie:alien-1979", LibraryID: 1, LibraryName: "Movies", Title: "Alien", Year: 1979, ContentType: "movie", Provider: "imdb", ProviderID: "tt0078748",
			FirstSeenAt: "2026-01-02T03:04:05Z", LastSeenAt: "2026-01-02T03:04:05Z", FirstSeen: fixedTime(), LastSeen: fixedTime()},
		{ContentID: "series:lost-2004", LibraryID: 0, LibraryName: "", Title: "Lost", Year: 2004, ContentType: "series", Provider: "tvdb", ProviderID: "73739",
			FirstSeenAt: "2026-01-02T03:04:05Z", LastSeenAt: "2026-01-02T03:04:05Z", FirstSeen: fixedTime(), LastSeen: fixedTime()},
	}
	return all[offset:min(offset+limit, len(all))], len(all), nil
}

func (f *fakeLibraryAdmin) ListUnlinkedEpisodeFiles(_ context.Context, search string, limit, offset int) ([]handlers.UnlinkedEpisodeFileView, int, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	f.lastSearch, f.lastLimit, f.lastOffset = search, limit, offset
	all := []handlers.UnlinkedEpisodeFileView{
		{FileID: 42, ContentID: "series:lost-2004", Title: "Lost", Year: 2004, LibraryID: 2, LibraryName: "TV", FilePath: "/media/tv/Lost (2004)/Season 02/Lost - S02E00.mkv"},
		{FileID: 43, ContentID: "series:lost-2004", Title: "Lost", Year: 2004, LibraryID: 2, LibraryName: "TV", FilePath: "/media/tv/Lost (2004)/Specials/Lost - Making Of.mkv"},
	}
	return all[min(offset, len(all)):min(offset+limit, len(all))], len(all), nil
}

func (f *fakeLibraryAdmin) RematchStaleID(_ context.Context, contentID string) error { panic("unused") }

func (f *fakeLibraryAdmin) ListUnmatchedItems(_ context.Context, search string, ignored bool, limit, offset int) ([]handlers.UnmatchedItemView, int, error) {
	if f.err != nil {
		return nil, 0, f.err
	}
	f.lastSearch, f.lastIgnored, f.lastLimit, f.lastOffset = search, ignored, limit, offset
	rows := []handlers.UnmatchedItemView{}
	for _, r := range f.unmatched {
		if (r.IgnoredAt != nil) == ignored && strings.Contains(strings.ToLower(r.Title), strings.ToLower(search)) {
			rows = append(rows, r)
		}
	}
	return rows[offset:min(offset+limit, len(rows))], len(rows), nil
}

func (f *fakeLibraryAdmin) SetUnmatchedItemIgnored(_ context.Context, contentID string, ignored bool) error {
	if f.err != nil {
		return f.err
	}
	for i := range f.unmatched {
		if f.unmatched[i].ContentID != contentID {
			continue
		}
		switch {
		case !ignored:
			f.unmatched[i].IgnoredAt = nil
		case f.unmatched[i].IgnoredAt == nil:
			f.unmatched[i].IgnoredAt = ptr(fixedTime())
		}
		return nil
	}
	return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Item not found"}
}

func (f *fakeLibraryAdmin) PatchUnmatchedItemsIgnored(_ context.Context, ignoreIDs, unignoreIDs []string) (handlers.UnmatchedIgnoreBatchResult, error) {
	panic("unused")
}

func libraryDeps(t *testing.T) (Dependencies, *fakeLibraryAdmin) {
	t.Helper()
	return withLibraryAdmin(pilotDeps(nil, nil))
}

// withLibraryAdmin wires the library-management fake; the fixtures use it too.
func withLibraryAdmin(deps Dependencies) (Dependencies, *fakeLibraryAdmin) {
	roots := make([]handlers.LibraryRootView, 0, 3)
	for i, title := range []string{"Alien", "Blade Runner", "Heat"} {
		roots = append(roots, handlers.LibraryRootView{LibraryID: 1, LibraryName: "Movies", RootPath: "/media/movies/" + title, State: "resolved", InferredType: "movie",
			TypeConfidence: "high", Title: title, Year: 1979 + i, ObservedFiles: 1, Evidence: json.RawMessage(`{"k":1}`), FirstSeenAt: fixedTime(), LastSeenAt: fixedTime()})
	}
	roots[2].ActiveOverride = &handlers.LibraryRootOverrideView{ForcedTitle: "Heat", ForcedYear: 1995, Note: "checked"}
	roots[2].ContentID = "movie:heat-1995"
	fake := &fakeLibraryAdmin{
		libraries: []handlers.LibraryView{libraryFixture(1, "Movies"), libraryFixture(2, "Busy")},
		roots:     roots,
		unmatched: []handlers.UnmatchedItemView{
			{ContentID: "movie:a", Title: "Alpha", Year: 2001, ContentType: "movie", LibraryID: 1, LibraryName: "Movies", Status: "unmatched"},
			{ContentID: "movie:b", Title: "Beta", Year: 2002, ContentType: "movie", Status: "pending"},
			{ContentID: "movie:c", Title: "Gamma", Year: 2003, ContentType: "movie", LibraryID: 1, LibraryName: "Movies", Status: "ambiguous"},
			{ContentID: "movie:d", Title: "Delta", Year: 2004, ContentType: "movie", LibraryID: 1, LibraryName: "Movies", Status: "unmatched", IgnoredAt: ptr(fixedTime())},
		},
	}
	deps.LibraryAdmin = fake
	return deps, fake
}

func decodeJSON(t *testing.T, rec interface{ String() string }, into any) {
	t.Helper()
	if err := json.Unmarshal([]byte(rec.String()), into); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, rec.String())
	}
}

// unmatchedItemIgnoreFixtureCases pin the ignored view of the unmatched
// list and the mark that puts an item there. The ignore and unignore cases
// leave the shared fake as they found it.
func unmatchedItemIgnoreFixtureCases() []fixtureCase {
	problem := "#/components/schemas/Problem"
	return []fixtureCase{
		{name: "list_ignored_unmatched_items_ok", operationID: opListUnmatchedItems,
			scenario: "The items an admin marked as intentionally unmatched, each with when it was ignored.",
			method:   http.MethodGet, path: "/api/v2/libraries/unmatched-items?ignored=true", headers: bearer(adminToken),
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/UnmatchedItemCollection"},
		{name: "ignore_unmatched_item_ok", operationID: opIgnoreUnmatchedItem,
			scenario: "An admin marks an item as intentionally unmatched; ignoring an ignored item again is a no-op. Success answers 204 with no body.",
			method:   http.MethodPut, path: "/api/v2/libraries/unmatched-items/movie:d/ignore", headers: bearer(adminToken),
			status: http.StatusNoContent, assertHeaders: []string{"Cache-Control"}},
		{name: "ignore_unmatched_item_not_found", operationID: opIgnoreUnmatchedItem,
			scenario: "Ignoring an item the catalog does not hold.",
			method:   http.MethodPut, path: "/api/v2/libraries/unmatched-items/movie:missing/ignore", headers: bearer(adminToken),
			status: http.StatusNotFound, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: problem},
		{name: "unignore_unmatched_item_ok", operationID: opUnignoreUnmatchedItem,
			scenario: "Clearing the mark of an item that is not ignored leaves it as is. Success answers 204 with no body.",
			method:   http.MethodDelete, path: "/api/v2/libraries/unmatched-items/movie:b/ignore", headers: bearer(adminToken),
			status: http.StatusNoContent, assertHeaders: []string{"Cache-Control"}},
	}
}

// A regional Portuguese selection survives a create, an unrelated edit and a
// switch to the other variant. An existing plain Portuguese choice remains valid.
func TestLibraryPortugueseMetadataLanguageDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	folders := catalogpkg.NewFolderRepository(pool)
	deps, _ := libraryDeps(t)
	service := handlers.NewLibraryHandler(folders, nil, nil, pool, nil, t.Context())
	service.ScanQueue = scanqueue.NewService(scanqueue.NewRepository(pool), folders, nil, nil, t.Context(), 1, 1)
	deps.LibraryAdmin = service
	h := newTestHandler(t, deps)

	type libraryLanguage struct {
		ID               string `json:"id"`
		MetadataLanguage string `json:"metadata_language"`
		MetadataLocale   string `json:"metadata_locale"`
	}
	createBody, err := json.Marshal(map[string]any{
		"name": "Portuguese movies", "type": "movies", "paths": []string{t.TempDir()}, "metadata_locale": "pt-BR",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := do(t, h, http.MethodPost, Prefix+"/libraries", string(createBody), bearer(adminToken))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created libraryLanguage
	decodeJSON(t, rec.Body, &created)
	id, err := strconv.Atoi(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, id) })

	checkLanguage := func(saved libraryLanguage, wantLocale string) {
		t.Helper()
		folder, err := folders.GetByID(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		wantStored := "pt"
		if wantLocale != "" {
			wantStored = wantLocale
		}
		if saved.MetadataLanguage != "pt" || saved.MetadataLocale != wantLocale || folder.MetadataLanguage != wantStored {
			t.Fatalf("metadata language: API %q/%q, database %q, want pt/%q and %q",
				saved.MetadataLanguage, saved.MetadataLocale, folder.MetadataLanguage, wantLocale, wantStored)
		}
	}
	checkLanguage(created, "pt-BR")

	path := Prefix + "/libraries/" + created.ID
	for _, step := range []struct{ body, want string }{
		{`{"name":"Movies"}`, "pt-BR"},
		{`{"metadata_language":"pt","metadata_locale":"pt-PT"}`, "pt-PT"},
		{`{"metadata_language":"pt"}`, ""},
	} {
		rec := do(t, h, http.MethodPatch, path, step.body, bearer(adminToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("patch %s: %d %s", step.body, rec.Code, rec.Body)
		}
		var saved libraryLanguage
		decodeJSON(t, rec.Body, &saved)
		checkLanguage(saved, step.want)
	}
	requireProblem(t, do(t, h, http.MethodPatch, path, `{"metadata_locale":"pt-XX"}`, bearer(adminToken)), TypeValidationFailed)
}

func unlinkedEpisodeFileFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "list_unlinked_episode_files_ok", operationID: opListUnlinkedEpisodeFiles,
			scenario: "The first page of files that belong to a series but to no episode.",
			method:   http.MethodGet, path: "/api/v2/libraries/unlinked-episode-files?limit=1", headers: bearer(adminToken),
			status: http.StatusOK, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/UnlinkedEpisodeFileCollection"},
	}
}

// TestLibraryDialogueProcessingRoundTrip: an administrator saves the Watch
// Companion opt-in through createLibrary and updateLibrary and reads it on
// listLibraries. An update that leaves it out keeps it, and false saves with
// no AI provider behind the double.
func TestLibraryDialogueProcessingRoundTrip(t *testing.T) {
	deps, svc := libraryDeps(t)
	h := newTestHandler(t, deps)
	type libraryBody struct {
		ID                        string `json:"id"`
		DialogueProcessingEnabled bool   `json:"dialogue_processing_enabled"`
	}
	patch := func(body string) bool {
		t.Helper()
		rec := do(t, h, http.MethodPatch, Prefix+"/libraries/1", body, bearer(adminToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("PATCH %s: %d %s", body, rec.Code, rec.Body)
		}
		var lib libraryBody
		decodeJSON(t, rec.Body, &lib)
		return lib.DialogueProcessingEnabled
	}
	listed := func() bool {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/libraries", "", bearer(adminToken))
		var list struct {
			Items []libraryBody `json:"items"`
		}
		decodeJSON(t, rec.Body, &list)
		for _, lib := range list.Items {
			if lib.ID == "1" {
				return lib.DialogueProcessingEnabled
			}
		}
		t.Fatalf("library 1 is not listed: %s", rec.Body)
		return false
	}

	if listed() {
		t.Fatal("a library starts with the opt-in on")
	}
	if !patch(`{"dialogue_processing_enabled":true}`) || !listed() {
		t.Error("true did not read back true")
	}
	if !patch(`{"name":"Films"}`) || !listed() {
		t.Error("an update without the field changed it")
	}
	if patch(`{"dialogue_processing_enabled":false}`) || listed() {
		t.Error("false did not read back false")
	}

	for _, tc := range []struct {
		body string
		want bool
	}{{`{"paths":["/media/a"],"type":"movies","name":"A","dialogue_processing_enabled":true}`, true},
		{`{"paths":["/media/b"],"type":"movies","name":"B"}`, false}} {
		rec := do(t, h, http.MethodPost, Prefix+"/libraries", tc.body, bearer(adminToken))
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST %s: %d %s", tc.body, rec.Code, rec.Body)
		}
		var lib libraryBody
		decodeJSON(t, rec.Body, &lib)
		if lib.DialogueProcessingEnabled != tc.want || svc.lastCreate.DialogueProcessingEnabled != tc.want {
			t.Errorf("create %s: answered %v, sent on %v, want %v", tc.body, lib.DialogueProcessingEnabled, svc.lastCreate.DialogueProcessingEnabled, tc.want)
		}
	}
}
