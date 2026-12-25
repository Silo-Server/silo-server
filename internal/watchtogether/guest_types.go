package watchtogether

import (
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// A party guest is a person without an account whom the host let into one
// party. (GuestControlPolicy and MemberRoleGuest are older names for the
// members who are not the host.)

// Why an invite or seat ended (watch_together_guests.end_reason).
const (
	GuestEndLeft       = "left"
	GuestEndRemoved    = "removed"
	GuestEndRevoked    = "revoked"
	GuestEndExpired    = "expired"
	GuestEndRoomEnded  = "room_ended"
	GuestEndDisabled   = "disabled"
	GuestEndNotAllowed = "not_allowed"
	GuestEndAdmin      = "admin"
)

// States of a GuestView.
const (
	GuestStateInvited = "invited"
	GuestStateJoined  = "joined"
)

var (
	// ErrGuestsUnavailable: this server is not wired to admit guests.
	ErrGuestsUnavailable = errors.New("watch party guests are unavailable")
	// ErrGuestsDisabled: the server setting is off.
	ErrGuestsDisabled = errors.New("watch party guests are turned off on this server")
	// ErrGuestsNotAllowed: the host's account may not invite guests.
	ErrGuestsNotAllowed = errors.New("this account may not invite watch party guests")
	// ErrGuestLimit: the party has as many guests and unused invites for one
	// person as the server allows.
	ErrGuestLimit = errors.New("watch party guest limit reached")
	// ErrGuestInviteInvalid is the one answer for an invite that is unknown,
	// used, expired or ended.
	ErrGuestInviteInvalid = errors.New("watch party invite is not valid")
	// ErrGuestPassReused: the pass already opens another seat.
	ErrGuestPassReused = errors.New("watch party guest pass is already in use")
	// ErrGuestNotFound: the party has no such invite or guest.
	ErrGuestNotFound = errors.New("watch party guest not found")
	// ErrGuestUnknown: no seat has this pass or ID.
	ErrGuestUnknown = errors.New("watch party guest is unknown")
	// ErrGuestNotReady: the host is not playing what the guest asked for.
	ErrGuestNotReady = errors.New("the watch party host is not ready")
	// ErrGuestAttemptReused: the attempt ID belongs to another guest or
	// selection.
	ErrGuestAttemptReused = errors.New("watch party guest playback attempt reused")
	// ErrGuestStreamRevoked: the stream lost its authority.
	ErrGuestStreamRevoked = errors.New("watch party guest stream revoked")
	// ErrGuestMessage refuses a socket message a guest may not send or that
	// does not parse.
	ErrGuestMessage = errors.New("unsupported watch party guest message")
)

// GuestEndedError reports a seat that has ended. Guest is whose it was.
type GuestEndedError struct {
	Reason string
	Guest  GuestPrincipal
}

func (e *GuestEndedError) Error() string { return "watch party guest seat ended: " + e.Reason }

// GuestPrincipal is the only identity of a guest's request.
type GuestPrincipal struct {
	GuestID, RoomID, DisplayName string
	HostUserID                   int
	HostProfileID                string
}

// ProfileID is the profile ID the guest's streams and room membership carry.
func (p GuestPrincipal) ProfileID() string { return playback.PartyGuestProfileID(p.GuestID) }

// GuestInvite is a new invite. Token is shown once; only its hash is stored.
type GuestInvite struct {
	Guest GuestView
	Token string
}

// GuestView is one invite or seat as the host sees it.
type GuestView struct {
	ID, State, DisplayName string
	Reusable               bool // an invite for anyone with the link
	Connected, Watching    bool
	CreatedAt, ExpiresAt   time.Time
	JoinedAt               time.Time
}

// GuestInviteInfo is what an invite shows before it is claimed.
type GuestInviteInfo struct {
	HostName  string
	ExpiresAt time.Time
}

// GuestMessage is one message from a guest's socket.
type GuestMessage struct {
	Type   string
	Report StateReport
}

// GuestSnapshot is the party as a guest sees it. It is built on its own, never
// by leaving fields out of a member's Snapshot.
type GuestSnapshot struct {
	RoomID                string               `json:"room_id"`
	Phase                 RoomPhase            `json:"phase" enum:"lobby,playing,ended"`
	PlaybackState         RoomPlaybackState    `json:"playback_state" enum:"idle,waiting,paused,playing"`
	SelectionRevision     int64                `json:"selection_revision" doc:"Changes when playback starts, stops or moves to another title. Staging a title in the lobby changes only generation"`
	IsPaused              bool                 `json:"is_paused"`
	AnchorPositionSeconds float64              `json:"anchor_position_seconds"`
	AnchorUpdatedAt       string               `json:"anchor_updated_at" format:"date-time"`
	Generation            int64                `json:"generation"`
	HostName              string               `json:"host_name"`
	HostConnected         bool                 `json:"host_connected"`
	CanStart              bool                 `json:"can_start" doc:"Whether a playback start is likely to be admitted now; the start itself decides"`
	UpNext                *GuestUpNext         `json:"up_next,omitempty"`
	SelfIgnoreWait        bool                 `json:"self_ignore_wait"`
	AttachedSessionID     string               `json:"attached_session_id,omitempty"`
	Members               []GuestMemberSummary `json:"members"`
}

// GuestUpNext is the countdown to the next episode.
type GuestUpNext struct {
	StartsAt time.Time `json:"starts_at"`
}

// GuestMemberSummary is one connected person as a guest sees them.
type GuestMemberSummary struct {
	DisplayName string `json:"display_name"`
	IsHost      bool   `json:"is_host"`
	IsSelf      bool   `json:"is_self"`
	IsGuest     bool   `json:"is_guest"`
	IsReady     bool   `json:"is_ready,omitempty"`
	IsBuffering bool   `json:"is_buffering,omitempty"`
}
