package artworkkey_test

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/trickplay"
)

const (
	// The expected values are literals, not the package's constants, so the
	// test fails when a constant drifts.
	wantMonth = "public, max-age=2592000, immutable"
	wantWeek  = "private, max-age=604800, immutable"

	wantWindow = 72 * time.Hour
	wantShort  = 15 * time.Minute

	// anyWindow marks a row whose URL window the table does not pin.
	anyWindow = time.Duration(-1)

	hexA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	hexB = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// TestCacheControlAndURLWindow pins the class each key falls in, with its
// Cache-Control value and URL window. A row built by a producer's own key
// function uses that function; a row whose producer builds the key with a format
// string repeats the format and names its source line.
func TestCacheControlAndURLWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    string
		cache  string
		window time.Duration
	}{
		// Catalog art as internal/imagecache builds it (imagecache.go, buildBasePath
		// and buildVariantPaths): artworkkey.Build over the base path.
		{"movie poster", artworkkey.Build("tmdb/movies/550/poster", "w500", hexA, ".webp"), wantMonth, wantWindow},

		// Collection uploads (collection_artwork.go: collectionImageDir, then
		// artworkkey.Build with the encoded-bytes revision).
		{"admin upload poster", artworkkey.Build("collection-images/c1/poster", "w500", hexA, ".webp"), wantMonth, wantWindow},
		{"personal upload poster", artworkkey.Build("user-collection-images/c1/poster", "w300", hexA, ".webp"), wantWeek, wantWindow},
		{"collage", artworkkey.Original("collection-images/c1/collage", catalog.CollectionCollageKey([]string{"a/poster.webp", "b/poster.webp"}), ".webp"), "", wantWindow},

		// Chapter and marker thumbnails (internal/chapterthumbs/service.go:1094-1095
		// builds "%s%d/%s-%x/w%d.webp"; blobgc.go names the marker directory).
		{"chapter digest", "chapter-images/7/3-" + hexA + "/w320.webp", wantMonth, wantWindow},
		{"marker digest", "chapter-images/7/marker-" + hexA + "-" + hexB + "/w320.webp", wantMonth, wantWindow},
		{"legacy numeric chapter", "chapter-images/7/3/w320.webp", "", wantShort},

		// Trickplay sheets.
		{"trickplay sheet", trickplay.SheetKey(7, 12, 0), wantMonth, wantWindow},
		{"trickplay dotted revision that differs from its directory", "trickplay/7/12/0.13.jpg", "", wantWindow},

		// A versioned avatar's directory is the hash of its bytes: Week, with the
		// full URL window. Every other key under the namespace stays mutable, gets
		// no long header and no URL window; malformedAvatarKeys has the near
		// misses, run after this table. The keys here are literals, so a change to
		// AvatarKey cannot move the expected value.
		{"versioned avatar w256", "profile-avatars/1/p/" + hexA + "/w256.webp", wantWeek, wantWindow},
		{"legacy avatar", "profile-avatars/1/p/w256.webp", "", 0},

		// Keys no family claims.
		{"library poster", "library-posters/3.webp", "", 0},

		// A versioned library poster is content-addressed: Month, with the full URL
		// window. Any other key under the namespace stays mutable and unwindowed.
		{"versioned library poster", "library-posters/5/poster/original." + hexA + ".webp", wantMonth, wantWindow},
		{"library poster with a short sum", "library-posters/5/poster/original." + hexA[1:] + ".webp", "", 0},
		{"library backdrop", "library-posters/5/backdrop/original." + hexA + ".webp", "", 0},
		{"legacy personal upload", "user-collection-images/c1/poster/original.webp", "", wantShort},

		// A private namespace with a catalog-shaped tail never falls through to Month.
		{"malformed personal upload", "user-collection-images/c1/movies/1/poster/original." + hexA + ".webp", "", anyWindow},
		{"malformed avatar", "profile-avatars/1/p/movies/poster/original." + hexA + ".webp", "", anyWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := artworkkey.CacheControl(tc.key); got != tc.cache {
				t.Errorf("CacheControl(%q) = %q, want %q", tc.key, got, tc.cache)
			}
			if tc.window == anyWindow {
				return
			}
			if got := artworkkey.URLWindow(tc.key); got != tc.window {
				t.Errorf("URLWindow(%q) = %s, want %s", tc.key, got, tc.window)
			}
		})
	}

	for name, key := range malformedAvatarKeys {
		t.Run("malformed avatar "+name, func(t *testing.T) {
			if got := artworkkey.CacheControl(key); got != "" {
				t.Errorf("CacheControl(%q) = %q, want none", key, got)
			}
			if got := artworkkey.URLWindow(key); got != 0 {
				t.Errorf("URLWindow(%q) = %s, want 0", key, got)
			}
		})
	}
}

