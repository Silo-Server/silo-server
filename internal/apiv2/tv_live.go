package apiv2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// liveDomain names live channels in problem details.
const liveDomain = "live TV channels"

// TVLiveService is the viewer's side of live channels: one profile's live
// sessions. It fills the request's viewer from the scope and the login
// session, and answers livetv's errors. It is nil in a build or a
// deployment without the live core, and every live route then answers 501.
type TVLiveService interface {
	StartTVLiveSession(ctx context.Context, scope access.Scope, req livetv.StartRequest) (livetv.Session, error)
	// TVLiveSession answers a session as it is, or, while it is starting, once
	// it no longer is or after wait.
	TVLiveSession(ctx context.Context, scope access.Scope, id string, wait time.Duration) (livetv.Session, error)
	HeartbeatTVLiveSession(ctx context.Context, scope access.Scope, id string, beat livetv.Beat) (livetv.Session, error)
	StopTVLiveSession(ctx context.Context, scope access.Scope, id string, release bool) error
}

// TVClientCapabilities are what the player can take beyond the common
// denominator every client plays: H.264 8-bit video and AAC-LC stereo audio
// in HLS with transport stream segments. A player that takes HEVC is given an
// HEVC channel as it came, in fragmented MP4 segments, when it fits the limits
// here; any other session gets the common denominator.
type TVClientCapabilities struct {
	VideoCodecs   []string              `json:"video_codecs,omitempty" maxItems:"8" enum:"hevc" doc:"Video the player also decodes. Declare hevc only when this player, on this device, plays HEVC Main and Main 10 in HLS with fragmented MP4 segments (hvc1), and only to a server whose TV capability says live_hevc. dynamic_ranges says whether HDR is among it"`
	DynamicRanges []string              `json:"dynamic_ranges,omitempty" maxItems:"8" maxLength:"32" doc:"HDR video the player shows, or brings down to SDR itself, on the output it plays to now: hdr10, hlg. Absent or empty for SDR alone: an HEVC channel in HDR is then converted to SDR for it. A value the server does not know is ignored, never refused. A server whose TV capability does not say live_hevc refuses this member. Do not declare a range the player cannot open: AVPlayer refuses one its output does not have. When the output changes, start the channel again with what it shows then"`
	MaxWidth      int                   `json:"max_width,omitempty" minimum:"0" maximum:"7680" doc:"Widest video the player takes; 0 or absent for no limit. A wider HEVC channel is converted for it"`
	MaxHeight     int                   `json:"max_height,omitempty" minimum:"0" maximum:"4320"`
	MaxBitrate    int64                 `json:"max_bitrate,omitempty" minimum:"0" maximum:"200000000" doc:"Most bits a second the player or its connection takes; 0 or absent for no limit. An HEVC channel measured above it is converted for it"`
	Direct        *TVDirectCapabilities `json:"direct,omitempty" doc:"What the player takes in the source's own transport stream. A channel that fits is given as it came, with delivery direct. Only for a server whose TV capability says live_direct: an older one refuses this member. Leave it out while the player needs what only the playlists give, such as video over AirPlay"`
	QuickStart    bool                  `json:"quick_start,omitempty" doc:"Declare true when the player supports low-latency HLS parts (EXT-X-PART) and blocking playlist reloads (CAN-BLOCK-RELOAD). The session becomes ready on the first part instead of waiting for whole segments, so the player starts with little buffered and must hold the first picture briefly or play slightly slower until it builds buffer. Passed-on HEVC channels, channels packaged on another node, and sessions with a delay from live or extra buffer serve whole segments only, with quick_start false on the session. direct comes first when both are declared: a session whose delivery is direct has quick_start false too. A server without the live_quick_start capability refuses this field with 422 validation_failed"`
}

// TVDirectCapabilities are what a player takes in a continuous MPEG transport
// stream over HTTP. The lists are open: a value the server does not know is
// ignored.
type TVDirectCapabilities struct {
	VideoCodecs   []string `json:"video_codecs,omitempty" maxItems:"16" maxLength:"32" doc:"h264 (8-bit 4:2:0, any profile with those), hevc (Main and Main 10) and mpeg2video. HDR is given only for a range in this object's dynamic_ranges. max_width and max_height apply as well. A player with a max_bitrate is never given a channel as it came"`
	AudioCodecs   []string `json:"audio_codecs,omitempty" maxItems:"16" maxLength:"32" doc:"aac (ADTS, LC or HE, any number of channels), aac_latm, ac3, eac3, mp2. The player plays the first video and the first audio of the program map"`
	DynamicRanges []string `json:"dynamic_ranges,omitempty" maxItems:"8" maxLength:"32" doc:"HDR the player shows in this form on the output it plays to now: hdr10, hlg. Absent or empty for SDR alone, whatever it shows in playlists"`
	Interlaced    bool     `json:"interlaced,omitempty" doc:"Whether it deinterlaces h264 and mpeg2video. Interlaced hevc is never given as it came"`
}

