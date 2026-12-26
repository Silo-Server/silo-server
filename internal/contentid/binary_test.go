package contentid

import (
	"testing"
)

// TestPackUnpackRoundTrip is the load-bearing property for the reversible
// jellycompat codec: every provider-anchored and local content_id must survive
// Pack -> Unpack unchanged, and the packed form must fit the 15-byte budget a
// compat UUID leaves after its 1-byte kind prefix. This is what lets the compat
// layer decode an item id with no lookup table, so it stays correct across
// server restarts.
func TestPackUnpackRoundTrip(t *testing.T) {
	ids := []string{
		"movie-tmdb-228064",
		"movie-imdb-tt2413338",
		"movie-imdb-tt0944947", // leading zero must be preserved
		"movie-tvdb-12345",
		"series-tvdb-296762",
		"series-tmdb-1399",
		"series-imdb-tt0944947",
		"season-tvdb-296762-1",
		"season-tvdb-296762-0", // specials
		"episode-tvdb-296762-1-5",
		"episode-imdb-tt0944947-2-10",
		"episode-tmdb-1399-10-100",
		"book-ol-45804",
		"book-hc-9999999999999999999", // the largest ID ForBook accepts
		// 14-byte (28 hex) local hash — the post-change ForLocal width.
		"local-0123456789abcdef0123456789ab",
		ForLocal("/media/movies/Home Video.mkv"),
	}
	for _, id := range ids {
		data, ok := Pack(id)
		if !ok {
			t.Fatalf("Pack(%q) ok=false, want true", id)
		}
		if len(data) > 15 {
			t.Fatalf("Pack(%q) = %d bytes, exceeds 15-byte compat budget", id, len(data))
		}
		got, ok := Unpack(data)
		if !ok || got != id {
			t.Fatalf("round trip %q -> %x -> (%q,%v)", id, data, got, ok)
		}
	}
}
