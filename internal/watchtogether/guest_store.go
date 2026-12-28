package watchtogether

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
)

const (
	guestInvitePrefix = "wpi_"
	guestPassPrefix   = "wpg_"
	guestInviteTTL    = 24 * time.Hour
	// guestRetention outlasts every stream credential (playback.MaxTokenTTL),
	// so a missing deny marker can be written again while one could be used.
	guestRetention = 7 * 24 * time.Hour
)

// errGuestHostMoved: the host changed access group while their rows were being
// locked.
var errGuestHostMoved = errors.New("watch party host changed access group")

// GuestStore reads and writes invites, seats and guest streams. Within a room
// operation it uses that operation's transaction.
type GuestStore struct{ pool *pgxpool.Pool }

func NewGuestStore(pool *pgxpool.Pool) *GuestStore { return &GuestStore{pool: pool} }

type guestQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (g *GuestStore) db(ctx context.Context) guestQuerier {
	if op := operationFrom(ctx); op != nil {
		return op.tx
	}
	return g.pool
}

// newGuestInviteToken returns an invite token and the hash that is stored.
func newGuestInviteToken() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	token := guestInvitePrefix + base64.RawURLEncoding.EncodeToString(raw)
	return token, guestSecretHash(token), nil
}

func guestSecretHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// validGuestSecret reports whether secret is prefix and 32 random bytes.
func validGuestSecret(secret, prefix string) bool {
	encoded, ok := strings.CutPrefix(secret, prefix)
	if !ok || len(encoded) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(encoded)
	return err == nil
}

// lockGuestFeature returns why the host may not invite guests, and otherwise
// holds that answer until the transaction ends: turning guests off waits for
// it, and its trigger then ends the invite made here. The group is locked
// before the account, as every writer of both does.
func lockGuestFeature(ctx context.Context, tx guestQuerier, hostUserID int) error {
	var enabled bool
	err := tx.QueryRow(ctx, `SELECT lower(btrim(value)) = 'true' FROM server_settings
		WHERE key = $1 FOR SHARE`, config.WatchPartyGuestsEnabledSettingKey).Scan(&enabled)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !enabled {
		return ErrGuestsDisabled
	}
	var group *int64
	if err := tx.QueryRow(ctx, `SELECT access_group_id FROM users WHERE id = $1`, hostUserID).Scan(&group); err != nil {
		return err
	}
	groupAllows := true
	if group != nil {
		err := tx.QueryRow(ctx, `SELECT watch_party_guests_allowed FROM access_groups WHERE id = $1 FOR SHARE`, *group).Scan(&groupAllows)
		if errors.Is(err, pgx.ErrNoRows) {
			return errGuestHostMoved
		}
		if err != nil {
			return err
		}
	}
	var active, admin bool
	var own *bool
	var current *int64
	if err := tx.QueryRow(ctx, `SELECT enabled, role = 'admin', watch_party_guests_allowed, access_group_id
		FROM users WHERE id = $1 FOR SHARE`, hostUserID).Scan(&active, &admin, &own, &current); err != nil {
		return err
	}
	if (group == nil) != (current == nil) || group != nil && *group != *current {
		return errGuestHostMoved
	}
	allowed := groupAllows || admin
	if own != nil {
		allowed = *own
	}
	if !active || !allowed {
		return ErrGuestsNotAllowed
	}
	return nil
}

// maxGuests is how many guests and unused invites for one person a party may have.
func (g *GuestStore) maxGuests(ctx context.Context) (int, error) {
	var value string
	err := g.db(ctx).QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, config.WatchPartyMaxGuestsSettingKey).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return config.DefaultWatchPartyMaxGuests, nil
	}
	if err != nil {
		return 0, err
	}
	if limit, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && limit >= 1 && limit <= config.WatchPartyMaxGuestsCeiling {
		return limit, nil
	}
	return config.DefaultWatchPartyMaxGuests, nil
}

