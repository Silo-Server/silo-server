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
		{"chapter digest", "chapter-images/7/3-" + hexA + "/w320.webp", wantWeek, wantWindow},
		{"marker digest", "chapter-images/7/marker-" + hexA + "-" + hexB + "/w320.webp", wantWeek, wantWindow},
		{"legacy numeric chapter", "chapter-images/7/3/w320.webp", "", wantShort},

		// Trickplay sheets.
		{"trickplay sheet", trickplay.SheetKey(7, 12, 0), wantWeek, wantWindow},
		{"trickplay dotted revision that differs from its directory", "trickplay/7/12/0.13.jpg", "", wantWindow},

		// Avatars (internal/api/handlers/profile_avatars.go: profileAvatarPrefix).
		{"versioned avatar", "profile-avatars/1/p/w256." + hexA + ".webp", wantWeek, wantWindow},
		{"versioned avatar original", "profile-avatars/1/p/original." + hexA + ".webp", wantWeek, wantWindow},
		{"legacy avatar", "profile-avatars/1/p/w256.webp", "", wantShort},

		// Keys no family claims.
		{"library poster", "library-posters/3.webp", "", 0},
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
