package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/themesongs"
)

type fakeThemeSongs struct {
	identity themesongs.Identity
	accepted []themesongs.Format
	fail     error
	routed   string
}

func (s *fakeThemeSongs) Discover(_ context.Context, item themesongs.Item, _ bool, _ catalogpkg.AccessFilter) (themesongs.Set, error) {
	return themesongs.Set{OwnerID: item.ID, Items: []themesongs.Song{{ID: "7", Title: "Opening", DurationSeconds: 60, Container: "mp3"}}}, s.fail
}

// Authorize mirrors the service's negotiation over a fixed mp3 theme: an
// mp3-capable client gets the original, an mp4/aac-only client the conversion.
func (s *fakeThemeSongs) Authorize(_ context.Context, identity themesongs.Identity, _, _ string, _ catalogpkg.AccessFilter, accepted []themesongs.Format, _ time.Time) (themesongs.Authorization, error) {
	s.identity, s.accepted = identity, accepted
	if s.fail != nil {
		return themesongs.Authorization{}, s.fail
	}
	file := themesongs.File{Song: themesongs.Song{Container: "mp3"}, AudioCodec: "mp3"}
	delivery, ok := themesongs.Negotiate(file, accepted)
	if !ok {
		return themesongs.Authorization{}, themesongs.ErrNotAcceptable
	}
	authorization := themesongs.Authorization{Grant: "fixture-theme-grant", URL: s.routed, Delivery: delivery, ContentType: themesongs.DeliveryContentType(file, delivery), ExpiresAt: time.Date(2026, 1, 2, 3, 9, 5, 0, time.UTC)}
	return authorization, nil
}

func (s *fakeThemeSongs) OpenGrant(context.Context, string, string, string) (themesongs.File, themesongs.Delivery, *os.File, error) {
	return themesongs.File{}, "", nil, themesongs.ErrGrant
}

func (s *fakeThemeSongs) ServeConverted(http.ResponseWriter, *http.Request, themesongs.File) {}

func (s *fakeThemeSongs) ThemeCapabilities(context.Context) themesongs.Capabilities {
	return themesongs.Capabilities{Transcode: true, ClusterRouting: true}
}

func themeSongsFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "theme_songs_capability", operationID: "getThemeSongsCapability", method: "GET", path: Prefix + "/catalog/themes/capabilities", headers: themeSongHeaders(), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control", "ETag"}, schema: "#/components/schemas/ThemeSongsCapability", scenario: "A profile can discover routed theme audio, conversion and cluster delivery."},
		{name: "theme_songs_playback", operationID: "createThemeSongPlayback", method: "POST", path: Prefix + "/catalog/items/movie:heat-1995/themes/7/playback", headers: themeSongHeaders(), status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/ThemePlayback", scenario: "A login and verified profile receive a short-lived, non-cacheable theme playback grant."},
		{name: "theme_songs_playback_converted", operationID: "createThemeSongPlayback", method: "POST", path: Prefix + "/catalog/items/movie:heat-1995/themes/7/playback", headers: themeSongHeaders(), body: `{"accepted_formats":[{"container":"m4a","audio_codec":"aac"}]}`, status: 200, assertHeaders: []string{"Content-Type", "Cache-Control"}, schema: "#/components/schemas/ThemePlayback", scenario: "A client that cannot decode the original theme receives a grant for its AAC conversion."},
		{name: "theme_songs_playback_not_acceptable", operationID: "createThemeSongPlayback", method: "POST", path: Prefix + "/catalog/items/movie:heat-1995/themes/7/playback", headers: themeSongHeaders(), body: `{"accepted_formats":[{"container":"ogg","audio_codec":"opus"}]}`, status: 406, assertHeaders: []string{"Content-Type"}, schema: "#/components/schemas/Problem", scenario: "A client that decodes neither the original theme nor its AAC conversion is refused."},
		{name: "theme_songs_playback_unauthorized", operationID: "createThemeSongPlayback", method: "POST", path: Prefix + "/catalog/items/movie:heat-1995/themes/7/playback", status: 401, assertHeaders: []string{"Content-Type"}, schema: "#/components/schemas/Problem", scenario: "Theme playback cannot be granted without account authentication."},
	}
}

