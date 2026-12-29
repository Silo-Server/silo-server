package livetv

import (
	"context"
	"errors"
	"time"
)

// Times of an ingest's life.
const (
	// GracePeriod is how long a channel with no viewer keeps its ingest. It
	// ends at once when another channel needs the slot.
	GracePeriod = 12 * time.Second
	// StartTimeout bounds how long viewers wait for an ingest to be ready:
	// the feed validated and the rendition Ready. A healthy broadcast
	// stream is ready in 9 to 14 seconds (its first segment after 5 to 10,
	// ReadySegments in all); this leaves that twice over for a slow source.
	StartTimeout = 30 * time.Second
	// RingBytes is the size of an ingest's packet ring: about 13 seconds of
	// a full 19.39 Mbit/s broadcast multiplex, and 7 of a 35 Mbit/s
	// contribution feed.
	//
	// It is a fixed size and not sized by time from the stream's bitrate.
	// The ring exists to ride out a pause of its reader (a packager
	// starting, a scheduling hiccup, a burst from the source), which is a
	// matter of seconds whatever the stream. A packager that cannot keep up
	// at the stream's own rate is lapped whatever the size, later rather
	// than sooner, and being lapped is the designed signal: a new epoch,
	// and after its restarts ErrPackagerFailed. A ring sized from a
	// measured bitrate would have to be allocated before the bitrate is
	// known, or resized under its readers, to buy nothing for that case.
	// What a fixed size must do is hold a few seconds of the largest stream
	// worth ingesting; 16 MiB held under 4 of a 35 Mbit/s one, so it is 32.
	// The cost is 32 MiB of memory an ingest.
	RingBytes = 32 << 20
)

// RingReader reads a ring from its own position. Next blocks until blocks
// are there or ctx ends, and returns whole packets it may keep. A reader
// the writer has lapped gets ErrRingLapped once and continues from the
// oldest block still held; its packager then starts a new epoch.
type RingReader interface {
	Next(ctx context.Context) ([]byte, error)
	Close()
}

// ErrRingLapped tells a reader that it fell behind and lost blocks.
var ErrRingLapped = errors.New("livetv: ring reader lapped")

// Ring is an ingest's bounded buffer of transport stream blocks, written by
// its feed and read by each packager through a reader of its own. A slow
// reader never blocks the writer or another reader.
type Ring interface {
	BlockWriter
	// Reader starts at the newest point a decoder can start from (a program
	// map followed by a keyframe), or at the write position when the ring
	// holds none yet.
	Reader() RingReader
	// Close ends every reader with io.EOF.
	Close()
}

// IngestState is the state of a channel's ingest.
type IngestState string

const (
	IngestStarting     IngestState = "starting"
	IngestReady        IngestState = "ready"
	IngestReconnecting IngestState = "reconnecting"
	// IngestGrace is an ingest with no viewer, kept for GracePeriod.
	IngestGrace IngestState = "grace"
	IngestEnded IngestState = "ended"
)

// JoinRequest attaches one session to its channel's ingest.
type JoinRequest struct {
	SessionID string
	ChannelID string
	SourceID  string
	// Capabilities say which of the channel's outputs the session's player is
	// given (Hub).
	Capabilities ClientCapabilities
	// UserID is the account the session belongs to, Player its player, and
	// Since when that player began to watch live. They decide its standing when
	// a source is full (Standing).
	UserID int
	Player string
	Since  time.Time
	// Sweep, when set, ends the sessions that expired. It is asked once, before
	// a full source refuses the start or a watched channel is ended for it.
	Sweep func(context.Context)
	// ReplaceSessionID is the session this one replaces on a channel
	// switch; see Hub.Join.
	ReplaceSessionID string
	// Attached, when set, is called once the session has its place on an
	// ingest, before the join waits for that ingest to start.
	Attached func()
	// MayTranscode, when set, is asked before anything is given up or
	// opened for a channel whose stream is known to need a transcode. Its
	// refusal is the join's, and leaves the replaced session as it was.
	MayTranscode func(context.Context) error
}

// Allowance is what an account may watch live, as the hub needs it.
type Allowance struct {
	// Reserved is how many of its streams are reserved.
	Reserved int
	// Priority orders streams of one kind: the higher goes first.
	Priority int
}

// Standing is what decides between streams when a source is full. A reserved
// stream goes before a conditional one, and the higher priority before the lower
// within a kind. A start may end only a channel that stands strictly lower.
type Standing struct {
	Reserved bool
	Priority int
}

