package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	mediacatalog "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The pilot fakes stand in for the v1 handlers' extracted business logic:
// in-memory answers with the same shapes and *handlers.APIError failures.

type fakeAccounts struct {
	needsSetup      bool
	wizardCompleted bool
	wizardErr       error
	users           map[int]handlers.UserView
	err             error
	// signOuts records each accepted ChangePassword's signOutOtherSessions.
	signOuts *[]bool
	// noPassword is the capability's account-state answer for adding a
	// password (AddPasswordAccount).
	noPassword bool
	// addErr answers AddPassword; added records the profile each call
	// carried.
	addErr error
	added  *[]auth.ActingProfile
}

// AddPassword records the checked profile it was handed and answers addErr.
func (f fakeAccounts) AddPassword(_ context.Context, _ *auth.Claims, acting auth.ActingProfile, _ string) error {
	if f.added != nil {
		*f.added = append(*f.added, acting)
	}
	return f.addErr
}

func (f fakeAccounts) NeedsSetup(context.Context) (bool, error) { return f.needsSetup, f.err }
func (f fakeAccounts) SetupWizardCompleted(context.Context) (bool, error) {
	return f.wizardCompleted, f.wizardErr
}

func (f fakeAccounts) CurrentUser(_ context.Context, claims *auth.Claims) (handlers.UserView, error) {
	if f.err != nil {
		return handlers.UserView{}, f.err
	}
	view, ok := f.users[claims.UserID]
	if !ok {
		return handlers.UserView{}, &handlers.APIError{Status: 500, Code: TypeInternalError.ID, Message: "An unexpected error occurred"}
	}
	return view, nil
}

func (f fakeAccounts) OAuthUserView(_ context.Context, user *models.User) handlers.UserView {
	return f.users[user.ID]
}

// passwordChangeAllowed mirrors the v1 rule: a plain login session on the
// primary profile, or an admin with no profile declared. parityDeps' primary
// checker knows p-primary only for the admin account (user 2).
func passwordChangeAllowed(claims *auth.Claims, profileID string) bool {
	if claims == nil || claims.TokenType != auth.TokenTypeAccess || claims.SessionID == "" || claims.ImpersonatorUserID != nil {
		return false
	}
	switch profileID {
	case "":
		return claims.Role == "admin"
	case "p-primary", "p-primary-locked":
		return claims.UserID == 2
	}
	return false
}

func (f fakeAccounts) AccountPasswordCapability(_ context.Context, claims *auth.Claims, profileID string) (handlers.AccountPasswordCapabilityView, error) {
	if f.err != nil {
		return handlers.AccountPasswordCapabilityView{}, f.err
	}
	return handlers.AccountPasswordCapabilityView{
		Configured: true, ChangePassword: passwordChangeAllowed(claims, profileID) && f.users[claims.UserID].Username != "off",
		RequiresCurrentPassword: true, MinimumPasswordLength: auth.MinimumPasswordLength, MaximumPasswordBytes: auth.MaximumPasswordBytes,
		SignOutOtherSessions: true, AddPasswordAccount: f.noPassword,
	}, nil
}

func (f fakeAccounts) AuthorizePasswordChange(_ context.Context, claims *auth.Claims, profileID string) error {
	if f.err != nil {
		return f.err
	}
	if !passwordChangeAllowed(claims, profileID) {
		return &handlers.APIError{Status: 403, Code: "password_change_forbidden", Message: "Changing the account password requires the account's primary profile"}
	}
	return nil
}

// ChangePassword answers the way the real seam does: "pw" is every account's
// current password (as in Login), the limits are the auth package's.
func (f fakeAccounts) ChangePassword(_ context.Context, _ *auth.Claims, current, next string, signOutOtherSessions bool) error {
	switch {
	case f.err != nil:
		return f.err
	case current != "pw":
		return &handlers.APIError{Status: 400, Code: "invalid_current_password", Message: "Current password is incorrect", Field: "current_password"}
	case utf8.RuneCountInString(next) < auth.MinimumPasswordLength:
		return &handlers.APIError{Status: 400, Code: "weak_password", Message: "Password must be at least 8 characters", Field: "new_password"}
	case len(next) > auth.MaximumPasswordBytes:
		return &handlers.APIError{Status: 400, Code: "password_too_long", Message: "Password must be at most 72 bytes", Field: "new_password"}
	case next == "oauth-only":
		return &handlers.APIError{Status: 409, Code: "password_login_disabled", Message: "This account does not use local password sign-in"}
	}
	if f.signOuts != nil {
		*f.signOuts = append(*f.signOuts, signOutOtherSessions)
	}
	return nil
}

// fakeProgressQuery is one ListProgressPage call as the handler made it.
type fakeProgressQuery struct {
	Status    string
	LibraryID int
	After     *userstore.ProgressKey
	Limit     int
}

// fakeProgress supplies pages for transport tests and records the query.
type fakeProgress struct {
	entries []userstore.WatchProgress
	// calls records each query so a test can assert the window and filter
	// the handler asked for.
	calls []fakeProgressQuery
	err   error
	// synced records each SyncProgress batch; failID names an item the
	// fake answers as a failed write.
	synced [][]handlers.ProgressSyncUpdate
	failID string
}

// SyncProgress records the batch and answers ok for every item, error for
// an item the fake is told to fail.
func (f *fakeProgress) SyncProgress(_ context.Context, _ int, _ string, updates []handlers.ProgressSyncUpdate) ([]handlers.ProgressSyncResultView, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.synced = append(f.synced, updates)
	out := make([]handlers.ProgressSyncResultView, 0, len(updates))
	for _, u := range updates {
		r := handlers.ProgressSyncResultView{MediaItemID: u.MediaItemID, Status: "ok"}
		if u.MediaItemID == f.failID {
			r.Status, r.Error = "error", "failed to update progress"
		}
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeProgress) ListProgressPage(_ context.Context, _ int, profileID string, status string, libraryID int, after *userstore.ProgressKey, limit int) ([]userstore.WatchProgress, bool, error) {
	f.calls = append(f.calls, fakeProgressQuery{Status: status, LibraryID: libraryID, After: after, Limit: limit})
	if f.err != nil {
		return nil, false, f.err
	}
	matches := f.page(profileID, status, after, limit+1)
	if len(matches) > limit {
		return matches[:limit], true, nil
	}
	return matches, false, nil
}

// keyBefore reports whether e sorts strictly after the key in
// (UpdatedAt desc, MediaItemID desc) order, i.e. its own key is smaller.
func keyBefore(e userstore.WatchProgress, key userstore.ProgressKey) bool {
	if e.UpdatedAt != key.UpdatedAt {
		return e.UpdatedAt < key.UpdatedAt
	}
	return e.MediaItemID < key.MediaItemID
}

// page is the store: the status set sorted by (UpdatedAt desc, MediaItemID
// desc), strictly after the key, at most limit rows.
func (f *fakeProgress) page(profileID, status string, after *userstore.ProgressKey, limit int) []userstore.WatchProgress {
	var out []userstore.WatchProgress
	for _, e := range f.entries {
		if e.ProfileID != profileID {
			continue
		}
		switch status {
		case "completed":
			if !e.Completed {
				continue
			}
		case "in_progress":
			if e.Completed {
				continue
			}
		}
		if after != nil && !keyBefore(e, *after) {
			continue
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].MediaItemID > out[j].MediaItemID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

type fakeProfiles struct {
	last             *handlers.ProfileUpdateCommand
	lastCreate       *handlers.ProfileCreateCommand
	lastDelete       *handlers.ProfileDeleteCommand
	lastSessions     *handlers.HouseholdSessionsQuery
	lastVerify       *handlers.ProfileVerifyPINCommand
	lastUpload       *fakeUpload
	lastAvatarDelete string
	view             handlers.ProfileView
	sessions         []handlers.PlaybackSessionView
	err              error
	avatarStore      bool
	maxProfiles      int
	// noAvatarStore makes UploadAvatar answer the v1 503 (no upload store).
	noAvatarStore bool
	// lockedPrimary, when set, is the PIN-locked primary profile the fake
	// treats as managing the household: like v1 canManageHouseholdAs it runs
	// the command's verifier for it and answers an unverified one with the
	// 403 profile_management the real service returns.
	lockedPrimary string
}

// AvatarUploadEnabled matches UploadAvatar: only noAvatarStore refuses.
func (f *fakeProfiles) AvatarUploadEnabled() bool { return !f.noAvatarStore }

func (f *fakeProfiles) ListProfiles(_ context.Context, _ int) (handlers.ProfileListView, error) {
	if f.err != nil {
		return handlers.ProfileListView{}, f.err
	}
	return handlers.ProfileListView{Profiles: []handlers.ProfileView{f.view}, AvatarUploadEnabled: f.avatarStore, MaxProfiles: f.maxProfiles}, nil
}

func (f *fakeProfiles) GetProfile(_ context.Context, _ int, profileID string) (handlers.ProfileView, error) {
	if f.err != nil {
		return handlers.ProfileView{}, f.err
	}
	if profileID != f.view.ID {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Profile not found"}
	}
	return f.view, nil
}

func (f *fakeProfiles) CreateProfile(_ context.Context, cmd handlers.ProfileCreateCommand) (handlers.ProfileView, error) {
	f.lastCreate = &cmd
	if f.err != nil {
		return handlers.ProfileView{}, f.err
	}
	if f.lockedPrimary != "" && cmd.ActiveProfileID == f.lockedPrimary {
		if err := cmd.VerifyProfile(&userstore.Profile{ID: f.lockedPrimary}); err != nil {
			return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusForbidden, Code: codeProfileManagement, Message: "Profile management requires verifying the primary profile PIN"}
		}
	}
	view := f.view
	view.ID, view.Name = "p-new", cmd.Request.Name
	return view, nil
}

func (f *fakeProfiles) UpdateProfile(_ context.Context, cmd handlers.ProfileUpdateCommand) (handlers.ProfileView, error) {
	f.last = &cmd
	if f.err != nil {
		return handlers.ProfileView{}, f.err
	}
	if f.lockedPrimary != "" && cmd.ActiveProfileID == f.lockedPrimary {
		if err := cmd.VerifyProfile(&userstore.Profile{ID: f.lockedPrimary}); err != nil {
			return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusForbidden, Code: codeProfileManagement, Message: "Profile management requires verifying the primary profile PIN"}
		}
	}
	return f.view, nil
}

// manage runs the fake's household-manager check: like v1
// canManageHouseholdAs it runs the command's verifier for a PIN-locked
// primary profile and answers an unverified one with the 403
// profile_management the real service returns.
func (f *fakeProfiles) manage(activeProfileID string, verify func(*userstore.Profile) error) error {
	if f.err != nil {
		return f.err
	}
	if f.lockedPrimary != "" && activeProfileID == f.lockedPrimary {
		if err := verify(&userstore.Profile{ID: f.lockedPrimary}); err != nil {
			return &handlers.APIError{Status: http.StatusForbidden, Code: codeProfileManagement, Message: "Profile management requires verifying the primary profile PIN"}
		}
	}
	return nil
}

func (f *fakeProfiles) DeleteProfile(_ context.Context, cmd handlers.ProfileDeleteCommand) error {
	f.lastDelete = &cmd
	if err := f.manage(cmd.ActiveProfileID, cmd.VerifyProfile); err != nil {
		return err
	}
	if cmd.ProfileID == "p-primary" {
		return &handlers.APIError{Status: http.StatusConflict, Code: "primary_profile_protected", Message: "The primary profile cannot be deleted. Delete the user account instead."}
	}
	if cmd.ProfileID != f.view.ID {
		return &handlers.APIError{Status: http.StatusNotFound, Code: TypeNotFound.ID, Message: "Profile not found"}
	}
	return nil
}

func (f *fakeProfiles) ListHouseholdSessions(_ context.Context, q handlers.HouseholdSessionsQuery) ([]handlers.PlaybackSessionView, error) {
	f.lastSessions = &q
	if err := f.manage(q.ActiveProfileID, q.VerifyProfile); err != nil {
		return nil, err
	}
	return f.sessions, nil
}

func (f *fakeProfiles) VerifyPIN(_ context.Context, cmd handlers.ProfileVerifyPINCommand) (handlers.ProfileVerification, error) {
	f.lastVerify = &cmd
	if f.err != nil {
		return handlers.ProfileVerification{}, f.err
	}
	if cmd.ProfileID != f.view.ID {
		return handlers.ProfileVerification{}, &handlers.APIError{Status: http.StatusNotFound, Code: TypeNotFound.ID, Message: "Profile not found or has no PIN"}
	}
	if cmd.PIN != "1234" {
		return handlers.ProfileVerification{Valid: false}, nil
	}
	return handlers.ProfileVerification{Valid: true, ProfileToken: "pvt_fixture", ExpiresAt: fixedTime().Add(12 * time.Hour)}, nil
}

func (f *fakeProfiles) UploadAvatar(_ context.Context, up handlers.ProfileAvatarUpload) (handlers.ProfileView, error) {
	data, _ := io.ReadAll(up.File)
	f.lastUpload = &fakeUpload{ProfileID: up.ProfileID, ContentType: up.ContentType, Size: len(data), SourceSHA256: up.SourceSHA256}
	if f.err != nil {
		return handlers.ProfileView{}, f.err
	}
	if f.noAvatarStore {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusServiceUnavailable, Code: "unavailable", Message: "Avatar upload storage is not configured"}
	}
	if up.ProfileID != f.view.ID {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusNotFound, Code: TypeNotFound.ID, Message: "Profile not found"}
	}
	if len(data) > 10<<20 {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusRequestEntityTooLarge, Code: "too_large", Message: "Avatar must be under 10 MB"}
	}
	if string(data) == "not-an-image" {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "Invalid image file"}
	}
	view := f.view
	view.Avatar, view.AvatarSource, view.AvatarURL = "upload:avatars/1/p-owner/original", "upload", "https://s3.example.test/avatars/1/p-owner/256.jpg"
	return view, nil
}

