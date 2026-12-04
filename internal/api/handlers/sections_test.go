package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/sections/recipes"
)

type stubSectionEpisodeFetcher struct {
	calls int
	meta  map[string]sections.SectionItemMeta
}

func (s *stubSectionEpisodeFetcher) FetchEpisodesByContentIDs(_ context.Context, _ []string, _ catalog.AccessFilter) ([]*models.MediaItem, map[string]sections.SectionItemMeta, error) {
	s.calls++
	return nil, s.meta, nil
}

type stubSectionPlayableTargetResolver struct {
	query   catalog.PlayableTargetQuery
	targets map[string]string
}

func (s *stubSectionPlayableTargetResolver) ResolvePlayableTargets(_ context.Context, query catalog.PlayableTargetQuery) (map[string]string, error) {
	s.query = query
	return s.targets, nil
}

type countingSectionImageResolver struct {
	batchCalls  int
	singleCalls int
	variant     string
	paths       []string
}

func (r *countingSectionImageResolver) ResolveImageURL(_ context.Context, path string, variant string) string {
	r.singleCalls++
	return "single:" + variant + ":" + path
}

func (r *countingSectionImageResolver) ResolveImageURLs(_ context.Context, paths []string, variant string) map[string]string {
	resolved := r.ResolveImageURLsWithExpiry(context.Background(), paths, variant)
	urls := make(map[string]string, len(resolved))
	for path, value := range resolved {
		urls[path] = value.URL
	}
	return urls
}

func (r *countingSectionImageResolver) ResolveImageURLWithExpiry(_ context.Context, path string, variant string) catalog.ResolvedImageURL {
	r.singleCalls++
	return catalog.ResolvedImageURL{URL: "single:" + variant + ":" + path}
}

func (r *countingSectionImageResolver) ResolveImageURLsWithExpiry(_ context.Context, paths []string, variant string) map[string]catalog.ResolvedImageURL {
	r.batchCalls++
	r.variant = variant
	r.paths = append([]string{}, paths...)
	resolved := make(map[string]catalog.ResolvedImageURL, len(paths))
	for _, path := range paths {
		resolved[path] = catalog.ResolvedImageURL{URL: "resolved:" + path}
	}
	return resolved
}

// The default ebook and manga rows save with their media_scope, while the
// legacy filter_type key keeps its narrower, case-insensitive set.
func TestValidateSectionConfigBookMediaScopes(t *testing.T) {
	for _, scope := range []string{"ebook", "manga"} {
		config := json.RawMessage(`{"media_scope":"` + scope + `","match":"all","groups":[],"sort":{"field":"added_at","order":"desc"}}`)
		if msg, ok := validateSectionConfig(sections.SectionRecentlyReleased, config); !ok {
			t.Errorf("media_scope %s rejected: %s", scope, msg)
		}
	}
	if msg, ok := validateSectionConfig(sections.SectionRecentlyReleased, json.RawMessage(`{"filter_type":"Movie"}`)); !ok {
		t.Errorf("legacy filter_type Movie rejected: %s", msg)
	}
	if _, ok := validateSectionConfig(sections.SectionRecentlyReleased, json.RawMessage(`{"filter_type":"ebook"}`)); ok {
		t.Error("legacy filter_type ebook accepted")
	}
}

type stubSectionPreviewFetcher struct{ calls int }

func (s *stubSectionPreviewFetcher) FetchOne(context.Context, sections.ResolvedSection, *int, []int, int, string, catalog.AccessFilter) (sections.SectionWithItems, error) {
	s.calls++
	return sections.SectionWithItems{}, nil
}

// Preview rejects a config that save rejects with the same 400, before the
// fetcher runs, and still previews a config that save accepts.
func TestPreviewAdminSectionValidatesLikeSave(t *testing.T) {
	const valid = `{"media_scope":"series","match":"all","groups":[{"match":"all","rules":[{"field":"last_air_date","op":"lt","value":"2030-01-01"}]}],"sort":{"field":"last_air_date","order":"desc"}}`
	tests := []struct {
		name      string
		config    string
		wantCalls int
		wantCode  string
		// rejected is the request value the error message must not repeat.
		rejected string
	}{
		{"random sort", `{"media_scope":"series","match":"all","groups":[],"sort":{"field":"random","order":"desc"}}`, 0, "invalid_config", "random"},
		{"last_air_date not a date", `{"media_scope":"series","match":"all","groups":[{"match":"all","rules":[{"field":"last_air_date","op":"lt","value":"tomorrow"}]}],"sort":{"field":"added_at","order":"desc"}}`, 0, "invalid_config", ""},
		// The shared continue_type check decodes every config; a wrong-typed
		// key must not come back as the decoder's Go type names.
		{"wrong-typed media_scope", `{"media_scope":7}`, 0, "invalid_config", "Go struct field"},
		{"valid custom filter", valid, 1, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := &stubSectionPreviewFetcher{}
			h := &SectionHandler{previewFetcher: fetcher}
			_, err := h.previewAdminSection(context.Background(), AdminSectionPreviewRequest{SectionType: string(sections.SectionCustomFilter), Config: json.RawMessage(tt.config)}, catalog.AccessFilter{})
			if tt.wantCode == "" && err != nil {
				t.Fatalf("preview of a valid row failed: %v", err)
			}
			if tt.wantCode != "" {
				requirePreviewRejection(t, err, tt.wantCode, tt.rejected)
			}
			if fetcher.calls != tt.wantCalls {
				t.Errorf("fetcher calls = %d, want %d", fetcher.calls, tt.wantCalls)
			}
		})
	}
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

