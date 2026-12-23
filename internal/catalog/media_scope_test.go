package catalog

import (
	"errors"
	"net/url"
	"reflect"
	"testing"
)

// TestParseCatalogRequest_VideoWithEpisodesScope pins the search-only scope:
// the grammar records it for text search and narrows every other read to
// video, and sources without text search refuse it.
func TestParseCatalogRequest_VideoWithEpisodesScope(t *testing.T) {
	req, err := ParseCatalogRequest(url.Values{
		"source": {"query"},
		"q":      {"the rookie"},
		"type":   {" Video_With_Episodes "},
	})
	if err != nil {
		t.Fatalf("ParseCatalogRequest: %v", err)
	}
	if req.Query.MediaScope != MediaScopeVideo || req.SearchMediaScope != MediaScopeVideoWithEpisodes {
		t.Fatalf("scopes = query %q search %q, want video and video_with_episodes", req.Query.MediaScope, req.SearchMediaScope)
	}
	if err := validateCatalogQueryRequest(req, true); err != nil {
		t.Fatalf("validateCatalogQueryRequest: %v", err)
	}
	_, itemTypes, earlyEmpty := catalogSearchAccess(req, AccessFilter{})
	if earlyEmpty || !reflect.DeepEqual(itemTypes, []string{"movie", "series", "episode"}) {
		t.Fatalf("search item types = %v (early empty %v), want movie+series+episode", itemTypes, earlyEmpty)
	}

	browse, err := ParseCatalogRequest(url.Values{"type": {"video_with_episodes"}})
	if err != nil {
		t.Fatalf("browse parse: %v", err)
	}
	if browse.Query.MediaScope != MediaScopeVideo || browse.SearchQuery != "" {
		t.Fatalf("browse scope = %q, want video", browse.Query.MediaScope)
	}

	for _, source := range []string{"favorites", "watchlist", "history", "user_collection", "section"} {
		values := url.Values{"source": {source}, "q": {"x"}, "type": {"video_with_episodes"}, "collection_id": {"7"}, "scope": {"home"}, "section_id": {"s"}}
		if _, err := ParseCatalogRequest(values); !errors.Is(err, ErrSearchMediaScopeSource) {
			t.Fatalf("source %s accepted the search-only scope (err %v)", source, err)
		}
	}
}
