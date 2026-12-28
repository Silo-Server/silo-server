package watchtogether

import (
	"context"
	"time"
)

type GuestControlPolicy string

const (
	GuestControlPolicyHostOnly       GuestControlPolicy = "host_only"
	GuestControlPolicyGuestPlayPause GuestControlPolicy = "guest_play_pause"
)

type RoomPhase string

const (
	RoomPhaseLobby   RoomPhase = "lobby"
	RoomPhasePlaying RoomPhase = "playing"
	RoomPhaseEnded   RoomPhase = "ended"
)

type RoomPlaybackState string

const (
	RoomPlaybackStateIdle    RoomPlaybackState = "idle"
	RoomPlaybackStateWaiting RoomPlaybackState = "waiting"
	RoomPlaybackStatePaused  RoomPlaybackState = "paused"
	RoomPlaybackStatePlaying RoomPlaybackState = "playing"
)

type RoomSelectionMode string

const (
	RoomSelectionModeHostPick RoomSelectionMode = "host_pick"
	RoomSelectionModeVote     RoomSelectionMode = "vote"
)

type MemberRole string

const (
	MemberRoleHost  MemberRole = "host"
	MemberRoleGuest MemberRole = "guest"
)

type TransportAction string

const (
	TransportActionPlay  TransportAction = "play"
	TransportActionPause TransportAction = "pause"
	TransportActionSeek  TransportAction = "seek"
)

type Room struct {
	ID                    string
	Code                  string
	JoinToken             string
	HostUserID            int
	HostProfileID         string
	Phase                 RoomPhase
	PlaybackState         RoomPlaybackState
	ResumeOnReady         bool
	SelectionMode         RoomSelectionMode
	SelectionRevision     int64
	SelectedContentID     *string
	SelectedFileID        *int
	SelectedLibraryID     *int
	GuestControlPolicy    GuestControlPolicy
	AnchorPositionSeconds float64
	IsPaused              bool
	AnchorUpdatedAt       time.Time
	Generation            int64
	CreatedAt             time.Time
	ClosedAt              *time.Time
}

// MemberSummary describes one connected room member in a snapshot.
type MemberSummary struct {
	UserID      int    `json:"user_id"`
	ProfileID   string `json:"profile_id"`
	DisplayName string `json:"display_name"`
	IsHost      bool   `json:"is_host"`
	IsSelf      bool   `json:"is_self"`
	Connected   bool   `json:"connected"`
	IsReady     bool   `json:"is_ready,omitempty"`
	IsBuffering bool   `json:"is_buffering,omitempty"`
	IsSyncing   bool   `json:"is_syncing,omitempty"`
	// LobbyReady is the member's lobby "I'm ready". It is only meaningful
	// while the room is in the lobby and is always false once playing.
	LobbyReady bool `json:"lobby_ready"`
	// IsGuest marks a person without an account. The room never waits for
	// them, so they always count as ready.
	IsGuest bool `json:"is_guest,omitempty"`
}

// UpNext is the server clock and current readiness of the room's pending
// episode. Only a scheduled room command can start a prepared player.
type UpNext struct {
	TransitionID     string    `json:"transition_id"`
	StartsAt         time.Time `json:"starts_at"`
	ReadyCount       int       `json:"ready_count"`
	ParticipantCount int       `json:"participant_count"`
}

type Snapshot struct {
	SelfCanSeek           bool    `json:"self_can_seek"`
	GuestsCanSeek         bool    `json:"guests_can_seek"`
	AutoAdvance           bool    `json:"auto_advance"`
	ResumePositionSeconds float64 `json:"resume_position_seconds,omitempty"`
	UpNext                *UpNext `json:"up_next,omitempty"`
	PreparationPending    bool    `json:"preparation_pending,omitempty"`

	RoomID                  string             `json:"room_id"`
	Phase                   RoomPhase          `json:"phase"`
	PlaybackState           RoomPlaybackState  `json:"playback_state"`
	SelectionMode           RoomSelectionMode  `json:"selection_mode"`
	SelectionRevision       int64              `json:"selection_revision"`
	SelectedContentID       *string            `json:"selected_content_id,omitempty"`
	SelectedFileID          *int               `json:"selected_file_id,omitempty"`
	SelectedLibraryID       *int               `json:"selected_library_id,omitempty"`
	Code                    string             `json:"code"`
	GuestControlPolicy      GuestControlPolicy `json:"guest_control_policy"`
	IsPaused                bool               `json:"is_paused"`
	AnchorPositionSeconds   float64            `json:"anchor_position_seconds"`
	AnchorUpdatedAt         string             `json:"anchor_updated_at"`
	Generation              int64              `json:"generation"`
	MemberCount             int                `json:"member_count"`
	HostConnected           bool               `json:"host_connected"`
	SelfRole                MemberRole         `json:"self_role"`
	SelfCanControlTransport bool               `json:"self_can_control_transport"`
	SelfCanManageRoom       bool               `json:"self_can_manage_room"`
	SelfIgnoreWait          bool               `json:"self_ignore_wait"`
	AttachedSessionID       string             `json:"attached_session_id,omitempty"`
	InvitePath              string             `json:"invite_path,omitempty"`
	Members                 []MemberSummary    `json:"members,omitempty"`
}