// TVLiveSessionStart asks for a session on a live channel.
type TVLiveSessionStart struct {
	InstallationID            string               `json:"installation_id" minLength:"1" maxLength:"128" doc:"The server installation the client believes it is talking to, as startPlayback takes it. A mismatch answers 409 installation_changed"`
	PlayerInstanceID          string               `json:"player_instance_id" minLength:"1" maxLength:"128" doc:"An id the client makes for one player on one device and keeps for the player's life. A player has one session: a new one ends the player's others, named in replace_session_id or not, and never another player's. Two players that show a picture at once, such as two browser tabs, need an id each"`
	AttemptID                 string               `json:"attempt_id" minLength:"1" maxLength:"128" doc:"An id the client makes for this attempt. A repeat with the same attempt answers the session the first one made and takes no second slot, so a lost response is safe to retry. To try again after a refusal or an ended session, send a new one"`
	ReplaceSessionID          ID                   `json:"replace_session_id,omitempty" doc:"The session the player shows, on another channel, which this request ends: a channel switch. Until the new one is ready, and when it is refused, that session goes on, unless its channel had to be given up before the new one could be opened, as when both are of one playlist source and nobody else watches it: then it has ended with replaced by the time the new one opens, whether that succeeds or not. After a refusal, read the old session"`
	MaxTimeshiftWindowSeconds *int                 `json:"max_timeshift_window_seconds,omitempty" minimum:"0" maximum:"3600" doc:"Ask for a shorter window than the profile is allowed, which keeps the playlist small on a device with little memory. Absent asks for all of it; 0 asks for the live edge only"`
	ClientCapabilities        TVClientCapabilities `json:"client_capabilities"`
}

// TVLiveInventory is what the player may offer controls for. A session has
// one quality and the stream's primary audio, so a player shows no picker
// for either, and hides any control this does not list.
type TVLiveInventory struct {
	Captions []string `json:"captions" doc:"In-band caption services the playlist declares, such as CC1 or SERVICE1; empty, never null"`
}

// TVLiveSessionRefusal is why a start was refused after it was answered as
// starting: the problem startTVLiveSession would have answered.
type TVLiveSessionRefusal struct {
	Type              string `json:"type" doc:"The slug that ends the problem's type: dependency_unavailable, permission_denied, tv_stream_limit_reached, tv_unsupported_source, tv_source_refused or tv_stream_stopped" example:"tv_stream_limit_reached"`
	Code              string `json:"code,omitempty" doc:"The problem's errors[0].code, when it has one: a stream limit's code, or repeating_clip" example:"conversion_off"`
	RetryAfterSeconds *int   `json:"retry_after_seconds,omitempty" minimum:"0" doc:"What is left of the problem's Retry-After. Absent when the refusal is final"`
}

