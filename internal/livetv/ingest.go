package livetv

import (
	"context"
	"io"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TSPacketBytes is the size of a transport stream packet. Every block the
// live core passes between its parts is a whole number of packets.
const TSPacketBytes = 188

// Redial schedule of a feed whose upstream failed: these waits in turn, the
// last for every attempt past it, each jittered to between half and all of
// its value; a stream that died young climbs it two steps at a time, and
// one that held and dropped is redialed almost at once. The feed gives up
// once RedialBudget has passed without a valid stream. Every feed of a
// source also shares its few redials, and a source that asks to be slowed
// down is left alone for as long as it asks (the ingest package's pacing).
var RedialWaits = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}

const RedialBudget = 60 * time.Second

// ChromaFormat is a video stream's chroma subsampling.
type ChromaFormat string

const (
	Chroma420 ChromaFormat = "4:2:0"
	Chroma422 ChromaFormat = "4:2:2"
	Chroma444 ChromaFormat = "4:4:4"
)

// AAC profiles StreamInfo.AudioProfile names.
const (
	AudioProfileLC   = "lc"
	AudioProfileHE   = "he"
	AudioProfileHEv2 = "he_v2"
)

// CaptionServices records the in-band services seen on a video track.
// Bit zero represents CC1 or SERVICE1, respectively.
type CaptionServices struct {
	CEA608 uint8
	CEA708 uint64
}

// HDR video a stream may carry (StreamInfo.DynamicRange).
const (
	DynamicRangeHDR10 = "hdr10"
	DynamicRangeHLG   = "hlg"
)

// StreamInfo is what validation learned of a transport stream before a
// single block was passed on: it has sync, a program map, and these
// elementary streams.
type StreamInfo struct {
	// ProgramNumber and the elementary PIDs select the same streams in
	// the probe, the ring and FFmpeg. AudioType distinguishes ADTS AAC
	// from AAC with private framing.
	ProgramNumber, VideoPID, AudioPID uint16
	AudioType                         byte
	// OtherPrograms reports that the stream carries more than the one played.
	OtherPrograms bool
	// VideoCodec and AudioCodec as FFmpeg names them: h264, mpeg2video,
	// hevc; aac (ADTS), aac_latm (the multiplexed framing), ac3, eac3, mp2.
	// Empty audio means a stream with none.
	VideoCodec, AudioCodec string
	Width, Height          int
	Interlaced             bool
	// FrameRate in frames a second, 0 when the stream does not say.
	FrameRate float64
	// Captions reports in-band CEA-608 or CEA-708 captions.
	Captions CaptionServices
	// BitDepth is the video's bits a sample, 8 or 10 and the like; 0 when
	// validation did not learn it. Chroma is its chroma format; "" when it
	// did not. For H.264 and MPEG-2 both are in the sequence header, and
	// validation fills them whenever it read one: a planner passes video
	// through only when they say 8 and Chroma420.
	BitDepth int
	Chroma   ChromaFormat
	// DynamicRange is DynamicRangeHDR10 or DynamicRangeHLG for video that
	// says so in its headers (H.265 only); "" for SDR and when not said.
	DynamicRange string
	// AudioChannels is the audio's channel count, 0 when not learned, and
	// AudioProfile its AAC profile ("lc", "he", "he_v2"; "" for another
	// codec or when not learned). A planner passes audio through only for
	// AAC "lc" with one or two channels.
	AudioChannels int
	AudioProfile  string
	// Input is what the stream arrived as: InputTransportStream, or InputHLS
	// for a playlist channel read from HLS segments; "" when not said.
	Input string
	// VideoProfile and VideoLevel are H.264's or H.265's profile ("high",
	// "main10") and level times ten (40 for 4.0), or MPEG-2's profile; ""/0
	// when not read.
	// AudioSampleRate is the audio's samples a second, 0 when not read.
	// They describe the stream and decide no plan.
	VideoProfile    string
	VideoLevel      int
	AudioSampleRate int
	// AudioCoreProfile is the AAC profile an ADTS header, or the multiplexed
	// framing's configuration, names ("main", "lc", "ssr", "ltp"); "" for a
	// private stream's AAC or when not read. It is the
	// core of the audio: HE-AAC signaled implicitly names its LC core, so
	// "lc" here means AAC-LC or HE-AAC, never more than that.
	AudioCoreProfile string
	// ChannelID is the channel the stream is of. The hub sets it on what the
	// feed reports; it decides no plan, and keys what a planner remembers of
	// a channel's stream, so one channel's verdict is not another's.
	ChannelID string
	// LocatorVersion identifies the address the feeder opened. A late
	// packager verdict applies only to that address.
	LocatorVersion time.Time
}

// Is4K reports a picture as wide or as high as 2160p, as library playback
// measures it.
func (i StreamInfo) Is4K() bool { return i.Width >= 3840 || i.Height >= 2160 }

// Stream is one open upstream connection giving a validated transport
// stream. Read returns whole packets: every read's length is a multiple of
// TSPacketBytes, starting on a sync byte. Close ends the connection and, for
// a tuner, frees the tuner.
type Stream interface {
	io.ReadCloser
	Info() StreamInfo
}