func (f *fakeProfiles) DeleteAvatar(_ context.Context, cmd handlers.ProfileAvatarDeleteCommand) (handlers.ProfileView, error) {
	f.lastAvatarDelete = cmd.ProfileID
	if f.err != nil {
		return handlers.ProfileView{}, f.err
	}
	if cmd.ProfileID != f.view.ID {
		return handlers.ProfileView{}, &handlers.APIError{Status: http.StatusNotFound, Code: TypeNotFound.ID, Message: "Profile not found"}
	}
	return f.view, nil
}

type fakeUpload struct {
	ProfileID    string
	ContentType  string
	Size         int
	SourceSHA256 string
}

// fixtureProfilelessSession is a live session the reporting node attributed to
// the account but to no profile, as a Jellyfin-protocol client produces; the
// fixture proves the null profile_id validates against the contract.
func fixtureProfilelessSession() handlers.PlaybackSessionView {
	duration := 8520
	return handlers.PlaybackSessionView{
		SessionID: "ps-9c1d", UserID: 1, Username: "laura",
		MediaFileID: 7, RequestedMediaFileID: 7, MediaItemID: "tt0111161", MediaTitle: "The Shawshank Redemption", MediaType: "movie",
		PosterURL: "https://media.example/poster-7.jpg", PlayMethod: "direct", ReportingNode: "api", EffectivePlayMethod: "direct",
		FileDuration: &duration, StartedAt: fixedTime(), UpdatedAt: fixedTime().Add(2 * time.Minute),
		PositionSeconds: 120, IsPaused: true, HasPlaybackControl: false,
		ClientName: "Infuse", ClientVersion: "8.1", ClientLabel: "Infuse 8.1", ClientLabelFull: "Infuse 8.1", ClientUserAgent: "Infuse/8.1",
		SourceContainer: "mkv", SourceVideoCodec: "h264", SourceVideoResolution: "1080p", SourceAudioCodec: "aac",
		VideoDecision: "copy", AudioDecision: "copy", IsJellyfinClient: true,
	}
}

// fixtureSession is one live session with every member set, so the fixture
// shows the whole shape.
func fixtureSession() handlers.PlaybackSessionView {
	season, episode, duration, kbps, channels, node := 1, 3, 2640, 12000, 6, 3
	return handlers.PlaybackSessionView{
		SessionID: "ps-7f3a", UserID: 1, Username: "laura", ProfileID: "p-owner", ProfileName: "Laura",
		MediaFileID: 42, RequestedMediaFileID: 42, MediaItemID: "ep-123", MediaTitle: "Pilot", MediaType: "episode",
		SeriesTitle: "Example Show", SeasonNumber: &season, EpisodeNumber: &episode,
		PosterURL: "https://media.example/poster-42.jpg", PlayMethod: "transcode", ReportingNode: "node-3", NodeDisplayName: "Basement",
		FileDuration: &duration, StartedAt: fixedTime(), UpdatedAt: fixedTime().Add(time.Minute),
		PositionSeconds: 61.5, IsPaused: false, HasPlaybackControl: true,
		ClientIP: "", ClientName: "Silo for Apple TV", ClientVersion: "1.4.0", ClientBuild: "1400", ClientChannel: "release",
		ClientLabel: "Silo for Apple TV 1.4", ClientLabelFull: "Silo for Apple TV 1.4.0 (1400)", ClientUserAgent: "Silo/1.4.0",
		AudioTrackIndex: 0, TranscodeAudio: true, StreamBitrateKbps: &kbps,
		TargetResolution: "1080p", TargetVideoCodec: "h264", TargetAudioCodec: "aac", TargetAudioChannels: &channels, TargetBitrateKbps: &kbps,
		TranscodeHWAccel: "videotoolbox", ToneMapMode: "hardware", SourceContainer: "mkv", SourceBitrateKbps: &kbps,
		SourceVideoCodec: "hevc", SourceVideoResolution: "2160p", SourceAudioCodec: "truehd", SourceAudioChannels: &channels,
		SourceAudioLanguage: "eng", SourceAudioTitle: "TrueHD 7.1", SourceAudioLayout: "7.1",
		RequestedVideoCodec: "h264", RequestedVideoResolution: "1080p", VideoDecision: "transcode", AudioDecision: "transcode",
		EffectivePlayMethod: "transcode", IsJellyfinClient: false,
		RoutingWorkload: "video_transcode", RoutingExecution: "prefer_worker", RoutingExecutionNodeID: &node, RoutingExecutionNodeName: "Basement",
		RoutingEgress: "prefer_proxy", RoutingEgressNodeID: &node, RoutingEgressNodeName: "Basement",
	}
}

// fakeLibraries knows the libraries whose ids are in known.
type fakeLibraries struct {
	known []int
	err   error
}