// TVLiveSession is one viewer's session on a live channel.
type TVLiveSession struct {
	ID                       ID                     `json:"id"`
	ChannelID                ID                     `json:"channel_id"`
	Mode                     string                 `json:"mode" enum:"live"`
	State                    string                 `json:"state" enum:"starting,ready,reconnecting,ended" doc:"starting: the channel is being opened; read the session every second or so until it is ready or ended. The master playlist answers 503 with Retry-After until then. reconnecting: the source dropped and is being redialed; the playlist stops growing. ended: see end_reason"`
	EndReason                string                 `json:"end_reason,omitempty" enum:"stopped,expired,replaced,access_changed,profile_changed,signed_out,source_changed,upstream_lost,ingest_ended,unsupported_source,server_stopping,stopped_by_admin,repeating_clip,outranked" doc:"Present when state is ended. After ingest_ended, upstream_lost or server_stopping a client may ask for a new session; after the others it shows why. stopped_by_admin: an administrator stopped the channel's stream; the viewer may start it again by hand, but a client does not on its own. outranked: the channel's source was full and its connection went to a stream that ranks above every viewer of this one (reserved before conditional, then the higher live stream priority); the viewer may start the channel again by hand, but a client does not on its own. repeating_clip: the channel's stream failed while its source looked to be sending a short clip in a loop, which usually means the account behind it has expired or is at its connection limit (a stream that keeps playing is never ended for this); the channel rests a while, and a client does not start it again on its own. expired: the player sent no heartbeat and fetched no media for 45 seconds, or stayed paused longer than the session's window reaches back (30 minutes with no window). A client shows a reason it does not know as the stream having ended"`
	Refusal                  *TVLiveSessionRefusal  `json:"refusal,omitempty" doc:"Present on an ended session whose start was refused after startTVLiveSession answered it as starting: the problem that call would have answered. Handle it as that problem. Absent on a session that ended in any other way"`
	ExpiresAt                Instant                `json:"expires_at" doc:"When the session expires unless a heartbeat or a media fetch extends it"`
	HeartbeatIntervalSeconds int                    `json:"heartbeat_interval_seconds" doc:"How often to send heartbeatTVLiveSession" example:"15"`
	MasterURL                string                 `json:"master_url" format:"uri-reference" doc:"The session's HLS master playlist. The path carries the session's grant, so the player needs no header and every address in the playlists is relative to it. Start where the playlist says (EXT-X-START, or the hold-back it gives) and set no distance from live of your own: the server measures how evenly the source sends. It is a bearer address: never log it. Empty once the session has ended"`
	Delivery                 string                 `json:"delivery,omitempty" enum:"hls,direct" doc:"What the session was given, once it is ready. It never changes: a channel that stops fitting it ends the session as source_changed, and the next start is given another. hls: play master_url. direct: play stream_url, and master_url is empty. Absent from a server without live_direct, which means hls"`
	StreamURL                string                 `json:"stream_url,omitempty" format:"uri-reference" doc:"With delivery direct, the channel's MPEG transport stream as its source sends it. The path carries the session's grant, as master_url's does. See getTVLiveStream"`
	TimeshiftWindowSeconds   int                    `json:"timeshift_window_seconds" minimum:"0" doc:"How far behind live this session may seek: the smallest of the server's window, the profile's, and what was asked for. 0 means the live edge only"`
	WindowStart              *Instant               `json:"window_start,omitempty" doc:"The earliest instant the session can play now. Absent until the first segment exists"`
	LiveOffsetSeconds        *int                   `json:"live_offset_seconds,omitempty" minimum:"1" doc:"How many seconds behind live to start: the number the playlist gives in EXT-X-START, rounded up to whole seconds, on a source that sends unevenly and for a viewer who asked for extra buffer (the tv.live_buffer_seconds setting, which the server applies when a session starts). Only for a player that sets its own start position and so overrides the playlist; every other player follows the playlist and ignores this. Read it once state is ready, before loading the playlist. Absent when the source sends evenly with no extra buffer, except for a quick_start session joining in a channel's first seconds, which may start back at the channel's first keyframe"`
	QuickStart               bool                   `json:"quick_start" required:"false" doc:"Whether this session serves low-latency HLS playlists in parts as requested by client_capabilities.quick_start: the first segment is short, subsequent segments are listed in parts as they are written, and playlist requests can be held (RFC 8216bis, 6.2.5.2). False when quick_start was not requested or the session serves whole segments only"`
	Inventory                TVLiveInventory        `json:"inventory"`
	Playback                 *TVLiveSessionPlayback `json:"playback,omitempty" doc:"What the server does with the channel's stream and why, and how it has run for this session: for the player's playback information. Absent until the channel has a rendition. For display; a client decides nothing from it"`
}

// TVLiveHeartbeat says the player is still watching.
type TVLiveHeartbeat struct {
	IsPaused   bool `json:"is_paused" doc:"Whether the player is paused. A paused session still holds its place and its stream, until it has been paused longer than its window reaches back, or for 30 minutes with no window: it then ends as expired"`
	StallCount *int `json:"stall_count,omitempty" minimum:"0" maximum:"100000" doc:"How often the picture stopped to wait for more video since the session began, in all: not since the last heartbeat. Starting a channel, a pause and the viewer's own seek are none. Send it, and stalled_ms, only to a server whose TV capability says live_stall_reports: an older one refuses them"`
	StalledMS  *int `json:"stalled_ms,omitempty" minimum:"0" maximum:"86400000" doc:"How long it stood still for that since the session began, in all, in milliseconds"`
}