type CreateRoomInput struct {
	HostUserID    int
	HostProfileID string
	SelectionMode RoomSelectionMode
}

type JoinInput struct {
	Code      string
	JoinToken string
}

type SelectItemInput struct {
	ContentID string
	FileID    *int
	LibraryID *int
}

type ResolvedSelection struct {
	ContentID string
	FileID    *int
	LibraryID *int
}

type TransportRequest struct {
	Intent          string
	Action          TransportAction
	PositionSeconds *float64
	IsPaused        bool
}

type StateReport struct {
	CommandID       string
	SessionID       string
	PositionSeconds float64
	IsPaused        bool
	// IsReady marks a periodic state report as a readiness acknowledgement
	// for CommandID while the room is waiting.
	IsReady bool
}

type TransportCommand struct {
	CommandID         string            `json:"command_id"`
	SessionID         string            `json:"session_id,omitempty"`
	SelectionRevision int64             `json:"selection_revision"`
	Action            TransportAction   `json:"action"`
	PositionSeconds   float64           `json:"position_seconds"`
	ExecuteAt         string            `json:"execute_at"`
	IssuedAt          string            `json:"issued_at"`
	PlaybackState     RoomPlaybackState `json:"playback_state"`
}

// Suggestion represents a content suggestion in a vote-mode room.
type Suggestion struct {
	ID                 string    `json:"id"`
	RoomID             string    `json:"room_id"`
	SuggesterUserID    int       `json:"suggester_user_id"`
	SuggesterProfileID string    `json:"suggester_profile_id"`
	ContentID          string    `json:"content_id"`
	ContentType        string    `json:"content_type"`
	Title              string    `json:"title"`
	Subtitle           string    `json:"subtitle"`
	PosterURL          string    `json:"poster_url"`
	Note               string    `json:"note"`
	VoteCount          int       `json:"vote_count"`
	VotedByMe          bool      `json:"voted_by_me"`
	CreatedAt          time.Time `json:"created_at"`
}

type CreateSuggestionInput struct {
	ContentID   string
	ContentType string
	Title       string
	Subtitle    string
	PosterURL   string
	Note        string
}

// SuggestionStore provides persistence for room suggestions and votes.
type SuggestionStore interface {
	ListSuggestionsPage(context.Context, string, int, string, int, *SuggestionPosition) ([]Suggestion, bool, error)
	CreateSuggestion(ctx context.Context, s Suggestion) (*Suggestion, error)
	GetSuggestion(ctx context.Context, id string) (*Suggestion, error)
	ListSuggestions(ctx context.Context, roomID string, voterUserID int, voterProfileID string) ([]Suggestion, error)
	DeleteSuggestion(ctx context.Context, id string) error
	AddVote(ctx context.Context, suggestionID string, voterUserID int, voterProfileID string) error
	RemoveVote(ctx context.Context, suggestionID string, voterUserID int, voterProfileID string) error
}

// WithoutSessionPowers is the snapshot for a session another app's key
// opened: a member is the account and profile, so the snapshot can describe
// the powers of that profile's seat (the host's controls, the guest
// play/pause policy, the host's invite link), which such a session is refused
// on the socket and at the gate. It names none of them. SelfRole stays: it
// names the profile's seat, not what this session may do.
func (s Snapshot) WithoutSessionPowers() Snapshot {
	s.SelfCanControlTransport = false
	s.SelfCanSeek = false
	s.ResumePositionSeconds = 0
	s.SelfCanManageRoom = false
	s.InvitePath = ""
	return s
}
