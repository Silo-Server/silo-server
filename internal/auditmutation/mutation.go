package auditmutation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
)

const auditFieldLibraryIDs = "library_ids"

// Change contains canonical JSON representations of safe policy values. Secret
// changes have only a field name: no password, hash, token or request body.
type Change struct {
	Field  string  `json:"field"`
	Before *string `json:"before,omitempty"`
	After  *string `json:"after,omitempty"`
}

// Changes compares explicitly allowlisted values in stable field order.
func Changes(before, after map[string]any) []Change {
	keys := map[string]bool{}
	for key := range before {
		keys[key] = true
	}
	for key := range after {
		keys[key] = true
	}
	names := make([]string, 0, len(keys))
	for key := range keys {
		names = append(names, key)
	}
	sort.Strings(names)
	result := make([]Change, 0, len(names))
	for _, key := range names {
		old, oldOK := before[key]
		next, nextOK := after[key]
		if oldOK == nextOK && reflect.DeepEqual(old, next) {
			continue
		}
		change := Change{Field: key}
		if oldOK {
			raw, _ := json.Marshal(old)
			change.Before = new(string(raw))
		}
		if nextOK {
			raw, _ := json.Marshal(next)
			change.After = new(string(raw))
		}
		result = append(result, change)
	}
	return result
}

// UserValues is the account audit allowlist. Never serialize models.User itself.
func UserValues(user *models.User) map[string]any {
	if user == nil {
		return nil
	}
	return map[string]any{
		"username": user.Username, "email": user.Email, "role": user.Role,
		"permissions": user.Permissions, "enabled": user.Enabled, "access_group_id": user.AccessGroupID,
		auditFieldLibraryIDs: user.LibraryIDs, "max_playback_quality": user.MaxPlaybackQuality,
		"max_streams": user.MaxStreams, "reserved_live_streams": user.ReservedLiveStreams,
		"conditional_live_streams": user.ConditionalLiveStreams, "live_stream_priority": user.LiveStreamPriority, "max_transcodes": user.MaxTranscodes,
		"max_remote_stream_bitrate_kbps": user.MaxRemoteStreamBitrateKbps,
		"max_local_stream_bitrate_kbps":  user.MaxLocalStreamBitrateKbps,
		"transcode_allowed":              user.TranscodeAllowed, "audio_transcode_allowed": user.AudioTranscodeAllowed,
		"download_allowed": user.DownloadAllowed, "download_transcode_allowed": user.DownloadTranscodeAllowed,
		"requests_allowed": user.RequestsAllowed, "max_profiles": user.MaxProfiles,
		"local_password_login_enabled": user.LocalPasswordLoginEnabled,
		"password_change_required":     user.PasswordChangeRequired, "break_glass": user.BreakGlass,
	}
}

// RecordMutation persists a successful domain action inside its owning
// transaction. The caller must call CommitMutation only after tx.Commit succeeds.
// V1 retains its frozen request-audit behavior.
func RecordMutation(ctx context.Context, tx pgx.Tx, action, targetType, targetID string, status int, changes []Change) (*Entry, error) {
	entries, err := RecordMutations(ctx, tx, action, targetType, []string{targetID}, status, changes)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return entries[0], nil
}

