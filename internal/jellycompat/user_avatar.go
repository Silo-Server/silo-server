package jellycompat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// compatUserID formats a pseudo-user id in Jellyfin's Guid form (jellyfinGUID).
// Clients that validate the shape (Seerr's avatar proxy accepts only
// /^[a-f0-9]{32}$/) reject the dashed form.
func compatUserID(id uuid.UUID) string {
	return jellyfinGUID(id)
}

// isPseudoUser reports whether raw names id. It accepts the 32-digit form
// Silo now emits and the dashed form it emitted before, which clients that
// signed in earlier still send in routes and queries.
func isPseudoUser(raw string, id uuid.UUID) bool {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	return err == nil && parsed == id
}

// pseudoUserOwner is the account and household profile a pseudo-user id was
// derived from (see PseudoUserID).
type pseudoUserOwner struct {
	UserID    int
	ProfileID string
}

// pseudoUserTokenLookup is implemented by session persistence that can find
// the sessions of a pseudo-user id across replicas.
type pseudoUserTokenLookup interface {
	PseudoUserTokens(ctx context.Context, id uuid.UUID, now time.Time, limit int) ([]string, error)
}

// maxUserAvatarBytes bounds the display variant read into memory. Uploads are
// re-encoded to a 256px WebP, a few tens of kilobytes.
const maxUserAvatarBytes = 2 << 20

// userAvatarRevalidate is the Cache-Control of a response a client may keep
// only after it revalidates: a request without the current PrimaryImageTag, and
// an avatar stored at a name that a later upload can overwrite.
const userAvatarRevalidate = "private, no-cache"

// A pseudo-user maps to a household profile. Its avatar is either a
// bundled PNG from the frontend or an upload from the private store.
type compatUserAvatars struct {
	owners  *SessionStore
	stores  userstore.UserStoreProvider
	blobs   blobstore.Store
	presets fs.FS
}

func newCompatUserAvatars(owners *SessionStore, stores userstore.UserStoreProvider, blobs blobstore.Store, presets fs.FS) *compatUserAvatars {
	if stores == nil || (blobs == nil && presets == nil) {
		return nil
	}
	return &compatUserAvatars{owners: owners, stores: stores, blobs: blobs, presets: presets}
}

func (a *compatUserAvatars) presetPath(profile *userstore.Profile) string {
	if a.presets == nil {
		return ""
	}
	ref := profileavatar.Reference(profile.ID, profile.Avatar)
	return strings.TrimPrefix(profileavatar.PresetURL(ref), "/")
}

// primaryImageTag returns the PrimaryImageTag for a profile, or "" when it has
// no avatar this listener serves. A versioned avatar key names the hash of its
// bytes, so the key alone is the tag and a profile edit leaves it alone. A
// legacy key is overwritten in place by an older build's upload, so the tag
// also follows the profile row's edit time.
func (a *compatUserAvatars) primaryImageTag(profile *userstore.Profile) string {
	if a == nil || profile == nil {
		return ""
	}
	if preset := a.presetPath(profile); preset != "" {
		return tagValue("user-avatar:" + preset)
	}
	key, ok := userstore.UploadedAvatarDisplayKey(profile.Avatar)
	if !ok || a.blobs == nil {
		return ""
	}
	if parts, ok := artworkkey.ParseAvatarKey(key); ok && parts.Revision != "" {
		return tagValue("user-avatar:" + key)
	}
	return tagValue("user-avatar:" + key + ":" + profile.UpdatedAt)
}

// errNoUserAvatar reports a pseudo-user with no servable avatar: unknown id,
// deleted profile, or no image.
var errNoUserAvatar = errors.New("user avatar not found")

// userAvatarRef names either an uploaded display key or a bundled preset.
type userAvatarRef struct {
	preset string
	key    string
	tag    string
}

type userAvatarImage struct {
	data        []byte
	contentType string
	modTime     time.Time
}

// resolve finds the avatar a pseudo-user's profile names, without reading it.
func (a *compatUserAvatars) resolve(ctx context.Context, id uuid.UUID) (userAvatarRef, error) {
	var none userAvatarRef
	if a == nil || a.owners == nil {
		return none, errNoUserAvatar
	}
	owner, err := a.owners.PseudoUserOwner(ctx, id)
	if errors.Is(err, ErrSessionNotFound) {
		return none, errNoUserAvatar
	}
	if err != nil {
		return none, err
	}
	store, err := a.stores.ForUser(ctx, owner.UserID)
	if err != nil {
		return none, fmt.Errorf("open user store: %w", err)
	}
	profile, err := store.GetProfile(ctx, owner.ProfileID)
	if err != nil {
		return none, fmt.Errorf("load profile: %w", err)
	}
	if profile == nil {
		return none, errNoUserAvatar
	}
	if preset := a.presetPath(profile); preset != "" {
		return userAvatarRef{preset: preset, tag: a.primaryImageTag(profile)}, nil
	}
	key, ok := userstore.UploadedAvatarDisplayKey(profile.Avatar)
	if !ok || a.blobs == nil {
		return none, errNoUserAvatar
	}
	return userAvatarRef{key: key, tag: a.primaryImageTag(profile)}, nil
}

