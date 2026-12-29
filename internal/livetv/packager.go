package livetv

import (
	"context"
	"io"
	"slices"
	"time"
)

// SegmentSeconds is the usual length of a live segment, and what the live
// edge is counted in (LiveEdgeSegments). A transcode chooses its keyframes
// and cuts every MinSegmentSeconds, to get a channel on screen sooner. A
// copied stream is cut at its own keyframes, at the first after each
// MinSegmentSeconds, so its segments are as long as the gaps between its
// keyframes, MinSegmentSeconds at least. A playlist declares the target
// duration its own segments have.
const (
	SegmentSeconds    = 4
	MinSegmentSeconds = 2
)

// LiveEdgeSegments is how many of the newest segments a session with no
// timeshift is given when segments are SegmentSeconds long: the newest
// LiveEdgeSegments*SegmentSeconds seconds of the channel. A rendition with
// shorter segments gives as many as cover that time.
const LiveEdgeSegments = 6

// ReadySegments is how many segments a rendition's first epoch must hold
// before the rendition is ready and its sessions are told to play.
//
// Two, because of what a player does with a live playlist that short. The
// HLS specification asks a player not to begin less than three target
// durations from the playlist's end (RFC 8216, 6.3.3), and hls.js makes
// that its default (liveSyncDurationCount 3); neither refuses a shorter
// playlist, and hls.js begins on one that holds a single segment
// (initialLiveManifestSize 1). A player handed two segments therefore
// begins at the first with two in hand, a full segment of slack for the
// next to arrive in. One segment plays too, with no slack: the first late
// segment is a stall on every start. More is what a player wants in steady
// state and not what it needs to begin, and every one costs its length on
// each start. A client that needs more waits for it itself, on a session that
// is already ready.
const ReadySegments = 2

// ClientCapabilities are what a player can take, sent when a session
// starts. The zero value is the common denominator: H.264 8-bit 4:2:0 video
// and AAC-LC stereo audio in HLS with transport stream segments, which every
// channel is made into. A player that says more is given a channel's H.265 as
// it came when that fits all it says (Hub).
type ClientCapabilities struct {
	// VideoCodecs and AudioCodecs the player decodes beyond the common
	// denominator, as FFmpeg names them (hevc; ac3, eac3).
	VideoCodecs, AudioCodecs []string
	// DynamicRanges are the HDR ranges the player shows on the output it plays
	// to (DynamicRangeHDR10, DynamicRangeHLG); none is SDR alone. AVPlayer
	// refuses to open a playlist of a range its output does not have.
	DynamicRanges []string
	// MaxWidth, MaxHeight and MaxBitrate (bits a second) the player or its
	// connection takes; 0 means no limit.
	MaxWidth, MaxHeight int
	MaxBitrate          int64
	// QuickStart is a player that begins on a fraction of a second and takes
	// parts of segments as they are made (QuickRendition).
	QuickStart bool
	// Direct is what the player takes in the source's own transport stream;
	// nil for one that plays HLS alone.
	Direct *DirectCapabilities
}

// DirectCapabilities are the codecs a player takes as they came, as FFmpeg names
// them, and whether it puts interlaced pictures together.
type DirectCapabilities struct {
	VideoCodecs, AudioCodecs []string
	// DynamicRanges is the HDR it shows in this form, which can be less than
	// in playlists.
	DynamicRanges []string
	Interlaced    bool
}

// directVideo and directAudio are the codecs that are given as they came, whatever
// else a player names.
var (
	directVideo = map[string]bool{"h264": true, VideoHEVC: true, "mpeg2video": true}
	directAudio = map[string]bool{"aac": true, "aac_latm": true, "ac3": true, "eac3": true, "mp2": true}
)

// adtsAudio is the stream type of AAC in ADTS framing.
const adtsAudio = 0x0F

