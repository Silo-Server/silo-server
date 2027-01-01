package livetv

import (
	"context"
	"strings"
	"time"
)

// What the server does with a live channel's stream, and why, as the
// player's playback information, the admin stream list and the live history
// show it. Nothing here names a source, a host or an address.

// PlanReason is one reason a rendition changes the stream rather than pass
// it through. The codes are stable: clients and history rows keep them.
type PlanReasonCode string

const (
	// ReasonVideoCodec: the video is not H.264 (Value is its codec).
	ReasonVideoCodec PlanReasonCode = "video_codec_not_h264"
	// ReasonInterlaced: the video is interlaced, and is deinterlaced.
	ReasonInterlaced PlanReasonCode = "interlaced"
	// ReasonBitDepth: the video is not 8-bit (Value is its bit depth, or
	// "unknown" when the stream did not say).
	ReasonBitDepth PlanReasonCode = "bit_depth"
	// ReasonChroma: the video is not 4:2:0 (Value is its chroma format, or
	// "unknown").
	ReasonChroma PlanReasonCode = "chroma"
	// ReasonTooLarge: the picture is larger than 1080p (Value is WxH).
	ReasonTooLarge PlanReasonCode = "too_large"
	// ReasonReduced: the picture is 4K HEVC, and is converted to 720p at up to 30
	// pictures a second: more takes more than most servers have.
	ReasonReduced PlanReasonCode = "reduced"
	// ReasonTooSlow: the server could not convert the picture in full size as fast
	// as it came, and makes it 720p for a while.
	ReasonTooSlow PlanReasonCode = "too_slow"
	// ReasonHDR: the video is HDR, and is tone mapped (Value is its dynamic
	// range).
	ReasonHDR PlanReasonCode = "hdr"
	// ReasonNotGivenHEVC: the channel's H.265 is copied for players that take
	// it, and this session's was not given it (Value is NotDeclared, NotHDR,
	// NotThatLarge or NotThatFast). It is the session's own, not its
	// output's (Session.Reasons).
	ReasonNotGivenHEVC PlanReasonCode = "hevc_not_given"
	// ReasonCopyUnsafe: a copy of a stream like this one proved unsafe
	// (Value is what the packager found: CopyUnsafeOpenGOP and the rest;
	// Since is when the server remembered it).
	ReasonCopyUnsafe PlanReasonCode = "copy_unsafe"
	// ReasonAudioCodec: the audio is not AAC (Value is its codec).
	ReasonAudioCodec PlanReasonCode = "audio_codec"
	// ReasonAudioProfile: the audio is AAC of another profile than LC, or
	// one the stream does not say (Value is the profile or "unknown").
	ReasonAudioProfile PlanReasonCode = "audio_profile"
	// ReasonAudioChannels: the audio has more than two channels, or did not
	// say how many (Value is the count or "unknown").
	ReasonAudioChannels PlanReasonCode = "audio_channels"
	// ReasonAudioGaps: the audio is AAC every player takes, and is made anew
	// all the same, so that a hole the source leaves in it stops no player.
	ReasonAudioGaps PlanReasonCode = "audio_gaps"
)

// Why a player was not given an H.265 copy (ReasonNotGivenHEVC's value): it did
// not say it takes H.265, or takes no HDR of the channel's kind, no picture so
// large or no stream so fast.
const (
	NotDeclared  = "not_declared"
	NotHDR       = "not_hdr"
	NotThatLarge = "too_large"
	NotThatFast  = "too_fast"
)

// What a copy found that it could not pass through (ReasonCopyUnsafe's
// value).
const (
	// CopyUnsafeOpenGOP: the stream's random access points are recovery
	// points, not IDR pictures. A player joining there may show nothing
	// until the next IDR: AVPlayer showed no picture for about twelve
	// seconds in a test, where browsers through hls.js began at once.
	CopyUnsafeOpenGOP = "open_gop"
	// CopyUnsafeFields: the sequence allows field coding.
	CopyUnsafeFields = "field_coding"
	// CopyUnsafeFormat: the sequence is not 8-bit 4:2:0.
	CopyUnsafeFormat = "not_8bit_420"
	// CopyUnsafeSets: the stream's H.265 parameter sets keep changing.
	CopyUnsafeSets = "parameter_sets"
	// CopyUnsafeKeyframes: the stream's keyframes are too far apart for
	// live segments.
	CopyUnsafeKeyframes = "keyframes_too_far"
)