// A row type whose config is its recipe's own parameters is not parsed as a
// query definition. "New in 4K" carries {"sort":"recent"}, which a query
// parse reads as a legacy query sort and rejects, though the recipe allows it.
// Single-row create runs validateSectionConfig, so this is its check.
func TestValidateSectionConfigAcceptsRecipeParams(t *testing.T) {
	rec, ok := recipes.Get(string(sections.SectionFormatShowcase))
	if !ok {
		t.Fatal("format_showcase recipe not registered")
	}
	for _, preset := range rec.Definition().Presets {
		t.Run(preset.Key, func(t *testing.T) {
			if msg, ok := validateSectionConfig(sections.SectionFormatShowcase, preset.DefaultParams); !ok {
				t.Errorf("preset config %s rejected: %s", preset.DefaultParams, msg)
			}
		})
	}
}

// Preview runs the save check, so it previews "New in 4K" too.
func TestPreviewAdminSectionAcceptsRecipeParams(t *testing.T) {
	fetcher := &stubSectionPreviewFetcher{}
	h := &SectionHandler{previewFetcher: fetcher}
	req := AdminSectionPreviewRequest{SectionType: string(sections.SectionFormatShowcase), Config: json.RawMessage(`{"format":"4k","sort":"recent"}`)}
	if _, err := h.previewAdminSection(context.Background(), req, catalog.AccessFilter{}); err != nil {
		t.Fatalf("preview of New in 4K failed: %v", err)
	}
	if fetcher.calls != 1 {
		t.Errorf("fetcher calls = %d, want 1", fetcher.calls)
	}
}

// Rows that read their config as a query definition still reject one that
// does not parse: the same {"sort":"recent"} that format_showcase accepts is
// no query sort.
func TestValidateSectionConfigRejectsBadQueryDefinition(t *testing.T) {
	for _, typ := range []sections.SectionType{
		sections.SectionCustomFilter, sections.SectionGenre, sections.SectionRandom,
		sections.SectionRecentlyAdded, sections.SectionRecentlyReleased, sections.SectionContinueWatching,
		sections.SectionWatchlist, sections.SectionFavorites,
	} {
		t.Run(string(typ), func(t *testing.T) {
			msg, ok := validateSectionConfig(typ, json.RawMessage(`{"sort":"recent"}`))
			if ok {
				t.Fatal("config with an unsupported query sort accepted")
			}
			if msg != "sort.field is not supported" {
				t.Errorf("message = %q, want %q", msg, "sort.field is not supported")
			}
		})
	}
}

// requirePreviewRejection fails the test unless err is a 400 with the given
// code whose message does not repeat the rejected request value.
func requirePreviewRejection(t *testing.T, err error, wantCode, rejected string) {
	t.Helper()
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.Status != http.StatusBadRequest || apiErr.Code != wantCode {
		t.Fatalf("err = %v, want 400 %s", err, wantCode)
	}
	if rejected != "" && strings.Contains(apiErr.Message, rejected) {
		t.Errorf("message %q repeats the rejected value %q", apiErr.Message, rejected)
	}
}

// A row filtered to one library names it, so a client opens the row's cards
// there and catalog.scope_versions_to_library applies from Home. A row over
// no library or several names none, and so does a row whose library the
// viewer cannot reach: the config must not reveal it.
func TestBuildSectionsNamesARowsSingleLibrary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		access catalog.AccessFilter
		want   *int
	}{
		{"legacy filter", `{"filter_library_ids":[7]}`, catalog.AccessFilter{}, new(7)},
		{"query definition", `{"library_ids":[7]}`, catalog.AccessFilter{AllowedLibraryIDs: []int{3, 7}}, new(7)},
		{"several libraries", `{"library_ids":[7,8]}`, catalog.AccessFilter{}, nil},
		{"no library", `{}`, catalog.AccessFilter{}, nil},
		{"library outside the viewer's access", `{"library_ids":[7]}`, catalog.AccessFilter{AllowedLibraryIDs: []int{3}}, nil},
		{"disabled library", `{"library_ids":[7]}`, catalog.AccessFilter{DisabledLibraryIDs: []int{7}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &SectionHandler{episodeFetcher: &stubSectionEpisodeFetcher{}}
			response := handler.buildSections(t.Context(), []sections.SectionWithItems{{
				ResolvedSection: sections.ResolvedSection{ID: "row", SectionType: sections.SectionRecentlyAdded, Config: json.RawMessage(tc.config)},
				Items:           []*models.MediaItem{{ContentID: "movie", Type: "movie", Title: "Movie"}},
			}}, nil, tc.access, imagesize.Request{}, false)
			if len(response.Sections) != 1 {
				t.Fatalf("sections = %+v", response.Sections)
			}
			if got := response.Sections[0].LibraryID; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("library = %v, want %v", got, tc.want)
			}
		})
	}
}
