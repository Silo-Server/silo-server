package catalog

import (
	"testing"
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
