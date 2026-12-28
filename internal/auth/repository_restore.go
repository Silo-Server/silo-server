package auth

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// RestoredAccount is an account a backup restore creates: its fields as the
// backup holds them, with library ids already mapped to this server's.
type RestoredAccount struct {
	Email, Username           string
	PasswordHash              string
	LocalPasswordLoginEnabled bool
	PasswordChangeRequired    bool
	Enabled                   bool
	Role                      string
	Permissions               []string
	// LibraryIDs keeps nil (inherit) distinct from empty (no library).
	LibraryIDs                 []int
	MaxPlaybackQuality         *string
	MaxStreams                 *int
	ReservedLiveStreams        int
	ConditionalLiveStreams     *int
	LiveStreamPriority         int
	MaxTranscodes              *int
	MaxRemoteStreamBitrateKbps *int
	MaxLocalStreamBitrateKbps  *int
	TranscodeAllowed           *bool
	AudioTranscodeAllowed      *bool
	MaxProfiles                *int
	DownloadAllowed            *bool
	DownloadTranscodeAllowed   *bool
	RequestsAllowed            *bool
	WatchPartyGuestsAllowed    *bool
	// AccessGroupID is the group joined; nil leaves the account ungrouped,
	// with no default group assigned. An admin is always ungrouped.
	AccessGroupID *int64
}

// CreateRestoredAccountInTx inserts an account a restore brings back, in the
// caller's transaction. It keeps the backup's password hash (so the account
// signs in with its old password) and never sets the owner or break-glass
// flags. Unlike Create it assigns no default group: the restore decides the
// group, after checking it grants nothing the backup's policy did not.
func CreateRestoredAccountInTx(ctx context.Context, tx pgx.Tx, in RestoredAccount) (*models.User, error) {
	permissions, err := NormalizePermissions(in.Permissions)
	if err != nil {
		return nil, err
	}
	if in.Role != models.RoleAdmin && in.Role != models.RoleUser {
		return nil, fmt.Errorf("role %q is not valid", in.Role)
	}
	group := in.AccessGroupID
	if in.Role == models.RoleAdmin {
		group = nil
	}
	row := tx.QueryRow(ctx, `
		INSERT INTO users (email, username, password_hash, local_password_login_enabled, password_change_required, enabled, role, permissions,
			library_ids, max_playback_quality, max_streams, reserved_live_streams, conditional_live_streams, live_stream_priority, max_transcodes, max_remote_stream_bitrate_kbps, max_local_stream_bitrate_kbps,
			transcode_allowed, audio_transcode_allowed, max_profiles, download_allowed, download_transcode_allowed, requests_allowed, watch_party_guests_allowed, access_group_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		RETURNING `+allColumns,
		nullIfBlank(NormalizeEmail(in.Email)), nullIfBlank(NormalizeUsername(in.Username)), in.PasswordHash, in.LocalPasswordLoginEnabled, in.PasswordChangeRequired,
		in.Enabled, in.Role, permissions, in.LibraryIDs, normalizeQualityOverride(in.MaxPlaybackQuality), in.MaxStreams, in.ReservedLiveStreams, in.ConditionalLiveStreams, in.LiveStreamPriority, in.MaxTranscodes,
		in.MaxRemoteStreamBitrateKbps, in.MaxLocalStreamBitrateKbps, in.TranscodeAllowed, in.AudioTranscodeAllowed, in.MaxProfiles,
		in.DownloadAllowed, in.DownloadTranscodeAllowed, in.RequestsAllowed, in.WatchPartyGuestsAllowed, group)
	user, err := scanUser(row)
	if err != nil {
		if isDuplicateKeyError(err) {
			return nil, fmt.Errorf("%w: %s", ErrDuplicate, extractConstraint(err))
		}
		return nil, fmt.Errorf("creating restored account: %w", err)
	}
	return user, nil
}