// featureAllowed reports GuestFeatureSQL for an account.
func (g *GuestStore) featureAllowed(ctx context.Context, userID int) (bool, error) {
	var allowed bool
	err := g.db(ctx).QueryRow(ctx, `SELECT `+GuestFeatureSQL+` FROM users u `+guestHostSQL+` WHERE u.id = $1`, userID).Scan(&allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return allowed, err
}

// guestOccupiesSQL holds for the rows of watch_together_guests g that count
// against the party's limit. A reusable invite holds no place: whoever joins
// with it takes one.
const guestOccupiesSQL = `(g.ended_at IS NULL AND (g.claimed_at IS NOT NULL OR NOT g.reusable AND g.expires_at > now()))`

// lockGuestPlace makes sure the room has a place for one more guest, and that
// the host may still have guests until the transaction ends. The caller's room
// operation has locked the room's row, which is what keeps two callers from
// taking the same place.
func (g *GuestStore) lockGuestPlace(ctx context.Context, room Room) error {
	db := g.db(ctx)
	if err := lockGuestFeature(ctx, db, room.HostUserID); err != nil {
		return err
	}
	limit, err := g.maxGuests(ctx)
	if err != nil {
		return err
	}
	var occupied int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM watch_together_guests g WHERE g.room_id = $1 AND `+guestOccupiesSQL, room.ID).Scan(&occupied); err != nil {
		return err
	}
	if occupied >= limit {
		return ErrGuestLimit
	}
	return nil
}

// createInvite adds an invite to a room the caller's room operation has locked.
// A new reusable invite replaces the room's earlier one, whose link nobody can
// read again.
func (g *GuestStore) createInvite(ctx context.Context, room Room, hash []byte, reusable bool) (GuestView, error) {
	if err := g.lockGuestPlace(ctx, room); err != nil {
		return GuestView{}, err
	}
	if reusable {
		if _, err := g.endSeats(ctx, `UPDATE watch_together_guests g SET ended_at = now(), end_reason = 'revoked'
			WHERE g.room_id = $1 AND g.reusable AND g.ended_at IS NULL`, room.ID); err != nil {
			return GuestView{}, err
		}
	}
	view := GuestView{ID: uuid.NewString(), State: GuestStateInvited, Reusable: reusable}
	err := g.db(ctx).QueryRow(ctx, `INSERT INTO watch_together_guests (id, room_id, host_user_id, host_profile_id, invite_hash, reusable, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, now() + $7) RETURNING created_at, expires_at`,
		view.ID, room.ID, room.HostUserID, room.HostProfileID, hash, reusable, guestInviteTTL).Scan(&view.CreatedAt, &view.ExpiresAt)
	return view, err
}

// list returns the room's usable invites and seats, oldest first.
func (g *GuestStore) list(ctx context.Context, roomID string) ([]GuestView, error) {
	rows, err := g.db(ctx).Query(ctx, `
		SELECT g.id::text, g.reusable, g.display_name, g.created_at, g.expires_at, g.claimed_at,
			EXISTS (SELECT 1 FROM watch_together_guest_streams s
				JOIN playback_v3_attempts a ON a.session_id = s.session_id
				WHERE s.guest_id = g.id AND s.revoked_at IS NULL AND s.ended_at IS NULL
					AND a.stopped_at IS NULL AND a.expires_at > now())
		FROM watch_together_guests g
		WHERE g.room_id = $1 AND g.ended_at IS NULL AND (g.claimed_at IS NOT NULL OR g.expires_at > now())
		ORDER BY g.created_at, g.id`, roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (GuestView, error) {
		view := GuestView{State: GuestStateInvited}
		var claimed *time.Time
		if err := row.Scan(&view.ID, &view.Reusable, &view.DisplayName, &view.CreatedAt, &view.ExpiresAt, &claimed, &view.Watching); err != nil {
			return GuestView{}, err
		}
		if claimed != nil {
			view.State, view.JoinedAt = GuestStateJoined, *claimed
		}
		return view, nil
	})
}

// usableInvite returns the host and expiry of an invite that can be claimed.
func (g *GuestStore) usableInvite(ctx context.Context, hash []byte) (hostUserID int, hostProfileID string, expires time.Time, err error) {
	err = g.pool.QueryRow(ctx, `SELECT g.host_user_id, g.host_profile_id, g.expires_at FROM `+guestSeatFromSQL+`
		WHERE g.invite_hash = $1 AND g.claimed_at IS NULL AND g.ended_at IS NULL AND g.expires_at > now()
			AND r.phase IN ('lobby', 'playing') AND `+GuestFeatureSQL, hash).Scan(&hostUserID, &hostProfileID, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrGuestInviteInvalid
	}
	return hostUserID, hostProfileID, expires, err
}

// claim turns an invite for one person into the seat of whoever holds the pass.
// Repeating a claim with the same pass returns the same seat, so a lost answer
// does not cost the guest their place. For a reusable invite it only repeats.
func (g *GuestStore) claim(ctx context.Context, invite, pass []byte, name string) (GuestPrincipal, error) {
	var guestID string
	err := g.pool.QueryRow(ctx, `
		UPDATE watch_together_guests g
		SET claimed_at = now(), display_name = $2, pass_hash = $3
		FROM watch_together_rooms r, users u `+guestHostSQL+`
		WHERE g.invite_hash = $1 AND NOT g.reusable AND g.claimed_at IS NULL AND g.ended_at IS NULL AND g.expires_at > now()
			AND r.id = g.room_id AND r.phase IN ('lobby', 'playing')
			AND u.id = g.host_user_id AND `+GuestFeatureSQL+`
		RETURNING g.id::text`, invite, name, pass).Scan(&guestID)
	if passTaken(err) {
		return GuestPrincipal{}, ErrGuestPassReused
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return GuestPrincipal{}, err
	}
	claimed := err == nil
	seat, err := g.claimedSeat(ctx, invite, pass)
	if claimed && err == nil {
		slog.InfoContext(ctx, "watch party guest joined", guestLogAttrs(seat)...)
	}
	return seat, err
}

// claimedSeat returns the seat the pass has claimed with the invite, or
// ErrGuestInviteInvalid when it has none or that seat has ended.
func (g *GuestStore) claimedSeat(ctx context.Context, invite, pass []byte) (GuestPrincipal, error) {
	seat, err := g.seat(ctx, `g.invite_hash = $1 AND g.pass_hash = $2`, invite, pass)
	var ended *GuestEndedError
	if errors.Is(err, ErrGuestUnknown) || errors.As(err, &ended) {
		return GuestPrincipal{}, ErrGuestInviteInvalid
	}
	return seat, err
}

// passTaken reports whether a claim failed because its pass opens another seat.
func passTaken(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// reusableInviteRoom returns the room of a reusable invite that can be claimed.
func (g *GuestStore) reusableInviteRoom(ctx context.Context, invite []byte) (string, error) {
	var roomID string
	err := g.pool.QueryRow(ctx, `SELECT g.room_id FROM watch_together_guests g
		WHERE g.invite_hash = $1 AND g.claimed_at IS NULL AND g.reusable AND g.ended_at IS NULL AND g.expires_at > now()`, invite).Scan(&roomID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrGuestInviteInvalid
	}
	return roomID, err
}

// claimReusable is claim for a reusable invite: it adds a seat to a room the
// caller's room operation has locked. That lock also orders two tries with one
// pass, so the second finds the seat of the first.
func (g *GuestStore) claimReusable(ctx context.Context, room Room, invite, pass []byte, name string) (GuestPrincipal, error) {
	if seat, err := g.claimedSeat(ctx, invite, pass); !errors.Is(err, ErrGuestInviteInvalid) {
		return seat, err
	}
	if err := g.lockGuestPlace(ctx, room); err != nil {
		return GuestPrincipal{}, err
	}
	seat := GuestPrincipal{GuestID: uuid.NewString(), RoomID: room.ID, DisplayName: name, HostUserID: room.HostUserID, HostProfileID: room.HostProfileID}
	// The invite's lock makes whatever ends it meanwhile come before or after
	// this seat.
	tag, err := g.db(ctx).Exec(ctx, `INSERT INTO watch_together_guests
			(id, room_id, host_user_id, host_profile_id, invite_hash, expires_at, claimed_at, display_name, pass_hash)
		SELECT $2, g.room_id, g.host_user_id, g.host_profile_id, g.invite_hash, g.expires_at, now(), $3, $4
		FROM watch_together_guests g
		WHERE g.invite_hash = $1 AND g.claimed_at IS NULL AND g.room_id = $5 AND g.reusable AND g.ended_at IS NULL AND g.expires_at > now()
		FOR UPDATE`, invite, seat.GuestID, name, pass, room.ID)
	if passTaken(err) {
		return GuestPrincipal{}, ErrGuestPassReused
	}
	if err != nil {
		return GuestPrincipal{}, err
	}
	if tag.RowsAffected() == 0 {
		return GuestPrincipal{}, ErrGuestInviteInvalid
	}
	afterRoomCommit(ctx, func() { slog.InfoContext(ctx, "watch party guest joined", guestLogAttrs(seat)...) })
	return seat, nil
}

// seat returns the claimed, live seat the condition selects, a
// *GuestEndedError for one that has ended, or ErrGuestUnknown.
func (g *GuestStore) seat(ctx context.Context, where string, args ...any) (GuestPrincipal, error) {
	var seat GuestPrincipal
	var live bool
	var reason string
	err := g.db(ctx).QueryRow(ctx, `
		SELECT g.id::text, g.room_id, g.display_name, g.host_user_id, g.host_profile_id, `+GuestSeatLiveSQL+`,
			CASE WHEN g.end_reason <> '' THEN g.end_reason
				WHEN r.phase NOT IN ('lobby', 'playing') THEN 'room_ended' ELSE 'not_allowed' END
		FROM `+guestSeatFromSQL+` WHERE g.claimed_at IS NOT NULL AND `+where, args...).
		Scan(&seat.GuestID, &seat.RoomID, &seat.DisplayName, &seat.HostUserID, &seat.HostProfileID, &live, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return GuestPrincipal{}, ErrGuestUnknown
	}
	if err != nil {
		return GuestPrincipal{}, err
	}
	if !live {
		return GuestPrincipal{}, &GuestEndedError{Reason: reason, Guest: seat}
	}
	return seat, nil
}

// roomOf returns the room of an invite or seat, or ErrGuestNotFound.
func (g *GuestStore) roomOf(ctx context.Context, guestID string) (string, error) {
	var roomID string
	err := g.db(ctx).QueryRow(ctx, `SELECT room_id FROM watch_together_guests WHERE id = $1`, guestID).Scan(&roomID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrGuestNotFound
	}
	return roomID, err
}

// endSeats runs an UPDATE that ends invites and seats, aliased g, and reports
// whether it ended any. Every guest it ends is logged.
func (g *GuestStore) endSeats(ctx context.Context, update string, args ...any) (bool, error) {
	rows, err := g.db(ctx).Query(ctx, update+` RETURNING g.id::text, g.room_id, g.display_name, g.host_user_id, g.end_reason, g.claimed_at IS NOT NULL`, args...)
	if err != nil {
		return false, err
	}
	type endedSeat struct {
		guest   GuestPrincipal
		reason  string
		claimed bool
	}
	seats, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (seat endedSeat, err error) {
		err = row.Scan(&seat.guest.GuestID, &seat.guest.RoomID, &seat.guest.DisplayName, &seat.guest.HostUserID, &seat.reason, &seat.claimed)
		return seat, err
	})
	for _, seat := range seats {
		if seat.claimed {
			logGuestEnded(ctx, seat.guest, seat.reason)
		}
	}
	return len(seats) > 0, err
}

// logGuestEnded logs the end of a guest's seat once it is committed.
func logGuestEnded(ctx context.Context, guest GuestPrincipal, reason string) {
	afterRoomCommit(ctx, func() {
		slog.InfoContext(ctx, "watch party guest ended", append(guestLogAttrs(guest), "reason", reason)...)
	})
}

func guestLogAttrs(guest GuestPrincipal) []any {
	return []any{"component", "watchtogether", "room_id", guest.RoomID, "guest_id", guest.GuestID,
		"guest_name", guest.DisplayName, "host_user_id", guest.HostUserID}
}

// end ends an invite or seat for the first reason it is given.
func (g *GuestStore) end(ctx context.Context, guestID, reason string) error {
	_, err := g.endSeats(ctx, `UPDATE watch_together_guests g SET ended_at = now(), end_reason = $2
		WHERE g.id = $1 AND g.ended_at IS NULL`, guestID, reason)
	return err
}

// endAsHost is end for the room's host: an invite is revoked and a guest
// removed. A reusable invite is revoked with the guest it let in, who still has
// the link and could otherwise come straight back.
func (g *GuestStore) endAsHost(ctx context.Context, roomID, guestID string) error {
	ended, err := g.endSeats(ctx, `UPDATE watch_together_guests g SET ended_at = now(),
			end_reason = CASE WHEN g.claimed_at IS NULL THEN 'revoked' ELSE 'removed' END
		WHERE g.room_id = $2 AND g.ended_at IS NULL AND (g.id = $1 OR g.reusable AND g.invite_hash =
			(SELECT o.invite_hash FROM watch_together_guests o WHERE o.id = $1 AND o.room_id = $2))`, guestID, roomID)
	if err != nil || ended {
		return err
	}
	room, err := g.roomOf(ctx, guestID)
	if err == nil && room != roomID {
		err = ErrGuestNotFound
	}
	return err
}

const guestStreamColumns = `s.attempt_id, s.guest_id::text, s.room_id, COALESCE(s.session_id::text, ''),
	s.host_user_id, s.host_profile_id, s.host_login_session_id, s.file_id, s.selection_revision, s.start_position,
	s.created_at, s.revoked_at IS NOT NULL, s.ended_at IS NOT NULL`

func scanGuestStream(row pgx.CollectableRow) (GuestStream, error) {
	var s GuestStream
	err := row.Scan(&s.AttemptID, &s.GuestID, &s.RoomID, &s.SessionID, &s.HostUserID, &s.HostProfileID,
		&s.HostLoginSessionID, &s.FileID, &s.SelectionRevision, &s.StartPosition, &s.CreatedAt, &s.Revoked, &s.Ended)
	return s, err
}

func (g *GuestStore) streams(ctx context.Context, sql string, args ...any) ([]GuestStream, error) {
	rows, err := g.db(ctx).Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanGuestStream)
}

// reserve is Service.ReserveGuestStart. The seat's row lock orders the starts
// of one guest.
func (g *GuestStore) reserve(ctx context.Context, p GuestPrincipal, attemptID string, revision int64, now time.Time) (GuestStream, error) {
	tx, err := g.pool.Begin(ctx)
	if err != nil {
		return GuestStream{}, err
	}
	defer func() {
		rollback, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = tx.Rollback(rollback)
	}()
	ctx = context.WithValue(ctx, roomOperationKey{}, &roomOperation{tx: tx})
	if _, err := tx.Exec(ctx, `SELECT 1 FROM watch_together_guests WHERE id = $1 FOR UPDATE`, p.GuestID); err != nil {
		return GuestStream{}, err
	}
	prior, err := g.streams(ctx, `SELECT `+guestStreamColumns+` FROM watch_together_guest_streams s WHERE s.attempt_id = $1`, attemptID)
	if err != nil {
		return GuestStream{}, err
	}
	if len(prior) > 0 {
		if prior[0].GuestID != p.GuestID || prior[0].SelectionRevision != revision {
			return GuestStream{}, ErrGuestAttemptReused
		}
		return prior[0], nil
	}
	seat, err := g.seat(ctx, `g.id = $1`, p.GuestID)
	if err != nil {
		return GuestStream{}, err
	}
	stream := GuestStream{AttemptID: attemptID, GuestID: seat.GuestID, RoomID: seat.RoomID, HostUserID: seat.HostUserID,
		HostProfileID: seat.HostProfileID, SelectionRevision: revision}
	if err := g.readyRoom(ctx, &stream, now); err != nil {
		return GuestStream{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE watch_together_guest_streams SET revoked_at = now()
		WHERE guest_id = $1 AND revoked_at IS NULL AND ended_at IS NULL`, seat.GuestID); err != nil {
		return GuestStream{}, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO watch_together_guest_streams
		(attempt_id, guest_id, room_id, host_user_id, host_profile_id, host_login_session_id, display_name, file_id, selection_revision, start_position)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (attempt_id) DO NOTHING RETURNING created_at`,
		attemptID, seat.GuestID, seat.RoomID, seat.HostUserID, seat.HostProfileID, stream.HostLoginSessionID, seat.DisplayName,
		stream.FileID, revision, stream.StartPosition).Scan(&stream.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return GuestStream{}, ErrGuestAttemptReused
	}
	if err != nil {
		return GuestStream{}, err
	}
	return stream, tx.Commit(ctx)
}

// readyRoom fills in what the stream's room plays now, or answers
// ErrGuestNotReady while the host is not playing that selection.
func (g *GuestStore) readyRoom(ctx context.Context, stream *GuestStream, now time.Time) error {
	db := g.db(ctx)
	room, raw, err := scanRoomWithRuntime(db.QueryRow(ctx, `SELECT `+roomColumns+`, runtime FROM watch_together_rooms WHERE id = $1`, stream.RoomID))
	if err != nil {
		return err
	}
	var state roomRuntime
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("decode room runtime: %w", err)
	}
	host := state.Members[buildMemberKey(room.HostUserID, room.HostProfileID)]
	if room.Phase != RoomPhasePlaying || room.SelectionRevision != stream.SelectionRevision || room.SelectedFileID == nil ||
		state.UpNext != nil || !host.Connected || !host.LeaseUntil.After(now) || host.LoginSessionID == "" {
		return ErrGuestNotReady
	}
	hostSession, err := uuid.Parse(host.SessionID)
	if err != nil {
		return ErrGuestNotReady
	}
	var watching bool
	if err := db.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM auth_sessions l WHERE l.id = $1 AND l.user_id = $2 AND l.revoked_at IS NULL AND l.expires_at > now())
		AND EXISTS (SELECT 1 FROM playback_v3_attempts a WHERE a.session_id = $3 AND a.user_id = $2 AND a.profile_id = $4
			AND a.stopped_at IS NULL AND a.expires_at > now())`,
		host.LoginSessionID, room.HostUserID, hostSession, room.HostProfileID).Scan(&watching); err != nil {
		return err
	}
	if !watching {
		return ErrGuestNotReady
	}
	stream.HostLoginSessionID, stream.FileID, stream.StartPosition = host.LoginSessionID, *room.SelectedFileID, expectedPosition(*room, now)
	return nil
}