// TakesDirect reports whether a player can be given a stream as it came. What
// the stream does not say of itself counts against it, and so does a limit of
// the viewer's: nothing makes this form smaller.
func (c ClientCapabilities) TakesDirect(info StreamInfo) bool {
	d := c.Direct
	switch {
	case d == nil, c.MaxBitrate > 0, info.OtherPrograms:
	case !directVideo[info.VideoCodec], info.AudioCodec != "" && !directAudio[info.AudioCodec]:
	case info.AudioCodec == "aac" && info.AudioType != adtsAudio: // private framing
	case !slices.Contains(d.VideoCodecs, info.VideoCodec), info.Width == 0, info.Height == 0, info.Chroma != Chroma420:
	case info.BitDepth != 8 && (info.VideoCodec != VideoHEVC || info.BitDepth != 10):
	case info.VideoCodec == VideoHEVC && info.VideoProfile != "main" && info.VideoProfile != "main10":
	case info.Interlaced && (!d.Interlaced || info.VideoCodec == VideoHEVC):
	case info.DynamicRange != "" && (info.BitDepth != 10 || !slices.Contains(d.DynamicRanges, info.DynamicRange)):
	case c.MaxWidth > 0 && info.Width > c.MaxWidth, c.MaxHeight > 0 && info.Height > c.MaxHeight:
	default:
		return info.AudioCodec == "" || slices.Contains(d.AudioCodecs, info.AudioCodec)
	}
	return false
}

// RenditionPlan is how one output of a channel is packaged: one rendition,
// shared by every viewer on that output.
type RenditionPlan struct {
	// Selected elementary streams in the transport input. Zero means
	// the stream was described by codec alone.
	VideoPID, AudioPID uint16
	// VideoCopy and AudioCopy pass the stream through. A plan that copies
	// video counts toward no transcode limit. Only the H.265 copy passes audio
	// through.
	VideoCopy, AudioCopy bool
	VideoCodec           string
	Width, Height        int
	FrameRate            float64
	VideoBitrate         int64
	Deinterlace          bool
	// ToneMap is the dynamic range of the source (DynamicRangeHDR10 or
	// DynamicRangeHLG) when an encode has to bring it down to SDR.
	ToneMap string
	// Light is a conversion of a 4K picture in H.265, which has to give up quality to
	// keep up: it decodes with less care than a picture of its own size
	// needs. HalfRate also makes every second picture only, and drops the
	// captions, which are spread over all of them.
	Light, HalfRate bool
	AudioCodec      string
	AudioChannels   int
	AudioBitrate    int64
}

// Transcodes reports a plan that takes a transcode slot.
func (p RenditionPlan) Transcodes() bool { return !p.VideoCopy }

// Output is one of the forms a channel is packaged in. A channel has up to
// two at a time, from one upstream, each started for the viewers who need it.
type Output string

const (
	// OutputCommon is what every client plays: H.264 video in transport
	// stream segments, copied or made.
	OutputCommon Output = "common"
	// OutputHEVC is the H.265 video of the source as it came, in fragmented
	// MP4 segments, for players that said they take it.
	OutputHEVC Output = "hevc"
)

// VideoHEVC is H.265 as FFmpeg and ClientCapabilities name it.
const VideoHEVC = "hevc"

// Output is the output the plan makes.
func (p RenditionPlan) Output() Output {
	if p.VideoCodec == VideoHEVC {
		return OutputHEVC
	}
	return OutputCommon
}

// hevcEpochs is where the epochs of an H.265 output begin. The two outputs of
// a channel number theirs apart, so the address a player holds from one never
// names a timeline of the other.
const hevcEpochs = 1_000_000

// EpochsAfter is the epoch a rendition of the output numbers on from, when
// the last one of that output was after.
func (o Output) EpochsAfter(after int64) int64 {
	if o == OutputHEVC {
		return max(after, hevcEpochs)
	}
	return after
}

// HasEpoch reports an epoch number of the output's.
func (o Output) HasEpoch(epoch int64) bool { return (epoch > hevcEpochs) == (o == OutputHEVC) }

