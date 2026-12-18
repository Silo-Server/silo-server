package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

type fakeCustomOverlays struct {
	CustomOverlayService
	list        []overlays.CustomOverlay
	get         overlays.CustomOverlay
	syncRes     overlays.ItemsSyncResult
	badges      map[string][]overlays.CardBadge
	lastPrecond overlays.WritePrecondition
	lastPatched overlays.CustomOverlayInput
	lastUpserts []overlays.ItemAssignment
	badgeCalls  int
}

func (f *fakeCustomOverlays) List(context.Context, string) ([]overlays.CustomOverlay, error) {
	return f.list, nil
}
func (f *fakeCustomOverlays) ListDefinitions(context.Context) ([]overlays.CustomOverlay, error) {
	return f.list, nil
}
func (f *fakeCustomOverlays) GetBySlug(context.Context, string) (overlays.CustomOverlay, error) {
	return f.get, nil
}
func (f *fakeCustomOverlays) Create(_ context.Context, in overlays.CustomOverlayInput) (overlays.CustomOverlay, error) {
	now := time.Unix(10, 0).UTC()
	return overlays.CustomOverlay{
		CustomOverlayInput: in, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}, nil
}
func (f *fakeCustomOverlays) UpsertBySlug(_ context.Context, _ string, _ overlays.CustomOverlayInput, precond overlays.WritePrecondition) (overlays.CustomOverlay, bool, error) {
	f.lastPrecond = precond
	return f.get, false, nil
}
func (f *fakeCustomOverlays) UpdateBySlug(_ context.Context, _ string, precond overlays.WritePrecondition, build func(overlays.CustomOverlay) (overlays.CustomOverlayInput, error)) (overlays.CustomOverlay, error) {
	f.lastPrecond = precond
	next, err := build(f.get)
	if err != nil {
		return overlays.CustomOverlay{}, err
	}
	f.lastPatched = next
	out := f.get
	out.CustomOverlayInput = next
	return out, nil
}
func (f *fakeCustomOverlays) DeleteBySlug(_ context.Context, _ string, precond overlays.WritePrecondition) error {
	f.lastPrecond = precond
	return nil
}
func (f *fakeCustomOverlays) RequestRefresh(context.Context, string) (overlays.CustomOverlay, error) {
	return f.get, nil
}
func (f *fakeCustomOverlays) ReplaceItems(_ context.Context, _ string, assignments []overlays.ItemAssignment) (overlays.ItemsSyncResult, error) {
	f.lastUpserts = assignments
	return f.syncRes, nil
}
func (f *fakeCustomOverlays) ListBadgesForItems(context.Context, []string, overlays.AccessScope) (map[string][]overlays.CardBadge, error) {
	f.badgeCalls++
	return f.badges, nil
}

type failingCatalogAccess struct{}

func (failingCatalogAccess) ContextAccessFilter(context.Context, handlers.AccessFilterOptions) (catalogpkg.AccessFilter, error) {
	return catalogpkg.AccessFilter{}, errors.New("access resolver offline")
}

type stubAdminOverlayImages struct {
	OverlayImageService
	images []overlays.Image
}

func (s *stubAdminOverlayImages) HasStorage() bool { return true }
func (s *stubAdminOverlayImages) List(context.Context) ([]overlays.Image, error) {
	return s.images, nil
}

const testCustomOverlayImageRef = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.webp"

func newAdminOverlaysTestHarness(t *testing.T) (http.Handler, *fakeCustomOverlays) {
	t.Helper()
	deps := pilotDeps(nil, nil)
	now := time.Unix(100, 0).UTC()
	deletedRef := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210.webp"
	accent := "#f5c518"
	imgRef := testCustomOverlayImageRef
	fake := &fakeCustomOverlays{
		get: overlays.CustomOverlay{
			ID: 7, Revision: 3, CreatedAt: now, UpdatedAt: now,
			CustomOverlayInput: overlays.CustomOverlayInput{
				Slug: "imdb-top-250", Name: "IMDb Top 250", Label: "Top 250",
				Source: overlays.SourceItems, LabelMode: overlays.LabelModeRank,
				DefaultEnabled: true, DefaultPosition: "top-left",
				DefaultAccent: &accent, Image: &imgRef,
				ValueImages: map[string]string{"live": testCustomOverlayImageRef},
			},
		},
		list: []overlays.CustomOverlay{
			{
				ID: 7, Revision: 3, LastError: "internal sql detail", LastErrorCode: overlays.LastErrorRefreshFailed,
				CreatedAt: now, UpdatedAt: now,
				CustomOverlayInput: overlays.CustomOverlayInput{
					Slug: "imdb-top-250", Name: "IMDb Top 250", Label: "Top 250",
					Source: overlays.SourceRule, LabelMode: overlays.LabelModeStatic,
					QueryDefinition: json.RawMessage(`{"limit":10}`),
					DefaultEnabled:  true, DefaultPosition: "top-left",
					Image:       &deletedRef,
					ValueImages: map[string]string{"live": testCustomOverlayImageRef, "deleted": deletedRef},
					ManagedBy:   "kometa",
				},
			},
			{
				ID: 8, Revision: 1, LastError: "Backing collection was deleted", LastErrorCode: overlays.LastErrorCollectionDeleted,
				CreatedAt: now, UpdatedAt: now,
				CustomOverlayInput: overlays.CustomOverlayInput{
					Slug: "dead-collection", Name: "Deleted Collection", Label: "Dead",
					Source: overlays.SourceCollection, LabelMode: overlays.LabelModeStatic,
					DefaultEnabled: true, DefaultPosition: "bottom-left",
				},
			},
		},
		syncRes: overlays.ItemsSyncResult{ItemCount: 2, Matched: 2},
	}
	deps.CustomOverlays = fake
	deps.OverlayImages = &stubAdminOverlayImages{images: []overlays.Image{{Ref: testCustomOverlayImageRef, Name: "Top", Width: 64, Height: 64}}}
	return newTestHandler(t, deps), fake
}