type TVLiveSessionStartInput struct {
	RawBody        []byte
	ChannelID      string `path:"channel_id" maxLength:"64" doc:"A live channel's id"`
	SiloClient     string `header:"X-Silo-Client" doc:"App name; shown to administrators with the session and kept in the live history" example:"Silo Web"`
	SiloVersion    string `header:"X-Silo-Client-Version" doc:"Version paired with X-Silo-Client" example:"1.0.0"`
	DeviceID       string `header:"X-Silo-Device-Id" doc:"The client's stable device identifier (first 128 characters)" example:"8d2f6a4e-3c1b-4e5f-9a7d-0b1c2d3e4f50"`
	DevicePlatform string `header:"X-Silo-Device-Platform" doc:"The client's platform (first 40 characters)" example:"web"`
	Body           TVLiveSessionStart
}
type TVLiveSessionInput struct {
	SessionID string `path:"session_id" maxLength:"128" doc:"A live session's id"`
}
type TVLiveSessionReadInput struct {
	SessionID   string `path:"session_id" maxLength:"128" doc:"A live session's id"`
	WaitSeconds int    `query:"wait_seconds" minimum:"0" maximum:"10" doc:"While the session is starting, hold the response for at most this many seconds until the session is ready or ended, instead of polling every second. Absent or 0 returns immediately. Send only when TV capabilities report live_quick_start; a server without it refuses this parameter with 422 validation_failed"`
}

type TVLiveStopInput struct {
	SessionID string `path:"session_id" maxLength:"128" doc:"A live session's id"`
	Release   bool   `query:"release" doc:"Also give the channel's connection to its source back at once when nobody else watches it, instead of keeping it a few seconds for a viewer who comes back. A player sends it when it goes to another channel, as soon as it knows, and starts that one after. Send it for a session whose delivery is direct, or to a server with live_direct: another refuses it with 422 and leaves the session running"`
}
type TVLiveHeartbeatInput struct {
	RawBody   []byte
	SessionID string `path:"session_id" maxLength:"128" doc:"A live session's id"`
	Body      TVLiveHeartbeat
}
type TVLiveSessionOutput struct {
	Body TVLiveSession
}
type TVLiveSessionCreatedOutput struct {
	Location string `header:"Location"`
	Body     TVLiveSession
}

func tvDirectOf(c *TVDirectCapabilities) *livetv.DirectCapabilities {
	if c == nil {
		return nil
	}
	return &livetv.DirectCapabilities{VideoCodecs: c.VideoCodecs, AudioCodecs: c.AudioCodecs, DynamicRanges: c.DynamicRanges, Interlaced: c.Interlaced}
}

func tvLiveSessionOf(s livetv.Session) TVLiveSession {
	out := TVLiveSession{
		ID: ID(s.ID), ChannelID: ID(s.ChannelID), Mode: "live", State: string(s.State), EndReason: string(s.EndReason),
		ExpiresAt: NewInstant(s.ExpiresAt), HeartbeatIntervalSeconds: int(livetv.HeartbeatInterval / time.Second),
		TimeshiftWindowSeconds: int(s.Timeshift / time.Second), QuickStart: s.InParts,
		Inventory: TVLiveInventory{Captions: NonNil(s.Inventory.Captions)},
	}
	if s.EndReason == livetv.EndRefused {
		out.EndReason, out.Refusal = string(s.Refusal.EndReason()), tvLiveRefusalOf(s, time.Now())
	}
	if s.State != livetv.SessionEnded {
		// The grant is this viewer's own: the one place its text is given.
		out.MasterURL = s.MasterPath.Reveal()
		switch {
		case s.Direct:
			out.Delivery, out.MasterURL, out.StreamURL = "direct", "", livetv.StreamPath(s.MasterPath).Reveal()
		case s.State != livetv.SessionStarting:
			out.Delivery = "hls"
		}
		// Rounded up: a player that begins later than told can begin where no keyframe is.
		if offset := int(math.Ceil(s.StartOffset.Seconds())); offset > 0 {
			out.LiveOffsetSeconds = &offset
		}
	}
	if !s.WindowStart.IsZero() {
		out.WindowStart = new(NewInstant(s.WindowStart))
	}
	out.Playback = tvLiveSessionPlaybackOf(s)
	return out
}

