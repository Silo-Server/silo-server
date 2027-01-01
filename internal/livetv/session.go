package livetv

import (
	"context"
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// Times of a session's life.
const (
	// HeartbeatInterval is how often a player reports that it is watching.
	HeartbeatInterval = 15 * time.Second
	// SessionExpiry is how long a session lives without a heartbeat or a
	// media fetch.
	SessionExpiry = 45 * time.Second
	// MaxIDBytes bounds the ids a client sends.
	MaxIDBytes = 128
	// StartAnswer bounds how long a start request waits for its channel. A
	// channel that takes longer is answered as starting, and goes on.
	StartAnswer = 2500 * time.Millisecond
	// MaxSettleWait bounds how long a read of a session that is starting waits
	// for it (Sessions.Settled).
	MaxSettleWait = 10 * time.Second
	// PausedExpiry is how long a session with no rewind window may stay
	// paused. One with a window may stay paused as long as the window.
	PausedExpiry = 30 * time.Minute
)

// SessionState is the state of a viewer's session.
type SessionState string

const (
	// SessionStarting: the channel's ingest is not ready; the master
	// playlist answers 503 with Retry-After until it is.
	SessionStarting SessionState = "starting"
	SessionReady    SessionState = "ready"
	// SessionReconnecting: the upstream dropped and is being redialed; the
	// playlist stops growing and the player stalls at the live edge.
	SessionReconnecting SessionState = "reconnecting"
	SessionEnded        SessionState = "ended"
)

// EndReason says why a session ended.
type EndReason string

const (
	EndStopped       EndReason = "stopped"
	EndExpired       EndReason = "expired"
	EndReplaced      EndReason = "replaced"
	EndAccessChanged EndReason = "access_changed"
	EndProfileChange EndReason = "profile_changed"
	EndSignedOut     EndReason = "signed_out"
	EndSourceChanged EndReason = "source_changed"
	EndUpstreamLost  EndReason = "upstream_lost"
	EndIngestEnded   EndReason = "ingest_ended"
	EndUnsupported   EndReason = "unsupported_source"
	EndServerStopped EndReason = "server_stopping"
	// EndStoppedByAdmin: an administrator stopped the channel's stream.
	EndStoppedByAdmin EndReason = "stopped_by_admin"
	// EndOutranked: its source was full, and the connection went to a stream that
	// ranks above every viewer of the channel (Standing).
	EndOutranked EndReason = "outranked"
	// EndRepeatingClip: the stream failed while its source looked to be
	// sending a short clip in a loop (ErrRepeatingClip).
	EndRepeatingClip EndReason = "repeating_clip"
	// EndRefused is a session that never started: its start was refused
	// after the attempt was reserved (Session.Refusal). The record answers a
	// repeat of the attempt, and a player that was told it was starting. A
	// player sees Refusal.EndReason in its place.
	EndRefused EndReason = "refused"
)

// Refusal is why a start was refused after its attempt was reserved, in a
// form a record can keep: a code, never an error's text. RefusalOf makes one
// from the error and Err gives the error back, so a repeat of the attempt is
// answered exactly what the first request was.
type Refusal string

const (
	RefusedLimitSource  Refusal = "limit_source"
	RefusedLimitServer  Refusal = "limit_server"
	RefusedLimitAccount Refusal = "limit_account"
	// RefusedNoLiveStreams is an account whose limit is 0 (LimitError.None).
	RefusedNoLiveStreams Refusal = "no_live_streams"
	// RefusedConversionOff and RefusedConversions are LimitConversionOff and
	// LimitConversions.
	RefusedConversionOff Refusal = "conversion_off"
	RefusedConversions   Refusal = "conversion_limit"
	RefusedUnsupported   Refusal = "unsupported_source"
	// RefusedPolicy is a start the playback policy denied (ErrNotAllowed).
	RefusedPolicy Refusal = "policy_denied"
	// RefusedTooLarge is a channel this server is too small to convert
	// (ErrTooLargeToConvert).
	RefusedTooLarge Refusal = "too_large_to_convert"
	// RefusedTooSlow is a channel this server did not convert as fast as it
	// comes (ErrConversionTooSlow).
	RefusedTooSlow Refusal = "conversion_too_slow"
	RefusedDenied  Refusal = "upstream_denied"
	// RefusedBlocked is a channel whose address the address rule forbids
	// (ErrBlockedAddress). It is final until an administrator changes the
	// source, so it is kept apart from a source that refused the request,
	// which may answer differently a moment later.
	RefusedBlocked      Refusal = "blocked_address"
	RefusedUnavailable  Refusal = "upstream_unavailable"
	RefusedCoordination Refusal = "coordination"
	RefusedOwner        Refusal = "owner_unreachable"
	// RefusedStopped is a start an administrator stopped (ErrStreamStopped).
	RefusedStopped Refusal = "stopped_by_admin"
	// RefusedRepeatingClip is a start whose source sent a repeating clip
	// (ErrRepeatingClip).
	RefusedRepeatingClip Refusal = "repeating_clip"
)

// RefusalOf is the refusal an error of Start's later steps is recorded as.
// An error it does not know is recorded as RefusedUnavailable: a repeat is
// told to try again later, which is true of anything unforeseen.
func RefusalOf(err error) Refusal {
	if limit, ok := errors.AsType[*LimitError](err); ok {
		switch limit.Scope {
		case LimitSource:
			return RefusedLimitSource
		case LimitAccount:
			if limit.None {
				return RefusedNoLiveStreams
			}
			return RefusedLimitAccount
		case LimitConversionOff:
			return RefusedConversionOff
		case LimitConversions:
			return RefusedConversions
		default:
			return RefusedLimitServer
		}
	}
	switch {
	case errors.Is(err, ErrNotAllowed):
		return RefusedPolicy
	// Too large to convert is ErrUnsupportedSource too: asked first.
	case errors.Is(err, ErrTooLargeToConvert):
		return RefusedTooLarge
	case errors.Is(err, ErrConversionTooSlow):
		return RefusedTooSlow
	case errors.Is(err, ErrUnsupportedSource):
		return RefusedUnsupported
	// A blocked address is ErrUpstreamDenied too: asked first.
	case errors.Is(err, ErrBlockedAddress):
		return RefusedBlocked
	case errors.Is(err, ErrUpstreamDenied):
		return RefusedDenied
	case errors.Is(err, ErrCoordination):
		return RefusedCoordination
	case errors.Is(err, ErrOwnerUnreachable):
		return RefusedOwner
	case errors.Is(err, ErrStreamStopped):
		return RefusedStopped
	// A repeating clip is ErrUpstreamUnavailable too: asked before the
	// fallback.
	case errors.Is(err, ErrRepeatingClip):
		return RefusedRepeatingClip
	}
	return RefusedUnavailable
}

// Err is the error a refusal stands for.
func (r Refusal) Err() error {
	switch r {
	case RefusedLimitSource:
		return &LimitError{Scope: LimitSource}
	case RefusedLimitServer:
		return &LimitError{Scope: LimitServer}
	case RefusedLimitAccount:
		return &LimitError{Scope: LimitAccount}
	case RefusedNoLiveStreams:
		return &LimitError{Scope: LimitAccount, None: true}
	case RefusedConversionOff:
		return &LimitError{Scope: LimitConversionOff}
	case RefusedConversions:
		return &LimitError{Scope: LimitConversions}
	case RefusedPolicy:
		return ErrNotAllowed
	case RefusedUnsupported:
		return ErrUnsupportedSource
	case RefusedTooLarge:
		return ErrTooLargeToConvert
	case RefusedTooSlow:
		return ErrConversionTooSlow
	case RefusedBlocked:
		return ErrBlockedAddress
	case RefusedDenied:
		return ErrUpstreamDenied
	case RefusedCoordination:
		return ErrCoordination
	case RefusedOwner:
		return ErrOwnerUnreachable
	case RefusedStopped:
		return ErrStreamStopped
	case RefusedRepeatingClip:
		return ErrRepeatingClip
	}
	return ErrUpstreamUnavailable
}

// EndReason is what a player that was told its session was starting reads
// as the end of it: the reason it already knows that calls for the same
// behavior. The refusal itself goes with it.
func (r Refusal) EndReason() EndReason {
	switch r {
	// Conversion that is off is final for this viewer, as a stream nobody
	// can play is: a player must not start the channel again by itself.
	case RefusedUnsupported, RefusedTooLarge, RefusedBlocked, RefusedConversionOff:
		return EndUnsupported
	case RefusedPolicy:
		return EndAccessChanged
	case RefusedStopped:
		return EndStoppedByAdmin
	case RefusedRepeatingClip:
		return EndRepeatingClip
	case RefusedCoordination, RefusedOwner:
		return EndServerStopped
	case RefusedLimitSource, RefusedLimitServer, RefusedLimitAccount, RefusedNoLiveStreams, RefusedConversions, RefusedTooSlow:
		return EndIngestEnded
	}
	return EndUpstreamLost
}

// Retry keeps a refusal's deadline, including the reason for a channel
// rest. A repeat waits only the time still remaining.
type Retry struct {
	At   time.Time
	Rest RestReason
}

// Viewer is who a session belongs to: the profile, the login session it was
// started under, and the player that holds it.
type Viewer struct {
	Scope access.Scope
	// LoginSessionID is the login session; ending it ends the live session.
	LoginSessionID string
	// APIKeyID is the API key the session was started with, when it was
	// started with one and so has no login session; 0 otherwise. Deleting
	// the key ends the live session (Credentials). A session has one of the
	// two: one with neither has no credential that can be checked, and
	// delivery refuses it.
	APIKeyID int64
	// PlayerInstanceID names one player on one device, chosen by the client
	// and kept for the player's life. A player has one session: a new one
	// ends the others of the same player, and never another player's.
	PlayerInstanceID string
	// Client is what the player said of itself when the session started.
	Client ClientInfo
}

// StartRequest asks for a session on a channel.
type StartRequest struct {
	Viewer    Viewer
	ChannelID string
	// InstallationID is the server installation the client believes it is
	// talking to, checked as playback checks it.
	InstallationID string
	// AttemptID makes the request idempotent: a repeat with the same
	// attempt, viewer and channel answers the session the first one made
	// and takes no second slot. An attempt is spent by its first use, for
	// as long as its record lives: a repeat of one that was refused answers
	// the same refusal, and a repeat of one whose session has since ended
	// answers that ended session. A client that wants to try again makes a
	// new attempt id. A repeat that differs in channel or replaced session
	// is ErrAttemptReused.
	AttemptID string
	// ReplaceSessionID is the session the same player shows, ended by this
	// request (Hub.Join says in which order). Sessions says what ends when
	// the request names another, or none.
	ReplaceSessionID string
	// MaxTimeshift asks for a shorter window than the profile is allowed;
	// 0 asks for all of it. LiveEdgeOnly asks for no window at all, which is
	// what a request for a window of zero seconds means.
	MaxTimeshift time.Duration
	LiveEdgeOnly bool
	Capabilities ClientCapabilities
	// Buffer is how much further from live than the channel's own start
	// position the viewer wants to play (StartDelay.Extra); 0 for none.
	Buffer time.Duration
}

// Session is one viewer's attachment to a live channel.
type Session struct {
	ID        string
	Viewer    Viewer
	ChannelID string
	SourceID  string
	AttemptID string
	State     SessionState
	// EndReason is set once State is SessionEnded.
	EndReason EndReason
	IngestID  string
	// MasterPath is the path of the session's master playlist, grant
	// included (MasterPath). It is a bearer address: see Secret.
	MasterPath Secret
	// Timeshift is how far behind live this session may seek: the smallest
	// of the server's window, the profile's, and what the client asked for.
	Timeshift time.Duration
	// Delay is where its player starts, kept for the session's life: a
	// player's hold-back may not change.
	Delay StartDelay
	// Quick is a session whose player takes parts of segments, and was begun as
	// soon as there was one (QuickRendition). InParts is one that was given them:
	// a channel packaged elsewhere has none, nor has one passed on as H.265.
	Quick, InParts bool
	// Stalls is what its player last said of its picture; nil from one that
	// does not count.
	Stalls *Stalls
	// WindowStart and LiveEdge bound what the session can play now; zero
	// until the first segment exists.
	WindowStart, LiveEdge time.Time
	// StartOffset is how far behind live the session's playlist tells a
	// player to begin (Playlist.StartOffset); 0 when it does not say.
	StartOffset time.Duration
	// ProgramID is the program on air, when the guide has one the profile
	// may see.
	ProgramID string
	Inventory Inventory
	// AccessRevision is the profile's access revision the session was
	// admitted under; a fetch under another ends it.
	AccessRevision string
	// ReleasedFirst reports that starting this session ended the replaced
	// one's ingest before this channel was claimed.
	ReleasedFirst bool
	// ReplacedSessionID is the session this one's request named, kept so a
	// repeat of the attempt can be told from a reuse of its id.
	ReplacedSessionID string
	// Replaces is the session its player showed when this one started, named
	// by the request or not. It ends once the player has this one.
	Replaces string
	// Refusal is set with EndRefused: why the start was refused.
	Refusal Refusal
	Retry   Retry
	// ChargedTranscode marks the session whose join started a transcoding
	// rendition. Its account is charged one transcode for as long as this
	// session lives. When it ends the charge ends, and passes only to the
	// session that takes over from it, the same player starting the channel
	// again, not to another viewer of the rendition.
	ChargedTranscode bool
	// Paused is what the player last said, and PausedAt when it first said
	// so; zero while it plays (PausedTooLong).
	Paused   bool
	PausedAt time.Time
	// WatchingSince is when its player began to watch live, kept as it changes
	// channel. An account's oldest players hold its reserved streams.
	WatchingSince time.Time
	CreatedAt     time.Time
	// ReadyAt is when the channel was ready for this session: what it
	// watched counts from here. Zero for one that never got that far.
	ReadyAt time.Time
	// Seen is set once the player fetched from the ready session or sent it
	// a heartbeat. A session never seen is one its player may not know of.
	Seen      bool
	ExpiresAt time.Time
	// Direct is set once the session is ready, for one that is given the stream
	// as it came (StreamPath) and has no playlist. It never changes.
	Direct bool
	// NotGivenHEVC is why its player was not given the channel's H.265 as it
	// came (ReasonNotGivenHEVC's value); "" when it was, or there is none.
	NotGivenHEVC string
	// Playback is the newest report of the session's playback the service
	// read; nil before the ingest has a rendition.
	Playback *PlaybackReport
	// Watch is what the session watched, from heartbeats and media fetches.
	Watch WatchLog
	// EndedAt is when the session ended; zero while it lives.
	EndedAt time.Time
	// ProfileName, ProgramTitle, ChannelName, ChannelNumber, ChannelColor and
	// ChannelLogoURL are filled by the admin stream list only, for its
	// display. ChannelLogoURL is signed and short-lived, as a viewer's
	// channel list gives it; empty when the channel has no logo.
	ProfileName, ProgramTitle, ChannelName, ChannelNumber string
	ChannelColor, ChannelLogoURL                          string
}

// PausedTooLong reports a session paused for longer than its rewind window,
// or than PausedExpiry when it has none: what it paused on is gone, and it
// holds a stream of its source for nobody.
func (s Session) PausedTooLong(now time.Time) bool {
	limit := s.Timeshift
	if limit <= 0 {
		limit = PausedExpiry
	}
	return s.Paused && !s.PausedAt.IsZero() && now.Sub(s.PausedAt) > limit
}

// LiveAccess is what the lineup's access rules say of one profile and one
// live channel at one instant. internal/tv decides it; this package asks.
type LiveAccess struct {
	// SourceID is the channel's source. A channel outside the profile's
	// projection, or not a live channel, is ErrNotFound instead.
	SourceID string
	// Timeshift is the window the profile is allowed: 0 for a child profile
	// and for one with a maturity limit, whatever the server allows.
	Timeshift time.Duration
	// ProgramID is the program on air, when the profile may see one.
	ProgramID string
	// Until is when the answer must be asked again: the end of the program
	// on air for a profile whose access depends on programs' ratings.
	Until time.Time
	// AccessRevision changes whenever what the profile may watch changes.
	AccessRevision string
	// NoStreams says that the account may have no live stream. A start is
	// refused by AccountLimits, which says why, and a session that runs ends.
	NoStreams bool
}

// Access asks the lineup whether a profile may watch a live channel now. A
// channel the profile may not watch now (its program's rating, a missing
// grant) is ErrNotFound: the same answer as a channel that does not exist.
type Access interface {
	LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time) (LiveAccess, error)
}

