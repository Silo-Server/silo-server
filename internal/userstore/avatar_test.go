package userstore

import (
	"strings"
	"testing"
)

// The display variant sits beside its original and shares its revision: the
// legacy original has none, an uploaded one names the revision of its bytes.
func TestAvatarDisplayKeyMapsBothShapes(t *testing.T) {
	revision := strings.Repeat("a", 64)
	for _, tc := range []struct{ name, original, want string }{
		{"legacy", "profile-avatars/1/p1/original.webp", "profile-avatars/1/p1/w256.webp"},
		{"versioned", "profile-avatars/1/p1/original." + revision + ".webp", "profile-avatars/1/p1/w256." + revision + ".webp"},
		{"a bare directory", "profile-avatars/1/p1/", "profile-avatars/1/p1/w256.webp"},
	} {
		if got := AvatarDisplayKey(tc.original); got != tc.want {
			t.Errorf("%s: AvatarDisplayKey(%q) = %q, want %q", tc.name, tc.original, got, tc.want)
		}
		ref := AvatarUploadPrefix + tc.original
		if got, ok := UploadedAvatarDisplayKey(ref); !ok || got != tc.want {
			t.Errorf("%s: UploadedAvatarDisplayKey(%q) = %q, %v, want %q", tc.name, ref, got, ok, tc.want)
		}
	}
	if _, ok := UploadedAvatarDisplayKey("preset:avatar-1"); ok {
		t.Error("a preset reference has no display key")
	}
}
