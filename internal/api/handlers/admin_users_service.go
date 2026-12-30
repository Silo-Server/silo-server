package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type adminAccountRepository interface {
	GetAdminSnapshot(context.Context, int) (auth.AdminUserSnapshot, error)
	MutateAdminAccount(context.Context, int, int64, *models.UpdateUserInput, func(*models.User, pgx.Tx) (bool, error)) (auth.AdminUserSnapshot, error)
	MutateAdminAccountIn(context.Context, pglock.Session, int, int64, *models.UpdateUserInput, func(*models.User, pgx.Tx) (bool, error)) (auth.AdminUserSnapshot, error)
}
type AdminAccountView struct {
	User          AdminUserView
	Revision      int64
	GroupRevision int64
}

// AdminProfileView is one household profile on an account. LastSeenAt is the
// latest time any device registration reported the profile; nil when none has.
// The avatar fields match ProfileView's.
type AdminProfileView struct {
	ID, Name                        string
	SyncID                          string // "" for a profile in no profile set
	Avatar, AvatarURL, AvatarSource string
	HasPIN, IsPrimary, IsChild      bool
	LastSeenAt                      *time.Time
}

func (h *AdminHandler) AdminAccountCapabilities() (bool, bool) {
	_, ok := h.userRepo.(adminAccountRepository)
	return ok && h.pool != nil && h.accountProvisioner != nil, h.accountProvisioner != nil && h.accountProvisioner.SupportsTransactionalProfiles()
}
func (h *AdminHandler) GetAdminAccount(ctx context.Context, id int) (AdminAccountView, error) {
	repo, ok := h.userRepo.(adminAccountRepository)
	if !ok {
		return AdminAccountView{}, apiError(501, "capability_unsupported", "Guarded account management is unavailable")
	}
	snapshot, err := repo.GetAdminSnapshot(ctx, id)
	if err != nil {
		return AdminAccountView{}, err
	}
	group, groupRevision, err := h.adminAccountGroup(ctx, snapshot.User)
	if err != nil {
		return AdminAccountView{}, err
	}
	view := toAdminUserResponse(snapshot.User, group)
	views := []AdminUserView{view}
	if err := h.passwordSignInState(ctx, []*models.User{snapshot.User}, views); err != nil {
		return AdminAccountView{}, err
	}
	view = views[0]
	// Last activity is a hint on the account, as on v1 GET /admin/users/{id};
	// a failed lookup leaves it unknown rather than failing the read.
	lastActive, err := h.loadUserLastActiveAt(ctx, []int{snapshot.User.ID})
	if err != nil {
		slog.WarnContext(ctx, "failed to load admin user last activity", "component", "api", "user_id", snapshot.User.ID, "error", err)
	}
	applyLastActiveAt(&view, lastActive)
	return AdminAccountView{User: view, Revision: snapshot.Revision, GroupRevision: groupRevision}, nil
}
func (h *AdminHandler) adminAccountGroup(ctx context.Context, user *models.User) (*access.GroupPolicy, int64, error) {
	if user.Role == roleAdmin || user.AccessGroupID == nil {
		return nil, 0, nil
	}
	if h.AccessGroups == nil {
		return nil, 0, apiError(409, "capability_not_configured", "Access groups are not configured")
	}
	group, err := h.AccessGroups.Get(ctx, *user.AccessGroupID)
	if err != nil {
		return nil, 0, err
	}
	return new(group.Policy()), group.Revision, nil
}
func adminAccountTransactionGroup(ctx context.Context, tx pgx.Tx, user *models.User) (*access.GroupPolicy, int64, error) {
	if user.Role == roleAdmin || user.AccessGroupID == nil {
		return nil, 0, nil
	}
	group, err := access.ReadGroupInTransaction(ctx, tx, *user.AccessGroupID)
	if err != nil {
		return nil, 0, err
	}
	return new(group.Policy()), group.Revision, nil
}

// validateAdminPassword applies the server's password policy to a password
// an administrator sets.
func (h *AdminHandler) validateAdminPassword(ctx context.Context, password string) error {
	var settings auth.SettingsGetter
	if h.SettingsRepo != nil {
		settings = h.SettingsRepo
	}
	err := auth.CheckNewPassword(ctx, settings, password)
	if message, ok := auth.PasswordRuleMessage(err); ok {
		return fieldError("password", message).WithCause(err)
	}
	return err
}