// AccountCounts is what an account has running: its streams, and the video
// transcodes it is charged for.
type AccountCounts struct{ Streams, Transcodes int }

// AccountLimits counts a new live session against the account's stream
// limit, with the account's playback sessions, and a transcoding rendition
// against that and its transcode limit. Over the first is a *LimitError with
// LimitAccount, over the second one with LimitConversions, and an account
// that may not transcode at all is one with LimitConversionOff. Within the
// limits the server's playback policy decides, and a denial is
// ErrNotAllowed.
//
// live are the account's live sessions, counted on the lease holder,
// excluding the new session and its replacement. remote is library playback
// on the other servers, which only counts toward the total. Limits adds
// local library playback. A shared transcoding rendition is charged once, to
// the account whose join started it. The session service serializes the count
// and admission with the other servers.
type AccountLimits interface {
	AdmitStream(ctx context.Context, userID int, live, remote AccountCounts) error
	AdmitTranscode(ctx context.Context, userID int, live, remote AccountCounts) error
}

// Sessions is the viewer's side of the live core: what the session routes
// call. Every method takes the viewer and answers ErrNotFound for a session
// that is not that viewer's profile's.
//
// Start, in this order:
//
//  1. Installation check.
//  2. Access: may the profile watch the channel now.
//  3. Reserve: SessionStore.Create stores the session, in state starting,
//     under its attempt. This is first among the steps that take anything,
//     because it is the one that is atomic: of two requests with one attempt
//     that arrive together (a retry after a timeout), exactly one creates,
//     and the other is answered the first one's session and does nothing
//     more. A stored attempt whose channel or replaced session differs is
//     ErrAttemptReused.
//  4. Check Parts.Playability for a new attempt and refuse a marked
//     channel before dialing. Then AccountLimits.AdmitStream.
//  5. Hub.Join, under the reserved session's id.
//  6. AccountLimits.AdmitTranscode, when the join started a transcode.
//  7. The session is touched with its ingest, rendition and state.
//
// Start answers within StartAnswer. A start that is not done by then goes
// on without its request, and Start answers the session as it is, starting.
// Its player reads it (Get) until it is ready or has ended; one that was
// refused has EndRefused and Refusal.
//
// A player shows one picture and has one start on its way. Once an attempt is
// reserved, every other session of the same player ends with EndReplaced and
// lets go of its stream at once, named or not, except the one it shows: the
// one it played (Seen), or, when it has played none, the ready one the
// request names. One on the same channel is let go only when the new session
// has its place on the ingest, so a second try does not dial the source
// again.
//
// The session shown ends with EndReplaced when the new one is ready
// (Session.Replaces). When nobody was there to be told that, because the
// start had been answered as starting or its request had gone, it ends when
// the player comes for the new one: a fetch, a heartbeat or a repeat of the
// attempt. Until then its viewer may have gone back to it. A new session
// nobody comes for expires (Hub), and the one shown plays on. So it does
// when the start is refused.
//
// A failure at 4, 5 or 6 gives back what the request took (at 6 it leaves
// the hub) and marks the reserved record refused (SessionStore.Refuse), so
// nothing it took outlives the request and a repeat of the attempt, which
// finds the record at step 3, is answered the same error
// (Session.Refusal.Err) and takes nothing either. The grant is made from the
// session's id before step 3, so the stored session already has its master
// path.
//
// The service also reaps: see Reap.
type Sessions interface {
	Start(ctx context.Context, req StartRequest) (Session, error)
	Get(ctx context.Context, viewer Viewer, id string) (Session, error)
	// Settled is Get once the session's start has come to something, or after
	// wait, MaxSettleWait at most: a player that was told its session is
	// starting then learns of it at once, and need not ask again and again.
	Settled(ctx context.Context, viewer Viewer, id string, wait time.Duration) (Session, error)
	// Heartbeat extends the session and answers its current state. A
	// session that ended answers ErrSessionEnded once, with its reason
	// readable through Get until the record expires.
	Heartbeat(ctx context.Context, viewer Viewer, id string, beat Beat) (Session, error)
	// Stop ends the session, and a start still on its way with it. Stopping
	// one that is gone is not an error.
	Stop(ctx context.Context, viewer Viewer, id string) error
	// Release is Stop for a player that goes to another channel: the source's
	// connection is not kept for a while when nobody else watches.
	Release(ctx context.Context, viewer Viewer, id string) error
	// EndFor ends every session a filter matches: a profile switched away
	// from on one player, a login session that ended, a channel whose source
	// changed. It reports how many it ended.
	EndFor(ctx context.Context, filter SessionFilter, reason EndReason) (int, error)
	// TakeOver ends the session that a ready one replaces, now that its
	// player is known to have the ready one. It ends nothing when the ready
	// one has ended itself, overtaken by a newer start: the player still
	// shows the old one.
	TakeOver(ctx context.Context, session Session)
	// List is the admin stream list's sessions.
	List(ctx context.Context) ([]Session, error)
	// Reap detaches from the hub every attached session whose record is
	// gone, expired or ended: a player that died sends no stop, its record
	// expires by itself, and without this its channel would keep its viewer,
	// its ingest and its slot of the source for good. It reports how many it
	// detached. The service runs it every ReapInterval for as long as it is
	// started; a record is checked through SessionStore.Get, so the same
	// reaper works whatever keeps the records.
	Reap(ctx context.Context) (int, error)
}