func (g *GuestStore) streamAllowed(ctx context.Context, attemptID string) (bool, error) {
	var allowed bool
	err := g.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+guestStreamFromSQL+` WHERE s.attempt_id = $1 AND `+GuestStreamAllowedSQL+`)`, attemptID).Scan(&allowed)
	return allowed, err
}

func (g *GuestStore) bind(ctx context.Context, attemptID, sessionID string, fileID int) error {
	tag, err := g.pool.Exec(ctx, `UPDATE watch_together_guest_streams SET session_id = $2::uuid
		WHERE attempt_id = $1 AND file_id = $3 AND revoked_at IS NULL AND ended_at IS NULL
			AND EXISTS (SELECT 1 FROM `+guestStreamFromSQL+` WHERE s.attempt_id = $1 AND `+GuestStreamAllowedSQL+`)`,
		attemptID, sessionID, fileID)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrGuestStreamRevoked
	}
	return err
}

func validSessionID(sessionID string) bool { return uuid.Validate(sessionID) == nil }

func (g *GuestStore) authorized(ctx context.Context, sessionID string) (GuestStream, bool, error) {
	if !validSessionID(sessionID) {
		return GuestStream{}, false, nil
	}
	found, err := g.streams(ctx, `SELECT `+guestStreamColumns+` FROM `+guestStreamFromSQL+` WHERE s.session_id = $1::text::uuid AND `+GuestStreamAuthoritySQL, sessionID)
	if err != nil || len(found) == 0 {
		return GuestStream{}, false, err
	}
	return found[0], true, nil
}