func validateAdminIdentity(username, email, role string) error {
	if username == "" || email == "" {
		return apiError(422, "validation_failed", "Username and email are required")
	}
	if role != roleAdmin && role != models.RoleUser {
		return fieldError("role", "Role must be admin or user")
	}
	return nil
}
func (h *AdminHandler) validateAdminGroup(ctx context.Context, tx pgx.Tx, id *int64, role string) error {
	if id == nil {
		return nil
	}
	if *id <= 0 || role == roleAdmin {
		return fieldError("access_group_id", "Only ordinary accounts may belong to a valid access group")
	}
	if h.AccessGroups == nil {
		return apiError(409, "capability_not_configured", "Access groups are not configured")
	}
	_, err := access.ReadGroupInTransaction(ctx, tx, *id)
	if errors.Is(err, access.ErrGroupNotFound) {
		return fieldError("access_group_id", "Access group does not exist")
	}
	return err
}
func (h *AdminHandler) CreateAdminAccount(ctx context.Context, input auth.CreateAccountInput) (int, error) {
	if ready, _ := h.AdminAccountCapabilities(); !ready {
		return 0, apiError(501, "capability_unsupported", "Transactional account management is unavailable")
	}
	input.User.Username = auth.NormalizeUsername(input.User.Username)
	input.User.Email = auth.NormalizeEmail(input.User.Email)
	if err := validateAdminIdentity(input.User.Username, input.User.Email, input.User.Role); err != nil {
		return 0, err
	}
	if err := h.validateAdminPassword(ctx, input.User.Password); err != nil {
		return 0, err
	}
	if apimw.IsScopedAPIKey(ctx) && input.User.Role == roleAdmin {
		return 0, apiError(403, "insufficient_scope", "A scoped API key may not create an admin account")
	}
	var actor auth.OwnerActor
	if input.User.Role == roleAdmin {
		var err error
		if actor, err = requestOwnerActor(ctx, h.userRepo); err != nil {
			return 0, err
		}
		if err := auth.CheckGrantAdmin(actor, input.User.Role); err != nil {
			return 0, ownerError(err)
		}
	}
	if input.User.MaxProfiles != nil && *input.User.MaxProfiles < 1 {
		return 0, fieldError("max_profiles", "Must be at least 1")
	}
	if err := validateLiveStreams(input.User.ReservedLiveStreams, input.User.ConditionalLiveStreams, input.User.LiveStreamPriority); err != nil {
		return 0, err
	}
	if err := validateStreamLimits(input.User.MaxStreams, input.User.MaxTranscodes); err != nil {
		return 0, fieldError("max_streams", err.Error())
	}
	if input.User.MaxRemoteStreamBitrateKbps != nil && *input.User.MaxRemoteStreamBitrateKbps < 0 {
		return 0, fieldError("max_remote_stream_bitrate_kbps", "Must be 0 (unlimited) or positive")
	}
	if input.User.MaxLocalStreamBitrateKbps != nil && *input.User.MaxLocalStreamBitrateKbps < 0 {
		return 0, fieldError("max_local_stream_bitrate_kbps", "Must be 0 (unlimited) or positive")
	}
	if input.User.MaxPlaybackQuality != nil {
		value, ok := access.ParsePlaybackQualityPreset(*input.User.MaxPlaybackQuality)
		if !ok {
			return 0, fieldError("max_playback_quality", "Invalid playback quality")
		}
		input.User.MaxPlaybackQuality = new(value)
	}
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err = tx.Exec(ctx, `LOCK TABLE access_groups IN SHARE MODE`); err != nil {
		return 0, err
	}
	if err = h.validateAdminGroup(ctx, tx, input.User.AccessGroupID, input.User.Role); err != nil {
		return 0, err
	}
	if input.User.Role == roleAdmin {
		if err = auth.RequireFreshSecondFactor(ctx, tx, actor.ID); err != nil {
			return 0, err
		}
	}
	user, err := h.accountProvisioner.CreateAccountInTransaction(ctx, tx, input)
	if err != nil {
		return 0, err
	}
	audit, err := auditmutation.RecordUserMutation(ctx, tx, nil, user, true)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	auditmutation.CommitMutation(ctx, audit)
	h.invalidateStats(ctx, cache.ChannelAdmin, cache.EventAdminStatsInvalidated, strconv.Itoa(user.ID))
	return user.ID, nil
}
func (h *AdminHandler) UpdateAdminAccount(ctx context.Context, id int, revision, groupRevision int64, input models.UpdateUserInput) (int64, error) {
	repo, ok := h.userRepo.(adminAccountRepository)
	if !ok {
		return 0, apiError(501, "capability_unsupported", "Guarded account management is unavailable")
	}
	if input.Password != nil {
		if err := h.validateAdminPassword(ctx, *input.Password); err != nil {
			return 0, err
		}
	}
	if input.Username != nil {
		value := auth.NormalizeUsername(*input.Username)
		if value == "" {
			return 0, fieldError("username", "Username is required")
		}
		input.Username = new(value)
	}
	if input.Email != nil {
		value := auth.NormalizeEmail(*input.Email)
		if value == "" {
			return 0, fieldError("email", "Email is required")
		}
		input.Email = new(value)
	}
	if input.Role != nil && *input.Role != roleAdmin && *input.Role != models.RoleUser {
		return 0, fieldError("role", "Role must be admin or user")
	}
	if input.MaxProfiles.Value != nil && *input.MaxProfiles.Value < 1 {
		return 0, fieldError("max_profiles", "Must be at least 1")
	}
	if err := validateLiveStreams(input.ReservedLiveStreams, input.ConditionalLiveStreams.Value, input.LiveStreamPriority); err != nil {
		return 0, err
	}
	if err := validateStreamLimits(input.MaxStreams.Value, input.MaxTranscodes.Value); err != nil {
		return 0, fieldError("max_streams", err.Error())
	}
	if input.MaxRemoteStreamBitrateKbps.Value != nil && *input.MaxRemoteStreamBitrateKbps.Value < 0 {
		return 0, fieldError("max_remote_stream_bitrate_kbps", "Must be 0 (unlimited) or positive")
	}
	if input.MaxLocalStreamBitrateKbps.Value != nil && *input.MaxLocalStreamBitrateKbps.Value < 0 {
		return 0, fieldError("max_local_stream_bitrate_kbps", "Must be 0 (unlimited) or positive")
	}
	if input.MaxPlaybackQuality.Value != nil {
		value, ok := access.ParsePlaybackQualityPreset(*input.MaxPlaybackQuality.Value)
		if !ok {
			return 0, fieldError("max_playback_quality", "Invalid playback quality")
		}
		input.MaxPlaybackQuality.Value = new(value)
	}
	actor, err := requestOwnerActor(ctx, h.userRepo)
	if err != nil {
		return 0, err
	}
	enableLocalLoginWithPassword(&input)
	revoked := false
	snapshot, err := repo.MutateAdminAccount(ctx, id, revision, &input, func(current *models.User, tx pgx.Tx) (bool, error) {
		if revision != -1 {
			_, actual, err := adminAccountTransactionGroup(ctx, tx, current)
			if err != nil {
				return false, err
			}
			if actual != groupRevision {
				return false, auth.ErrAdminUserRevision
			}
		}
		if err := auth.CheckOwnerUpdate(actor, current, input); err != nil {
			return false, ownerError(err)
		}
		role := current.Role
		if input.Role != nil {
			role = *input.Role
		}
		if err := checkScopedAPIKeyUpdate(ctx, current, input); err != nil {
			return false, err
		}
		if input.BreakGlass != nil && *input.BreakGlass && role != roleAdmin {
			return false, fieldError("break_glass", "Only admin accounts can be break-glass accounts")
		}
		if err := auth.EnsureBreakGlassAfterAdminChange(ctx, tx, current, &input); err != nil {
			return false, breakGlassError(err)
		}
		if err := auth.EnsureKeysNotOnlyWayInAfterAdminChange(ctx, tx, current, &input); err != nil {
			return false, breakGlassError(err)
		}
		if input.AccessGroupID.Set {
			if err := h.validateAdminGroup(ctx, tx, input.AccessGroupID.Value, role); err != nil {
				return false, err
			}
			pinOnGroupChange(current, &input)
		}
		revoked = updateRequiresSessionRevocation(current, input)
		return revoked, nil
	})
	if err != nil {
		return 0, err
	}
	if revoked {
		auth.RunSessionCleanup(ctx, id, h.OnUserSessionsRevoked)
	}
	if accountScopeChanged(input) {
		notifyAccountsScopeChanged(ctx, h.RecWorker, id)
	}
	if accountTVAccessChanged(input) && h.TVAccess != nil {
		h.TVAccess.AccountAccessChanged(ctx, id)
	}
	return snapshot.Revision, nil
}
func (h *AdminHandler) DeleteAdminAccount(ctx context.Context, id int, revision, groupRevision int64) error {
	repo, ok := h.userRepo.(adminAccountRepository)
	if !ok {
		return apiError(501, "capability_unsupported", "Guarded account management is unavailable")
	}
	actor, err := requestOwnerActor(ctx, h.userRepo)
	if err != nil {
		return err
	}
	var collections []string
	// validator runs inside the delete's transaction, on the context that
	// transaction runs under.
	validator := func(ctx context.Context) func(*models.User, pgx.Tx) (bool, error) {
		return func(current *models.User, tx pgx.Tx) (bool, error) {
			if revision != -1 {
				_, actual, err := adminAccountTransactionGroup(ctx, tx, current)
				if err != nil {
					return false, err
				}
				if actual != groupRevision {
					return false, auth.ErrAdminUserRevision
				}
			}
			if err := auth.CheckOwnerDelete(actor, current); err != nil {
				return false, ownerError(err)
			}
			if err := auth.EnsureBreakGlassAfterAdminChange(ctx, tx, current, nil); err != nil {
				return false, breakGlassError(err)
			}
			ids, err := h.deletedAccountCollections(ctx, tx, id)
			collections = ids
			return true, err
		}
	}
	if h.ProfileAvatars != nil && h.ProfileAvatars.AvatarUploadEnabled() {
		// The delete runs on the avatar lock's own connection, so no upload can
		// land after the account is gone, and the account's avatar files go
		// only when it commits.
		err = h.ProfileAvatars.WithAccountDelete(ctx, id, func(ctx context.Context, session pglock.Session) error {
			_, err := repo.MutateAdminAccountIn(ctx, session, id, revision, nil, validator(ctx))
			return err
		})
		if errors.Is(err, profileavatar.ErrBusy) {
			err = avatarBusyError(err)
		}
	} else {
		_, err = repo.MutateAdminAccount(ctx, id, revision, nil, validator(ctx))
	}
	if err != nil {
		return err
	}
	auth.RunSessionCleanup(ctx, id, h.OnUserSessionsRevoked)
	removeDeletedCollectionArtwork(ctx, h.ArtworkStore, userCollectionImagePrefix, collections...)
	h.sweepWatchlistTitles(ctx, id)
	h.invalidateStats(ctx, cache.ChannelAdmin, cache.EventAdminStatsInvalidated, strconv.Itoa(id))
	return nil
}

