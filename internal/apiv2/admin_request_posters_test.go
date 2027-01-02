package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

type requestPosterStore struct {
	mediarequests.Store
	row *mediarequests.Request
}

func (s requestPosterStore) ListAdmin(context.Context, mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	return []*mediarequests.Request{s.row}, nil
}

func (s requestPosterStore) ListTargetsForRequests(context.Context, []string) (map[string][]mediarequests.Target, error) {
	return nil, nil
}

func (s requestPosterStore) GetRequest(context.Context, string) (*mediarequests.Request, error) {
	return s.row, nil
}

func TestLocalizedAdminRequestPoster(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":42,"poster_path":"/fr.jpg"}`)
	}))
	defer server.Close()
	client := tmdb.NewClient("", 100)
	defer client.Close()
	client.SetBaseURL(server.URL)
	ctx := access.SetScope(t.Context(), access.Scope{UserID: 1, ProfileID: "viewer", PreferredMetadataLanguage: "fr"})
	viewer := mediarequests.Viewer{UserID: 1, ProfileID: "viewer", IsAdmin: true}
	for _, tc := range []struct{ stored, want string }{
		{"", ""},
		{"/base.jpg", "https://image.tmdb.org/t/p/w500/base.jpg"},
	} {
		store := requestPosterStore{row: &mediarequests.Request{ID: "saved", MediaType: mediarequests.MediaTypeMovie, TMDBID: 42, PosterPath: tc.stored}}
		svc := mediarequests.NewService(store, client, nil)
		reg := Registry{deps: Dependencies{AdminRequests: svc, RemotePosters: &posterFetcherFake{}}}
		rows, err := svc.ListAdmin(ctx, viewer, mediarequests.ListFilter{})
		if err != nil || len(rows) != 1 {
			t.Fatalf("ListAdmin: %v, %v", rows, err)
		}
		out := mediaRequestOf(rows[0], viewer)
		reg.setRequestPosterURL(&out, rows[0])
		if out.PosterPath != "/fr.jpg" || (out.PosterURL != "") != (tc.want != "") {
			t.Errorf("stored %q: poster_path %q, poster_url %q", tc.stored, out.PosterPath, out.PosterURL)
		}
		// The client may follow the URL on another server with a cold cache.
		for _, reader := range []*mediarequests.Service{svc, mediarequests.NewService(store, nil, nil)} {
			if got, err := reader.AdminRequestPosterURL(ctx, viewer, "saved"); err != nil || got != tc.want {
				t.Errorf("stored %q: poster target %q, %v", tc.stored, got, err)
			}
		}
	}
}