func (f fakeLibraries) ExistingIDs(_ context.Context, ids []int) ([]int, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []int
	for _, id := range ids {
		if slices.Contains(f.known, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

type fakeAdminUsers struct {
	users []handlers.AdminUserView
	err   error
}

// ListAdminUsersPage mirrors the handler seam: users are kept in id order,
// the page starts strictly after afterID, and has_more is decided by the
// limit+1 probe.
func (f fakeAdminUsers) ListAdminUsersPage(_ context.Context, afterID, limit int, identity string) ([]handlers.AdminUserView, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	page := make([]handlers.AdminUserView, 0, limit)
	for _, u := range f.users {
		if u.ID <= afterID || (identity != "" && !strings.EqualFold(u.Username, identity) && !strings.EqualFold(u.Email, identity)) {
			continue
		}
		if len(page) == limit {
			return page, true, nil
		}
		page = append(page, u)
	}
	return page, false, nil
}

var errStore = errors.New("store unavailable")

// fixtureAccountCreatedAt is the fake account's creation time, at the
// stored microsecond precision: account_created_at must keep all six
// digits, which Instant would cut to three.
var fixtureAccountCreatedAt = time.Date(2025, 3, 14, 9, 26, 53, 589793000, time.UTC)

func fixedTime() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC) }

func fixtureProfileView() handlers.ProfileView {
	return handlers.ProfileView{
		ID: "p-owner", Name: "Laura", Avatar: "preset:farm-cow", AvatarURL: "/profile-avatars/farm-cow.png", AvatarSource: "preset",
		IsPrimary: true, QualityPreference: "auto", Language: "en", SubtitleMode: "auto",
		AutoSkipIntro: true, AllowedLibraryIDs: []int{3}, MaxPlaybackQuality: "1080p",
		CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z",
	}
}

// pilotDeps is parityDeps with every pilot service wired to a fake.
func pilotDeps(progress *fakeProgress, profiles *fakeProfiles) Dependencies {
	deps := parityDeps(false)
	deps.Accounts = fakeAccounts{
		users: map[int]handlers.UserView{
			1: {ID: 1, Username: "laura", Email: "laura@example.test", Role: "user", PolicyPermissions: []string{"marker_edit"}, DownloadAllowed: true, CreatedAt: fixtureAccountCreatedAt},
			2: {ID: 2, Username: "ada", Email: "ada@example.test", Role: "admin", PolicyPermissions: []string{"marker_edit", "metadata_curation"}},
		},
	}
	if progress == nil {
		progress = &fakeProgress{}
	}
	deps.Devices = fixtureDevices()
	deps.Sessions = &fakeSessionService{signupOn: true}
	deps.OAuth = fakeOAuth{codes: map[string]auth.OAuthCompletion{
		"c0de":   {AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600, NextURL: "/me", UserID: 1, SessionID: "s1", Kind: auth.OAuthFlowWeb},
		"n4tive": {AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600, NextURL: "/", UserID: 1, SessionID: "s2", Kind: auth.OAuthFlowNative},
	}}
	deps.Progress = progress
	if profiles == nil {
		profiles = &fakeProfiles{view: fixtureProfileView(), sessions: []handlers.PlaybackSessionView{fixtureSession(), fixtureProfilelessSession()}}
	}
	deps.Profiles = profiles
	deps.Libraries = fakeLibraries{known: []int{1, 2, 3, 4}}
	deps.ProfileSections = &fakeProfileSections{rows: fixtureSectionOverrides()}
	two, yes := 2, true
	groupID := int64(2)
	last := fixedTime()
	deps.AdminUsers = fakeAdminUsers{users: []handlers.AdminUserView{
		{ID: 1, Username: "laura", Email: "laura@example.test", Role: "user", Permissions: []string{}, Enabled: true,
			MaxStreams: &two, DownloadAllowed: &yes, MaxProfiles: 5, AccessGroupID: &groupID,
			EffectivePolicy: handlers.EffectivePolicyView{LibraryIDs: []int{3}, MaxPlaybackQuality: "1080p", MaxStreams: 2, MaxProfiles: 5, TranscodeAllowed: true, Permissions: []string{}},
			CreatedAt:       fixedTime(), UpdatedAt: fixedTime(), LastActiveAt: &last},
		{ID: 2, Username: "ada", Role: "admin", Permissions: []string{"marker_edit"}, Enabled: true, LibraryIDs: []int{}, MaxProfiles: 5,
			EffectivePolicy: handlers.EffectivePolicyView{MaxProfiles: 5, Permissions: []string{"marker_edit", "metadata_curation"}},
			CreatedAt:       fixedTime(), UpdatedAt: fixedTime()},
	}}
	deps.SettingsContract, deps.Settings, deps.PluginSettings, deps.SettingValues = settingsFakes()
	return deps
}

// The settings fakes stand in for the extracted settings seams.

type fakeSettingsContract struct {
	view handlers.SettingsCapabilitiesView
	err  error
}

func (f fakeSettingsContract) Capabilities(context.Context) (handlers.SettingsCapabilitiesView, error) {
	return f.view, f.err
}

// fakeSettingsSeam keeps device overrides in memory keyed by profile and
// device, the way the store does, and answers the resolution the real seam
// performs: the device override when present, else the profile-wide value.
type fakeSettingsSeam struct {
	overlay   handlers.OverlayConfigView
	global    map[string]string
	overrides map[string]handlers.EffectiveSubtitleAppearanceView
	err       error
}

func overrideKey(profileID, deviceID string) string { return profileID + "\x00" + deviceID }

func (f *fakeSettingsSeam) OverlayConfig(context.Context) handlers.OverlayConfigView {
	return f.overlay
}

func (f *fakeSettingsSeam) EffectiveSubtitleAppearance(_ context.Context, _ int, profileID string, device handlers.DeviceMetadata) (handlers.EffectiveSubtitleAppearanceView, error) {
	if f.err != nil {
		return handlers.EffectiveSubtitleAppearanceView{}, f.err
	}
	view := handlers.EffectiveSubtitleAppearanceView{Key: handlers.SubtitleAppearanceSettingKey, ProfileID: profileID, GlobalValue: f.global[profileID], EffectiveValue: f.global[profileID]}
	if o, ok := f.overrides[overrideKey(profileID, device.DeviceID)]; ok {
		view.DeviceValue, view.EffectiveValue, view.HasDeviceOverride = o.DeviceValue, o.DeviceValue, true
		view.DeviceID, view.DeviceName, view.DevicePlatform, view.UpdatedAt = o.DeviceID, o.DeviceName, o.DevicePlatform, o.UpdatedAt
	}
	return view, nil
}

func (f *fakeSettingsSeam) SetDeviceSetting(_ context.Context, cmd handlers.DeviceSettingCommand, value string) error {
	if f.err != nil {
		return f.err
	}
	if cmd.Device.DeviceID == "" {
		return &handlers.APIError{Status: 400, Code: "bad_request", Message: "Device id is required", Field: "device_id"}
	}
	if !json.Valid([]byte(value)) {
		return &handlers.APIError{Status: 400, Code: "bad_request", Message: "subtitle_appearance must be valid JSON", Field: "value"}
	}
	if f.overrides == nil {
		f.overrides = map[string]handlers.EffectiveSubtitleAppearanceView{}
	}
	f.overrides[overrideKey(cmd.ProfileID, cmd.Device.DeviceID)] = handlers.EffectiveSubtitleAppearanceView{
		DeviceValue: value, DeviceID: cmd.Device.DeviceID, DeviceName: cmd.Device.DeviceName, DevicePlatform: cmd.Device.DevicePlatform,
		UpdatedAt: "2026-01-02 03:04:05.678+00",
	}
	return nil
}

func (f *fakeSettingsSeam) DeleteDeviceSetting(_ context.Context, cmd handlers.DeviceSettingCommand) error {
	if f.err != nil {
		return f.err
	}
	delete(f.overrides, overrideKey(cmd.ProfileID, cmd.Device.DeviceID))
	return nil
}

type fakePluginSettingsSeam struct {
	installations []handlers.PluginUserSettingsView
	values        map[int]map[string]string
	err           error
}

func (f *fakePluginSettingsSeam) find(id int) (handlers.PluginUserSettingsView, error) {
	for _, v := range f.installations {
		if v.ID == id {
			return v, nil
		}
	}
	return handlers.PluginUserSettingsView{}, &handlers.APIError{Status: 404, Code: "not_found", Message: "Plugin installation not found"}
}

func (f *fakePluginSettingsSeam) ListUserPluginSettings(context.Context) ([]handlers.PluginUserSettingsView, error) {
	return f.installations, f.err
}

func (f *fakePluginSettingsSeam) GetUserPluginSettings(_ context.Context, _ int, id int) (handlers.PluginUserSettingsDetailView, error) {
	if f.err != nil {
		return handlers.PluginUserSettingsDetailView{}, f.err
	}
	v, err := f.find(id)
	if err != nil {
		return handlers.PluginUserSettingsDetailView{}, err
	}
	return handlers.PluginUserSettingsDetailView{Installation: v, Values: f.values[id]}, nil
}

func (f *fakePluginSettingsSeam) SetUserPluginSettings(_ context.Context, _ int, id int, values map[string]string) error {
	if f.err != nil {
		return f.err
	}
	if _, err := f.find(id); err != nil {
		return err
	}
	if f.values == nil {
		f.values = map[int]map[string]string{}
	}
	f.values[id] = values
	return nil
}

func settingsFakes() (fakeSettingsContract, *fakeSettingsSeam, *fakePluginSettingsSeam, *fakeSettingValuesSeam) {
	contract := fakeSettingsContract{view: handlers.SettingsCapabilitiesView{
		APIVersion: 1, Revision: 12, ContractETag: `"etag-12"`, DefinitionCount: 40,
		Scopes: []string{"account", "profile"}, ClientFamilies: []string{"tv", "web"},
		SupportsBatchedEffective: true, SupportsIdempotentWrites: true, SupportsAtomicShortcuts: true,
	}}
	settings := &fakeSettingsSeam{
		overlay: handlers.OverlayConfigView{Enabled: true, QuickActionsDefault: "both"},
		global:  map[string]string{"p-owner": `{"fontSize":"large"}`},
	}
	plugins := &fakePluginSettingsSeam{
		installations: []handlers.PluginUserSettingsView{{
			ID: 3, PluginID: "org.example.subtitles", Version: "1.2.0",
			UserConfigSchema: []handlers.PluginConfigSchemaView{{Key: "region", Title: "Region", JSONSchema: `{"type":"string"}`}},
			Routes:           []handlers.PluginRouteView{{ID: "dashboard", Method: "GET", Path: "/dashboard", Access: "user", Navigable: true, NavigationLabel: "Dashboard", NavigationKind: "user"}},
			Assets:           []handlers.PluginAssetView{},
			Category:         "Tools",
		}},
		values: map[int]map[string]string{3: {"region": "us"}},
	}
	return contract, settings, plugins, newFakeSettingValuesSeam()
}

// fakeSettingValuesSeam is an in-memory stand-in for the settings values
// core. It keeps the seam's error contract (an *handlers.APIError whose
// Field names the request member) for the decisions the tests exercise:
// unknown keys, missing scope or profile, the nav.shortcuts atomic rule, a
// value the schema refuses, and reads of unset rows.
type fakeSettingValuesSeam struct {
	known    map[string]json.RawMessage // key -> contract default
	values   map[string]handlers.SettingValueView
	revision int64
	err      error
	// contendedLabel, when set, is the shortcut label whose mutation answers
	// the 409 setting_update_conflict the real seam returns once
	// mutateNavigationShortcut exhausts its compare-and-set retries, so a
	// fixture can record that answer deterministically.
	contendedLabel string
}

func newFakeSettingValuesSeam() *fakeSettingValuesSeam {
	return &fakeSettingValuesSeam{
		known: map[string]json.RawMessage{
			"ui.theme":                   json.RawMessage(`"midnight-cinema"`),
			"playback.preferred_quality": json.RawMessage(`"auto"`),
			"nav.shortcuts":              json.RawMessage(`{"items":[]}`),
		},
		values: map[string]handlers.SettingValueView{},
	}
}

func (f *fakeSettingValuesSeam) ContractRevision() int { return 8 }

func settingAPIError(status int, code, field, msg string) *handlers.APIError {
	return &handlers.APIError{Status: status, Code: code, Message: msg, Field: field}
}

// settingContentionError is the error the real seam returns when
// mutateNavigationShortcut exhausts its compare-and-set retries: a 409
// setting_update_conflict with no field, which serviceProblem renders as the
// conflict problem type.
func settingContentionError() *handlers.APIError {
	return &handlers.APIError{Status: http.StatusConflict, Code: "setting_update_conflict",
		Message: "Navigation shortcuts changed too quickly; retry this mutation"}
}

func (f *fakeSettingValuesSeam) identity(req handlers.SettingIdentityRequest) (handlers.SettingValueView, *handlers.APIError) {
	if req.Key == "" {
		return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "key", "A setting key is required")
	}
	if _, ok := f.known[req.Key]; !ok {
		return handlers.SettingValueView{}, settingAPIError(404, "unknown_setting", "key", "No setting named "+req.Key+" exists in this server's contract")
	}
	if req.Scope == "" {
		return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "scope", "A scope is required")
	}
	v := handlers.SettingValueView{Key: req.Key, Scope: req.Scope}
	if req.Scope != "account" {
		v.ProfileID = req.ActiveProfileID
		if v.ProfileID == "" {
			return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "profile_header", "X-Profile-Id header is required for this scope")
		}
		if req.ProfileID != "" && req.ProfileID != v.ProfileID {
			if req.ProfileID != "p-other" {
				return handlers.SettingValueView{}, settingAPIError(404, "not_found", "profile_id", "Profile not found")
			}
			if err := req.VerifyProfile(&userstore.Profile{ID: v.ProfileID}); err != nil {
				return handlers.SettingValueView{}, settingAPIError(403, "forbidden", "", "Profile verification required")
			}
			v.ProfileID = req.ProfileID
		}
	}
	if req.Scope == "profile_device" {
		v.DeviceID = req.DeviceID
		if v.DeviceID == "" {
			v.DeviceID = req.Device.DeviceID
		}
		if v.DeviceID == "" {
			return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "device_header", "X-Silo-Device-Id header is required for a device override")
		}
	}
	if req.Scope == "profile_client" {
		if req.ClientFamily == "" {
			return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "client_family", "X-Silo-Client-Family header must be one of tv, mobile, tablet, desktop or web")
		}
		v.ClientFamily = req.ClientFamily
	}
	if req.Scope == "profile_library" {
		if req.LibraryID != "3" {
			return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "library_id", "library_id must be a positive integer")
		}
		v.LibraryID = 3
	}
	return v, nil
}

