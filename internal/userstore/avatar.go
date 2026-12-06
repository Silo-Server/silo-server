package userstore

import (
	"path"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
)

// AvatarUploadPrefix marks a Profile.Avatar that names an uploaded image: the
// rest of the reference is the original's blob key in the operational store.
const AvatarUploadPrefix = "upload:"

// IsUploadedAvatarRef reports whether a Profile.Avatar names an uploaded image.
func IsUploadedAvatarRef(ref string) bool {
	return strings.HasPrefix(strings.TrimSpace(ref), AvatarUploadPrefix)
}

// UploadedAvatarDisplayKey returns the blob key of the 256px variant clients
// display for an uploaded avatar reference, and false for any other reference.
func UploadedAvatarDisplayKey(ref string) (string, bool) {
	if !IsUploadedAvatarRef(ref) {
		return "", false
	}
	return AvatarDisplayKey(strings.TrimPrefix(strings.TrimSpace(ref), AvatarUploadPrefix)), true
}

// AvatarDisplayKey returns the display variant's key beside an uploaded
// avatar's original key: the same revision and extension, so a legacy
// original.webp maps to w256.webp and a versioned original.<revision>.webp to
// w256.<revision>.webp. A key that is not an original names a directory.
func AvatarDisplayKey(originalKey string) string {
	if strings.HasPrefix(path.Base(originalKey), artworkkey.OriginalVariant+".") {
		return artworkkey.Variant(originalKey, "w256")
	}
	return strings.TrimRight(originalKey, "/") + "/w256.webp"
}