// tvLiveRefusalOf is the problem a refused start answers, for a player that
// was told its session was starting. What is left of a Retry-After counts
// from the refusal, and is 0 once it has passed.
func tvLiveRefusalOf(s livetv.Session, now time.Time) *TVLiveSessionRefusal {
	problem := liveProblem(s.Refusal.Err(), "TV channel")
	out := &TVLiveSessionRefusal{Type: path.Base(problem.Type)}
	if len(problem.Errors) > 0 {
		out.Code = problem.Errors[0].Code
	}
	wait, err := strconv.Atoi(problem.headers.Get("Retry-After"))
	if err != nil {
		return out
	}
	until := s.EndedAt.Add(time.Duration(wait) * time.Second)
	if !s.Retry.At.IsZero() {
		until = s.Retry.At
	}
	out.RetryAfterSeconds = new(int(math.Ceil(max(until.Sub(now), 0).Seconds())))
	return out
}

// liveProblem renders a live core error. No detail names a source, an
// address or another viewer.
func liveProblem(err error, what string) *Problem {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	if limit, ok := errors.AsType[*livetv.LimitError](err); ok {
		return NewProblem(TypeTVStreamLimitReached, "No stream is free for this channel right now.").
			WithErrors(ProblemError{Location: liveLimitLocation, Code: string(limit.Scope), Detail: liveLimitDetail[limit.Scope]})
	}
	if full, ok := errors.AsType[*livetv.SourceLimitError](err); ok {
		code, detail := liveSourceLimitCode, fmt.Sprintf("This server takes no more live sources: its limit is %d (max_live_sources in the TV settings).", full.Limit)
		if full.Guide {
			code, detail = guideSourceLimitCode, fmt.Sprintf("This server takes no more guide sources: its limit is %d (max_guide_sources in the TV settings).", full.Limit)
		}
		return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: locationBody, Code: code, Detail: detail})
	}
	if field, ok := errors.AsType[*livetv.FieldError](err); ok {
		return NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: locationBody + "." + field.Field, Code: codeInvalid, Detail: field.Detail})
	}
	switch {
	case errors.Is(err, livetv.ErrAttemptReused):
		return NewProblem(TypeIdempotencyConflict, "This attempt id was already used for another request; make a new one.")
	case errors.Is(err, livetv.ErrDeviceInUse):
		return NewProblem(TypeConflict, "Another source is already this tuner device.")
	case errors.Is(err, livetv.ErrServerStopping):
		return NewProblem(TypeDependencyUnavailable, "The channel could not be started on this server right now.").WithRetryAfter(1)
	case errors.Is(err, livetv.ErrNotAvailable):
		return CapabilityProblem(StateUnsupported, liveDomain)
	case errors.Is(err, livetv.ErrNotFound):
		return NewProblem(TypeNotFound, what+" not found.")
	case errors.Is(err, livetv.ErrStale):
		return StaleVersionProblem(EntityTag{})
	case errors.Is(err, livetv.ErrSessionEnded), errors.Is(err, livetv.ErrIngestEnded):
		return NewProblem(TypeTVSessionEnded, "The live session has ended.")
	case errors.Is(err, livetv.ErrInstallationChanged):
		return NewProblem(TypePlaybackInstallationChanged, "The server installation changed; sign in again.")
	case errors.Is(err, livetv.ErrNotAllowed):
		return NewProblem(TypePermissionDenied, "Playback is denied by server policy.")
	case errors.Is(err, livetv.ErrConversionTooSlow):
		return NewProblem(TypeTVStreamLimitReached, liveTooSlowDetail).
			WithErrors(ProblemError{Location: liveLimitLocation, Code: liveTooSlowCode, Detail: liveTooSlowDetail}).
			WithRetryAfter(liveRetryAfter(err, liveRestRetry))
	case errors.Is(err, livetv.ErrUnsupportedSource):
		return NewProblem(TypeTVUnsupportedSource, "This channel's stream is of a kind the server cannot play.")
	// A blocked address is ErrUpstreamDenied too, so it is asked first. It
	// is final: no Retry-After, and nothing of the address in the text.
	case errors.Is(err, livetv.ErrBlockedAddress):
		return NewProblem(TypeTVSourceRefused, "This server may not connect to this channel's source. An administrator needs to change the source before the channel can play.")
	case errors.Is(err, livetv.ErrStreamStopped):
		// Final for this start: a new one is the viewer's to make.
		return NewProblem(TypeTVStreamStopped, "An administrator stopped this channel's stream. Start it again to watch.")
	// A repeating clip is ErrUpstreamUnavailable too: asked first, it says
	// why in errors[0].
	case errors.Is(err, livetv.ErrRepeatingClip):
		return NewProblem(TypeDependencyUnavailable, liveRepeatingClipDetail).
			WithErrors(ProblemError{Location: liveLimitLocation, Code: liveRepeatingClipCode, Detail: liveRepeatingClipDetail}).
			WithRetryAfter(liveRetryAfter(err, liveRestRetry))
	case errors.Is(err, livetv.ErrUpstreamDenied), errors.Is(err, livetv.ErrUpstreamUnavailable):
		return NewProblem(TypeDependencyUnavailable, "The channel's source could not be reached.").WithRetryAfter(liveRetryAfter(err, liveRetrySeconds))
	case errors.Is(err, livetv.ErrPackagerFailed), errors.Is(err, livetv.ErrScratchFull), errors.Is(err, livetv.ErrStreamChanged):
		return NewProblem(TypeDependencyUnavailable, "The channel could not be started on this server right now.").WithRetryAfter(liveRetrySeconds)
	case errors.Is(err, livetv.ErrCoordination), errors.Is(err, livetv.ErrOwnerUnreachable):
		return NewProblem(TypeDependencyUnavailable, "The server that holds this channel could not be reached.").WithRetryAfter(1)
	case errors.Is(err, livetv.ErrInvalid):
		return NewProblem(TypeValidationFailed, "The request names something that does not exist or cannot be stored.")
	}
	return serviceProblem(err)
}