// Unknown is the value of a reason whose fact the stream did not say.
const Unknown = "unknown"

// AudioMayBeHE is ReasonAudioProfile's value for AAC whose ADTS header names
// an LC core at a sample rate HE-AAC's core uses: it may be HE-AAC, which is
// not yet copied.
const AudioMayBeHE = "may_be_he"

// ReasonKey is how a reason is counted: its code, or its code and value
// for a stream fact the stream can leave unstated (bit depth, chroma, the
// audio's profile and channels) when the value says it did (Unknown) or
// that the audio may be HE-AAC (AudioMayBeHE), and for an H.265 copy not given
// because it is HDR (NotHDR). "Audio channels not stated"
// and "more than two audio channels" are then counted apart, while values
// that only say how far a stream is off (6 channels, 10-bit), and every
// cause of a copy failure, are counted together.
func ReasonKey(r PlanReason) string {
	switch r.Code {
	case ReasonBitDepth, ReasonChroma, ReasonAudioProfile, ReasonAudioChannels:
		if r.Value == Unknown || r.Value == AudioMayBeHE {
			return string(r.Code) + "=" + r.Value
		}
	case ReasonNotGivenHEVC:
		if r.Value == NotHDR {
			return string(r.Code) + "=" + r.Value
		}
	}
	return string(r.Code)
}

// SplitReasonKey is a ReasonKey's code and value; the value is "" for a key
// that counts the code alone.
func SplitReasonKey(key string) (code, value string) {
	code, value, _ = strings.Cut(key, "=")
	return code, value
}

// PlanReason is one reason, with the fact behind it.
type PlanReason struct {
	Code  PlanReasonCode
	Value string
	// Since is when a copy_unsafe verdict was remembered; zero otherwise.
	Since time.Time
}

// Input kinds: what a channel's stream arrives as.
const (
	InputTransportStream = "ts"
	InputHLS             = "hls"
)

// PlayMethod is a live rendition's method as a whole, in the words library
// playback's history uses: copy is the stream as it came, direct_stream is
// its video copied with its audio converted, transcode is its video made
// anew.
type PlayMethod string

const (
	PlayMethodCopy         PlayMethod = "copy"
	PlayMethodDirectStream PlayMethod = "direct_stream"
	PlayMethodTranscode    PlayMethod = "transcode"
)

// MethodOf is a plan's method.
func MethodOf(plan RenditionPlan) PlayMethod {
	switch {
	case !plan.VideoCopy:
		return PlayMethodTranscode
	case plan.AudioCodec != "" && !plan.AudioCopy:
		return PlayMethodDirectStream
	}
	return PlayMethodCopy
}

// Decision is what a rendition does with its stream and why: the stream as it
// came (Source, with the bitrate measured at the ring), the plan, and every
// reason the plan changes it. Reasons list video causes first; a plan that
// copies both video and audio has none.
type Decision struct {
	Source       StreamInfo
	InputBitrate int64 // bits a second into the ring, 0 until measured
	Plan         RenditionPlan
	Reasons      []PlanReason
	// Scaled reports a picture made smaller.
	Scaled bool
	// Replanned is set when the rendition replaced one with another plan on
	// the same ingest: the earlier method, and why the stream was planned
	// again (a copy found unsafe gives ReasonCopyUnsafe, and a conversion that
	// was too slow ReasonTooSlow).
	Replanned *Replan
}

// ReplanStreamChanged is a replan for a stream that came back or changed
// unlike its plan, rather than for a copy found unsafe.
const ReplanStreamChanged PlanReasonCode = "stream_changed"