func settingRowKey(v handlers.SettingValueView) string {
	return v.Key + "|" + v.Scope + "|" + v.ProfileID + "|" + v.ClientFamily + "|" + v.DeviceID + "|" + fmt.Sprint(v.LibraryID) + "|" + v.SeriesID
}

func (f *fakeSettingValuesSeam) GetSettingValue(_ context.Context, _ int, req handlers.SettingIdentityRequest) (handlers.SettingValueView, error) {
	if f.err != nil {
		return handlers.SettingValueView{}, f.err
	}
	id, apiErr := f.identity(req)
	if apiErr != nil {
		return handlers.SettingValueView{}, apiErr
	}
	stored, ok := f.values[settingRowKey(id)]
	if !ok {
		return handlers.SettingValueView{}, &handlers.APIError{Status: 404, Code: "not_found", Message: "No value is set at this scope"}
	}
	return stored, nil
}

func (f *fakeSettingValuesSeam) ListSettingValues(_ context.Context, _ int, keys []string, req handlers.SettingIdentityRequest) ([]handlers.ExplicitSettingValueView, error) {
	if f.err != nil {
		return nil, f.err
	}
	if len(keys) == 0 {
		return nil, settingAPIError(400, "bad_request", "keys", "Query parameter keys is required")
	}
	req.Key = keys[0]
	id, apiErr := f.identity(req)
	if apiErr != nil {
		if apiErr.Field == "key" {
			apiErr.Field = "keys"
		}
		return nil, apiErr
	}
	out := make([]handlers.ExplicitSettingValueView, 0, len(keys))
	for _, key := range keys {
		if _, ok := f.known[key]; !ok {
			return nil, settingAPIError(404, "unknown_setting", "keys", "No setting named "+key+" exists in this server's contract")
		}
		row := id
		row.Key = key
		e := handlers.ExplicitSettingValueView{Key: key, Scope: row.Scope, ProfileID: row.ProfileID, ClientFamily: row.ClientFamily, DeviceID: row.DeviceID, LibraryID: row.LibraryID}
		if stored, ok := f.values[settingRowKey(row)]; ok {
			e.IsSet, e.Value, e.Revision, e.UpdatedAt = true, stored.Value, stored.Revision, stored.UpdatedAt
		}
		out = append(out, e)
	}
	return out, nil
}

func (f *fakeSettingValuesSeam) SetSettingValue(_ context.Context, _ int, req handlers.SettingIdentityRequest, value json.RawMessage) (handlers.SettingValueView, error) {
	if f.err != nil {
		return handlers.SettingValueView{}, f.err
	}
	id, apiErr := f.identity(req)
	if apiErr != nil {
		return handlers.SettingValueView{}, apiErr
	}
	if id.Key == "nav.shortcuts" {
		return handlers.SettingValueView{}, settingAPIError(400, "atomic_update_required", "key", "nav.shortcuts is updated through the item route")
	}
	if len(value) == 0 {
		return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "value", "value is required")
	}
	var s string
	if err := json.Unmarshal(value, &s); err != nil || s == "" {
		return handlers.SettingValueView{}, settingAPIError(400, "invalid_value", "value", "value must be a non-empty string")
	}
	f.revision++
	id.Value, id.Revision, id.UpdatedAt = value, f.revision, fixedTime().Format(time.RFC3339Nano)
	f.values[settingRowKey(id)] = id
	return id, nil
}

func (f *fakeSettingValuesSeam) DeleteSettingValue(_ context.Context, _ int, req handlers.SettingIdentityRequest) error {
	if f.err != nil {
		return f.err
	}
	id, apiErr := f.identity(req)
	if apiErr != nil {
		return apiErr
	}
	if id.Key == "nav.shortcuts" {
		return settingAPIError(400, "atomic_update_required", "key", "nav.shortcuts is updated through the item route")
	}
	if _, ok := f.values[settingRowKey(id)]; !ok {
		return &handlers.APIError{Status: 404, Code: "not_found", Message: "No value is set at this scope"}
	}
	delete(f.values, settingRowKey(id))
	return nil
}

func (f *fakeSettingValuesSeam) BatchSettingValues(_ context.Context, _ int, entries []handlers.UserSettingBatchEntry) ([]handlers.ExplicitSettingValueView, error) {
	if f.err != nil {
		return nil, f.err
	}
	values, revision := maps.Clone(f.values), f.revision
	out := make([]handlers.ExplicitSettingValueView, 0, len(entries))
	for i, entry := range entries {
		id, apiErr := f.identity(entry.Identity)
		if apiErr != nil {
			return nil, &handlers.SettingBatchEntryError{Index: i, Err: apiErr}
		}
		if entry.Identity.ProfileID != "" && entry.Identity.ProfileID != entry.Identity.ActiveProfileID {
			return nil, &handlers.SettingBatchEntryError{Index: i, Err: &handlers.APIError{Status: http.StatusForbidden, Code: "forbidden", Message: "Cannot act for another profile"}}
		}
		if id.Key == "nav.shortcuts" {
			return nil, &handlers.SettingBatchEntryError{Index: i, Err: settingAPIError(400, "atomic_update_required", "key", "nav.shortcuts is updated through the item route")}
		}
		view := handlers.ExplicitSettingValueView{
			Key: id.Key, Scope: id.Scope, ProfileID: id.ProfileID,
			ClientFamily: id.ClientFamily, DeviceID: id.DeviceID, LibraryID: id.LibraryID, SeriesID: id.SeriesID,
		}
		if entry.Delete {
			delete(values, settingRowKey(id))
		} else {
			if len(entry.Value) == 0 {
				return nil, &handlers.SettingBatchEntryError{Index: i, Err: settingAPIError(400, "bad_request", "value", "value is required")}
			}
			revision++
			id.Value, id.Revision, id.UpdatedAt = entry.Value, revision, fixedTime().Format(time.RFC3339Nano)
			values[settingRowKey(id)] = id
			view.IsSet, view.Value, view.Revision, view.UpdatedAt = true, id.Value, id.Revision, id.UpdatedAt
		}
		out = append(out, view)
	}
	f.values, f.revision = values, revision
	return out, nil
}

func (f *fakeSettingValuesSeam) SetNavigationShortcut(_ context.Context, _ int, profileID string, item json.RawMessage, present bool) (handlers.SettingValueView, error) {
	if f.err != nil {
		return handlers.SettingValueView{}, f.err
	}
	if profileID == "" {
		return handlers.SettingValueView{}, settingAPIError(400, "bad_request", "profile_header", "X-Profile-Id header is required")
	}
	var parsed struct {
		Type  string `json:"type"`
		Label string `json:"label"`
	}
	if err := json.Unmarshal(item, &parsed); err != nil || parsed.Type == "" || parsed.Label == "" {
		return handlers.SettingValueView{}, settingAPIError(400, "invalid_value", "item", "shortcut requires type and label")
	}
	if f.contendedLabel != "" && parsed.Label == f.contendedLabel {
		return handlers.SettingValueView{}, settingContentionError()
	}
	row := handlers.SettingValueView{Key: "nav.shortcuts", Scope: "profile", ProfileID: profileID}
	items := []json.RawMessage{}
	if present {
		items = append(items, item)
	}
	doc, _ := json.Marshal(map[string]any{"items": items})
	f.revision++
	row.Value, row.Revision, row.UpdatedAt = doc, f.revision, fixedTime().Format(time.RFC3339Nano)
	f.values[settingRowKey(row)] = row
	return row, nil
}

func (f *fakeSettingValuesSeam) effective(q handlers.EffectiveSettingsQuery, keys []string, field string) ([]handlers.EffectiveSettingValueView, *handlers.APIError) {
	if len(keys) == 0 {
		keys = []string{"ui.theme", "playback.preferred_quality", "nav.shortcuts"}
	}
	profileID := q.ActiveProfileID
	if q.ProfileID != "" && q.ProfileID != profileID {
		if q.ProfileID != "p-other" {
			return nil, settingAPIError(404, "not_found", "profile_id", "Profile not found")
		}
		if err := q.VerifyProfile(&userstore.Profile{ID: profileID}); err != nil {
			return nil, settingAPIError(403, "forbidden", "", "Profile verification required")
		}
		profileID = q.ProfileID
	}
	out := make([]handlers.EffectiveSettingValueView, 0, len(keys))
	for _, key := range keys {
		def, ok := f.known[key]
		if !ok {
			return nil, settingAPIError(404, "unknown_setting", field, "No setting named "+key+" exists in this server's contract")
		}
		e := handlers.EffectiveSettingValueView{Key: key, Value: def, Source: "default", DefinitionRevision: 3}
		row := handlers.SettingValueView{Key: key, Scope: "profile", ProfileID: profileID}
		if stored, ok := f.values[settingRowKey(row)]; ok {
			e.Value, e.Source, e.Scope, e.ProfileID, e.UpdatedAt = stored.Value, "profile", "profile", profileID, stored.UpdatedAt
			// As the real seam: the source context is the winning row's
			// identity, never the context a batched resolve asked for.
			e.SourceContext = &handlers.EffectiveSourceContextView{ProfileID: profileID}
		}
		if key == "playback.preferred_quality" && string(e.Value) == `"2160p"` {
			e.StoredValue, e.Value, e.Constrained, e.ConstraintKind = e.Value, json.RawMessage(`"1080p"`), true, "ceiling"
			e.PermittedValues = []json.RawMessage{json.RawMessage(`"auto"`), json.RawMessage(`"1080p"`)}
		}
		out = append(out, e)
	}
	return out, nil
}

