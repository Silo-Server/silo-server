package jellycompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The keys are literals, not AvatarKey calls, so a change to AvatarKey cannot
// move the keys this test serves.
const (
	avatarRevision    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	versionedAvatar   = "profile-avatars/1/profile-1/" + avatarRevision + "/w256.webp"
	versionedOriginal = "profile-avatars/1/profile-1/" + avatarRevision + "/original.webp"
	legacyAvatar      = "profile-avatars/1/profile-1/w256.webp"
	legacyOriginal    = "profile-avatars/1/profile-1/original.webp"

	avatarWeek       = "private, max-age=604800, immutable"
	avatarRevalidate = "private, no-cache"
)

// avatarRouteFixture is one profile whose avatar the /UserImage route serves
// from an in-memory store.
type avatarRouteFixture struct {
	pseudoID uuid.UUID
	store    userstore.UserStore
	blobs    *countingBlobs
	avatars  *compatUserAvatars
	handler  *ImagesHandler
}

// countingBlobs counts the reads of the store it wraps.
type countingBlobs struct {
	blobstore.Store
	gets int
}

func (c *countingBlobs) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	c.gets++
	return c.Store.Get(ctx, key)
}

func newAvatarRouteFixture(t *testing.T) *avatarRouteFixture {
	t.Helper()
	pseudoID := PseudoUserID(1, "profile-1")
	sessions := NewSessionStore(time.Hour, nil)
	if err := sessions.Put(Session{Token: "token", ProfileID: "profile-1", PseudoUserID: pseudoID, StreamAppUserID: 1}); err != nil {
		t.Fatal(err)
	}
	blobs := &countingBlobs{Store: blobstoretest.New()}
	for key, body := range map[string]string{versionedAvatar: "versioned bytes", legacyAvatar: "legacy bytes"} {
		if err := blobs.Put(t.Context(), key, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	store := newJellycompatUserStore(t)
	avatars := newCompatUserAvatars(sessions, compatTestUserStoreProvider{store: store}, blobs, nil)
	return &avatarRouteFixture{
		pseudoID: pseudoID, store: store, blobs: blobs, avatars: avatars,
		handler: &ImagesHandler{userAvatars: avatars, now: time.Now},
	}
}

// setAvatar points the profile at ref and returns the row as stored.
func (f *avatarRouteFixture) setAvatar(t *testing.T, ref string) *userstore.Profile {
	t.Helper()
	if err := f.store.UpdateProfile(t.Context(), "profile-1", userstore.UpdateProfileInput{Avatar: &ref}); err != nil {
		t.Fatal(err)
	}
	profile, err := f.store.GetProfile(t.Context(), "profile-1")
	if err != nil || profile == nil {
		t.Fatalf("GetProfile = %v, %v", profile, err)
	}
	return profile
}

// fetch requests the avatar with an image tag and an If-None-Match value, each
// left out when empty.
func (f *avatarRouteFixture) fetch(t *testing.T, tag, ifNoneMatch string) *httptest.ResponseRecorder {
	t.Helper()
	query := url.Values{"userId": {compatUserID(f.pseudoID)}}
	if tag != "" {
		query.Set("tag", tag)
	}
	req := httptest.NewRequest(http.MethodGet, "/UserImage?"+query.Encode(), nil)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	f.handler.HandleUserImage(rec, req)
	return rec
}

// TestJellyfinUserAvatarCacheHeaders pins the cache headers of /UserImage: a
// versioned avatar fetched with its current PrimaryImageTag may be kept for a
// week, everything else revalidates, and the strong ETag turns a revalidation
// into a 304. The tag of a versioned avatar follows its key alone.
func TestJellyfinUserAvatarCacheHeaders(t *testing.T) {
	f := newAvatarRouteFixture(t)

	t.Run("versioned avatar with its current tag", func(t *testing.T) {
		tag := f.avatars.primaryImageTag(f.setAvatar(t, "upload:"+versionedOriginal))
		rec := f.fetch(t, tag, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != avatarWeek {
			t.Errorf("Cache-Control = %q, want %q", got, avatarWeek)
		}
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatal("no ETag")
		}
		if again := f.fetch(t, tag, etag); again.Code != http.StatusNotModified {
			t.Errorf("a repeat with If-None-Match %s answered %d, want 304", etag, again.Code)
		}
	})

	// A versioned key never changes its bytes, so a client that revalidates
	// one it holds gets its 304 without a storage read.
	t.Run("versioned revalidation reads no bytes", func(t *testing.T) {
		f.setAvatar(t, "upload:"+versionedOriginal)
		etag := f.fetch(t, "", "").Header().Get("ETag")
		reads := f.blobs.gets
		rec := f.fetch(t, "", etag)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("revalidation with If-None-Match %s answered %d, want 304", etag, rec.Code)
		}
		if f.blobs.gets != reads {
			t.Errorf("the 304 read the avatar from storage %d time(s), want none", f.blobs.gets-reads)
		}
		if got := rec.Header().Get("ETag"); got != etag {
			t.Errorf("304 ETag = %q, want %q", got, etag)
		}
		if got := rec.Header().Get("Cache-Control"); got != avatarRevalidate {
			t.Errorf("304 Cache-Control = %q, want %q", got, avatarRevalidate)
		}
	})

	t.Run("versioned avatar without a current tag", func(t *testing.T) {
		f.setAvatar(t, "upload:"+versionedOriginal)
		for name, tag := range map[string]string{"untagged": "", "stale tag": "0000000000000000"} {
			rec := f.fetch(t, tag, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status = %d, want 200", name, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != avatarRevalidate {
				t.Errorf("%s: Cache-Control = %q, want %q", name, got, avatarRevalidate)
			}
			if rec.Header().Get("ETag") == "" {
				t.Errorf("%s: no ETag", name)
			}
		}
	})

	t.Run("legacy avatar with its current tag", func(t *testing.T) {
		tag := f.avatars.primaryImageTag(f.setAvatar(t, "upload:"+legacyOriginal))
		rec := f.fetch(t, tag, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != avatarRevalidate {
			t.Errorf("Cache-Control = %q, want %q", got, avatarRevalidate)
		}
	})

	// The two profile rows of each case differ only in UpdatedAt, an hour apart,
	// so the SQLite store's one-second precision plays no part.
	t.Run("tag follows the key for a versioned avatar only", func(t *testing.T) {
		earlier := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name    string
			ref     string
			sameTag bool
		}{
			{"versioned", "upload:" + versionedOriginal, true},
			{"legacy", "upload:" + legacyOriginal, false},
		} {
			a := &userstore.Profile{ID: "profile-1", Avatar: tc.ref, UpdatedAt: earlier.Format(time.RFC3339)}
			b := &userstore.Profile{ID: "profile-1", Avatar: tc.ref, UpdatedAt: earlier.Add(time.Hour).Format(time.RFC3339)}
			tagA, tagB := f.avatars.primaryImageTag(a), f.avatars.primaryImageTag(b)
			if tagA == "" || tagB == "" {
				t.Fatalf("%s: empty tag (%q, %q)", tc.name, tagA, tagB)
			}
			if (tagA == tagB) != tc.sameTag {
				t.Errorf("%s: tags %q and %q for profiles an hour apart: same = %v, want %v", tc.name, tagA, tagB, tagA == tagB, tc.sameTag)
			}
		}
	})
}

// TestJellyfinUserAvatarOtherPreconditions pins what the early 304 leaves
// alone: it answers only a plain revalidation. If-Match, which RFC 9110
// evaluates first, and If-None-Match: *, which asks whether the object exists,
// go through the standard path after the read.
func TestJellyfinUserAvatarOtherPreconditions(t *testing.T) {
	f := newAvatarRouteFixture(t)
	f.setAvatar(t, "upload:"+versionedOriginal)
	etag := f.fetch(t, "", "").Header().Get("ETag")
	query := url.Values{"userId": {compatUserID(f.pseudoID)}}
	req := httptest.NewRequest(http.MethodGet, "/UserImage?"+query.Encode(), nil)
	req.Header.Set("If-None-Match", etag)
	req.Header.Set("If-Match", `"another"`)
	rec := httptest.NewRecorder()
	f.handler.HandleUserImage(rec, req)
	if rec.Code != http.StatusPreconditionFailed {
		t.Errorf("a failing If-Match with a matching If-None-Match answered %d, want 412", rec.Code)
	}

	if _, err := f.blobs.Delete(t.Context(), []string{versionedAvatar}); err != nil {
		t.Fatal(err)
	}
	if rec := f.fetch(t, "", "*"); rec.Code != http.StatusNotFound {
		t.Errorf("If-None-Match: * for an avatar whose object is gone answered %d, want 404", rec.Code)
	}
}

func TestBundledAvatarWithoutUploadStore(t *testing.T) {
	f := newAvatarRouteFixture(t)
	f.avatars.blobs = nil
	f.avatars.presets = fstest.MapFS{"profile-avatars/farm-cow.png": {Data: []byte("cow")}}
	tag := f.avatars.primaryImageTag(f.setAvatar(t, "preset:farm-cow"))
	rec := f.fetch(t, tag, "")
	if tag == "" || rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != "cow" {
		t.Fatalf("preset tag %q, response %d %v %s", tag, rec.Code, rec.Header(), rec.Body)
	}
	f.setAvatar(t, "upload:"+versionedOriginal)
	if rec := f.fetch(t, tag, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("upload with no store returned %d", rec.Code)
	}
}