func (g *GuestStore) open(ctx context.Context, guestID string) ([]GuestStream, error) {
	return g.streams(ctx, `SELECT `+guestStreamColumns+` FROM watch_together_guest_streams s
		WHERE s.guest_id = $1 AND s.ended_at IS NULL ORDER BY s.created_at, s.attempt_id`, guestID)
}

func (g *GuestStore) reconcileSeats(ctx context.Context) error {
	_, err := g.endSeats(ctx, `
		UPDATE watch_together_guests g SET ended_at = now(), end_reason = due.reason
		FROM (
			SELECT o.id, CASE WHEN r.phase IN ('lobby', 'playing') THEN 'expired' ELSE 'room_ended' END AS reason
			FROM watch_together_guests o JOIN watch_together_rooms r ON r.id = o.room_id
			WHERE o.ended_at IS NULL AND (r.phase NOT IN ('lobby', 'playing') OR o.claimed_at IS NULL AND o.expires_at <= now())
			FOR UPDATE OF o SKIP LOCKED
		) due
		WHERE g.id = due.id`)
	return err
}

func (g *GuestStore) revokeStreams(ctx context.Context) error {
	_, err := g.pool.Exec(ctx, `UPDATE watch_together_guest_streams t SET revoked_at = now()
		WHERE t.revoked_at IS NULL AND t.ended_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM `+guestStreamFromSQL+` WHERE s.attempt_id = t.attempt_id AND `+GuestStreamAllowedSQL+`)`)
	return err
}