// Replan is a change of plan on a running ingest.
type Replan struct {
	From   PlayMethod
	Reason PlanReasonCode
	Value  string
	At     time.Time
}

// Epoch causes, as RenditionStats counts them: why the packager began a new
// epoch.
const (
	EpochClockJump      = "clock_jump"
	EpochProgramChanged = "program_changed"
	EpochFellBehind     = "fell_behind"
	EpochSegmentTooLong = "segment_too_long"
	EpochVideoChanged   = "video_changed"
	EpochPackagerFailed = "packager_failed"
)

// RenditionStats is how a rendition has run.
type RenditionStats struct {
	// Epochs is how many times the packager began, the first included,
	// whether an epoch began with it or went on; EpochCauses counts the
	// restarts by cause.
	Epochs      int
	EpochCauses map[string]int
	// Segments is how many it finished.
	Segments int
	// FirstSegment is how long the first segment took from the start.
	FirstSegment time.Duration
	// Speed is media seconds made per second of wall time over the newest
	// segments: 1 keeps pace with the channel, below 1 falls behind. 0 until
	// measured.
	Speed float64
	// FrameRate is the rendition's measured frame rate, and EncoderFPS the
	// frames a second a transcode makes (FrameRate times Speed); 0 for a
	// copy or until measured.
	FrameRate, EncoderFPS float64
	// OutputBitrate is the bits a second of the newest segments.
	OutputBitrate int64
	// Gap is how much a player had to hold to last from one burst of the
	// channel to the next. 0 until it was measured for a while.
	Gap time.Duration
	// GapSure says that Gap was measured for minutes: it holds even where a
	// longer one was known before.
	GapSure bool
	// GapFalls is how often there was a gap to last: UnevenGap or longer between
	// whole segments, or a little less between the parts of them.
	GapFalls int
}

// UnevenGap is the gap from which a channel counts as one that arrives
// unevenly: less is what a player that starts three segments back lasts anyway.
const UnevenGap = 5 * time.Second

// ChannelGap is how unevenly a channel was found to arrive by one of its
// outputs (RenditionStats.Gap), and until when that is remembered.
type ChannelGap struct {
	Output Output
	Gap    time.Duration
	// At is when it was last measured, and Times how often the channel was
	// found uneven, last counted at CountedAt. 0 is one long gap seen once,
	// which may have been a bad moment.
	At, CountedAt, Until time.Time
	Times                int
}

// ChannelPerformance is how one live channel arrived and played in a period.
type ChannelPerformance struct {
	ChannelID, Name, Number, SourceName string
	Sessions                            int
	WatchedSeconds                      float64
	// CountedSessions are those whose player counts stalls, and CountedSeconds
	// what they watched. Stalls is theirs.
	CountedSessions int
	CountedSeconds  float64
	Stalls          Stalls
	Redials         int
	// Gap is the longest of its outputs', zero when none is remembered.
	Gap ChannelGap
	// Fixed is the distance from live an administrator set; 0 for none.
	Fixed time.Duration
}

// AutomaticDelay is about how far from live the packager starts the viewers of
// a channel with this gap: right for the shortest segments it makes.
func AutomaticDelay(gap time.Duration) time.Duration {
	const target = MinSegmentSeconds * time.Second
	if hold := gap + 2*target; hold > 3*target+time.Second {
		return (hold + time.Second - 1).Truncate(time.Second)
	}
	return 3 * target
}

// RenditionReporter is a rendition that reports its decision and how it
// runs. The packager's renditions do; the hub reads it when it is there.
type RenditionReporter interface {
	Decision() Decision
	Stats() RenditionStats
}

// ReportOf is a rendition's decision and stats, when it reports them.
func ReportOf(r Rendition) (Decision, RenditionStats, bool) {
	reporter, ok := r.(RenditionReporter)
	if !ok {
		return Decision{}, RenditionStats{}, false
	}
	return reporter.Decision(), reporter.Stats(), true
}