// Standings is how the running streams stand to each other now.
type Standings struct {
	// Sessions is each session's standing, by session id. One whose account
	// could not be read is missing.
	Sessions map[string]Standing
	// First is, for each source that plays something, the channel that would end
	// first if a stream above it needed a connection.
	First []FirstToStop
}

// FirstToStop is the ingest of a source that would end first, under each of the
// rules an administrator can choose (tv.LiveTieBreak).
type FirstToStop struct {
	SourceID string
	// Standing is the lowest on the source, and Tied the ingests that have it.
	Standing              Standing
	Tied                  []string
	FewestViewers, Oldest string
	// Now is the one of the two that the server's setting chooses.
	Now string
}

// Attachment is a session's place on an ingest.
type Attachment struct {
	IngestID    string
	RenditionID string
	State       IngestState
	// Shared reports that the ingest was already running: the viewer took
	// no slot of the source or the server.
	Shared bool
	// ReleasedFirst reports a channel switch that released first, within
	// one source or at a full limit: the replaced session's ingest was ended
	// before this one was claimed.
	ReleasedFirst bool
	// StartedTranscode reports that the rendition transcodes and nobody is
	// charged for it yet: this session's account is (Session.
	// ChargedTranscode). It is the session whose join started the rendition,
	// or, when that one gave up meanwhile, the first of those that waited, or
	// the first to join a channel that nobody was watching any more.
	StartedTranscode bool
	// InParts reports that its player takes parts and the rendition lists them
	// (InParts).
	InParts bool
	// Direct reports a viewer who is given the stream as it came. There is no
	// rendition then.
	Direct bool
}

// IngestStatus is one running ingest, for the admin stream list.
type IngestStatus struct {
	IngestID, ChannelID, SourceID string
	State                         IngestState
	StartedAt                     time.Time
	Viewers                       int
	Info                          StreamInfo
	// Transcoding reports a held transcode slot, including during startup.
	Transcoding bool
	// OwnerID is the server that runs it.
	OwnerID string
	// Report is the ingest's playback report, filled by the admin stream
	// list when the hub gives one, and Outputs those of each output it runs.
	Report  *PlaybackReport
	Outputs []PlaybackReport
}