// enableLocalLoginWithPassword makes an administrator's password write turn
// the account's local password sign-in back on: the password is only useful
// with it, and it is how an administrator recovers an account whose external
// sign-in provider is gone (docs/architecture/external-sign-in.md).
func enableLocalLoginWithPassword(input *models.UpdateUserInput) {
	if input.Password != nil && input.LocalPasswordLoginEnabled == nil {
		input.LocalPasswordLoginEnabled = new(true)
	}
}

// breakGlassError renders the break-glass requirement, and a change that
// would leave accounts with keys as their only way in or with none
// (auth.AccountsAtRiskError, which names them), as the conflicts they are.
func breakGlassError(err error) error {
	if errors.Is(err, auth.ErrBreakGlassRequired) {
		return apiError(http.StatusConflict, "break_glass_required", "Local password sign-in is off, and this is the last break-glass admin that can still sign in with a password")
	}
	if risk, ok := errors.AsType[*auth.AccountsAtRiskError](err); ok {
		return apiError(http.StatusConflict, "last_sign_in_method", risk.Detail())
	}
	if errors.Is(err, auth.ErrKeysOnlyWayIn) {
		return apiError(http.StatusConflict, "last_sign_in_method", "Local password sign-in is off, and this change would leave the account with Silo app keys as its only way to sign in. Give it a password or link a sign-in provider account for it first.")
	}
	return err
}

