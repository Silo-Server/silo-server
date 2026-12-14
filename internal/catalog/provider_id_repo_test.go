package catalog

import (
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestNormalizeDurableProviderIDsFiltersEphemeralKeys(t *testing.T) {
	entries := normalizeDurableProviderIDs(map[string]string{
		"tmdb":      "27205",
		"metadb":    "existing-content",
		"_filepath": "/media/movie.mkv",
		"oshash":    "deadbeef",
		"custom":    "provider-1",
	})

	if got, want := len(entries), 2; got != want {
		t.Fatalf("len(entries) = %d, want %d", got, want)
	}
	if entries[0].Provider != "tmdb" || entries[0].ProviderID != "27205" {
		t.Fatalf("first entry = (%q, %q), want tmdb/27205", entries[0].Provider, entries[0].ProviderID)
	}
	if entries[1].Provider != "custom" || entries[1].ProviderID != "provider-1" {
		t.Fatalf("second entry = (%q, %q), want custom/provider-1", entries[1].Provider, entries[1].ProviderID)
	}
}

func TestNormalizeDurableProviderIDsOrdersCanonicalKeysFirst(t *testing.T) {
	entries := normalizeDurableProviderIDs(map[string]string{
		"custom": "c-1",
		"imdb":   "tt0133093",
		"tvdb":   "12345",
		"tmdb":   "603",
	})

	got := []string{entries[0].Provider, entries[1].Provider, entries[2].Provider, entries[3].Provider}
	want := []string{"tmdb", "tvdb", "imdb", "custom"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("provider order = %v, want %v", got, want)
		}
	}
}

func TestExternalProviderIDsForBooks(t *testing.T) {
	for _, kind := range []string{"ebook", "manga", "audiobook"} {
		rows := []*models.MediaItemProviderID{
			{ItemType: kind, Provider: "archive", ProviderID: "edition"},
			{ItemType: kind, Provider: "Archive", ProviderID: "other"},
			{ItemType: kind, Provider: "Audible-ASIN", ProviderID: "audio"},
			{ItemType: kind, Provider: "asin", ProviderID: "audio"},
		}
		want := map[string]string{"archive": "edition", "Archive": "other"}
		if kind == "audiobook" {
			want["Audible-ASIN"], want["audible-asin"], want["asin"] = "audio", "audio", "audio"
		}
		if got := ExternalProviderIDs(kind, rows); !maps.Equal(got, want) {
			t.Errorf("%s lookup IDs = %v, want %v", kind, got, want)
		}
	}
}