// TestResult is what a source answers to a test, which opens no stream.
type TestResult struct {
	// OK is false with a Failure code (FailureUnreachable and the like).
	OK      bool
	Failure string
	// Channels is how many channels the source lists, and Capacity how many
	// streams it says it serves at once (0 when it does not say).
	Channels, Capacity int
	Rejected           map[RejectReason]int
	// DeviceID and Model describe a tuner.
	DeviceID, Model string
}

// Adapter is everything the server does with one kind of source. It is the
// only code that reads a source's lineup and streams, and it does so through a
// client of its own per (source id, config generation) that checks scheme,
// host and address before every connection and every redirect (GuardedClient).
//
// Two adapters exist: tv.SourceKindTuner and tv.SourceKindPlaylist. A
// playlist channel may be a transport stream or an HLS playlist of
// transport stream segments (clear, or AES-128 with the key itself); the
// playlist adapter reads either into one transport stream, and nothing
// past it changes.
type Adapter interface {
	Kind() tv.SourceKind
	// Test reaches the source and reads its lineup, and says what it found.
	// A source that cannot be read is a TestResult with OK false, not an
	// error; an error is a failure of the server's own.
	Test(ctx context.Context, source SourceRef, config SourceConfig) (TestResult, error)
	// Lineup reads the channels the source lists now. It never opens a
	// stream. For a playlist it reads the document, parses it and keys it
	// (ChannelKeys).
	Lineup(ctx context.Context, source SourceRef, config SourceConfig) (Lineup, error)
	// Open connects to one channel and returns once its transport stream is
	// valid: sync found and a program map read, within a bounded number of
	// bytes and seconds. A playlist channel whose address answers with an
	// HLS playlist of transport stream segments is read into one. A channel
	// that was read and is of a kind the server cannot play (codecs it
	// cannot take, live segments in fragmented MP4, encryption it cannot
	// read) is ErrUnsupportedSource; a refusal is ErrUpstreamDenied; a tuner
	// with every tuner in use is a *LimitError with LimitSource. Anything
	// that may pass is ErrUpstreamUnavailable, and ErrStreamUnreadable when
	// the source did answer, with something that cannot be played: a
	// finished clip, a broken playlist, a stream without a program.
	Open(ctx context.Context, source SourceRef, config SourceConfig, locator Secret) (Stream, error)
	// Forget closes the idle connections of a source's generation, when its
	// config changed or it was deleted.
	Forget(source SourceRef)
}

// SourceRef names a source's transport pool.
type SourceRef struct {
	ID               string
	ConfigGeneration int64
}

// DiscoveredTuner is a tuner found on the server's network.
type DiscoveredTuner struct {
	DeviceID, Model string
	BaseURL         Secret
	TunerCount      int
	// AlreadyAdded names the source that has this device, when one does.
	AlreadyAdded string
}

// Discoverer finds tuners on the server's own network. Only the tuner
// adapter implements it; a playlist has no discovery.
type Discoverer interface {
	Discover(ctx context.Context) ([]DiscoveredTuner, error)
}

// Adapters gives the adapter of a kind.
type Adapters interface {
	Adapter(kind tv.SourceKind) (Adapter, bool)
}

// FeedState is where a feed is in its life.
type FeedState string

const (
	FeedStarting     FeedState = "starting"
	FeedReady        FeedState = "ready"
	FeedReconnecting FeedState = "reconnecting"
	// FeedEnded is final: the context ended, or the upstream failed for good.
	FeedEnded FeedState = "ended"
)

// FeedTarget is the channel a feed reads.
type FeedTarget struct {
	Source    SourceRef
	Kind      tv.SourceKind
	ChannelID string
	// Enough, when set, is asked at the feed's first open once the video is
	// known: true when nobody waits for more, so that the audio's details, of
	// which only the codec is known by then, hold nothing up. It is called from
	// the feed's goroutine, for each packet read until it says so.
	Enough func(StreamInfo) bool
}

// BlockWriter takes transport stream blocks: whole packets, in order. It
// must not keep p after it returns.
type BlockWriter interface {
	WriteBlocks(p []byte) error
}

// Feeder runs one channel's upstream for as long as ctx lives: it opens the
// stream (Adapter.Open, with the config and locator it reads from the
// SourceStore), copies blocks to w, and when the upstream drops redials on
// RedialWaits until RedialBudget is spent, within its source's pacing. A
// watchdog treats a stream that sends nothing for 10 seconds as dropped.
//
// It calls notify on every change of state, with the stream's info once it
// is ready (and again after a redial, since a stream can come back
// different). It returns nil when ctx ended and the permanent or
// budget-spent error otherwise. It opens at most one connection at a time,
// which is what lets the hub count one feed as one slot of the source's
// limit.
type Feeder interface {
	Feed(ctx context.Context, target FeedTarget, w BlockWriter, notify func(FeedState, StreamInfo)) error
}