// Hub shares one upstream between every viewer of a channel, under the
// limits. It owns each ingest's feed, ring and outputs. What it answers for a
// session is what that session's own output is and does.
//
// An ingest has up to two outputs: the common one, and the H.265 video of the
// source as it came. A viewer is given the second when the stream has one and
// their player takes it (ClientCapabilities), and the first otherwise. Each
// output starts when a viewer needs it, has a rendition of its own, and stops
// when its last viewer is gone. What is said below of a rendition and of its
// sessions is said of one output; the ingest ends with its last output.
//
// Join, in this order and with nothing dialed before the last step:
//
//  1. Join. A channel with an ingest that is starting, ready, reconnecting
//     or in its grace period is joined: no slot is taken, and viewers that
//     arrive while it starts wait on the same start (StartTimeout).
//  2. Claim. Otherwise the channel takes one slot of its source's stream
//     limit (Owners.Claim). An ingest
//     in its grace period gives its slot up at once to a claim that needs
//     it. A full limit is a *LimitError before any connection is opened.
//  3. Rendition. An output's plan is made from the stream's info alone
//     (Planner), after the feed is ready: only then is it known whether the
//     channel must be transcoded. A transcoding rendition needs server
//     playback permission, and a place on the executor the packager picks. When
//     none has one (FullError), a conversion nobody watches ends for it, or, on
//     a switch, the one its only viewer comes from, if that makes room, and the
//     packager is asked again. With nothing to end the output ends, and every
//     viewer waiting on it gets the *LimitError (LimitConversionOff when the
//     server may not transcode at all). Without another output the ingest ends
//     too, and its claim is released.
//
// The rendition is started with the ingest's context, which lives as long
// as the ingest does, never with the context of the request that happened
// to start the channel (Packager). A viewer waiting on a start is answered
// when the rendition's Ready closes, having then read its Err: Ready also
// closes for a rendition that ended first.
//
// A rendition that ends by itself (Rendition.Done, Err not nil) ends in one
// of four ways, and the hub does one thing for each. In all of them the
// sessions that are attached stay attached unless said otherwise, and a
// viewer waiting on the start is answered the error given.
//
//   - ErrStreamChanged: plan again. The stream is still there and has
//     become something the plan does not fit. The hub takes the feed's
//     current StreamInfo, plans it, has a new transcode admitted (one that is
//     refused is as ErrPackagerFailed below, with the limit as the error), and
//     starts a new rendition on the same ingest and ring. Sessions keep their
//     id and grant, read state starting until the new rendition is Ready, and
//     their players, told the old epoch is retired, load the master again.
//     A stream the planner now refuses is ErrUnsupportedSource, next.
//   - ErrUnsupportedSource: the output ends, its sessions end with
//     EndUnsupported, and the channel is marked (Playability).
//   - ErrConversionTooSlow: planned again as for ErrStreamChanged while the
//     planner has a smaller picture (Planner.TooSlow). With none left the output
//     ends, its sessions end with EndIngestEnded, and the conversion rests.
//   - ErrPackagerFailed: the output ends and its sessions end with
//     EndIngestEnded. The packager has already used its restarts; the hub
//     adds none. The next start of the channel begins afresh. A waiting
//     viewer is answered ErrUpstreamUnavailable, which is a 503 to retry.
//   - ErrScratchFull: as ErrPackagerFailed, and Packager.Start answers it
//     too, for a channel that cannot begin. It is the server's condition
//     and not the channel's, so nothing is marked.
//
// Three bounds the hub keeps, so that nothing runs for ever or unpaid:
//
//   - A stream may be planned again at most three times a minute. One that
//     changes beyond its plan more often ends the output, and its sessions
//     end with EndIngestEnded, rather than restart its packager without end.
//   - A transcode nobody is charged for does not run. When the viewer whose
//     join started a transcode is refused at their account's transcode
//     limit, the output ends for everyone who joined it during the start:
//     they are answered or ended with EndIngestEnded, and the first of them
//     to start again is the one charged. When that viewer left before the
//     admission, one of the others is charged, and without one who may be,
//     the output ends the same way.
//   - A start whose player went away is not kept. A session that is not
//     fetched or heartbeaten within ten seconds of its start completing is
//     ended, so an abandoned start holds a stream of its source for at most
//     the start (StartTimeout) plus ten seconds, and the channel is then
//     free at once, without the grace period. A start that is given up (its
//     context canceled: the player picked another channel, or stopped) ends
//     its ingest at once when nobody else waits on it.
//
// The account's transcode limit is the session service's to check, against
// the account whose join started the transcode: AccountLimits.
//
// A channel switch (ReplaceSessionID) to a channel that already has an
// ingest joins it beside the replaced session. A switch to another channel
// of the same playlist source, when the replaced session is the last viewer
// of its ingest, releases first: the hub ends that ingest, waits for its
// connection to close, then claims, so that the account never
// sees the new connection beside the old one, whatever stream limit the
// source was given. A tuner's limit is its device's tuner count, so a
// switch within a tuner with one free opens first, and its channels keep
// their grace period below the limit. Otherwise the new channel is opened
// first, and when the claim
// would fail and the replaced session is the last viewer of its ingest, the
// hub releases first as well. When the source is still full, the hub ends a
// watched channel of it that ranks below this start (Standing), its viewers
// with EndOutranked. There is no way back from a release first: if
// the new channel then fails, the viewer has neither, and
// Attachment.ReleasedFirst (or the error) says so. Unless it released
// first, Join leaves the replaced session attached: the session service
// ends it once the switch succeeded and its player has the new channel, and
// a refused switch keeps it. So that a refusal comes before the release
// where it can, the hub remembers for an hour what each channel's stream
// was: a channel known to need a transcode asks the server's switch and
// JoinRequest.MayTranscode first.
type Hub interface {
	Join(ctx context.Context, req JoinRequest) (Attachment, error)
	// Leave detaches a session. The last one out starts the grace period.
	// Leaving twice, or a session the hub never had, is not an error.
	Leave(ctx context.Context, sessionID string) error
	// Abandon detaches a session whose start was refused or given up, or whose
	// player is gone, and ends at once what nobody else watches.
	Abandon(ctx context.Context, sessionID string) error
	// EndIngestOf ends the output a session is on, for everybody on it, with
	// reason: a transcode its starter's account was refused.
	EndIngestOf(ctx context.Context, sessionID string, reason EndReason) error
	// PassCharge has another viewer's account charged for a transcode whose
	// payer left before it was admitted, or ends it.
	PassCharge(ctx context.Context, ingestID string)
	// Attached lists the sessions attached to this server's ingests, for
	// Sessions.Reap, and IsAttached asks for one.
	Attached() []string
	IsAttached(sessionID string) bool
	// EndReason is why the hub ended a session whose end is not recorded yet,
	// "" for any other.
	EndReason(sessionID string) EndReason
	// SessionRendition is the rendition of a session's output;
	// ErrOutputStarting while it has none, and ErrIngestEnded for a session
	// this server does not hold.
	SessionRendition(sessionID string) (Rendition, error)
	// SessionReader reads the stream as it came for a session that is given it
	// so (Attachment.Direct), from a start behind the newest picture: some seconds,
	// or further on a channel known to arrive unevenly, or where delay says, and
	// delay's extra. It ends with io.EOF where the stream breaks, and where the
	// player is more than most behind; the player then opens it again. A
	// stream that has become one the player does not take ends the session as
	// source_changed.
	SessionReader(ctx context.Context, sessionID string, delay StartDelay, most time.Duration) (RingReader, error)
	SessionState(sessionID string) (IngestState, bool)
	SessionReport(sessionID string) (PlaybackReport, bool)
	// SessionOutput is the output a session is on, and why it was not given
	// the H.265 one, "" when it was or the channel has none. Those on one
	// output of an ingest play the same, and have one report.
	SessionOutput(sessionID string) (Output, string)
	// Rendition is a rendition of an ingest, the common output's when it has
	// one; ErrIngestEnded when this server no longer holds it.
	Rendition(ingestID string) (Rendition, error)
	// Ingests lists what is running on this server.
	Ingests() []IngestStatus
	// IngestReport is the report of the output an ingest is described by, and
	// OutputReports those of each output that runs, the common one first.
	IngestReport(ingestID string) (PlaybackReport, bool)
	OutputReports(ingestID string) []PlaybackReport
	// EndChannel ends a channel's ingest now, grace period or not: its
	// source was disabled, changed or deleted. Its sessions are ended.
	EndChannel(ctx context.Context, channelID string) error
	// StopIngest ends an ingest now at an administrator's word, starting or
	// running: its viewers' sessions end with EndStoppedByAdmin and the
	// viewers waiting on its start are answered ErrStreamStopped. It returns
	// the ingest as it was once its claim is given back, so its place
	// against the limits is free, or ErrNotFound when this server holds no
	// such ingest. The channel does not rest: nothing failed.
	StopIngest(ctx context.Context, ingestID string) (IngestStatus, error)
	// Resting lists the channels whose starts are refused for a while after
	// they failed, and why.
	Resting(ctx context.Context) []RestingChannel
	// Standings is how the running streams stand to each other when a source is
	// full, for the administrator's pages. It decides nothing.
	Standings(ctx context.Context) Standings
	// Close ends every ingest and releases every claim.
	Close(ctx context.Context) error
}