func (g *GuestStore) nextToEnd(ctx context.Context, after GuestStreamKey, limit int) ([]GuestStream, error) {
	return g.streams(ctx, `SELECT `+guestStreamColumns+` FROM watch_together_guest_streams s
		WHERE s.ended_at IS NULL AND (s.created_at, s.attempt_id) > ($1, $2)
			AND (s.revoked_at IS NOT NULL OR s.session_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM playback_v3_attempts a WHERE a.session_id = s.session_id AND a.stopped_at IS NULL AND a.expires_at > now()))
		ORDER BY s.created_at, s.attempt_id LIMIT $3`, after.CreatedAt, after.AttemptID, limit)
}

func (g *GuestStore) revokeStream(ctx context.Context, attemptID string) error {
	_, err := g.pool.Exec(ctx, `UPDATE watch_together_guest_streams SET revoked_at = now()
		WHERE attempt_id = $1 AND revoked_at IS NULL`, attemptID)
	return err
}

func (g *GuestStore) finishStream(ctx context.Context, attemptID string, revoke bool) error {
	_, err := g.pool.Exec(ctx, `UPDATE watch_together_guest_streams SET ended_at = now(),
		revoked_at = CASE WHEN $2 THEN COALESCE(revoked_at, now()) ELSE revoked_at END
		WHERE attempt_id = $1 AND ended_at IS NULL`, attemptID, revoke)
	return err
}

