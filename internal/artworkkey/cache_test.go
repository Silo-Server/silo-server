package artworkkey_test

import (
	"slices"
	"strings"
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
		{"season poster", artworkkey.Build("tmdb/tv/1399/seasons/2/poster", "original", hexA, ".webp"), wantMonth, wantWindow},
		{"episode still", artworkkey.Build("tmdb/tv/1399/seasons/2/episodes/5/still", "w1280", hexA, ".webp"), wantMonth, wantWindow},
		{"localized poster", artworkkey.Build("tmdb/movies/550/localizations/fr/poster", "w300", hexA, ".webp"), wantMonth, wantWindow},
		{"discriminator segment", artworkkey.Build("tmdb/movies/550/abcd1234/poster", "w500", hexA, ".webp"), wantMonth, wantWindow},
		{"local sidecar", artworkkey.Build("local/movies/42/abcd1234/backdrop", "w1280", hexA, ".webp"), wantMonth, wantWindow},
		{"nfo image", artworkkey.Build("nfo/movies/42/poster", "original", hexA, ".webp"), wantMonth, wantWindow},

		// Collection uploads (collection_artwork.go: collectionImageDir, then
		// artworkkey.Build with the encoded-bytes revision).
		{"admin upload poster", artworkkey.Build("collection-images/c1/poster", "w500", hexA, ".webp"), wantMonth, wantWindow},
		{"admin upload backdrop", artworkkey.Build("collection-images/c1/backdrop", "w1280", hexA, ".webp"), wantMonth, wantWindow},
		{"personal upload poster", artworkkey.Build("user-collection-images/c1/poster", "w300", hexA, ".webp"), wantWeek, wantWindow},
		{"admin upload with a 16-hex revision", artworkkey.Build("collection-images/c1/poster", "original", "0123456789abcdef", ".webp"), "", wantWindow},
		{"collage", artworkkey.Original("collection-images/c1/collage", catalog.CollectionCollageKey([]string{"a/poster.webp", "b/poster.webp"}), ".webp"), "", wantWindow},

		// Chapter and marker thumbnails (internal/chapterthumbs/service.go:1094-1095
		// builds "%s%d/%s-%x/w%d.webp"; blobgc.go names the marker directory).
		{"chapter digest", "chapter-images/7/3-" + hexA + "/w320.webp", wantMonth, wantWindow},
		{"marker digest", "chapter-images/7/marker-" + hexA + "-" + hexB + "/w320.webp", wantMonth, wantWindow},
		{"legacy numeric chapter", "chapter-images/7/3/w320.webp", "", wantShort},

		// Trickplay sheets.
		{"trickplay sheet", trickplay.SheetKey(7, 12, 0), wantMonth, wantWindow},
		{"trickplay dotted revision that differs from its directory", "trickplay/7/12/0.13.jpg", "", wantWindow},

		// Avatars (internal/api/handlers/profile_avatars.go: profileAvatarPrefix)
		// are overwritten at one name and get no long header.
		{"legacy avatar", "profile-avatars/1/p/w256.webp", "", wantShort},

		// Keys no family claims.
		{"library poster", "library-posters/3.webp", "", 0},

		// A versioned library poster is content-addressed: Month, with the full URL
		// window. Any other key under the namespace stays mutable and unwindowed.
		{"versioned library poster", "library-posters/5/poster/original." + hexA + ".webp", wantMonth, wantWindow},
		{"library poster with a short sum", "library-posters/5/poster/original." + hexA[1:] + ".webp", "", 0},
		{"library poster with a padded id", "library-posters/05/poster/original." + hexA + ".webp", "", 0},
		{"library backdrop", "library-posters/5/backdrop/original." + hexA + ".webp", "", 0},
		{"library poster rendition", "library-posters/5/poster/w300." + hexA + ".webp", "", 0},
		{"legacy personal upload", "user-collection-images/c1/poster/original.webp", "", wantShort},
		{"personal upload backup file", "user-collection-images/c1/poster/original." + hexA + ".png.bak", "", anyWindow},

		// A private namespace with a catalog-shaped tail never falls through to Month.
		{"malformed personal upload", "user-collection-images/c1/movies/1/poster/original." + hexA + ".webp", "", anyWindow},
		{"malformed avatar", "profile-avatars/1/p/movies/poster/original." + hexA + ".webp", "", anyWindow},

		// The classifier cannot see blobstore.Unserved; blobstore.cacheControlFor
		// removes the header for such a key.
		{"unserved Month-shaped key", "backups/x/movies/1/poster/original." + hexA + ".webp", wantMonth, anyWindow},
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
}