func themeSongHeaders() map[string]string {
	return with(bearer("tok-events"), "X-Profile-Id", "p-owner")
}

type realBucketedThemeSongs struct {
	svc  *themesongs.Service
	file themesongs.File
}

func (s *realBucketedThemeSongs) Discover(_ context.Context, item themesongs.Item, _ bool, _ catalogpkg.AccessFilter) (themesongs.Set, error) {
	return themesongs.Set{OwnerID: item.ID, Items: []themesongs.Song{s.file.Song}}, nil
}

func (s *realBucketedThemeSongs) Authorize(_ context.Context, identity themesongs.Identity, owner, _ string, _ catalogpkg.AccessFilter, _ []themesongs.Format, accessExpiry time.Time) (themesongs.Authorization, error) {
	grant, exp, err := s.svc.Mint(identity, owner, s.file, themesongs.DeliveryOriginal, accessExpiry)
	if err != nil {
		return themesongs.Authorization{}, err
	}
	return themesongs.Authorization{Grant: grant, Delivery: themesongs.DeliveryOriginal, ContentType: themesongs.ContentType(s.file.Container), ExpiresAt: exp}, nil
}

func (s *realBucketedThemeSongs) OpenGrant(_ context.Context, owner, id, token string) (themesongs.File, themesongs.Delivery, *os.File, error) {
	grant, err := s.svc.Validate(token, owner, id)
	if err != nil {
		return themesongs.File{}, "", nil, err
	}
	f, err := themesongs.Open(s.file)
	if err != nil {
		return themesongs.File{}, "", nil, err
	}
	return s.file, grant.Delivery, f, nil
}

func (s *realBucketedThemeSongs) ServeConverted(http.ResponseWriter, *http.Request, themesongs.File) {
}
func (s *realBucketedThemeSongs) ThemeCapabilities(context.Context) themesongs.Capabilities {
	return themesongs.Capabilities{}
}

func TestThemeSongPlaybackStableURLAnd304(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "theme.mp3")
	body := []byte("ID3-theme-audio-bytes-for-cache-test")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	file := themesongs.File{
		Song:      themesongs.Song{ID: "7", Title: "Opening", DurationSeconds: 60, Container: "mp3"},
		OwnerPath: dir,
		Path:      path,
		Size:      info.Size(),
		Modified:  info.ModTime().Truncate(time.Microsecond),
	}
	deps := fixtureDeps()
	deps.ThemeSongs = &realBucketedThemeSongs{svc: themesongs.NewService(nil, "theme-test-secret"), file: file}
	h := newTestHandler(t, deps)

	post := func() ThemePlayback {
		t.Helper()
		rec := do(t, h, http.MethodPost, Prefix+"/catalog/items/movie:heat-1995/themes/7/playback", "", themeSongHeaders())
		if rec.Code != http.StatusOK {
			t.Fatalf("POST playback = %d %s", rec.Code, rec.Body.String())
		}
		var out ThemePlayback
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode playback: %v", err)
		}
		return out
	}

	first := post()
	second := post()
	if first.URL != second.URL {
		// Retry once if the wall clock crossed a GrantBucket boundary between calls.
		first = second
		second = post()
	}
	if first.URL == "" || first.URL != second.URL {
		t.Fatalf("repeated detail theme URLs differed: %q vs %q", first.URL, second.URL)
	}

	cold := do(t, h, http.MethodGet, first.URL, "", nil)
	if cold.Code != http.StatusOK || cold.Body.String() != string(body) {
		t.Fatalf("GET theme = %d %q", cold.Code, cold.Body.String())
	}
	if cc := cold.Header().Get("Cache-Control"); cc != "private, max-age=86400" {
		t.Fatalf("theme Cache-Control = %q, want private, max-age=86400", cc)
	}
	etag := cold.Header().Get("ETag")
	if etag == "" {
		t.Fatal("theme response missing ETag")
	}
	warm := do(t, h, http.MethodGet, second.URL, "", map[string]string{"If-None-Match": etag})
	if warm.Code != http.StatusNotModified || warm.Body.Len() != 0 {
		t.Fatalf("revalidated theme = %d len=%d, want 304 empty", warm.Code, warm.Body.Len())
	}
}