func TestAdminOverlaysAuthAndETagPatch(t *testing.T) {
	h, fake := newAdminOverlaysTestHarness(t)

	// Member cannot access admin overlays or admin image list.
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/overlays", "", bearer(memberToken)), TypePermissionDenied)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/overlay-images", "", bearer(memberToken)), TypePermissionDenied)

	// Create returns 201 + Location + ETag.
	rec := do(t, h, http.MethodPost, Prefix+"/admin/overlays", `{"slug":"imdb-top-250","name":"IMDb Top 250","label":"Top 250","source":"items"}`, bearer(adminToken))
	if rec.Code != http.StatusCreated || rec.Header().Get("Location") != Prefix+"/admin/overlays/imdb-top-250" || rec.Header().Get("ETag") == "" {
		t.Fatalf("POST /admin/overlays = %d hdr=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}

	// PATCH and DELETE require If-Match (428 absent, 412 stale); ETag binds immutable ID + revision.
	requireProblem(t, do(t, h, http.MethodPatch, Prefix+"/admin/overlays/imdb-top-250", `{"name":"Renamed"}`, bearer(adminToken)), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodDelete, Prefix+"/admin/overlays/imdb-top-250", "", bearer(adminToken)), TypePreconditionRequired)
	requireProblem(t, do(t, h, http.MethodPatch, Prefix+"/admin/overlays/imdb-top-250", `{"name":"Renamed"}`, with(bearer(adminToken), "If-Match", `"stale"`)), TypePreconditionFailed)
	if adminOverlayTag(7, 3) == adminOverlayTag(8, 3) {
		t.Fatal("expected distinct ETags for distinct overlay IDs at the same revision")
	}

	// PATCH merge semantics: omitted fields keep existing values, explicit null clears
	// nullable fields, false clears booleans, and {} clears value_images.
	etag := do(t, h, http.MethodGet, Prefix+"/admin/overlays/imdb-top-250", "", bearer(adminToken)).Header().Get("ETag")
	patchBody := `{"name":"Renamed","default_enabled":false,"default_accent":null,"image":null,"value_images":{}}`
	rec = do(t, h, http.MethodPatch, Prefix+"/admin/overlays/imdb-top-250", patchBody, with(bearer(adminToken), "If-Match", etag))
	if rec.Code != http.StatusOK || fake.lastPrecond.ExpectedID != 7 || fake.lastPrecond.ExpectedRevision != 3 {
		t.Fatalf("PATCH = %d precond=%+v body=%s", rec.Code, fake.lastPrecond, rec.Body.String())
	}
	if fake.lastPatched.Name != "Renamed" || fake.lastPatched.Label != "Top 250" || fake.lastPatched.DefaultEnabled ||
		fake.lastPatched.DefaultAccent != nil || fake.lastPatched.Image != nil || len(fake.lastPatched.ValueImages) != 0 {
		t.Fatalf("PATCH merge mismatch: %+v", fake.lastPatched)
	}

	// Switching source drops the stored source-specific field the new source
	// cannot use, so a one-field PATCH converts a rule overlay to items.
	fake.get.Source = overlays.SourceRule
	fake.get.QueryDefinition = json.RawMessage(`{"match":"all","groups":[]}`)
	rec = do(t, h, http.MethodPatch, Prefix+"/admin/overlays/imdb-top-250", `{"source":"items"}`, with(bearer(adminToken), "If-Match", etag))
	if rec.Code != http.StatusOK || fake.lastPatched.Source != overlays.SourceItems || fake.lastPatched.QueryDefinition != nil {
		t.Fatalf("PATCH source switch = %d merged=%+v body=%s", rec.Code, fake.lastPatched, rec.Body.String())
	}

	// If-Match: * combined with If-None-Match keeps PreconditionMustExist + RejectIf
	// instead of pinning the observed revision (so concurrent non-excluded edits succeed).
	otherTag := adminOverlayTag(7, 1).String()
	rec = do(t, h, http.MethodPatch, Prefix+"/admin/overlays/imdb-top-250", `{"name":"Force"}`, with(with(bearer(adminToken), "If-Match", "*"), "If-None-Match", otherTag))
	if rec.Code != http.StatusOK || fake.lastPrecond.Mode != overlays.PreconditionMustExist || fake.lastPrecond.RejectIf == nil {
		t.Fatalf("PATCH If-Match:* + If-None-Match = %d precond=%+v", rec.Code, fake.lastPrecond)
	}
	if fake.lastPrecond.RejectIf(overlays.CustomOverlay{ID: 7, Revision: 9}) || !fake.lastPrecond.RejectIf(overlays.CustomOverlay{ID: 7, Revision: 1}) {
		t.Fatal("RejectIf must reject only excluded tags, not other revisions")
	}
}