// RecordMutations records one shared policy change for multiple targets in one
// database round trip. The owning transaction still commits every action together.
func RecordMutations(ctx context.Context, tx pgx.Tx, action, targetType string, targetIDs []string, status int, changes []Change) ([]*Entry, error) {
	lc := GetLogContext(ctx)
	if lc == nil || lc.Request == nil || !recordsDomainActions(ctx, lc.Request.URL.Path) {
		return nil, nil
	}
	if len(changes) == 0 || len(targetIDs) == 0 {
		return nil, nil
	}
	r := lc.Request
	route := chi.RouteContext(ctx)
	path := RedactSecretPath(route, r.URL.Path)
	pattern := path
	if route != nil && route.RoutePattern() != "" {
		pattern = route.RoutePattern()
	}
	entry := &Entry{Timestamp: time.Now().UTC(), ClientIP: clientip.FromContext(ctx), UserID: lc.UserID,
		ImpersonatorUserID: lc.ImpersonatorUserID, SessionID: lc.SessionID, RequestID: middleware.GetReqID(ctx),
		NodeID: lc.NodeID, Method: r.Method, Path: path, PathPattern: pattern, StatusCode: status,
		UserAgent: BoundUserAgent(r.UserAgent()), DurationMs: int(time.Since(lc.Started).Milliseconds()),
		Action: action, TargetType: targetType, Changes: changes}
	raw, err := json.Marshal(changes)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `INSERT INTO activity_log(timestamp,client_ip,user_id,impersonator_user_id,session_id,request_id,node_id,method,path,path_pattern,status_code,user_agent,duration_ms,action,target_type,target_id,changes)
 SELECT $1,$2::inet,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,target_id,$16 FROM unnest($17::text[]) AS target(target_id) RETURNING id,target_id`,
		entry.Timestamp, entry.ClientIP, entry.UserID, entry.ImpersonatorUserID, entry.SessionID, entry.RequestID,
		entry.NodeID, entry.Method, entry.Path, entry.PathPattern, entry.StatusCode, entry.UserAgent, entry.DurationMs,
		action, targetType, raw, targetIDs)
	if err != nil {
		return nil, fmt.Errorf("persisting audit actions: %w", err)
	}
	defer rows.Close()
	entries := make([]*Entry, 0, len(targetIDs))
	for rows.Next() {
		inserted := *entry
		if err := rows.Scan(&inserted.ID, &inserted.TargetID); err != nil {
			return nil, err
		}
		entries = append(entries, &inserted)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

type domainAuditKey struct{}

// WithDomainAudit opts one v2 operation outside /api/v2/admin/ into domain
// audit rows. The v2 registry sets it for operations that declare Audited, so
// a shared service records its action on that operation only: every other v2
// route and the frozen v1 routes keep their request rows alone.
func WithDomainAudit(ctx context.Context) context.Context {
	return context.WithValue(ctx, domainAuditKey{}, true)
}

type adminAuditKey struct{}

// WithAdminAudit opts an administration request outside /api/v2 into domain
// audit rows: the Audiobookshelf-compatible admin routes, which change
// accounts and API keys through the same services as /api/v2/admin, so the
// actions are recorded whichever API an administrator uses.
func WithAdminAudit(ctx context.Context) context.Context {
	return context.WithValue(ctx, adminAuditKey{}, true)
}

// recordsDomainActions reports whether the request may write domain rows:
// every v2 administration operation, v2 operations that opted in, and
// compatibility admin requests (WithAdminAudit).
func recordsDomainActions(ctx context.Context, path string) bool {
	if strings.HasPrefix(path, "/api/v2/admin/") {
		return true
	}
	if admin, _ := ctx.Value(adminAuditKey{}).(bool); admin {
		return true
	}
	optedIn, _ := ctx.Value(domainAuditKey{}).(bool)
	return optedIn && strings.HasPrefix(path, "/api/v2/")
}

// Recording reports whether RecordMutation would persist a domain row for
// this request, so a caller can skip reads that only feed audit values.
func Recording(ctx context.Context) bool {
	lc := GetLogContext(ctx)
	return lc != nil && lc.Request != nil && recordsDomainActions(ctx, lc.Request.URL.Path)
}

// ActorIDs returns the accounts a domain row for this request names (its user
// and impersonator), or none when the request records no domain row. A
// transaction that locks accounts itself locks these with them, in one id
// order: the row's foreign keys lock them at insert time, and an impersonator
// locked last could deadlock with an ownership transfer that locks it first.
func ActorIDs(ctx context.Context) []int {
	if !Recording(ctx) {
		return nil
	}
	lc := GetLogContext(ctx)
	var ids []int
	for _, id := range []*int{lc.UserID, lc.ImpersonatorUserID} {
		if id != nil {
			ids = append(ids, *id)
		}
	}
	return ids
}

// LockActors takes KEY SHARE locks, in id order, on the ActorIDs accounts.
// The row's foreign keys take those locks at insert time anyway. A
// transaction that locks another row before it records must take them first:
// a writer that locks the account and then that row would otherwise deadlock
// against it.
func LockActors(ctx context.Context, tx pgx.Tx) error {
	ids := ActorIDs(ctx)
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`, ids); err != nil {
		return fmt.Errorf("locking audit actors: %w", err)
	}
	return nil
}

// AccountLock is the row lock LockAccountWithActors takes on the account.
type AccountLock string

const (
	// AccountKeyShare only keeps the account from being deleted or rekeyed.
	// A later UPDATE of the row upgrades the lock without queueing behind
	// other waiters, and library deletion's NO KEY UPDATE does not conflict
	// with it.
	AccountKeyShare AccountLock = "FOR KEY SHARE"
	// AccountNoKeyUpdate serializes the transaction with other writers of the
	// account row from the start.
	AccountNoKeyUpdate AccountLock = "FOR NO KEY UPDATE"
)

// LockAccountWithActors locks accountID in mode and the other ActorIDs
// accounts FOR KEY SHARE, one row at a time in ascending id order. Use it
// instead of LockActors when the transaction locks or writes an account that
// need not be an actor (an administrator changing another account):
// LockActors would take a higher-id actor before that account and deadlock
// with an ownership transfer, which locks both in id order.
func LockAccountWithActors(ctx context.Context, tx pgx.Tx, accountID int, mode AccountLock) error {
	ids := append([]int{accountID}, ActorIDs(ctx)...)
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		lock := AccountKeyShare
		if id == accountID {
			lock = mode
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 `+string(lock), id); err != nil {
			return fmt.Errorf("locking account %d: %w", id, err)
		}
	}
	return nil
}