// Planner picks what a stream's outputs are, from the stream alone. Which of
// them a viewer is given is the hub's to say. Plan is the common output, which
// fits every viewer who joins later and leaves none without sound:
//
//   - video is passed through only when it is H.264, 8-bit 4:2:0,
//     progressive, with closed groups of pictures; anything else is
//     transcoded to that. Bit depth and chroma are StreamInfo.BitDepth and
//     StreamInfo.Chroma, and a stream that does not say (0, "") is
//     transcoded: High 10 or 4:2:2 H.264 passed through plays in almost no
//     client, and guessing wrong costs a channel that never plays where
//     guessing right saves a transcode;
//   - audio is always made AAC-LC stereo, also from AAC-LC: the encoder fills
//     the holes a source leaves in it, which stop a player.
//
// A stream no plan can package (AC-4 input, a codec the build cannot decode)
// is ErrUnsupportedSource.
type Planner interface {
	Plan(info StreamInfo) (RenditionPlan, error)
	// PlanHEVC is the plan of the channel's second output, a copy of its
	// H.265 video, and of its audio when that is AAC-LC with one or two
	// channels; false for a stream that has none a copy may pass.
	PlanHEVC(info StreamInfo) (RenditionPlan, bool)
	// CopyUnsafeReason is what a copy of the stream was found not to pass
	// (CopyUnsafeOpenGOP and the rest), "" when none was.
	CopyUnsafeReason(info StreamInfo) string
	// TooSlow takes that this server did not convert the stream by the plan as
	// fast as it comes, and reports whether it plans a smaller picture for it
	// from now on.
	TooSlow(info StreamInfo, plan RenditionPlan) bool
}

// Inventory is what a session's player may offer controls for. A rendition
// has one quality and the stream's primary audio, so a
// player shows no picker for either.
type Inventory struct {
	// Captions lists the in-band caption services the playlist declares
	// ("CC1", "SERVICE1").
	Captions []string
}

// Playlist is one answer to a media playlist fetch.
type Playlist struct {
	Body []byte
	// WindowStart and LiveEdge are when the first and last segment in Body
	// came, by the server's clock. Body itself carries no dates.
	WindowStart, LiveEdge time.Time
	// StartOffset is how far from its end Body tells a player to begin, in
	// whole seconds but for one with parts; 0 when it leaves that to the
	// player, as for a source that sends evenly.
	StartOffset time.Duration
	// Hold is how far from live a player should be to last the channel's gaps,
	// also while Body holds less than that; 0 for a source that sends evenly.
	Hold time.Duration
	// HoldBack is how far from live a player that comes now is to stay, where the target
	// duration in Body is longer than the channel's; 0 elsewhere. It can change, and what a
	// player was told may not (HoldBackAt). A worker never says one: a QuickRendition is not
	// packaged there.
	HoldBack time.Duration `json:"-"`
}

// Segment is one segment's bytes.
type Segment struct {
	io.ReadSeekCloser
	Size        int64
	ContentType string
}

