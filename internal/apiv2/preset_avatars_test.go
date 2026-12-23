package apiv2

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
)

// A signed-in caller's catalog link opens the picture without credentials, as
// an <img> requests it. Nothing else does.
func TestPresetAvatarNeedsALinkFromTheCatalog(t *testing.T) {
	const secret, picture = "test-secret", "cow picture"
	images := func(cow string) *profileavatar.PresetImages {
		return profileavatar.NewPresetImages(
			fstest.MapFS{"profile-avatars/farm-cow.png": {Data: []byte(cow)}},
			artworkurl.NewPresetAvatarSigner(secret, 0))
	}
	serve := func(cow string) http.Handler {
		deps := pilotDeps(nil, &fakeProfiles{})
		deps.PresetAvatars = images(cow)
		return newTestHandler(t, deps)
	}
	h := serve(picture)

	rec := do(t, h, http.MethodGet, "/api/v2/profiles/avatar-catalog", "", bearer(memberToken))
	var catalog profileavatar.AvatarCatalog
	if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	cow, hen := catalog.Categories[0].Presets[0], catalog.Categories[0].Presets[1]
	if cow.URL != "/profile-avatars/farm-cow.png" || hen.ImageURL != "" {
		t.Fatalf("cow %+v, hen (not in this build) %+v", cow, hen)
	}

	rec = do(t, h, http.MethodGet, cow.ImageURL, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != picture || rec.Header().Get("Content-Type") != "image/png" ||
		!strings.HasPrefix(rec.Header().Get("Cache-Control"), "private, max-age=") {
		t.Fatalf("signed link: %d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	if head := do(t, h, http.MethodHead, cow.ImageURL, "", nil); head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD: %d %q", head.Code, head.Body)
	}
	if again := do(t, h, http.MethodGet, cow.ImageURL, "", map[string]string{"If-None-Match": rec.Header().Get("ETag")}); again.Code != http.StatusNotModified {
		t.Fatalf("revalidation: %d", again.Code)
	}

	link, err := url.Parse(cow.ImageURL)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimPrefix(link.Path, "/api/v2/profile-avatars/")
	expired, _ := artworkurl.NewPresetAvatarSigner(secret, 0).Sign(key, time.Now().Add(-30*24*time.Hour))
	artwork, _ := artworkurl.NewSigner(secret, 0).Sign(key, time.Now())
	for name, target := range map[string]string{
		"unsigned":       link.Path,
		"tampered":       cow.ImageURL + "x",
		"other picture":  strings.Replace(cow.ImageURL, "farm-cow", "farm-hen", 1),
		"expired":        expired,
		"artwork signer": strings.Replace(artwork, "/artwork/", "/profile-avatars/", 1),
	} {
		rec := do(t, h, http.MethodGet, target, "", bearer(memberToken))
		if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}

	// A replica on another build holds different bytes for the same preset. It
	// must not serve them under this link, which clients cache as immutable.
	if rec := do(t, serve("redrawn cow"), http.MethodGet, cow.ImageURL, "", nil); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("replica with another picture: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if again := images(picture).URL("preset:farm-cow"); again != cow.ImageURL {
		t.Errorf("link changed between replicas: %s, then %s", cow.ImageURL, again)
	}
}