// RestReason says why a channel rests.
type RestReason string

const (
	// RestPackagerFailed: its packager failed, restarted past its budget, or
	// its stream changed past the replan limit; or its source sent nothing
	// that can be played (ErrStreamUnreadable).
	RestPackagerFailed RestReason = "packager_failed"
	// RestRepeatingClip: it failed while its source looked to be sending a
	// short clip in a loop (ErrRepeatingClip).
	RestRepeatingClip RestReason = "repeating_clip"
	// RestTooSlow: this server did not convert it as fast as it comes
	// (ErrConversionTooSlow).
	RestTooSlow RestReason = "too_slow"
)

// RestingChannel is a channel whose starts are refused until Until after
// its last failure at Since. A resting channel holds no claim: it counts
// against no limit.
type RestingChannel struct {
	ChannelID, SourceID string
	// Output is what rests: a channel's conversion can, while players that
	// take its H.265 watch. It is "" when the channel itself does, or has no
	// other output.
	Output       Output
	Reason       RestReason
	Failures     int
	Since, Until time.Time
}

// ClaimLimits are the limits a new claim is counted against.
type ClaimLimits struct {
	SourceID    string
	SourceLimit int
}

// Owners counts, in the memory of the API server holding the live TV lease,
// which channels have an ingest and how many streams of a source they take.
// Peers forward requests to that server, so every viewer of a channel shares
// one claim, and no other server has any.
type Owners interface {
	// Claim takes the channel for an ingest. A full source is a *LimitError
	// with LimitSource. A channel another ingest still holds is
	// ErrOwnerUnreachable.
	Claim(ctx context.Context, channelID, ingestID string, limits ClaimLimits) error
	// Release gives up the claim held under ingestID.
	Release(ctx context.Context, channelID, ingestID string) error
	// OwnerID is this server's id; it changes on every start.
	OwnerID() string
}