func (h *AdminHandler) ImpersonateAdminAccount(ctx context.Context, id int, deviceName, ip string) (TokenPairView, error) {
	claims := apimw.GetClaims(ctx)
	if claims == nil || claims.TokenType == auth.TokenTypeAPIKey || claims.SessionID == "" {
		return TokenPairView{}, apiError(http.StatusForbidden, "impersonation_not_allowed", "Impersonation is not allowed")
	}
	if h.ImpersonationService == nil {
		return TokenPairView{}, apiError(409, "capability_not_configured", "Impersonation is not configured")
	}
	pair, actor, user, err := h.ImpersonationService.StartImpersonation(auth.WithClaims(ctx, claims), claims.UserID, id, deviceName, ip)
	if err != nil {
		return TokenPairView{}, err
	}
	return TokenPairView(buildLoginResponse(pair, user, effectiveAccountPolicy(ctx, user, h.groupPolicyProvider()), actor)), nil
}

// ownershipTransferrer moves the server Owner role and returns the new
// Owner's login sessions it ended. *auth.UserRepository implements it.
type ownershipTransferrer interface {
	TransferOwnership(ctx context.Context, fromID, toID int) ([]string, error)
}

// TransferAdminOwnership makes account id the server Owner in place of the
// caller, who must be the Owner acting from a signed-in session: an API key
// or an impersonation session may not hand the server over.
func (h *AdminHandler) TransferAdminOwnership(ctx context.Context, id int) error {
	claims := apimw.GetClaims(ctx)
	if !claims.IsOwnLoginSession() {
		return ownerError(auth.ErrNotOwner)
	}
	repo, ok := h.userRepo.(ownershipTransferrer)
	if !ok {
		return apiError(501, "capability_unsupported", "Ownership transfer is unavailable")
	}
	ended, err := repo.TransferOwnership(ctx, claims.UserID, id)
	if err != nil {
		return ownerError(err)
	}
	// The new Owner's app keys are revoked with the sessions they opened;
	// those sessions' direct-connection entries go after the commit.
	if h.DirectRevoker != nil {
		for _, sessionID := range ended {
			h.DirectRevoker.RevokeSession(ctx, id, sessionID)
		}
	}
	if len(ended) > 0 {
		auth.RunSessionCleanup(ctx, id, h.OnLoginSessionEnded)
	}
	return nil
}
func (h *AdminHandler) ListAdminAccountProfiles(ctx context.Context, id int) ([]AdminProfileView, error) {
	if _, err := h.userRepo.GetByID(ctx, id); err != nil {
		return nil, err
	}
	if h.storeProv == nil {
		return nil, apiError(409, "capability_not_configured", "Profile storage is not configured")
	}
	store, err := h.storeProv.ForUser(ctx, id)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, auth.ErrNotFound
	}
	rows, err := store.ListProfiles(ctx)
	if err != nil {
		return nil, err
	}
	// Last use is a hint on the profile list; a device registry failure
	// leaves it unknown rather than failing the list.
	devices, err := listRegisteredDevices(ctx, store)
	if err != nil {
		slog.WarnContext(ctx, "admin profile last-seen lookup failed", "component", "api", "user_id", id, "error", err)
		devices = nil
	}
	lastSeen := profileLastSeen(devices)
	result := make([]AdminProfileView, 0, len(rows))
	for _, row := range rows {
		view := AdminProfileView{ID: row.ID, SyncID: row.SyncID, Name: strings.TrimSpace(row.Name), Avatar: profileavatar.Reference(row.ID, row.Avatar), HasPIN: row.PINHash != "", IsPrimary: row.IsPrimary, IsChild: row.IsChild}
		view.AvatarSource, view.AvatarURL = h.resolveProfileAvatar(ctx, view.Avatar)
		if at, ok := lastSeen[row.ID]; ok {
			view.LastSeenAt = &at
		}
		result = append(result, view)
	}
	return result, nil
}