func (f *fakeSettingValuesSeam) ResolveEffectiveSettings(_ context.Context, _ int, q handlers.EffectiveSettingsQuery) ([]handlers.EffectiveSettingValueView, error) {
	if f.err != nil {
		return nil, f.err
	}
	// The seam bounds the combined ids at 200 and names its single-id field.
	if len(q.LibraryIDs)+len(q.SeriesIDs) > fakeMaxEffectiveContentIDs {
		return nil, settingAPIError(400, "bad_request", "library_id", "Too many library_ids/series_ids in one request; resolve in smaller batches")
	}
	views, apiErr := f.effective(q, q.Keys, "keys")
	if apiErr != nil {
		return nil, apiErr
	}
	return views, nil
}

// fakeMaxEffectiveContentIDs mirrors the seam's maxEffectiveContentIDs: the
// content ids one effective request may carry, shared by both resolve routes.
const fakeMaxEffectiveContentIDs = 200

func (f *fakeSettingValuesSeam) ResolveEffectiveSettingContexts(_ context.Context, _ int, q handlers.EffectiveSettingsQuery, contexts []handlers.EffectiveContextRequest) ([]handlers.EffectiveSettingContextView, error) {
	if f.err != nil {
		return nil, f.err
	}
	if len(q.Keys) == 0 {
		return nil, settingAPIError(400, "bad_request", "keys", "keys must contain at least one setting")
	}
	if len(contexts) == 0 {
		return nil, settingAPIError(400, "bad_request", "contexts", "contexts must contain at least one content context")
	}
	out := make([]handlers.EffectiveSettingContextView, 0, len(contexts))
	seen := map[string]bool{}
	contentIDs := 0
	for _, c := range contexts {
		if seen[c.ContextID] {
			return nil, settingAPIError(400, "bad_request", "contexts", "context_id values must be unique")
		}
		seen[c.ContextID] = true
		if len(c.LibraryID) == 0 && c.SeriesID == "" {
			return nil, settingAPIError(400, "bad_request", "contexts", "Every context requires library_id or series_id")
		}
		if len(c.LibraryID) > 0 {
			contentIDs++
		}
		if c.SeriesID != "" {
			contentIDs++
		}
		if contentIDs > fakeMaxEffectiveContentIDs {
			return nil, settingAPIError(400, "bad_request", "contexts", "Too many content ids in one request; resolve in smaller batches")
		}
		views, apiErr := f.effective(q, q.Keys, "keys")
		if apiErr != nil {
			return nil, apiErr
		}
		out = append(out, handlers.EffectiveSettingContextView{ContextID: c.ContextID, Settings: views})
	}
	return out, nil
}

// fakeProfileSections stores one override set and resolves a fixed page.
type fakeProfileSections struct {
	rows       []userstore.SectionOverride
	lastQuery  handlers.SectionOverridesQuery
	lastWrites []handlers.SectionOverrideWrite
	lastFilter mediacatalog.AccessFilter
	reset      bool
	updatesOff bool
	err        error
}

func (f *fakeProfileSections) GetSectionUpdates(_ context.Context, userID int, profileID string, filter mediacatalog.AccessFilter) (handlers.SectionUpdates, error) {
	f.lastQuery = handlers.SectionOverridesQuery{UserID: userID, ProfileID: profileID}
	f.lastFilter = filter
	if f.err != nil {
		return handlers.SectionUpdates{}, f.err
	}
	if !f.updatesOff {
		return handlers.SectionUpdates{Enabled: true}, nil
	}
	return handlers.SectionUpdates{
		FrozenAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Pending: []handlers.PendingSectionPage{
			{Scope: "home", RowChanges: sections.RowChanges{
				New:     []sections.ResolvedSection{{ID: "s-gems", SectionType: "hidden_gems", Title: "Hidden Gems", TitleKey: "home.section.hiddenGems"}},
				Removed: []sections.ResolvedSection{{ID: "s-old", SectionType: "random", Title: "My picks", Locked: true}},
			}},
			{Scope: "library", LibraryID: new(3), Name: "Movies", RowChanges: sections.RowChanges{
				Changed: []sections.ChangedRow{
					{ResolvedSection: sections.ResolvedSection{ID: "s-new", SectionType: "recently_added", Title: "Just in", Hidden: true},
						Changes: []sections.RowChange{sections.RowChangeOptions, sections.RowChangePosition}},
					{ResolvedSection: sections.ResolvedSection{ID: "s-top", SectionType: "custom_filter", Title: "Best of all", ItemLimit: 40},
						Changes: []sections.RowChange{sections.RowChangeTitle, sections.RowChangeItemLimit, sections.RowChangeHero},
						Before:  sections.ResolvedSection{Title: "Recently Added Movies", TitleKey: "home.section.recentlyAddedIn", TitleArgs: map[string]string{"library": "Movies"}, Featured: true}},
				},
			}},
		},
	}, nil
}

func (f *fakeProfileSections) SetSectionUpdates(_ context.Context, userID int, profileID string, enabled bool) error {
	f.lastQuery = handlers.SectionOverridesQuery{UserID: userID, ProfileID: profileID}
	if f.err == nil {
		f.updatesOff = !enabled
	}
	return f.err
}

func (f *fakeProfileSections) ListProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) ([]userstore.SectionOverride, error) {
	f.lastQuery = q
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func (f *fakeProfileSections) SaveProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery, _ []string, writes []handlers.SectionOverrideWrite) error {
	f.lastQuery, f.lastWrites = q, writes
	return f.err
}

func (f *fakeProfileSections) ResetProfileOverrides(_ context.Context, q handlers.SectionOverridesQuery) error {
	f.lastQuery, f.reset = q, true
	return f.err
}

func (f *fakeProfileSections) ResolveProfileSectionSettings(_ context.Context, userID int, profileID, scope string, libraryID *int, filter mediacatalog.AccessFilter) ([]sections.ResolvedSection, error) {
	f.lastQuery = handlers.SectionOverridesQuery{UserID: userID, ProfileID: profileID, Scope: scope}
	if libraryID != nil {
		f.lastQuery.LibraryID = strconv.Itoa(*libraryID)
	}
	f.lastFilter = filter
	if f.err != nil {
		return nil, f.err
	}
	return []sections.ResolvedSection{
		{ID: "s-continue", SectionType: "continue_watching", Title: "Keep watching", DefaultTitle: "Continue Watching", ItemLimit: 20, Position: 0, Customized: true, Hidden: true, Locked: true,
			ServerVersion: &sections.ResolvedSection{ID: "s-continue", SectionType: "continue_watching", Title: "Keep going", ItemLimit: 30, Featured: true, Config: json.RawMessage(`{"library_choice":{"mode":"except","library_ids":[3]}}`)}},
		{ID: "u-gems", SectionType: "hidden_gems", Title: "Hidden gems", ItemLimit: 12, Position: 1, IsCustom: true, Config: json.RawMessage(`{"library_ids":[3]}`)},
	}, nil
}

func (f *fakeProfileSections) GetProfileSectionBaseline(_ context.Context, userID int, _, scope string, libraryID *int) (handlers.ProfileSectionBaseline, error) {
	f.lastQuery = handlers.SectionOverridesQuery{UserID: userID, Scope: scope}
	if libraryID != nil {
		f.lastQuery.LibraryID = strconv.Itoa(*libraryID)
	}
	if f.err != nil {
		return handlers.ProfileSectionBaseline{}, f.err
	}
	return handlers.ProfileSectionBaseline{
		SectionIDs: []string{"s-continue", "s-disabled"},
		VisibleSections: []sections.ResolvedSection{
			{ID: "s-continue", SectionType: "continue_watching", Title: "Continue Watching", TitleKey: "home.section.continueWatching"},
		},
	}, nil
}

