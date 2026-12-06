package jellycompat

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A Jellyfin client's user image is the display variant of the profile's
// uploaded avatar, whether the avatar still has its legacy key or the
// versioned one a new upload stores, and a new upload changes the image tag.
func TestJellyfinUserAvatarServesVersionedAvatar(t *testing.T) {
	store := newJellycompatUserStore(t)
	sessions := NewSessionStore(time.Hour, nil)
	id := uuid.New()
	if err := sessions.Put(Session{Token: "avatar-token", PseudoUserID: id, StreamAppUserID: 1, ProfileID: "profile-1"}); err != nil {
		t.Fatal(err)
	}
	blobs := blobstoretest.New()
	avatars := newCompatUserAvatars(sessions, compatTestUserStoreProvider{store: store}, blobs)

	revision := strings.Repeat("c", 64)
	legacy := "profile-avatars/1/profile-1/original.webp"
	versioned := "profile-avatars/1/profile-1/original." + revision + ".webp"
	small := map[string]string{
		"profile-avatars/1/profile-1/w256.webp":                  "legacy small",
		"profile-avatars/1/profile-1/w256." + revision + ".webp": "versioned small",
	}
	for key, body := range small {
		if err := blobs.Put(t.Context(), key, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	tags := map[string]string{}
	for _, tc := range []struct{ name, original, want string }{
		{"legacy", legacy, "legacy small"},
		{"versioned", versioned, "versioned small"},
	} {
		ref := userstore.AvatarUploadPrefix + tc.original
		if err := store.UpdateProfile(t.Context(), "profile-1", userstore.UpdateProfileInput{Avatar: &ref}); err != nil {
			t.Fatal(err)
		}
		image, err := avatars.load(t.Context(), id)
		if err != nil {
			t.Fatalf("%s avatar: %v", tc.name, err)
		}
		if !bytes.Equal(image.data, []byte(tc.want)) {
			t.Errorf("%s avatar served %q, want %q", tc.name, image.data, tc.want)
		}
		profile, err := store.GetProfile(t.Context(), "profile-1")
		if err != nil || profile == nil {
			t.Fatalf("GetProfile: %v", err)
		}
		tags[tc.name] = avatars.primaryImageTag(profile)
		if tags[tc.name] == "" {
			t.Errorf("%s avatar has no image tag", tc.name)
		}
	}
	if tags["legacy"] == tags["versioned"] {
		t.Errorf("a new upload kept image tag %q", tags["legacy"])
	}
}
