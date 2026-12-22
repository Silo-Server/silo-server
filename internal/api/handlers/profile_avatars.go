package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	profileAvatarUploadPrefix = userstore.AvatarUploadPrefix
	profileAvatarMaxFileSize  = 10 << 20
)

func normalizePresetAvatarReference(profileID, raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, profileAvatarUploadPrefix) {
		return "", fmt.Errorf("custom upload avatar references are not allowed in JSON profile updates")
	}
	value = profileavatar.Reference(profileID, value)
	if profileavatar.PresetURL(value) == "" {
		return "", fmt.Errorf("unknown avatar preset")
	}
	return value, nil
}

// avatarBusyError is the retryable 503 for an avatar write that could not take
// the account's lock in time, lost it, or met a throttled store.
func avatarBusyError(cause error) *APIError {
	e := apiError(http.StatusServiceUnavailable, "service_unavailable", "The server is busy; try again in a moment")
	e.RetryAfter = 30
	return e.WithCause(cause)
}

// avatarError renders an error from a callback run under the avatar lock: an
// *APIError the callback chose stands, the lock's busy and lost errors become
// the retryable 503, a missing account is the profile's 404, and any other
// error is the caller's fallback.
func avatarError(err error, fallback *APIError) *APIError {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, profileavatar.ErrBusy), errors.Is(err, profileavatar.ErrLockLost), errors.Is(err, blobstore.ErrThrottled):
		return avatarBusyError(err)
	case errors.Is(err, profileavatar.ErrAccountGone):
		return apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	return fallback
}

// ProfileAvatarUpload is an avatar upload with its multipart part already
// extracted and its caller already reduced to an identity.
type ProfileAvatarUpload struct {
	UserID    int
	ProfileID string
	// ActiveProfileID is the profile the caller acts as ("" when none).
	ActiveProfileID string
	// VerifyProfile confirms a PIN-locked primary profile is verified for
	// this request; it returns access.ErrProfileUnverified when it is not.
	VerifyProfile func(profile *userstore.Profile) error
	// AccountAdmin marks a server administrator managing this account's
	// household through the admin API (the caller already passed the acting
	// admin check and the Owner rules); it replaces the household-manager
	// check.
	AccountAdmin bool
	// ContentType is the part's declared media type; JPEG, PNG and WebP are
	// accepted.
	ContentType string
	File        io.Reader
	// SourceSHA256 is the lower-case hex SHA-256 of the picture's file as it
	// was first uploaded, which a device copying a picture from another
	// server sends; "" stores the hash of the bytes received.
	SourceSHA256 string
}

// ProfileAvatarDeleteCommand is an avatar removal with its caller already
// reduced to an identity. The caller fields mean what they do on
// ProfileAvatarUpload.
type ProfileAvatarDeleteCommand struct {
	UserID          int
	ProfileID       string
	ActiveProfileID string
	VerifyProfile   func(profile *userstore.Profile) error
	AccountAdmin    bool
}

// authorizeAvatarWrite applies the profile edit's household rule to an avatar
// write: the household manager, or a server administrator through the admin
// API, may change any profile's avatar, and any other caller only the avatar
// of the profile it acts as. As with CreateProfile's first profile, a caller
// acting as no profile may change the avatar of an account's only profile:
// there is no other member to protect, and the web app uploads a new first
// profile's picture before it selects that profile.
func authorizeAvatarWrite(
	ctx context.Context,
	store userstore.UserStore,
	accountAdmin bool,
	activeProfileID, profileID string,
	verify func(*userstore.Profile) error,
) error {
	if activeProfileID != "" && activeProfileID == profileID {
		return nil
	}
	if activeProfileID == "" && !accountAdmin {
		profiles, err := store.ListProfiles(ctx)
		if err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to list profiles")
		}
		if len(profiles) == 1 && profiles[0].ID == profileID {
			return nil
		}
	}
	canManage, _, err := manageHouseholdAs(ctx, store, accountAdmin, activeProfileID, verify)
	if err != nil {
		return profileManagementError(err)
	}
	if !canManage {
		return apiError(http.StatusForbidden, "forbidden", "You can only change the active profile's avatar")
	}
	return nil
}

