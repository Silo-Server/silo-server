package watchtogether

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

// GuestFeatureSQL holds while the server setting is on and the host's account
// u, in access group ag, may invite guests. Join ag as guestHostSQL does.
const GuestFeatureSQL = `(u.enabled AND COALESCE(u.watch_party_guests_allowed, ag.watch_party_guests_allowed, true)
	AND EXISTS (SELECT 1 FROM server_settings gs WHERE gs.key = '` + config.WatchPartyGuestsEnabledSettingKey + `' AND lower(btrim(gs.value)) = 'true'))`

// guestHostSQL joins the group whose settings account u inherits. An
// administrator inherits none.
const guestHostSQL = `LEFT JOIN access_groups ag ON ag.id = u.access_group_id AND u.role <> 'admin'`

// GuestSeatLiveSQL holds while seat g in room r may be used.
const GuestSeatLiveSQL = `(g.claimed_at IS NOT NULL AND g.ended_at IS NULL AND r.phase IN ('lobby', 'playing') AND ` + GuestFeatureSQL + `)`

// guestSeatFromSQL joins everything GuestSeatLiveSQL reads to a seat.
const guestSeatFromSQL = `watch_together_guests g
	JOIN watch_together_rooms r ON r.id = g.room_id
	JOIN users u ON u.id = g.host_user_id ` + guestHostSQL

// guestStreamFromSQL joins everything GuestStreamAllowedSQL reads to stream s.
// A stream whose guest, room or host is gone joins nothing.
const guestStreamFromSQL = `watch_together_guest_streams s
	JOIN watch_together_guests g ON g.id = s.guest_id
	JOIN watch_together_rooms r ON r.id = s.room_id
	JOIN users u ON u.id = g.host_user_id ` + guestHostSQL + `
	CROSS JOIN LATERAL (SELECT r.runtime->'members'->(r.host_user_id::text || ':' || r.host_profile_id) AS host) h`

// GuestStreamAllowedSQL holds while a start may go on: the seat is live, the
// room still plays the file and selection the stream was reserved for, the
// login the host was connected with is active, and the host is connected and
// watching. A stream that has its session also runs on while the host is away
// and for two minutes after they stopped.
const GuestStreamAllowedSQL = `(s.revoked_at IS NULL AND s.ended_at IS NULL AND ` + GuestSeatLiveSQL + `
	AND r.phase = 'playing' AND r.selection_revision = s.selection_revision AND r.selected_file_id = s.file_id
	AND EXISTS (SELECT 1 FROM auth_sessions l WHERE l.id = s.host_login_session_id AND l.user_id = s.host_user_id
		AND l.revoked_at IS NULL AND l.expires_at > now())
	AND EXISTS (SELECT 1 FROM playback_v3_attempts ha
		WHERE ha.session_id = ` + guestHostSessionSQL + `
			AND ha.user_id = r.host_user_id AND ha.profile_id = r.host_profile_id
			AND (ha.stopped_at IS NULL AND ha.expires_at > now()
				OR s.session_id IS NOT NULL AND ha.stopped_at > now() - interval '2 minutes'))
	AND (s.session_id IS NOT NULL OR (h.host->>'connected')::boolean AND (h.host->>'lease_until')::timestamptz > now()))`

// guestHostSessionSQL is the session the host's room member h.host attached.
const guestHostSessionSQL = `CASE WHEN h.host->>'session_id' ~* '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
	THEN (h.host->>'session_id')::uuid END`

// GuestStreamAuthoritySQL decides whether a guest's stream may run: it is
// allowed, and the attempt it was bound to is live and plays its file.
const GuestStreamAuthoritySQL = `(` + GuestStreamAllowedSQL + `
	AND EXISTS (SELECT 1 FROM playback_v3_attempts a
		WHERE a.session_id = s.session_id AND a.playback_attempt_id = s.attempt_id
			AND a.effective_media_file_id = s.file_id AND a.stopped_at IS NULL AND a.expires_at > now()))`

// GuestStreamKey is a position in the order NextGuestStreamsToEnd reads.
type GuestStreamKey struct {
	CreatedAt time.Time
	AttemptID string
}

// GuestStream is one start attempt of a guest. SessionID is empty until the
// start is bound to its session.
type GuestStream struct {
	AttemptID, GuestID, RoomID, SessionID string
	HostUserID                            int
	HostProfileID, HostLoginSessionID     string
	FileID                                int
	SelectionRevision                     int64
	StartPosition                         float64
	CreatedAt                             time.Time
	Revoked, Ended                        bool
}

// Key is the stream's position in NextGuestStreamsToEnd's order.
func (g GuestStream) Key() GuestStreamKey {
	return GuestStreamKey{CreatedAt: g.CreatedAt, AttemptID: g.AttemptID}
}

// PartyGuestAuthority is the rooms' say over guest streams. Playback asks it
// before, while and after a guest's stream runs.
type PartyGuestAuthority interface {
	// ReserveGuestStart records a start of what the room plays now and revokes
	// the guest's earlier stream. A repeated attempt ID returns its own row
	// unchanged, revoked or ended included.
	ReserveGuestStart(ctx context.Context, p GuestPrincipal, attemptID string, selectionRevision int64) (GuestStream, error)
	// GuestStreamAllowed reports GuestStreamAllowedSQL for an attempt.
	GuestStreamAllowed(ctx context.Context, attemptID string) (bool, error)
	// BindGuestSession names the session a start is about to save, or answers
	// ErrGuestStreamRevoked when the start may not go on.
	BindGuestSession(ctx context.Context, attemptID, sessionID string, effectiveFileID int) error
	// GuestStreamAuthorized reports GuestStreamAuthoritySQL for a session.
	GuestStreamAuthorized(ctx context.Context, sessionID string) (GuestStream, bool, error)
	// OpenGuestStreams lists the guest's streams that have not ended.
	OpenGuestStreams(ctx context.Context, guestID string) ([]GuestStream, error)
	// ReconcileGuestSeats ends expired invites and the seats of ended rooms.
	ReconcileGuestSeats(ctx context.Context) error
	// RevokeGuestStreams revokes every open stream that is not allowed.
	RevokeGuestStreams(ctx context.Context) error
	// NextGuestStreamsToEnd lists open streams after a key that are revoked, or
	// bound to an attempt that is no longer live.
	NextGuestStreamsToEnd(ctx context.Context, after GuestStreamKey, limit int) ([]GuestStream, error)
	// RevokeGuestStream takes one stream's authority for good.
	RevokeGuestStream(ctx context.Context, attemptID string) error
	// FinishGuestStream marks a stream ended, revoking it too when revoke is
	// set. Call it only once the session is stopped and its deny marker written.
	FinishGuestStream(ctx context.Context, attemptID string, revoke bool) error
	// EndGuestBySession ends the seat whose stream has this session, and revokes
	// the stream and the reusable invite the guest came with. isGuest is false when the session is not a guest's.
	EndGuestBySession(ctx context.Context, sessionID, reason string) (isGuest bool, err error)
	// GuestNames maps those of the sessions that are guests' to their names.
	GuestNames(ctx context.Context, sessionIDs []string) (map[string]string, error)
	// PurgeGuests deletes seats and streams that ended longer ago than any
	// credential lasts.
	PurgeGuests(ctx context.Context) error
}