const liveRetrySeconds = 5

// What rests a channel and is said in errors[0]: a source sending a repeating
// clip, and a conversion that was too slow. liveRestRetry is the Retry-After of
// the first refusal (the channel's first rest); a start refused while it rests
// says the rest's own.
const (
	liveRepeatingClipCode   = "repeating_clip"
	liveRepeatingClipDetail = "The channel's source is sending a repeating placeholder clip instead of the channel. This usually means the account behind the source has expired or is at its connection limit."
	liveTooSlowCode         = "conversion_too_slow"
	liveTooSlowDetail       = "The server is too busy to convert this channel as fast as it comes."
	liveRestRetry           = 30
)

// The errors[0].code of a create past the server's limit on sources.
const (
	liveSourceLimitCode  = "live_source_limit"
	guideSourceLimitCode = "guide_source_limit"
)

// maxLiveRestSeconds bounds a Retry-After an error asks for: the longest a
// channel rests (hub.CooldownMax). A source that asked to be slowed down is
// paused for less.
const maxLiveRestSeconds = 600

// liveRetryAfter is the Retry-After of a source that could not be reached:
// how long the error says, when it says (a source paused after it asked to be
// slowed down, a channel resting after it failed), a second at least and
// maxLiveRestSeconds at most; else otherwise.
func liveRetryAfter(err error, otherwise int) int {
	if paused, ok := errors.AsType[interface {
		error
		RetryAfter() time.Duration
	}](err); ok {
		return min(max(int(math.Ceil(paused.RetryAfter().Seconds())), 1), maxLiveRestSeconds)
	}
	return otherwise
}

// liveLimitLocation is where a stream limit's error points: the channel
// asked for. Its code is the limit's scope.
const liveLimitLocation = "path.channel_id"

var liveLimitDetail = map[livetv.LimitScope]string{
	livetv.LimitSource:  "the channel's source is serving as many streams as it allows",
	livetv.LimitServer:  "the server is ingesting or transcoding as many channels as it allows",
	livetv.LimitAccount: "the account is playing as many streams as it is allowed",

	livetv.LimitConversionOff: "the channel's video must be converted, which this account or server may not do",
	livetv.LimitConversions:   "the account or the server is converting as many streams as it may",
}

// tvLive is the live service and the caller's scope, or the 501 a build
// without the live core answers.
func (reg *Registry) tvLive(ctx context.Context) (TVLiveService, access.Scope, *Problem) {
	if reg.deps.TVLive == nil {
		return nil, access.Scope{}, CapabilityProblem(StateUnsupported, liveDomain)
	}
	scope, _ := scopeFrom(ctx)
	return reg.deps.TVLive, scope, nil
}

const tvLiveSessionNoun = "Live session"