// endBySession ends the seat behind a guest's stream and revokes the stream,
// and the reusable invite that let the guest in, in one statement. It returns the seat's ID, or "" when the session is not a
// guest's.
func (g *GuestStore) endBySession(ctx context.Context, sessionID, reason string) (string, error) {
	if !validSessionID(sessionID) {
		return "", nil
	}
	var guest GuestPrincipal
	var ended bool
	err := g.pool.QueryRow(ctx, `
		WITH stream AS (SELECT * FROM watch_together_guest_streams WHERE session_id = $1::text::uuid),
		seat AS (UPDATE watch_together_guests SET ended_at = now(), end_reason = $2
			WHERE id = (SELECT guest_id FROM stream) AND ended_at IS NULL RETURNING id),
		invite AS (UPDATE watch_together_guests SET ended_at = now(), end_reason = 'revoked'
			WHERE claimed_at IS NULL AND reusable AND ended_at IS NULL
				AND invite_hash = (SELECT invite_hash FROM watch_together_guests WHERE id = (SELECT guest_id FROM stream))),
		revoked AS (UPDATE watch_together_guest_streams SET revoked_at = now()
			WHERE attempt_id = (SELECT attempt_id FROM stream) AND revoked_at IS NULL)
		SELECT guest_id::text, room_id, display_name, host_user_id, EXISTS (SELECT 1 FROM seat) FROM stream`, sessionID, reason).
		Scan(&guest.GuestID, &guest.RoomID, &guest.DisplayName, &guest.HostUserID, &ended)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if ended {
		logGuestEnded(ctx, guest, reason)
	}
	return guest.GuestID, err
}

func (g *GuestStore) names(ctx context.Context, sessionIDs []string) (map[string]string, error) {
	ids := make([]pgtype.UUID, 0, len(sessionIDs))
	for _, raw := range sessionIDs {
		if id, err := uuid.Parse(raw); err == nil {
			ids = append(ids, pgtype.UUID{Bytes: id, Valid: true})
		}
	}
	names := make(map[string]string)
	if len(ids) == 0 {
		return names, nil
	}
	rows, err := g.pool.Query(ctx, `SELECT session_id::text, display_name FROM watch_together_guest_streams WHERE session_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

// purge drops seats and streams that ended longer ago than guestRetention.
func (g *GuestStore) purge(ctx context.Context) error {
	for _, table := range []string{"watch_together_guest_streams", "watch_together_guests"} {
		if _, err := g.pool.Exec(ctx, `DELETE FROM `+table+` WHERE ended_at < now() - $1::interval`, guestRetention); err != nil {
			return err
		}
	}
	return nil
}