func fixtureSectionOverrides() []userstore.SectionOverride {
	pos, featured, limit := 2, false, 10
	return []userstore.SectionOverride{
		{ID: "o-1", ProfileID: "p-owner", Scope: "home", SectionID: "s-continue", Position: &pos, Hidden: true, Featured: &featured, ItemLimit: &limit, Title: "Keep watching", CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z"},
		{ID: "o-2", ProfileID: "p-owner", Scope: "home", IsUserAdded: true, UserSectionType: "hidden_gems", UserConfig: `{"library_ids":[3]}`, UserTitle: "Hidden gems"},
	}
}

// fakeDevices stands in for the device-pairing seam on *handlers.AuthHandler:
// a fixed set of requests keyed by their codes, answering the way the real
// seam does (*handlers.APIError with the v1 status and code).
type fakeDevices struct {
	configured bool
	// requests maps a device, browser, or user code to its request.
	requests map[string]*fakeDeviceRequest
	err      error
	// manageErr answers SessionMayManageKeys.
	manageErr error
}

type fakeDeviceRequest struct {
	Status    string
	Temporary bool
	Purpose   string
	ExpiresAt time.Time
	// approvedBy is set once approved; a poll then collects tokens.
	approvedBy int
	profileID  string
	// opened marks a pending request an approver has looked up.
	opened bool
	// binding is the session binding it was started with; a poll must then
	// carry fakeBindingSecret.
	binding string
	// locked marks a pre-approved request whose device code has spent its
	// wrong-secret budget.
	locked bool
}

// fakeBindingSecret is the binding secret of fakeBinding: 32 zero bytes, and
// base64url of their SHA-256, both unpadded.
const (
	fakeBindingSecret = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fakeBinding       = "Zmh6rfhivXdsj8GLjp-OIAiXFIVu4jOzkCpZHQ1fKSU"
)

func (f fakeDevices) DeviceLoginConfigured() bool { return f.configured }

func (f fakeDevices) StartDeviceLogin(_ context.Context, in auth.DeviceLoginStartInput) (*auth.DeviceLoginStartResult, error) {
	if f.err != nil {
		return nil, f.err
	}
	purpose := in.ClientPurpose
	if purpose == "" {
		purpose = auth.DeviceLoginPurposeLogin
	}
	if (purpose == auth.DeviceLoginPurposeRemote) != in.Temporary {
		return nil, &handlers.APIError{Status: 400, Code: "bad_request", Message: "Invalid device login purpose", Field: "client_purpose"}
	}
	return &auth.DeviceLoginStartResult{
		DeviceCode: "dev-1", UserCode: "4821-7730", MatchCode: "warm pony",
		VerificationURI: in.BaseURL + "/activate", VerificationURIComplete: in.BaseURL + "/activate?code=48217730",
		ExpiresAt: fixedTime().Add(15 * time.Minute), ExpiresIn: 900, Interval: 5,
		DeviceName: in.DeviceName, DevicePlatform: in.DevicePlatform, ClientPurpose: purpose, Temporary: in.Temporary,
	}, nil
}

func (f fakeDevices) find(in auth.DeviceLoginLookupInput) (*fakeDeviceRequest, error) {
	if f.err != nil {
		return nil, f.err
	}
	if r := f.requests[in.BrowserCode]; r != nil && in.BrowserCode != "" {
		return r, nil
	}
	if r := f.requests[in.UserCode]; r != nil && in.UserCode != "" {
		// As the service: a Quick Connect code is found only for an account.
		if r.Purpose == auth.DeviceLoginPurposeQuickConnect && in.AccountID == 0 {
			return nil, &handlers.APIError{Status: 404, Code: "not_found", Message: "Device login request not found"}
		}
		return r, nil
	}
	return nil, &handlers.APIError{Status: 404, Code: "not_found", Message: "Device login request not found"}
}

func (f fakeDevices) LookupDeviceLogin(_ context.Context, in auth.DeviceLoginLookupInput) (*auth.DeviceLoginInfo, error) {
	r, err := f.find(in)
	if err != nil {
		return nil, err
	}
	info := &auth.DeviceLoginInfo{Status: r.Status, UserCode: "4821-7730", MatchCode: "warm pony", DeviceName: "Living room TV",
		DevicePlatform: "tvos", IPAddressHint: "192.168.1.x", ExpiresAt: r.ExpiresAt, RequestedAt: fixedTime(), ClientPurpose: r.Purpose, Temporary: r.Temporary,
		Binding: r.binding}
	if r.Status == "expired" {
		info.UserCode, info.MatchCode = "", ""
	}
	return info, nil
}

func (f fakeDevices) PollDeviceLogin(_ context.Context, deviceCode, bindingSecret string) (*handlers.DeviceLoginPollView, error) {
	if f.err != nil {
		return nil, f.err
	}
	r := f.requests[deviceCode]
	if r == nil {
		return nil, &handlers.APIError{Status: 404, Code: "not_found", Message: "Device login request not found"}
	}
	if r.binding != "" && bindingSecret != fakeBindingSecret {
		// As the service does: the budget answers a wrong secret only, and
		// never refuses the right one.
		if r.locked {
			return nil, &handlers.APIError{Status: 429, Code: "rate_limited", Message: "Too many wrong binding secrets for this sign-in. Try again later.", RetryAfter: 900}
		}
		return nil, &handlers.APIError{Status: 403, Code: handlers.DeviceBindingMismatchCode, Message: "The binding secret does not match the binding this request was started with"}
	}
	view := &handlers.DeviceLoginPollView{Status: r.Status, PollAfter: 5, Opened: r.opened && r.Status == auth.DeviceLoginStatusPending}
	if r.Status == auth.DeviceLoginStatusPending {
		view.ExpiresAt = r.ExpiresAt
	}
	if r.Status == auth.DeviceLoginStatusApproved {
		view.Tokens = &handlers.TokenPairView{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600,
			User: handlers.UserView{ID: r.approvedBy, Username: "laura", Email: "laura@example.test", Role: "user", PolicyPermissions: []string{}, DownloadAllowed: true, CreatedAt: fixtureAccountCreatedAt}}
		if r.Temporary {
			view.Temporary = true
			view.ProfileID = r.profileID
			view.ProfileToken = "ptok"
			view.SessionExpiresAt = fixedTime().Add(2 * time.Hour)
		}
	}
	return view, nil
}

func (f fakeDevices) decide(in auth.DeviceLoginLookupInput, want string) (handlers.DeviceLoginDecision, error) {
	r, err := f.find(in)
	if err != nil {
		return handlers.DeviceLoginDecision{}, err
	}
	switch r.Status {
	case "expired":
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 410, Code: "expired", Message: "Device login request has expired"}
	case auth.DeviceLoginStatusConsumed:
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 409, Code: "consumed", Message: "Device login request has already been used"}
	case auth.DeviceLoginStatusDenied:
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 409, Code: "denied", Message: "Device login request has already been denied"}
	case auth.DeviceLoginStatusCanceled:
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 409, Code: "denied", Message: "Device login request was canceled on the device"}
	}
	return handlers.DeviceLoginDecision{Status: want}, nil
}

func (f fakeDevices) CancelDeviceLogin(_ context.Context, deviceCode string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	r := f.requests[deviceCode]
	if r == nil {
		return "", &handlers.APIError{Status: 404, Code: "not_found", Message: "Device login request not found"}
	}
	switch r.Status {
	case auth.DeviceLoginStatusPending, auth.DeviceLoginStatusApproved:
		return auth.DeviceLoginStatusCanceled, nil
	}
	return r.Status, nil
}

func (f fakeDevices) ApproveDeviceLogin(_ context.Context, in auth.DeviceLoginLookupInput, userID int) (handlers.DeviceLoginDecision, error) {
	if userID == 0 {
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 401, Code: "unauthorized", Message: "Authentication required"}
	}
	r, err := f.find(in)
	if err == nil && r.Purpose != auth.DeviceLoginPurposeLogin {
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 409, Code: "purpose_mismatch", Message: "Device login purpose does not match this approval route"}
	}
	return f.decide(in, auth.DeviceLoginStatusApproved)
}

func (f fakeDevices) ApproveDeviceHandoff(_ context.Context, in auth.DeviceLoginLookupInput, userID int, profileID string) (handlers.DeviceLoginDecision, error) {
	if userID == 0 || profileID == "" {
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 403, Code: "profile_required", Message: "An active verified profile is required"}
	}
	r, err := f.find(in)
	if err == nil && r.Purpose != auth.DeviceLoginPurposeRemote && r.Purpose != auth.DeviceLoginPurposeQuickConnect {
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 409, Code: "purpose_mismatch", Message: "Device login purpose does not match this approval route"}
	}
	return f.decide(in, auth.DeviceLoginStatusApproved)
}

func (f fakeDevices) DenyDeviceLogin(_ context.Context, in auth.DeviceLoginLookupInput, userID int) (handlers.DeviceLoginDecision, error) {
	if userID == 0 {
		return handlers.DeviceLoginDecision{}, &handlers.APIError{Status: 401, Code: "unauthorized", Message: "Authentication required"}
	}
	return f.decide(in, auth.DeviceLoginStatusDenied)
}

// fakePreapprovalID is the one waiting pre-approved sign-in the fake lists.
const fakePreapprovalID = "6f1c2a1e-8d3b-4f0e-9a7c-2b5d8e1f3a4c"

// fakePreapprovalLimitName is a device name the fake refuses as over the
// per-account cap.
const fakePreapprovalLimitName = "Twenty-first TV"

// fakePreapprovalChangedName is a device name the fake refuses as approved
// by a main profile that changed, once the route handed it that profile.
const fakePreapprovalChangedName = "Changed profile TV"

func (f fakeDevices) SessionMayManageKeys(context.Context, *auth.Claims) error { return f.manageErr }

// ActsAsVerifiedMainProfile runs the real main-profile rule over the fake
// households.
func (f fakeDevices) ActsAsVerifiedMainProfile(ctx context.Context, userID int, profileID string, verify func(*userstore.Profile) error) (bool, auth.ActingProfile, error) {
	rule := handlers.NewAuthHandler(nil, nil, nil)
	rule.SetHouseholdStores(fakeHouseholds{}, false)
	return rule.ActsAsVerifiedMainProfile(ctx, userID, profileID, verify)
}

func (f fakeDevices) PreapproveDeviceLogin(_ context.Context, in auth.DevicePreapprovalInput, _ int) (*auth.DevicePreapprovalResult, error) {
	if in.DeviceName == fakePreapprovalChangedName {
		if in.Acting.ID == "" {
			return nil, errors.New("the route handed over no profile")
		}
		return nil, auth.ErrActingProfileChanged
	}
	if in.DeviceName == fakePreapprovalLimitName {
		return nil, &handlers.APIError{Status: 409, Code: "preapproval_limit", Message: "This account already has the most waiting sign-ins approved in advance; revoke one first"}
	}
	return &auth.DevicePreapprovalResult{ID: fakePreapprovalID, DeviceCode: "dev-preapproved", ExpiresAt: fixedTime().Add(auth.DevicePreapprovalTTL)}, nil
}

func (f fakeDevices) ListDevicePreapprovals(context.Context, int) ([]auth.DevicePreapproval, error) {
	return []auth.DevicePreapproval{{ID: fakePreapprovalID, Binding: fakeBinding, DeviceName: "Living room TV", DevicePlatform: "tvos", CreatedAt: fixedTime(), ExpiresAt: fixedTime().Add(auth.DevicePreapprovalTTL)}}, nil
}

func (f fakeDevices) RevokeDevicePreapproval(_ context.Context, _ int, id string) error {
	if id != fakePreapprovalID {
		return &handlers.APIError{Status: 404, Code: "not_found", Message: "Device login request not found"}
	}
	return nil
}

func (f fakeDevices) AdminListDevicePreapprovals(ctx context.Context, userID int) ([]auth.DevicePreapproval, error) {
	if userID != 1 {
		return nil, &handlers.APIError{Status: 404, Code: "not_found", Message: "Account not found"}
	}
	return f.ListDevicePreapprovals(ctx, userID)
}

func (f fakeDevices) AdminRevokeDevicePreapproval(ctx context.Context, userID int, id string) error {
	return f.RevokeDevicePreapproval(ctx, userID, id)
}

// fixtureDevices is the device-pairing fake every device test starts from.
func fixtureDevices() fakeDevices {
	exp := fixedTime().Add(10 * time.Minute)
	pending := &fakeDeviceRequest{Status: auth.DeviceLoginStatusPending, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp}
	approved := &fakeDeviceRequest{Status: auth.DeviceLoginStatusApproved, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp, approvedBy: 1}
	handoff := &fakeDeviceRequest{Status: auth.DeviceLoginStatusApproved, Purpose: auth.DeviceLoginPurposeRemote, Temporary: true, ExpiresAt: exp, approvedBy: 1, profileID: "p-owner"}
	remotePending := &fakeDeviceRequest{Status: auth.DeviceLoginStatusPending, Purpose: auth.DeviceLoginPurposeRemote, Temporary: true, ExpiresAt: exp}
	opened := &fakeDeviceRequest{Status: auth.DeviceLoginStatusPending, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp, opened: true}
	canceled := &fakeDeviceRequest{Status: auth.DeviceLoginStatusCanceled, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp}
	bound := &fakeDeviceRequest{Status: auth.DeviceLoginStatusApproved, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp, approvedBy: 1, binding: fakeBinding}
	return fakeDevices{configured: true, requests: map[string]*fakeDeviceRequest{
		"dev-pending": pending, "br-pending": pending, "4821-7730": pending, "48217730": pending,
		"dev-opened":   opened,
		"dev-canceled": canceled, "br-canceled": canceled,
		"dev-approved": approved,
		"dev-bound":    bound,
		"dev-locked":   {Status: auth.DeviceLoginStatusApproved, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp, approvedBy: 1, binding: fakeBinding, locked: true},
		"1357-2468":    bound,
		"dev-handoff":  handoff,
		"br-remote":    remotePending,
		"482177":       {Status: auth.DeviceLoginStatusPending, Purpose: auth.DeviceLoginPurposeQuickConnect, ExpiresAt: exp},
		"br-expired":   {Status: "expired", Purpose: auth.DeviceLoginPurposeLogin},
		"br-consumed":  {Status: auth.DeviceLoginStatusConsumed, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp},
		"br-denied":    {Status: auth.DeviceLoginStatusDenied, Purpose: auth.DeviceLoginPurposeLogin, ExpiresAt: exp},
	}}
}

