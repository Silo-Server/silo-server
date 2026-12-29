package apiv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVWritesMarkForTheActingProfile pins the four writes at the route:
// each answers 204 with no body, and what reaches the profile's state is the
// mark the method and path name (PUT sets it, DELETE takes it back) for the
// id in the path, under the request's own profile.
func TestTVWritesMarkForTheActingProfile(t *testing.T) {
	collections := []tv.VisibleCollection{{Collection: tv.Collection{ID: "col-1", Name: "Everything"}, ChannelIDs: []string{"ch-000"}}}
	for _, c := range []struct{ method, path, want string }{
		{http.MethodPut, "/tv/favorites/ch-000", "p-owner favorite ch-000 true"},
		{http.MethodDelete, "/tv/favorites/ch-000", "p-owner favorite ch-000 false"},
		{http.MethodPut, "/tv/hidden-collections/col-1", "p-owner hidden col-1 true"},
		{http.MethodDelete, "/tv/hidden-collections/col-1", "p-owner hidden col-1 false"},
	} {
		viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1), collections: collections, timezone: "UTC"}
		rec := do(t, tvTestHandler(t, viewer), c.method, Prefix+c.path, "", tvTestViewer)
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Errorf("%s %s: status %d, body %q; want 204 and no body", c.method, c.path, rec.Code, rec.Body.String())
		}
		if !slices.Equal(viewer.writes, []string{c.want}) {
			t.Errorf("%s %s wrote %q; want %q", c.method, c.path, viewer.writes, c.want)
		}
	}
}

// TestTVCollectionListHoldsHiddenCollectionsOnlyWhenAsked pins the
// collection list at the route. Asked plainly it holds the collections the
// profile is shown, none of them hidden; asked with include_hidden it also
// holds the ones the profile hid, marked, in the order the projection gives.
func TestTVCollectionListHoldsHiddenCollectionsOnlyWhenAsked(t *testing.T) {
	for path, want := range map[string]string{
		"/tv/collections":                      "col-1:false",
		"/tv/collections?include_hidden=false": "col-1:false",
		"/tv/collections?include_hidden=true":  "col-1:false col-2:true",
	} {
		rec := do(t, tvTestHandler(t, fixtureTVViewer()), http.MethodGet, Prefix+path, "", tvTestViewer)
		var body struct {
			Items []struct {
				ID     string `json:"id"`
				Hidden *bool  `json:"hidden"`
			} `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: status %d, %v: %s", path, rec.Code, err, rec.Body.String())
		}
		var got []string
		for _, item := range body.Items {
			if item.Hidden == nil {
				t.Fatalf("%s: collection %s carries no hidden member", path, item.ID)
			}
			got = append(got, fmt.Sprintf("%s:%v", item.ID, *item.Hidden))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s lists %v; want %s", path, got, want)
		}
	}
}

// tvWriteFixtureCases are the profile's own TV writes against the projection
// the viewer fixtures read. They are appended last in fixtureCases: a case
// placed earlier would renumber the request id of every later problem.
func tvWriteFixtureCases(viewer map[string]string) []fixtureCase {
	write := func(name, operationID, method, path string, status int, scenario string) fixtureCase {
		c := fixtureCase{name: name, operationID: operationID, method: method, path: Prefix + path, headers: viewer,
			status: status, assertHeaders: []string{"Cache-Control"}, scenario: scenario,
			deps: func(_ *testing.T, deps *Dependencies) {
				settings := tv.DefaultSettings()
				settings.Enabled = true
				deps.TV, deps.TVViewer = fakeTV{settings: settings}, fixtureTVViewer()
				deps.Now = func() time.Time { return time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC) }
			}}
		if status != http.StatusNoContent {
			c.schema, c.assertHeaders = "#/components/schemas/Problem", []string{"Content-Type"}
		}
		return c
	}
	disabled := write("tv_favorite_disabled", "addTVFavorite", http.MethodPut, "/tv/favorites/ch-001", http.StatusConflict,
		"TV channels are turned off: a write answers the capability problem, as every TV read does, and marks nothing.")
	disabled.deps = nil
	// A read, kept among the writes whose effect it shows.
	withHidden := write("tv_collections_list_with_hidden", "listTVCollections", http.MethodGet, "/tv/collections?include_hidden=true", http.StatusOK,
		"The acting profile's collections with those it hid itself, each marked hidden, in the administrator's order: what a client lists to offer showing one again.")
	withHidden.schema, withHidden.assertHeaders = "#/components/schemas/TVCollectionList", []string{"Content-Type"}
	return []fixtureCase{
		write("tv_favorite_added", "addTVFavorite", http.MethodPut, "/tv/favorites/ch-001", http.StatusNoContent,
			"Marking a channel the acting profile sees as a favorite: no body. Sending it again answers the same."),
		write("tv_favorite_not_found", "addTVFavorite", http.MethodPut, "/tv/favorites/ch-999", http.StatusNotFound,
			"Marking a channel outside the acting profile's projection, whether or not it exists: the same not-found answer as reading it, and nothing is marked."),
		write("tv_favorite_removed", "removeTVFavorite", http.MethodDelete, "/tv/favorites/ch-999", http.StatusNoContent,
			"Removing a favorite answers 204 whatever the id names, here one that no channel of the profile has: the answer says nothing about the channel."),
		write("tv_collection_hidden", "hideTVCollection", http.MethodPut, "/tv/hidden-collections/col-1", http.StatusNoContent,
			"Hiding a collection the acting profile is shown: no body. Sending it again answers the same."),
		write("tv_collection_hide_not_found", "hideTVCollection", http.MethodPut, "/tv/hidden-collections/col-999", http.StatusNotFound,
			"Hiding a collection the acting profile is not shown, whether or not it exists: one not-found answer, and nothing is hidden."),
		write("tv_collection_shown", "showTVCollection", http.MethodDelete, "/tv/hidden-collections/col-1", http.StatusNoContent,
			"Showing a collection again answers 204 whatever the id names, hidden or not."),
		disabled,
		withHidden,
	}
}
