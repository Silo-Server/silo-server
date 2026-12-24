package catalog

import (
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestFilterMediaFilesByAccessPresentationLibrary(t *testing.T) {
	first := &models.MediaFile{ID: 1, ContentID: "shared-movie", MediaFolderID: 1, Resolution: "1080p"}
	second := &models.MediaFile{ID: 2, ContentID: "shared-movie", MediaFolderID: 2, Resolution: "2160p"}
	files := []*models.MediaFile{first, second}
	libraryID := 2

	for _, tt := range []struct {
		name   string
		filter AccessFilter
		want   []*models.MediaFile
	}{
		{
			name:   "unset returns both accessible libraries",
			filter: AccessFilter{AllowedLibraryIDs: []int{1, 2}},
			want:   files,
		},
		{
			name:   "selected library without the scope keeps every version",
			filter: AccessFilter{AllowedLibraryIDs: []int{1, 2}, PresentationLibraryID: &libraryID},
			want:   files,
		},
		{
			name:   "scope without a selected library keeps every version",
			filter: AccessFilter{AllowedLibraryIDs: []int{1, 2}, ScopeFilesToLibrary: true},
			want:   files,
		},
		{
			name:   "selected library narrows accessible files",
			filter: AccessFilter{AllowedLibraryIDs: []int{1, 2}, PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true},
			want:   []*models.MediaFile{second},
		},
		{
			name:   "selected library without access restrictions",
			filter: AccessFilter{PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true},
			want:   []*models.MediaFile{second},
		},
		{
			name:   "selected library cannot bypass allowlist",
			filter: AccessFilter{AllowedLibraryIDs: []int{1}, PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true},
		},
		{
			name:   "selected library cannot bypass disabled libraries",
			filter: AccessFilter{DisabledLibraryIDs: []int{2}, PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true},
		},
		{
			name:   "selected library cannot bypass quality ceiling",
			filter: AccessFilter{MaxPlaybackQuality: "1080p", PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true},
		},
		{
			name:   "selected file cannot bypass library scope",
			filter: AccessFilter{AllowedLibraryIDs: []int{1, 2}, PresentationLibraryID: &libraryID, ScopeFilesToLibrary: true, SelectedFileID: first.ID},
			want:   []*models.MediaFile{second},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := FilterMediaFilesByAccess(files, tt.filter)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("files = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAccessFilterLibraryScope(t *testing.T) {
	cases := []struct {
		name      string
		requested []int
		allowed   []int
		disabled  []int
		wantIDs   []int
		wantNone  bool
	}{
		{name: "nil allowlist, no request is unrestricted"},
		{name: "nil allowlist, request kept", requested: []int{1, 2}, wantIDs: []int{1, 2}},
		{name: "nil allowlist, disabled only, no request leaves disabled to the caller", disabled: []int{2}},
		{name: "nil allowlist, request minus disabled", requested: []int{1, 2}, disabled: []int{2}, wantIDs: []int{1}},
		{name: "nil allowlist, only a disabled library requested", requested: []int{2}, disabled: []int{2}, wantNone: true},
		{name: "nil allowlist, nonexistent library requested", requested: []int{999}, wantIDs: []int{999}},
		{name: "empty allowlist, no request", allowed: []int{}, wantNone: true},
		{name: "empty allowlist, request", requested: []int{1}, allowed: []int{}, wantNone: true},
		{name: "allowlist, no request is the allowlist", allowed: []int{3, 4}, wantIDs: []int{3, 4}},
		{name: "allowlist, no request, minus disabled", allowed: []int{3, 4}, disabled: []int{4}, wantIDs: []int{3}},
		{name: "allowlist, no request, all disabled", allowed: []int{3}, disabled: []int{3}, wantNone: true},
		{name: "allowlist, overlapping request keeps request order", requested: []int{4, 1, 3}, allowed: []int{3, 4}, wantIDs: []int{4, 3}},
		{name: "allowlist, overlapping request deduplicates", requested: []int{3, 3}, allowed: []int{3}, wantIDs: []int{3}},
		{name: "allowlist, disjoint request", requested: []int{1}, allowed: []int{3}, wantNone: true},
		{name: "allowlist, nonexistent library requested", requested: []int{999}, allowed: []int{3}, wantNone: true},
		{name: "allowlist, overlap removed by disabled", requested: []int{3, 4}, allowed: []int{3, 4}, disabled: []int{3, 4}, wantNone: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			filter := AccessFilter{AllowedLibraryIDs: tc.allowed, DisabledLibraryIDs: tc.disabled}
			ids, none := filter.LibraryScope(tc.requested)
			if !slices.Equal(ids, tc.wantIDs) || (ids == nil) != (tc.wantIDs == nil) || none != tc.wantNone {
				t.Fatalf("LibraryScope(%v) = (%v, none=%v), want (%v, none=%v)", tc.requested, ids, none, tc.wantIDs, tc.wantNone)
			}
		})
	}
}

// A listing that checks the playback-quality ceiling reads what it reads
// without one: the same membership lookups and no media file. Any lookup of its
// own made every listing, count and filter value of a limited viewer several
// times slower on a large catalog (#6164).
func TestQualityCeilingAddsNoLookupToListings(t *testing.T) {
	viewers := map[string]AccessFilter{
		"every library":      {},
		"allowed libraries":  {AllowedLibraryIDs: []int{1, 2}},
		"disabled libraries": {DisabledLibraryIDs: []int{3}},
	}
	reads := map[string]func(AccessFilter) string{
		"catalog count": func(f AccessFilter) string {
			sql, _, _ := (&QueryExecutor{}).buildCountQuery(QueryDefinition{MediaScope: "movie"}, f)
			return sql
		},
		"library page": func(f AccessFilter) string {
			sql, _, _ := (&QueryExecutor{}).buildPreviewPageSQL(QueryDefinition{MediaScope: "movie", LibraryIDs: []int{2}}, f, 40, 0, false)
			return sql
		},
		"browse": func(f AccessFilter) string {
			plan, _, _ := (&BrowseRepository{}).buildBrowsePlan(BrowseFilters{Type: "movie", LibraryIDs: f.AllowedLibraryIDs, DisabledLibraryIDs: f.DisabledLibraryIDs, MaxPlaybackQuality: f.MaxPlaybackQuality, Limit: 40})
			return plan.fromClause + plan.whereClause
		},
		"filter values": func(f AccessFilter) string {
			_, where, _, _ := filterWhereClause(BrowseFilters{LibraryID: 2, LibraryIDs: f.AllowedLibraryIDs, DisabledLibraryIDs: f.DisabledLibraryIDs, MaxPlaybackQuality: f.MaxPlaybackQuality})
			return where
		},
		"calendar": func(f AccessFilter) string {
			sql, _ := (&CalendarRepository{}).buildListEventsQuery(CalendarFilter{AllowedLibraryIDs: f.AllowedLibraryIDs, DisabledLibraryIDs: f.DisabledLibraryIDs, MaxPlaybackQuality: f.MaxPlaybackQuality})
			return sql
		},
		"collection members": func(f AccessFilter) string {
			sql, _ := buildCountVisibleStoredMembersSQL([]string{"c"}, f)
			return sql
		},
	}
	for viewer, filter := range viewers {
		for name, read := range reads {
			limited := filter
			limited.MaxPlaybackQuality = "1080p"
			unlimited, sql := read(filter), read(limited)
			if !strings.Contains(sql, "movie_1080p_libraries") {
				t.Errorf("%s for a 1080p viewer of %s ignores the limit:\n%s", name, viewer, sql)
			}
			// The partial index makes one 4K library's page 50 times faster, and
			// a listing across a viewer's own libraries half again as slow.
			wantIndex := viewer == "every library" || name == "library page" || name == "filter values"
			if got := strings.Contains(sql, "movie_1080p_libraries > '{}'"); got != wantIndex {
				t.Errorf("%s for a 1080p viewer of %s matches the partial index: %t, want %t", name, viewer, got, wantIndex)
			}
			// A generic plan does not know the viewer's libraries, and made a
			// large library's pages twice as slow.
			if len(ruleQueryArgs(nil, sql, nil)) != 1 || len(ruleQueryArgs(nil, unlimited, nil)) != 0 {
				t.Errorf("%s for a 1080p viewer of %s is not planned for each run, or is without a limit", name, viewer)
			}
			for _, table := range []string{"media_files", "media_item_libraries"} {
				if strings.Count(sql, table) != strings.Count(unlimited, table) {
					t.Errorf("%s for a 1080p viewer of %s reads %s more than without a limit:\n%s", name, viewer, table, sql)
				}
			}
		}
	}
}