// fakeSessionService stands in for the login-session seam on
// *handlers.AuthHandler.
type fakeSessionService struct {
	// sessions overrides the default live-session set; pageCalls records
	// every ListSessionsPage query.
	sessions  []*models.AuthSession
	current   *models.AuthSession
	pageCalls []sessionPageQuery
	// loggedOut, ended and revoked record the session ids the calls received.
	loggedOut []string
	ended     []string
	revoked   []string
	setupDone bool
	signupOn  bool
	err       error
	// localLoginOff leaves the local provider out of discovery, as the
	// server does while auth.local_password_login is off.
	localLoginOff bool
	// lastLogin is the input the most recent Login received, and
	// lastLoginDevice the device its context carried for the session.
	lastLogin       handlers.LoginInput
	lastLoginDevice auth.ClientDevice
	// networkPeer makes discovery list the network provider (installation
	// 5) to a request that came through a provider's overlay.
	// NetworkSignIn signs laura in at installation 5 and answers installation
	// 7 as a request from off the overlay; lastNetwork is its last input.
	networkPeer  bool
	lastNetwork  handlers.NetworkSignInInput
	demoLoginErr error
}

func (f *fakeSessionService) CurrentLoginSession(context.Context, int, string) (*models.AuthSession, error) {
	return f.current, nil
}

func (f *fakeSessionService) Login(ctx context.Context, in handlers.LoginInput) (handlers.TokenPairView, error) {
	f.lastLogin = in
	f.lastLoginDevice = auth.ClientDeviceFromContext(ctx)
	if f.err != nil {
		return handlers.TokenPairView{}, f.err
	}
	if in.Username == "" || in.Password == "" {
		return handlers.TokenPairView{}, &handlers.APIError{Status: 400, Code: "bad_request", Message: "Username and password are required"}
	}
	switch {
	case in.Username == "laura" && in.Password == "pw":
		return handlers.TokenPairView{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600,
			User: handlers.UserView{ID: 1, Username: "laura", Email: "laura@example.test", Role: "user", PolicyPermissions: []string{"marker_edit"}, DownloadAllowed: true, CreatedAt: fixtureAccountCreatedAt}}, nil
	case in.Username == "off":
		return handlers.TokenPairView{}, &handlers.APIError{Status: 403, Code: "user_disabled", Message: "User account is disabled"}
	case in.Username == "newcomer":
		// The directory admitted the person; the server has no account and
		// does not create one. v1 answers not_permitted with this cause.
		return handlers.TokenPairView{}, (&handlers.APIError{Status: 403, Code: "not_permitted", Message: "This account is not permitted to sign in to this server"}).WithCause(auth.ErrAccountRequired)
	}
	return handlers.TokenPairView{}, &handlers.APIError{Status: 401, Code: "invalid_credentials", Message: "Invalid username or password"}
}

func (f *fakeSessionService) Logout(_ context.Context, claims *auth.Claims) error {
	if f.err != nil {
		return f.err
	}
	f.loggedOut = append(f.loggedOut, claims.SessionID)
	return nil
}

func (f *fakeSessionService) EndImpersonation(_ context.Context, claims *auth.Claims) error {
	if f.err != nil {
		return f.err
	}
	if claims.ImpersonatorUserID == nil {
		return &handlers.APIError{Status: 400, Code: "not_impersonating", Message: "No active impersonation session"}
	}
	f.ended = append(f.ended, claims.SessionID)
	return nil
}

func (f *fakeSessionService) DiscoverProviders(ctx context.Context) (auth.ProviderDiscovery, error) {
	sso := auth.LoginProviderInfo{ID: "plugin-3", DisplayName: "Example SSO", Mode: auth.ProviderModeOAuth, IconURL: "https://plugins.example.test/icon.svg", InstallationID: 3}
	var discovery auth.ProviderDiscovery
	if f.localLoginOff {
		sso.Default = true
		discovery = auth.ProviderDiscovery{Providers: []auth.LoginProviderInfo{sso}}
	} else {
		discovery = auth.ProviderDiscovery{Providers: []auth.LoginProviderInfo{
			{ID: "local", DisplayName: "Silo account", Mode: auth.ProviderModeCredentials, Default: true}, sso,
		}, PasswordLogin: true}
	}
	if f.networkPeer && !netaccess.PathFromContext(ctx).IsDefault() {
		discovery.Providers = append(discovery.Providers, auth.LoginProviderInfo{
			ID: "plugin:5:tailscale", DisplayName: "Tailscale", Mode: auth.ProviderModeNetwork, InstallationID: 5,
			NetworkIdentity: &auth.NetworkIdentityPreview{DisplayName: "Laura Example", Username: "laura@example.test"},
		})
	}
	return discovery, nil
}

func (f *fakeSessionService) NetworkSignIn(_ context.Context, in handlers.NetworkSignInInput) (handlers.TokenPairView, error) {
	f.lastNetwork = in
	switch in.InstallationID {
	case 5:
	case 7:
		return handlers.TokenPairView{}, &handlers.APIError{Status: 403, Code: "network_identity_required", Message: "Open this server through the provider's network address to sign in this way"}
	default:
		return handlers.TokenPairView{}, &handlers.APIError{Status: 404, Code: "not_found", Message: "No enabled network sign-in provider has this installation"}
	}
	return handlers.TokenPairView{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600,
		User: handlers.UserView{ID: 1, Username: "laura", Email: "laura@example.test", Role: "user", PolicyPermissions: []string{"marker_edit"}, DownloadAllowed: true, CreatedAt: fixtureAccountCreatedAt}}, nil
}

func (f *fakeSessionService) DemoLogin(_ context.Context, _ handlers.DemoLoginInput) (handlers.TokenPairView, error) {
	if f.demoLoginErr != nil {
		return handlers.TokenPairView{}, f.demoLoginErr
	}
	return handlers.TokenPairView{AccessToken: "demo-acc", RefreshToken: "demo-ref", ExpiresIn: 3600,
		User: handlers.UserView{ID: 9, Username: "demo", Email: "demo@example.test", Role: "user"}}, nil
}

func (f *fakeSessionService) Refresh(_ context.Context, token string) (handlers.RefreshedTokensView, error) {
	switch token {
	case "ref":
		return handlers.RefreshedTokensView{AccessToken: "acc2", RefreshToken: "ref2", ExpiresIn: 3600, AccountCreatedAt: fixtureAccountCreatedAt}, nil
	case "revoked":
		return handlers.RefreshedTokensView{}, &handlers.APIError{Status: 401, Code: "session_revoked", Message: "Session has been revoked"}
	case "provider-down":
		// A due provider re-check could not reach the provider under the
		// fail_closed outage policy (the v1 handler answers 401 with this
		// cause).
		return handlers.RefreshedTokensView{}, fmt.Errorf("refresh: %w", auth.ErrProviderUnavailable)
	case "store-down":
		// The session store could not be read (the v1 handler answers 503
		// service_unavailable with this cause).
		return handlers.RefreshedTokensView{}, fmt.Errorf("refresh: %w", auth.ErrSessionCheckUnavailable)
	}
	return handlers.RefreshedTokensView{}, &handlers.APIError{Status: 401, Code: "invalid_token", Message: "Invalid or expired refresh token"}
}

// sessionPageQuery records one ListSessionsPage call.
type sessionPageQuery struct {
	After *auth.SessionKey
	Limit int
}

// liveSessions is the fake's live-session set: three rows, newest first by
// (created_at DESC, id DESC), with s3 and s2 sharing a created_at so the id
// tiebreaker is exercised. The store's own filters (expired, revoked) are
// modeled by simply not holding such rows.
func (f *fakeSessionService) liveSessions(userID int) []*models.AuthSession {
	if f.sessions != nil {
		return f.sessions
	}
	expires := fixedTime().Add(30 * 24 * time.Hour)
	return []*models.AuthSession{
		{ID: "s3", UserID: userID, VerifiedLoginBinding: fakeBinding, DeviceName: "Living Room Apple TV", DeviceID: "8d2f6a4e-3c1b-4e5f-9a7d-0b1c2d3e4f50", DevicePlatform: "tvOS", IPAddress: "127.0.0.1", CreatedAt: fixedTime().Add(time.Hour), ExpiresAt: expires},
		{ID: "s2", UserID: userID, DeviceName: "Silo/1.0 (iOS)", IPAddress: "127.0.0.2", CreatedAt: fixedTime().Add(time.Hour), ExpiresAt: expires},
		{ID: "s1", UserID: userID, DeviceName: "", IPAddress: "", CreatedAt: fixedTime(), ExpiresAt: expires},
	}
}

// ListSessionsPage applies the keyset the way SessionRepository.ListByUserPage
// does: rows strictly after (created_at, id) in descending order, limit rows,
// and has_more when one more follows.
func (f *fakeSessionService) ListSessionsPage(_ context.Context, userID int, after *auth.SessionKey, limit int) ([]*models.AuthSession, bool, error) {
	f.pageCalls = append(f.pageCalls, sessionPageQuery{After: after, Limit: limit})
	if f.err != nil {
		return nil, false, f.err
	}
	var page []*models.AuthSession
	for _, s := range f.liveSessions(userID) {
		if after != nil && !s.CreatedAt.Before(after.CreatedAt) && (!s.CreatedAt.Equal(after.CreatedAt) || s.ID >= after.ID) {
			continue
		}
		page = append(page, s)
	}
	if len(page) > limit {
		return page[:limit], true, nil
	}
	return page, false, nil
}

// ListSessionsPageByID and SessionLimitedToItself: the fake's caller is never
// limited to itself; the Postgres tests cover that listing.
func (f *fakeSessionService) ListSessionsPageByID(context.Context, int, string, int) ([]*models.AuthSession, bool, error) {
	return nil, false, f.err
}

func (f *fakeSessionService) SessionLimitedToItself(context.Context, string) (bool, error) {
	return false, f.err
}

