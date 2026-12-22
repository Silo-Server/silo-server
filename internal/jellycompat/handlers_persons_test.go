package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type testPersonSearchSource struct {
	people []models.Person
}

func (s *testPersonSearchSource) SearchVisible(_ context.Context, _ string, _ bool, limit, offset int, _ catalog.AccessFilter, _ bool) ([]models.Person, int, error) {
	return slicePage(s.people, offset, limit), len(s.people), nil
}

func (s *testPersonSearchSource) SearchVisibleWithOptions(_ context.Context, opts catalog.PersonSearchOptions) ([]models.Person, int, error) {
	return slicePage(s.people, opts.Offset, opts.Limit), len(s.people), nil
}

// TestPersonsHonorFieldsAndImageOptions: /Persons sends a biography only for
// Fields=Overview and a Primary image tag only when the image options allow
// it, as Jellyfin does. /Persons/{name} still sends the biography and the
// Primary tag, whatever the image options.
func TestPersonsHonorFieldsAndImageOptions(t *testing.T) {
	h := &PersonsHandler{
		personRepo: &testPersonSearchSource{people: []models.Person{{ID: 10, Name: "Jane Doe", Bio: "A biography.", PhotoPath: "people/10.jpg"}}},
		codec:      NewResourceIDCodec(),
		serverID:   "srv-1",
		imageTags:  newImageTagSigner("test-secret"),
	}
	session := collectionsTestSession()
	for _, tc := range []struct {
		query           string
		wantBio, wantIm bool
	}{
		{"", false, true},
		{"?Fields=Overview", true, true},
		{"?EnableImages=false", false, false},
		{"?ImageTypeLimit=0", false, false},
		{"?EnableImageTypes=Backdrop", false, false},
		{"?EnableImageTypes=Backdrop,Primary", false, true},
	} {
		req := httptest.NewRequest(http.MethodGet, "/Persons"+tc.query, nil)
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, session))
		rec := httptest.NewRecorder()
		h.HandleGetPersons(rec, req)
		var result queryResultDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || len(result.Items) != 1 {
			t.Fatalf("%q: status=%d err=%v body=%s", tc.query, rec.Code, err, rec.Body.String())
		}
		if got := result.Items[0]; (got.Overview != "") != tc.wantBio || (got.ImageTags[compatImagePrimary] != "") != tc.wantIm {
			t.Errorf("%q: Overview=%q ImageTags=%v", tc.query, got.Overview, got.ImageTags)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/Persons/Jane%20Doe?EnableImages=false", nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("name", "Jane Doe")
	req = req.WithContext(context.WithValue(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx), compatSessionKey, session))
	rec := httptest.NewRecorder()
	h.HandleGetPerson(rec, req)
	var person baseItemDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &person); err != nil || person.Overview != "A biography." || person.ImageTags[compatImagePrimary] == "" {
		t.Fatalf("person detail: status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
}