// requireLive makes an operation answer 501 while present says its part of
// the live core is not in this build, before the request's parameters and
// body are validated: a client learns that live channels are not available
// whatever it sent. Every live operation is declared through it;
// TestLiveOperationsAnswerNotAvailable fails on one that is not.
func (reg *Registry) requireLive(op Operation, present func() bool) Operation {
	op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
		if !present() {
			r, w := humachi.Unwrap(ctx)
			writeProblem(w, r, CapabilityProblem(StateUnsupported, liveDomain))
			return
		}
		r, w := humachi.Unwrap(ctx)
		if !reg.forwardLive(w, r) {
			next(ctx)
		}
	})
	op.Errors = append(op.Errors, http.StatusNotImplemented)
	return op
}

// Only registered live routes, after the access gates, can make a peer
// request. The owner runs the same gates again with the caller's credentials.
func (reg *Registry) forwardLive(w http.ResponseWriter, r *http.Request) bool {
	if reg.deps.ForwardTVLive == nil {
		return false
	}
	forwarded, err := reg.deps.ForwardTVLive(w, r)
	if err != nil {
		writeProblem(w, r, liveProblem(err, liveDomain))
		return true
	}
	return forwarded
}

func beatOf(b TVLiveHeartbeat) livetv.Beat {
	beat := livetv.Beat{Paused: b.IsPaused}
	if b.StallCount != nil || b.StalledMS != nil {
		beat.Stalls = &livetv.Stalls{Count: intOr0(b.StallCount), Time: time.Duration(intOr0(b.StalledMS)) * time.Millisecond}
	}
	return beat
}