func TestAdminOverlaysPutItemsRefreshAndConfig(t *testing.T) {
	h, fake := newAdminOverlaysTestHarness(t)

	// PUT If-None-Match: * fails with 412 on existing slug; plain PUT returns 200 + ETag.
	putBody := `{"name":"IMDb Top 250","label":"Top 250","source":"items"}`
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/admin/overlays/imdb-top-250", putBody, with(bearer(adminToken), "If-None-Match", "*")), TypePreconditionFailed)
	rec := do(t, h, http.MethodPut, Prefix+"/admin/overlays/imdb-top-250", putBody, bearer(adminToken))
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
		t.Fatalf("PUT = %d hdr=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}

	// PUT /items forwards external IDs; POST /refresh returns 202 + ETag.
	rec = do(t, h, http.MethodPut, Prefix+"/admin/overlays/imdb-top-250/items", `{"items":[{"imdb_id":"tt0111161","rank":1},{"tmdb_id":"238","type":"movie","value":"Classic"}]}`, bearer(adminToken))
	if rec.Code != http.StatusOK || len(fake.lastUpserts) != 2 || fake.lastUpserts[0].Ref.ImdbID != "tt0111161" || fake.lastUpserts[1].Ref.TmdbID != "238" {
		t.Fatalf("PUT /items = %d upserts=%+v body=%s", rec.Code, fake.lastUpserts, rec.Body.String())
	}
	rec = do(t, h, http.MethodPost, Prefix+"/admin/overlays/imdb-top-250/refresh", "", bearer(adminToken))
	if rec.Code != http.StatusAccepted || rec.Header().Get("ETag") == "" {
		t.Fatalf("POST /refresh = %d hdr=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}

	// Viewer overlay-config filters deleted image refs, drops broken collection overlays,
	// and omits internal admin fields.
	rec = do(t, h, http.MethodGet, Prefix+"/settings/overlay-config", "", bearer(memberToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings/overlay-config = %d %s", rec.Code, rec.Body.String())
	}
	var cfg OverlayConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil {
		t.Fatalf("decode overlay-config: %v", err)
	}
	if len(cfg.CustomOverlays) != 1 || cfg.CustomOverlays[0].ID != "custom:imdb-top-250" ||
		cfg.CustomOverlays[0].Image != "" || cfg.CustomOverlays[0].ValueImages["live"] != testCustomOverlayImageRef ||
		cfg.CustomOverlays[0].ValueImages["deleted"] != "" {
		t.Fatalf("unexpected custom_overlays in overlay-config: %+v", cfg.CustomOverlays)
	}
	if body := rec.Body.String(); strings.Contains(body, "query_definition") || strings.Contains(body, "last_error") || strings.Contains(body, "managed_by") {
		t.Fatalf("overlay-config leaked internal admin fields: %s", body)
	}
}

func TestAttachCustomOverlaysFailsClosedOnAccessError(t *testing.T) {
	fake := &fakeCustomOverlays{badges: map[string][]overlays.CardBadge{"movie-1": {{ID: "custom:top", Value: "Top"}}}}
	reg := &Registry{deps: Dependencies{CustomOverlays: fake, CatalogAccess: failingCatalogAccess{}}}
	card := CatalogItem{ContentID: "movie-1", Type: "movie"}
	reg.attachCustomOverlaysFromContext(context.Background(), &card)
	if fake.badgeCalls != 0 || len(card.CustomOverlays) != 0 {
		t.Fatalf("expected fail-closed skip on access error; calls=%d badges=%+v", fake.badgeCalls, card.CustomOverlays)
	}
}