// UploadAvatar stores a profile's uploaded avatar: the store guard, the
// profile lookup, the household check (authorizeAvatarWrite), the media-type
// and size checks, the resized variants, the object writes and the profile
// reference. uploadProfileAvatar and uploadAdminUserProfileAvatar call it; a
// failure is an *APIError carrying the v1 status, code and message. The
// caller must have checked that the upload store is configured
// (AvatarUploadEnabled) so a missing store is a 503 rather than a bug.
func (h *ProfileHandler) UploadAvatar(ctx context.Context, up ProfileAvatarUpload) (ProfileView, error) {
	var none ProfileView
	if !h.Avatars.Enabled() {
		return none, apiError(http.StatusServiceUnavailable, "unavailable", "Avatar upload storage is not configured")
	}
	userID, profileID := up.UserID, up.ProfileID
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil || profile == nil {
		return none, apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	if err := authorizeAvatarWrite(ctx, store, up.AccountAdmin, up.ActiveProfileID, profileID, up.VerifyProfile); err != nil {
		return none, err
	}

	if posterExtension(up.ContentType) == "" {
		return none, apiError(http.StatusBadRequest, "bad_request", "Unsupported image type; use JPEG, PNG, or WebP")
	}

	data, err := io.ReadAll(io.LimitReader(up.File, profileAvatarMaxFileSize+1))
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to read upload")
	}
	if len(data) > profileAvatarMaxFileSize {
		return none, apiError(http.StatusRequestEntityTooLarge, "too_large", "Avatar must be under 10 MB")
	}

	result, err := imageutil.GenerateSquareVariants(data, []int{256})
	if errors.Is(err, imageutil.ErrBusy) {
		return none, apiError(http.StatusServiceUnavailable, "unavailable", "Image processing is busy; try again shortly")
	}
	if err != nil {
		return none, apiError(http.StatusBadRequest, "bad_request", "Invalid image file")
	}
	revision := result.Revision()

	// The storage identity is recorded before the lock takes a connection: the
	// first write would otherwise need a second one for the settings row.
	if err := h.Avatars.RecordIdentity(ctx); err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to store avatar")
	}

	sourceHash := up.SourceSHA256
	if sourceHash == "" {
		sum := sha256.Sum256(data)
		sourceHash = hex.EncodeToString(sum[:])
	}
	err = h.Avatars.WithUploadLock(ctx, userID, store, func(ctx context.Context, held *profileavatar.Held) error {
		locked, err := held.Store().GetProfile(ctx, profileID)
		if err != nil || locked == nil {
			return apiError(http.StatusNotFound, "not_found", "Profile not found")
		}
		displaced := locked.Avatar
		if err := held.Publish(ctx, profileID, revision, displaced, result.Variants); err != nil {
			return avatarError(err, apiError(http.StatusInternalServerError, "internal_error", "Failed to store avatar"))
		}
		ref := profileAvatarUploadPrefix + artworkkey.AvatarKey(userID, profileID, revision, "original")
		if err := held.WriteRefWithSource(ctx, profileID, ref, &sourceHash); err != nil {
			return avatarError(err, apiError(http.StatusInternalServerError, "internal_error", "Failed to save avatar"))
		}
		held.Settle(ctx, profileID, displaced)
		return nil
	})
	if err != nil {
		return none, avatarError(err, apiError(http.StatusInternalServerError, "internal_error", "Failed to store avatar"))
	}

	updatedProfile, err := store.GetProfile(ctx, profileID)
	if err != nil || updatedProfile == nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to retrieve updated profile")
	}
	return h.toProfileResponse(ctx, store, *updatedProfile), nil
}