// RedactSecretPath strips bearer credentials from a request path before it
// reaches any log sink. Public endpoints that authenticate through a secret
// path segment name it with a chi route parameter "token" or "secret"
// (password reset links, autoscan webhook intake, webhook-sync), and the
// path-reference HLS delivery routes carry a playback's signed stream
// reference as "st"; logging the raw path would persist the credential. Chi
// routes on URL.RawPath when a client percent-encodes the segment, so a
// parameter can hold the escaped spelling while path is the decoded URL.Path;
// both spellings are redacted. The stream reference is also redacted by the
// path's shape (streamtoken.RedactHLSReferencePath), because a request that
// matched no route, such as a 404 under a reference path, has no parameter
// to name it.
func RedactSecretPath(route *chi.Context, path string) string {
	path = streamtoken.RedactHLSReferencePath(path, "[redacted]")
	for _, scrub := range *pathScrubbers.Load() {
		path = scrub(path)
	}
	if route == nil {
		return path
	}
	for i, key := range route.URLParams.Keys {
		if key != "token" && key != "secret" && key != "st" {
			continue
		}
		if i >= len(route.URLParams.Values) {
			continue
		}
		value := route.URLParams.Values[i]
		if value == "" {
			continue
		}
		if decoded, err := url.PathUnescape(value); err == nil && decoded != value {
			path = strings.Replace(path, "/"+decoded, "/[redacted]", 1)
		}
		path = strings.Replace(path, "/"+value, "/[redacted]", 1)
	}
	return path
}

var pathScrubbers = func() *atomic.Pointer[[]func(string) string] {
	var p atomic.Pointer[[]func(string) string]
	p.Store(&[]func(string) string{})
	return &p
}()

// AddPathScrubber adds a function that RedactSecretPath passes every path
// through before anything else: the request log, the panic log, the
// activity log and the audit log all go through RedactSecretPath, so one
// scrubber covers all four. A package whose routes carry a credential in a
// path of a fixed shape adds one from its init function.
func AddPathScrubber(scrub func(path string) string) {
	for {
		old := pathScrubbers.Load()
		next := append(append([]func(string) string{}, *old...), scrub)
		if pathScrubbers.CompareAndSwap(old, &next) {
			return
		}
	}
}

func RecordUserMutation(ctx context.Context, tx pgx.Tx, before, after *models.User, passwordChanged bool) (*Entry, error) {
	action, status, target := "user.updated", http.StatusNoContent, before
	if before == nil {
		action, status, target = "user.created", http.StatusCreated, after
	}
	if after == nil {
		action = "user.deleted"
	}
	changes := Changes(UserValues(before), UserValues(after))
	if passwordChanged {
		changes = append(changes, Change{Field: FieldPassword})
	}
	return RecordMutation(ctx, tx, action, "user", strconv.Itoa(target.ID), status, changes)
}

func CommitMutation(ctx context.Context, entry *Entry) {
	if entry == nil {
		return
	}
	lc := GetLogContext(ctx)
	if lc == nil {
		return
	}
	lc.Committed = append(lc.Committed, *entry)
	// Persistence is authoritative. A missed live frame is recovered by history.
	if lc.Publish != nil {
		lc.Publish(*entry)
	}
}

