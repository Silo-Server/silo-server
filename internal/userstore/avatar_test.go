package userstore_test

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestAvatarDisplayKeyReadsVersionedRef pins the reader every build already
// runs on the versioned avatar shape. A replica that has not been upgraded, or
// a rollback, reads a new ref through AvatarDisplayKey, so it must map the
// original's key to the w256.webp stored beside it.
func TestAvatarDisplayKeyReadsVersionedRef(t *testing.T) {
	const revision = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	original := artworkkey.AvatarKey(3, "p", revision, "original")
	display := artworkkey.AvatarKey(3, "p", revision, "w256")

	if got := userstore.AvatarDisplayKey(original); got != display {
		t.Errorf("AvatarDisplayKey(%q) = %q, want %q", original, got, display)
	}
	got, ok := userstore.UploadedAvatarDisplayKey("upload:" + original)
	if !ok || got != display {
		t.Errorf("UploadedAvatarDisplayKey(upload ref) = %q, %v, want %q, true", got, ok, display)
	}

	const flat = "profile-avatars/3/p/original.webp"
	if got, want := userstore.AvatarDisplayKey(flat), "profile-avatars/3/p/w256.webp"; got != want {
		t.Errorf("AvatarDisplayKey(%q) = %q, want %q", flat, got, want)
	}
}