// DeleteAvatar clears a profile's uploaded avatar (a preset reference is
// left alone) and removes its objects, under the account's avatar lock, after
// the household check (authorizeAvatarWrite). deleteProfileAvatar and
// deleteAdminUserProfileAvatar call it; a failure is an *APIError carrying
// the v1 status, code and message.
func (h *ProfileHandler) DeleteAvatar(ctx context.Context, cmd ProfileAvatarDeleteCommand) (ProfileView, error) {
	var none ProfileView
	userID, profileID := cmd.UserID, cmd.ProfileID
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	profile, err := store.GetProfile(ctx, profileID)
	if err != nil || profile == nil {
		return none, apiError(http.StatusNotFound, "not_found", "Profile not found")
	}
	if err := authorizeAvatarWrite(ctx, store, cmd.AccountAdmin, cmd.ActiveProfileID, profileID, cmd.VerifyProfile); err != nil {
		return none, err
	}

	err = h.Avatars.WithLock(ctx, userID, store, func(ctx context.Context, held *profileavatar.Held) error {
		locked, err := held.Store().GetProfile(ctx, profileID)
		if err != nil || locked == nil {
			return apiError(http.StatusNotFound, "not_found", "Profile not found")
		}
		if userstore.IsUploadedAvatarRef(locked.Avatar) {
			// A preset reference stays. A failed write deletes no file.
			if err := held.WriteRef(ctx, profileID, ""); err != nil {
				return avatarError(err, apiError(http.StatusInternalServerError, "internal_error", "Failed to clear avatar"))
			}
		}
		held.Remove(ctx, profileID)
		return nil
	})
	if err != nil {
		return none, avatarError(err, apiError(http.StatusInternalServerError, "internal_error", "Failed to clear avatar"))
	}

	updatedProfile, err := store.GetProfile(ctx, profileID)
	if err != nil || updatedProfile == nil {
		return none, apiError(http.StatusInternalServerError, "internal_error", "Failed to retrieve updated profile")
	}
	return h.toProfileResponse(ctx, store, *updatedProfile), nil
}

// profileAvatarSourceSHA256 returns the source hash of the profile's uploaded
// avatar, "" when the avatar is not an upload. An upload stored before the
// server kept hashes has none: the hash of its stored original stands in,
// computed the first time it is asked for and kept, so every later answer
// and every server the picture is copied to names it the same way. A store
// that keeps no hashes gets the computed one each time.
func (h *ProfileHandler) profileAvatarSourceSHA256(ctx context.Context, store userstore.UserStore, profile userstore.Profile) (string, error) {
	if !userstore.IsUploadedAvatarRef(profile.Avatar) {
		return "", nil
	}
	if profile.AvatarSourceSHA256 != "" {
		return profile.AvatarSourceSHA256, nil
	}
	if !h.Avatars.Enabled() {
		return "", errors.New("avatar upload storage is not configured")
	}
	sum, err := h.Avatars.StoredHash(ctx, profile.Avatar)
	if err != nil {
		return "", fmt.Errorf("reading avatar of profile %s: %w", profile.ID, err)
	}
	recorder, ok := store.(userstore.ProfileAvatarHashRecorder)
	if !ok {
		return sum, nil
	}
	recorded, err := recorder.RecordProfileAvatarSourceSHA256(ctx, profile.ID, profile.Avatar, sum)
	if err != nil {
		return "", err
	}
	if recorded {
		return sum, nil
	}
	// Nothing was written: the picture changed, another request recorded a
	// hash first, or the store behind a decorator keeps no hashes. Answer
	// with what the profile holds now, and with the computed hash when it
	// still shows this picture with none recorded.
	current, err := store.GetProfile(ctx, profile.ID)
	if err != nil {
		return "", err
	}
	if current == nil {
		return "", fmt.Errorf("profile %s not found", profile.ID)
	}
	if current.AvatarSourceSHA256 == "" && current.Avatar == profile.Avatar {
		return sum, nil
	}
	return current.AvatarSourceSHA256, nil
}