// malformedAvatarKeys are keys under profile-avatars/ that are not an avatar
// image in either shape: each has one part wrong. The key is a literal, not a
// call to AvatarKey.
var malformedAvatarKeys = map[string]string{
	"short digest":        "profile-avatars/1/p/" + hexA[1:] + "/w256.webp",
	"non-numeric user":    "profile-avatars/a/p/" + hexA + "/w256.webp",
	"oversized user":      "profile-avatars/99999999999999999999/p/" + hexA + "/w256.webp",
	"dot-dot profile":     "profile-avatars/1/../" + hexA + "/w256.webp",
	"empty profile":       "profile-avatars/1//" + hexA + "/w256.webp",
	"retired marker":      "profile-avatars/1/p/retired/" + hexA,
	"dotted name":         "profile-avatars/1/p/w256." + hexA + ".webp",
	"catalog-shaped tail": "profile-avatars/1/p/movies/poster/original." + hexA + ".webp",
}

// TestResponseRulesForKeys pins the rules the serving routes share: the header
// of a response for each key, and which keys a repair may rebuild. now is a
// whole second, as the Unix-second arithmetic reads it.
//
//nolint:funlen // One table per rule, all over one shared set of keys.
func TestResponseRulesForKeys(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	catalogKey := artworkkey.Build("tmdb/movies/550/poster", "w500", hexA, ".webp")
	chapter := "chapter-images/7/3-" + hexA + "/w320.webp"
	avatar := "profile-avatars/1/p/w256.webp"
	versionedAvatar := "profile-avatars/1/p/" + hexA + "/w256.webp"
	versionedLibrary := "library-posters/5/poster/original." + hexA + ".webp"

	t.Run("response_cache_control", func(t *testing.T) {
		collage := "collection-images/c1/collage/original.0123456789abcdef.webp"
		for name, tc := range map[string]struct {
			key  string
			link time.Time
			want string
		}{
			"catalog Month key":                   {catalogKey, now.Add(2 * time.Hour), wantMonth},
			"avatar":                              {avatar, now.Add(2 * time.Hour), "private, no-cache"},
			"versioned avatar":                    {versionedAvatar, now.Add(2 * time.Hour), wantWeek},
			"versioned avatar, unknown expiry":    {versionedAvatar, time.Time{}, wantWeek},
			"dotted avatar":                       {malformedAvatarKeys["dotted name"], now.Add(2 * time.Hour), "private, no-cache"},
			"versioned library poster":            {versionedLibrary, now.Add(2 * time.Hour), wantMonth},
			"collage with two hours left":         {collage, now.Add(2 * time.Hour), "private, max-age=7200, immutable"},
			"collage with 1500 ms left":           {collage, now.Add(1500 * time.Millisecond), "private, max-age=1, immutable"},
			"collage with an unknown link expiry": {collage, time.Time{}, "private, no-cache"},
			"legacy library poster":               {"library-posters/3.webp", now.Add(2 * time.Hour), "private, no-cache"},
		} {
			if got := artworkkey.ResponseCacheControl(tc.key, tc.link, now); got != tc.want {
				t.Errorf("%s: ResponseCacheControl(%q) = %q, want %q", name, tc.key, got, tc.want)
			}
		}
		for name, key := range malformedAvatarKeys {
			if got := artworkkey.ResponseCacheControl(key, now.Add(2*time.Hour), now); got != "private, no-cache" {
				t.Errorf("malformed avatar key, %s: ResponseCacheControl(%q) = %q, want %q", name, key, got, "private, no-cache")
			}
		}
	})

	t.Run("repairable", func(t *testing.T) {
		for name, key := range map[string]string{
			"catalog revisioned key": catalogKey,
			"local revisioned key":   artworkkey.Build("local/movies/42/abcd1234/backdrop", "w1280", hexA, ".webp"),
		} {
			if !artworkkey.Repairable(key) {
				t.Errorf("%s: Repairable(%q) = false, want true", name, key)
			}
		}
		for name, key := range map[string]string{
			"admin collection upload": "collection-images/c1/poster/original." + hexA + ".webp",
			"avatar":                  avatar,
			"versioned avatar":        versionedAvatar,
			"versioned library key":   versionedLibrary,
			"trickplay sheet":         trickplay.SheetKey(7, 12, 0),
			"chapter digest key":      chapter,
			"legacy catalog key":      "tmdb/movies/550/poster/w500.webp",
		} {
			if artworkkey.Repairable(key) {
				t.Errorf("%s: Repairable(%q) = true, want false", name, key)
			}
		}
	})

	// A poster upload deletes a legacy object directly, so only the library's
	// own legacy name may match: never another library's, never a versioned key.
	t.Run("legacy_library_poster_key", func(t *testing.T) {
		for key, want := range map[string]bool{
			artworkkey.LegacyLibraryPosterKey(5, ".png"): true,
			"library-posters/5.jpg":                      true,
			"library-posters/5.webp":                     true,
			"library-posters/5.gif":                      false,
			"library-posters/50.png":                     false,
			"library-posters/15.png":                     false,
			versionedLibrary:                             false,
		} {
			if got := artworkkey.IsLegacyLibraryPosterKey(5, key); got != want {
				t.Errorf("IsLegacyLibraryPosterKey(5, %q) = %v, want %v", key, got, want)
			}
		}
	})

	t.Run("avatar_key", func(t *testing.T) {
		for _, variant := range []string{"original", "w256"} {
			literal := "profile-avatars/7/p-1/" + hexA + "/" + variant + ".webp"
			if got := artworkkey.AvatarKey(7, "p-1", hexA, variant); got != literal {
				t.Errorf("AvatarKey(7, p-1, rev, %q) = %q, want %q", variant, got, literal)
			}
			want := artworkkey.AvatarKeyParts{UserID: 7, ProfileID: "p-1", Revision: hexA, Variant: variant}
			if got, ok := artworkkey.ParseAvatarKey(literal); !ok || got != want {
				t.Errorf("ParseAvatarKey(%q) = %+v, %v, want %+v, true", literal, got, ok, want)
			}
		}

		flat := "profile-avatars/7/p-1/original.webp"
		wantFlat := artworkkey.AvatarKeyParts{UserID: 7, ProfileID: "p-1", Variant: "original"}
		if got, ok := artworkkey.ParseAvatarKey(flat); !ok || got != wantFlat {
			t.Errorf("ParseAvatarKey(%q) = %+v, %v, want %+v, true", flat, got, ok, wantFlat)
		}

		for name, key := range malformedAvatarKeys {
			if got, ok := artworkkey.ParseAvatarKey(key); ok {
				t.Errorf("malformed avatar key, %s: ParseAvatarKey(%q) = %+v, true, want false", name, key, got)
			}
		}
		for name, key := range map[string]string{
			"other namespace":   "library-posters/7/p-1/" + hexA + "/w256.webp",
			"missing separator": "profile-avatars7/p-1/" + hexA + "/w256.webp",
			"empty":             "",
		} {
			if got, ok := artworkkey.ParseAvatarKey(key); ok {
				t.Errorf("%s: ParseAvatarKey(%q) = %+v, true, want false", name, key, got)
			}
		}
	})
}