// read loads the image selected by resolve.
func (a *compatUserAvatars) read(ctx context.Context, ref userAvatarRef) (userAvatarImage, error) {
	var none userAvatarImage
	if ref.preset != "" {
		data, err := fs.ReadFile(a.presets, ref.preset)
		if errors.Is(err, fs.ErrNotExist) {
			return none, errNoUserAvatar
		}
		return userAvatarImage{data: data, contentType: "image/png"}, err
	}
	key := ref.key
	body, info, err := a.blobs.Get(ctx, key)
	if errors.Is(err, blobstore.ErrNotFound) {
		return none, errNoUserAvatar
	}
	if err != nil {
		return none, fmt.Errorf("read avatar: %w", err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxUserAvatarBytes+1))
	if err != nil {
		return none, fmt.Errorf("read avatar: %w", err)
	}
	if len(data) > maxUserAvatarBytes {
		return none, fmt.Errorf("avatar %s exceeds %d bytes", key, maxUserAvatarBytes)
	}
	contentType := mime.TypeByExtension(path.Ext(key))
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	return userAvatarImage{data: data, contentType: contentType, modTime: info.ModTime}, nil
}

// ifNoneMatchLists reports whether an If-None-Match header lists etag,
// compared weakly as RFC 9110 has it for this header. "*" is not a match
// here: it asks whether the object exists, which only a read answers.
func ifNoneMatchLists(header, etag string) bool {
	for candidate := range strings.SplitSeq(header, ",") {
		if strings.TrimPrefix(strings.TrimSpace(candidate), "W/") == etag {
			return true
		}
	}
	return false
}

// HandleUserImage serves a Jellyfin user's avatar.
//
// Jellyfin user-image GETs are anonymous: clients fetch avatars through plain
// image loaders that carry no auth, and Seerr's avatar proxy fetches
// /UserImage?UserId= server-side. The pseudo-user id is resolved through the
// compat session rows, so any replica can answer. A user without an
// avatar answers 404, which clients and Seerr treat as "draw the default".
//
// The response carries a strong ETag: a versioned avatar's revision, which
// names its bytes, or a digest of a legacy avatar's bytes. A request that names
// the profile's current PrimaryImageTag may keep a versioned avatar for a week
// (artworkkey.ResponseCacheControl); any other request, and any legacy avatar,
// revalidates, and a matching If-None-Match answers 304, for a versioned avatar
// without reading the object. A request tagged by an image proxy
// (compatImageProxyTagSuffix) never equals the current tag and so always
// revalidates.
func (h *ImagesHandler) HandleUserImage(w http.ResponseWriter, r *http.Request) {
	raw := chiURLParam(r, "id")
	if raw == "" {
		// The modern /UserImage route carries the id as a query parameter.
		raw = newCaseInsensitiveQuery(r.URL.Query()).Get("userId")
	}
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		writeError(w, http.StatusNotFound, "NotFound", "User image not found")
		return
	}
	ref, err := h.userAvatars.resolve(r.Context(), id)
	if err != nil {
		writeUserAvatarError(w, r, err)
		return
	}
	h.serveUserAvatar(w, r, ref)
}

// writeUserAvatarError answers a failed resolve or read: 404 for a user with no
// servable avatar, 503 for anything else.
func writeUserAvatarError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNoUserAvatar) {
		writeError(w, http.StatusNotFound, "NotFound", "User image not found")
		return
	}
	slog.WarnContext(r.Context(), "jellycompat user avatar load failed", "error", err)
	writeError(w, http.StatusServiceUnavailable, "ServiceUnavailable", "User image unavailable")
}

// serveUserAvatar answers HandleUserImage for the avatar ref names.
func (h *ImagesHandler) serveUserAvatar(w http.ResponseWriter, r *http.Request, ref userAvatarRef) {
	cacheControl := userAvatarRevalidate
	if ref.preset == "" && ref.tag != "" && ref.tag == compatImageRequestTag(r) {
		cacheControl = artworkkey.ResponseCacheControl(ref.key, time.Time{}, h.clock())
	}
	// A versioned key never changes its bytes, so its revision is a strong
	// ETag and a revalidation that lists it needs no storage read. A request
	// with another precondition, which RFC 9110 evaluates first, goes through
	// http.ServeContent after the read like any other.
	var etag string
	if parts, ok := artworkkey.ParseAvatarKey(ref.key); ok && parts.Revision != "" {
		etag = `"` + parts.Revision + `"`
		if r.Header.Get("If-Match") == "" && r.Header.Get("If-Unmodified-Since") == "" &&
			ifNoneMatchLists(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", cacheControl)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	image, err := h.userAvatars.read(r.Context(), ref)
	if err != nil {
		writeUserAvatarError(w, r, err)
		return
	}
	if etag == "" {
		sum := sha256.Sum256(image.data)
		etag = `"` + hex.EncodeToString(sum[:8]) + `"`
	}
	w.Header().Set("Content-Type", image.contentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, "", image.modTime, bytes.NewReader(image.data))
}