func (h *AdminHandler) resolveProfileAvatar(ctx context.Context, ref string) (source, url string) {
	if h.ProfileAvatars == nil {
		var none *profileavatar.Avatars
		return none.URL(ctx, ref)
	}
	return h.ProfileAvatars.ResolveAvatar(ctx, ref)
}

// profileLastSeen is the latest device registration time per profile. A
// registration whose timestamp does not parse as RFC 3339 is skipped rather
// than guessed at.
func profileLastSeen(devices []userstore.DeviceEntry) map[string]time.Time {
	out := make(map[string]time.Time)
	for _, device := range devices {
		profileID := strings.TrimSpace(device.ProfileID)
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(device.LastSeenAt))
		if profileID == "" || err != nil {
			continue
		}
		if current, ok := out[profileID]; !ok || at.After(current) {
			out[profileID] = at
		}
	}
	return out
}

// pinOnGroupChange pins an account an administrator moves to another access
// group, so a sign-in provider's group rules leave it there. Resending the
// same group, as a read-modify-write client does with every field, pins
// nothing, and an explicit access_group_pinned in the request wins.
func pinOnGroupChange(current *models.User, input *models.UpdateUserInput) {
	if !input.AccessGroupID.Set || input.AccessGroupPinned != nil {
		return
	}
	from, to := current.AccessGroupID, input.AccessGroupID.Value
	if (from == nil && to == nil) || (from != nil && to != nil && *from == *to) {
		return
	}
	input.AccessGroupPinned = new(true)
}

// validateLiveStreams checks an account's live stream counts and priority; nil
// is one that is not set.
func validateLiveStreams(reserved, conditional, priority *int) error {
	if reserved != nil && *reserved < 0 {
		return fieldError("reserved_live_streams", "Must be 0 (none) or positive")
	}
	if conditional != nil && *conditional < models.UnlimitedLiveStreams {
		return fieldError("conditional_live_streams", "Must be -1 (unlimited), 0 (none) or positive")
	}
	if priority != nil && (*priority < 0 || *priority > models.MaxLiveStreamPriority) {
		return fieldError("live_stream_priority", "Must be between 0 and 100")
	}
	return nil
}