// ReapInterval is how often expired sessions are detached from the hub. With
// SessionExpiry it bounds how long a dead player holds a stream: a minute.
const ReapInterval = 15 * time.Second

// SessionFilter selects sessions; every set member must match.
type SessionFilter struct {
	ID               string
	UserID           int
	ProfileID        string
	LoginSessionID   string
	PlayerInstanceID string
	ChannelID        string
}

// SessionStore keeps records in the memory of the API server holding the
// live TV lease. Peers forward requests there. Records expire by themselves.
type SessionStore interface {
	// Create stores a new session unless a record exists for the same
	// viewer profile, player and attempt, in which case it returns that one
	// and created false. A record counts whatever its state, ended and
	// refused included, until it expires. The check and the write are one
	// step.
	Create(ctx context.Context, session Session) (stored Session, created bool, err error)
	Get(ctx context.Context, id string) (Session, error)
	// Touch extends a live session to expiresAt and applies change to it; a
	// zero expiresAt keeps the expiry the record holds, or an earlier one
	// that change sets.
	Touch(ctx context.Context, id string, expiresAt time.Time, change func(*Session)) (Session, error)
	// End marks a session ended with reason and keeps the record for
	// SessionExpiry, so its player learns why.
	End(ctx context.Context, id string, reason EndReason) error
	// EndOnce is End that reports whether this call ended the session, so that
	// an end is told once however many paths race to it. With expected set it
	// ends only a session that still expires then.
	EndOnce(id string, reason EndReason, expected time.Time) bool
	// EndReplaced ends session id with EndReplaced if session by, which takes
	// its place, has not ended itself. The check and the end are one step.
	EndReplaced(ctx context.Context, id, by string) (ended bool, err error)
	// Refuse ends a reserved session that never started, with EndRefused
	// and why, and keeps the record for SessionExpiry.
	Refuse(ctx context.Context, id string, refusal Refusal, retry Retry) error
	List(ctx context.Context, filter SessionFilter) ([]Session, error)
	// Settle ends every session past its expiry now, and answers those that
	// expired since it was last called.
	Settle() []Session
	// CountAccount counts an account's live streams, one for each player with
	// a session that has not ended, and the transcodes it is charged for. A
	// player that changes channel holds two sessions for a while.
	CountAccount(ctx context.Context, userID int) (streams, transcodes int, err error)
}