// Successful domain actions beyond account and access-group policy edits.
// Each action's prefix is its target type.
const (
	ActionImpersonationStarted     = "user.impersonation_started"
	ActionImpersonationEnded       = "user.impersonation_ended"
	ActionOwnershipTransferred     = "user.ownership_transferred"
	ActionPasswordResetLinkCreated = "user.password_reset_link_created"
	ActionPasswordResetCompleted   = "user.password_reset_completed"
	ActionPasswordChanged          = "user.password_changed"
	ActionPasswordAdded            = "user.password_added"
	ActionSecondFactorAdded        = "user.second_factor_added"
	ActionSecondFactorRemoved      = "user.second_factor_removed"
	ActionSecondFactorReset        = "user.second_factor_reset"
	ActionRecoveryCodesRegenerated = "user.recovery_codes_regenerated"
	ActionRecoveryCodeUsed         = "user.recovery_code_used"
	ActionLoginSessionRevoked      = "user.login_session_revoked"
	ActionLoginSessionsRevoked     = "user.login_sessions_revoked"
	ActionDeviceKeyApproved        = "user.device_key_approved"
	ActionApprovalBindingChanged   = "user.passkey_approval_changed"
	ActionDeviceKeyDenied          = "user.device_key_denied"
	ActionDeviceKeyRevoked         = "user.device_key_revoked"
	ActionPersonKeyRevoked         = "user.person_key_revoked"
	// The ways a key or an approval in advance comes to exist on an account.
	ActionAppKeysEnrolled          = "user.app_keys_enrolled"
	ActionPersonKeyReplaced        = "user.person_key_replaced"
	ActionAppCodeIssued            = "user.app_code_issued"
	ActionDeviceSignInPreapproved  = "user.device_sign_in_preapproved"
	ActionDeviceKeyIntroduced      = "user.device_key_introduced"
	ActionAppCodeRedeemed          = "user.app_code_redeemed"
	ActionAppGrantRedeemed         = "user.app_grant_redeemed"
	ActionSignInLinkCreated        = "user.sign_in_link_created"
	ActionSignInLinkRedeemed       = "user.sign_in_link_redeemed"
	ActionSignInLinkPasswordSet    = "user.sign_in_link_password_set" //nolint:gosec // an audit action name, not a credential
	ActionAPIKeyCreated            = "api_key.created"
	ActionAPIKeyUpdated            = "api_key.updated"
	ActionAPIKeyDeleted            = "api_key.deleted"
	ActionProfileCreated           = "profile.created"
	ActionProfileUpdated           = "profile.updated"
	ActionProfileDeleted           = "profile.deleted"
	ActionProfileOverrideCleared   = "profile.override_cleared"
	ActionProfileHiddenCleared     = "profile.hidden_cleared"
	ActionProfileEditDismissed     = "profile.edit_dismissed"
	ActionDirectConnectionEnrolled = "direct_connection.enrolled"
	ActionTVChannelCreated         = "tv_channel.created"
	ActionTVChannelUpdated         = "tv_channel.updated"
	ActionTVChannelDeleted         = "tv_channel.deleted"
	// ActionTVChannelsSwitched is one switch of every channel a filter
	// keeps, on or off: its row says what the run did and left undone.
	ActionTVChannelsSwitched = "tv_channel.switched"
	// ActionTVChannelsNumbered is one numbering of many channels at once.
	ActionTVChannelsNumbered   = "tv_channel.numbered"
	ActionTVCollectionCreated  = "tv_collection.created"
	ActionTVCollectionUpdated  = "tv_collection.updated"
	ActionTVCollectionDeleted  = "tv_collection.deleted"
	ActionTVSourceCreated      = "tv_source.created"
	ActionTVSourceUpdated      = "tv_source.updated"
	ActionTVSourceDeleted      = "tv_source.deleted"
	ActionTVGuideSourceCreated = "tv_guide_source.created"
	ActionTVGuideSourceUpdated = "tv_guide_source.updated"
	ActionTVGuideSourceDeleted = "tv_guide_source.deleted"
	// An administrator's word that a source's next refresh is applied past
	// the shrink gate.
	ActionTVSourceRefreshForced      = "tv_source.refresh_forced"
	ActionTVGuideSourceRefreshForced = "tv_guide_source.refresh_forced"
	// An administrator stopped a live stream: the target is its channel.
	ActionTVStreamStopped = "tv_stream.stopped"
	// ActionTVProgramReplaced: an administrator took a scheduled channel's
	// program off the air, and ended the plays of it.
	ActionTVProgramReplaced = "tv_program.replaced"
	// A subject's Live TV allowances were replaced, or the access mode
	// changed (target ID TVAccessModeTarget).
	ActionTVAccessReplaced    = "tv_access.replaced"
	ActionTVAccessModeChanged = "tv_access.mode_changed"
)