// IngestHealth is how an ingest has run, beyond its rendition.
type IngestHealth struct {
	// Redials counts the times the feed reconnected; OutageSeconds the time
	// it spent reconnecting.
	Redials       int
	OutageSeconds float64
	// Replans counts renditions started again with a new plan, and Epochs
	// every time a packager of the ingest began, the first of each rendition
	// included: each is a break in what its viewers see.
	Replans int
	Epochs  int
	// InputBitrate is bits a second into the ring over the last seconds.
	InputBitrate int64
	Viewers      int
}

// PlaybackReport is what a live session's playback is now: what its channel's
// stream is, what the server does with it and why, and how it runs. A
// session carries the newest one its service read, so an ended session keeps
// the last.
type PlaybackReport struct {
	IngestID, RenditionID string
	Decision              Decision
	Stats                 RenditionStats
	Health                IngestHealth
	// Lead is how far ahead of playing its player got as it opened the stream, for
	// a session that is given it as it came: its buffer. 0 until it has caught up.
	Lead time.Duration
	At   time.Time
}

// IngestReportOf is a hub's report of one ingest.
func IngestReportOf(h Hub, ingestID string) (PlaybackReport, bool) { return h.IngestReport(ingestID) }

// OutputReportsOf is a hub's report of every output of an ingest that runs.
func OutputReportsOf(h Hub, ingestID string) []PlaybackReport { return h.OutputReports(ingestID) }

// ClientInfo is what the player said of itself when the session started:
// the client application and the device. Labels the client declares, shown
// to administrators; the server checks none of them.
type ClientInfo struct {
	Name, Version, DeviceID, DevicePlatform string
}

// ProgramSpan is a program a session had on air from From.
type ProgramSpan struct {
	ProgramID string
	From      time.Time
}

// WatchLog is what a session has watched, kept as it runs: the programs it
// had on air, and how long it spent paused.
type WatchLog struct {
	Programs []ProgramSpan
	Paused   time.Duration
	// LastBeat anchors pause accounting. Media fetches only advance
	// LastActivity, so they cannot restart a pause or signal a resume.
	LastBeat, LastActivity time.Time
	// JoinEpochs and JoinRedials are the ingest's epoch and redial counts
	// when the session joined it: what the session itself saw is the counts
	// since (SinceJoin).
	JoinEpochs, JoinRedials int
	JoinOutageSeconds       float64
}

// Reasons is why the server changes the stream for this session: its output's
// reasons, after why it was not given an H.265 copy, when there is one. A start
// whose conversion was refused has only the latter.
func (s Session) Reasons() []PlanReason {
	var reasons []PlanReason
	if s.Playback != nil {
		reasons = s.Playback.Decision.Reasons
	}
	if s.NotGivenHEVC == "" {
		return reasons
	}
	return append([]PlanReason{{Code: ReasonNotGivenHEVC, Value: s.NotGivenHEVC}}, reasons...)
}

// SinceJoin is how many times the stream was set up anew, and the source
// redialed, while this session watched: its own share of the ingest's counts.
func (s Session) SinceJoin() (restarts, redials int) {
	if s.Playback == nil {
		return 0, 0
	}
	h := s.Playback.Health
	return max(h.Epochs-s.Watch.JoinEpochs, 0), max(h.Redials-s.Watch.JoinRedials, 0)
}

// OutageSinceJoin is the time the source was being redialed while this
// session watched.
func (s Session) OutageSinceJoin() float64 {
	if s.Playback == nil {
		return 0
	}
	return max(s.Playback.Health.OutageSeconds-s.Watch.JoinOutageSeconds, 0)
}

// MaxProgramSpans bounds a session's program list; a session that outlives
// it keeps the first and newest.
const MaxProgramSpans = 64

// Note records the program on air at now, and pause time since the last
// heartbeat when the session was paused.
func (w *WatchLog) Note(programID string, wasPaused bool, now time.Time) {
	if now.Before(w.LastBeat) {
		return
	}
	if wasPaused && !w.LastBeat.IsZero() && now.After(w.LastBeat) {
		w.Paused += now.Sub(w.LastBeat)
	}
	w.LastBeat = now
	w.Activity(programID, now)
}