func (f *fakeSessionService) RevokeSession(ctx context.Context, sessionID string, userID int) error {
	return f.RevokeSessionChecked(ctx, sessionID, userID, nil)
}

// fakeSessionOwners are the sessions RevokeSessionChecked knows: s1 and s9
// are account 1's (memberToken is s1), s2 is account 2's.
var fakeSessionOwners = map[string]int{"s1": 1, "s9": 1, "s2": 2}

// RevokeSessionChecked answers like the real seam: an unknown session or
// another account's is not found, before check runs.
func (f *fakeSessionService) RevokeSessionChecked(_ context.Context, sessionID string, userID int, check func(*models.AuthSession) error) error {
	if f.err != nil {
		return f.err
	}
	if owner, ok := fakeSessionOwners[sessionID]; !ok || owner != userID {
		return &handlers.APIError{Status: 404, Code: "not_found", Message: "Session not found"}
	}
	if check != nil {
		if err := check(&models.AuthSession{ID: sessionID, UserID: userID}); err != nil {
			return &handlers.APIError{Status: 500, Code: "internal_error", Message: "An unexpected error occurred"}
		}
	}
	f.revoked = append(f.revoked, sessionID)
	return nil
}

func (f *fakeSessionService) SetupInitialUser(_ context.Context, in handlers.RegistrationInput) (handlers.TokenPairView, error) {
	if f.err != nil {
		return handlers.TokenPairView{}, f.err
	}
	if f.setupDone {
		return handlers.TokenPairView{}, &handlers.APIError{Status: 401, Code: "setup_complete", Message: "Initial setup has already been completed"}
	}
	return handlers.TokenPairView{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600,
		User: handlers.UserView{ID: 1, Username: in.Username, Email: in.Email, Role: "admin", PolicyPermissions: []string{}, DownloadAllowed: true}}, nil
}

func (f *fakeSessionService) SignupEnabled(context.Context) (bool, error) { return f.signupOn, f.err }

func (f *fakeSessionService) PasswordPolicy(context.Context) (auth.PasswordPolicy, error) {
	return auth.DefaultPasswordPolicy(), f.err
}

func (f *fakeSessionService) Signup(_ context.Context, in handlers.RegistrationInput) (handlers.TokenPairView, error) {
	if f.err != nil {
		return handlers.TokenPairView{}, f.err
	}
	if !f.signupOn {
		return handlers.TokenPairView{}, &handlers.APIError{Status: 403, Code: "signup_disabled", Message: "Public signups are not currently enabled"}
	}
	switch in.InviteCode {
	case "WELCOME-2026":
	case "USED":
		return handlers.TokenPairView{}, &handlers.APIError{Status: 400, Code: "code_exhausted", Message: "This invite code has reached its maximum uses", Field: "invite_code"}
	default:
		return handlers.TokenPairView{}, &handlers.APIError{Status: 400, Code: "invalid_code", Message: "Invalid invite code", Field: "invite_code"}
	}
	if in.Username == "laura" {
		return handlers.TokenPairView{}, &handlers.APIError{Status: 400, Code: "duplicate", Message: "Username or email already taken"}
	}
	return handlers.TokenPairView{AccessToken: "acc", RefreshToken: "ref", ExpiresIn: 3600,
		User: handlers.UserView{ID: 3, Username: in.Username, Email: in.Email, Role: "user", PolicyPermissions: []string{}, DownloadAllowed: true}}, nil
}

func (f *fakeSessionService) PluginLaunchToken(_ context.Context, claims *auth.Claims, profileID string) (string, error) {
	if claims == nil || claims.SessionID == "" {
		return "", &handlers.APIError{Status: 401, Code: "unauthorized", Message: "Invalid or missing authentication token"}
	}
	return "plugin-" + claims.SessionID + "-" + strings.TrimSpace(profileID), nil
}

// fakeOAuth stands in for *auth.OAuthHandler: redeemable codes (a native
// one bound to fixtureNativeVerifier), a fixed provider handshake on
// installation 3, and link tickets for the password "right password".
type fakeOAuth struct {
	codes map[string]auth.OAuthCompletion
}

// fixtureNativeVerifier is the verifier the fixture's native code "n4tive"
// is bound to (RFC 7636 appendix B).
const fixtureNativeVerifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"

// fixtureCompletionCookie is the completion cookie of the browser the
// fixture web code was issued to.
const fixtureCompletionCookie = "browser-binding"

// completionCookie is the Cookie header of that browser.
var completionCookie = map[string]string{"Cookie": auth.OAuthCompletionCookieName + "=" + fixtureCompletionCookie}

func (fakeOAuth) CallbackURL(prefix string, installID int, mode string) string {
	return plugins.OAuthCallbackURL("https://silo.example.test", prefix, installID, mode)
}

func (fakeOAuth) PublicURL(path string, query url.Values) string {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return "https://silo.example.test" + path
}

func (fakeOAuth) NativeSignInAvailable() bool { return true }

func (fakeOAuth) ServeStart(w http.ResponseWriter, r *http.Request, req auth.OAuthStartRequest, bounceURL string, bounceStatus int) {
	if req.InstallID != 3 {
		http.Error(w, "auth plugin unavailable", http.StatusBadGateway)
		return
	}
	if req.LinkTicket != "" && !req.Native {
		http.Error(w, "link_ticket is accepted by the native start only", http.StatusBadRequest)
		return
	}
	if req.Native && (!auth.ValidCodeChallenge(req.CodeChallenge) || !auth.ValidAppState(req.AppState)) {
		http.Error(w, "code_challenge must be an S256 challenge", http.StatusBadRequest)
		return
	}
	if bounceURL != "" && r.URL.Query().Get(auth.OAuthBounceParameter) == "" && r.Host != "silo.example.test" {
		http.Redirect(w, r, bounceURL, bounceStatus)
		return
	}
	redirectURI := "https://silo.example.test" + req.Prefix + "/auth/oauth/3/callback"
	http.SetCookie(w, &http.Cookie{Name: "silo_oauth_fixture", Value: "binder", Path: req.Prefix + "/auth/oauth/3/callback", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, "https://sso.example.test/authorize?redirect_uri="+url.QueryEscape(redirectURI)+"&next="+url.QueryEscape(req.Next), http.StatusFound)
}

func (fakeOAuth) ServeCallback(w http.ResponseWriter, r *http.Request, _ string, installID int) {
	q := r.URL.Query()
	if q.Get("state") == "" || (q.Get("code") == "" && q.Get("error") == "") {
		http.Error(w, "missing code or state", http.StatusBadRequest)
		return
	}
	location := "https://silo.example.test/login/oauth-complete?code=c0de"
	if installID != 3 || q.Get("state") != "st" || q.Get("code") != "pc" {
		location = "/login?error=oauth_failed&reason=state_invalid"
	}
	http.Redirect(w, r, location, http.StatusFound)
}

func (f fakeOAuth) Complete(_ context.Context, code, verifier, browser string) (auth.OAuthCompletion, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return auth.OAuthCompletion{}, auth.ErrOAuthCodeRequired
	}
	c, ok := f.codes[code]
	if !ok {
		return auth.OAuthCompletion{}, auth.ErrOAuthCompletionInvalid
	}
	if c.Kind != auth.OAuthFlowNative && browser != fixtureCompletionCookie {
		return auth.OAuthCompletion{}, auth.ErrOAuthCompletionBrowser
	}
	if (c.Kind == auth.OAuthFlowNative) != (verifier != "") || (verifier != "" && verifier != fixtureNativeVerifier) {
		return auth.OAuthCompletion{}, auth.ErrOAuthInvalidGrant
	}
	c.User = &models.User{ID: c.UserID}
	return c, nil
}

func (fakeOAuth) LinkingAvailable() bool { return true }

func (fakeOAuth) IssueLinkTicket(_ context.Context, userID, installationID int, password string) (auth.OAuthLinkTicket, error) {
	switch {
	case installationID != 3:
		return auth.OAuthLinkTicket{}, auth.ErrUnknownAuthInstallation
	case password == "no local password":
		return auth.OAuthLinkTicket{}, auth.ErrPasswordLoginDisabled
	case password != "right password":
		return auth.OAuthLinkTicket{}, auth.ErrLinkTicketPassword
	}
	return auth.OAuthLinkTicket{Ticket: fixtureLinkTicket, UserID: userID, InstallationID: installationID,
		ExpiresAt: time.Date(2026, 1, 2, 3, 9, 5, 678000000, time.UTC)}, nil
}

func (fakeOAuth) ProviderLogoutAvailable() bool { return true }

func (f fakeOAuth) PostLogoutRedirectURL() string { return f.PublicURL("/login", nil) }

func (fakeOAuth) ProviderLogoutURL(_ context.Context, userID int) (string, error) {
	if userID == 1 {
		return "https://sso.example.test/logout?post_logout_redirect_uri=https%3A%2F%2Fsilo.example.test%2Flogin", nil
	}
	return "", nil
}

// fixtureLinkTicket is the ticket IssueLinkTicket hands out; fixtureLinkCode
// the code a native linking flow parked for account 1.
const (
	fixtureLinkTicket = "9d2c5f0e8b7a41c3a6e5d4c3b2a19087f6e5d4c3b2a1908f7e6d5c4b3a291807"
	fixtureLinkCode   = "l1nk"
)

// OnPublicOrigin treats the fake public origin and httptest's default host
// as public.
func (fakeOAuth) OnPublicOrigin(r *http.Request) bool {
	return r.Host == "silo.example.test" || r.Host == "example.com"
}

func (fakeOAuth) StartLink(_ context.Context, userID int, prefix, ticket, next string) (auth.OAuthStartResult, error) {
	if ticket != fixtureLinkTicket || userID != 1 {
		return auth.OAuthStartResult{}, auth.ErrOAuthLinkTicketInvalid
	}
	callback := "https://silo.example.test" + prefix + "/auth/oauth/3/callback"
	return auth.OAuthStartResult{
		AuthorizeURL: "https://sso.example.test/authorize?prompt=login&redirect_uri=" + url.QueryEscape(callback) + "&next=" + url.QueryEscape(next),
		Cookie:       &http.Cookie{Name: "silo_oauth_fixture", Value: "binder", Path: prefix + "/auth/oauth/3/callback", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: 600},
	}, nil
}

func (fakeOAuth) CompleteLink(_ context.Context, userID int, code, verifier string) error {
	switch {
	case strings.TrimSpace(code) == "":
		return auth.ErrOAuthCodeRequired
	case code != fixtureLinkCode || userID != 1:
		return auth.ErrOAuthCompletionInvalid
	case verifier != fixtureNativeVerifier:
		return auth.ErrOAuthInvalidGrant
	}
	return nil
}
