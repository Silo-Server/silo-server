package contentid

import (
	"slices"
	"testing"
)

func TestForMovie(t *testing.T) {
	tests := []struct {
		name string
		ids  ProviderIDs
		want string
		ok   bool
	}{
		{"tmdb wins", ProviderIDs{Tmdb: "228064", Imdb: "tt2413338", Tvdb: "5"}, "movie-tmdb-228064", true},
		{"imdb fallback", ProviderIDs{Imdb: "tt2413338"}, "movie-imdb-tt2413338", true},
		{"tvdb last", ProviderIDs{Tvdb: "12345"}, "movie-tvdb-12345", true},
		{"imdb uppercase normalized", ProviderIDs{Imdb: "TT2413338"}, "movie-imdb-tt2413338", true},
		{"whitespace trimmed", ProviderIDs{Tmdb: "  228064 "}, "movie-tmdb-228064", true},
		{"no ids", ProviderIDs{}, "", false},
		{"invalid imdb only", ProviderIDs{Imdb: "12345"}, "", false},
		{"invalid tmdb non-numeric", ProviderIDs{Tmdb: "abc"}, "", false},
		{"invalid tmdb falls through to imdb", ProviderIDs{Tmdb: "abc", Imdb: "tt99"}, "movie-imdb-tt99", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ForMovie(tt.ids)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("ForMovie(%+v) = (%q,%v), want (%q,%v)", tt.ids, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestForSeries(t *testing.T) {
	tests := []struct {
		name string
		ids  ProviderIDs
		want string
		ok   bool
	}{
		{"tvdb wins for series", ProviderIDs{Tmdb: "1", Tvdb: "296762", Imdb: "tt1"}, "series-tvdb-296762", true},
		{"tmdb fallback", ProviderIDs{Tmdb: "1399"}, "series-tmdb-1399", true},
		{"imdb last", ProviderIDs{Imdb: "tt0944947"}, "series-imdb-tt0944947", true},
		{"none", ProviderIDs{}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ForSeries(tt.ids)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("ForSeries(%+v) = (%q,%v), want (%q,%v)", tt.ids, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestForBook(t *testing.T) {
	tests := []struct {
		name, provider, id, want string
	}{
		{"openlibrary work", ProviderOpenLibrary, " OL45804W ", "book-ol-45804"},
		{"openlibrary path", ProviderOpenLibrary, "/works/ol45804w", "book-ol-45804"},
		{"openlibrary edition is not a work", ProviderOpenLibrary, "OL45804M", ""},
		{"openlibrary bare number", ProviderOpenLibrary, "45804", ""},
		{"hardcover", ProviderHardcover, "123", "book-hc-123"},
		{"hardcover slug", ProviderHardcover, "the-hobbit", ""},
		{"zero", ProviderHardcover, "0", ""},
		{"too large to pack", ProviderHardcover, "99999999999999999999", ""},
		{"video provider", ProviderTMDB, "5", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ForBook(tt.provider, tt.id)
			if got != tt.want || ok != (tt.want != "") {
				t.Fatalf("ForBook(%q, %q) = (%q,%v), want %q", tt.provider, tt.id, got, ok, tt.want)
			}
		})
	}
}

// The values are frozen: a changed anchor would give every local book on
// every server a new ID.
func TestLocalBookIDsAreFrozen(t *testing.T) {
	got := LocalBookIDs(BookAnchors{Title: "The Title: 2nd Édition", Position: new(1.5), ISBN: "9780306406157", ASIN: " b002v0qcym ", RootPath: "/books/Author/Title"})
	want := []string{
		"local-c56f7dc7e1e4eb3cbfd3e85dd728",
		"local-d86bcde7f4702ffe0bfe017b7fd3",
		"local-90693f490e122c8829008fa94944",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("LocalBookIDs = %q, want %q", got, want)
	}
	if got := LocalBookIDs(BookAnchors{Title: "the title 2nd édition", Position: new(1.5), RootPath: "/books/Author/Title"}); len(got) != 1 || got[0] != want[2] {
		t.Fatalf("LocalBookIDs(path only) = %q, want the path ID", got)
	}
	// Another book under the same anchor has another ID.
	for _, other := range []BookAnchors{{Title: "The Title: 2nd Édition"}, {Title: "The Title: 2nd Édition", Position: new(15.0)}, {Title: "Another", Position: new(1.5)}} {
		if other.RootPath = "/books/Author/Title"; LocalBookIDs(other)[0] == want[2] {
			t.Errorf("%+v has the ID of another book", other)
		}
	}
	ids := map[string]string{}
	for _, title := range []string{"Roads 1-4", "Roads 1.4", "Roads 14", "Roads 1 4"} {
		id := LocalBookIDs(BookAnchors{Title: title, RootPath: "/books/Author/Roads"})[0]
		if other := ids[id]; other != "" {
			t.Errorf("%q has the ID of %q", title, other)
		}
		ids[id] = title
	}
}

// Books and videos share the parser, so neither may take the other's
// providers.
func TestAnchoredKindsKeepTheirProviders(t *testing.T) {
	for _, id := range []string{"movie-ol-5", "series-hc-5", "season-ol-5-1", "episode-hc-5-1-1", "book-tmdb-5", "book-imdb-tt5", "book-ol-05", "book-ol-5-1"} {
		if IsProviderAnchored(id) {
			t.Errorf("IsProviderAnchored(%q) = true", id)
		}
		if _, ok := Pack(id); ok {
			t.Errorf("Pack(%q) succeeded", id)
		}
	}
	if got, ok := ForSeason("series-ol-5", 1); ok {
		t.Errorf("ForSeason(series-ol-5) = %q", got)
	}
}

func TestForSeasonAndEpisode(t *testing.T) {
	series := "series-tvdb-296762"

	gotSeason, ok := ForSeason(series, 1)
	if !ok || gotSeason != "season-tvdb-296762-1" {
		t.Fatalf("ForSeason = (%q,%v)", gotSeason, ok)
	}
	gotEp, ok := ForEpisode(series, 1, 5)
	if !ok || gotEp != "episode-tvdb-296762-1-5" {
		t.Fatalf("ForEpisode = (%q,%v)", gotEp, ok)
	}

	// Season 0 (Specials) and zero episode numbers compose fine.
	if got, ok := ForSeason(series, 0); !ok || got != "season-tvdb-296762-0" {
		t.Fatalf("ForSeason specials = (%q,%v)", got, ok)
	}

	// Non-anchored parents fall back (ok=false).
	for _, parent := range []string{"local-deadbeef", "1234567890", "series-", "series-bogus-xyz", ""} {
		if got, ok := ForSeason(parent, 1); ok {
			t.Fatalf("ForSeason(%q) unexpectedly ok with %q", parent, got)
		}
		if got, ok := ForEpisode(parent, 1, 1); ok {
			t.Fatalf("ForEpisode(%q) unexpectedly ok with %q", parent, got)
		}
	}
}

func TestForLocal(t *testing.T) {
	a := ForLocal("/media/movies/Home Video.mkv")
	b := ForLocal("/media/movies/Home Video.mkv")
	if a != b {
		t.Fatalf("ForLocal not deterministic: %q vs %q", a, b)
	}
	if !IsLocal(a) {
		t.Fatalf("ForLocal output %q not recognized as local", a)
	}
	if len(a) != len("local-")+2*localHashLen {
		t.Fatalf("ForLocal width unexpected: %q (len %d)", a, len(a))
	}
	// Whitespace differences normalize to the same id.
	if ForLocal("  /x ") != ForLocal("/x") {
		t.Fatalf("ForLocal whitespace not normalized")
	}
	// Distinct paths produce distinct ids.
	if ForLocal("/a") == ForLocal("/b") {
		t.Fatalf("ForLocal collision on distinct paths")
	}
}

func TestSeriesIDFromContentID(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"episode-tvdb-296762-1-5", "series-tvdb-296762", true},
		{"season-tvdb-296762-1", "series-tvdb-296762", true},
		{"episode-imdb-tt0944947-2-10", "series-imdb-tt0944947", true},
		{"movie-tmdb-228064", "movie-tmdb-228064", true}, // unchanged
		{"series-tvdb-296762", "series-tvdb-296762", true},
		{"book-ol-45804", "book-ol-45804", true}, // its own display item, never a series
		{"local-deadbeefdeadbeefdeadbeefdeadbeef", "", false},
		{"1234567890123456", "", false}, // legacy sonyflake
		{"episode-bogus-xx-1-1", "", false},
		{"episode-tvdb", "", false},
		// Truncated/malformed anchors must fail closed, not masquerade as a
		// valid series anchor (regression: these previously slipped through).
		{"episode-tvdb-296762", "", false},     // missing season/episode
		{"episode-tvdb-296762-1", "", false},   // missing episode
		{"season-tvdb-296762", "", false},      // missing season number
		{"episode-tvdb-296762-1-x", "", false}, // non-numeric episode
		{"season-tvdb-296762-x", "", false},    // non-numeric season
		{"series-tvdb-296762-1", "", false},    // over-long series anchor
	}
	for _, tt := range tests {
		got, ok := SeriesIDFromContentID(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Fatalf("SeriesIDFromContentID(%q) = (%q,%v), want (%q,%v)", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}