// Rendition is a running packager for one output of an ingest: an FFmpeg
// process reading the ring and writing a rolling playlist and segments into
// its epoch's scratch directory.
//
// An epoch is one media playlist and the timeline in it. A restart of the
// process (the source dropped, the process died, its ring reader was
// lapped) starts again at a program map and a keyframe. While the stream
// keeps its shape the same playlist goes on after a discontinuity, so what
// a viewer could rewind to is still there. When the shape changed, a new
// epoch begins, and a fetch that names the one before is ErrEpochRetired:
// the player reloads the master playlist.
type Rendition interface {
	ID() string
	Plan() RenditionPlan
	Inventory() Inventory
	// Epoch is the current epoch; 0 until the first segment exists, or a part
	// of it that a player may begin on (QuickRendition).
	Epoch() int64
	// Ready is closed once the first epoch holds ReadySegments segments
	// and a media playlist a player can begin on (PackageRequest.Gap), or
	// the rendition ended first: a caller reads Err after it to tell which.
	Ready() <-chan struct{}
	// Master is the master playlist: one variant, pointing at the current
	// epoch's media playlist by a relative address. It is nil until the
	// first segment exists, which is before Ready; delivery answers a nil
	// master as a channel that is still starting.
	Master() []byte
	// Playlist is the epoch's media playlist cut to window (0 means the
	// newest LiveEdgeSegments only). Segment addresses in it are relative.
	Playlist(ctx context.Context, epoch int64, window time.Duration) (Playlist, error)
	// OpenSegment opens one segment of an epoch by the name the playlist
	// gave it. A name that is not exactly one the packager wrote is
	// ErrNotFound: the name never reaches the file system unchecked.
	OpenSegment(ctx context.Context, epoch int64, name string) (Segment, error)
	// Stop ends the process group, waits for it, and retires the epoch.
	Stop(ctx context.Context) error
	// Done is closed when the rendition has ended, with Err its reason:
	// nil after Stop, the cause its context ended with after that, and
	// otherwise one of
	// ErrStreamChanged, ErrPackagerFailed, ErrScratchFull,
	// ErrUnsupportedSource. ErrPackagerFailed is ErrRepeatingClip too when
	// RepeatingClip says so. The hub's reaction to each is in Hub's doc.
	Done() <-chan struct{}
	Err() error
	// RepeatingClip says whether the stream's clock, so far, jumped back
	// in a way that looks like its source sending a short clip in a loop.
	// It ends nothing: it is asked of a start that timed out, or of a
	// stream that failed, to say why (ErrRepeatingClip).
	RepeatingClip() bool
}

// StreamChangeError carries the program observed by the running packager.
// The hub uses it for the new plan or an unsupported source mark, including
// when the program changed before the first rendition became ready.
type StreamChangeError struct {
	Info  StreamInfo
	Cause error
}

func (e *StreamChangeError) Error() string { return e.Cause.Error() }
func (e *StreamChangeError) Unwrap() error { return e.Cause }

// PackageRequest starts a rendition.
type PackageRequest struct {
	// AfterEpoch keeps old segment addresses retired when a replan moves
	// this ingest to a different process.
	AfterEpoch int64
	IngestID   string
	Plan       RenditionPlan
	Info       StreamInfo
	// Input gives the ring a reader per epoch.
	Input func() RingReader
	// Window is how much the playlist keeps: the server's timeshift window.
	Window time.Duration
	// Gap is what RenditionStats.Gap was for this channel before, 0 when it
	// is not known. A rendition of a channel with a long one is ready a little
	// later, with enough for a player to last it.
	Gap time.Duration
}

// Packager turns a transport stream into rolling HLS.
//
// The context given to Start is the rendition's whole life, not the
// call's: the rendition runs until it ends or Stop. The hub passes the
// ingest's context, never a request's, or the first viewer's request ending
// would end the channel for everyone.
//
// A conversion that no executor has a place for now is a *FullError.
type Packager interface {
	Start(ctx context.Context, req PackageRequest) (Rendition, error)
}

// FullError refuses a conversion for want of a place. To a viewer it is the
// LimitConversions it wraps.
type FullError struct {
	// Frees reports whether the refused conversion could have the place of r,
	// one the same packager started, if r ended.
	Frees func(r Rendition) bool
}

func (e *FullError) Error() string { return e.Unwrap().Error() }
func (e *FullError) Unwrap() error { return &LimitError{Scope: LimitConversions} }

// ScratchUsage is what live segments hold on disk.
type ScratchUsage struct {
	Bytes, BudgetBytes int64
	Epochs             int
}

// Scratch is the directory tree live segments are written to on the executor
// (hls.Scratch), as the admin stream list reads it.
type Scratch interface{ Usage() ScratchUsage }