// Target types of domain actions.
const (
	TargetUser    = "user"
	TargetAPIKey  = "api_key"
	TargetProfile = "profile"
	// TargetDirectConnection is a device enrolled for direct connections; its
	// target ID is the device ID.
	TargetDirectConnection = "direct_connection"
	// TargetTVChannel and TargetTVCollection are a TV channel and a TV
	// collection; the target ID is the row's id.
	TargetTVChannel    = "tv_channel"
	TargetTVCollection = "tv_collection"
	// TargetTVSource and TargetTVGuideSource are a live TV source (a tuner
	// or a playlist) and a guide source; the target ID is the row's id. Their
	// rows never hold an address or a header: see livetv.RecordSource.
	TargetTVSource      = "tv_source"
	TargetTVGuideSource = "tv_guide_source"
	// TargetTVAccess is Live TV access: the target ID is the subject whose
	// allowances changed (group/<id>, user/<id>, profile/<user id>/<profile
	// id>), or TVAccessModeTarget for the mode.
	TargetTVAccess     = "tv_access"
	TVAccessModeTarget = "mode"
)

// FieldPassword marks a password replacement. It never carries a value.
const FieldPassword = "password"

// Created is the change list of a value that came into existence, such as a
// new login session: no before side.
func Created(field string, value any) []Change {
	return Changes(nil, map[string]any{field: value})
}

// Removed is the change list of a value that ended: no after side.
func Removed(field string, value any) []Change {
	return Changes(map[string]any{field: value}, nil)
}

// SecretChanged is the change list of a replaced secret: the field name only.
func SecretChanged(field string) []Change {
	return []Change{{Field: field}}
}

// Actions is the capability inventory of supported successful domain actions.
func Actions() []string {
	return []string{"user.created", "user.updated", "user.deleted", "access_group.created", "access_group.updated", "access_group.deleted",
		ActionImpersonationStarted, ActionImpersonationEnded, ActionOwnershipTransferred,
		ActionPasswordResetLinkCreated, ActionPasswordResetCompleted, ActionPasswordChanged, ActionPasswordAdded,
		ActionSecondFactorAdded, ActionSecondFactorRemoved, ActionSecondFactorReset, ActionRecoveryCodesRegenerated, ActionRecoveryCodeUsed,
		ActionLoginSessionRevoked, ActionLoginSessionsRevoked, ActionDeviceKeyApproved, ActionDeviceKeyDenied,
		ActionDeviceKeyRevoked, ActionPersonKeyRevoked, ActionApprovalBindingChanged,
		ActionAppKeysEnrolled, ActionPersonKeyReplaced, ActionAppCodeIssued, ActionDeviceSignInPreapproved,
		ActionDeviceKeyIntroduced, ActionAppCodeRedeemed, ActionAppGrantRedeemed,
		ActionSignInLinkCreated, ActionSignInLinkRedeemed, ActionSignInLinkPasswordSet,
		ActionAPIKeyCreated, ActionAPIKeyUpdated, ActionAPIKeyDeleted,
		ActionProfileCreated, ActionProfileUpdated, ActionProfileDeleted,
		ActionProfileOverrideCleared, ActionProfileHiddenCleared, ActionProfileEditDismissed,
		ActionDirectConnectionEnrolled,
		ActionTVChannelCreated, ActionTVChannelUpdated, ActionTVChannelDeleted, ActionTVChannelsSwitched, ActionTVChannelsNumbered,
		ActionTVCollectionCreated, ActionTVCollectionUpdated, ActionTVCollectionDeleted,
		ActionTVSourceCreated, ActionTVSourceUpdated, ActionTVSourceDeleted,
		ActionTVGuideSourceCreated, ActionTVGuideSourceUpdated, ActionTVGuideSourceDeleted,
		ActionTVSourceRefreshForced, ActionTVGuideSourceRefreshForced, ActionTVStreamStopped, ActionTVProgramReplaced,
		ActionTVAccessReplaced, ActionTVAccessModeChanged}
}