func intOr0(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// liveOperation is a viewer's live operation: TV channels must be on, and
// the live core in the build.
func (reg *Registry) liveOperation(op huma.Operation) Operation {
	// The live core identifies a viewer by profile, while a granted app
	// may control only streams started by its own login session.
	live := reg.requireLive(reg.tvOperation(op), func() bool { return reg.deps.TVLive != nil })
	return withOrigins(live, grantedApp(decideRefused("live TV sessions belong to the profile across its devices")))
}

func registerTVLive(reg *Registry) {
	start := reg.liveOperation(humaOp(http.MethodPost, Prefix+"/tv/channels/{channel_id}/session", "startTVLiveSession", "tv",
		"Start watching a live channel: the acting profile's session on it, with the HLS master playlist to play. A scheduled channel has no session: tuneTVChannel answers what to play for it. The request is idempotent by attempt_id; an attempt_id already used for another channel or another replace_session_id answers 409 idempotency_conflict. A channel outside the profile's projection answers 404, the same as one that does not exist. It answers within about 3 seconds: with a session that is ready, with one whose state is starting, which the client reads (getTVLiveSession) until it is ready or ended, or with a refusal. A new start from the same player_instance_id ends that player's other sessions and frees their streams at once, except the one it shows, which ends once the player has the new one. With no stream free it answers 409 tv_stream_limit_reached, and errors[0].code says which limit: source, server, account, conversion_off (the channel's video has to be converted, and this account or server may not convert video), conversion_limit (as many channels are being converted as allowed) or conversion_too_slow (the server is too busy to convert the channel as fast as it comes; Retry-After says when to try again). Show a code the client does not know as no stream being free. A start that the server's playback policy denies, or cannot decide, answers 403 permission_denied: a client does not retry it by itself. A problem's detail is for logs, never for the viewer. A stream the server cannot play answers 422 tv_unsupported_source, and a channel whose source the server may not connect to answers 422 tv_source_refused: both are final until an administrator changes something, so a client does not retry either. A server without live channels answers 501."))
	start.DefaultStatus = http.StatusCreated
	start.Errors = append(start.Errors, http.StatusNotFound, http.StatusServiceUnavailable)
	// A repeat with the same attempt_id answers the same session.
	start.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, start, func(ctx context.Context, in *TVLiveSessionStartInput) (*TVLiveSessionCreatedOutput, error) {
		svc, scope, p := reg.tvLive(ctx)
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		req := livetv.StartRequest{
			ChannelID: in.ChannelID, InstallationID: in.Body.InstallationID, AttemptID: in.Body.AttemptID,
			ReplaceSessionID: string(in.Body.ReplaceSessionID),
			Viewer: livetv.Viewer{Scope: scope, PlayerInstanceID: in.Body.PlayerInstanceID, Client: livetv.ClientInfo{
				Name: clampLabel(in.SiloClient, maxClientNameLen), Version: clampLabel(in.SiloVersion, maxClientVersionLen),
				DeviceID: clampLabel(in.DeviceID, 128), DevicePlatform: clampLabel(in.DevicePlatform, 40)}},
			Capabilities: livetv.ClientCapabilities{
				VideoCodecs: in.Body.ClientCapabilities.VideoCodecs, DynamicRanges: in.Body.ClientCapabilities.DynamicRanges,
				MaxWidth: in.Body.ClientCapabilities.MaxWidth, MaxHeight: in.Body.ClientCapabilities.MaxHeight,
				MaxBitrate: in.Body.ClientCapabilities.MaxBitrate, Direct: tvDirectOf(in.Body.ClientCapabilities.Direct),
				QuickStart: in.Body.ClientCapabilities.QuickStart,
			},
		}
		if window := in.Body.MaxTimeshiftWindowSeconds; window != nil {
			// Absent asks for all the profile is allowed; zero asks for
			// the live edge only.
			req.MaxTimeshift = time.Duration(*window) * time.Second
			req.LiveEdgeOnly = *window == 0
		}
		session, err := svc.StartTVLiveSession(ctx, scope, req)
		if err != nil {
			return nil, liveProblem(err, "TV channel")
		}
		return &TVLiveSessionCreatedOutput{Location: Prefix + "/tv/sessions/" + session.ID, Body: tvLiveSessionOf(session)}, nil
	})
	registeredOperation(reg.api.OpenAPI(), start).Responses[strconv.Itoa(http.StatusConflict)].Headers = map[string]*huma.Header{
		retryAfterHeader: {Schema: &huma.Schema{Type: huma.TypeString}, Description: "With conversion_too_slow alone: in how many seconds the viewer may try again."}}

	get := reg.liveOperation(humaOp(http.MethodGet, Prefix+"/tv/sessions/{session_id}", "getTVLiveSession", "tv",
		"Read a live session of the acting profile: its state, and why it ended once it has. A session of another profile answers 404."))
	get.Errors = append(get.Errors, http.StatusNotFound)
	get.Untimed = true // held for wait_seconds
	Register(reg, get, func(ctx context.Context, in *TVLiveSessionReadInput) (*TVLiveSessionOutput, error) {
		svc, scope, p := reg.tvLive(ctx)
		if p != nil {
			return nil, p
		}
		session, err := svc.TVLiveSession(ctx, scope, in.SessionID, time.Duration(in.WaitSeconds)*time.Second)
		if err != nil {
			return nil, liveProblem(err, tvLiveSessionNoun)
		}
		return &TVLiveSessionOutput{Body: tvLiveSessionOf(session)}, nil
	})

	beat := reg.liveOperation(humaOp(http.MethodPost, Prefix+"/tv/sessions/{session_id}/heartbeat", "heartbeatTVLiveSession", "tv",
		"Say the player is still watching, every heartbeat_interval_seconds, and read the session's current state and window. A session with no heartbeat and no media fetch for 45 seconds expires. A session that ended answers 410 tv_session_ended; getTVLiveSession then says why."))
	beat.Errors = append(beat.Errors, http.StatusNotFound, http.StatusGone)
	beat.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, beat, func(ctx context.Context, in *TVLiveHeartbeatInput) (*TVLiveSessionOutput, error) {
		svc, scope, p := reg.tvLive(ctx)
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		session, err := svc.HeartbeatTVLiveSession(ctx, scope, in.SessionID, beatOf(in.Body))
		if err != nil {
			return nil, liveProblem(err, tvLiveSessionNoun)
		}
		return &TVLiveSessionOutput{Body: tvLiveSessionOf(session)}, nil
	})

	stop := reg.liveOperation(humaOp(http.MethodDelete, Prefix+"/tv/sessions/{session_id}", "stopTVLiveSession", "tv",
		"Stop a live session of the acting profile. A client calls it when the player closes and before it switches profile. Stopping a session that is already gone answers 204 too."))
	stop.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, stop, func(ctx context.Context, in *TVLiveStopInput) (*struct{}, error) {
		svc, scope, p := reg.tvLive(ctx)
		if p != nil {
			return nil, p
		}
		if err := svc.StopTVLiveSession(ctx, scope, in.SessionID, in.Release); err != nil && !errors.Is(err, livetv.ErrNotFound) {
			return nil, liveProblem(err, tvLiveSessionNoun)
		}
		return nil, nil
	})
}