// TestResponseRulesForKeys pins the rules the serving routes share: which keys
// never change, the header of a response for each key, and which keys a repair
// may rebuild. now is a whole second, as the Unix-second arithmetic reads it.
//
//nolint:funlen // One table per rule, all over one shared set of keys.
func TestResponseRulesForKeys(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	catalogKey := artworkkey.Build("tmdb/movies/550/poster", "w500", hexA, ".webp")
	chapter := "chapter-images/7/3-" + hexA + "/w320.webp"
	avatar := "profile-avatars/1/p/w256.webp"
	versionedLibrary := "library-posters/5/poster/original." + hexA + ".webp"
	malformedLibrary := []string{
		"library-posters/5/poster/original." + hexA[1:] + ".webp",
		"library-posters/05/poster/original." + hexA + ".webp",
		"library-posters/5/backdrop/original." + hexA + ".webp",
		"library-posters/5/poster/w300." + hexA + ".webp",
	}

	t.Run("immutable", func(t *testing.T) {
		for name, key := range map[string]string{
			"catalog revisioned key":   catalogKey,
			"chapter digest key":       chapter,
			"versioned library key":    versionedLibrary,
			"jpg versioned library":    "library-posters/5/poster/original." + hexA + ".jpg",
			"png versioned library":    "library-posters/5/poster/original." + hexA + ".png",
			"collage revisioned key":   "collection-images/c1/collage/original.0123456789abcdef.webp",
			"trickplay dotted sheet":   "trickplay/7/12/0.12.jpg",
			"local sidecar revisioned": artworkkey.Build("local/movies/42/abcd1234/backdrop", "w1280", hexA, ".webp"),
		} {
			if !artworkkey.Immutable(key) {
				t.Errorf("%s: Immutable(%q) = false, want true", name, key)
			}
		}
		notImmutable := map[string]string{
			"legacy library key":       "library-posters/3.webp",
			"legacy avatar":            "profile-avatars/1/p/w256.webp",
			"provider URL with a hash": "https://image.tmdb.org/t/p/original/a." + hexA + ".jpg",
			"legacy catalog key":       "tmdb/movies/550/poster/w500.webp",
			"legacy numeric chapter":   "chapter-images/7/3/w320.webp",
		}
		for i, key := range malformedLibrary {
			notImmutable["malformed library key "+string(rune('a'+i))] = key
		}
		for name, key := range notImmutable {
			if artworkkey.Immutable(key) {
				t.Errorf("%s: Immutable(%q) = true, want false", name, key)
			}
		}
	})

	t.Run("response_cache_control", func(t *testing.T) {
		collage := "collection-images/c1/collage/original.0123456789abcdef.webp"
		for name, tc := range map[string]struct {
			key  string
			link time.Time
			want string
		}{
			"catalog Month key":                   {catalogKey, now.Add(2 * time.Hour), wantMonth},
			"avatar":                              {avatar, now.Add(2 * time.Hour), "private, no-cache"},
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

	t.Run("library_poster_key", func(t *testing.T) {
		for ext, want := range map[string]string{
			".webp": versionedLibrary,
			".jpg":  "library-posters/5/poster/original." + hexA + ".jpg",
			".png":  "library-posters/5/poster/original." + hexA + ".png",
		} {
			got := artworkkey.LibraryPosterKey(5, hexA, ext)
			if got != want {
				t.Errorf("LibraryPosterKey(5, sum, %q) = %q, want %q", ext, got, want)
			}
			if !artworkkey.IsLibraryPosterKey(got) {
				t.Errorf("IsLibraryPosterKey(%q) = false, want true", got)
			}
		}
		for _, key := range append([]string{
			"library-posters/5.webp",
			"library-posters/5/poster/original." + hexA + ".gif",
			"library-posters/5/poster/original." + strings.ToUpper(hexA) + ".webp",
			"library-posters/0/poster/original." + hexA + ".webp",
			"library-posters/5/poster/original." + hexA + ".webp/extra",
			"backups/5/poster/original." + hexA + ".webp",
		}, malformedLibrary...) {
			if artworkkey.IsLibraryPosterKey(key) {
				t.Errorf("IsLibraryPosterKey(%q) = true, want false", key)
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

	t.Run("collection_renditions", func(t *testing.T) {
		poster, backdrop := []string{"w500", "w300"}, []string{"w1280", "w300"}
		const collage = "original.0123456789abcdef.webp"
		for name, tc := range map[string]struct {
			key  string
			want []string
		}{
			"admin poster upload":       {"collection-images/c1/poster/original." + hexA + ".webp", poster},
			"admin backdrop upload":     {"collection-images/c1/backdrop/original." + hexA + ".webp", backdrop},
			"personal poster upload":    {"user-collection-images/c1/poster/original." + hexA + ".webp", poster},
			"admin collage original":    {"collection-images/c1/collage/" + collage, poster},
			"personal collage original": {"user-collection-images/c1/collage/" + collage, poster},
		} {
			if got := artworkkey.CollectionRenditions(tc.key); !slices.Equal(got, tc.want) {
				t.Errorf("%s: CollectionRenditions(%q) = %v, want %v", name, tc.key, got, tc.want)
			}
		}
		for name, key := range map[string]string{
			"16-hex admin poster upload": "collection-images/c1/poster/original.0123456789abcdef.webp",
			"rendition key":              "collection-images/c1/poster/w300." + hexA + ".webp",
			"library key":                versionedLibrary,
			"catalog key":                catalogKey,
		} {
			if got := artworkkey.CollectionRenditions(key); got != nil {
				t.Errorf("%s: CollectionRenditions(%q) = %v, want nil", name, key, got)
			}
		}
	})
}