// Ready starts the pause time over: watched time counts from when the channel
// was ready, and so does what is taken off it.
func (w *WatchLog) Ready(at time.Time) { w.Paused, w.LastBeat = 0, at }

// Activity tracks media and guide changes. A fetch that finishes after a
// more recent one must not roll the program log or activity clock back.
func (w *WatchLog) Activity(programID string, now time.Time) {
	if now.Before(w.LastActivity) {
		return
	}
	w.LastActivity = now
	if programID == "" && len(w.Programs) == 0 {
		return
	}
	if n := len(w.Programs); n > 0 && w.Programs[n-1].ProgramID == programID {
		return
	}
	if len(w.Programs) >= MaxProgramSpans {
		// Readers may still hold a previous session snapshot.
		w.Programs = append(w.Programs[:1:1], w.Programs[2:]...)
	}
	w.Programs = append(w.Programs, ProgramSpan{ProgramID: programID, From: now})
}

// LiveHistory keeps a record of each live session once it ends, for the
// admin insights. Record must not block: it is called from under the
// session store's lock.
type LiveHistory interface {
	Record(session Session)
}

// LiveHistoryReader reads the live history for the admin insights.
type LiveHistoryReader interface {
	LiveInsights(ctx context.Context, q LiveInsightsQuery) (LiveInsights, error)
	// LiveHistoryPage answers a page and where the next one continues, nil
	// for the last.
	LiveHistoryPage(ctx context.Context, q LiveHistoryQuery) ([]LiveHistoryRow, *LiveHistoryKey, error)
}

// LiveInsightsQuery bounds the summary: sessions that started in [From, To).
type LiveInsightsQuery struct {
	From, To time.Time
	UserID   int
}

// LiveHistoryQuery pages the history, newest first.
type LiveHistoryQuery struct {
	From, To time.Time
	UserID   int
	Limit    int
	// After continues past the row with this key; nil starts at the newest.
	After *LiveHistoryKey
}

// LiveHistoryKey is a row's place in the history's order.
type LiveHistoryKey struct {
	StartedAt time.Time `json:"s"`
	SessionID string    `json:"i"`
}

// LiveHistoryRow is one ended live session.
type LiveHistoryRow struct {
	SessionID      string
	UserID         int
	ProfileID      string
	ProfileName    string
	ChannelID      string
	ChannelName    string
	ChannelNumber  string
	SourceKind     string
	Programs       []LiveHistoryProgram
	StartedAt      time.Time
	EndedAt        time.Time
	WatchedSeconds float64
	// Outcome is "watched", or "failed" for a session that never played or
	// ended because the channel could not be played.
	Outcome     string
	EndReason   string
	Refusal     string
	PlayMethod  string
	Reasons     []PlanReason
	Replanned   *Replan
	Source      StreamInfo
	Client      ClientInfo
	Epochs      int
	Redials     int
	OutageSecs  float64
	BitrateKbps int
	// IngestID and JoinRedials identify the redials this session saw for
	// channel performance. Only needed when writing a row with redials.
	IngestID    string
	JoinRedials int
	// Stalls is nil from a player that does not count them.
	Stalls *Stalls
}

// LiveHistoryProgram is a program a session watched, named as the guide named
// it then.
type LiveHistoryProgram struct {
	ProgramID string
	Title     string
	From      time.Time
	Seconds   float64
}

// LiveInsights is the live TV summary of a period.
type LiveInsights struct {
	Sessions       int
	Failed         int
	WatchedSeconds float64
	Viewers        int
	TopChannels    []LiveChannelTotal
	Methods        map[string]int
	// Reasons counts the sessions that played by each ReasonKey.
	Reasons  map[string]int
	Failures map[string]int
}

// LiveChannelTotal is one channel's watch time in a period, by the name it had
// at its newest session.
type LiveChannelTotal struct {
	ChannelID      string
	ChannelName    string
	ChannelNumber  string
	Sessions       int
	WatchedSeconds float64
}
