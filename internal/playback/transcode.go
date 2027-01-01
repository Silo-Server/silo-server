package playback

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback/dovirpu"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

func init() {
	// Register .m4s so http.ServeFile sets the correct Content-Type for
	// fMP4 HLS segments. Go's default MIME database does not include it.
	_ = mime.AddExtensionType(".m4s", "video/mp4")
	// Pin .ts for MPEG-TS HLS segments: the system database Go reads first
	// (shared-mime-info, as in the server image) lists .ts as Qt Linguist
	// text before video/mp2t.
	_ = mime.AddExtensionType(".ts", mimeVideoMPEGTS)
}

// TranscodeOpts holds configuration for an HLS transcode session.
type TranscodeOpts struct {
	InputPath string
	OutputDir string // e.g., /tmp/silo-transcode/{session_id}/
	// subtitleFilterInputPath is the libass subtitles filter's input: the
	// burn-in track staged on its own (subtitleFilterFontsDir set), or a
	// parser-safe local alias of the media file. FFmpeg still opens InputPath
	// as the media input.
	subtitleFilterInputPath string
	// subtitleFilterFontsDir holds the source's attached fonts when the
	// burn-in track is staged (stageBurnInSubtitle); empty otherwise.
	subtitleFilterFontsDir string
	// OutputSubdir is the signed, root-relative reconstruction directory. Empty
	// retains the legacy flat {session_id} layout.
	OutputSubdir         string
	TranscodeTransportID string
	SessionID            string
	// PlaybackSessionID is the playback session a transcode node runs this
	// process for, when SessionID is the node's transport id. Log lines are
	// filed under it (LogSessionID) so the session's logs include the node's.
	// Empty means SessionID is the playback session or the job's own id.
	PlaybackSessionID    string
	SourceVideoCodec     string
	SourceVideoProfile   string
	SourceVideoBitDepth  int
	VideoBitstreamFilter string // validated copy-mode BSF: DV7ToHDR10BitstreamFilter
	VideoSampleEntry     string // allowlisted copy-HLS sample entry: dvh1 or hvc1
	// SourceVideoProgressive reports that the catalog has a video track for
	// the source and that track is not flagged interlaced. The flag needs an
	// interlaced field order from the probe, so a track whose field order is
	// unknown counts as progressive. VAAPI and QSV then skip deinterlace_vaapi,
	// which copies every progressive frame through VPP and drops its reference
	// frames. False, for an interlaced or unprobed source or a caller that
	// predates the field, keeps the hardware deinterlacer.
	SourceVideoProgressive bool
	// SourceVideoWidth and SourceVideoHeight are the catalog's coded size of
	// the source's first video track, or zero when unknown. A CUDA-decoded
	// NVENC transcode ends its graph at the output size they give, so a
	// mid-stream size or format change cannot reach the encoder (see
	// pinNVENCOutputSize).
	SourceVideoWidth  int
	SourceVideoHeight int
	// SourceVideoAspectRatio is the catalog's display aspect ratio string for
	// the first video track (e.g. "40:17", "16:9"), or "" when unknown.
	// Anamorphic h264_videotoolbox encodes use it with the post-scale coded
	// size to restore the sample aspect ratio that VideoToolbox omits from the
	// H.264 SPS VUI.
	SourceVideoAspectRatio string
	// VideoRange is the HLS VIDEO-RANGE a copy remux's subtitle rendition
	// variant names (CopyHLSVideoRange): "", PQ, or HLG.
	VideoRange string
	// CopyVideoMPEGTS packages copied video in MPEG-TS instead of fMP4. It is
	// durable because the segment extension and bytes must survive restarts.
	CopyVideoMPEGTS bool
	// CopyAudioCodec is the codec of the source audio track a "copy"
	// TargetCodecAudio keeps. fMP4 segments add aac_adtstoasc for a copied AAC
	// track; empty (older recipes and tokens) keeps the plain copy. It is
	// durable because reconstruction must write the same segment bytes.
	CopyAudioCodec string
	// KeyframePlaylist serves a copy-video stream as one complete VOD
	// playlist planned from the source's keyframe index, instead of FFmpeg's
	// growing playlist (#1466): from the beginning, or from a resume's
	// resolved origin. It is durable because a reconstructed session must
	// keep serving the playlist the player already has.
	KeyframePlaylist bool
	// KeyframePlanned reports that the session serves a keyframe plan, which
	// KeyframePlaylist only asks for: a copy that can't be planned keeps
	// FFmpeg's playlist. StartTranscode sets it from the plan it resolved,
	// whatever the caller passed. It is durable so a node-backed session's
	// recipe records which playlist the node served (#4044).
	KeyframePlanned bool
	// KeyframePlanResume records that a resume serves a keyframe plan. A
	// resume's plan numbers and cuts segments differently from FFmpeg's
	// playlist. This flag also identifies planned resumes in older recipes
	// that predate KeyframePlanned. A rebuild honors either flag.
	KeyframePlanResume bool
	// KeyframePlanTimeline is a planned session's timeline offset
	// (copyGroupAssembler.timeline), once its first run has set it. A start
	// that carries it, a move of the session to another node, gives the new
	// plan that timeline instead of letting the new node's first run decide,
	// so the segments it writes line up with the ones the player has. It is
	// durable for that move; a node reports it in its start response.
	KeyframePlanTimeline *float64
	// Reconstructed marks a session rebuilt from its recipe after its server
	// or node lost it. It isn't durable: each rebuild sets it.
	Reconstructed bool
	SeekSeconds   float64
	// StreamOriginSeconds is the keyframe timestamp at which a copy-video
	// stream actually begins. SeekSeconds remains the client-requested -ss so
	// FFmpeg performs exactly one demuxer seek; this origin keeps response and
	// reconstruction timelines aligned with the resulting media pre-roll.
	StreamOriginSeconds float64
	// CopySeekAnchorResolved distinguishes a valid zero-second origin from
	// older/shared recipes that never resolved a copy seek anchor.
	CopySeekAnchorResolved  bool
	TargetResolution        string // e.g., 1080p, 720p
	TargetCodecVideo        string // e.g., h264 (or hevc if allowed)
	TargetCodecAudio        string // e.g., aac
	SegmentDuration         int    // seconds, default 6
	SegmentRetentionSeconds int    // downloaded media retained behind the client; 0 disables pruning
	StartSegmentNumber      int    // -hls_segment_start_number, default 0
	FFmpegPath              string // optional explicit ffmpeg binary path
	HWAccel                 string // auto, qsv, vaapi, nvenc, videotoolbox, none
	// EncoderHWAccel reports a remote executor's actual video encoder when
	// HWAccel remains a GPU backend for tone mapping. Execution re-derives it.
	EncoderHWAccel string
	HWDevice       string // e.g., /dev/dri/renderD128 (default if empty)
	// AvoidHWDevice asks the initial multi-device allocator to prefer any other
	// present render device. It is a process-local startup hint used after an
	// early GPU failure; the selected concrete device remains fully reserved and
	// is the value frozen into the session recipe.
	AvoidHWDevice string
	// SoftwareVideoDecode keeps a hardware encoder while decoding the source
	// on the CPU. Intel's VAAPI/QSV decoders cannot accept 10-bit AVC, but the
	// decoded frames can still be converted to NV12, uploaded, and encoded by
	// QSV/VAAPI. The flag is frozen into recipe cards so restarts do not put the
	// unsupported hardware decoder back.
	SoftwareVideoDecode bool
	// nvencSoftwareDecode lets the automatic pipeline's mixed stage keep NVENC
	// encoding for a CPU-decoded source. Without it, NVENC plus
	// SoftwareVideoDecode resolves to libx264, which remains the rule for an
	// explicit NVENC setting. It is deliberately unexported so recipe cards and
	// stream tokens never freeze it: a reconstruct under auto rebuilds the
	// pipeline and derives it again from live configuration.
	nvencSoftwareDecode bool
	// Only the fresh generation can decode High 10 on CUDA. Keep the
	// identity of the file whose first frame passed the source check.
	nvdecHigh10 os.FileInfo
	// On a cold device, verify one rotated frame in the same CUDA context.
	high10ProbeKey string
	// gpuCompositeFailed moves NVENC bitmap subtitle burn-in from overlay_cuda
	// to the CPU composite after a generation that composited on CUDA could
	// not configure its filter graph (see gpuCompositeFailure). Hardware
	// decode and NVENC stay. Unexported like nvencSoftwareDecode, so a fresh
	// start probes overlay_cuda again.
	gpuCompositeFailed bool
	// A failed subtitle scaler keeps the original decoder, encoder and
	// compositor. Retry with the stock scaler for the rest of this session.
	gpuSubtitleScaleFailed bool
	// gpuDecodeFailed moves a running QSV or VAAPI session to CPU decode after
	// its GPU-decoded generation failed (see gpuDecodeFailedFilterSetupLocked).
	// On VAAPI it also stops FFmpeg rotating the CPU-decoded frames by the
	// source's display matrix: FFmpeg never rotates hardware frames, so the
	// segments already served are in coded orientation. QSV always passes
	// -noautorotate. It is deliberately unexported and leaves
	// SoftwareVideoDecode alone, so a recipe card or stream token written from
	// the live options still records GPU decode and a reconstruct produces the
	// same orientation.
	gpuDecodeFailed bool
	// softwareEncode retains a frozen GPU tone-map graph while its final
	// SDR frames feed a software encoder: libx265 on a device without HEVC
	// encoding, or either codec on a VAAPI device with no capped rate
	// control. It is derived again on reconstruction.
	softwareEncode bool
	// vaapiRateControl is the capped rate-control mode the selected VAAPI
	// device offers for the target encoder ("VBR" or "CBR"; empty for an
	// uncapped encode); see resolveVAAPIRateControl. Derived on every start.
	vaapiRateControl string
	// vulkanQueue belongs to one fresh startup attempt. Never freeze it in
	// a recipe or try it on an unobserved restart.
	vulkanQueue bool
	// The retry uses the original renderer but keeps partial segments private.
	vulkanQueueRetry bool
	// hwDeinterlaceFilter is the verified GPU deinterlace filter expression
	// selected for this hardware-decoded SDR run (empty when unsupported or
	// unneeded); see resolveHardwareDeinterlace. Derived on every start.
	hwDeinterlaceFilter   string
	hwDeinterlaceResolved bool
	// vtOrientation records the probed display orientation for anamorphic
	// h264_videotoolbox encodes so quarter-turn autorotation adjusts SAR and
	// uncertain orientation omits the override. Derived on every start.
	vtOrientation vtSourceOrientation
	// A surface probe skips the geometry check required for CPU autorotation.
	vtOrientationFromSurface bool
	// preparedFileEncode marks a single-file download encode. Nothing waits on
	// it in real time, so it trades encode speed for quality; HLS never sets it.
	preparedFileEncode bool
	// copyGroupPrefix is set for a keyframe-planned session's FFmpeg run: it
	// cuts at every keyframe into <prefix>NNNNNN groups, with the segments'
	// extension, that the session joins into the planned segments
	// (copy_group_assembler.go). Derived per run, never frozen into a recipe.
	copyGroupPrefix string
	// nvencOverlayCUDAState snapshots whether this command build uses GPU
	// overlay_cuda (0 = unset, 1 = disabled, 2 = enabled) so appendHWAccelArgs
	// and appendVideoFilterArgs always agree within a single command build.
	nvencOverlayCUDAState uint8
	// gpuTextSubtitleState snapshots whether this command build renders text
	// subtitles on CUDA, OpenCL or VideoToolbox surfaces (0 = unset, 1 = disabled, 2 = enabled) so
	// appendHWAccelArgs, appendVideoArgs, and appendVideoFilterArgs agree.
	gpuTextSubtitleState uint8
	// bitmapFitResolved and bitmapFit record, once per start, whether bitmap
	// burn-in fits the PGS canvas to the frame (see fitsBitmapSubtitle), so a
	// seek restart cannot move the subtitle when a scale probe that gave no
	// answer at the start answers later. See resolveBitmapSubtitleFit.
	bitmapFitResolved          bool
	bitmapFit                  bool
	ToneMapPolicy              tonemap.Policy
	ToneMapMode                tonemap.Mode
	ToneMapSourceKind          tonemap.SourceKind
	ToneMapFilter              string
	ToneMapRecipeVersion       string
	CopyFMP4RecipeVersion      string
	ToneMapPreflightRequired   bool
	ToneMapSourceRevision      tonemap.SourceRevision
	ToneMapDVConfigPresent     bool
	ToneMapDVBLCompatIDPresent bool
	ToneMapDVBLPresent         bool
	ToneMapDVRPUPresent        bool
	// profile81RPU says the graph applies the live track's Profile 8.1 RPU;
	// resolveToneMapSource sets it on every start. It is never frozen into a
	// recipe: the frozen source stays plain PQ, so a node running an older
	// build still converts it, from the base layer.
	profile81RPU       bool
	SubtitleTrackIndex int // -1 = no subtitles
	SubtitleBurnIn     bool
	// SubtitleCodec is the probed codec of the burn-in track (e.g. "subrip",
	// "hdmv_pgs_subtitle"). Bitmap codecs (PGS/DVD/DVB) select the overlay
	// filter_complex pipeline; text codecs use the libass subtitles filter.
	// Empty preserves the legacy text path for callers minted before the field.
	SubtitleCodec string
	// SubtitleRendition emits the selected embedded text track
	// (SubtitleTrackIndex, never burned in) from this same ffmpeg process as
	// the WebVTT subtitle rendition of its HLS playlist, for a transcode or
	// an HLS copy remux. See subtitle_rendition.go.
	SubtitleRendition bool
	// SubtitleRenditionTracks, with SubtitleRendition, lists every embedded
	// text track as a rendition of its own, read on demand through the
	// source's index instead of by this ffmpeg process; SubtitleTrackIndex then
	// only names the selected one. See subtitle_rendition_tracks.go.
	SubtitleRenditionTracks []SubtitleRenditionTrack
	// SubtitleRenditionSource is the source version the on-demand renditions
	// were planned from; segments are read from that version only.
	SubtitleRenditionSource SubtitleRenditionSource
	// MediaFileID is the catalog file InputPath is, or 0 when unknown. On-demand
	// subtitle renditions find the file's kept tracks by it.
	MediaFileID int
	// subtitleCueFile is the per-generation cue file the rendition output
	// writes. Process-local: every start and restart derives its own.
	subtitleCueFile string
	// PreparedTracks selects the multi-track stream layout of a prepared
	// download (PrepareFile only). Nil keeps the legacy single-audio,
	// subtitle-free layout that older artifacts were encoded with.
	PreparedTracks  *PreparedTracks
	AudioTrackIndex int // -1 = default (first track), >= 0 = specific track
	// RequireAudioTrack rejects sources missing the negotiated audio ordinal.
	RequireAudioTrack bool
	// AudioOnly marks a prepared download of an audiobook or podcast, whose
	// only picture is cover art, so its prepared file maps no video
	// (appendPreparedVideoMap). Streaming never sets it.
	AudioOnly bool
	// AudiobookFiles, when set, makes the run an audio-only HLS stream of a
	// book: FFmpeg reads these files in order as one timeline instead of
	// InputPath, and writes AAC in MPEG-TS segments (buildAudiobookHLSArgs).
	// Audiobookshelf-compatible transcoded playback sets it. Its recipe card
	// carries the files under PlayAudiobookHLSV1, so a transcode node that
	// lost the run rebuilds it from the card.
	AudiobookFiles []AudiobookFile
	// SourceAudioChannels is the selected source stream's channel count. Zero
	// means unknown and deliberately disables stereo downmix gain: boosting an
	// already-stereo stream would change its authored level.
	SourceAudioChannels int
	// TargetAudioChannels selects mono (1), stereo (2/default), or 5.1 (6+)
	// output. Ignored for copy/passthrough audio targets.
	TargetAudioChannels int
	// TargetAudioBitrateKbps caps an encoded audio stream. Zero selects the
	// layout-appropriate AAC default. Ignored for copy/passthrough targets.
	TargetAudioBitrateKbps int
	TargetBitrateKbps      int     // max video bitrate in kbps; 0 = CRF-only (no cap)
	TotalDuration          float64 // total media duration in seconds (for VOD manifest)
	// SourceFrameRate is the source video's frame rate, used for FPS-aware
	// HLS GOP sizing and prepared-download progress reporting. Zero when
	// unknown (HLS falls back to 30 fps).
	SourceFrameRate float64
	// TranscodePreset selects the live SDR transcode speed/quality tier
	// ("speed", "balanced" [default], or "quality"). Empty or unrecognized
	// values resolve to TranscodePresetBalanced.
	TranscodePreset string
	// sdrCaps snapshots probed SDR filter and encoder capabilities once per
	// start so command builders stay pure and deterministic. Derived on every
	// start, never frozen into recipe cards or stream tokens.
	sdrCaps   sdrCapabilityState
	FastStart bool // fresh start: shorter hardware manifest lead
	// ThrottleSeconds is the resolved forward-buffer policy for this session.
	// Zero disables throttling. It is durable so a remote executor can preserve
	// the API server's policy across node reconstruction without reading settings.
	ThrottleSeconds int
	NodeType        string
	ExecutionMode   string
	FFmpegLogSink   FFmpegLogSink

	// HLSVariableSubstitution is the client's hls_variable_substitution_v1
	// delivery feature: the playlists the server builds and FFmpeg's real
	// playlist carry a credential-sized query once through EXT-X-DEFINE
	// instead of on every segment URI. Without it every playlist stays
	// literal. It changes playlist text only, never media bytes.
	HLSVariableSubstitution bool
	// PrepareProgressSink receives PrepareFile's live encode progress. Like
	// the log sink it is process-local and never frozen into a recipe.
	PrepareProgressSink PrepareProgressSink
}

// DV7ToHDR10BitstreamFilter turns a Dolby Vision stream into its plain HDR10
// base layer during a copy-mode remux. dovi_rpu removes the Dolby Vision
// configuration and RPUs. A single-track Profile 7 stream also interleaves its
// enhancement layer as NAL unit type 63 in the same video stream, which stream
// mapping cannot separate, so filter_units removes those units.
const DV7ToHDR10BitstreamFilter = "dovi_rpu=strip=1,filter_units=remove_types=63"

// DV7ToDV81BitstreamFilter keeps a single-track Profile 7 stream's RPUs and
// removes only its enhancement layer. The session then converts each served
// fMP4 segment's RPUs to Profile 8.1 in place (see dovirpu), so a client that
// takes Profile 8.1 gets Dolby Vision instead of the HDR10 strip.
const DV7ToDV81BitstreamFilter = "filter_units=remove_types=63"

// CopyFMP4RecipeVersion identifies the byte-affecting copy-video HLS recipe.
// Remote starts attest it so rolling clusters never silently mix the old
// timestamp/bitstream recipe with the Jellyfin-compatible fMP4 recipe.
const CopyFMP4RecipeVersion = "2"

const (
	VideoSampleEntryDVH1 = "dvh1"
	VideoSampleEntryHVC1 = "hvc1"
)

func validVideoSampleEntry(value string) bool {
	return value == "" || value == VideoSampleEntryDVH1 || value == VideoSampleEntryHVC1
}

// VideoSampleEntryForDVCopy returns the sample entry a copy-video HLS session
// should tag when it preserves a Dolby Vision source as-is: dvh1 for the
// single-layer HEVC profiles (5 and 8), whose DOVI configuration record
// survives the copy and whose consumers key decoder selection off the sample
// entry. Every other profile keeps ffmpeg's default labeling.
func VideoSampleEntryForDVCopy(dvProfile int) string {
	if dvProfile == 5 || dvProfile == 8 {
		return VideoSampleEntryDVH1
	}
	return ""
}

const (
	// TranscodePresetSpeed prioritizes throughput, concurrency, and fast startup.
	TranscodePresetSpeed = "speed"
	// TranscodePresetBalanced is the default speed/quality tier.
	TranscodePresetBalanced = "balanced"
	// TranscodePresetQuality prioritizes visual fidelity at higher compute cost.
	TranscodePresetQuality = "quality"
)

// NormalizeTranscodePreset canonicalizes a configured or recipe transcode
// preset, defaulting empty or unrecognized values to TranscodePresetBalanced.
func NormalizeTranscodePreset(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case TranscodePresetSpeed:
		return TranscodePresetSpeed
	case TranscodePresetQuality:
		return TranscodePresetQuality
	default:
		return TranscodePresetBalanced
	}
}

const (
	transcodeCodecH264       = "h264"
	transcodeCodecHEVC       = "hevc"
	HWAccelNone              = "none"
	HWAccelAuto              = "auto"
	transcodeHWQSV           = "qsv"
	transcodeHWVAAPI         = "vaapi"
	transcodeHWNVENC         = "nvenc"
	transcodeHWVideoToolbox  = "videotoolbox"
	transcodeHWNone          = "none"
	transcodeResolution480p  = "480p"
	transcodeResolution720p  = "720p"
	transcodeResolution1080p = "1080p"
	transcodeResolution2160p = "2160p"
	// vaapiHWDeviceAlias names the VAAPI device every non-QSV hardware command
	// line declares; filter graphs and probes reference it by this alias.
	vaapiHWDeviceAlias = "hw"
	// nvencFilterDeviceAlias names the CUDA device an NVENC command
	// line declares for its hwupload filter.
	nvencFilterDeviceAlias = "cu"
)

// ErrTranscodeCleanupFailed reports that stale or inherited transcode output
// could not be removed before starting a reconstructed or replacement
// generation. Callers must propagate this failure rather than falling through
// to a fresh start in the same output directory or tearing down retryable
// playback state.
var ErrTranscodeCleanupFailed = errors.New("clean transcode output failed")

// ErrManifestRestartInProgress wraps ErrManifestNotReady when a manifest read
// arrives while a generation restart is actively in flight so callers answer
// 503 without tearing down the playback session.
var ErrManifestRestartInProgress = fmt.Errorf("%w: restart in progress", ErrManifestNotReady)

// ErrSegmentDirUnavailable reports that the transcode output directory is
// temporarily inaccessible (for example due to directory permissions on
// OpenRoot), so segment handlers answer with a retryable 503 instead of a 404
// or generic 500.
var ErrSegmentDirUnavailable = errors.New("transcode output directory unavailable")

// TranscodeSession manages a running ffmpeg HLS transcode process.
type TranscodeSession struct {
	high10Frame          *boundedTailBuffer
	high10Ready          chan struct{}
	cmd                  *exec.Cmd
	cancel               context.CancelFunc
	opts                 TranscodeOpts
	outputDir            string
	running              bool
	restarting           *restartFlight
	waitErr              error
	stderr               *boundedTailBuffer
	mu                   sync.Mutex
	done                 chan struct{} // closed when the monitor goroutine finishes
	stdinPipe            io.WriteCloser
	lastRequestedSegment int
	lastCompletedSegment int
	lastPruneFloor       int
	lastPruneHighWater   int
	segmentPruneRunning  bool
	pruneBeforeStart     bool
	copyDurationMu       sync.Mutex
	copyDurationIndex    copyManifestDurationIndex
	copyTimelineMu       sync.Mutex
	copyTimeline         observedCopyTimeline
	parsedPlaylist       atomic.Pointer[parsedManifest]
	segmentGeneration    uint64
	segmentIncarnation   string
	// segmentAudioRecipe is the audioRecipeKey of the run that owns the
	// segments on disk. It is separate from opts because an audio switch
	// changes opts before it restarts FFmpeg. StartTranscode sets it, then only
	// the restart in flight reads or writes it.
	segmentAudioRecipe string
	// segmentRecipes records the emittedStreamRecipe that produced each segment
	// currently kept on disk in outputDir so restarts invalidate incompatible
	// encoded segments even across non-adjacent generations while preserving
	// compatible reuse. Only the active restart flight reads or writes it.
	segmentRecipes map[int]emittedStreamRecipe
	// staleCleanupPending is set under mu when an incompatible restart cleanup
	// fails (for example due to directory permissions) so segment reads refuse
	// uncleaned stale files and subsequent restarts retry cleanup until it
	// succeeds.
	staleCleanupPending  bool
	pendingCleanupSince  time.Time
	pendingCleanupTarget *SegmentRecoveryTarget
	// dv81Converted maps each media segment a DV7ToDV81BitstreamFilter
	// session has rewritten to the segmentGeneration it was rewritten in, so
	// a repeat request does not re-read it. dv81Mu guards it and serializes
	// the rewrites; it is never held with mu. dv81Track is the video track
	// read from init.mp4, which a restart of the same recipe does not change,
	// so media segments never reopen init.mp4 once it is known.
	dv81Mu             sync.Mutex
	dv81Converted      map[string]uint64
	dv81Track          dovirpu.Track
	throttler          *TranscodeThrottler
	stderrLinesLogged  int
	stderrBytesLogged  int
	stderrDroppedLines int
	stderrCapLogged    bool
	restartCount       int
	stderrLineIndex    int
	stderrWriter       *ffmpegStderrWriter
	restartHook        func(context.Context)
	// generationStartedAt is when the currently-owning ffmpeg process was
	// spawned. Output in the shared directory older than this timestamp was
	// written by a previous generation (or a previous session sharing the
	// directory) and describes media this process has not produced yet.
	generationStartedAt time.Time
	// servedEarly keeps a first segment available after its admission window closes.
	servedEarly bool
	// inheritedManifest is the stream.m3u8 an earlier generation left in the
	// output directory before this process spawned, or nil. FFmpeg replaces the
	// playlist through a temp file and rename on every write, so a manifest that
	// is still this same file was not written by the current process.
	inheritedManifest os.FileInfo
	// firstPlaylist can wake a fresh remux wait. The files still decide readiness.
	firstPlaylist <-chan struct{}
	// hwWorkloadDevice is the device this session's GPU workload is counted
	// against, or empty when it holds none. Each replacement ffmpeg process
	// reacquires this same device rather than re-running selection, so a restart
	// keeps its GPU affinity and stays visible in per-device reporting.
	hwWorkloadDevice string
	// copyPlan is the planned segment list served instead of FFmpeg's
	// playlist, or nil. It is fixed when the session starts.
	copyPlan *copySegmentPlan
	// copyGroups joins FFmpeg's keyframe groups into the planned segments;
	// set with copyPlan.
	copyGroups *copyGroupAssembler
	// planStreamOrigin and planSeekAnchorResolved are the first run's copy
	// seek anchor, which RecipeOpts restores for a planned session.
	planStreamOrigin       float64
	planSeekAnchorResolved bool
	// planResumeSeconds is the position a resume's plan was asked for (the
	// first run's requested seek), or 0 for a plan from the start. The
	// source-aligned playlist starts the player there.
	planResumeSeconds float64
	// subtitleSpans lists each generation's subtitle rendition cue file,
	// oldest first, including those an earlier session recorded in the same
	// output directory. Guarded by mu.
	subtitleSpans []subtitleCueSpan
	// subtitleCueBase is added to segmentGeneration to number cue files, so
	// a session rebuilt on an output directory never reuses a recorded name.
	subtitleCueBase uint64
	// subtitleRecordMu serializes writes of the span record.
	subtitleRecordMu sync.Mutex
	// outputRemoved is set once shutdown removes the output directory, so a
	// late span record write cannot recreate files in it. Guarded by mu.
	outputRemoved bool
	// subtitleOriginMu serializes observations of a span's origin, so
	// concurrent subtitle requests share one ffprobe run.
	subtitleOriginMu sync.Mutex
	// closing is set once Close or CloseProcess begins. It is terminal: from
	// then on no restart publishes a generation and no throttler is armed.
	closing bool
	// streamEnd is the media's last segment, learned when an FFmpeg reads
	// its input to the end (see learnStreamEnd). It outlives later
	// generations, since the media does not grow, and holds for the audio
	// track it was learned with. Guarded by mu.
	streamEnd learnedStreamEnd
	// requestFrontier is the highest media segment requested from the
	// current FFmpeg run, and segmentWaiters counts the requests that
	// are waiting for each media segment or restarting FFmpeg for it. An
	// encoded session reads both to tell a player's parallel prefetch from a
	// seek (see segment_prefetch.go). Guarded by mu.
	requestFrontier int
	segmentWaiters  map[int]int
	// unplacedSegment is a copied segment requested before FFmpeg's playlist
	// could place it, and unplacedSegmentAt when. The throttler reads both, and
	// segmentWaiters, for a copy (awaitedCopySegment). Guarded by mu.
	unplacedSegment   int
	unplacedSegmentAt time.Time
}

// learnedStreamEnd is the last segment of an encoded transcode's media.
type learnedStreamEnd struct {
	known bool
	// segment is the last segment that exists. Segments after it are past
	// the end.
	segment int
	// seconds is where the media ends, set when a run wrote that last
	// segment; zero when only a run that wrote nothing bounded it.
	seconds float64
	// plannedSeconds is the stored duration that run was planned with.
	plannedSeconds float64
	// readSince is when that run started: it read the file as it was then.
	readSince time.Time
	// audioTrack is the AudioTrackIndex the end was learned with. Another
	// track can run longer.
	audioTrack int
}

// NewTranscodeSessionForTest exposes only the output directory needed by tests
// in other packages that exercise the mounted transcode-node media routes.
func NewTranscodeSessionForTest(outputDir string) *TranscodeSession {
	return &TranscodeSession{outputDir: outputDir}
}

// NewExitedTranscodeSessionForTest returns a session whose FFmpeg has already
// exited with exitErr, so tests in other packages can drive the exit monitor.
func NewExitedTranscodeSessionForTest(outputDir string, exitErr error) *TranscodeSession {
	done := make(chan struct{})
	close(done)
	return &TranscodeSession{outputDir: outputDir, done: done, waitErr: exitErr}
}

// SetRestartHook registers a callback fired after every successful Restart.
// The owning handler uses it to re-arm the transcode throttler and the exit
// monitor; firing it from Restart itself keeps every restart caller (web
// segment recovery, audio switch, jellycompat seek) consistent. The callback's
// context ends when the new FFmpeg process is closed or restartHookTimeout
// passes, and anything in it that can block must honor that context.
func (s *TranscodeSession) SetRestartHook(fn func(context.Context)) {
	s.mu.Lock()
	s.restartHook = fn
	s.mu.Unlock()
}

// SegmentProgress describes the media ffmpeg has actually produced on disk.
type SegmentProgress struct {
	ProducedHead    int
	LastProducedAt  time.Time
	ManifestModTime time.Time
	// GenerationStartedAt is when the ffmpeg process that currently owns the
	// output directory was spawned. It is the zero time for sessions that never
	// started a process. Output stamped before it belongs to an earlier
	// generation and must not be read as this process's progress.
	GenerationStartedAt  time.Time
	HasManifest          bool
	Running              bool
	Restarting           bool
	StartSegmentNumber   int
	SegmentDuration      int
	LastRequestedSegment int
	// LastCompletedSegment is the highest segment the client finished
	// downloading in the current generation, read with the rest.
	LastCompletedSegment int
	// Failed is a stopped FFmpeg that exited with an error, read with the
	// rest so a restart cannot clear it between reads.
	Failed bool
	// copySegments is FFmpeg's playlist for a copy without a keyframe plan,
	// the one ProducedHead was read from: a copied segment lasts as long as
	// the source's keyframes make it. It is shared, so callers only read it.
	copySegments []manifestSegmentEntry
}

// SegmentRecoveryDecision tells the segment handler whether to briefly wait
// for ffmpeg or seek-restart immediately.
type SegmentRecoveryDecision struct {
	Wait             bool
	WaitTimeout      time.Duration
	RestartOnTimeout bool
	Reason           string
	Progress         SegmentProgress
}

// segmentReasonRestarting is the recovery reason while a restart is in flight.
const segmentReasonRestarting = "transcode_restarting"

// defaultSegmentDuration is the segment length when not specified. Short
// segments (2s) allow the player to start quickly while still maintaining
// efficient HTTP delivery. This matches the approach used by Plex.
const defaultSegmentDuration = 2

// DefaultSegmentDuration is the exported segment length used when a transcode
// request does not specify one. Callers minting a reconstruct recipe must embed
// a concrete (>0) value so the token passes the node's completeness gate and the
// embedded length matches what the node actually produces.
const DefaultSegmentDuration = defaultSegmentDuration

// maxSyntheticManifestSegments caps complete synthetic playlists by entry
// count. At the default two-second duration this preserves the historical
// 100,000-second limit; shorter fragments reach the same bound sooner.
const maxSyntheticManifestSegments = 50_000

// remountStartOffsetSeconds is a positive, effectively-zero HLS start offset.
// Media3 suppresses live-edge position projection for EVENT playlists only
// when EXT-X-START is positive. Anchoring one millisecond after the generation
// origin keeps an initial start indistinguishable from zero while giving a
// rebuilt MediaSource a stable timeline on which to restore its playhead.
const remountStartOffsetSeconds = 0.001

const maxPersistedFFmpegLines = 2000
const maxPersistedFFmpegBytes = 256 * 1024
const maxPersistedFFmpegChars = 2000

// ManifestStartupTimeout is the maximum wait for FFmpeg's first safe playback
// window before the caller reports a retryable startup timeout.
const ManifestStartupTimeout = 30 * time.Second

const (
	maxSequentialMissingSegments = 2
	activeSegmentWait            = 12 * time.Second
	segmentWaitGrace             = 1500 * time.Millisecond
	maxSegmentWait               = 6 * time.Second
	minSegmentWait               = 3 * time.Second
	minStaleProducedWindow       = 5 * time.Second
)

func createTranscodeOutput(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: keep the existing HLS directory mode for first starts and retries.
		return fmt.Errorf("create output dir: %w", err)
	}
	return nil
}

// StartTranscode launches an ffmpeg process that produces HLS segments.
func StartTranscode(ctx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
	if !validVideoSampleEntry(opts.VideoSampleEntry) ||
		opts.VideoSampleEntry != "" && !strings.EqualFold(opts.TargetCodecVideo, "copy") &&
			(opts.VideoSampleEntry != VideoSampleEntryHVC1 || !strings.EqualFold(opts.TargetCodecVideo, transcodeCodecHEVC)) {
		return nil, fmt.Errorf("unsupported video sample-entry recipe")
	}
	if !validCopyHLSVideoRange(opts) {
		return nil, errors.New("unsupported HLS video range")
	}
	if opts.CopyVideoMPEGTS && !strings.EqualFold(opts.TargetCodecVideo, "copy") {
		return nil, fmt.Errorf("copy-video MPEG-TS requires video copy")
	}
	if opts.VideoBitstreamFilter != "" &&
		(opts.VideoBitstreamFilter != DV7ToHDR10BitstreamFilter && opts.VideoBitstreamFilter != DV7ToDV81BitstreamFilter ||
			!strings.EqualFold(opts.TargetCodecVideo, "copy") ||
			opts.VideoBitstreamFilter == DV7ToDV81BitstreamFilter && !copyVideoUsesFMP4(opts)) {
		return nil, fmt.Errorf("unsupported video bitstream filter recipe")
	}
	if opts.SegmentDuration <= 0 {
		opts.SegmentDuration = defaultSegmentDuration
	}
	opts = normalizeTranscodeOptsContext(ctx, opts)
	if err := validateToneMapOpts(opts); err != nil {
		return nil, err
	}
	// Resolve a multi-device hw_device list to one concrete GPU. Restarts reuse
	// the selected device, but each ffmpeg process owns its own reservation.
	// hwWorkloadDevice is whatever the allocator counted this workload under, so
	// the rule for which workloads are counted lives in one place.
	hwDevice, hwWorkloadDevice, releaseHWDevice := acquireHWDevice(opts.HWDevice, opts.HWAccel, opts.AvoidHWDevice)
	opts.HWDevice = hwDevice
	opts.AvoidHWDevice = ""
	var encoderErr error
	opts, encoderErr = resolveHEVCTranscodeEncoder(ctx, opts)
	if encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	if opts, encoderErr = resolveVAAPIRateControl(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	if opts.HWAccel == transcodeHWNone {
		releaseHWDevice()
		hwWorkloadDevice = ""
	}
	if opts, encoderErr = resolveNVENCOverlayCUDAContext(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	if opts, encoderErr = resolveGPUTextSubtitleContext(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	opts = resolveBitmapSubtitleFit(opts)
	// A previous launch may have held a different GPU or fewer reservations.
	opts.sdrCaps.qsvSubtitleScale = sdrCapUnset
	// SDR bitmap composition can select CPU decode. Resolve it before
	// probing a hardware deinterlacer that those frames cannot use.
	if opts, encoderErr = resolveSDRCapabilitiesContext(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	if opts, encoderErr = resolveHardwareDeinterlace(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	opts.vtOrientation = vtOrientationUnset
	if opts, encoderErr = resolveVideoToolboxSAROrientationContext(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}
	if opts, encoderErr = resolveToneMapSource(ctx, opts); encoderErr != nil {
		releaseHWDevice()
		return nil, encoderErr
	}

	// A fresh Vulkan launch has no subtitles, audio list or copy plan
	// to stage. Delay its directory until after the last startup check.
	vulkanStart := opts.vulkanQueue || opts.vulkanQueueRetry
	if !vulkanStart {
		if err := createTranscodeOutput(opts.OutputDir); err != nil {
			releaseHWDevice()
			return nil, err
		}
	}
	if audiobookHLS(opts) {
		// Restarts read the same list, which stays in the directory.
		if err := writeAudiobookConcatList(opts); err != nil {
			releaseHWDevice()
			_ = os.Remove(opts.OutputDir) // only when this start made it
			return nil, err
		}
	}
	if err := prepareSubtitleFilterInput(ctx, &opts); err != nil {
		releaseHWDevice()
		// A start refused here wrote nothing. Drop the directory it made,
		// which a node that hands the start back would otherwise keep until
		// the orphan sweep; a directory that holds anything stays.
		_ = os.Remove(opts.OutputDir)
		return nil, err
	}
	copyPlan, err := resolveCopyPlan(ctx, opts)
	if err != nil {
		releaseHWDevice()
		return nil, fmt.Errorf("plan rebuilt keyframe playlist: %w", err)
	}
	opts.KeyframePlanned = copyPlan != nil
	var copyGroups *copyGroupAssembler
	planResumeSeconds := 0.0
	if copyPlan != nil {
		log.Printf("playback: session %s serves a %d-segment keyframe playlist", opts.SessionID, len(copyPlan.durations))
		if copyPlan.resumes() {
			// A resume's first run starts at the plan's first segment, the
			// way a restart for it does. Its segments are numbered from the
			// plan, not from FFmpeg's start number.
			planResumeSeconds = opts.SeekSeconds
			opts.SeekSeconds = copyPlan.restartSeekSeconds(0)
			opts.StartSegmentNumber = 0
			opts.KeyframePlanResume = true
		}
		copyGroups = newCopyGroupAssembler(opts.OutputDir, copyPlan)
		// The session starts at generation 0.
		opts.copyGroupPrefix = copyGroups.startRun(opts.StartSegmentNumber, audioRecipeKey(opts), 0)
	}

	if opts.nvdecHigh10 != nil && !opts.high10SourceCurrent(ctx) {
		opts.resetHigh10NVDEC()
	}

	// The synchronous source guard above is bounded by the caller's startup
	// context. Once it succeeds, keep the established behavior where the
	// transcode process outlives a disconnected manifest request.
	launchCtx := ctx
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// Read before ffmpeg starts, while the playlist on disk is still the
	// earlier session's.
	var subtitleSpans []subtitleCueSpan
	var subtitleCueBase uint64
	if subtitleRenditionActive(opts) {
		subtitleSpans, subtitleCueBase = loadSubtitleSpans(opts, copyPlan)
		opts.subtitleCueFile = subtitleCueFileName(subtitleCueBase)
	}
	s := &TranscodeSession{
		cancel:                 cancel,
		opts:                   opts,
		outputDir:              opts.OutputDir,
		running:                true,
		done:                   make(chan struct{}),
		stderr:                 newBoundedTailBuffer(stderrTailMaxBytes),
		lastRequestedSegment:   opts.StartSegmentNumber,
		lastCompletedSegment:   opts.StartSegmentNumber - 1,
		lastPruneFloor:         opts.StartSegmentNumber - 1,
		lastPruneHighWater:     opts.StartSegmentNumber - 1,
		requestFrontier:        opts.StartSegmentNumber - 1,
		segmentIncarnation:     uuid.NewString(),
		segmentAudioRecipe:     audioRecipeKey(opts),
		hwWorkloadDevice:       hwWorkloadDevice,
		copyPlan:               copyPlan,
		copyGroups:             copyGroups,
		planStreamOrigin:       opts.StreamOriginSeconds,
		planSeekAnchorResolved: opts.CopySeekAnchorResolved,
		planResumeSeconds:      planResumeSeconds,
		subtitleSpans:          subtitleSpans,
		subtitleCueBase:        subtitleCueBase,
	}

	bin := opts.FFmpegPath
	if bin == "" {
		bin = ffmpegBinary()
	}
	s.logFFmpegEvent(ctx, "ffmpeg process starting", "")
	if vulkanStart {
		opts.resolveVulkanQueue(launchCtx, bin)
		if err := launchCtx.Err(); err != nil {
			cancel()
			releaseHWDevice()
			return nil, err
		}
		if err := createTranscodeOutput(opts.OutputDir); err != nil {
			cancel()
			releaseHWDevice()
			return nil, err
		}
		s.opts = opts
	}
	// Reconstructed anamorphic h264_videotoolbox sessions inherit the prior
	// output directory without in-memory segment recipe history, so existing
	// segments may have been written without SAR (for example after an earlier
	// uncertain orientation probe) or with a different orientation. Invalidate
	// them before spawning FFmpeg and before exposing the reconstructed session.
	if shouldCleanInheritedOutputForReconstruct(opts) {
		if err := s.cleanStaleSegmentsErr(0); err != nil {
			cancel()
			releaseHWDevice()
			return nil, fmt.Errorf("%w: %w", ErrTranscodeCleanupFailed, err)
		}
	}
	args := buildFFmpegArgs(opts)
	log.Printf("playback: ffmpeg cmd: %s %s", bin, fspath.RedactRelayed(strings.Join(args, " ")))

	cmd := fspath.CommandContext(ctx, bin, args...)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		releaseHWDevice()
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	if opts.high10ProbeKey != "" {
		s.opts.high10ProbeKey = ""
		s.high10Frame = newBoundedTailBuffer(512)
		s.high10Ready = make(chan struct{})
		cmd.Stdout = high10FrameWriter{s.high10Frame, sync.OnceFunc(func() { close(s.high10Ready) })}
	}
	cmd.Dir = opts.OutputDir
	cmd.Stderr = s.newStderrWriter(ctx, cmd)
	cmd.WaitDelay = 3 * time.Second

	// Stamp the generation before the process can write anything, so every file
	// this ffmpeg produces is strictly newer than the stamp.
	inheritedManifest := statManifest(opts.OutputDir)
	releaseHWDevice = trackEncoder(opts, releaseHWDevice)
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		processmetrics.Record(processmetrics.Transcode, nil, err, ctx.Err())
		cancel()
		releaseHWDevice()
		s.logFFmpegEvent(ctx, "ffmpeg process exit error", err.Error())
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	s.cmd = cmd
	s.stdinPipe = stdinPipe
	s.generationStartedAt = startedAt
	s.inheritedManifest = inheritedManifest
	if opts.FastStart && copyGroups == nil && !opts.AudioOnly && strings.EqualFold(opts.TargetCodecVideo, "copy") {
		s.firstPlaylist = watchFirstPlaylist(opts.OutputDir)
	}
	s.startSubtitleSpanLocked(opts)
	s.saveSubtitleSpans()
	s.logFFmpegEvent(ctx, "ffmpeg process started", "")

	// Monitor ffmpeg in background. The process-specific reservation is released
	// before done closes, so waiters can safely launch a replacement process.
	go s.monitorFFmpeg(ctx, cmd, s.done, releaseHWDevice, opts, inheritedManifest, startedAt)

	return s, nil
}

// monitorFFmpeg waits for one FFmpeg run. run, inherited and startedAt are
// that run's options, the playlist an earlier run left when it started, and
// when it started: the session's own can already describe a replacement by
// the time the run exits.
func (s *TranscodeSession) monitorFFmpeg(ctx context.Context, cmd *exec.Cmd, done chan struct{}, releaseHWDevice func(), run TranscodeOpts, inherited os.FileInfo, startedAt time.Time) {
	var processExited, assemblyFinished chan struct{}
	var assemblyErr error
	if groups := s.copyGroups; groups != nil {
		processExited = make(chan struct{})
		assemblyFinished = make(chan struct{})
		go func() {
			defer close(assemblyFinished)
			// A run that stops assembling would copy on for nothing, so stop
			// FFmpeg. s.cancel is this run's until done closes.
			assemblyErr = groups.watch(ctx, run.InputPath, processExited, func() {
				s.mu.Lock()
				cancel := s.cancel
				s.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			})
		}()
	}
	waitErr := cmd.Wait()
	if groups := s.copyGroups; groups != nil {
		// A short read can exit zero. A later seek that cancels this
		// run must not make its incomplete last segment reusable.
		if waitErr == nil && groups.processFailed.Load() {
			waitErr = errors.New("keyframe playlist: FFmpeg stopped on a demux error")
		} else if waitErr != nil && (ctx.Err() == nil || cmd.ProcessState == nil || cmd.ProcessState.Exited()) {
			// A seek can cancel the monitor after the process has
			// exited. Preserve its error even if the pipe closed
			// before the last diagnostic reached the reader.
			groups.processFailed.Store(true)
		}
	}
	// The child no longer owns the device once Wait returns. Release before
	// flushing/logging so slow diagnostics cannot make the allocator count a
	// process that has already exited.
	releaseHWDevice()
	if processExited != nil {
		// The final groups remain to be assembled after FFmpeg exits. Keep
		// waiters alive and prevent another run from replacing these groups
		// until the watcher has finished its final scan and stopped.
		close(processExited)
		<-assemblyFinished
		if assemblyErr != nil {
			// The session failed even if FFmpeg was only stopped for it, so
			// waiters get the transcode error rather than wait on.
			waitErr = fmt.Errorf("keyframe playlist: %w", assemblyErr)
		}
	}
	if groups := s.copyGroups; groups != nil {
		if waitErr == nil && ctx.Err() == nil {
			if err := groups.checkEnd(); err != nil {
				waitErr = fmt.Errorf("keyframe playlist: %w", err)
			}
		}
		groups.finishRun()
	}
	processmetrics.Record(processmetrics.Transcode, cmd.ProcessState, waitErr, ctx.Err())
	// Record the exit before delivering the last log line. A slow
	// diagnostic sink must not hold up a completed short movie.
	s.mu.Lock()
	lastLine, demuxError := s.stderrWriter.finish()
	s.stderrWriter = nil
	// FFmpeg that exits 0 without a demux error read its input to the end:
	// being stopped or replaced kills it, and a failed read logs
	// ffmpegDemuxErrorLine before an exit 0 that only looks clean.
	endedCleanly := waitErr == nil && !demuxError && ctx.Err() == nil
	s.running = false
	s.waitErr = waitErr
	if waitErr != nil && ctx.Err() == nil && run.HWAccel == transcodeHWQSV &&
		run.sdrCaps.qsvImages != nil && s.stderr != nil {
		run.sdrCaps.qsvImages.recordFailure(run, s.stderr.String())
	}
	if endedCleanly {
		s.learnStreamEndLocked(run, inherited, startedAt)
	}
	s.mu.Unlock()
	if lastLine != "" {
		s.logFFmpegLine(ctx, lastLine)
	}
	s.logWaitResult(ctx, waitErr)
	close(done)
}

// IsMPEG2VideoCodec reports whether a probed video codec name identifies
// MPEG-2 video. It accepts common FFmpeg aliases because codec strings can
// come from scan metadata, direct probes, or client capability lists.
func IsMPEG2VideoCodec(codec string) bool {
	normalized := strings.NewReplacer(
		" ", "",
		"-", "",
		"_", "",
		".", "",
	).Replace(strings.ToLower(strings.TrimSpace(codec)))
	switch normalized {
	case "mpeg2video", "mpeg2", "mp2v":
		return true
	default:
		return false
	}
}

// IsMPEG4Part2VideoCodec reports whether a codec name identifies MPEG-4 Part 2
// video, commonly found in older XviD/DivX AVI files.
func IsMPEG4Part2VideoCodec(codec string) bool {
	normalized := strings.NewReplacer(
		" ", "",
		"-", "",
		"_", "",
		".", "",
	).Replace(strings.ToLower(strings.TrimSpace(codec)))
	switch normalized {
	case "mpeg4", "mp4v", "xvid", "divx", "dx50":
		return true
	default:
		return false
	}
}

// RequiresSoftwareVideoDecode reports sources that the installed hardware
// execution recipes must not feed to their video decoders. AVC High 10 is not
// supported by Intel VAAPI/QSV decode; scanner rows are not perfectly uniform,
// so either the probed bit depth or the normalized profile is sufficient.
// Codecs no GPU decodes (see hasNoHardwareVideoDecoder) always decode on the
// CPU.
func RequiresSoftwareVideoDecode(codec, profile string, bitDepth int) bool {
	if hasNoHardwareVideoDecoder(codec) {
		return true
	}
	if normalizeCodecV3(codec) != transcodeCodecH264 {
		return false
	}
	normalizedProfile := normalizeVideoProfile(profile)
	return bitDepth > 8 || normalizedProfile == "high10" || normalizedProfile == "high10intra" || normalizedProfile == "hi10p"
}

// hasNoHardwareVideoDecoder reports Windows Media Video 7 and 8 and the
// Microsoft MPEG-4 variants (ffprobe's codec names). FFmpeg has no VAAPI,
// QSV, CUDA or VideoToolbox decoder for them, so -hwaccel decodes them on the
// CPU anyway and hands system-memory frames to a graph that expects hardware
// frames, which fails before the first segment. WMV3 (Windows Media Video 9)
// is VC-1, which NVIDIA and most Intel GPUs decode, so it is not listed; a GPU
// that lacks it fails with a hardwareDecodeUnsupportedMarkers line and takes
// the CPU-decode retry.
func hasNoHardwareVideoDecoder(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "wmv1", "wmv2", "msmpeg4v1", "msmpeg4v2", "msmpeg4v3", "msmpeg4":
		return true
	default:
		return false
	}
}

func normalizeVideoProfile(profile string) string {
	return strings.NewReplacer(" ", "", "-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(profile)))
}

// SourceVideoTranscodeFacts returns the primary source facts needed to choose
// a safe FFmpeg decoder. Track metadata fills gaps in legacy media-file rows.
func SourceVideoTranscodeFacts(file *models.MediaFile) (codec, profile string, bitDepth int) {
	if file == nil {
		return "", "", 0
	}
	codec = file.CodecVideo
	if len(file.VideoTracks) == 0 {
		return codec, "", 0
	}
	track := file.VideoTracks[0]
	if strings.TrimSpace(codec) == "" {
		codec = track.Codec
	}
	return codec, track.Profile, models.NormalizeVideoBitDepth(track.BitDepth, track.PixelFormat, track.Profile)
}

// SourceVideoDimensions returns the coded width and height of file's first
// video track, or zeros when the catalog has none.
func SourceVideoDimensions(file *models.MediaFile) (width, height int) {
	if file == nil || len(file.VideoTracks) == 0 {
		return 0, 0
	}
	return file.VideoTracks[0].Width, file.VideoTracks[0].Height
}

// SourceVideoAspectRatio returns the catalog's display aspect ratio string for
// file's first video track, or "" when unknown.
func SourceVideoAspectRatio(file *models.MediaFile) string {
	if file == nil || len(file.VideoTracks) == 0 {
		return ""
	}
	return strings.TrimSpace(file.VideoTracks[0].AspectRatio)
}

// SourceVideoProgressive reports whether file has a video track and its first
// one is not flagged interlaced. See TranscodeOpts.SourceVideoProgressive.
func SourceVideoProgressive(file *models.MediaFile) bool {
	return file != nil && len(file.VideoTracks) > 0 && !file.VideoTracks[0].Interlaced
}

func resolveSoftwareVideoDecode(opts TranscodeOpts) TranscodeOpts {
	if opts.nvdecHigh10 != nil && opts.HWAccel == transcodeHWNVENC && high10NVDECCandidate(opts) {
		return opts
	}
	if RequiresSoftwareVideoDecode(opts.SourceVideoCodec, opts.SourceVideoProfile, opts.SourceVideoBitDepth) {
		opts.SoftwareVideoDecode = true
	}
	return opts
}

// resolveVideoToolboxToneMapDecode keeps hardware decoding only for the HEVC
// Main 10 HEVC source shape exercised by the VideoToolbox tone-map capability
// probe. Other source shapes may still use scale_vt and the hardware encoder
// after CPU decoding, but must upload their frames explicitly rather than
// requesting unprobed VideoToolbox decoder surfaces.
func resolveVideoToolboxToneMapDecode(opts TranscodeOpts) TranscodeOpts {
	if opts.ToneMapMode == tonemap.ModeHardware && opts.HWAccel == transcodeHWVideoToolbox && !sourceIsHEVCMain10(opts) {
		opts.SoftwareVideoDecode = true
	}
	return opts
}

func sourceIsHEVCMain10(opts TranscodeOpts) bool {
	return normalizeCodecV3(opts.SourceVideoCodec) == transcodeCodecHEVC &&
		normalizeVideoProfile(opts.SourceVideoProfile) == "main10" &&
		opts.SourceVideoBitDepth == 10
}

// normalizeTranscodeOpts resolves source-specific decode safety and the
// configured hardware execution mode in one place. Every FFmpeg entry point
// must pass through this helper so streaming and prepared-file recipes cannot
// disagree about whether a source may use hardware decode or encode.
func normalizeTranscodeOpts(opts TranscodeOpts) TranscodeOpts {
	return normalizeTranscodeOptsContext(context.Background(), opts)
}

func normalizeTranscodeOptsContext(ctx context.Context, opts TranscodeOpts) TranscodeOpts {
	opts.EncoderHWAccel = ""
	opts.FFmpegPath = ResolveFFmpegPath(opts.FFmpegPath)
	opts = resolveSoftwareVideoDecode(opts)
	if opts.gpuDecodeFailed {
		opts.SoftwareVideoDecode = true
	}
	if opts.ToneMapMode == tonemap.ModeSoftware {
		opts.SoftwareVideoDecode = true
		opts.HWAccel = HWAccelNone
		return opts
	}
	opts.HWAccel = resolveEffectiveTranscodeHWAccelContext(ctx, opts)
	opts = resolveVideoToolboxToneMapDecode(opts)
	return opts
}

// validateToneMapOpts rejects partial, contradictory, or unsupported frozen
// recipes before any FFmpeg process can be started.
func validateToneMapOpts(opts TranscodeOpts) error {
	if opts.ToneMapMode == "" {
		if opts.ToneMapPolicy != "" || opts.ToneMapSourceKind != "" || opts.ToneMapFilter != "" || opts.ToneMapRecipeVersion != "" || opts.ToneMapPreflightRequired || !opts.ToneMapSourceRevision.IsZero() || opts.ToneMapDVConfigPresent || opts.ToneMapDVBLCompatIDPresent || opts.ToneMapDVBLPresent || opts.ToneMapDVRPUPresent {
			return fmt.Errorf("incomplete tone-map recipe")
		}
		return nil
	}
	if strings.EqualFold(opts.TargetCodecVideo, "copy") {
		return fmt.Errorf("tone mapping requires video encoding")
	}
	if !opts.ToneMapPolicy.Allows(opts.ToneMapMode) ||
		!tonemap.ValidSourceKind(opts.ToneMapSourceKind) || opts.ToneMapFilter == "" ||
		opts.ToneMapRecipeVersion != TransformationHDRToSDRToneMapRecipeVersionV3 ||
		opts.ToneMapSourceRevision.IsZero() {
		return fmt.Errorf("incomplete tone-map recipe")
	}
	switch opts.ToneMapMode {
	case tonemap.ModeSoftware:
		if !tonemap.IsSoftwareFilter(opts.ToneMapFilter) {
			return fmt.Errorf("unsupported software tone-map filter %q", opts.ToneMapFilter)
		}
	case tonemap.ModeHardware:
		switch opts.HWAccel {
		case transcodeHWQSV:
			if !tonemap.IsOpenCLFilter(opts.ToneMapFilter) {
				return fmt.Errorf("unsupported qsv tone-map filter %q", opts.ToneMapFilter)
			}
		case transcodeHWVAAPI:
			// The probe picks an OpenCL filter on Intel GPUs, whose own VAAPI
			// tone mapper gives wrong colors, libplacebo on AMD GPUs, whose
			// VAAPI tone mapper refuses HDR, and tonemap_vaapi elsewhere.
			if opts.ToneMapFilter != tonemap.HardwareFilterVAAPI && !tonemap.IsOpenCLFilter(opts.ToneMapFilter) && !tonemap.IsVulkanFilter(opts.ToneMapFilter) {
				return fmt.Errorf("unsupported vaapi tone-map filter %q", opts.ToneMapFilter)
			}
		case transcodeHWNVENC:
			if !tonemap.IsCUDAFilter(opts.ToneMapFilter) {
				return fmt.Errorf("unsupported nvenc tone-map filter %q", opts.ToneMapFilter)
			}
		case transcodeHWVideoToolbox:
			if !tonemap.IsVideoToolboxFilter(opts.ToneMapFilter) {
				return fmt.Errorf("unsupported videotoolbox tone-map filter %q", opts.ToneMapFilter)
			}
		default:
			return fmt.Errorf("hardware tone mapping requires qsv, vaapi, nvenc, or videotoolbox")
		}
	default:
		return fmt.Errorf("unsupported tone-map mode %q", opts.ToneMapMode)
	}
	if opts.ToneMapSourceKind == tonemap.SourceDolbyVision && !tonemap.FilterAppliesDolbyVision(opts.ToneMapFilter) {
		return fmt.Errorf("tone-map filter %q cannot apply a Dolby Vision RPU", opts.ToneMapFilter)
	}
	return nil
}

// ResolveToneMapExecutor validates a frozen tone-map recipe against the
// current FFmpeg binary and device, then fills the environment-specific
// backend and filter. The selected mode is never changed here.
func ResolveToneMapExecutor(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	if (opts.ToneMapPolicy == "" || opts.ToneMapPolicy == tonemap.PolicyNone) && opts.ToneMapMode == "" && opts.ToneMapSourceKind == "" && opts.ToneMapRecipeVersion == "" {
		opts.ToneMapPolicy = ""
		return opts, nil
	}
	if opts.ToneMapMode == "" || opts.ToneMapSourceKind == "" ||
		!opts.ToneMapPolicy.Allows(opts.ToneMapMode) ||
		opts.ToneMapRecipeVersion != TransformationHDRToSDRToneMapRecipeVersionV3 ||
		opts.ToneMapSourceRevision.IsZero() {
		return opts, fmt.Errorf("incomplete tone-map recipe")
	}
	backend := ResolveHWAccelWithFFmpegContext(ctx, opts.HWAccel, opts.FFmpegPath, opts.HWDevice)
	bin, device := ResolveFFmpegPath(opts.FFmpegPath), ToneMapProbeDevice(opts.HWDevice, backend)
	capabilities, err := tonemap.ProbeAvailable(ctx, bin, backend, device)
	if err == nil && capabilities.ExecutorPending(opts.ToneMapMode, opts.ToneMapSourceKind) {
		// Only an unverified frozen route needs the retry's new result.
		capabilities, err = tonemap.Probe(ctx, bin, backend, device)
	}
	if err != nil {
		return opts, fmt.Errorf("%w: probe tone-map executor: %w", ErrToneMapExecutorUnavailable, err)
	}
	if !capabilities.Supports(opts.ToneMapMode, opts.ToneMapSourceKind) {
		if capabilities.ExecutorPending(opts.ToneMapMode, opts.ToneMapSourceKind) {
			return opts, fmt.Errorf("%w: Vulkan probe: %w", ErrToneMapExecutorUnavailable, context.DeadlineExceeded)
		}
		return opts, fmt.Errorf("tone-map executor is not validated")
	}
	opts.ToneMapFilter = capabilities.FilterFor(opts.ToneMapMode, opts.ToneMapSourceKind)
	if opts.ToneMapMode == tonemap.ModeHardware {
		opts.HWAccel = capabilities.BackendFor(opts.ToneMapMode, opts.ToneMapSourceKind)
	} else {
		opts.HWAccel = HWAccelNone
	}
	return opts, nil
}

type primaryVideoProbeCacheKey struct {
	ffprobePath string
	inputPath   string
	fileSize    int64
	modTimeNS   int64
	fileHash    string
}

const maxPrimaryVideoProbeCacheEntries = 2048

var (
	primaryVideoProbeCacheMu sync.RWMutex
	primaryVideoProbeCache   = map[primaryVideoProbeCacheKey]models.VideoTrack{}
)

func probePrimaryVideoTrackCached(ctx context.Context, ffprobePath, inputPath string, rev tonemap.SourceRevision) (models.VideoTrack, error) {
	info, statErr := fspath.StatContext(ctx, inputPath)
	var key primaryVideoProbeCacheKey
	canCache := statErr == nil && info != nil
	if canCache {
		key = primaryVideoProbeCacheKey{
			ffprobePath: ffprobePath,
			inputPath:   inputPath,
			fileSize:    info.Size(),
			modTimeNS:   info.ModTime().UnixNano(),
			fileHash:    rev.FileHash,
		}
		primaryVideoProbeCacheMu.RLock()
		cached, ok := primaryVideoProbeCache[key]
		primaryVideoProbeCacheMu.RUnlock()
		if ok {
			return cached, nil
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, ManifestStartupTimeout)
	defer cancel()
	liveTrack, err := mediaprobe.ProbePrimaryVideoTrack(probeCtx, ffprobePath, inputPath)
	if err != nil {
		return models.VideoTrack{}, err
	}
	if canCache {
		primaryVideoProbeCacheMu.Lock()
		if len(primaryVideoProbeCache) >= maxPrimaryVideoProbeCacheEntries {
			clear(primaryVideoProbeCache)
		}
		primaryVideoProbeCache[key] = liveTrack
		primaryVideoProbeCacheMu.Unlock()
	}
	return liveTrack, nil
}

// validateToneMapSource rechecks the source revision and, for ambiguous
// classifications, runs the selected executor's representative-frame preflight.
// A restart uses it alone, so a session keeps the graph it started with.
func validateToneMapSource(ctx context.Context, opts TranscodeOpts) error {
	if _, err := liveToneMapTrack(ctx, opts); err != nil {
		return err
	}
	return preflightToneMapSource(ctx, opts)
}

// resolveToneMapSource is validateToneMapSource for a new run. It also decides
// whether the graph applies a Dolby Vision Profile 8.1 RPU: the live track has to
// carry one, and the executor's filter has to have passed the conversion that
// applies it. Otherwise the graph converts the base layer.
func resolveToneMapSource(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	liveTrack, err := liveToneMapTrack(ctx, opts)
	if err != nil {
		return opts, err
	}
	opts.profile81RPU = false
	if tonemap.HasProfile81RPU(liveTrack) && tonemap.GraphSource(opts.ToneMapSourceKind, opts.ToneMapFilter, true) == tonemap.SourcePQWithRPU {
		opts.profile81RPU, err = tonemap.ExecutorAppliesRPU(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.ToneMapMode, opts.HWAccel,
			ToneMapProbeDevice(opts.HWDevice, opts.HWAccel), opts.ToneMapFilter)
		if err != nil {
			return opts, fmt.Errorf("%w: %w", ErrToneMapExecutorUnavailable, err)
		}
	}
	return opts, preflightToneMapSource(ctx, opts)
}

// liveToneMapTrack returns the source's primary video track after checking that
// the file and the track still match the frozen recipe. The track is empty when
// opts has no tone-map recipe.
func liveToneMapTrack(ctx context.Context, opts TranscodeOpts) (models.VideoTrack, error) {
	if opts.ToneMapMode == "" {
		return models.VideoTrack{}, nil
	}
	if err := opts.ToneMapSourceRevision.ValidatePath(ctx, opts.InputPath); err != nil {
		if errors.Is(err, tonemap.ErrSourceRevisionChanged) {
			return models.VideoTrack{}, err
		}
		return models.VideoTrack{}, fmt.Errorf("%w: %w", ErrToneMapSourceValidationUnavailable, err)
	}
	liveTrack, err := probePrimaryVideoTrackCached(
		ctx,
		mediaprobe.FFprobePathFromFFmpeg(ResolveFFmpegPath(opts.FFmpegPath)),
		opts.InputPath,
		opts.ToneMapSourceRevision,
	)
	if err != nil {
		if errors.Is(err, mediaprobe.ErrPrimaryVideoNotFound) {
			return models.VideoTrack{}, fmt.Errorf("%w: %w", tonemap.ErrSourceRevisionChanged, err)
		}
		return models.VideoTrack{}, fmt.Errorf("%w: %w", ErrToneMapSourceValidationUnavailable, err)
	}
	return liveTrack, tonemap.ValidateLivePrimaryVideoTrack(opts.ToneMapSourceRevision, liveTrack)
}

// preflightToneMapSource runs the selected executor on representative frames
// when the recipe's classification needs confirming.
func preflightToneMapSource(ctx context.Context, opts TranscodeOpts) error {
	if opts.ToneMapMode == "" || !opts.ToneMapPreflightRequired {
		return nil
	}
	backend := opts.HWAccel
	if opts.ToneMapMode == tonemap.ModeSoftware {
		backend = tonemap.BackendSoftware
	}
	if err := tonemap.ValidateSource(ctx, tonemap.SourcePreflightRequest{
		FFmpegPath:          ResolveFFmpegPath(opts.FFmpegPath),
		InputPath:           opts.InputPath,
		DurationSeconds:     opts.TotalDuration,
		SourceBitDepth:      opts.SourceVideoBitDepth,
		SoftwareVideoDecode: opts.SoftwareVideoDecode || opts.gpuDecodeFailed,
		Mode:                opts.ToneMapMode,
		Backend:             backend,
		Filter:              opts.ToneMapFilter,
		Kind:                opts.ToneMapSourceKind,
		Profile81RPU:        opts.profile81RPU,
		RecipeVersion:       opts.ToneMapRecipeVersion,
		HardwareDevice:      opts.HWDevice,
		SourceRevision:      opts.ToneMapSourceRevision,
	}); err != nil {
		return classifyToneMapPreflightError(err)
	}
	return nil
}

func classifyToneMapPreflightError(err error) error {
	if errors.Is(err, tonemap.ErrSourcePreflightUnavailable) {
		return fmt.Errorf("%w: tone-map source preflight failed: %w", ErrToneMapSourceValidationUnavailable, err)
	}
	return fmt.Errorf("tone-map source preflight failed: %w", err)
}

// hlsMuxMaxDelayMicros is the -max_delay, in microseconds, of every HLS
// transcode. Jellyfin uses the same value.
const hlsMuxMaxDelayMicros = 5_000_000

// HLSMPEGTSTimestampOffset90k is how far, in 90 kHz ticks, ffmpeg's MPEG-TS
// muxer shifts every PTS and DTS of an HLS MPEG-TS segment: twice
// -max_delay, 10 s for hlsMuxMaxDelayMicros. With -copyts a segment's video
// PTS is the source time plus this offset, so a WebVTT X-TIMESTAMP-MAP for
// those segments must add it too or players show cues that much early.
// fMP4 segments carry no such shift.
const HLSMPEGTSTimestampOffset90k = 2 * hlsMuxMaxDelayMicros * 90_000 / 1_000_000

// buildFFmpegArgs constructs the full ffmpeg argument list from TranscodeOpts.
func buildFFmpegArgs(opts TranscodeOpts) []string {
	if audiobookHLS(opts) {
		return buildAudiobookHLSArgs(opts)
	}
	opts = normalizeTranscodeOpts(opts)
	opts = resolveNVENCOverlayCUDA(opts)
	opts = resolveGPUTextSubtitle(opts)
	opts = resolveSDRCapabilities(opts)
	opts = resolveVideoToolboxSAROrientation(opts)

	isVideoCopy := strings.EqualFold(opts.TargetCodecVideo, "copy")
	isAudioCopy := opts.TargetCodecAudio == "copy"

	args := []string{
		"-hide_banner",
		"-loglevel", "error",
	}

	if qsvGPUTextSubtitleActive(opts) {
		// The compositor may encounter its first cue after the player
		// starts. Publish only complete fragments if it fails.
		args = append(args, "-abort_on", "partial_hls")
	}

	// Hardware acceleration — skip when copying video (no encoding needed).
	if !isVideoCopy {
		args = appendHWAccelArgs(args, opts)
	}

	// Limit input probing to speed up startup, especially on network storage.
	// -fflags +genpts generates PTS for files with missing timestamps;
	// +fastseek enables faster input seeking (matches Jellyfin).
	// Keyframe-planned copy keeps the wide probe whatever the container.
	analyzeDuration, probeSize := inputProbeBudget(opts.InputPath, opts.copyGroupPrefix != "")
	args = append(args,
		"-fflags", "+genpts+fastseek",
		"-analyzeduration", analyzeDuration,
		"-probesize", probeSize,
	)

	// Bound CPU decoder thread count before -i on live transcodes so FFmpeg
	// does not spawn 16+ frame-threading decode workers and buffer a dozen
	// decoded frames before emitting frame 0.
	if !opts.preparedFileEncode {
		if decodeThreads := softwareDecodeThreadLimit(opts, isVideoCopy, isAudioCopy); decodeThreads > 0 {
			args = append(args, "-threads", strconv.Itoa(decodeThreads))
		}
	}

	// Seek before input for fast seeking.
	if opts.SeekSeconds > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", opts.SeekSeconds))
		// When video is copied but audio is transcoded, accurate_seek causes
		// A/V desync: video must start at a keyframe but audio is trimmed to
		// the exact seek point. Disabling it keeps both streams aligned.
		if isVideoCopy && !isAudioCopy {
			args = append(args, "-noaccurate_seek")
		}
	}

	// Input file.
	if !fspath.IsRelayed(opts.InputPath) {
		args = append(args, localMediaInputRestrictions()...)
	}
	args = append(args, "-i", opts.InputPath)
	if opts.high10ProbeKey != "" {
		args = append(args, "-hwaccel", "cuda", "-hwaccel_device", nvencFilterDeviceAlias, "-hwaccel_output_format", "cuda",
			high10AutoRotateCUDA, "-threads", "1", "-protocol_whitelist", "data", "-f", "h264", "-i", high10NVDECFixture)
	}
	args = append(args, "-map_metadata", "-1")
	args = append(args, "-map_chapters", "-1")
	args = appendStreamSelectionArgs(args, opts)
	args = appendTimestampNormalizationArgs(args, opts)

	// Video codec and encoding settings.
	if isVideoCopy {
		args = append(args, "-c:v", "copy")
		videoBitstreamFilter := ""
		if strings.EqualFold(opts.SourceVideoCodec, transcodeCodecHEVC) || strings.EqualFold(opts.SourceVideoCodec, "h265") {
			videoBitstreamFilter = "hevc_mp4toannexb"
		} else if plannedMPEGTSCopiesH264(opts) {
			videoBitstreamFilter = plannedH264MPEGTSBitstreamFilter
		}
		if opts.VideoBitstreamFilter == DV7ToHDR10BitstreamFilter || opts.VideoBitstreamFilter == DV7ToDV81BitstreamFilter {
			if videoBitstreamFilter != "" {
				videoBitstreamFilter += ","
			}
			videoBitstreamFilter += opts.VideoBitstreamFilter
		}
		if videoBitstreamFilter != "" {
			args = append(args, "-bsf:v", videoBitstreamFilter)
		}
	} else {
		args = appendVideoArgs(args, opts)
	}
	// Chrome and Edge require HEVC fMP4 tracks to be hvc1-tagged so parameter
	// sets are carried in the initialization box. hvc1 is valid for copied
	// HEVC and for server-encoded HEVC; dvh1 remains copy-only.
	switch opts.VideoSampleEntry {
	case VideoSampleEntryDVH1:
		args = append(args, "-tag:v", VideoSampleEntryDVH1, "-strict", "unofficial")
	case VideoSampleEntryHVC1:
		args = append(args, "-tag:v", VideoSampleEntryHVC1)
	}
	if opts.VideoBitstreamFilter == DV7ToDV81BitstreamFilter && opts.VideoSampleEntry != VideoSampleEntryDVH1 {
		// FFmpeg writes the DOVI record only under -strict unofficial; the
		// session relabels it as Profile 8.1 when it serves init.mp4.
		args = append(args, "-strict", "unofficial")
	}

	// Copy-video sessions only do audio work on the filter/encode side.
	// ffmpeg's default thread selection spawns one filter thread per CPU
	// (observed 14 idle `af#0:1` threads for a 5.1→2.0 downmix), so pin
	// audio filter + encode to a single thread.
	if isVideoCopy && !isAudioCopy {
		args = append(args, "-threads", "1", "-filter_threads", "1", "-filter_complex_threads", "1")
	}

	// Audio codec.
	args = appendAudioArgs(args, opts)
	if HLSCopiesAACIntoFMP4(opts) {
		args = appendCopiedAACToMP4Args(args, opts.CopyAudioCodec)
	}

	// Subtitle burn-in and resolution scaling — only when encoding video.
	if !isVideoCopy {
		args = appendVideoFilterArgs(args, opts)
		args = appendSegmentBoundaryArgs(args, opts)
	}

	// HLS output options.
	// Codec-copy and HEVC sessions use fMP4 segments — no transmuxing needed in
	// hls.js, which avoids Safari MSE compatibility issues with certain codecs
	// in TS. MPEG-2 video is the exception: Apple consumes it as compatibility
	// HLS, so package it in MPEG-TS while still copying the video stream.
	// Actual transcoding uses MPEG-TS segments to avoid the hls.js endOfStream()
	// race with fMP4 (hls.js #6337).
	var segmentPattern string
	segmentType := HLSOutputContainer(opts)
	videoUsesFMP4 := videoUsesFMP4(opts)
	if videoUsesFMP4 {
		segmentPattern = filepath.Join(opts.OutputDir, "seg_%05d.m4s")
	} else {
		segmentPattern = filepath.Join(opts.OutputDir, "seg_%05d.ts")
	}
	manifestPath := filepath.Join(opts.OutputDir, "stream.m3u8")
	hlsTime := strconv.Itoa(opts.SegmentDuration)
	// Bound real playlists as well as synthetic ones. Segment files remain on
	// disk because delete_segments is not enabled, while the manifest itself
	// cannot grow without limit during multi-day sessions.
	hlsListSize := strconv.Itoa(maxSyntheticManifestSegments)
	if opts.copyGroupPrefix != "" {
		// A keyframe-planned run: a tiny target cuts at every keyframe, one
		// group per file, and nothing reads FFmpeg's playlist, so it stays
		// short instead of being rewritten whole after every group.
		segmentPattern = filepath.Join(opts.OutputDir, opts.copyGroupPrefix+"%06d"+hlsSegmentExtension(opts))
		manifestPath = filepath.Join(opts.OutputDir, copyGroupPlaylist)
		hlsTime = "0.001"
		hlsListSize = "5"
	}

	args = append(args,
		"-max_muxing_queue_size", "2048",
		"-max_delay", strconv.Itoa(hlsMuxMaxDelayMicros),
		"-f", "hls",
		"-hls_time", hlsTime,
		"-hls_list_size", hlsListSize,
		"-hls_segment_type", segmentType,
		// Write segments to temp files first so the player never fetches a
		// partially-written segment during a quality switch.
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", segmentPattern,
	)
	// fMP4 segments need movflags=+frag_discont so each fragment writes
	// audio DTS/PTS including the initial delay into MOOF→TRAF→TFDT.
	// Without this, some browsers (notably Chromium on macOS) can experience
	// A/V sync issues during copy-mode HLS playback. Matches Jellyfin's
	// proven fMP4 HLS pipeline.
	if videoUsesFMP4 {
		movflags := "+frag_discont"
		if opts.copyGroupPrefix != "" {
			// The assembler places each group by its first sample's time.
			// With a sidx, FFmpeg's mp4 muxer moves the first sample of every
			// fragment after the first to the end of the previous one: at an
			// open-GOP keyframe that is its leading B-frames' time, not the
			// keyframe's (#4664). The assembled segments drop the sidx anyway.
			movflags += "+skip_sidx"
		}
		args = append(args, "-hls_segment_options", "movflags="+movflags)
	}
	if opts.StartSegmentNumber > 0 && opts.copyGroupPrefix == "" {
		args = append(args, "-start_number", fmt.Sprintf("%d", opts.StartSegmentNumber))
	}
	args = append(args, manifestPath)
	args = appendSubtitleRenditionOutputArgs(args, opts)
	if opts.high10ProbeKey != "" {
		args = append(args, "-map", "1:v:0", videoFilterOption, high10ProbeScale,
			ffmpegVideoFramesArg, "1", "-threads", "1", "-flush_packets", "1", "-f", "framecrc", "pipe:1")
	}

	return args
}

// resolveEffectiveTranscodeHWAccel returns the backend that will actually execute the recipe.
func resolveEffectiveTranscodeHWAccel(opts TranscodeOpts) string {
	return resolveEffectiveTranscodeHWAccelContext(context.Background(), opts)
}

func resolveEffectiveTranscodeHWAccelContext(ctx context.Context, opts TranscodeOpts) string {
	if opts.HWAccel == "" {
		return ""
	}
	if skipsVideoHardware(opts) {
		return HWAccelNone
	}
	// The device goes with the backend: resolution probes it, so a host whose
	// first render node belongs to another vendor is not verified on hardware
	// the transcode will never open.
	hwAccel := ResolveHWAccelWithFFmpegContext(ctx, opts.HWAccel, opts.FFmpegPath, opts.HWDevice)
	if hwAccel == transcodeHWVideoToolbox {
		// A frozen HEVC tone-map recipe retains its GPU graph; the target
		// validation after allocation can encode its converted frames on CPU.
		if ok, reason := videoToolboxSupportsTargetCodecContext(ctx, opts.FFmpegPath, opts.TargetCodecVideo); !ok &&
			(!strings.EqualFold(opts.TargetCodecVideo, transcodeCodecHEVC) || opts.ToneMapMode != tonemap.ModeHardware) {
			slog.WarnContext(ctx, "VideoToolbox target encoder unavailable; using software encoding",
				"target_codec", opts.TargetCodecVideo, "reason", reason)
			return transcodeHWNone
		}
		// A fully unconstrained request (no ladder rung, no bitrate cap —
		// e.g. the jellycompat paths) has always encoded with quality-based
		// CRF. VideoToolbox has no portable constant-quality mode and a flat
		// bitrate fallback visibly degrades high-resolution sources, so keep
		// ordinary unconstrained transcodes on the software encoder. A frozen
		// hardware tone-map recipe cannot change executors here; VideoToolbox's
		// default bitrate remains the safe executable form of that recipe.
		if opts.TargetBitrateKbps <= 0 && opts.TargetResolution == "" && opts.ToneMapMode != tonemap.ModeHardware {
			slog.InfoContext(ctx, "VideoToolbox skipped for unconstrained transcode; using quality-based software encoding")
			return transcodeHWNone
		}
	}
	// An explicit NVENC setting keeps the established libx264 fallback for a
	// source the CUDA decoder must not receive. Intel QSV/VAAPI have the
	// explicit upload paths below and retain hardware encoding. Only an
	// AutoTranscodePipeline's mixed stage (hw_accel=auto, or the
	// NewSoftwareDecodeRetryPipeline fallback), which falls back to software
	// itself if the CUDA upload fails, keeps NVENC encoding after a CPU decode.
	if opts.SoftwareVideoDecode && hwAccel == transcodeHWNVENC &&
		(!opts.nvencSoftwareDecode || opts.ToneMapMode != "") {
		return HWAccelNone
	}
	return hwAccel
}

// bitmapBurnInActive reports whether this transcode composites a bitmap
// subtitle track (PGS/VOBSUB/DVB) into the video via the overlay
// filter_complex pipeline. Bitmap burn-in requires a video encode: copy-video
// sessions never activate it (the API layer forces an encoding recipe before
// starting a burn-in transcode, this is a defensive backstop).
func bitmapBurnInActive(opts TranscodeOpts) bool {
	return opts.SubtitleBurnIn &&
		opts.SubtitleTrackIndex >= 0 &&
		NeedsBurnIn(opts.SubtitleCodec) &&
		!strings.EqualFold(opts.TargetCodecVideo, "copy")
}

// appendStreamSelectionArgs limits output to primary video/audio streams.
// When bitmap burn-in is active the video output comes from the overlay
// filter_complex graph's labeled pad instead of the raw input stream —
// mapping both would emit two video streams into the HLS mux.
func appendStreamSelectionArgs(args []string, opts TranscodeOpts) []string {
	audioTrackIndex := opts.AudioTrackIndex
	if bitmapBurnInActive(opts) {
		args = append(args, "-map", "[vout]")
	} else {
		args = appendPreparedVideoMap(args, opts)
	}
	if audioTrackIndex >= 0 {
		audioMap := fmt.Sprintf("0:a:%d", audioTrackIndex)
		if !opts.RequireAudioTrack {
			audioMap += "?"
		}
		args = append(args, "-map", audioMap)
	} else {
		args = append(args, "-map", "0:a:0?")
	}
	args = append(args, "-sn")
	args = append(args, "-dn")
	return args
}

// HLSOutputContainer is shared by FFmpeg argument construction and activity
// reporting so copied MPEG-2/forced-TS streams cannot be mislabeled as fMP4.
func HLSOutputContainer(opts TranscodeOpts) string {
	if videoUsesFMP4(opts) {
		return OutputContainerFMP4
	}
	return OutputContainerMPEGTS
}

// HLSCopiesAACIntoFMP4 reports whether an HLS run copies an AAC track into
// fMP4 segments, the one case that adds aac_adtstoasc. MPEG-TS segments carry
// ADTS as it is. Remote executors must confirm the copied codec for such a run
// because an older one ignores it and fails after the first segment.
func HLSCopiesAACIntoFMP4(opts TranscodeOpts) bool {
	return !TranscodesAudio(opts.TargetCodecAudio) &&
		HLSOutputContainer(opts) == OutputContainerFMP4 &&
		copiedAudioIsAAC(opts.CopyAudioCodec)
}

// copyVideoUsesFMP4 reports whether copied video is packaged as fragmented MP4
// rather than MPEG-TS. Shared by segment-type selection and timestamp policy
// so the two cannot disagree.
func copyVideoUsesFMP4(opts TranscodeOpts) bool {
	return strings.EqualFold(opts.TargetCodecVideo, "copy") &&
		!opts.CopyVideoMPEGTS &&
		!IsMPEG2VideoCodec(opts.SourceVideoCodec)
}

// videoUsesFMP4 includes server-encoded HEVC. The negotiated HEVC MSE recipe
// requires an hvc1-tagged ISO-BMFF track.
func videoUsesFMP4(opts TranscodeOpts) bool {
	return copyVideoUsesFMP4(opts) || strings.EqualFold(opts.TargetCodecVideo, transcodeCodecHEVC)
}

// appendTimestampNormalizationArgs preserves source timing for seek restarts.
// Copy-video also uses start_at_zero to remove the input's timestamp offset.
//
// Negative timestamps must still be lifted. When the audio is re-encoded to
// AAC the encoder's 1024-sample priming delay places the first audio packet
// before zero, and with "disabled" the mov muxer writes that value straight
// into the first fragment's tfdt (baseMediaDecodeTime -1024). ExoPlayer/Media3
// rejects any tfdt with the sign bit set ("Top bit not zero"). Both copy-video
// and encoded HEVC use fMP4, so both need make_non_negative. It shifts every
// stream by the same minimal offset only when a timestamp is negative,
// retaining positive source timestamps on seeks. MPEG-TS has no tfdt and
// keeps the source timestamps, though a copy from the file's start still
// comes out a B-frame delay later than a seek restart does; a
// keyframe-planned session lines its runs up (copyGroupAssembler.timeline).
func appendTimestampNormalizationArgs(args []string, opts TranscodeOpts) []string {
	const negativeTSDisabled = "disabled"
	negativeTS := negativeTSDisabled
	if videoUsesFMP4(opts) {
		negativeTS = "make_non_negative"
	}
	args = append(args,
		"-copyts",
		"-avoid_negative_ts", negativeTS,
	)
	if strings.EqualFold(opts.TargetCodecVideo, "copy") {
		args = append(args, "-start_at_zero")
	}
	return args
}

// appendSegmentBoundaryArgs forces keyframes on segment boundaries so each HLS
// fragment starts cleanly and can be appended independently by the player.
//
// transcodeDisablesAutorotate reports whether appendHWAccelArgs passes
// -noautorotate for opts so FFmpeg leaves coded frame dimensions untouched.
func transcodeDisablesAutorotate(opts TranscodeOpts) bool {
	if opts.softwareEncode {
		return false
	}
	switch opts.HWAccel {
	case transcodeHWQSV:
		return true
	case transcodeHWNVENC:
		return !opts.SoftwareVideoDecode && opts.nvdecHigh10 == nil
	case transcodeHWVAAPI:
		return opts.SoftwareVideoDecode && opts.gpuDecodeFailed
	default:
		return false
	}
}

// sourceNeedsScale reports whether TargetResolution may require scaling.
// With -noautorotate, a matching height still needs scaling for an odd
// width. Otherwise QSV crops down instead of rounding up like scale=-2.
// With autorotation, a display matrix can swap the dimensions before -vf,
// so only skip scaling when both dimensions match the target height.
func sourceNeedsScale(opts TranscodeOpts) bool {
	targetHeight, ok := scaleTargetHeight(opts.TargetResolution)
	if !ok {
		return false
	}
	if opts.SourceVideoHeight <= 0 || opts.SourceVideoHeight != targetHeight {
		return true
	}
	if transcodeDisablesAutorotate(opts) {
		return opts.SourceVideoWidth > 0 && opts.SourceVideoWidth%2 != 0
	}
	return opts.SourceVideoWidth <= 0 || opts.SourceVideoWidth != targetHeight
}

// sourceIsKnown8Bit reports whether the catalog recorded an 8-bit video track.
// Zero (unknown) returns false so unprobed sources keep safe 8-bit conversion.
func sourceIsKnown8Bit(opts TranscodeOpts) bool {
	return opts.SourceVideoBitDepth > 0 && opts.SourceVideoBitDepth <= 8
}

// segmentGOPFrames computes the exact GOP frame count for one HLS segment
// from SourceFrameRate * SegmentDuration, falling back to SegmentDuration * 30
// when the frame rate is unknown or implausible.
func segmentGOPFrames(opts TranscodeOpts) int {
	segDur := opts.SegmentDuration
	if segDur <= 0 {
		segDur = defaultSegmentDuration
	}
	if fps := PlausibleFrameRate(opts.SourceFrameRate); fps > 0 {
		if gop := int(math.Round(fps * float64(segDur))); gop > 0 {
			return gop
		}
	}
	return segDur * 30
}

// qsvNativeDecodeActive reports whether a QSV transcode should run the native
// zero-copy QSV decode + vpp_qsv pipeline instead of VAAPI->QSV hwmap.
// Interlaced/unprobed streams, HDR tone-mapping, subtitle burn-in, software
// decode, and codecs other than H.264 stay on the VAAPI->QSV pipeline. HEVC is
// one of them because hevc_qsv hangs Intel GPUs on some files that the same
// driver decodes through VAAPI (#6771, intel/vpl-gpu-rt#394).
const (
	transcodeCodecH265  = "h265"
	encoderPresetMedium = "medium"
)

func isAVCSource(sourceCodec string) bool {
	switch strings.ToLower(strings.TrimSpace(sourceCodec)) {
	case transcodeCodecH264, "avc", "avc1":
		return true
	default:
		return false
	}
}

func isAVCOrHEVCSource(sourceCodec string) bool {
	switch strings.ToLower(strings.TrimSpace(sourceCodec)) {
	case transcodeCodecHEVC, transcodeCodecH265, "hvc1", "hev1":
		return true
	default:
		return isAVCSource(sourceCodec)
	}
}

func qsvNativeDecodeActive(opts TranscodeOpts) bool {
	if opts.HWAccel != transcodeHWQSV || opts.SoftwareVideoDecode || opts.ToneMapMode != "" {
		return false
	}
	if opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0 {
		return false
	}
	if !opts.SourceVideoProgressive || !isAVCSource(opts.SourceVideoCodec) {
		return false
	}
	return qsvNativeDecoderActive(opts) && qsvVPPActive(opts)
}

// FFmpeg's force_key_frames expression clock starts at the first encoded
// frame, even with -copyts. Subtracting the source seek would suppress forced
// keyframes until that much output had elapsed. Segments would then follow the
// encoder's GOP instead of the synthetic manifest's fixed-duration timeline,
// giving the same segment number different source times after a seek restart.
func appendSegmentBoundaryArgs(args []string, opts TranscodeOpts) []string {
	if opts.softwareEncode {
		opts.HWAccel = transcodeHWNone
	}
	expr := fmt.Sprintf("expr:gte(t,n_forced*%d)", opts.SegmentDuration)
	if opts.ToneMapMode != "" {
		return appendToneMapSegmentBoundaryArgs(args, opts, expr)
	}
	gop := segmentGOPFrames(opts)
	gopStr := strconv.Itoa(gop)

	switch opts.HWAccel {
	case transcodeHWNVENC:
		// Pad -g past the forced-IDR cadence so NVENC never emits a colliding
		// natural I-frame right before a forced IDR, and promote forced frames
		// to true IDRs with -forced-idr 1. Time-based -force_key_frames keeps
		// HLS segment cuts aligned to the synthetic timeline across fractional,
		// variable, and unknown frame rates.
		return append(args,
			"-force_key_frames", expr,
			"-forced-idr", "1",
			"-g", strconv.Itoa(gop+12),
			"-keyint_min", gopStr,
			"-no-scenecut", "1",
		)
	case transcodeHWQSV:
		// QSV otherwise encodes force_key_frames requests as non-IDR intra frames.
		// Promote requested keyframes to IDRs so the muxer cuts cleanly at the
		// fixed-duration VOD manifest boundaries across 24p/30p/60p sources.
		return append(args,
			"-sc_threshold", "0",
			"-force_key_frames", expr,
			"-g", gopStr,
			"-keyint_min", gopStr,
			"-forced_idr", "1",
		)
	case transcodeHWVAAPI:
		return append(args,
			"-sc_threshold", "0",
			"-force_key_frames", expr,
			"-g", gopStr,
			"-keyint_min", gopStr,
		)
	case transcodeHWVideoToolbox:
		// With B-frames (-bf 2) enabled, pad -g/-keyint_min above the forced
		// segment cadence so Apple VT does not emit a duplicate IDR 3 frames
		// before -force_key_frames.
		padded := strconv.Itoa(gop + 12)
		return append(args,
			"-sc_threshold", "0",
			"-force_key_frames", expr,
			"-g", padded,
			"-keyint_min", padded,
		)
	default:
		return append(args,
			"-sc_threshold", "0",
			"-force_key_frames", expr,
		)
	}
}

func appendToneMapSegmentBoundaryArgs(args []string, opts TranscodeOpts, expr string) []string {
	args = append(args, "-sc_threshold", "0", "-force_key_frames", expr)
	if opts.HWAccel == transcodeHWQSV || opts.HWAccel == transcodeHWVAAPI ||
		opts.HWAccel == transcodeHWNVENC || opts.HWAccel == transcodeHWVideoToolbox {
		gop := segmentGOPFrames(opts)
		if toneMapVTSpeedTier(opts) {
			// The speed tier turns B-frames on; see appendSegmentBoundaryArgs.
			gop += 12
		}
		gopSize := strconv.Itoa(gop)
		args = append(args, "-g", gopSize, "-keyint_min", gopSize)
	}
	// As in appendSegmentBoundaryArgs, promote forced keyframes to IDRs on QSV
	// and NVENC. Both otherwise encode them as non-IDR intra frames, which
	// FFmpeg does not flag as key packets, so the HLS muxer cuts on the GOP
	// instead of the fixed-duration grid the VOD playlist lists (#5971).
	switch opts.HWAccel {
	case transcodeHWQSV:
		args = append(args, "-forced_idr", "1")
	case transcodeHWNVENC:
		// NVENC spells the same option with a hyphen.
		args = append(args, "-forced-idr", "1")
	}
	return args
}

// appendHWAccelArgs adds hardware acceleration flags based on the HWAccel setting.
// The caller must resolve "auto" via ResolveHWAccel before calling this.
func appendHWAccelArgs(args []string, opts TranscodeOpts) []string {
	switch opts.HWAccel {
	case "qsv":
		hwDevice := PickRenderDevice(opts.HWDevice)
		if hwDevice == "" {
			slog.Warn("no GPU render device found, QSV transcode may fail")
			hwDevice = "/dev/dri/renderD128" // last-resort fallback
		}
		if qsvNativeDecodeActive(opts) {
			// Native zero-copy QSV pipeline avoids VAAPI->QSV surface duplication
			// (halving RSS and enabling universal VEBOX/SFC via vpp_qsv).
			args = append(args,
				"-init_hw_device", "qsv=qs:hw_any,child_device="+hwDevice,
				"-filter_hw_device", "qs",
				"-c:v:0", encoderH264QSV,
				"-threads:v:0", "1",
			)
			if opts.sdrCaps.qsvDecodeAhead == sdrCapYes {
				args = append(args, "-async_depth", "8")
			} else if !qsvVMEActive(opts) {
				args = append(args, "-async_depth", "2")
			}
			return append(args,
				"-hwaccel", "qsv",
				"-hwaccel_output_format", "qsv",
				"-noautorotate",
				"-extra_hw_frames", "24",
			)
		}
		// VAAPI→QSV hardware pipeline: derive QSV from VAAPI device.
		args = append(args, tonemap.QSVInitDeviceArgs(hwDevice)...)
		if opts.ToneMapMode == tonemap.ModeHardware && tonemap.IsOpenCLFilter(opts.ToneMapFilter) ||
			!opts.SoftwareVideoDecode && !opts.gpuSubtitleScaleFailed && opts.sdrCaps.qsvSubtitleScale == sdrCapYes {
			args = append(args, "-init_hw_device", "opencl=ocl@va")
		}
		args = append(args, "-filter_hw_device", "va")
		if !opts.SoftwareVideoDecode {
			args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
			// Each extra host decode thread retains a 4K surface. Leave
			// room for concurrent subtitle jobs on the A310.
			fewCaptionThreads := limitCaptionThreads(opts)
			if oneThreadToneMapDecode(opts) || oneThreadHEVCDecode(opts) || fewCaptionThreads ||
				opts.sdrCaps.qsvOneThread && !opts.gpuSubtitleScaleFailed && opts.ToneMapMode == "" {
				args = append(args, "-threads:v:0", "1")
			}
			if fewCaptionThreads {
				args = append(args, "-filter_threads", captionFilterThreads)
			}
		}
		args = append(args, "-noautorotate")
	case "vaapi":
		vaapiDevice := PickRenderDevice(opts.HWDevice)
		if vaapiDevice == "" {
			vaapiDevice = "/dev/dri/renderD128" // last-resort fallback
		}
		if opts.vulkanQueue || opts.vulkanQueueRetry {
			args = append(args, "-abort_on", "partial_hls")
		}
		if opts.ToneMapMode == tonemap.ModeHardware {
			args = append(args, tonemap.VAAPIToneMapDeviceArgs(vaapiHWDeviceAlias, vaapiDevice, opts.ToneMapFilter, opts.ToneMapSourceKind)...)
		} else {
			args = append(args, tonemap.VAAPIInitDeviceArgs(vaapiHWDeviceAlias, vaapiDevice)...)
			args = append(args, "-filter_hw_device", vaapiHWDeviceAlias)
		}
		if !opts.SoftwareVideoDecode {
			args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
			// One host thread reduces decoder buffering for film. At 60 fps it
			// delayed the first HLS segment on Radeon, so retain auto threading.
			if opts.sdrCaps.amdTextThreads {
				args = append(args, "-threads:v", "1", "-filter_threads", "4")
			} else if limitCaptionThreads(opts) {
				args = append(args, "-threads:v", "1", "-filter_threads", captionFilterThreads)
			} else if oneThreadToneMapDecode(opts) || opts.sdrCaps.amdVAAPI == sdrCapYes && opts.SourceVideoProgressive &&
				opts.SourceFrameRate > 0 && opts.SourceFrameRate <= 30 &&
				!opts.SubtitleBurnIn && isAVCOrHEVCSource(opts.SourceVideoCodec) {
				args = append(args, "-threads:v", "1")
			}
		} else if opts.gpuDecodeFailed {
			args = append(args, "-noautorotate")
		}
	case transcodeHWNVENC:
		if opts.SoftwareVideoDecode {
			// CPU decode for the automatic pipeline's mixed stage. The filter
			// graph uploads with the generic hwupload filter, which honors
			// -filter_hw_device; hwupload_cuda would always open CUDA device 0.
			// No -noautorotate: frames are decoded to system memory, so
			// FFmpeg's automatic transpose runs before the upload, as it does
			// for the libx264 path.
			args = append(args, tonemap.CUDAInitDeviceArgs(nvencFilterDeviceAlias, opts.HWDevice)...)
			return append(args, "-filter_hw_device", nvencFilterDeviceAlias)
		}
		if opts.ToneMapMode == tonemap.ModeHardware || (opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0) {
			// Any CPU composite or conversion must upload its result back
			// to the decoder's GPU, including on a retry or a download.
			args = append(args, tonemap.CUDADecodeDeviceArgs(nvencFilterDeviceAlias, opts.HWDevice)...)
			args = append(args, "-noautorotate")
			if opts.ToneMapMode == "" {
				args = append(args, "-threads", "1")
			}
			return args
		}
		if opts.high10ProbeKey != "" {
			args = append(args, tonemap.CUDADecodeDeviceArgs(nvencFilterDeviceAlias, opts.HWDevice)...)
			return append(args, high10AutoRotateCUDA, "-abort_on", "partial_hls", "-threads", "1")
		}
		args = append(args, "-hwaccel", "cuda", "-hwaccel_output_format", "cuda")
		if opts.nvdecHigh10 != nil {
			// A later H.264 IDR can carry a different display orientation.
			args = append(args, high10AutoRotateCUDA, "-abort_on", "partial_hls")
		} else {
			args = append(args, "-noautorotate")
		}
		if hwDevice := strings.TrimSpace(opts.HWDevice); hwDevice != "" {
			args = append(args, "-hwaccel_device", hwDevice)
		}
		if opts.ToneMapMode == "" {
			args = append(args, "-threads", "1")
		}
	case transcodeHWVideoToolbox:
		// Hardware tone mapping and progressive SDR VideoToolbox keep decoded
		// frames as IOSurfaces for silo_scale_vt / scale_vt / silo_subtitles_vt.
		// Interlaced/unprobed SDR and CPU subtitle burn-in land frames in system
		// memory so CPU bwdif/subtitles apply unchanged.
		if opts.ToneMapMode == tonemap.ModeHardware && opts.SoftwareVideoDecode {
			args = append(args, "-init_hw_device", "videotoolbox=vt", "-filter_hw_device", "vt")
		} else if !opts.SoftwareVideoDecode {
			if opts.ToneMapMode == "" && videoToolboxUsesHardwareSurface(opts) {
				args = append(args,
					"-init_hw_device", "videotoolbox=vt",
					"-hwaccel", "videotoolbox",
					"-hwaccel_output_format", "videotoolbox_vld",
				)
			} else {
				args = append(args, "-hwaccel", "videotoolbox")
				if videoToolboxUsesHardwareSurface(opts) {
					args = append(args, "-hwaccel_output_format", "videotoolbox_vld")
				}
			}
		}
	}
	return args
}

// oneThreadToneMapDecode reports whether a VAAPI-decoded tone map should decode
// on one host thread. FFmpeg otherwise starts a thread per CPU, and each one
// keeps another 4K P010 surface of GPU memory without decoding any faster.
// Image-based subtitles keep the extra threads: their canvas is drawn and
// uploaded by the CPU, and one decoder thread makes FFmpeg redraw it for far
// more frames. NVENC keeps them too, since NVDEC decodes slower with one.
func oneThreadToneMapDecode(opts TranscodeOpts) bool {
	return opts.ToneMapMode == tonemap.ModeHardware && !bitmapBurnInActive(opts)
}

// oneThreadHEVCDecode reports whether a plain HEVC transcode on QSV should
// decode with one host thread. The GPU does the decoding, so more threads only
// hold more surfaces: on a UHD 770 and an Arc A310, a 4K stream used about
// twice the GPU memory and started no sooner.
func oneThreadHEVCDecode(opts TranscodeOpts) bool {
	return opts.ToneMapMode == "" && opts.SourceVideoProgressive &&
		(!opts.SubtitleBurnIn || opts.SubtitleTrackIndex < 0) &&
		isAVCOrHEVCSource(opts.SourceVideoCodec) && !isAVCSource(opts.SourceVideoCodec)
}

// captionFilterThreads is the filter thread count limitCaptionThreads selects.
const captionFilterThreads = "2"

// limitCaptionThreads reports whether text burned into a GPU-decoded picture up
// to 1080p should run on few threads. FFmpeg downloads the picture, scales it
// and draws the text on the CPU. With a filter thread per core, handing out a
// picture this small costs about as much CPU time as scaling it. 4K keeps more
// threads, which it needs to stay ahead of playback.
func limitCaptionThreads(opts TranscodeOpts) bool {
	return opts.ToneMapMode == "" && textSubtitleBurnInActive(opts) && opts.SourceVideoProgressive &&
		opts.SourceVideoHeight > 0 && opts.SourceVideoHeight <= 1080
}

// inputProbeBudget returns the -analyzeduration and -probesize for an FFmpeg
// input. Matroska and MP4 describe their tracks in the container header, so a
// tight probe avoids scanning megabytes of sparse subtitle packets before
// frame 0. MPEG transport and program streams describe a track only through
// its packets, so they keep the wide 3 s / 5 MB probe; so does wide, for
// callers that need it regardless of the container.
func inputProbeBudget(path string, wide bool) (analyzeDuration, probeSize string) {
	if wide || needsWideInputProbe(path) {
		return "3000000", "5000000"
	}
	return "500000", "500000"
}

// needsWideInputProbe reports whether an input may carry stream parameters
// only in its packets: an MPEG transport or program stream by its extension,
// or an input whose container the path cannot tell, such as the relay URL a
// transcode node reads a source through when it lacks the media mount.
func needsWideInputProbe(path string) bool {
	if strings.Contains(path, "://") {
		return true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".m2ts", ".mts", ".m2t", ".trp", ".mpg", ".mpeg", ".vob", ".m2p", ".evo":
		return true
	default:
		return false
	}
}

// transcodeCPUs returns how many CPUs a software transcode can use. FFmpeg sees
// every CPU of the host, and so does NumCPU. GOMAXPROCS also follows the CPU
// limit of a container.
func transcodeCPUs() int {
	return min(runtime.NumCPU(), runtime.GOMAXPROCS(0))
}

// softwareDecodeThreadLimit bounds FFmpeg's input decoder thread count for
// live CPU-decoded starts. On speed preset for libx264, returning 0 leaves
// FFmpeg's auto decoder threading active for maximum throughput; balanced and
// quality bound decode threads to min(10, max(4, cpus/2)) to reduce thread
// contention with the encoder pool.
func softwareDecodeThreadLimit(opts TranscodeOpts, isVideoCopy, isAudioCopy bool) int {
	if isVideoCopy {
		if !isAudioCopy {
			return 1
		}
		return 0
	}
	if !opts.SoftwareVideoDecode && isHardwareTranscodeBackend(opts.HWAccel) {
		return 0
	}
	cpus := transcodeCPUs()
	if opts.ToneMapMode != "" {
		capThreads := 4
		if opts.ToneMapMode == tonemap.ModeSoftware {
			capThreads = 8
		} else if h, ok := scaleTargetHeight(opts.TargetResolution); ok && h > 1080 {
			capThreads = 8
		}
		return min(cpus, capThreads)
	}
	if effectiveTargetVideoCodec(opts) == transcodeCodecHEVC {
		return min(cpus, 8)
	}
	if NormalizeTranscodePreset(opts.TranscodePreset) == TranscodePresetSpeed {
		return 0
	}
	return min(cpus, min(10, max(4, cpus/2)))
}

// softwareEncodeThreadLimit bounds FFmpeg's software encoder and filter thread
// pool on high-core servers while preserving throughput on multi-core hosts:
// speed caps at 20, balanced/quality cap at 16, targeting 75% of logical CPUs
// with a floor of 8 (clamped to transcodeCPUs). HDR tone-map encodes retain
// their dedicated caps (16 software tone-map, 12 >1080p, 8 otherwise).
func softwareEncodeThreadLimit(opts TranscodeOpts) int {
	cpus := transcodeCPUs()
	if opts.ToneMapMode != "" {
		capThreads := 8
		if opts.ToneMapMode == tonemap.ModeSoftware {
			capThreads = 16
		} else if h, ok := scaleTargetHeight(opts.TargetResolution); ok && h > 1080 {
			capThreads = 12
		}
		return min(cpus, capThreads)
	}
	capMax := 16
	if NormalizeTranscodePreset(opts.TranscodePreset) == TranscodePresetSpeed {
		capMax = 20
	}
	return min(cpus, min(capMax, max(8, cpus*3/4)))
}

// restartX264Params and fastStartX264Params preserve the dedicated x264
// lookahead split used by HDR tone-map software encodes.
const (
	restartX264Params   = "mbtree=1:rc-lookahead=10"
	fastStartX264Params = "sync-lookahead=0:rc-lookahead=0"
)

func toneMapVideoPreset(opts TranscodeOpts, hwAccel string) string {
	isHEVC := strings.EqualFold(opts.TargetCodecVideo, transcodeCodecHEVC)
	if opts.preparedFileEncode {
		if hwAccel != transcodeHWQSV && isHEVC {
			return "fast"
		}
		return encoderPresetMedium
	}
	if hwAccel == transcodeHWQSV {
		return "veryfast"
	}
	if opts.FastStart || !isHEVC {
		return "superfast"
	}
	return "veryfast"
}

func appendToneMapCappedVBRArgs(args []string, capKbps int) []string {
	return append(args,
		"-b:v", fmt.Sprintf("%dk", capKbps*9/10),
		"-maxrate", fmt.Sprintf("%dk", capKbps),
		"-bufsize", fmt.Sprintf("%dk", capKbps*2))
}

// toneMapVTSpeedTier reports whether a tone-mapped VideoToolbox stream encodes
// with the SDR speed tier's rate control. Like every tone-map recipe it ignores
// the transcode preset, which covers SDR sources only.
func toneMapVTSpeedTier(opts TranscodeOpts) bool {
	return opts.HWAccel == transcodeHWVideoToolbox && !opts.preparedFileEncode && vtVBRActive(opts)
}

// appendToneMapVideoToolboxRateControl uses the speed tier for streams, because
// -maxrate with -bufsize alone holds VideoToolbox to about three quarters of
// the bitrate asked for. Prepared files, and an FFmpeg without -vbr, keep them.
func appendToneMapVideoToolboxRateControl(args []string, opts TranscodeOpts) []string {
	if toneMapVTSpeedTier(opts) {
		opts.TranscodePreset = TranscodePresetSpeed
		return appendVideoToolboxRateControl(args, opts)
	}
	bitrateKbps := videoToolboxTargetBitrateKbps(opts)
	return append(args,
		"-b:v", fmt.Sprintf("%dk", bitrateKbps),
		"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
		"-bufsize", fmt.Sprintf("%dk", bitrateKbps*2),
	)
}

// qsvUHDToneMap checks the QSV input and output bounds. Smaller rungs
// still need the full visible picture before OpenCL scales it.
func qsvUHDToneMap(opts TranscodeOpts) bool {
	height, _ := scaleTargetHeight(opts.TargetResolution)
	cropped := opts.SourceVideoHeight >= 1440 && opts.SourceVideoHeight < 2160 && opts.SourceVideoHeight%2 == 0 &&
		opts.ToneMapSourceKind == tonemap.SourcePQ && sourceIsHEVCMain10(opts)
	return opts.HWAccel == transcodeHWQSV && opts.ToneMapMode == tonemap.ModeHardware &&
		opts.ToneMapFilter == tonemap.HardwareFilterSiloOpenCL && !tonemap.IsSDRSource(opts.ToneMapSourceKind) &&
		!opts.SoftwareVideoDecode && !opts.gpuDecodeFailed && !opts.softwareEncode && !opts.preparedFileEncode &&
		opts.SourceVideoProgressive && opts.SourceVideoWidth == 3840 && (opts.SourceVideoHeight == 2160 || cropped) &&
		opts.TargetBitrateKbps > 0 && (height > 0 && height <= opts.SourceVideoHeight || opts.TargetResolution == "")
}

// Only native HEVC output uses the deeper queue and optional GPU text.
func qsvFullSizeHDR(opts TranscodeOpts) bool {
	return qsvUHDToneMap(opts) && normalizeCodecV3(opts.TargetCodecVideo) == transcodeCodecHEVC && !sourceNeedsScale(opts)
}

func appendToneMapHWVideoArgs(args []string, opts TranscodeOpts, codec string, hasBitrateCap bool) ([]string, bool) {
	preset := toneMapVideoPreset(opts, opts.HWAccel)
	switch {
	case opts.HWAccel == transcodeHWQSV && codec == transcodeCodecH264:
		args = append(args, "-c:v", "h264_qsv", "-preset", preset)
		if !opts.preparedFileEncode {
			args = append(args, "-async_depth", "1", "-bf", "0", "-look_ahead", "0")
		}
		if hasBitrateCap {
			return appendToneMapCappedVBRArgs(args, opts.TargetBitrateKbps), true
		}
		return append(args, "-global_quality", "23"), true
	case opts.HWAccel == transcodeHWQSV && codec == transcodeCodecHEVC:
		args = append(args, "-c:v", "hevc_qsv", "-preset", preset)
		if !opts.preparedFileEncode {
			depth := "1"
			// At 4K the next tone map can overlap a long HEVC encode.
			// Keep one frame in flight for smaller live outputs.
			if qsvFullSizeHDR(opts) && (!opts.SubtitleBurnIn || qsvGPUTextSubtitleActive(opts)) && hwDeviceActiveCount(opts.HWDevice) <= 1 {
				depth = "2"
			}
			args = append(args, "-async_depth", depth, "-bf", "0")
		}
		if hasBitrateCap {
			return appendToneMapCappedVBRArgs(args, opts.TargetBitrateKbps), true
		}
		return append(args, "-global_quality", "28"), true
	case opts.HWAccel == transcodeHWVAAPI && (codec == transcodeCodecH264 || codec == transcodeCodecHEVC):
		enc, qp := encoderH264VAAPI, "23"
		if codec == transcodeCodecHEVC {
			enc, qp = hevcVAAPIEncoderV3, "28"
		}
		args = append(args, "-c:v", enc)
		if hasBitrateCap {
			return appendToneMapCappedVBRArgs(appendVAAPIRateControl(args, opts), opts.TargetBitrateKbps), true
		}
		return append(args, "-qp", qp), true
	case opts.HWAccel == transcodeHWNVENC && (codec == transcodeCodecH264 || codec == transcodeCodecHEVC):
		enc, cq := encoderH264NVENC, "23"
		if codec == transcodeCodecHEVC {
			enc, cq = "hevc_nvenc", "28"
		}
		args = append(args, "-c:v", enc, "-rc:v", "vbr")
		if !opts.preparedFileEncode {
			args = append(args, "-preset", "p2", "-rc-lookahead", "0")
		}
		if hasBitrateCap {
			return appendToneMapCappedVBRArgs(args, opts.TargetBitrateKbps), true
		}
		return append(args, "-cq:v", cq, "-b:v", "0"), true
	case opts.HWAccel == transcodeHWVideoToolbox && codec == transcodeCodecH264:
		args = append(args, "-c:v", "h264_videotoolbox")
		if !videoToolboxUsesHardwareSurface(opts) {
			args = append(args, "-pix_fmt", pixelFormatYUV420P)
		}
		args = appendToneMapVideoToolboxRateControl(append(args, "-profile:v", "high"), opts)
		return appendVideoBitstreamFilter(args, videoToolboxH264SARBitstreamFilter(opts)), true
	case opts.HWAccel == transcodeHWVideoToolbox && codec == transcodeCodecHEVC:
		args = append(args, "-c:v", "hevc_videotoolbox")
		if !videoToolboxUsesHardwareSurface(opts) {
			args = append(args, "-pix_fmt", pixelFormatYUV420P, "-profile:v", hevcMainProfileV3)
		} else if opts.ToneMapMode != tonemap.ModeHardware {
			args = append(args, "-profile:v", hevcMainProfileV3)
		}
		return appendToneMapVideoToolboxRateControl(args, opts), true
	default:
		return args, false
	}
}

// Frame workers avoid synchronizing slices on every picture.
// For 24 fps PQ movies, trellis quantization preserves fine detail at the
// highest 720p bitrate. Keep slices at lower rates to protect motion.
func hdrFrameX264Params(opts TranscodeOpts, codec string, threads int) string {
	if !opts.FastStart || codec != transcodeCodecH264 || threads < 8 ||
		opts.ToneMapMode != tonemap.ModeSoftware || opts.ToneMapFilter != tonemap.SoftwareFilterSilo ||
		!opts.SourceVideoProgressive || opts.SubtitleBurnIn || opts.SourceVideoHeight != 2160 {
		return ""
	}
	height, ok := scaleTargetHeight(opts.TargetResolution)
	if !ok || height != 720 {
		return ""
	}
	const frames = fastStartX264Params + ":sliced-threads=0"
	if opts.SourceFrameRate >= 50 && opts.SourceFrameRate <= 60 &&
		opts.TargetBitrateKbps >= 2000 && opts.TargetBitrateKbps <= 4000 &&
		(opts.ToneMapSourceKind == tonemap.SourcePQ || opts.ToneMapSourceKind == tonemap.SourceHLG) {
		return frames
	}
	if opts.TargetBitrateKbps == 4000 && opts.SegmentDuration == defaultSegmentDuration &&
		opts.SourceFrameRate >= 23.976 && opts.SourceFrameRate <= 24 &&
		opts.ToneMapSourceKind == tonemap.SourcePQ && opts.SourceVideoWidth == 3840 && sourceIsHEVCMain10(opts) {
		return frames + ":trellis=1"
	}
	return ""
}

func appendToneMapCPUCodecArgs(args []string, opts TranscodeOpts, codec, preset string) []string {
	threads := 0
	fastParams := fastStartX264Params + ":sliced-threads=1"
	if !opts.preparedFileEncode {
		threads = softwareEncodeThreadLimit(opts)
		if frames := hdrFrameX264Params(opts, codec, threads); frames != "" {
			args = append(args, "-threads", "4", "-filter_threads", "8")
			fastParams = frames
		} else {
			args = appendCPUEncodeThreadArgs(args, opts, codec, threads)
		}
	}
	if codec == transcodeCodecHEVC {
		args = append(args, "-c:v", "libx265", "-preset", preset, "-crf", "28", "-pix_fmt", pixelFormatYUV420P)
		if opts.preparedFileEncode {
			return args
		}
		// With an open GOP, x265 can mark a scene cut as a keyframe and
		// emit a plain I picture at the forced HLS boundary instead.
		params := fmt.Sprintf("scenecut=0:open-gop=0:pools=%d:frame-threads=%d", threads, min(threads, 4))
		if opts.FastStart {
			params += ":rc-lookahead=5"
		}
		return append(args, "-x265-params", params)
	}
	args = append(args, "-c:v", "libx264", "-preset", preset, "-crf", "23",
		"-pix_fmt", pixelFormatYUV420P, "-profile:v", "high")
	if opts.preparedFileEncode {
		return args
	}
	x264Params := restartX264Params
	if opts.FastStart {
		x264Params = fastParams
	}
	return append(args, "-x264-params", x264Params)
}

func appendToneMapVideoArgs(args []string, opts TranscodeOpts, codec string, hasBitrateCap bool) []string {
	if hwArgs, handled := appendToneMapHWVideoArgs(args, opts, codec, hasBitrateCap); handled {
		return hwArgs
	}
	preset := toneMapVideoPreset(opts, opts.HWAccel)
	args = appendToneMapCPUCodecArgs(args, opts, codec, preset)
	if hasBitrateCap {
		args = append(args,
			"-maxrate", fmt.Sprintf("%dk", opts.TargetBitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", opts.TargetBitrateKbps*2))
	}
	return args
}

// appendVideoArgs adds video codec arguments.
func appendVideoArgs(args []string, opts TranscodeOpts) []string {
	if opts.softwareEncode {
		opts.HWAccel = transcodeHWNone
	}
	codec := effectiveTargetVideoCodec(opts)
	if codec == codecCopyV3 {
		return append(args, "-c:v", "copy")
	}

	hasBitrateCap := opts.TargetBitrateKbps > 0
	if opts.ToneMapMode != "" {
		args = appendToneMapVideoArgs(args, opts, codec, hasBitrateCap)
		args = append(args,
			"-color_range", "tv",
			"-color_primaries", "bt709",
			"-color_trc", "bt709",
		)
		// FFmpeg treats -colorspace as a requested pixel conversion for VAAPI,
		// QSV, and CUDA frames. VideoToolbox has already downloaded an NV12
		// software frame here and needs the explicit matrix because its encoder
		// otherwise preserves the source BT.2020 matrix in the H.264 stream.
		if opts.ToneMapMode == tonemap.ModeSoftware || opts.HWAccel == transcodeHWVideoToolbox || opts.softwareEncode {
			args = append(args, "-colorspace", "bt709")
		}
		return args
	}

	preset := NormalizeTranscodePreset(opts.TranscodePreset)

	switch {
	case opts.HWAccel == transcodeHWQSV && codec == transcodeCodecH264:
		args = appendQSVH264VideoArgs(args, opts, preset, hasBitrateCap)
	case opts.HWAccel == transcodeHWQSV && codec == transcodeCodecHEVC:
		args = appendQSVHEVCVideoArgs(args, opts, preset, hasBitrateCap)
	case opts.HWAccel == transcodeHWVAAPI && codec == transcodeCodecH264:
		args = appendVAAPIVideoArgs(args, opts, preset, false, hasBitrateCap)
	case opts.HWAccel == transcodeHWVAAPI && codec == transcodeCodecHEVC:
		args = appendVAAPIVideoArgs(args, opts, preset, true, hasBitrateCap)
	case opts.HWAccel == transcodeHWNVENC && codec == transcodeCodecH264:
		args = appendNVENCH264VideoArgs(args, opts, preset, hasBitrateCap)
	case opts.HWAccel == transcodeHWNVENC && codec == transcodeCodecHEVC:
		args = appendNVENCHEVCVideoArgs(args, opts, preset, hasBitrateCap)
	case opts.HWAccel == transcodeHWVideoToolbox && codec == transcodeCodecH264:
		// 8-bit output for browser MSE compatibility (mirrors the libx264
		// path); VideoToolbox has no 10-bit H.264 encode. Hardware surface
		// paths already hand IOSurfaces directly to VideoToolbox.
		args = append(args, "-c:v", "h264_videotoolbox")
		if !videoToolboxUsesHardwareSurface(opts) {
			args = append(args, "-pix_fmt", "yuv420p")
		}
		args = append(args, "-profile:v", "high")
		args = appendVideoToolboxRateControl(args, opts)
		args = appendVideoBitstreamFilter(args, videoToolboxH264SARBitstreamFilter(opts))
	case opts.HWAccel == transcodeHWVideoToolbox && codec == transcodeCodecHEVC:
		// HLS HEVC delivery promises Main 8-bit SDR output. Hardware surface
		// paths omit -pix_fmt yuv420p so IOSurfaces stay zero-copy.
		args = append(args, "-c:v", "hevc_videotoolbox")
		if !videoToolboxUsesHardwareSurface(opts) {
			args = append(args, "-pix_fmt", pixelFormatYUV420P, "-profile:v", hevcMainProfileV3)
		} else if opts.ToneMapMode != tonemap.ModeHardware {
			args = append(args, "-profile:v", hevcMainProfileV3)
		}
		args = appendVideoToolboxRateControl(args, opts)
	default:
		args = appendCPUVideoArgs(args, opts, codec, preset, hasBitrateCap)
	}

	return args
}

func appendQSVH264VideoArgs(args []string, opts TranscodeOpts, preset string, hasBitrateCap bool) []string {
	if opts.preparedFileEncode {
		args = append(args, "-c:v", "h264_qsv", "-preset", encoderPresetMedium)
		if hasBitrateCap {
			return appendCappedVBRArgs(args, opts.TargetBitrateKbps)
		}
		return append(args, "-global_quality", "23")
	}
	if qsvVMEActive(opts) {
		return appendQSVH264VMEVideoArgs(args, opts, preset, hasBitrateCap)
	}
	// Arc dGPU / VDENC-only QSV path.
	qsvPreset := encoderPresetMedium
	switch preset {
	case TranscodePresetSpeed:
		qsvPreset = "veryfast"
	case TranscodePresetQuality:
		qsvPreset = "slower"
	}
	args = append(args, "-c:v", "h264_qsv", "-profile:v", "high", "-preset", qsvPreset, "-async_depth", "2", "-bf", "3", "-mbbrc", "1")
	if hasBitrateCap {
		return appendQSVVBRArgs(args, opts.TargetBitrateKbps)
	}
	return append(args, "-global_quality", "23")
}

func appendQSVH264VMEVideoArgs(args []string, opts TranscodeOpts, preset string, hasBitrateCap bool) []string {
	if preset == TranscodePresetSpeed && intelLowPowerActive(opts) {
		args = append(args, "-c:v", "h264_qsv", "-profile:v", "high", "-low_power", "1", "-preset", encoderPresetMedium, "-mbbrc", "1")
		if hasBitrateCap {
			return appendQSVVBRArgs(args, opts.TargetBitrateKbps)
		}
		return append(args, "-global_quality", "23")
	}
	qsvPreset := "faster"
	switch preset {
	case TranscodePresetSpeed:
		// Broadwell (Gen8) and other VME-only GPUs without H.264 VDENC stay on
		// VME with the fastest preset instead of forcing -low_power 1.
		qsvPreset = "veryfast"
	case TranscodePresetQuality:
		qsvPreset = "veryslow"
	}
	args = append(args, "-c:v", "h264_qsv", "-profile:v", "high", "-low_power", "0", "-preset", qsvPreset, "-mbbrc", "1")
	if hasBitrateCap {
		return appendCappedVBRArgs(args, opts.TargetBitrateKbps)
	}
	return append(args, "-global_quality", "23")
}

func appendQSVHEVCVideoArgs(args []string, opts TranscodeOpts, preset string, hasBitrateCap bool) []string {
	if opts.preparedFileEncode {
		args = append(args, "-c:v", "hevc_qsv", "-preset", encoderPresetMedium)
		if hasBitrateCap {
			return appendCappedVBRArgs(args, opts.TargetBitrateKbps)
		}
		return append(args, "-global_quality", "28")
	}
	vme := qsvVMEActive(opts)
	qsvPreset := encoderPresetMedium
	switch preset {
	case TranscodePresetSpeed:
		if !vme {
			qsvPreset = "veryfast"
		}
	case TranscodePresetQuality:
		if vme {
			qsvPreset = "veryslow"
		} else {
			qsvPreset = "slower"
		}
	}
	args = append(args, "-c:v", "hevc_qsv", "-profile:v", hevcMainProfileV3)
	if intelLowPowerActive(opts) {
		args = append(args, "-low_power", "1")
	}
	args = append(args, "-preset", qsvPreset)
	if !vme {
		args = append(args, "-async_depth", "2")
	}
	args = append(args, "-mbbrc", "1", "-extbrc", "1", "-gpb", "0")
	if hasBitrateCap {
		return appendQSVVBRArgs(args, opts.TargetBitrateKbps)
	}
	return append(args, "-global_quality", "28")
}

func appendVAAPIVideoArgs(args []string, opts TranscodeOpts, preset string, isHEVC, hasBitrateCap bool) []string {
	encoder, profile, qp := encoderH264VAAPI, "high", "23"
	if isHEVC {
		encoder, profile, qp = "hevc_vaapi", hevcMainProfileV3, "28"
	}
	args = append(args, "-c:v", encoder)
	if !opts.preparedFileEncode {
		args = append(args, "-profile:v", profile)
		args = appendVAAPILivePresetArgs(args, opts, preset, isHEVC)
	}
	if hasBitrateCap {
		// An explicit -qp selects CQP, which ignores -maxrate entirely.
		return appendCappedVBRArgs(appendVAAPIRateControl(args, opts), opts.TargetBitrateKbps)
	}
	return append(args, "-qp", qp)
}

func appendVAAPILivePresetArgs(args []string, opts TranscodeOpts, preset string, isHEVC bool) []string {
	if opts.sdrCaps.amdVAAPI == sdrCapYes && !isHEVC && opts.TargetBitrateKbps > 0 {
		// Mesa encodes the preset in bits 1–2, pre-encoding in bit 3,
		// and the custom setting flag in bit 0. Level 1 enables adaptive
		// quantization and lost detail on Radeon. Keep Balanced unchanged.
		switch preset {
		case TranscodePresetSpeed:
			return append(args, "-quality", "3", "-bf", "0")
		case TranscodePresetQuality:
			return append(args, "-quality", "13")
		}
	}
	if !qsvVMEActive(opts) {
		switch preset {
		case TranscodePresetSpeed:
			return append(args, "-quality", "7")
		case TranscodePresetQuality:
			return append(args, "-quality", "1")
		default:
			return append(args, "-quality", "4")
		}
	}
	switch preset {
	case TranscodePresetSpeed:
		if intelLowPowerActive(opts) {
			args = append(args, "-low_power", "1")
		} else {
			if !isHEVC {
				args = append(args, "-low_power", "0")
			}
			args = append(args, "-quality", "7")
		}
		if !isHEVC {
			args = append(args, "-bf", "0")
		}
		return args
	case TranscodePresetQuality:
		if !isHEVC {
			args = append(args, "-low_power", "0")
		}
		return append(args, "-quality", "1")
	default:
		if !isHEVC {
			args = append(args, "-low_power", "0")
		}
		return args
	}
}

func appendNVENCH264VideoArgs(args []string, opts TranscodeOpts, preset string, hasBitrateCap bool) []string {
	if opts.preparedFileEncode {
		args = append(args, "-c:v", "h264_nvenc", "-rc:v", "vbr")
		if hasBitrateCap {
			return appendCappedVBRArgs(args, opts.TargetBitrateKbps)
		}
		return append(args, "-cq:v", "23", "-b:v", "0")
	}
	args = append(args, "-c:v", "h264_nvenc", "-rc:v", "vbr", "-profile:v", "high")
	cq := "24"
	switch preset {
	case TranscodePresetSpeed:
		args = append(args, "-preset", "p1")
		cq = "25"
	case TranscodePresetQuality:
		args = append(args, "-preset", "p7", "-bf", "4")
		if nvencH264TFActive(opts) {
			args = append(args, "-tf_level", "4")
		}
	default:
		args = append(args, "-preset", "p3")
	}
	args = append(args, "-cq:v", cq, "-b:v", "0")
	if hasBitrateCap {
		args = append(args,
			"-maxrate", fmt.Sprintf("%dk", opts.TargetBitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", opts.TargetBitrateKbps*2),
		)
	}
	return args
}

func appendNVENCHEVCVideoArgs(args []string, opts TranscodeOpts, preset string, hasBitrateCap bool) []string {
	if opts.preparedFileEncode {
		args = append(args, "-c:v", "hevc_nvenc", "-rc:v", "vbr")
		if hasBitrateCap {
			return appendCappedVBRArgs(args, opts.TargetBitrateKbps)
		}
		return append(args, "-cq:v", "28", "-b:v", "0")
	}
	args = append(args, "-c:v", "hevc_nvenc", "-rc:v", "vbr", "-profile:v", hevcMainProfileV3)
	cq := "24"
	switch preset {
	case TranscodePresetSpeed:
		args = append(args, "-preset", "p1")
		cq = "25"
	case TranscodePresetQuality:
		if nvencHEVCQualityTFActive(opts) {
			args = append(args, "-preset", "p7", "-tune", "hq", "-multipass", "qres", "-rc-lookahead", "20", "-lookahead_level", "3", "-bf", "4", "-tf_level", "4")
		} else {
			// Omit -bf in the conservative fallback: Pascal/Volta GPUs support
			// hevc_nvenc with 0 HEVC B-frames and fail init if -bf > 0 is passed.
			args = append(args, "-preset", "p5", "-multipass", "qres", "-rc-lookahead", "20")
		}
	default:
		args = append(args, "-preset", "p4")
		if nvencHEVCSplitEncodeActive(opts) {
			args = append(args, "-split_encode_mode", "2")
		}
	}
	args = append(args, "-cq:v", cq, "-b:v", "0")
	if hasBitrateCap {
		args = append(args,
			"-maxrate", fmt.Sprintf("%dk", opts.TargetBitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", opts.TargetBitrateKbps*2),
		)
	}
	return args
}

func appendCPUVideoArgs(args []string, opts TranscodeOpts, codec, preset string, hasBitrateCap bool) []string {
	// CPU encoding — force yuv420p for 8-bit MSE compatibility.
	encThreads := 0
	if !opts.preparedFileEncode {
		encThreads = softwareEncodeThreadLimit(opts)
		args = appendCPUEncodeThreadArgs(args, opts, codec, encThreads)
	}
	if codec == transcodeCodecHEVC {
		args = appendCPUHEVCVideoArgs(args, opts, preset, encThreads)
	} else {
		args = appendCPUH264VideoArgs(args, opts, preset)
	}
	if hasBitrateCap {
		args = append(args,
			"-maxrate", fmt.Sprintf("%dk", opts.TargetBitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", opts.TargetBitrateKbps*2),
		)
	}
	return args
}

func appendCPUEncodeThreadArgs(args []string, opts TranscodeOpts, codec string, encThreads int) []string {
	if encThreads <= 0 {
		return args
	}
	ts := strconv.Itoa(encThreads)
	// Never pass output -threads to libx265: FFmpeg's libx265.c maps it
	// to frameNumThreads instead of WPP thread pools.
	if codec != transcodeCodecHEVC {
		args = append(args, "-threads", ts)
	}
	if opts.ToneMapMode == tonemap.ModeSoftware {
		args = append(args, "-filter_threads", ts)
	}
	return args
}

func appendCPUHEVCVideoArgs(args []string, opts TranscodeOpts, preset string, encThreads int) []string {
	if opts.preparedFileEncode {
		// Software HEVC at "medium" takes hours for a 4K film; "fast" keeps
		// download preparation practical while still beating veryfast.
		return append(args, "-c:v", "libx265", "-preset", "fast", "-crf", "28", "-pix_fmt", "yuv420p")
	}
	crf, lookahead := "23", 15
	switch preset {
	case TranscodePresetSpeed:
		crf, lookahead = "24", 10
	case TranscodePresetQuality:
		crf, lookahead = "22", 20
	}
	pools := max(1, encThreads)
	asmParam := ""
	if runtime.GOARCH == "amd64" {
		asmParam = "asm=avx512:"
	}
	keyintParam := ""
	if opts.SourceFrameRate > 0 && opts.SourceFrameRate <= 240 {
		gop := segmentGOPFrames(opts)
		keyintParam = fmt.Sprintf("keyint=%d:min-keyint=%d:", gop, gop)
	}
	x265Params := fmt.Sprintf(
		"%sscenecut=0:open-gop=0:info=0:pools=%d:frame-threads=4:%src-lookahead=%d:bframes=4:aq-mode=2:rskip=2:rskip-edge-threshold=2:sao=0:strong-intra-smoothing=0:subme=3:merange=25:ctu=32:max-tu-size=32",
		keyintParam, pools, asmParam, lookahead,
	)
	return append(args, "-c:v", "libx265", "-preset", "veryfast", "-crf", crf, "-pix_fmt", "yuv420p", "-x265-params", x265Params)
}

func appendCPUH264VideoArgs(args []string, opts TranscodeOpts, preset string) []string {
	if opts.preparedFileEncode {
		return append(args, "-c:v", "libx264", "-preset", encoderPresetMedium, "-crf", "23", "-pix_fmt", "yuv420p", "-profile:v", "high")
	}
	x264Preset, crf, lookahead := "faster", "22", 15
	switch preset {
	case TranscodePresetSpeed:
		x264Preset, crf, lookahead = "superfast", "23", 10
	case TranscodePresetQuality:
		x264Preset, crf, lookahead = encoderPresetMedium, "21", 25
	}
	x264Params := fmt.Sprintf("open-gop=0:mbtree=1:rc-lookahead=%d:trellis=1:aq-mode=2:aq-strength=0.8:deblock=-1,-1", lookahead)
	return append(args,
		"-c:v", "libx264",
		"-preset", x264Preset,
		"-crf", crf,
		"-pix_fmt", "yuv420p",
		"-profile:v", "high",
		"-x264-params", x264Params,
	)
}

// appendVAAPIRateControl forces the capped mode resolveVAAPIRateControl
// found on the device; FFmpeg's automatic mode could pick AVBR, which does
// not honor -maxrate.
func appendVAAPIRateControl(args []string, opts TranscodeOpts) []string {
	if opts.vaapiRateControl != "" {
		return append(args, "-rc_mode", opts.vaapiRateControl)
	}
	return args
}

// appendCappedVBRArgs applies the full 1.0x target bitrate ceiling for
// hardware encoders (VAAPI, QSV VME CBR-HRD, and prepared downloads).
func appendCappedVBRArgs(args []string, capKbps int) []string {
	return append(args,
		"-b:v", fmt.Sprintf("%dk", capKbps),
		"-maxrate", fmt.Sprintf("%dk", capKbps),
		"-bufsize", fmt.Sprintf("%dk", capKbps*2))
}

// appendQSVVBRArgs keeps QSV in VBR (rather than CBR padding) at full 1.0x
// target bitrate by setting maxrate to B*1000+1 bps.
func appendQSVVBRArgs(args []string, capKbps int) []string {
	return append(args,
		"-b:v", fmt.Sprintf("%dk", capKbps),
		"-maxrate", strconv.Itoa(capKbps*1000+1),
		"-bufsize", fmt.Sprintf("%dk", capKbps*2))
}

func videoToolboxTargetBitrateKbps(opts TranscodeOpts) int {
	bitrateKbps := opts.TargetBitrateKbps
	if bitrateKbps <= 0 {
		bitrateKbps = map[string]int{
			transcodeResolution480p:  1_500,
			transcodeResolution720p:  2_000,
			transcodeResolution1080p: 6_000,
			transcodeResolution2160p: 20_000,
		}[opts.TargetResolution]
		if bitrateKbps == 0 {
			bitrateKbps = 6_000
		}
	}
	return bitrateKbps
}

func appendVideoToolboxRateControl(args []string, opts TranscodeOpts) []string {
	bitrateKbps := videoToolboxTargetBitrateKbps(opts)
	if opts.preparedFileEncode {
		return append(args,
			"-b:v", fmt.Sprintf("%dk", bitrateKbps),
			"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", bitrateKbps*2),
		)
	}
	if effectiveTargetVideoCodec(opts) == transcodeCodecHEVC {
		// With B-frames, hevc_videotoolbox lets the pictures shown just before a
		// keyframe depend on it. A segment then opens with pictures that belong
		// to the one before, its fMP4 keyframe takes their timestamp, and
		// AVPlayer drops a frame at every segment boundary.
		args = append(args, "-flags", "+cgop")
	}
	preset := NormalizeTranscodePreset(opts.TranscodePreset)
	if vtVBRActive(opts) {
		switch preset {
		case TranscodePresetSpeed:
			return append(args,
				"-b:v", fmt.Sprintf("%dk", bitrateKbps),
				"-vbr", "1",
				"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
				"-vbv_buf_dur", "2.0",
				"-prio_speed", "1",
				"-bf", "2",
				"-spatial_aq", "0",
			)
		case TranscodePresetQuality:
			return append(args,
				"-b:v", fmt.Sprintf("%dk", bitrateKbps),
				"-vbr", "1",
				"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
				"-vbv_buf_dur", "4.0",
				"-prio_speed", "0",
				"-bf", "2",
				"-lookahead", "16",
				"-spatial_aq", "0",
			)
		default:
			return append(args,
				"-b:v", fmt.Sprintf("%dk", bitrateKbps),
				"-vbr", "1",
				"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
				"-vbv_buf_dur", "2.5",
				"-prio_speed", "0",
				"-bf", "2",
				"-lookahead", "4",
				"-spatial_aq", "0",
			)
		}
	}
	// Fallback on silo4 / stock FFmpeg without -vbr/-lookahead: omit -spatial_aq
	// (unavailable on FFmpeg 7.1.x). When the request asked for an explicit
	// bitrate cap (TargetBitrateKbps > 0), retain -maxrate/-bufsize so ABR
	// cannot bank idle scenes and burst 7x over the cap; uncapped defaults omit
	// -maxrate to avoid Apple VT's 0.70x legacy DataRateLimits starvation.
	args = append(args, "-b:v", fmt.Sprintf("%dk", bitrateKbps))
	if opts.TargetBitrateKbps > 0 {
		args = append(args,
			"-maxrate", fmt.Sprintf("%dk", bitrateKbps),
			"-bufsize", fmt.Sprintf("%dk", bitrateKbps*2),
		)
	} else {
		args = append(args, "-qmin", "-1", "-qmax", "-1")
	}
	if preset == TranscodePresetSpeed {
		args = append(args, "-prio_speed", "1")
	}
	return append(args, "-bf", "2")
}

// appendVideoFilterArgs appends the -vf or -filter_complex selection for an
// encoding (non-copy) video stream: the subtitle burn-in chain (which includes
// scaling and hw download/upload where needed) or the hwaccel-appropriate
// standalone scale filter, paired with CPU or hardware deinterlacing for SDR
// transcodes (see appendSDRDeinterlaceFilter).
// The ONE home of this decision — the HLS builder and the single-file
// prepare builder must always produce identical filter chains (a fix landing
// in only one of them silently ships wrong cached artifacts).
func appendVideoFilterArgs(args []string, opts TranscodeOpts) []string {
	start := len(args)
	if opts.ToneMapMode != "" {
		args = appendToneMapFilterArgs(args, opts)
	} else {
		args = appendSDRVideoFilterArgs(args, opts)
		args = appendSDRDeinterlaceFilter(args, start, opts)
	}
	return pinNVENCOutputSize(args, start, opts)
}

// The FFmpeg options that carry a video filter graph.
const (
	videoFilterOption        = "-vf"
	videoFilterComplexOption = "-filter_complex"
)

// appendSDRVideoFilterArgs appends the subtitle burn-in or scale graph of a
// transcode that does no tone mapping, or nothing when the encoder takes the
// decoded frames as they are.
func appendSDRVideoFilterArgs(args []string, opts TranscodeOpts) []string {
	switch {
	case bitmapBurnInActive(opts):
		return appendBitmapSubtitleBurnInArgs(args, opts)
	case opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0:
		return appendSubtitleBurnInArgs(args, opts)
	case opts.HWAccel == "qsv" && opts.SoftwareVideoDecode:
		return append(args, "-vf", qsvSoftwareDecodeFilter(opts.TargetResolution))
	case opts.HWAccel == "vaapi" && opts.SoftwareVideoDecode:
		return append(args, "-vf", vaapiSoftwareDecodeFilter(opts.TargetResolution))
	case opts.HWAccel == transcodeHWNVENC && opts.SoftwareVideoDecode:
		return append(args, "-vf", "format=nv12,hwupload,"+nvencSDRScaleFilter(opts, false))
	case opts.HWAccel == "qsv":
		if qsvNativeDecodeActive(opts) {
			if vf := qsvNativeSDRFilter(opts); vf != "" {
				return append(args, "-vf", vf)
			}
			return args
		}
		return append(args, "-vf", qsvVAAPISDRScaleFilter(opts))
	case opts.HWAccel == "vaapi":
		return append(args, "-vf", vaapiSDRScaleFilter(opts))
	case opts.HWAccel == transcodeHWNVENC:
		if vf := nvencSDRScaleFilter(opts, true); vf != "" {
			return append(args, "-vf", vf)
		}
		return args
	case opts.HWAccel == transcodeHWVideoToolbox && videoToolboxUsesHardwareSurface(opts):
		if vf := vtSDRScaleFilter(opts); vf != "" {
			return append(args, "-vf", vf)
		}
		return args
	default:
		if vf := cpuSDRScaleFilter(opts); vf != "" {
			return append(args, "-vf", vf)
		}
	}
	return args
}

func formatNVENCSDRScale(useSilo bool, dims string) string {
	if useSilo {
		if dims == "" {
			return siloScaleCUDAFilterName + "=algo=lanczos:format=nv12"
		}
		return fmt.Sprintf("%s=%s:algo=lanczos:format=nv12", siloScaleCUDAFilterName, dims)
	}
	if dims == "" {
		return "scale_cuda=format=nv12"
	}
	return fmt.Sprintf("scale_cuda=%s:interp_algo=lanczos:format=nv12", dims)
}

func nvencSDRScaleFilter(opts TranscodeOpts, allowPin bool) string {
	useSilo := siloScaleCUDAActive(opts)
	if allowPin {
		if width, height, pinned := nvencOutputSize(opts); pinned {
			return formatNVENCSDRScale(useSilo, fmt.Sprintf("w=%d:h=%d", width, height))
		}
		if opts.SourceVideoProgressive && sourceIsKnown8Bit(opts) && !sourceNeedsScale(opts) {
			return ""
		}
	}
	if sourceNeedsScale(opts) {
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			return formatNVENCSDRScale(useSilo, fmt.Sprintf("w=-2:h=%d", height))
		}
	}
	return formatNVENCSDRScale(useSilo, "")
}

func qsvNativeSDRFilter(opts TranscodeOpts) string {
	needsScale := sourceNeedsScale(opts)
	known8Bit := sourceIsKnown8Bit(opts)
	if !needsScale && known8Bit {
		return ""
	}
	parts := make([]string, 0, 4)
	if needsScale {
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			// vpp_qsv rejects negative dimensions below -1 ("Size values less than -1
			// are not acceptable"), so compute the nearest even aspect-preserving width
			// using vpp_qsv's built-in eval_expr variables (oh, a=iw/ih) with no commas.
			parts = append(parts, fmt.Sprintf("w=trunc(oh*a/2+0.5)*2:h=%d", height))
		}
	}
	if !known8Bit {
		parts = append(parts, "format=nv12")
	}
	if qsvVPPVEActive(opts) {
		parts = append(parts, "scale_mode=ve")
	}
	if !qsvVMEActive(opts) {
		parts = append(parts, "async_depth=2")
	}
	return "vpp_qsv=" + strings.Join(parts, ":")
}

func vaapiSDRScaleMode(opts TranscodeOpts) string {
	if qsvVMEActive(opts) {
		return "default"
	}
	return "hq"
}

func vaapiSDRScaleFilter(opts TranscodeOpts) string {
	mode := vaapiSDRScaleMode(opts)
	if sourceNeedsScale(opts) {
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			return fmt.Sprintf("scale_vaapi=w=-2:h=%d:format=nv12:mode=%s:extra_hw_frames=24", height, mode)
		}
	}
	return fmt.Sprintf("scale_vaapi=format=nv12:mode=%s:extra_hw_frames=24", mode)
}

func qsvVAAPISDRScaleFilter(opts TranscodeOpts) string {
	return vaapiSDRScaleFilter(opts) + ",hwmap=derive_device=qsv,format=qsv"
}

func vtSDRScaleFilter(opts TranscodeOpts) string {
	needsScale := sourceNeedsScale(opts)
	known8Bit := sourceIsKnown8Bit(opts)
	if !needsScale && known8Bit {
		return ""
	}
	if siloScaleVTActive(opts) {
		if needsScale {
			if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
				return fmt.Sprintf("%s=w=-2:h=%d:format=nv12:kernel=lanczos3", siloScaleVTFilterName, height)
			}
		}
		return siloScaleVTFilterName + "=w=iw:h=ih:format=nv12:kernel=lanczos3"
	}
	if needsScale {
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			return fmt.Sprintf("scale_vt=w=-2:h=%d", height)
		}
	}
	return ""
}

func cpuSDRScaleFilter(opts TranscodeOpts) string {
	if sourceNeedsScale(opts) {
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			if siloScaleActive(opts) {
				return fmt.Sprintf("%s=w=-2:h=%d:algo=lanczos:format=yuv420p", siloScaleFilterName, height)
			}
			return fmt.Sprintf("scale=-2:%d:flags=lanczos", height)
		}
	}
	if opts.SourceVideoBitDepth > 8 {
		return "format=yuv420p"
	}
	return ""
}

// toneMapGraphKind is the source kind this start's conversion graph is built
// for; see tonemap.GraphSource. Everything that depends on the recipe rather
// than the graph reads ToneMapSourceKind.
func (opts TranscodeOpts) toneMapGraphKind() tonemap.SourceKind {
	return tonemap.GraphSource(opts.ToneMapSourceKind, opts.ToneMapFilter, opts.profile81RPU)
}

// appendToneMapFilterArgs selects the subtitle-aware or scale-only tone-map
// graph and leaves args unchanged if no valid graph exists.
func appendToneMapFilterArgs(args []string, opts TranscodeOpts) []string {
	start := len(args)
	args = appendToneMapExecutorFilterArgs(args, opts)
	if opts.softwareEncode && toneMapGraphOutputsHardwareSurface(opts) {
		// Each GPU graph ends in NV12 surfaces (including silo_tonemap_vt when
		// no CPU subtitle filter downloaded it). Download only after
		// conversion, scaling, GPU subtitle composition, and HDR metadata
		// removal.
		const download = ",hwdownload,format=nv12"
		for i := start; i+1 < len(args); i++ {
			switch args[i] {
			case "-vf":
				args[i+1] += download
			case "-filter_complex":
				args[i+1] = strings.TrimSuffix(args[i+1], "[vout]") + download + "[vout]"
			}
		}
	}
	return args
}

// toneMapGraphOutputsHardwareSurface reports whether the tone-map filter graph
// for opts ends on a hardware GPU surface rather than system-memory frames.
func toneMapGraphOutputsHardwareSurface(opts TranscodeOpts) bool {
	if opts.ToneMapMode != tonemap.ModeHardware {
		return false
	}
	if opts.HWAccel != transcodeHWVideoToolbox {
		return true
	}
	if !tonemap.VideoToolboxOutputsHardwareNV12(opts.ToneMapFilter) || bitmapBurnInActive(opts) {
		return false
	}
	return !opts.SubtitleBurnIn || opts.SubtitleTrackIndex < 0 || vtGPUTextSubtitleActive(opts)
}

func appendToneMapExecutorFilterArgs(args []string, opts TranscodeOpts) []string {
	var filter string
	switch {
	case bitmapBurnInActive(opts):
		return appendToneMappedBitmapSubtitleArgs(args, opts)
	case opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0:
		filter = toneMappedTextSubtitleFilter(opts)
	default:
		filter = toneMapScaleFilter(opts)
	}
	if filter == "" {
		return args
	}
	if opts.SourceVideoHeight < 2160 && qsvUHDToneMap(opts) {
		// VAAPI can leave a top crop on the surface. Apply it before
		// OpenCL derives the aspect ratio. Matched surfaces pass through.
		filter = fmt.Sprintf("scale_vaapi=w=%d:h=%d,", opts.SourceVideoWidth, opts.SourceVideoHeight) + filter
		if sourceNeedsScale(opts) {
			// OpenCL uses the VAAPI link aspect ratio when resizing.
			filter = fmt.Sprintf("setdar=sar*%d/%d:max=100000,", opts.SourceVideoWidth, opts.SourceVideoHeight) + filter
		}
		// The fixed VAAPI target also handles size changes. FFmpeg's
		// automatic software scaler cannot read the QSV output.
		args = append(args, "-noautoscale")
	}
	return append(args, videoFilterOption, filter)
}

// softwareToneMapScaledFilter returns the software tone-map graph scaled to
// opts.TargetResolution when set, pre-scaling non-Dolby-Vision sources before
// tone mapping, fusing scaling inside silo_tonemap for all source kinds
// including Dolby Vision, and scaling legacy Dolby Vision after RPU reshaping.
func softwareToneMapScaledFilter(opts TranscodeOpts, filterName string) string {
	if height, ok := scaleTargetHeight(opts.TargetResolution); ok &&
		(opts.ToneMapSourceKind != tonemap.SourceDolbyVision || filterName == tonemap.SoftwareFilterSilo) {
		return tonemap.SoftwareFilterScaled(opts.toneMapGraphKind(), filterName, height)
	}
	filter := tonemap.SoftwareFilter(opts.toneMapGraphKind(), filterName)
	if scale := resolutionToScale(opts.TargetResolution); scale != "" {
		filter += "," + scale
	}
	return filter
}

// toneMapScaleFilter builds the subtitle-free graph for the frozen software or
// hardware executor, including output scaling and HDR metadata removal.
func toneMapScaleFilter(opts TranscodeOpts) string {
	switch opts.ToneMapMode {
	case tonemap.ModeSoftware:
		return softwareToneMapScaledFilter(opts, opts.ToneMapFilter)
	case tonemap.ModeHardware:
		switch opts.HWAccel {
		case transcodeHWQSV:
			height, _ := scaleTargetHeight(opts.TargetResolution)
			return softwareToneMapUploadFilter(opts) + tonemap.IntelFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), height) + "," + tonemap.QSVInteropFilter() + "," + tonemap.HDRMetadataRemovalFilter()
		case transcodeHWVAAPI:
			if vaapiOpenCLToneMap(opts) {
				height, _ := scaleTargetHeight(opts.TargetResolution)
				return softwareToneMapUploadFilter(opts) + tonemap.IntelFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), height) + "," + tonemap.HDRMetadataRemovalFilter()
			}
			if vaapiVulkanToneMap(opts) {
				filter := tonemap.VulkanPlaybackFilter(opts.toneMapGraphKind(), opts.vulkanSize(), opts.vulkanQueue)
				return softwareToneMapUploadFilter(opts) + filter + "," + tonemap.HDRMetadataRemovalFilter()
			}
			return softwareToneMapUploadFilter(opts) + tonemap.VAAPIFilter(opts.ToneMapSourceKind) + "," + vaapiScaleFilter(opts.TargetResolution) + "," + tonemap.HDRMetadataRemovalFilter()
		case transcodeHWNVENC:
			if tonemap.IsSDRSource(opts.ToneMapSourceKind) && !tonemap.CUDASupportsSDR(opts.ToneMapFilter) {
				return nvencSDRFallbackDownload(opts) + "," + softwareToneMapScaledFilter(opts, "") + ",format=nv12,hwupload"
			}
			height, scaled := scaleTargetHeight(opts.TargetResolution)
			stage := tonemap.SourceParameters(opts.ToneMapSourceKind) + "," + tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
			if !scaled && opts.ToneMapFilter != tonemap.HardwareFilterSiloCUDA {
				stage += "," + nvencScaleFilter("")
			}
			return stage + "," + tonemap.HDRMetadataRemovalFilter()
		case transcodeHWVideoToolbox:
			if tonemap.VideoToolboxOutputsHardwareNV12(opts.ToneMapFilter) {
				return videoToolboxToneMapHardwareFilter(opts) + "," + tonemap.HDRMetadataRemovalFilter()
			}
			return videoToolboxToneMapCPUFilter(opts) + "," + tonemap.HDRMetadataRemovalFilter()
		}
	}
	return ""
}

// intelTextSubtitleFilter builds the Intel GPU tone-map and scale prefix ahead
// of hwdownload for CPU text subtitle rendering. Non-Dolby-Vision sources and
// silo_tonemap_opencl (which fuses scaling after RPU reshaping internally) use
// tonemap.IntelFilter directly; legacy tonemap_opencl keeps SourceDolbyVision
// at source resolution through RPU reshaping and scales on OpenCL before
// returning to VAAPI.
func intelTextSubtitleFilter(filter string, kind tonemap.SourceKind, targetResolution string) string {
	height, scaled := scaleTargetHeight(targetResolution)
	if scaled && kind == tonemap.SourceDolbyVision && filter != tonemap.HardwareFilterSiloOpenCL {
		return tonemap.IntelOpenCLToneMapFilter(filter, kind, 0) +
			fmt.Sprintf(",scale_opencl=w=-2:h=%d,", height) +
			tonemap.IntelOpenCLReturnFilter()
	}
	return tonemap.IntelFilter(filter, kind, height)
}

// toneMappedTextSubtitleFilter renders text subtitles after tone mapping,
// compositing directly on CUDA/Metal surfaces when Silo FFmpeg's GPU subtitle
// filters are verified, or scaling on the GPU before downloading to CPU memory
// for libass so PCIe transfers run at target resolution.
func toneMappedTextSubtitleFilter(opts TranscodeOpts) string {
	subFilter := textSubtitleFilter(opts)
	if opts.ToneMapMode == tonemap.ModeSoftware {
		return softwareToneMapScaledFilter(opts, opts.ToneMapFilter) + "," + subFilter
	}
	switch opts.HWAccel {
	case transcodeHWQSV:
		if qsvGPUTextSubtitleActive(opts) {
			height, _ := scaleTargetHeight(opts.TargetResolution)
			return qsvOpenCLSubtitleGraph(opts.toneMapGraphKind(), height, namedTextSubtitleFilter(siloSubtitlesOpenCLFilterName, opts))
		}
		return softwareToneMapUploadFilter(opts) + intelTextSubtitleFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), opts.TargetResolution) + ",hwdownload,format=nv12," + subFilter + ",format=nv12,hwupload,hwmap=derive_device=qsv:mode=read+write,format=qsv," + tonemap.HDRMetadataRemovalFilter()
	case transcodeHWVAAPI:
		if vaapiVulkanToneMap(opts) {
			return softwareToneMapUploadFilter(opts) + tonemap.VulkanDownloadFilter(opts.toneMapGraphKind(), opts.vulkanSize()) + "," + subFilter + ",format=nv12," + tonemap.VAAPIDerivedUploadFilter + "," + tonemap.HDRMetadataRemovalFilter()
		}
		var filter string
		if vaapiOpenCLToneMap(opts) {
			filter = intelTextSubtitleFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), opts.TargetResolution)
		} else {
			filter = joinFilters(tonemap.VAAPIFilter(opts.ToneMapSourceKind), vaapiTargetScaleFilter(opts.TargetResolution))
		}
		return softwareToneMapUploadFilter(opts) + filter + ",hwdownload,format=nv12," + subFilter + ",format=nv12,hwupload," + tonemap.HDRMetadataRemovalFilter()
	case transcodeHWNVENC:
		if tonemap.IsSDRSource(opts.ToneMapSourceKind) && !tonemap.CUDASupportsSDR(opts.ToneMapFilter) {
			return nvencSDRFallbackDownload(opts) + "," + softwareToneMapScaledFilter(opts, "") + "," + subFilter + ",format=nv12,hwupload"
		}
		height, _ := scaleTargetHeight(opts.TargetResolution)
		gpuFilter := tonemap.SourceParameters(opts.ToneMapSourceKind) + "," + tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
		if nvencGPUTextSubtitleActive(opts) {
			return gpuFilter + "," + namedTextSubtitleFilter(siloSubtitlesCUDAFilterName, opts) + "," + tonemap.HDRMetadataRemovalFilter()
		}
		return gpuFilter + ",hwdownload,format=nv12," + subFilter + ",format=nv12,hwupload," + tonemap.HDRMetadataRemovalFilter()
	case transcodeHWVideoToolbox:
		if vtGPUTextSubtitleActive(opts) {
			return videoToolboxToneMapHardwareFilter(opts) + "," + namedTextSubtitleFilter(siloSubtitlesVTFilterName, opts) + "," + tonemap.HDRMetadataRemovalFilter()
		}
		return videoToolboxToneMapCPUFilter(opts) + "," + subFilter + "," + tonemap.HDRMetadataRemovalFilter()
	default:
		return ""
	}
}

// appendToneMappedBitmapSubtitleArgs builds a complex graph that converts the
// video before overlaying a bitmap subtitle and then restores encoder surfaces.
func appendToneMappedBitmapSubtitleArgs(args []string, opts TranscodeOpts) []string {
	subInput := fmt.Sprintf("[0:s:%d]", opts.SubtitleTrackIndex)
	var graph string
	before, after := bitmapSubtitleScale(opts)
	scaleBeforeOverlay := before != ""
	if opts.ToneMapMode == tonemap.ModeSoftware {
		var mainFilters string
		if scaleBeforeOverlay {
			mainFilters = softwareToneMapScaledFilter(opts, opts.ToneMapFilter)
		} else {
			mainFilters = tonemap.SoftwareFilter(opts.toneMapGraphKind(), opts.ToneMapFilter)
		}
		graph = bitmapSubtitleGraph(opts, subInput, mainFilters, after)
		return append(args, "-filter_complex", graph)
	}

	switch opts.HWAccel {
	case transcodeHWQSV:
		if tonemap.IsSDRSource(opts.ToneMapSourceKind) {
			fit := fitsBitmapSubtitle(opts)
			height := 0
			postScale := opts.TargetResolution
			if fit {
				height, _ = scaleTargetHeight(opts.TargetResolution)
				postScale = ""
			}
			mainPrefix := softwareToneMapUploadFilter(opts) + tonemap.IntelFilter(opts.ToneMapFilter, opts.ToneMapSourceKind, height)
			postTail := qsvToneMapScaleFilter(postScale) + "," + tonemap.HDRMetadataRemovalFilter()
			graph = gpuBitmapSubtitleGraph(mainPrefix, subInput, vaapiBitmapSubtitleUploadFilter, overlayVAAPIFilter, postTail, fit)
		} else {
			graph = openCLBitmapSubtitleGraph(opts, subInput)
		}
	case transcodeHWVAAPI:
		if vaapiOpenCLToneMap(opts) {
			graph = openCLBitmapSubtitleGraph(opts, subInput)
		} else if vaapiVulkanToneMap(opts) {
			// AMD's VAAPI driver doesn't support overlay_vaapi, so the subtitle is
			// composited on the CPU, as on NVENC without overlay_cuda.
			height := 0
			if scaleBeforeOverlay {
				height, _ = scaleTargetHeight(opts.TargetResolution)
			}
			mainFilters := softwareToneMapUploadFilter(opts) + tonemap.VulkanDownloadFilter(opts.toneMapGraphKind(), opts.vulkanSizeAt(height))
			graph = bitmapSubtitleGraph(opts, subInput, mainFilters,
				joinFilters(after, "format=nv12,"+tonemap.VAAPIDerivedUploadFilter, tonemap.HDRMetadataRemovalFilter()))
		} else {
			fit := fitsBitmapSubtitle(opts)
			mainPrefix := softwareToneMapUploadFilter(opts) + tonemap.VAAPIFilter(opts.ToneMapSourceKind)
			postTail := vaapiScaleFilter(opts.TargetResolution) + "," + tonemap.HDRMetadataRemovalFilter()
			if fit {
				mainPrefix = joinFilters(mainPrefix, vaapiTargetScaleFilter(opts.TargetResolution))
				postTail = vaapiNV12Filter + "," + tonemap.HDRMetadataRemovalFilter()
			}
			graph = gpuBitmapSubtitleGraph(mainPrefix, subInput, vaapiBitmapSubtitleUploadFilter, overlayVAAPIFilter, postTail, fit)
		}
	case transcodeHWNVENC:
		cudaHandlesSource := tonemap.CUDASupportsSDR(opts.ToneMapFilter) || !tonemap.IsSDRSource(opts.ToneMapSourceKind)
		if cudaHandlesSource && nvencGPUOverlayActive(opts) {
			graph = cudaToneMappedBitmapSubtitleGraph(opts, subInput)
			break
		}
		mainFilters := nvencToneMappedCPUBitmapMainFilters(opts, cudaHandlesSource, scaleBeforeOverlay)
		graph = bitmapSubtitleGraph(opts, subInput, mainFilters,
			joinFilters(after, "format=nv12,hwupload", tonemap.HDRMetadataRemovalFilter()))
	case transcodeHWVideoToolbox:
		// The VideoToolbox filter already scales to the target.
		graph = bitmapSubtitleGraph(opts, subInput, videoToolboxToneMapCPUFilter(opts), tonemap.HDRMetadataRemovalFilter())
	}
	if graph == "" {
		return args
	}
	return append(args, "-filter_complex", graph)
}

func nvencToneMappedCPUBitmapMainFilters(opts TranscodeOpts, cudaHandlesSource, scaleBeforeOverlay bool) string {
	if !cudaHandlesSource {
		if scaleBeforeOverlay {
			return nvencSDRFallbackDownload(opts) + "," + softwareToneMapScaledFilter(opts, "")
		}
		return nvencSDRFallbackDownload(opts) + "," + tonemap.SoftwareFilter(opts.ToneMapSourceKind, "")
	}
	height := 0
	if scaleBeforeOverlay {
		height, _ = scaleTargetHeight(opts.TargetResolution)
	}
	return tonemap.SourceParameters(opts.ToneMapSourceKind) + "," + tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), height) + ",hwdownload,format=nv12"
}

// cudaToneMappedBitmapSubtitleGraph tone-maps HDR frames on CUDA, composites
// the bitmap subtitle directly on CUDA via overlay_cuda, and returns an NV12
// CUDA surface with HDR metadata stripped. Fitted PGS tracks scale to the
// target resolution before the overlay so the canvas is fitted at output size;
// other bitmap codecs overlay at source resolution and scale after.
func cudaToneMappedBitmapSubtitleGraph(opts TranscodeOpts, subInput string) string {
	fit := fitsBitmapSubtitle(opts)
	var mainPrefix, postTail string
	if fit {
		if opts.ToneMapFilter == tonemap.HardwareFilterSiloCUDA {
			height, _ := scaleTargetHeight(opts.TargetResolution)
			mainPrefix = tonemap.SourceParameters(opts.ToneMapSourceKind) + "," + tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
		} else {
			mainPrefix = joinFilters(tonemap.SourceParameters(opts.ToneMapSourceKind), tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), 0), nvencFittedMainFilter(opts.TargetResolution))
		}
		postTail = nvencScaleFilter("") + "," + tonemap.HDRMetadataRemovalFilter()
	} else {
		mainPrefix = tonemap.SourceParameters(opts.ToneMapSourceKind) + "," + tonemap.CUDAFilterWith(opts.ToneMapFilter, opts.toneMapGraphKind(), 0) + "," + nvencOverlayFormatFilter
		postTail = nvencScaleFilter(opts.TargetResolution) + "," + tonemap.HDRMetadataRemovalFilter()
	}
	return gpuBitmapSubtitleGraph(mainPrefix, subInput, cudaBitmapSubtitleUploadFilter, overlayCUDAFilter, postTail, fit)
}

// openCLBitmapSubtitleGraph composites a bitmap subtitle onto an HDR frame
// while it is still on the OpenCL device after tone mapping, then returns it
// to VAAPI/QSV. overlay_vaapi reading the tone-mapped surface corrupts frames
// the same way a scale_vaapi does (see tonemap.IntelFilter). Fitted PGS tracks
// scale before tone mapping (matching tonemap.IntelFilter) so the subtitle
// canvas is fitted at the output resolution; other bitmap codecs overlay at
// source resolution and scale on OpenCL afterward. Subtitle RGB frames are
// converted with the BT.709 matrix and limited range of the tone-mapped frame.
//
// scale_opencl, overlay_opencl's eof_action and YUVA overlays, and a shared
// OpenCL device for both hwupload and hwmap come from Jellyfin/Silo FFmpeg,
// which the OpenCL tone-map path already requires. The probe's listing gate
// checks that both filters exist.
func openCLBitmapSubtitleGraph(opts TranscodeOpts, subInput string) string {
	fit := fitsBitmapSubtitle(opts)
	tail := tonemap.IntelOpenCLReturnFilter()
	if opts.HWAccel == transcodeHWQSV {
		tail += "," + tonemap.QSVInteropFilter()
	}
	var mainPrefix, postTail string
	if fit {
		height, _ := scaleTargetHeight(opts.TargetResolution)
		mainPrefix = softwareToneMapUploadFilter(opts) + tonemap.IntelOpenCLToneMapFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
		postTail = tail + "," + tonemap.HDRMetadataRemovalFilter()
	} else {
		scale := ""
		if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
			scale = fmt.Sprintf("scale_opencl=w=-2:h=%d", height)
		}
		mainPrefix = softwareToneMapUploadFilter(opts) + tonemap.IntelOpenCLToneMapFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), 0)
		postTail = joinFilters(scale, tail, tonemap.HDRMetadataRemovalFilter())
	}
	return gpuBitmapSubtitleGraph(mainPrefix, subInput, openCLBitmapSubtitleUploadFilter, overlayOpenCLFilter, postTail, fit)
}

// vaapiOpenCLToneMap reports whether a VAAPI recipe tone maps on OpenCL, as
// the probe selects on Intel GPUs.
func vaapiOpenCLToneMap(opts TranscodeOpts) bool {
	return opts.HWAccel == transcodeHWVAAPI && tonemap.OpenCLToneMaps(opts.ToneMapFilter, opts.ToneMapSourceKind)
}

// vaapiDecodesProfile81 reports whether a Vulkan graph that applies a Profile 8.1
// RPU gets its frames from the VAAPI decoder. VAAPI leaves a top crop on the
// surface and counts the hidden rows in its size, so the graph has to name the
// visible size. CPU decoding already applied the crop.
func (opts TranscodeOpts) vaapiDecodesProfile81() bool {
	return !opts.SoftwareVideoDecode && opts.toneMapGraphKind() == tonemap.SourcePQWithRPU &&
		opts.SourceVideoWidth > 0 && opts.SourceVideoHeight > 0
}

// vulkanSizeAt sizes a Vulkan graph that renders at height, or at the source
// size when height is 0. Writing the visible size makes scale_vaapi drop the
// hidden rows, which libplacebo would show. An uncropped frame already at that
// size passes through. Don't add a setdar: scale_vaapi leaves the frame's own
// pixel shape alone, and that is what the encoder and a PGS overlay read.
func (opts TranscodeOpts) vulkanSizeAt(height int) tonemap.VulkanSize {
	size := tonemap.VulkanSize{Height: height}
	if opts.vaapiDecodesProfile81() {
		size.VAAPIHeight = cmp.Or(height, opts.SourceVideoHeight)
		size.VAAPIWidth = scaledEvenWidth(opts.SourceVideoWidth, opts.SourceVideoHeight, size.VAAPIHeight)
	}
	return size
}

// VAAPI leaves a top crop on the decoded surface. Derive the scaled
// width from the visible frame instead of including those hidden rows.
func (opts TranscodeOpts) vulkanSize() tonemap.VulkanSize {
	height, _ := scaleTargetHeight(opts.TargetResolution)
	size := opts.vulkanSizeAt(height)
	if size.VAAPIHeight > 0 || opts.SoftwareVideoDecode || opts.softwareEncode || opts.preparedFileEncode || opts.ToneMapPreflightRequired ||
		!opts.SourceVideoProgressive || !sourceIsHEVCMain10(opts) || !opts.vulkanQueueSource() ||
		opts.SourceVideoWidth != 3840 || opts.SourceVideoHeight < 1440 || opts.SourceVideoHeight >= 2160 || opts.SourceVideoHeight%2 != 0 ||
		height == 0 || height > opts.SourceVideoHeight {
		return size
	}
	size.VAAPIHeight = height
	if opts.ToneMapSourceKind == tonemap.SourceDolbyVision {
		// Apply the crop only. libplacebo resizes after RPU processing.
		size.VAAPIHeight = opts.SourceVideoHeight
	}
	size.VAAPIWidth = scaledEvenWidth(opts.SourceVideoWidth, opts.SourceVideoHeight, size.VAAPIHeight)
	return size
}

// vaapiVulkanToneMap reports whether a VAAPI recipe tone maps on Vulkan, as
// the probe selects on AMD GPUs.
func vaapiVulkanToneMap(opts TranscodeOpts) bool {
	return opts.HWAccel == transcodeHWVAAPI && tonemap.VulkanToneMaps(opts.ToneMapFilter, opts.ToneMapSourceKind)
}

// softwareToneMapUploadFilter moves CPU-decoded frames onto the configured
// Intel or VAAPI device before invoking the selected hardware tone-map graph.
func softwareToneMapUploadFilter(opts TranscodeOpts) string {
	if opts.SoftwareVideoDecode && opts.HWAccel == transcodeHWVAAPI {
		return tonemap.VAAPISoftwareUploadFilter(opts.ToneMapFilter, opts.ToneMapSourceKind)
	}
	if opts.SoftwareVideoDecode && opts.HWAccel == transcodeHWQSV {
		return tonemap.SoftwareUploadFilter(opts.ToneMapSourceKind)
	}
	return ""
}

// nvencSDRFallbackDownload preserves the decoded bit depth while bringing an
// SDR Dolby Vision base layer to the CPU for unsupported CUDA color conversion.
func nvencSDRFallbackDownload(opts TranscodeOpts) string {
	return "hwdownload,format=" + tonemap.NVENCSoftwareFallbackPixelFormat(opts.SourceVideoBitDepth)
}

// videoToolboxToneMapHardwareFilter converts HDR frames directly into an 8-bit
// NV12 VideoToolbox IOSurface via silo_tonemap_vt with fused scaling, avoiding
// any CPU download when feeding VideoToolbox hardware encoders or
// silo_subtitles_vt.
func videoToolboxToneMapHardwareFilter(opts TranscodeOpts) string {
	height, _ := scaleTargetHeight(opts.TargetResolution)
	if opts.SoftwareVideoDecode {
		return tonemap.VideoToolboxUploadFilter(opts.ToneMapSourceKind, opts.SourceVideoBitDepth) + "," +
			tonemap.VideoToolboxToneMapFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
	}
	return tonemap.SourceParameters(opts.ToneMapSourceKind) + "," +
		tonemap.VideoToolboxToneMapFilter(opts.ToneMapFilter, opts.toneMapGraphKind(), height)
}

// videoToolboxToneMapCPUFilter converts on an IOSurface, integrates scaling,
// then returns an 8-bit NV12 software frame for VideoToolbox H.264 encoding
// (scale_vt) or CPU subtitle composition. Software-decoded sources are
// uploaded with explicit source color attachments first.
func videoToolboxToneMapCPUFilter(opts TranscodeOpts) string {
	if tonemap.VideoToolboxOutputsHardwareNV12(opts.ToneMapFilter) {
		return videoToolboxToneMapHardwareFilter(opts) + ",hwdownload,format=nv12"
	}
	width, height := videoToolboxScaleDimensions(opts.TargetResolution)
	filter := ""
	if opts.SoftwareVideoDecode {
		filter = tonemap.VideoToolboxUploadFilter(opts.ToneMapSourceKind, opts.SourceVideoBitDepth) + ","
	}
	return filter + tonemap.VideoToolboxFilter(width, height) + "," + tonemap.VideoToolboxDownloadFilter(opts.SourceVideoBitDepth)
}

// videoToolboxUsesHardwareSurface reports whether VideoToolbox decode keeps
// frames as hardware videotoolbox_vld IOSurfaces instead of landing them in
// system memory.
func videoToolboxUsesHardwareSurface(opts TranscodeOpts) bool {
	if opts.ToneMapMode == tonemap.ModeHardware {
		return true
	}
	if opts.ToneMapMode != "" || opts.SoftwareVideoDecode || opts.softwareEncode {
		return false
	}
	if opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0 {
		return vtGPUTextSubtitleActive(opts)
	}
	// Without silo_scale_vt (stock FFmpeg / silo4 / silo5), stock scale_vt has
	// no format=nv12 option and cannot convert 10-bit or unprobed-depth
	// hardware surfaces to 8-bit NV12. Land frames in system memory so software
	// scaling and -pix_fmt yuv420p produce valid 8-bit output.
	if !sourceIsKnown8Bit(opts) && !siloScaleVTActive(opts) {
		return false
	}
	return opts.SourceVideoProgressive
}

func videoToolboxScaleDimensions(resolution string) (string, string) {
	if height, ok := scaleTargetHeight(resolution); ok {
		return "-2", strconv.Itoa(height)
	}
	return "iw", "ih"
}

// TranscodesAudio reports whether a transcode with the given target audio
// codec re-encodes the audio stream. Only an explicit "copy" passes audio
// through; an empty codec runs ffmpeg's AAC default (see appendAudioArgs), so
// every consumer of the session's audio decision — live stream state, recipe
// cards, and the compat mirror — must share this predicate or the activity
// bucket flips between remux and audio across restarts.
func TranscodesAudio(targetCodecAudio string) bool {
	return !strings.EqualFold(strings.TrimSpace(targetCodecAudio), "copy")
}

// IsAudioToAACStereoDownmixV3 reports whether the frozen audio facts select
// the versioned surround-to-stereo AAC recipe. A zero target channel count is
// the historical AAC default and therefore resolves to stereo; every other
// codec or output layout remains on its ordinary recipe.
func IsAudioToAACStereoDownmixV3(sourceChannels int, targetCodecAudio string, targetAudioChannels int) bool {
	codec := strings.TrimSpace(targetCodecAudio)
	return sourceChannels > 2 &&
		(codec == "" || strings.EqualFold(codec, "aac")) &&
		(targetAudioChannels == 0 || targetAudioChannels == 2)
}

const (
	aacTimestampNormalizeFilterV3 = "aresample=async=1"
	stereoDownmixBoostFilterV3    = "aresample=out_chlayout=stereo:async=1,alimiter=level_in=2:limit=0.794328235:attack=5:release=50:level=false:latency=true"
)

// appendStereoDownmixBoostArgs applies the playback downmix policy only after
// the source is explicitly rematrixed to stereo. The order matters: limiting
// the source channels before FFmpeg sums them would still allow the final
// stereo signal to clip. The limiter's input gain is +6.0206 dB; its -2 dBFS
// sample ceiling leaves headroom for lossy-codec and inter-sample overshoot.
// async=1 enables FFmpeg's timestamp-matching fill/trim behavior while
// retaining the source clock and first packet timestamp. On the affected
// inputs, the resulting fixed-duration AAC packets no longer carry the small
// PTS gaps that Firefox renders as audible zero-fill crackle.
func appendStereoDownmixBoostArgs(args []string, sourceChannels, outputChannels int) []string {
	if sourceChannels <= 2 || outputChannels != 2 {
		return args
	}
	return append(args, "-af", stereoDownmixBoostFilterV3)
}

// appendAACEncodeFilterArgs gives every AAC encode a continuous sample clock.
// Matroska commonly represents fixed 1024-sample AAC frames on a millisecond
// timebase, so their packet PTS alternate between rounded 21 ms and 22 ms
// steps. Carrying those timestamps into fragmented MP4 leaves sub-frame gaps
// that Firefox renders as audible crackle. The resampler corrects only the
// timestamp jitter; surround-to-stereo conversions retain the existing
// rematrix and limiter policy.
func appendAACEncodeFilterArgs(args []string, sourceChannels int, targetCodec string, targetChannels, outputChannels int) []string {
	if IsAudioToAACStereoDownmixV3(sourceChannels, targetCodec, targetChannels) && outputChannels == 2 {
		return appendStereoDownmixBoostArgs(args, sourceChannels, outputChannels)
	}
	return append(args, "-af", aacTimestampNormalizeFilterV3)
}

// appendAudioArgs adds audio codec arguments. Supports "copy" for passthrough,
// plus opus / aac / eac3 / ac3 as re-encode targets. EAC3 and AC3 are useful
// when we must transcode video but want to preserve surround channels for an
// HDMI receiver. HLS carries both in fMP4 and in MPEG-TS segments; the
// surround bitstream conversion (audio_to_eac3 / audio_to_ac3) packages them
// as the client's other copy remuxes are packaged.
func appendAudioArgs(args []string, opts TranscodeOpts) []string {
	// Case-insensitive so the switch agrees with TranscodesAudio for any
	// client-supplied spelling.
	codec := strings.ToLower(strings.TrimSpace(opts.TargetCodecAudio))
	if codec == "" {
		codec = "aac"
	}

	switch codec {
	case "copy":
		args = append(args, "-c:a", "copy")
	case "opus":
		args = append(args, "-c:a", "libopus", "-b:a", "192k", "-ac", "2")
	case audioCodecEAC3, audioCodecAC3:
		if opts.TargetAudioChannels == surroundBitstreamChannelsV3 {
			// The frozen audio_to_eac3 / audio_to_ac3 recipe the v3 planner
			// promises: 48 kHz 5.1 at 640 kbps.
			args = append(args, surroundBitstreamAudioArgsV3(codec)...)
		} else if codec == audioCodecEAC3 {
			// Typical Dolby Digital Plus 5.1 bitrate; let the source dictate channel
			// count so we preserve surround when possible.
			args = append(args, "-c:a", "eac3", "-b:a", "384k")
		} else {
			// Legacy Dolby Digital; universal AVR support.
			args = append(args, "-c:a", "ac3", "-b:a", "448k")
		}
	default:
		channels, bitrateKbps := ResolveAACOutputV3(opts.TargetAudioChannels, opts.TargetAudioBitrateKbps)
		args = append(args, "-c:a", "aac", "-b:a", strconv.Itoa(bitrateKbps)+"k", "-ac", strconv.Itoa(channels), "-aac_coder", "fast")
		args = appendAACEncodeFilterArgs(args, opts.SourceAudioChannels, opts.TargetCodecAudio, opts.TargetAudioChannels, channels)
	}

	return args
}

// ResolveAACOutputV3 returns the encoded channel count and bitrate in kbps,
// applying the encoder defaults when no bitrate is specified. Negotiation and
// FFmpeg argument construction must use the same output facts.
func ResolveAACOutputV3(targetChannels, targetBitrateKbps int) (int, int) {
	channels := 2
	if targetChannels == 1 {
		channels = 1
	} else if targetChannels >= 6 {
		channels = 6
	}
	if targetBitrateKbps > 0 {
		return channels, targetBitrateKbps
	}
	switch channels {
	case 1:
		return channels, 128
	case 6:
		return channels, 384
	default:
		return channels, 192
	}
}

// hwSurfaceToCPUFilter brings hardware-decoded frames to the CPU for software
// subtitle rendering. It is two conversions, not one: hwdownload can only write
// the surface's own software format (nv12 at 8-bit, p010le at 10-bit), so the
// yuv420p that overlay and libass need has to come from a separate format=
// after the download. Asking hwdownload for yuv420p directly fails the graph
// with "Invalid output format yuv420p for hwframe download" before the encoder
// ever opens.
func hwSurfaceToCPUFilter(opts TranscodeOpts) string {
	return "hwdownload,format=" + tonemap.SurfaceDownloadPixelFormat(opts.SourceVideoBitDepth) + ",format=yuv420p"
}

var (
	scaleReferenceMu    sync.Mutex
	scaleReferenceCache map[string]bool
	// scaleReferenceRetry holds when a probe that gave no answer may run again.
	scaleReferenceRetry map[string]time.Time

	// scaleReferenceSupported is the probe bitmap burn-in consults; tests
	// replace it because they build arguments for fake FFmpeg paths.
	scaleReferenceSupported = supportsScaleReference
	// overlayCUDASupported is the probe NVENC bitmap burn-in consults before
	// selecting the GPU overlay_cuda graph; tests replace it for fake paths.
	overlayCUDASupported = supportsOverlayCUDA
	// siloSubtitlesCUDASupported and siloSubtitlesVTSupported are the probes
	// text subtitle burn-in consults before compositing directly on CUDA or
	// VideoToolbox GPU surfaces; tests replace them for fake paths.
	siloSubtitlesCUDASupported = supportsSiloSubtitlesCUDA
	siloSubtitlesVTSupported   = supportsSiloSubtitlesVT
)

// scaleReferenceRetryAfter is how long a probe that gave no answer waits
// before it runs again, so a struggling host doesn't pay its timeout on every
// PGS transcode.
const scaleReferenceRetryAfter = time.Minute

// supportsScaleReference reports whether the given FFmpeg binary's scale
// filter takes a second, reference input whose size the rw and rh expressions
// read (FFmpeg 7.1+). Older builds fail to parse the whole graph. Probed by
// running a tiny lavfi graph. A definite answer is cached per binary path:
// FFmpeg running the graph, or rejecting the expression as one it can't parse.
// Anything else (a timeout, a binary that won't start, another error) answers
// no for now and probes again after scaleReferenceRetryAfter.
func supportsScaleReference(bin string) bool {
	scaleReferenceMu.Lock()
	defer scaleReferenceMu.Unlock()
	if available, ok := scaleReferenceCache[bin]; ok {
		return available
	}
	if retry, ok := scaleReferenceRetry[bin]; ok && time.Now().Before(retry) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := procgroup.CommandContext(ctx, bin, "-hide_banner", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=s=16x16:d=0.04",
		"-f", "lavfi", "-i", "color=s=32x32:d=0.04",
		"-filter_complex", "[0:v][1:v]scale=w='min(rw,iw*rw/(ih*rdar))':h=rh",
		"-f", "null", "-")
	cmd.Stderr = &stderr
	err := cmd.Run()
	available := err == nil
	var exitErr *exec.ExitError
	rejected := !available && ctx.Err() == nil && errors.As(err, &exitErr) &&
		bytes.Contains(stderr.Bytes(), []byte("Cannot parse expression"))
	if !available && !rejected {
		slog.Warn("could not probe ffmpeg's scale filter; PGS burn-in keeps the plain overlay for now", "ffmpeg", bin, "error", err)
		if scaleReferenceRetry == nil {
			scaleReferenceRetry = make(map[string]time.Time)
		}
		scaleReferenceRetry[bin] = time.Now().Add(scaleReferenceRetryAfter)
		return false
	}
	if rejected {
		slog.Warn("ffmpeg's scale filter has no reference input; PGS burn-in keeps the plain overlay and needs FFmpeg 7.1+ to fit cropped and scaled frames", "ffmpeg", bin)
	}
	if scaleReferenceCache == nil {
		scaleReferenceCache = make(map[string]bool)
	}
	scaleReferenceCache[bin] = available
	delete(scaleReferenceRetry, bin)
	return available
}

const (
	vaapiBitmapSubtitleUploadFilter  = "format=bgra,hwupload"
	openCLBitmapSubtitleUploadFilter = "scale=out_color_matrix=bt709:out_range=tv,format=yuva420p,hwupload=derive_device=opencl"
	// The CUDA upload leaves the subtitle's matrix and range to FFmpeg: from
	// 7.1, filter links negotiate both, and overlay_cuda needs its two inputs
	// to agree. Decoded CUDA frames keep the source's tags (BT.601, untagged,
	// BT.709) and cannot be converted on the GPU link, so pinning the subtitle
	// to BT.709 fails graph setup for every source not tagged BT.709. Left
	// open, the CPU conversion before hwupload matches the video.
	cudaBitmapSubtitleUploadFilter = "format=yuva420p,hwupload"

	overlayVAAPIFilter  = "overlay_vaapi=eof_action=pass"
	overlayOpenCLFilter = "overlay_opencl=eof_action=pass"
	overlayCUDAFilter   = "overlay_cuda=eof_action=pass"
)

const (
	nvencOverlayCUDAUnset    uint8 = 0
	nvencOverlayCUDADisabled uint8 = 1
	nvencOverlayCUDAEnabled  uint8 = 2
)

// resolveNVENCOverlayCUDAContext decides once per start, with the request's
// context, whether NVENC bitmap burn-in composites with overlay_cuda. A start
// whose ctx ends stops waiting on the probe and returns ctx.Err(). The decision
// stays on the session's options, so a restart after a seek keeps the same
// compositor, and the command builders reuse it rather than probing again.
func resolveNVENCOverlayCUDAContext(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	opts.nvencOverlayCUDAState = nvencOverlayCUDADisabled
	if !nvencGPUOverlayEligible(opts) {
		return opts, nil
	}
	supported := overlayCUDASupported(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
	if err := ctx.Err(); err != nil {
		return opts, err
	}
	if supported {
		opts.nvencOverlayCUDAState = nvencOverlayCUDAEnabled
	}
	return opts, nil
}

// resolveNVENCOverlayCUDA snapshots overlay_cuda availability once per command
// build so appendHWAccelArgs and appendVideoFilterArgs never disagree across a
// cache TTL boundary. A decision resolveNVENCOverlayCUDAContext recorded is
// kept.
func resolveNVENCOverlayCUDA(opts TranscodeOpts) TranscodeOpts {
	if nvencGPUOverlayActive(opts) {
		opts.nvencOverlayCUDAState = nvencOverlayCUDAEnabled
	} else {
		opts.nvencOverlayCUDAState = nvencOverlayCUDADisabled
	}
	return keepNVENCOverlayDeinterlaced(opts)
}

// nvencGPUOverlayActive reports whether an NVENC bitmap burn-in transcode
// composites directly on CUDA via overlay_cuda rather than downloading frames
// to CPU. SoftwareVideoDecode keeps CPU composition because frames are already
// in system memory; SDR Dolby Vision base layers under tone mapping already
// download for CPU gamut conversion.
func nvencGPUOverlayActive(opts TranscodeOpts) bool {
	if opts.gpuCompositeFailed {
		return false
	}
	switch opts.nvencOverlayCUDAState {
	case nvencOverlayCUDAEnabled:
		return true
	case nvencOverlayCUDADisabled:
		return false
	}
	return nvencGPUOverlayEligible(opts) &&
		overlayCUDASupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
}

// nvencGPUOverlayEligible reports whether an NVENC transcode's options allow
// the overlay_cuda composite, before asking whether FFmpeg supports it.
func nvencGPUOverlayEligible(opts TranscodeOpts) bool {
	if opts.HWAccel != transcodeHWNVENC || opts.SoftwareVideoDecode || opts.gpuCompositeFailed || !bitmapBurnInActive(opts) {
		return false
	}
	return opts.ToneMapMode == "" || (opts.ToneMapMode == tonemap.ModeHardware && (tonemap.CUDASupportsSDR(opts.ToneMapFilter) || !tonemap.IsSDRSource(opts.ToneMapSourceKind)))
}

const (
	gpuTextSubtitleUnset    uint8 = 0
	gpuTextSubtitleDisabled uint8 = 1
	gpuTextSubtitleEnabled  uint8 = 2
)

// resolveGPUTextSubtitleContext decides once per start whether text subtitle
// burn-in runs on CUDA, OpenCL or VideoToolbox surfaces.
func resolveGPUTextSubtitleContext(ctx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
	opts.gpuTextSubtitleState = gpuTextSubtitleDisabled
	switch {
	case qsvGPUTextSubtitleEligible(opts):
		// On shorter frames the extra probe delays startup on integrated GPUs.
		if (opts.SourceVideoHeight == 2160 || isArcA310(opts.HWDevice)) && supportsSiloSubtitlesOpenCL(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice) {
			opts.gpuTextSubtitleState = gpuTextSubtitleEnabled
		}
		return opts, ctx.Err()
	case nvencGPUTextSubtitleEligible(opts):
		supported := siloSubtitlesCUDASupported(ctx, ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
		if err := ctx.Err(); err != nil {
			return opts, err
		}
		if supported {
			opts.gpuTextSubtitleState = gpuTextSubtitleEnabled
		}
	case vtGPUTextSubtitleEligible(opts):
		supported := siloSubtitlesVTSupported(ctx, ResolveFFmpegPath(opts.FFmpegPath))
		if err := ctx.Err(); err != nil {
			return opts, err
		}
		if supported {
			opts.gpuTextSubtitleState = gpuTextSubtitleEnabled
		}
	}
	return opts, nil
}

// resolveGPUTextSubtitle snapshots GPU text subtitle availability once per
// command build so appendHWAccelArgs, appendVideoArgs, and
// appendVideoFilterArgs always agree.
func resolveGPUTextSubtitle(opts TranscodeOpts) TranscodeOpts {
	if gpuTextSubtitleActive(opts) {
		opts.gpuTextSubtitleState = gpuTextSubtitleEnabled
	} else {
		opts.gpuTextSubtitleState = gpuTextSubtitleDisabled
	}
	return keepNVENCOverlayDeinterlaced(opts)
}

func gpuTextSubtitleActive(opts TranscodeOpts) bool {
	return nvencGPUTextSubtitleActive(opts) || vtGPUTextSubtitleActive(opts) || qsvGPUTextSubtitleActive(opts)
}

func qsvGPUTextSubtitleEligible(opts TranscodeOpts) bool {
	// A late cue can fail after the first manifest. A worker without the
	// local exit monitor could then wait forever for an unlisted segment.
	return !opts.Reconstructed && opts.ExecutionMode != "transcode_node" &&
		qsvFullSizeHDR(opts) && !opts.gpuCompositeFailed && textSubtitleBurnInActive(opts) &&
		(IsASS(opts.SubtitleCodec) || IsSubRip(opts.SubtitleCodec))
}

func qsvGPUTextSubtitleActive(opts TranscodeOpts) bool {
	return opts.gpuTextSubtitleState == gpuTextSubtitleEnabled && qsvGPUTextSubtitleEligible(opts)
}

func qsvOpenCLSubtitleGraph(kind tonemap.SourceKind, height int, subtitles string) string {
	return joinFilters(tonemap.IntelOpenCLToneMapFilter(tonemap.HardwareFilterSiloOpenCL, kind, height),
		subtitles, tonemap.IntelOpenCLSubtitleReturnFilter(), tonemap.QSVInteropFilter(), tonemap.HDRMetadataRemovalFilter())
}

func nvencGPUTextSubtitleActive(opts TranscodeOpts) bool {
	if opts.gpuCompositeFailed || opts.HWAccel != transcodeHWNVENC {
		return false
	}
	switch opts.gpuTextSubtitleState {
	case gpuTextSubtitleEnabled:
		return true
	case gpuTextSubtitleDisabled:
		return false
	}
	return nvencGPUTextSubtitleEligible(opts) &&
		siloSubtitlesCUDASupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath), opts.HWDevice)
}

func vtGPUTextSubtitleActive(opts TranscodeOpts) bool {
	if opts.gpuCompositeFailed || opts.HWAccel != transcodeHWVideoToolbox {
		return false
	}
	switch opts.gpuTextSubtitleState {
	case gpuTextSubtitleEnabled:
		return true
	case gpuTextSubtitleDisabled:
		return false
	}
	return vtGPUTextSubtitleEligible(opts) &&
		siloSubtitlesVTSupported(context.Background(), ResolveFFmpegPath(opts.FFmpegPath))
}

func textSubtitleBurnInActive(opts TranscodeOpts) bool {
	return opts.SubtitleBurnIn && opts.SubtitleTrackIndex >= 0 && !bitmapBurnInActive(opts)
}

func nvencGPUTextSubtitleEligible(opts TranscodeOpts) bool {
	if opts.HWAccel != transcodeHWNVENC || opts.SoftwareVideoDecode || opts.gpuCompositeFailed || !textSubtitleBurnInActive(opts) {
		return false
	}
	return opts.ToneMapMode == "" || (opts.ToneMapMode == tonemap.ModeHardware && (tonemap.CUDASupportsSDR(opts.ToneMapFilter) || !tonemap.IsSDRSource(opts.ToneMapSourceKind)))
}

func vtGPUTextSubtitleEligible(opts TranscodeOpts) bool {
	if opts.HWAccel != transcodeHWVideoToolbox || opts.gpuCompositeFailed || !textSubtitleBurnInActive(opts) {
		return false
	}
	if opts.ToneMapMode == tonemap.ModeHardware {
		return tonemap.VideoToolboxOutputsHardwareNV12(opts.ToneMapFilter)
	}
	return opts.ToneMapMode == "" && !opts.SoftwareVideoDecode && !opts.softwareEncode &&
		opts.SourceVideoProgressive && opts.SourceVideoBitDepth > 0 && opts.SourceVideoBitDepth <= 8
}

// gpuBitmapSubtitleGraph builds the GPU bitmap subtitle burn-in filter graph
// shared by overlay_vaapi, overlay_opencl, and overlay_cuda.
//
// When fit is set (PGS, see fitsBitmapSubtitle), the main hardware video is zero-copy split to
// supply live frame dimensions to CPU subtitle scaling without downloading
// video pixels. Each PGS frame is fitted proportionally in display proportions
// and centered on an exact video-sized transparent RGBA canvas before hwupload.
// Padding to the frame's exact dimensions before upload avoids mid-stream
// hardware frame-size changes when late PGS cues switch sub2video from the
// video size to 1920x1080, keeps chroma offsets even-aligned on YUVA420P
// overlays, and works uniformly with overlay_opencl's integer-only x/y and
// overlay_vaapi's init-time coordinate evaluation.
//
// overlay_cuda draws on the main picture itself. If the fit still holds that
// picture, FFmpeg copies it first, and the copy gets the padded height of its
// GPU surface (1088 rows for 1080), so the frame comes out squeezed with a
// green strip below. Converting to yuv420p after the split gives overlay_cuda
// a picture nothing else holds. passthrough=0 makes scale_cuda write a new
// picture even if the video is yuv420p already.
func gpuBitmapSubtitleGraph(mainPrefix, subInput, subUpload, gpuOverlay, postTail string, fit bool) string {
	overlayTail := joinFilters(gpuOverlay, postTail)
	if !fit {
		if mainPrefix == "" {
			return subInput + subUpload + "[sub];[0:V:0][sub]" + overlayTail + "[vout]"
		}
		return "[0:V:0]" + mainPrefix + "[vmain];" + subInput + subUpload + "[sub];[vmain][sub]" + overlayTail + "[vout]"
	}
	mainSplit := "[0:V:0]split=3[bsmain][bsref1][bsref2];"
	if mainPrefix != "" {
		mainSplit = "[0:V:0]" + mainPrefix + ",split=3[bsmain][bsref1][bsref2];"
	}
	mainPad, ownPicture := "[bsmain]", ""
	if gpuOverlay == overlayCUDAFilter {
		mainPad = "[bsdraw]"
		ownPicture = "[bsmain]" + nvencOverlayFormatFilter + ":passthrough=0" + mainPad + ";"
	}
	return mainSplit +
		gpuFittedSubtitleSubgraph(subInput, subUpload) +
		ownPicture + mainPad + "[sub]" + overlayTail + "[vout]"
}

// gpuFittedSubtitleSubgraph builds the CPU PGS fit-and-pad subgraph feeding
// [sub] for gpuBitmapSubtitleGraph. No format or premultiply filter precedes
// the subtitle split/scale so FFmpeg never inserts an eval=init auto_scale
// that would squash late-arriving 1920x1080 PGS frames into a cropped canvas.
func gpuFittedSubtitleSubgraph(subInput, subUpload string) string {
	return subInput + "split[bfg][bbg];" +
		"[bbg]scale=w=1:h=1:flags=neighbor:eval=frame,format=rgba,lut=c0=0:c1=0:c2=0:c3=0[bpx];" +
		"[bpx][bsref1]scale=w=rw:h=rh:flags=neighbor:eval=frame,format=rgba[bcanvas];" +
		"[bfg][bsref2]scale=w='min(rw,iw*rw/(ih*rdar))':h='min(rh,ih*rdar*rh/iw)':eval=frame,format=rgba[bsub];" +
		"[bcanvas][bsub]overlay=x=(main_w-overlay_w)/2:y=(main_h-overlay_h)/2:format=rgb:eof_action=pass," + subUpload + "[sub];"
}

// fitsBitmapSubtitle reports whether the burn-in fits the subtitle canvas to
// the frame: only PGS, and only when the FFmpeg that runs the graph supports
// scale's reference input.
func fitsBitmapSubtitle(opts TranscodeOpts) bool {
	if opts.bitmapFitResolved {
		return opts.bitmapFit
	}
	return IsPGS(opts.SubtitleCodec) && scaleReferenceSupported(ResolveFFmpegPath(opts.FFmpegPath))
}

// resolveBitmapSubtitleFit records fitsBitmapSubtitle on a start's options, so
// the session's restarts keep the subtitle placement its first segments used.
func resolveBitmapSubtitleFit(opts TranscodeOpts) TranscodeOpts {
	opts.bitmapFitResolved = false
	opts.bitmapFit = bitmapBurnInActive(opts) && fitsBitmapSubtitle(opts)
	opts.bitmapFitResolved = true
	return opts
}

// bitmapSubtitleComposite overlays the decoded bitmap subtitle sub onto the CPU
// frames at the pad main. A PGS canvas keeps the disc's frame size, usually
// 1920x1080, while the frame can be smaller: an encode that cropped the black
// bars, or video already scaled to the target. So each subtitle frame is fitted
// inside the video frame, keeping its aspect ratio, and centered. The fit works
// in display proportions (rdar), so an anamorphic frame doesn't stretch the
// square-pixel canvas, and the subtitle is premultiplied before the scale so a
// downscaled edge doesn't darken. A canvas the size of the frame stays at 0,0.
// The fit sizes the subtitle from the video
// frame with scale's reference input, which needs FFmpeg 7.1 or later; with an
// older FFmpeg, PGS falls back to the plain overlay at 0,0, which other bitmap
// codecs always use. GPU composites (overlay_vaapi, overlay_opencl,
// overlay_cuda) fit PGS canvases via gpuBitmapSubtitleGraph.
func bitmapSubtitleComposite(opts TranscodeOpts, main, sub string) string {
	if !fitsBitmapSubtitle(opts) {
		return main + sub + "overlay=eof_action=pass"
	}
	return main + "split[bsmain][bsref];" +
		sub + "premultiply=inplace=1[bspre];" +
		"[bspre][bsref]scale=w='min(rw,iw*rw/(ih*rdar))':h='min(rh,ih*rdar*rh/iw)':eval=frame[bsub];" +
		"[bsmain][bsub]overlay=x=(main_w-overlay_w)/2:y=(main_h-overlay_h)/2:eof_action=pass:alpha=premultiplied"
}

// bitmapSubtitleScale returns the target scale filter to run before and after
// bitmapSubtitleComposite; at most one is non-empty. A fitted PGS track scales
// first, so its canvas is fitted at the encoder's input size. The plain overlay
// composites at the source size and scales after.
func bitmapSubtitleScale(opts TranscodeOpts) (before, after string) {
	scale := resolutionToScale(opts.TargetResolution)
	if scale == "" {
		return "", ""
	}
	if fitsBitmapSubtitle(opts) {
		return scale, ""
	}
	return "", scale
}

// joinFilters joins the non-empty filters of a chain with commas.
func joinFilters(filters ...string) string {
	var nonEmpty []string
	for _, f := range filters {
		if f != "" {
			nonEmpty = append(nonEmpty, f)
		}
	}
	return strings.Join(nonEmpty, ",")
}

// bitmapSubtitleGraph labels the main video [vmain] after filters, then
// composites the subtitle and runs tail, ending at [vout]. An empty main chain
// becomes null, so the composite always reads a labeled pad and a deinterlace
// prepended to [0:V:0] still feeds it.
func bitmapSubtitleGraph(opts TranscodeOpts, sub, filters, tail string) string {
	if filters == "" {
		filters = "null"
	}
	graph := "[0:V:0]" + filters + "[vmain];" + bitmapSubtitleComposite(opts, "[vmain]", sub)
	if tail != "" {
		graph += "," + tail
	}
	return graph + "[vout]"
}

// appendBitmapSubtitleBurnInArgs adds burn-in arguments for BITMAP subtitle
// codecs (PGS/VOBSUB/DVB). libass's subtitles= filter cannot render bitmap
// tracks, so the decoded subtitle stream is composited onto the video with an
// overlay in a -filter_complex graph (the "Plex route"). The graph's output
// pad [vout] replaces the raw video stream in stream mapping (see
// appendStreamSelectionArgs), so -vf must never be emitted alongside this.
//
// On both CPU and GPU paths a PGS track is scaled to the target first and its
// canvas fitted to the frame when FFmpeg supports it (see
// bitmapSubtitleComposite and gpuBitmapSubtitleGraph); other bitmap codecs
// overlay at the source resolution and scale after.
// eof_action=pass keeps the video flowing untouched once the subtitle stream
// ends instead of freezing the last overlay frame on screen.
//
// QSV/VAAPI composite on the GPU via overlay_vaapi and NVENC composites on the
// GPU via overlay_cuda (when probed on the configured CUDA device): the decoded
// video never leaves hardware memory, and only the small, low-frequency
// subtitle bitmap is uploaded. This avoids the full-frame GPU→CPU→GPU roundtrip
// a software overlay forces — that roundtrip runs below realtime on 1080p
// sources (~0.7x), starving the client, and can crash the QSV buffer path with
// SIGBUS. NVENC falls back to the CPU roundtrip only when overlay_cuda is
// unavailable or fails verification. See appendSubtitleBurnInArgs for the TEXT
// path, which must stay on CPU because libass is a software renderer.
func appendBitmapSubtitleBurnInArgs(args []string, opts TranscodeOpts) []string {
	// [0:s:N] indexes subtitle streams only, matching the si=N semantics of
	// the text path — SubtitleTrackIndex is the embedded subtitle ordinal.
	subInput := fmt.Sprintf("[0:s:%d]", opts.SubtitleTrackIndex)

	var graph string
	switch opts.HWAccel {
	case "qsv":
		if opts.SoftwareVideoDecode {
			graph = softwareDecodedBitmapBurnInGraph(opts, subInput, true)
			break
		}
		// GPU composite: upload only the subtitle bitmap, overlay it onto the
		// VAAPI video surface, then map to QSV for the encoder. Fitted PGS
		// tracks scale before the overlay; other bitmap codecs scale after.
		fit := fitsBitmapSubtitle(opts)
		var mainPrefix, postTail string
		if fit {
			mainPrefix = vaapiTargetScaleFilter(opts.TargetResolution)
			postTail = qsvScaleFilter("")
		} else {
			postTail = qsvScaleFilter(opts.TargetResolution)
		}
		graph = gpuBitmapSubtitleGraph(mainPrefix, subInput, vaapiBitmapSubtitleUploadFilter, overlayVAAPIFilter, postTail, fit)
	case "vaapi":
		if opts.SoftwareVideoDecode {
			graph = softwareDecodedBitmapBurnInGraph(opts, subInput, false)
			break
		}
		// GPU composite: same as QSV but the frames stay on VAAPI through the
		// encoder, so no cross-device map is needed.
		fit := fitsBitmapSubtitle(opts)
		var mainPrefix, postTail string
		if fit {
			mainPrefix = vaapiTargetScaleFilter(opts.TargetResolution)
			postTail = vaapiNV12Filter
		} else {
			postTail = vaapiScaleFilter(opts.TargetResolution)
		}
		graph = gpuBitmapSubtitleGraph(mainPrefix, subInput, vaapiBitmapSubtitleUploadFilter, overlayVAAPIFilter, postTail, fit)
	case transcodeHWNVENC:
		if opts.SoftwareVideoDecode {
			// CPU-decoded frames need no download; upload the composite to the
			// configured CUDA device.
			graph = softwareDecodedBitmapBurnInGraph(opts, subInput, false)
			break
		}
		if nvencGPUOverlayActive(opts) {
			// GPU composite on CUDA: normalize NV12/P010LE decoded surfaces to
			// YUV420P (overlay_cuda takes a YUVA420P overlay only over YUV420P),
			// composite on GPU, then convert back to NV12 for NVENC. A fitted
			// graph converts to YUV420P itself, after its split.
			fit := fitsBitmapSubtitle(opts)
			var mainPrefix, postTail string
			if fit {
				mainPrefix = nvencFittedMainFilter(opts.TargetResolution)
				postTail = nvencScaleFilter("")
			} else {
				mainPrefix = nvencOverlayFormatFilter
				postTail = nvencScaleFilter(opts.TargetResolution)
			}
			graph = gpuBitmapSubtitleGraph(mainPrefix, subInput, cudaBitmapSubtitleUploadFilter, overlayCUDAFilter, postTail, fit)
			break
		}
		// Fallback when overlay_cuda is unavailable or fails verification:
		// download to CPU for software overlay, then re-upload to CUDA.
		before, after := bitmapSubtitleScale(opts)
		graph = bitmapSubtitleGraph(opts, subInput, joinFilters(hwSurfaceToCPUFilter(opts), before),
			joinFilters(after, "format=nv12,hwupload"))
	default:
		// CPU encoding: overlay directly on decoded frames.
		before, after := bitmapSubtitleScale(opts)
		graph = bitmapSubtitleGraph(opts, subInput, before, after)
	}

	return append(args, "-filter_complex", graph)
}

// softwareDecodedBitmapBurnInGraph composites decoded CPU frames and uploads
// the finished NV12 frames for the hardware encoder. It is the Hi10 AVC
// counterpart of the all-hardware overlay_vaapi graph above.
func softwareDecodedBitmapBurnInGraph(opts TranscodeOpts, subInput string, qsv bool) string {
	before, after := bitmapSubtitleScale(opts)
	tail := joinFilters(after, "format=nv12,hwupload")
	if qsv {
		tail += ",hwmap=derive_device=qsv,format=qsv"
	}
	return bitmapSubtitleGraph(opts, subInput, joinFilters("format=yuv420p", before), tail)
}

// knownScaleProfile limits the faster paths to tested AVC and HEVC
// profiles at their corresponding bit depths.
func knownScaleProfile(opts TranscodeOpts) bool {
	profile := normalizeVideoProfile(opts.SourceVideoProfile)
	switch normalizeCodecV3(opts.SourceVideoCodec) {
	case transcodeCodecH264:
		return opts.SourceVideoBitDepth == 8 && (profile == "baseline" || profile == "constrainedbaseline" || profile == "main" || profile == "high")
	case transcodeCodecHEVC:
		return (opts.SourceVideoBitDepth == 8 && profile == "main") || (opts.SourceVideoBitDepth == 10 && profile == "main10")
	default:
		return false
	}
}

// sdrTextDownscaleSize accepts only known 4:2:0 decode profiles. Bit depth
// alone also matches HEVC range extensions, whose 4:2:2 and 4:4:4 surfaces
// the Silo scalers do not support. Interlaced sources need bwdif first.
func sdrTextDownscaleSize(opts TranscodeOpts) (width, height int, ok bool) {
	if opts.ToneMapMode != "" || opts.preparedFileEncode || opts.softwareEncode || opts.SoftwareVideoDecode || opts.gpuDecodeFailed ||
		opts.gpuSubtitleScaleFailed || !opts.SourceVideoProgressive || !textSubtitleBurnInActive(opts) ||
		opts.SourceVideoWidth <= 0 || opts.SourceVideoWidth%2 != 0 || opts.SourceVideoHeight%2 != 0 {
		return 0, 0, false
	}
	height, ok = scaleTargetHeight(opts.TargetResolution)
	if !ok || height >= opts.SourceVideoHeight {
		return 0, 0, false
	}
	if !knownScaleProfile(opts) {
		return 0, 0, false
	}
	// Both hardware paths disable autorotation. Pass the planned width
	// explicitly because older Silo scalers round w=-2 differently.
	width = scaledEvenWidth(opts.SourceVideoWidth, opts.SourceVideoHeight, height)
	return width, height, width > 0
}

// appendSubtitleBurnInArgs scales before rendering text so libass sees
// the final frame size. Bitmap tracks have a separate overlay graph.
func appendSubtitleBurnInArgs(args []string, opts TranscodeOpts) []string {
	scale := resolutionToScale(opts.TargetResolution)
	subFilter := textSubtitleFilter(opts)
	width, height, downscale := sdrTextDownscaleSize(opts)

	switch opts.HWAccel {
	case transcodeHWQSV, transcodeHWVAAPI:
		input := "format=yuv420p"
		if !opts.SoftwareVideoDecode {
			input = hwSurfaceToCPUFilter(opts)
			if downscale && opts.HWAccel == transcodeHWQSV {
				switch opts.sdrCaps.qsvSubtitleScale {
				case sdrCapYes:
					input = qsvSubtitleScaleFilter(tonemap.SurfaceDownloadPixelFormat(opts.SourceVideoBitDepth), width, height)
					scale = ""
				case qsvSubtitleVAAPI:
					input, scale = arcSubtitleScaleFilter, ""
				}
				// Both dimensions are fixed. An automatic software scaler cannot
				// accept QSV frames when a size change rebuilds the graph.
				if scale == "" {
					args = append(args, "-noautoscale")
				}
			}
		}
		upload := "format=nv12,hwupload"
		if opts.HWAccel == transcodeHWQSV {
			upload += ",hwmap=derive_device=qsv,format=qsv"
		}
		return append(args, "-vf", joinFilters(input, scale, subFilter, upload))
	case transcodeHWNVENC:
		if opts.SoftwareVideoDecode {
			// CPU-decoded frames need no download. The generic hwupload filter
			// targets the configured CUDA device.
			return append(args, "-vf", joinFilters("format=yuv420p", scale, subFilter, "format=nv12,hwupload"))
		}
		gpuText := nvencGPUTextSubtitleActive(opts)
		if downscale && siloScaleCUDAActive(opts) {
			// Even when the GPU compositor failed, only download the
			// scaled NV12 frame for the software compositor.
			scale = formatNVENCSDRScale(true, fmt.Sprintf("w=%d:h=%d", width, height))
			if !gpuText {
				return append(args, "-vf", joinFilters(scale, "hwdownload,format=nv12", subFilter, "format=nv12,hwupload"))
			}
		} else if gpuText {
			scale = nvencScaleFilter(opts.TargetResolution)
		} else {
			return append(args, "-vf", joinFilters(hwSurfaceToCPUFilter(opts), scale, subFilter, "format=nv12,hwupload"))
		}
		return append(args, "-vf", joinFilters(scale, namedTextSubtitleFilter(siloSubtitlesCUDAFilterName, opts)))
	case transcodeHWVideoToolbox:
		if vtGPUTextSubtitleActive(opts) {
			vtSub := namedTextSubtitleFilter(siloSubtitlesVTFilterName, opts)
			if height, ok := scaleTargetHeight(opts.TargetResolution); ok {
				if siloScaleVTActive(opts) {
					vtSub = fmt.Sprintf("%s=w=-2:h=%d:format=nv12:kernel=lanczos3,%s", siloScaleVTFilterName, height, vtSub)
				} else {
					vtSub = fmt.Sprintf("scale_vt=w=-2:h=%d,%s", height, vtSub)
				}
			}
			return append(args, "-vf", vtSub)
		}
	}
	return append(args, "-vf", joinFilters(scale, subFilter))
}

// resolutionToScale returns an ffmpeg scale filter string for the target resolution.
func resolutionToScale(res string) string {
	if height, ok := scaleTargetHeight(res); ok {
		return fmt.Sprintf("scale=-2:%d", height)
	}
	return ""
}

// scaleTargetHeight parses a target resolution label into the output height
// the scale filters produce: a ladder label such as "1080p" or an exact
// box-fit height such as "800p" for a cinema-aspect download, or the short
// frame an unusually wide source fits to. Odd heights, which 4:2:0 output
// cannot take, and heights above 4320 leave the source unscaled, as unknown
// labels always have.
func scaleTargetHeight(res string) (int, bool) {
	label := strings.ToLower(strings.TrimSpace(res))
	digits, ok := strings.CutSuffix(label, "p")
	if !ok {
		return 0, false
	}
	height, err := strconv.Atoi(digits)
	if err != nil || height < 2 || height > 4320 || height%2 != 0 {
		return 0, false
	}
	return height, true
}

// vaapiNV12Filter converts VAAPI frames to NV12 without scaling.
const vaapiNV12Filter = "scale_vaapi=format=nv12"

// qsvScaleFilter returns the VAAPI→QSV filter chain with optional resolution scaling.
func qsvScaleFilter(res string) string {
	return qsvScaleFilterWithMapMode(res, "")
}

func qsvScaleFilterWithMapMode(res, mapMode string) string {
	hwmap := "hwmap=derive_device=qsv"
	if mapMode != "" {
		hwmap += ":mode=" + mapMode
	}
	if height, ok := scaleTargetHeight(res); ok {
		return fmt.Sprintf("scale_vaapi=w=-2:h=%d:format=nv12,", height) + hwmap + ",format=qsv"
	}
	return vaapiNV12Filter + "," + hwmap + ",format=qsv"
}

// qsvToneMapScaleFilter maps VAAPI tone-map output with read/write access. The default
// read-only mapping succeeds for synthetic upload probes but fails against
// real decoded HEVC surfaces on Intel with ENOSYS during the first frame.
func qsvToneMapScaleFilter(res string) string {
	return qsvScaleFilterWithMapMode(res, "read+write")
}

func qsvSoftwareDecodeFilter(res string) string {
	cpuFilters := ""
	if scale := resolutionToScale(res); scale != "" {
		cpuFilters = scale + ","
	}
	// High 10 AVC is decoded on the CPU. Scale those software frames before
	// upload, matching the proven text-subtitle path; uploading first and then
	// invoking scale_vaapi can leave the VAAPI/QSV graph alive without ever
	// producing its initial HLS window.
	return cpuFilters + "format=nv12,hwupload,hwmap=derive_device=qsv,format=qsv"
}

// vaapiScaleFilter keeps VAAPI frames in hardware and converts them to a
// browser-compatible encoder format. Using the CPU scale filter on VAAPI frames
// causes FFmpeg auto_scale format-negotiation failures.
func vaapiScaleFilter(res string) string {
	if scale := vaapiTargetScaleFilter(res); scale != "" {
		return scale
	}
	return vaapiNV12Filter
}

// vaapiTargetScaleFilter returns scale_vaapi for an explicit target height, or
// empty when the frame stays at its source size.
func vaapiTargetScaleFilter(res string) string {
	if height, ok := scaleTargetHeight(res); ok {
		return fmt.Sprintf("scale_vaapi=w=-2:h=%d:format=nv12", height)
	}
	return ""
}

func vaapiSoftwareDecodeFilter(res string) string {
	cpuFilters := ""
	if scale := resolutionToScale(res); scale != "" {
		cpuFilters = scale + ","
	}
	return cpuFilters + "format=nv12,hwupload"
}

func nvencScaleFilter(res string) string {
	if height, ok := scaleTargetHeight(res); ok {
		return fmt.Sprintf("scale_cuda=w=-2:h=%d:format=nv12", height)
	}
	return "scale_cuda=format=nv12"
}

// nvencFittedMainFilter scales CUDA video to the target resolution ahead of a
// fitted bitmap subtitle overlay, or returns nothing when there is no target.
func nvencFittedMainFilter(res string) string {
	if _, ok := scaleTargetHeight(res); !ok {
		return ""
	}
	return nvencScaleFilter(res)
}

// nvencOverlayFormatFilter converts CUDA video surfaces (nv12 or p010le) to
// yuv420p on the GPU, the only main format overlay_cuda accepts under a
// yuva420p overlay.
const nvencOverlayFormatFilter = "scale_cuda=format=yuv420p"

// filterPathReplacer escapes special characters in file paths for ffmpeg filter syntax.
var filterPathReplacer = strings.NewReplacer(
	"'", "'\\''",
	"[", "\\[",
	"]", "\\]",
	";", "\\;",
	",", "\\,",
)

// escapeFilterPath escapes special characters in file paths for ffmpeg filter syntax.
func escapeFilterPath(path string) string {
	return filterPathReplacer.Replace(path)
}

const subtitleFilterAliasName = "subtitle-source.media"

// ErrRelayedSubtitleBurnIn refuses a text burn-in whose track could not be
// staged when the input is relayed from the core (fspath.IsRelayed): the
// libass fallback, which reads the whole media file, is not taken over the
// relay. A transcode node answers it as work it cannot do, so the start runs
// on a node that reads the file locally, or on the API server.
var ErrRelayedSubtitleBurnIn = errors.New("subtitle burn-in: the track cannot be staged and a source read through the core cannot be handed to libass")

// textSubtitleFilter is the libass subtitles filter of a text burn-in: the
// staged track, the only stream of its file, with its fonts, or else the
// track's index in the media file.
func textSubtitleFilter(opts TranscodeOpts) string {
	return namedTextSubtitleFilter("subtitles", opts)
}

func namedTextSubtitleFilter(filterName string, opts TranscodeOpts) string {
	if opts.subtitleFilterFontsDir != "" {
		return fmt.Sprintf("%s=filename='%s':fontsdir='%s'",
			filterName, escapeFilterPath(opts.subtitleFilterInputPath), escapeFilterPath(opts.subtitleFilterFontsDir))
	}
	subtitleInputPath := opts.InputPath
	if opts.subtitleFilterInputPath != "" {
		subtitleInputPath = opts.subtitleFilterInputPath
	}
	return fmt.Sprintf("%s=filename='%s':si=%d", filterName, escapeFilterPath(subtitleInputPath), opts.SubtitleTrackIndex)
}

// prepareSubtitleFilterInput gives the libass subtitles filter of a text
// burn-in its input. It stages the track on its own first
// (stageBurnInSubtitle), because given the media file libass reads all of it
// before the first frame. When the track can't be staged, the filter reads
// the media file through a stable alias in the session directory, which
// avoids passing the library filename through FFmpeg's nested filter
// parsers: an apostrophe can be consumed by the filtergraph parser even after
// it was escaped for the subtitles filter. Both are retained for seek
// restarts with the rest of TranscodeOpts.
func prepareSubtitleFilterInput(ctx context.Context, opts *TranscodeOpts) error {
	if !opts.SubtitleBurnIn || opts.SubtitleTrackIndex < 0 || NeedsBurnIn(opts.SubtitleCodec) {
		return nil
	}

	staged, err := stageBurnInSubtitle(ctx, *opts)
	if err == nil {
		opts.subtitleFilterInputPath = staged.trackPath
		opts.subtitleFilterFontsDir = staged.fontsDir
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fspath.IsRelayed(opts.InputPath) {
		// libass opens its file with no protocol whitelist and reads all of
		// it: over the relay that is the whole source through the core, past
		// any startup budget. The start fails so it runs where the file is
		// local.
		slog.InfoContext(ctx, "burn-in subtitle not staged; a relayed source cannot be handed to libass",
			"component", "playback", "playback_session_id", opts.LogSessionID(), "subtitle_track", opts.SubtitleTrackIndex, "error", err)
		return fmt.Errorf("%w: %w", ErrRelayedSubtitleBurnIn, err)
	}
	slog.InfoContext(ctx, "burn-in subtitle not staged; libass reads the media file",
		"component", "playback", "playback_session_id", opts.LogSessionID(), "subtitle_track", opts.SubtitleTrackIndex, "error", err)
	opts.subtitleFilterFontsDir = ""

	aliasPath := filepath.Join(opts.OutputDir, subtitleFilterAliasName)
	createdAlias := false
	// InputPath is fspath-encoded; the link must point at the real file name.
	target, err := fspath.Readlink(aliasPath)
	switch {
	case err == nil:
		if target != opts.InputPath {
			return fmt.Errorf("prepare subtitle filter input: alias targets unexpected source")
		}
	case errors.Is(err, os.ErrNotExist):
		if err := os.Symlink(fspath.Decode(opts.InputPath), aliasPath); err != nil {
			return fmt.Errorf("prepare subtitle filter input: %w", err)
		}
		createdAlias = true
	default:
		return fmt.Errorf("prepare subtitle filter input: inspect alias: %w", err)
	}

	// libass opens subtitleFilterInputPath through avformat_open_input without
	// inheriting FFmpeg's -format_whitelist or -protocol_whitelist. Verify the
	// alias itself probes as an admitted container before handing it to libass.
	if _, statErr := fspath.Stat(opts.InputPath); statErr == nil {
		if err := validateSubtitleFilterFallbackInput(ctx, opts.FFmpegPath, aliasPath); err != nil {
			if createdAlias {
				_ = os.Remove(aliasPath)
			}
			return fmt.Errorf("prepare subtitle filter input: %w", err)
		}
	}

	opts.subtitleFilterInputPath = aliasPath
	return nil
}

const (
	subtitleFilterFallbackProbeTimeout = 10 * time.Second
	ffmpegProtocolWhitelistArg         = "-protocol_whitelist"
	ffmpegFormatWhitelistArg           = "-format_whitelist"
	ffmpegProtocolFile                 = "file"
	ffmpegProtocolPipe                 = "pipe"
	ffmpegConcatDemuxer                = "concat"
)

// localMediaInputRestrictions holds a local FFmpeg input to the file protocol
// and the cataloged container demuxers (mediacontainer.FormatWhitelist).
func localMediaInputRestrictions() []string {
	return []string{ffmpegProtocolWhitelistArg, ffmpegProtocolFile, ffmpegFormatWhitelistArg, mediacontainer.FormatWhitelist()}
}

// validateSubtitleFilterFallbackInput checks that aliasPath probes under the
// file protocol and cataloged container demuxers before libass opens it.
func validateSubtitleFilterFallbackInput(ctx context.Context, ffmpegPath, aliasPath string) error {
	probeCtx, cancel := context.WithTimeout(ctx, subtitleFilterFallbackProbeTimeout)
	defer cancel()
	ffprobeBin := ffprobePathFromFFmpeg(ResolveFFmpegPath(ffmpegPath))
	args := append([]string{
		"-v", "error",
		"-show_entries", "format=format_name",
		"-of", "default=noprint_wrappers=1:nokey=1",
	}, localMediaInputRestrictions()...)
	args = append(args, aliasPath)
	cmd := fspath.CommandContext(probeCtx, ffprobeBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("source container format rejected: %w (stderr: %s)", err, truncateStderr(stderr.String()))
	}
	formatName := strings.TrimSpace(string(out))
	if !mediacontainer.AdmitsFormat(formatName) {
		return fmt.Errorf("source container format %q is not admitted", formatName)
	}
	return nil
}

// minManifestSegments is the startup lead for reconstructed generations that
// do not carry FastStart.
const minManifestSegments = 3

// minCopyManifestSegments is the startup lead for codec-copy sessions.
// One complete, atomically renamed segment (plus init.mp4) already proves the
// demuxer, audio encoder, and HLS muxer are healthy and gives the player a
// full source GOP while FFmpeg copies ahead at many times real time.
const minCopyManifestSegments = 1

// minFreshHardwareStartupSegments is the startup lead for fresh live starts on
// a hardware encoder. Once one full 2-second segment is flushed and renamed on
// disk, hardware fallback checks have passed, and the encoder runs far enough
// ahead of real time that the player does not catch up with it.
const minFreshHardwareStartupSegments = 1

// minFreshSoftwareStartupSegments normally keeps one segment of headroom for a fresh
// CPU encode. A heavy CPU encode (4K tone mapping, bitmap burn-in) runs close
// to real time, so with a one-segment lead the player would stall on the next
// segments instead of waiting a little longer for the first frame.
const minFreshSoftwareStartupSegments = 2

func startupSegmentRequirement(opts TranscodeOpts) int {
	if strings.EqualFold(opts.TargetCodecVideo, "copy") {
		return minCopyManifestSegments
	}
	if !opts.FastStart {
		return minManifestSegments
	}
	if isHardwareTranscodeBackend(opts.EffectiveEncoderHWAccel()) {
		return minFreshHardwareStartupSegments
	}
	return minFreshSoftwareStartupSegments
}

// GetManifest returns the HLS m3u8 manifest content.
// It returns ErrManifestNotReady if the manifest does not yet contain enough
// segments for reliable HLS playback (see minManifestSegments).
func (s *TranscodeSession) GetManifest() ([]byte, error) {
	return s.getManifest(false)
}

var errFinalPlaylistPending = fmt.Errorf("%w: waiting for the final encoder status", ErrManifestNotReady)

// getManifest implements GetManifest. With currentGeneration set, the
// stream.m3u8 an earlier generation left in a reused output directory is
// treated as absent: it says nothing about whether this process can produce
// output. The check compares file identity rather than timestamps, so a
// filesystem whose clock differs from this host's cannot hide fresh output.
func (s *TranscodeSession) getManifest(currentGeneration bool) ([]byte, error) {
	if s.copyGroups != nil {
		return s.plannedManifestWhenReady()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.restarting != nil {
		return nil, ErrManifestRestartInProgress
	}
	if s.staleCleanupPending {
		if errors.Is(s.waitErr, ErrTranscodeCleanupFailed) {
			return nil, s.waitErr
		}
		return nil, ErrTranscodeCleanupFailed
	}

	manifestPath := filepath.Join(s.outputDir, "stream.m3u8")
	var inherited os.FileInfo
	if currentGeneration {
		inherited = s.inheritedManifest
	}
	data, _, err := readManifestFile(manifestPath, inherited)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, s.startupMediaErrorLocked()
		}
		return nil, fmt.Errorf("read manifest: %w", err)
	}

	// An encoder can exit cleanly after writing audio but no pictures.
	// Accept a short final segment only if this generation produced media.
	if currentGeneration && s.opts.FastStart && !s.opts.AudioOnly && !audiobookHLS(s.opts) && !strings.EqualFold(s.opts.TargetCodecVideo, "copy") {
		// FFmpeg can flush a final playlist before reporting a failure.
		// With partial_hls it can instead leave the last complete cut.
		// A failed generation cannot establish readiness in either case.
		if s.running && bytes.HasSuffix(bytes.TrimSpace(data), []byte("\n#EXT-X-ENDLIST")) {
			return nil, errFinalPlaylistPending
		}
		if s.waitErr != nil || !positiveFirstDuration(data) || (!s.running && !startupFilesReady(data, s.outputDir, 1)) {
			return nil, s.startupMediaErrorLocked()
		}
	}

	requiredSegments := startupSegmentRequirement(s.opts)

	// Wait until enough startup media exists before serving. Counting #EXTINF
	// lines alone is not enough for FFmpeg's live-written manifest because the
	// playlist can reference copy-mode segments before the files are fully
	// flushed to disk, especially on resumed sessions with a non-zero media
	// sequence. Requiring the referenced startup files prevents the browser from
	// stalling on its very first segment fetch.
	if s.running && !startupFilesReady(data, s.outputDir, requiredSegments) {
		if requiredSegments != minFreshSoftwareStartupSegments || !s.fastSoftwareSegment(data, min(runtime.NumCPU(), runtime.GOMAXPROCS(0))) {
			return nil, ErrManifestNotReady
		}
	}
	if strings.EqualFold(s.opts.TargetCodecVideo, "copy") {
		if err := validateCopyPlaybackManifest(data); err != nil {
			return nil, fmt.Errorf("invalid copy playback manifest: %w", err)
		}
	}

	return data, nil
}

// startupMediaErrorLocked preserves the exit diagnostics used to choose
// the next decoder or compositor. The caller holds s.mu.
func (s *TranscodeSession) startupMediaErrorLocked() error {
	if s.running || s.restarting != nil {
		return ErrManifestNotReady
	}
	if errors.Is(s.waitErr, ErrTranscodeCleanupFailed) {
		return s.waitErr
	}
	if s.waitErr == nil {
		return ErrTranscodeFailed
	}
	if s.stderr != nil {
		retained := s.stderr.String()
		if stderr := truncateStderr(retained); stderr != "" {
			return classifyGenerationFailure(fmt.Errorf("%w: %w (stderr: %s)", ErrTranscodeFailed, s.waitErr, stderr), s.opts, retained)
		}
	}
	return fmt.Errorf("%w: %w", ErrTranscodeFailed, s.waitErr)
}

// A single frame can have a positive duration even when TARGETDURATION
// rounds to zero. Read just the first entry of a potentially long playlist.
func positiveFirstDuration(data []byte) bool {
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if value, found := bytes.CutPrefix(line, []byte("#EXTINF:")); found {
			duration, _, _ := bytes.Cut(value, []byte(","))
			seconds, err := strconv.ParseFloat(string(bytes.TrimSpace(duration)), 64)
			return err == nil && seconds > 0 && !math.IsInf(seconds, 1)
		}
		if len(line) != 0 && line[0] != '#' {
			break
		}
	}
	return false
}

// statManifest returns the output directory's current stream.m3u8, or nil.
func statManifest(outputDir string) os.FileInfo {
	if outputDir == "" {
		return nil
	}
	info, err := os.Stat(filepath.Join(outputDir, "stream.m3u8"))
	if err != nil {
		return nil
	}
	return info
}

// Limit the size hint and the retained playlist. FFmpeg's 50,000 ordinary
// segment entries fit in this budget. Larger playlists still parse normally.
const maxCachedManifestBytes = 2 << 20

// readManifestFile reads a playlist and its metadata from the same descriptor.
// When the open file is still inherited,
// it reports os.ErrNotExist without reading the old playlist, which a startup
// wait would otherwise read in full on every check. The comparison uses the
// open file: FFmpeg replaces the playlist by rename, so a separate Stat by path
// could describe a newer file than the bytes returned and let an inherited
// playlist pass as current.
func readManifestFile(path string, inherited os.FileInfo) ([]byte, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if inherited != nil && sameManifestFile(info, inherited) {
		return nil, info, os.ErrNotExist
	}
	// Size the read from the open playlist. Allow ReadFrom's final EOF
	// probe without growing the buffer again.
	var data bytes.Buffer
	data.Grow(int(min(info.Size(), maxCachedManifestBytes)) + bytes.MinRead)
	_, err = data.ReadFrom(f)
	return data.Bytes(), info, err
}

// sameManifestFile reports whether current is still the inherited playlist.
// Size and modification time guard against the filesystem reusing the old
// inode for a later rename.
func sameManifestFile(current, inherited os.FileInfo) bool {
	return os.SameFile(current, inherited) &&
		current.Size() == inherited.Size() &&
		current.ModTime().Equal(inherited.ModTime())
}

// outputPollInterval is the pause between checks while a request waits for
// FFmpeg output. FFmpeg tells the server nothing when it renames a finished
// segment into place or rewrites the playlist, so a finished file can go
// unnoticed for up to one interval. Every transcoded startup and seek waits on
// output at least once. A check opens or stats one file, or reads the playlist
// and stats its startup segments, so a short interval costs little. It drives
// every segment wait for the life of a session, not only startup, so it stays
// at 10 ms.
const outputPollInterval = 10 * time.Millisecond

// WaitForManifestContext polls until the manifest is ready for playback or the
// timeout expires. It keeps the initial request open long enough for FFmpeg to
// write the first safe playback window instead of forcing the client to race a
// 503. It returns ctx.Err() as soon as ctx ends, and does not stop FFmpeg.
func (s *TranscodeSession) WaitForManifestContext(ctx context.Context, timeout time.Duration) ([]byte, error) {
	return s.waitForManifest(ctx, timeout, false)
}

// WaitForGenerationManifest is WaitForManifestContext for startup readiness: it
// accepts only a manifest the current FFmpeg generation wrote. A reconstruct
// or replacement that reuses an output directory still holds the previous
// generation's stream.m3u8 and segments, which would otherwise report a
// process that exited without output as ready.
func (s *TranscodeSession) WaitForGenerationManifest(timeout time.Duration) ([]byte, error) {
	return s.waitForManifest(context.Background(), timeout, true)
}

// WaitForGenerationManifestContext is WaitForGenerationManifest that also
// returns ctx.Err() as soon as ctx ends. It does not stop FFmpeg.
func (s *TranscodeSession) WaitForGenerationManifestContext(ctx context.Context, timeout time.Duration) ([]byte, error) {
	return s.waitForManifest(ctx, timeout, true)
}

func (s *TranscodeSession) waitForManifest(ctx context.Context, timeout time.Duration, currentGeneration bool) ([]byte, error) {
	deadline := time.After(timeout)
	ready := s.firstPlaylist
	if s.copyGroups != nil {
		ready = s.copyGroups.firstSegmentReady()
	}
	copyOnly := s.copyGroups == nil && s.IsCopyVideo()
	var nextPoll <-chan time.Time
	for poll := 0; ; {
		manifest, err := s.getManifest(currentGeneration)
		if err == nil {
			return manifest, nil
		}
		if !errors.Is(err, ErrManifestNotReady) {
			return nil, err
		}

		// An ordinary remux can publish between early checks. Split only
		// the second and third intervals, then resume the regular cadence.
		// A wakeup must not postpone a check if the media is still missing.
		if nextPoll == nil {
			delay := outputPollInterval
			if copyOnly && poll >= 1 && poll <= 4 {
				delay /= 2
			}
			nextPoll = time.After(delay)
			poll++
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			// A clean exit may land between the final poll and the
			// deadline. Recheck once without waiting on exit logging.
			if errors.Is(err, errFinalPlaylistPending) && ctx.Err() == nil && !s.IsRunning() {
				return s.getManifest(true)
			}
			return nil, s.manifestTimeoutError(timeout)
		case <-ready:
			ready = nil
		case <-nextPoll:
			nextPoll = nil
		}
	}
}

// BuildPlaybackManifest returns the manifest we should expose to clients.
//
// Copy-video sessions expose their keyframe plan or FFmpeg's real manifest, so
// the playlist timing matches the variable-length fragments FFmpeg actually
// writes and, without a plan, the seekable window reflects what FFmpeg has
// produced so far. Encoded transcodes
// use the synthetic full VOD manifest only while its segment count is bounded;
// longer media uses FFmpeg's real sliding playlist.
//
// A session with a subtitle rendition answers its multivariant playlist, or
// the media playlist rawQuery selects (see buildSubtitleRenditionPlaylist).
//
// A rawQuery longer than maxManifestQueryBytes, or one that would make the
// playlist larger than maxManifestBytes, is ErrManifestQueryTooLong.
func (s *TranscodeSession) BuildPlaybackManifest(segPrefix, rawQuery string) ([]byte, error) {
	return s.BuildPlaybackManifestContext(context.Background(), segPrefix, rawQuery)
}

// BuildPlaybackManifestContext stops waiting for FFmpeg output when ctx
// ends. The process remains available to other readers.
func (s *TranscodeSession) BuildPlaybackManifestContext(ctx context.Context, segPrefix, rawQuery string) ([]byte, error) {
	rawQuery, err := manifestQuery(rawQuery)
	if err != nil {
		return nil, err
	}
	return s.buildPlaybackManifest(ctx, segPrefix, rawQuery)
}

// buildPlaybackManifest is BuildPlaybackManifest for a query manifestQuery
// has already accepted.
func (s *TranscodeSession) buildPlaybackManifest(ctx context.Context, segPrefix, rawQuery string) ([]byte, error) {
	if s.HasSubtitleRendition() {
		return s.buildSubtitleRenditionPlaylist(ctx, segPrefix, rawQuery)
	}
	return s.buildVideoPlaylist(ctx, segPrefix, rawQuery)
}

// buildVideoPlaylist is the session's video media playlist.
func (s *TranscodeSession) buildVideoPlaylist(ctx context.Context, segPrefix, rawQuery string) ([]byte, error) {
	opts := s.Opts()
	if s.copyPlan != nil {
		if s.copyGroups != nil && s.copyGroups.refused() {
			return nil, ErrTranscodeFailed
		}
		return s.copyPlan.manifest(opts, segPrefix, rawQuery)
	}
	if strings.EqualFold(opts.TargetCodecVideo, "copy") ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration) {
		// Copy-video, unknown-duration, or oversized sessions must use FFmpeg's
		// real manifest.
		manifest, err := s.WaitForManifestContext(ctx, ManifestStartupTimeout)
		if err != nil {
			return nil, err
		}
		manifest = stabilizeCopyHLSRemountTimeline(manifest, opts)
		if opts.HLSVariableSubstitution {
			return RewriteManifestPathsWithSubstitution(manifest, segPrefix, rawQuery)
		}
		return RewriteManifestPaths(manifest, segPrefix, rawQuery)
	}

	return s.GenerateFullManifest(segPrefix, rawQuery)
}

// stabilizeCopyHLSRemountTimeline marks a bounded copy-HLS playlist as an
// append-only EVENT and gives it a precise start at the generation origin.
//
// FFmpeg's real playlist has no end tag while it is growing, so players treat
// it as live. Media3 consequently chooses the production edge whenever a track
// change rebuilds its MediaSource, even though protocol v3 deliberately reused
// the same A/V generation and the requested historical position is still in
// the playlist. EVENT plus a positive EXT-X-START disables that projection and
// leaves the client free to restore the source position on the stable timeline.
//
// The EVENT promise is made only when the known complete media fits within the
// same 50,000-segment bound passed to FFmpeg. Such a playlist never evicts an
// entry, and segment files are retained because delete_segments is not enabled.
// Unknown or oversized real playlists remain ordinary sliding live playlists.
func stabilizeCopyHLSRemountTimeline(manifest []byte, opts TranscodeOpts) []byte {
	if !strings.EqualFold(opts.TargetCodecVideo, "copy") ||
		opts.TotalDuration <= 0 ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration) ||
		validateManifestHeader(manifest) != nil {
		return manifest
	}

	lines := bytes.Split(manifest, []byte("\n"))
	hasPlaylistType := false
	hasStart := false
	insertAfter := 0
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-PLAYLIST-TYPE:")):
			hasPlaylistType = true
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-START:")):
			hasStart = true
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-VERSION:")):
			insertAfter = i + 1
		}
	}
	if hasPlaylistType && hasStart {
		return manifest
	}

	tags := make([][]byte, 0, 2)
	if !hasPlaylistType {
		tags = append(tags, []byte("#EXT-X-PLAYLIST-TYPE:EVENT"))
	}
	if !hasStart {
		tags = append(tags, []byte(fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES", remountStartOffsetSeconds)))
	}
	result := make([][]byte, 0, len(lines)+len(tags))
	result = append(result, lines[:insertAfter]...)
	result = append(result, tags...)
	result = append(result, lines[insertAfter:]...)
	return bytes.Join(result, []byte("\n"))
}

// SourceTimelineQueryParam opts a real transcode manifest into source-time
// alignment for compatibility clients that apply their resume position to the
// HLS timeline themselves.
const SourceTimelineQueryParam = "source_timeline"

// BuildSourceAlignedPlaybackManifest builds the normal playback manifest and,
// when it is a seeked real playlist, prepends a virtual unavailable span so the
// first produced segment retains its source-time position. Synthetic manifests
// already cover the full source timeline and need no adjustment.
func (s *TranscodeSession) BuildSourceAlignedPlaybackManifest(segPrefix, rawQuery string) ([]byte, error) {
	return s.BuildSourceAlignedPlaybackManifestContext(context.Background(), segPrefix, rawQuery)
}

// BuildSourceAlignedPlaybackManifestContext stops waiting for FFmpeg output when ctx
// ends. The process remains available to other readers.
func (s *TranscodeSession) BuildSourceAlignedPlaybackManifestContext(ctx context.Context, segPrefix, rawQuery string) ([]byte, error) {
	rawQuery, err := manifestQuery(rawQuery)
	if err != nil {
		return nil, err
	}
	if s.copyPlan != nil {
		// A planned playlist doesn't depend on FFmpeg's progress or
		// restarts. One from the start is on the source's timeline already;
		// a resume's starts at its origin, so it gets the gap before it that
		// a seeked FFmpeg playlist gets.
		manifest, err := s.buildPlaybackManifest(ctx, segPrefix, rawQuery)
		if err != nil || !s.copyPlan.resumes() {
			return manifest, err
		}
		opts := s.Opts()
		opts.SeekSeconds, opts.StartSegmentNumber = s.planResumeSeconds, 0
		opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = s.planStreamOrigin, true
		return AlignRealManifestToSourceTimeline(manifest, opts, sourceTimelineGapURI(manifest, opts, segPrefix, rawQuery))
	}
	s.mu.Lock()
	opts, generation, restarting := s.opts, s.segmentGeneration, s.restarting != nil
	s.mu.Unlock()
	if restarting {
		return nil, ErrManifestRestartInProgress
	}
	manifest, err := s.buildPlaybackManifest(ctx, segPrefix, rawQuery)
	if err != nil {
		return nil, err
	}
	usesRealManifest := strings.EqualFold(opts.TargetCodecVideo, "copy") ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration)
	if !usesRealManifest {
		return manifest, nil
	}

	gapURI := sourceTimelineGapURI(manifest, opts, segPrefix, rawQuery)
	if strings.EqualFold(opts.TargetCodecVideo, "copy") && opts.CopySeekAnchorResolved {
		timeline, err := parseManifestTimeline(manifest)
		if err != nil {
			return nil, err
		}
		origin, err := s.copyManifestOrigin(opts, generation, timeline)
		if err != nil {
			return nil, err
		}
		opts.StreamOriginSeconds = origin
		opts.StartSegmentNumber = timeline.entries[0].number
		opts.SeekSeconds = max(opts.SeekSeconds, origin)
	}
	if opts.SeekSeconds <= 0 {
		return manifest, nil
	}
	return AlignRealManifestToSourceTimeline(manifest, opts, gapURI)
}

// sourceTimelineGapURI is the URI of the gap segments a source-aligned
// playlist prepends. Gap URIs take the query form the real segment URIs got.
func sourceTimelineGapURI(manifest []byte, opts TranscodeOpts, segPrefix, rawQuery string) string {
	gapURI := segPrefix + "source_timeline_gap" + hlsSegmentExtension(opts)
	if rawQuery != "" {
		gapQuery := rawQuery
		if definition, reference := manifestVariable(manifestQueryVariable, rawQuery, minRewrittenURISavings); definition != "" && bytes.Contains(manifest, []byte(definition)) {
			gapQuery = reference
		}
		gapURI += "?" + gapQuery
	}
	return gapURI
}

// AlignRealManifestToSourceTimeline prepends bounded EXT-X-GAP segments to a
// seeked FFmpeg playlist. The gaps contribute the omitted source time while
// allowing clients to seek to the original source position.
func AlignRealManifestToSourceTimeline(manifest []byte, opts TranscodeOpts, gapURI string) ([]byte, error) {
	if opts.SeekSeconds <= 0 {
		return manifest, nil
	}
	timeline, err := parseManifestTimeline(manifest)
	if err != nil {
		return nil, err
	}
	if len(timeline.entries) == 0 {
		return nil, fmt.Errorf("manifest contains no media segments")
	}

	segmentDuration := opts.SegmentDuration
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	firstSegment := timeline.entries[0].number
	advancedSegments := max(0, firstSegment-opts.StartSegmentNumber)
	gapDuration := opts.SeekSeconds + float64(advancedSegments*segmentDuration)
	if strings.EqualFold(opts.TargetCodecVideo, "copy") && opts.CopySeekAnchorResolved {
		// A copied stream begins at the demuxer-selected keyframe, which can
		// precede the requested seek. Its fragment timestamps must use that origin.
		if advancedSegments > 0 {
			return nil, fmt.Errorf("cannot align an evicted copy manifest without its original fragment timeline")
		}
		gapDuration = opts.StreamOriginSeconds
	}
	// BuildPlaybackManifest's generation-relative start (0.001) must not point
	// into the unavailable prefix after source-time alignment. Keep this hint
	// at the requested source position on every reload/remount, including a
	// seek whose copied keyframe is at source zero and needs no gap.
	lines := bytes.Split(manifest, []byte("\n"))
	startTag := []byte(fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.6f,PRECISE=YES", opts.SeekSeconds))
	foundStart := false
	for i, line := range lines {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("#EXT-X-START:")) {
			lines[i] = startTag
			foundStart = true
		}
	}
	if !foundStart {
		lines = append(lines[:1], append([][]byte{startTag}, lines[1:]...)...)
	}
	if gapDuration <= 0 {
		return bytes.Join(lines, []byte("\n")), nil
	}
	if gapURI == "" {
		gapURI = "source_timeline_gap" + hlsSegmentExtension(opts)
	}

	targetDuration := segmentDuration
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("#EXT-X-TARGETDURATION:")) {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(string(trimmed), "#EXT-X-TARGETDURATION:"))
		parsed, parseErr := strconv.Atoi(value)
		if parseErr != nil || parsed <= 0 {
			return nil, fmt.Errorf("parse manifest target duration %q", value)
		}
		targetDuration = parsed
		break
	}

	// Keep the real segment's media sequence aligned with its FFmpeg segment
	// number when possible. Very large seeks remain bounded by the same limit as
	// generated VOD manifests; their gap durations grow instead of their count.
	gapCount := max(1, firstSegment)
	if gapCount > maxSyntheticManifestSegments {
		gapCount = maxSyntheticManifestSegments
	}
	gapSegmentDuration := gapDuration / float64(gapCount)
	requiredTargetDuration := int(math.Ceil(gapSegmentDuration))
	if requiredTargetDuration > targetDuration {
		targetDuration = requiredTargetDuration
	}
	mediaSequence := max(0, firstSegment-gapCount)
	if _, err := manifestSize(len(manifest), gapCount, manifestSegmentBytes+len(gapURI)); err != nil {
		return nil, err
	}
	gapLine := []byte(gapURI)

	result := make([][]byte, 0, len(lines)+gapCount*3)
	insertedGap := false
	foundSequence := false
	foundVersion := false
	for _, line := range lines {
		trimmed := bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-VERSION:")):
			foundVersion = true
			value := strings.TrimSpace(strings.TrimPrefix(string(trimmed), "#EXT-X-VERSION:"))
			version, parseErr := strconv.Atoi(value)
			if parseErr != nil {
				return nil, fmt.Errorf("parse manifest version %q: %w", value, parseErr)
			}
			if version < 8 {
				line = []byte("#EXT-X-VERSION:8")
			}
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-TARGETDURATION:")):
			line = []byte(fmt.Sprintf("#EXT-X-TARGETDURATION:%d", targetDuration))
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-MEDIA-SEQUENCE:")):
			foundSequence = true
			line = []byte(fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", mediaSequence))
		case bytes.HasPrefix(trimmed, []byte("#EXTINF:")) && !insertedGap:
			if !foundVersion {
				result = append(result, []byte("#EXT-X-VERSION:8"))
				foundVersion = true
			}
			if !foundSequence {
				result = append(result, []byte(fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", mediaSequence)))
				foundSequence = true
			}
			for range gapCount {
				result = append(result,
					[]byte("#EXT-X-GAP"),
					[]byte(fmt.Sprintf("#EXTINF:%.6f,", gapSegmentDuration)),
					gapLine,
				)
			}
			insertedGap = true
		}
		result = append(result, line)
	}
	if !insertedGap {
		return nil, fmt.Errorf("manifest contains no segment duration")
	}
	return bytes.Join(result, []byte("\n")), nil
}

// CanGenerateSyntheticManifest reports whether a complete VOD playlist fits
// within the shared segment-count bound. Callers outside playback use the same
// decision so native and compatibility manifests cannot drift.
func CanGenerateSyntheticManifest(totalDuration float64, segmentDuration int) bool {
	if totalDuration <= 0 || math.IsNaN(totalDuration) || math.IsInf(totalDuration, 0) {
		return false
	}
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	return totalDuration <= float64(segmentDuration)*maxSyntheticManifestSegments
}

func firstNonEmptyManifestLine(manifest []byte) []byte {
	for line := range bytes.SplitSeq(manifest, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			return trimmed
		}
	}
	return nil
}

func validateManifestHeader(manifest []byte) error {
	if len(bytes.TrimSpace(manifest)) == 0 {
		return fmt.Errorf("manifest is empty")
	}
	if line := firstNonEmptyManifestLine(manifest); !bytes.Equal(line, []byte("#EXTM3U")) {
		return fmt.Errorf("manifest missing #EXTM3U header")
	}
	return nil
}

func parseTargetDuration(manifest []byte) (int, error) {
	for line := range bytes.SplitSeq(manifest, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("#EXT-X-TARGETDURATION:")) {
			value := strings.TrimSpace(strings.TrimPrefix(string(trimmed), "#EXT-X-TARGETDURATION:"))
			targetDuration, err := strconv.Atoi(value)
			if err != nil {
				return 0, fmt.Errorf("parse target duration %q: %w", value, err)
			}
			return targetDuration, nil
		}
	}
	return 0, fmt.Errorf("manifest missing #EXT-X-TARGETDURATION")
}

func validateCopyPlaybackManifest(manifest []byte) error {
	if err := validateManifestHeader(manifest); err != nil {
		return err
	}

	targetDuration, err := parseTargetDuration(manifest)
	if err != nil {
		return err
	}
	if targetDuration <= 0 {
		return fmt.Errorf("manifest target duration must be positive, got %d", targetDuration)
	}

	timeline, err := parseManifestTimeline(manifest)
	if err != nil {
		return err
	}
	if len(timeline.entries) == 0 {
		return fmt.Errorf("manifest contains no playable media segments")
	}
	for _, entry := range timeline.entries {
		if entry.duration <= 0 {
			return fmt.Errorf("segment %d has non-positive duration %.6f", entry.number, entry.duration)
		}
	}
	return nil
}

func extractMapURI(line []byte) string {
	const marker = `URI="`
	text := string(line)
	start := strings.Index(text, marker)
	if start < 0 {
		return ""
	}
	start += len(marker)
	end := strings.Index(text[start:], `"`)
	if end < 0 {
		return ""
	}
	return text[start : start+end]
}

func manifestURIToFilename(uri string) string {
	base, _, _ := strings.Cut(uri, "?")
	return filepath.Base(base)
}

func manifestStartupFiles(manifest []byte, maxSegments int) ([]string, int) {
	files := make([]string, 0, maxSegments+1)
	segmentCount := 0

	for line := range bytes.SplitSeq(manifest, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if bytes.HasPrefix(trimmed, []byte("#EXT-X-MAP:")) {
			if uri := extractMapURI(trimmed); uri != "" {
				files = append(files, manifestURIToFilename(uri))
			}
			continue
		}
		if trimmed[0] == '#' {
			continue
		}

		files = append(files, manifestURIToFilename(string(trimmed)))
		segmentCount++
		if segmentCount >= maxSegments {
			break
		}
	}

	return files, segmentCount
}

func startupFilesReady(manifest []byte, outputDir string, requiredSegments int) bool {
	files, segmentCount := manifestStartupFiles(manifest, requiredSegments)
	if segmentCount < requiredSegments {
		return false
	}

	for _, name := range files {
		info, err := os.Stat(filepath.Join(outputDir, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return false
		}
	}

	return true
}

type manifestSegmentEntry struct {
	number   int
	duration float64
}

type manifestTimeline struct {
	mediaSequence int
	entries       []manifestSegmentEntry
}

type parsedManifest struct {
	data     []byte
	timeline manifestTimeline
}

// fileTimeline takes ownership of the bytes read from stream.m3u8. Cache
// only the pure parse, never segment availability, timing or generation.
// Comparing bytes handles replacements of the same length and timestamp.
func (s *TranscodeSession) fileTimeline(data []byte) (manifestTimeline, error) {
	if previous := s.parsedPlaylist.Load(); previous != nil && bytes.Equal(data, previous.data) {
		return previous.timeline, nil
	}
	timeline, err := parseManifestTimeline(data)
	if err == nil && len(data) <= maxCachedManifestBytes && len(timeline.entries) <= maxSyntheticManifestSegments {
		s.parsedPlaylist.Store(&parsedManifest{data: data, timeline: timeline})
	}
	return timeline, err
}

func parseManifestTimeline(manifest []byte) (manifestTimeline, error) {
	if err := validateManifestHeader(manifest); err != nil {
		return manifestTimeline{}, err
	}

	// FFmpeg writes a duration and a URI line per segment.
	estimate := min(bytes.Count(manifest, []byte("\n"))/2, maxSyntheticManifestSegments)
	timeline := manifestTimeline{entries: make([]manifestSegmentEntry, 0, estimate)}
	currentNumber := 0
	var pendingDuration float64
	var haveDuration bool

	for line := range bytes.SplitSeq(manifest, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		if bytes.HasPrefix(trimmed, []byte("#EXT-X-MEDIA-SEQUENCE:")) {
			value := strings.TrimSpace(strings.TrimPrefix(string(trimmed), "#EXT-X-MEDIA-SEQUENCE:"))
			sequence, err := strconv.Atoi(value)
			if err != nil {
				return manifestTimeline{}, fmt.Errorf("parse media sequence %q: %w", value, err)
			}
			timeline.mediaSequence = sequence
			currentNumber = sequence
			continue
		}

		if rest, ok := bytes.CutPrefix(trimmed, []byte("#EXTINF:")); ok {
			value := bytes.TrimSpace(bytes.TrimSuffix(rest, []byte(",")))
			duration, err := strconv.ParseFloat(string(value), 64)
			if err != nil {
				return manifestTimeline{}, fmt.Errorf("parse segment duration %q: %w", value, err)
			}
			pendingDuration = duration
			haveDuration = true
			continue
		}

		if trimmed[0] == '#' {
			continue
		}

		if !haveDuration {
			continue
		}

		segmentNumber := currentNumber
		if parsed, err := ParseSegmentNumber(filepath.Base(string(trimmed))); err == nil {
			segmentNumber = parsed
		}

		timeline.entries = append(timeline.entries, manifestSegmentEntry{
			number:   segmentNumber,
			duration: pendingDuration,
		})
		currentNumber = segmentNumber + 1
		haveDuration = false
	}

	return timeline, nil
}

// plannedH264MPEGTSBitstreamFilter repeats H.264 parameter sets at every
// keyframe of a keyframe-planned MPEG-TS copy. The mpegts muxer's own
// h264_mp4toannexb adds them only before IDR frames, but Matroska marks
// open-GOP recovery points as keyframes too, and a planned segment can start
// at one. dump_extra must see Annex B, so the conversion is explicit. It puts
// the parameter sets first in the packet, and the muxer adds an access unit
// delimiter only when the packet has none, so a source's own delimiters (NAL
// unit type 9) are removed first: the muxer then puts one at the front, where
// H.264 requires it. filter_units removes them by type. h264_metadata would
// parse every unit, and FFmpeg drops the packets it can't parse: a keyframe
// whose SEI has an out-of-range value would go missing from the groups.
const plannedH264MPEGTSBitstreamFilter = "h264_mp4toannexb,filter_units=remove_types=9,dump_extra=freq=keyframe"

// plannedMPEGTSCopiesH264 reports a keyframe-planned run that copies H.264
// into MPEG-TS groups (copy_mpegts.go).
func plannedMPEGTSCopiesH264(opts TranscodeOpts) bool {
	return opts.copyGroupPrefix != "" && !videoUsesFMP4(opts) && normalizeCodecV3(opts.SourceVideoCodec) == transcodeCodecH264
}

// fmp4SegmentExt is the extension of an fMP4 session's media segments.
const fmp4SegmentExt = ".m4s"

func hlsSegmentExtension(opts TranscodeOpts) string {
	if videoUsesFMP4(opts) {
		return fmp4SegmentExt
	}
	return mpegtsSegmentExt
}

func segmentFilename(segNum int, opts TranscodeOpts) string {
	return fmt.Sprintf("seg_%05d%s", segNum, hlsSegmentExtension(opts))
}

func segmentWaitTimeout(segmentDuration int) time.Duration {
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	timeout := time.Duration(segmentDuration)*time.Second + segmentWaitGrace
	if timeout < minSegmentWait {
		timeout = minSegmentWait
	}
	if timeout > maxSegmentWait {
		timeout = maxSegmentWait
	}
	return timeout
}

func staleProducedWindow(segmentDuration int) time.Duration {
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	window := 2*time.Duration(segmentDuration)*time.Second + segmentWaitGrace
	if window < minStaleProducedWindow {
		window = minStaleProducedWindow
	}
	return window
}

// SegmentProgress reports the highest manifest-referenced segment that exists
// on disk with data. This is the produced media source of truth.
func (s *TranscodeSession) SegmentProgress(time.Time) SegmentProgress {
	if s.copyGroups != nil {
		return s.plannedSegmentProgress()
	}
	s.mu.Lock()
	opts := s.opts
	progress := SegmentProgress{
		ProducedHead:         opts.StartSegmentNumber - 1,
		Running:              s.running,
		Restarting:           s.restarting != nil,
		StartSegmentNumber:   opts.StartSegmentNumber,
		SegmentDuration:      opts.SegmentDuration,
		LastRequestedSegment: s.lastRequestedSegment,
		LastCompletedSegment: s.lastCompletedSegment,
		Failed:               !s.running && s.waitErr != nil,
		GenerationStartedAt:  s.generationStartedAt,
	}
	s.mu.Unlock()

	if progress.SegmentDuration <= 0 {
		progress.SegmentDuration = defaultSegmentDuration
	}

	manifestPath := filepath.Join(s.outputDir, "stream.m3u8")
	manifest, info, err := readManifestFile(manifestPath, nil)
	if info == nil && !os.IsNotExist(err) {
		// An unreadable playlist can still exist.
		info = statManifest(s.outputDir)
	}
	if info != nil {
		progress.HasManifest = true
		progress.ManifestModTime = info.ModTime()
	}
	if err != nil {
		return progress
	}
	timeline, err := s.fileTimeline(manifest)
	if err != nil {
		return progress
	}
	if strings.EqualFold(opts.TargetCodecVideo, "copy") {
		progress.copySegments = timeline.entries
	}

	// FFmpeg numbers segments in order, renames each finished segment into
	// place (-hls_flags temp_file) before rewriting the playlist to list it,
	// and lists only its own segments because append_list is not set. The last
	// listed segment still on disk is therefore both the highest and the most
	// recently written, so the walk stops there instead of statting every
	// entry of a playlist that can list 50,000 segments.
	for i := len(timeline.entries) - 1; i >= 0; i-- {
		number := timeline.entries[i].number
		info, err := os.Stat(filepath.Join(s.outputDir, segmentFilename(number, opts)))
		if err != nil || info.Size() <= 0 {
			continue
		}
		progress.ProducedHead = max(progress.ProducedHead, number)
		progress.LastProducedAt = info.ModTime()
		break
	}

	return progress
}

// OutputBoundsClient reports whether the running encoder has no lead over the
// client: the client has completed downloading every produced segment but at
// most the newest. Playback is then paced by how fast the server produces
// segments, not by the link, so a stall the client reports now is the
// server's. An encoder that keeps up runs ahead of the client up to the
// throttle window; one that is slower than real time, such as a heavy
// subtitle burn-in, never gets ahead. Output left by an earlier FFmpeg
// generation is not this encoder's lead: until the running one writes its
// own, and while a restart replaces it, the client is waiting on it. An
// encoder that failed counts like one that runs: a client that caught up
// with its output waits on a server fault.
func (s *TranscodeSession) OutputBoundsClient() bool {
	progress := s.SegmentProgress(time.Now())
	if progress.Restarting {
		return true
	}
	if !progress.Running && !progress.Failed {
		// A finished encoder left every segment for the client to fetch.
		return false
	}
	// A running encoder, or one that failed, paces a client that has caught
	// up with its output.
	if progressPredatesGeneration(progress) {
		return true
	}
	return progress.ProducedHead-progress.LastCompletedSegment <= 1
}

// SegmentRecoveryDecision determines whether a missing segment should briefly
// wait for ffmpeg or immediately use the seek-restart path.
// Register the request with awaitSegment first so a duplicate sees both waiters.
func (s *TranscodeSession) SegmentRecoveryDecision(segNum int, now time.Time) SegmentRecoveryDecision {
	progress := s.SegmentProgress(now)
	decision := SegmentRecoveryDecision{
		WaitTimeout:      segmentWaitTimeout(progress.SegmentDuration),
		RestartOnTimeout: true,
		Progress:         progress,
	}
	if s.copyPlan != nil {
		return s.plannedSegmentRecoveryDecision(segNum, decision)
	}

	switch {
	case s.pastEndOfStream(segNum):
		// The container outlasts its streams (a subtitle track or a bad
		// duration tag): no generation, the one a restart in flight is
		// starting included, writes this segment, and a restart there
		// would write nothing while the player asks again. The handler
		// answers the end of the stream (ServePastEndOfStream).
		decision.WaitTimeout = 0
		decision.RestartOnTimeout = false
		decision.Reason = "past_end_of_stream"
	// A player fetching in parallel sent this request with the one that
	// restarted FFmpeg, but it arrived later and the new run starts past
	// it. Waiting out that run would strand it, so it restarts FFmpeg here
	// once the restart under way is done. Starting lower strands nothing:
	// the run covers every segment it was started for.
	case progress.Restarting && s.belowRestartStart(segNum):
		decision.Reason = "below_restart_start"
	// Restarting must be checked before Running: the restart window runs
	// with running=false, and a concurrent segment request must wait out
	// the in-flight restart rather than trigger another one. Dueling
	// restarts keep preempting the segment the player is blocked on,
	// which surfaces as a seek/intro-skip freeze (issue #243).
	case progress.Restarting:
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = false
		decision.Reason = segmentReasonRestarting
	case !progress.Running:
		decision.Reason = "transcode_not_running"
	case segNum < progress.StartSegmentNumber:
		decision.Reason = "before_start_segment"
	case segNum <= progress.ProducedHead:
		decision.Reason = "segment_missing_behind_produced_head"
	case !progress.HasManifest && segNum <= progress.StartSegmentNumber+1:
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = false
		decision.Reason = "startup_manifest_not_ready"
	case segNum > progress.ProducedHead+maxSequentialMissingSegments && s.prefetchWaits(segNum, progress, now):
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = false
		decision.Reason = "parallel_prefetch"
	case !progress.HasManifest:
		decision.Reason = "startup_request_beyond_window"
	case segNum > progress.ProducedHead+maxSequentialMissingSegments:
		decision.Reason = "request_beyond_produced_window"
	case producedOutputStale(progress, now) && !s.waitForSlowEncoder(segNum, progress, now):
		decision.Reason = "produced_output_stale"
	default:
		decision.Wait = true
		decision.WaitTimeout = activeSegmentWait
		decision.RestartOnTimeout = false
		decision.Reason = "near_produced_head"
	}

	return decision
}

// learnStreamEndLocked records the media's last segment after the FFmpeg run
// with options opts, started at startedAt, read its input to the end;
// inherited is the playlist an earlier run left when it started. Only an
// encoded transcode learns it: its synthetic playlist lists segments to the
// stored duration, which can outlast every stream, while copy-video serves
// FFmpeg's own playlist and a seek there re-cuts the segments at other
// keyframes.
//
// A run whose own playlist lists a segment with media sets the end to the last
// such segment, and the media ends where the run started (its seek) plus the
// length of what it wrote; a seek need not fall on a segment boundary. A run
// that wrote no media started past the end: FFmpeg then writes no playlist, or
// one listing a single empty segment (EXTINF 0, no bytes). The end lies before
// its first segment; such a run only ever lowers a known end, and one that
// started at segment 0 shows nothing about the media. Output the session
// cannot read teaches nothing. Must hold s.mu.
func (s *TranscodeSession) learnStreamEndLocked(opts TranscodeOpts, inherited os.FileInfo, startedAt time.Time) {
	if strings.EqualFold(opts.TargetCodecVideo, "copy") || s.copyPlan != nil ||
		!CanGenerateSyntheticManifest(opts.TotalDuration, opts.SegmentDuration) {
		return
	}
	manifest, _, err := readManifestFile(filepath.Join(s.outputDir, "stream.m3u8"), inherited)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.learnEndBeforeLocked(opts)
		}
		return
	}
	timeline, err := parseManifestTimeline(manifest)
	if err != nil {
		return
	}
	for i := len(timeline.entries) - 1; i >= 0; i-- {
		entry := timeline.entries[i]
		if entry.duration <= 0 {
			continue
		}
		info, err := os.Stat(filepath.Join(s.outputDir, segmentFilename(entry.number, opts)))
		if err != nil {
			return
		}
		if info.Size() <= 0 {
			continue
		}
		written := 0.0
		for _, e := range timeline.entries[:i+1] {
			written += e.duration
		}
		s.streamEnd = learnedStreamEnd{
			known:          true,
			segment:        entry.number,
			seconds:        max(opts.SeekSeconds, 0) + written,
			plannedSeconds: opts.TotalDuration,
			readSince:      startedAt,
			audioTrack:     opts.AudioTrackIndex,
		}
		return
	}
	s.learnEndBeforeLocked(opts)
}

// learnEndBeforeLocked records that the media ends before the first segment
// of the run with options opts, which wrote no media. Must hold s.mu.
func (s *TranscodeSession) learnEndBeforeLocked(opts TranscodeOpts) {
	if opts.StartSegmentNumber <= 0 {
		return
	}
	bound := opts.StartSegmentNumber - 1
	if current := s.streamEnd; current.known && current.audioTrack == opts.AudioTrackIndex && current.segment <= bound {
		return
	}
	s.streamEnd = learnedStreamEnd{known: true, segment: bound, audioTrack: opts.AudioTrackIndex}
}

// pastEndOfStream reports whether segNum lies after the media's last
// segment for the selected audio track.
func (s *TranscodeSession) pastEndOfStream(segNum int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := s.streamEnd
	return end.known && end.audioTrack == s.opts.AudioTrackIndex && segNum > end.segment
}

// LearnedStreamEnd returns where the media ends, when a run of this session
// wrote its last segment, with the stored duration that run was planned with
// and when it started.
func (s *TranscodeSession) LearnedStreamEnd() (StreamEnd, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	end := s.streamEnd
	return StreamEnd{Seconds: end.seconds, PlannedSeconds: end.plannedSeconds, ReadSince: end.readSince}, end.known && end.seconds > 0
}

// GenerateFullManifest builds a complete VOD-style HLS manifest that lists
// every segment for the full media duration, matching Jellyfin's approach.
// The player can seek to any position immediately; the backend produces
// segments on demand when they are requested via HandleGetTranscodeSegment.
//
// segPrefix is prepended to each segment filename (e.g. "segment/") and
// rawQuery is appended as a query string (e.g. auth tokens). One that would
// make the playlist larger than maxManifestBytes is ErrManifestQueryTooLong.
func (s *TranscodeSession) GenerateFullManifest(segPrefix, rawQuery string) ([]byte, error) {
	segExt := hlsSegmentExtension(s.Opts())
	return s.generateSyntheticPlaylist(segPrefix, rawQuery, "seg_", segExt, segExt == ".m4s")
}

// syntheticSegmentCount is the number of fixed-duration segments the
// synthetic playlist lists for the media.
func syntheticSegmentCount(totalDuration float64, segmentDuration int) int {
	if segmentDuration <= 0 {
		segmentDuration = defaultSegmentDuration
	}
	if totalDuration <= 0 {
		totalDuration = float64(segmentDuration) // fallback: single segment
	}
	return max(1, int(math.Ceil(totalDuration/float64(segmentDuration))))
}

// generateSyntheticPlaylist lists every fixed-duration segment of the media
// under namePrefix%05d+ext. The video playlist and the subtitle rendition
// playlist share it, so both carry exactly the same segment timeline.
func (s *TranscodeSession) generateSyntheticPlaylist(segPrefix, rawQuery, namePrefix, segExt string, initMap bool) ([]byte, error) {
	opts := s.Opts()
	totalDur := opts.TotalDuration
	segDur := opts.SegmentDuration
	if segDur <= 0 {
		segDur = defaultSegmentDuration
	}
	if totalDur <= 0 {
		totalDur = float64(segDur) // fallback: single segment
	}
	segCount := syntheticSegmentCount(totalDur, segDur)

	queryDefinition, suffix, queryVersion, err := syntheticManifestQuery(segCount, rawQuery, opts.HLSVariableSubstitution)
	if err != nil {
		return nil, err
	}

	hlsVersion := 3
	if initMap {
		hlsVersion = 7
	}
	if queryVersion > hlsVersion {
		hlsVersion = queryVersion
	}

	var buf bytes.Buffer
	buf.Grow(segCount * (manifestSegmentBytes + len(suffix)))
	buf.WriteString("#EXTM3U\n")
	buf.WriteString(fmt.Sprintf("#EXT-X-VERSION:%d\n", hlsVersion))
	buf.WriteString(queryDefinition)
	buf.WriteString(fmt.Sprintf("#EXT-X-TARGETDURATION:%d\n", segDur))
	buf.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n")
	buf.WriteString("#EXT-X-PLAYLIST-TYPE:VOD\n")

	if initMap {
		buf.WriteString(fmt.Sprintf("#EXT-X-MAP:URI=\"%sinit.mp4%s\"\n", segPrefix, suffix))
	}

	for i := range segCount {
		dur := float64(segDur)
		if i == segCount-1 {
			// Last segment covers the remainder.
			dur = totalDur - float64(i)*float64(segDur)
			if dur <= 0 {
				dur = float64(segDur)
			}
		}
		buf.WriteString(fmt.Sprintf("#EXTINF:%.6f,\n", dur))
		fmt.Fprintf(&buf, "%s%s%05d%s%s\n", segPrefix, namePrefix, i, segExt, suffix)
	}

	buf.WriteString("#EXT-X-ENDLIST\n")
	return buf.Bytes(), nil
}

// GetSegment returns the file path of a named segment if it exists.
func (s *TranscodeSession) GetSegment(name string) (string, error) {
	// Sanitize the name to prevent directory traversal.
	clean := filepath.Base(name)
	s.mu.Lock()
	blocked := s.staleCleanupPending && clean != hlsInitSegmentName
	s.mu.Unlock()
	if blocked {
		return "", ErrSegmentNotFound
	}
	segPath := filepath.Join(s.outputDir, clean)

	info, err := os.Stat(segPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", ErrSegmentNotFound
		}
		return "", fmt.Errorf("stat segment: %w", err)
	}
	if info.Size() <= 0 {
		// ffmpeg can create init.mp4 before it has written any bytes. Treat
		// zero-byte files as not-ready so callers fall back to WaitForSegment.
		return "", ErrSegmentNotFound
	}
	return segPath, nil
}

// SegmentLease binds an opened segment descriptor to the FFmpeg generation it
// came from. Keeping the descriptor open makes it a filesystem-backed lease: a
// concurrent prune may unlink the directory entry, but the response can still
// read the complete file on POSIX filesystems.
type SegmentLease struct {
	File            *os.File
	Info            os.FileInfo
	Generation      uint64
	GenerationToken string
}

// Close releases the opened segment descriptor.
func (l *SegmentLease) Close() error {
	return l.File.Close()
}

// OpenSegment opens a completed segment for serving and captures its FFmpeg
// generation atomically with the open.
//
// name must be a single file name inside the output directory. The open goes
// through os.Root, so a symlink in the directory cannot lead outside it: the
// subtitle filter alias points at the source media and must never be served as
// a segment.
func (s *TranscodeSession) OpenSegment(name string) (*SegmentLease, error) {
	lease, dv81, sessionID, err := s.openSegment(name)
	if err != nil || !dv81 {
		return lease, err
	}
	if err := s.convertDV81(name, lease, sessionID); err != nil {
		_ = lease.Close()
		return nil, err
	}
	return lease, nil
}

// openSegment is OpenSegment under s.mu. dv81 reports a
// DV7ToDV81BitstreamFilter session, whose file OpenSegment converts next;
// sessionID is read here because a restart replaces s.opts under s.mu.
func (s *TranscodeSession) openSegment(name string) (lease *SegmentLease, dv81 bool, sessionID string, err error) {
	if !servableSegmentName(name) {
		return nil, false, "", ErrSegmentNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restarting != nil || (s.staleCleanupPending && name != hlsInitSegmentName) {
		return nil, false, "", ErrSegmentNotFound
	}

	root, err := os.OpenRoot(s.outputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, "", ErrSegmentNotFound
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, false, "", fmt.Errorf("%w: open segment directory: %w", ErrSegmentDirUnavailable, err)
		}
		return nil, false, "", fmt.Errorf("open segment directory: %w", err)
	}
	// Files opened through a Root hold their own descriptor and stay valid
	// after the Root closes.
	defer func() { _ = root.Close() }()
	// A DV7ToDV81BitstreamFilter session rewrites the leased file itself, so
	// a restart that replaces the name meanwhile cannot split what is
	// converted from what is served.
	flag := os.O_RDONLY
	if s.opts.VideoBitstreamFilter == DV7ToDV81BitstreamFilter {
		flag = os.O_RDWR
	}
	segment, err := root.OpenFile(name, flag, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, "", ErrSegmentNotFound
		}
		return nil, false, "", fmt.Errorf("open segment: %w", err)
	}
	info, err := segment.Stat()
	if err != nil {
		_ = segment.Close()
		return nil, false, "", fmt.Errorf("stat segment: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		_ = segment.Close()
		return nil, false, "", ErrSegmentNotFound
	}
	if s.segmentIncarnation == "" {
		s.segmentIncarnation = uuid.NewString()
	}
	return &SegmentLease{
		File:            segment,
		Info:            info,
		Generation:      s.segmentGeneration,
		GenerationToken: s.segmentGenerationTokenLocked(),
	}, s.opts.VideoBitstreamFilter == DV7ToDV81BitstreamFilter, s.opts.SessionID, nil
}

// forgetDV81Conversion drops a removed media file's conversion entry, so a
// file written again under its name in the same generation, as a planned
// session's assembler can, is converted again when served.
func (s *TranscodeSession) forgetDV81Conversion(name string) {
	s.dv81Mu.Lock()
	defer s.dv81Mu.Unlock()
	delete(s.dv81Converted, name)
}

// convertDV81 rewrites a served file of a DV7ToDV81BitstreamFilter session
// in place before it is handed out: init.mp4's DOVI record, or a media
// segment's RPUs. dv81Mu serializes it, so no request sees a file mid-rewrite,
// without holding s.mu over the file I/O. It fails closed: a segment it cannot
// convert is not served under the plan's Dolby Vision 8.1 claim, so the client
// replans onto the next recipe. An init.mp4 that does not parse yet reads as
// not ready, like an empty one; one that parses but cannot carry 8.1 fails.
func (s *TranscodeSession) convertDV81(name string, lease *SegmentLease, sessionID string) error {
	s.dv81Mu.Lock()
	defer s.dv81Mu.Unlock()
	if name != hlsInitSegmentName && (!strings.HasSuffix(name, ".m4s") || s.dv81Converted[name] == lease.Generation+1) {
		return nil
	}
	// init.mp4 is converted only through its own lease. A media segment needs
	// just its track id and NAL length size: from the init already served, or
	// else read from the current init.mp4 without writing to it, which FFmpeg
	// may be rewriting after a restart.
	track := s.dv81Track
	if name == hlsInitSegmentName || track.NALLength == 0 {
		initTrack, err := s.dv81InitTrack(name, lease)
		switch {
		case errors.Is(err, dovirpu.ErrUnsupportedInit):
			slog.Error("playback: dolby vision 8.1 init segment cannot be converted", "session", sessionID, "error", err)
			return fmt.Errorf("convert init segment to dolby vision 8.1: %w", err)
		case err != nil:
			slog.Warn("playback: dolby vision 8.1 init segment not convertible yet", "session", sessionID, "error", err)
			return ErrSegmentNotFound
		}
		track, s.dv81Track = initTrack, initTrack
	}
	if name == hlsInitSegmentName {
		return nil
	}
	// A segment that cannot be converted, including one where no RPU
	// converted (dovirpu.ErrNoRPUConverted), is left unchanged and fails
	// every request.
	stats, err := dovirpu.ConvertSegmentFile(lease.File, track)
	if err != nil {
		slog.Error("playback: dolby vision 8.1 segment conversion failed", "session", sessionID, "segment", name, "error", err)
		return fmt.Errorf("convert segment to dolby vision 8.1: %w", err)
	}
	if stats.Dropped > 0 {
		slog.Warn("playback: dolby vision 8.1 RPUs left as HDR10", "session", sessionID, "segment", name,
			"dropped", stats.Dropped, "converted", stats.Converted)
	}
	if s.dv81Converted == nil {
		s.dv81Converted = make(map[string]uint64)
	}
	// Stored as generation+1 so the zero value means "never converted".
	s.dv81Converted[name] = lease.Generation + 1
	return nil
}

// dv81InitTrack converts the leased init.mp4 in place and returns its video
// track. For a media segment it reads the current init.mp4 read-only.
func (s *TranscodeSession) dv81InitTrack(name string, lease *SegmentLease) (dovirpu.Track, error) {
	if name == hlsInitSegmentName {
		return dovirpu.ConvertInitFile(lease.File)
	}
	root, err := os.OpenRoot(s.outputDir)
	if err != nil {
		return dovirpu.Track{}, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(hlsInitSegmentName)
	if err != nil {
		return dovirpu.Track{}, err
	}
	defer func() { _ = f.Close() }()
	return dovirpu.InitTrack(f)
}

// servableSegmentName reports whether name is a plain file name the segment
// route may open: local, a single path element, and not the subtitle filter
// alias.
func servableSegmentName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "." &&
		name != subtitleFilterAliasName
}

// Close terminates the ffmpeg process and removes the temporary output directory.
func (s *TranscodeSession) Close() error {
	return s.shutdown(true)
}

// CloseProcess terminates the ffmpeg process but leaves the output directory in
// place. It is used when another session owns the same output directory (e.g. a
// concurrent reconstruct race loser): tearing down this duplicate must not wipe
// the segments and init.mp4 the winning session is actively serving.
func (s *TranscodeSession) CloseProcess() error {
	return s.shutdown(false)
}

// shutdown kills the ffmpeg process and, when removeOutput is true, removes the
// temporary output directory.
func (s *TranscodeSession) shutdown(removeOutput bool) error {
	// Closing is terminal: a restart that has not published its generation
	// yet publishes none. A restart in flight swaps the generation's cancel
	// and done, so wait for it before reading them.
	s.mu.Lock()
	s.closing = true
	flight := s.restarting
	s.mu.Unlock()
	s.StopThrottler()
	if flight != nil {
		<-flight.done
	}
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()

	// Cancel the context to kill the process.
	if cancel != nil {
		cancel()
	}

	// Wait for the monitor goroutine to finish reaping the process.
	// This avoids a deadlock: the goroutine needs s.mu to mark running=false,
	// so we must not hold s.mu while waiting.
	// done is nil when no process was started (e.g. test-only sessions).
	if done != nil {
		<-done
	}

	if removeOutput {
		// A span record write still in flight (an origin probe can outlive
		// the request) must finish before the directory goes away.
		s.subtitleRecordMu.Lock()
		defer s.subtitleRecordMu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.running = false
	s.segmentGeneration++
	s.segmentPruneRunning = false

	// Clean up temporary directory.
	if removeOutput && s.outputDir != "" {
		s.outputRemoved = true
		if err := os.RemoveAll(s.outputDir); err != nil {
			return fmt.Errorf("remove output dir: %w", err)
		}
	}
	return nil
}

// Done returns a channel that closes when the current ffmpeg process exits.
func (s *TranscodeSession) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// IsRunning reports whether the ffmpeg process is still running.
func (s *TranscodeSession) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// WaitError returns the error from the last ffmpeg process exit, or nil if
// the process exited cleanly. A nil return means all output was written
// successfully and segments should remain servable.
func (s *TranscodeSession) WaitError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waitErr
}

// SegmentAt returns the segment that holds positionSeconds of the stream: the
// planned segment for a keyframe-planned session, whose segments vary in
// length, else the fixed-length one.
func (s *TranscodeSession) SegmentAt(positionSeconds float64) int {
	if positionSeconds <= 0 {
		return 0
	}
	if s.copyPlan != nil {
		// A resume's plan starts at its origin, not at the source's start.
		if s.copyPlan.resumes() {
			positionSeconds = max(positionSeconds-s.planStreamOrigin, 0)
		}
		return s.copyPlan.segmentAt(positionSeconds)
	}
	if d := s.Opts().SegmentDuration; d > 0 {
		return int(positionSeconds / float64(d))
	}
	return 0
}

// Opts returns the TranscodeOpts used to create this session (for testing).
func (s *TranscodeSession) Opts() TranscodeOpts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opts
}

// RecipeOpts returns the opts to persist for rebuilding the session. A
// keyframe-planned session's timeline is its plan, wherever a restart has
// moved the current run, so its recipe starts where its first run did: from
// the beginning, or at a resume's origin. The rebuild plans the same segments
// again, and a segment request restarts FFmpeg at the player's position.
// Once a run has set the plan's timeline, the recipe carries it too, so a
// rebuild without this directory's plan record lines its segments up with
// the ones the player has.
func (s *TranscodeSession) RecipeOpts() TranscodeOpts {
	// The assembler has its own lock; read it outside s.mu.
	timeline := s.KeyframePlanTimeline()
	s.mu.Lock()
	defer s.mu.Unlock()
	opts := s.opts
	if s.copyPlan != nil {
		opts.SeekSeconds, opts.StartSegmentNumber = s.planResumeSeconds, 0
		opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = s.planStreamOrigin, s.planSeekAnchorResolved
		if timeline != nil {
			opts.KeyframePlanTimeline = timeline
		}
	}
	return opts
}

// SetAudioTrackIndex updates the audio track index in the session's opts.
// Must be called before Restart() to take effect on the new ffmpeg process.
func (s *TranscodeSession) SetAudioTrackIndex(index int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.AudioTrackIndex = index
}

// SetRequireAudioTrack updates whether ffmpeg must fail rather than drop the
// selected audio track. Must be called before Restart() to take effect.
func (s *TranscodeSession) SetRequireAudioTrack(required bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.RequireAudioTrack = required
}

// SetSourceAudioChannels updates the selected source track's channel count in
// the session's opts. Must be called before Restart() so the rebuilt ffmpeg
// command applies (or removes) the stereo-downmix loudness filter.
func (s *TranscodeSession) SetSourceAudioChannels(channels int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.SourceAudioChannels = channels
}

// cleanStaleSegmentsErr removes segment files at or after startSegment and the
// old manifest so a restarted or reconstructed FFmpeg process writes clean
// output, returning the first directory-read or removal error (ignoring
// already-absent entries). Entries whose removal fails stay in s.segmentRecipes
// so subsequent restarts retain their originating recipe history.
// The init.mp4 is preserved — its codec configuration is derived from the
// source file and is identical across restarts.
func (s *TranscodeSession) cleanStaleSegmentsErr(startSegment int) error {
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read transcode output directory: %w", err)
	}
	var firstErr error
	for _, entry := range entries {
		name := entry.Name()
		if name == "stream.m3u8" {
			if rmErr := os.Remove(filepath.Join(s.outputDir, name)); rmErr != nil && !os.IsNotExist(rmErr) && firstErr == nil {
				firstErr = fmt.Errorf("remove stale manifest %s: %w", name, rmErr)
			}
			continue
		}
		if name == hlsInitSegmentName {
			continue
		}
		segNum, parseErr := ParseSegmentNumber(name)
		if parseErr != nil {
			continue
		}
		if segNum >= startSegment {
			if rmErr := os.Remove(filepath.Join(s.outputDir, name)); rmErr != nil && !os.IsNotExist(rmErr) {
				if firstErr == nil {
					firstErr = fmt.Errorf("remove stale segment %s: %w", name, rmErr)
				}
				continue
			}
			delete(s.segmentRecipes, segNum)
		}
	}
	return firstErr
}

// emittedStreamRecipe captures the opts fields that decide what bytes ffmpeg
// writes into the output directory. Two generations that agree on all of them
// emit interchangeable segments, so the older ones stay reusable for a backward
// seek; any difference makes the older segments wrong-generation media and
// their manifest a description of a stream that no longer exists.
type emittedStreamRecipe struct {
	videoCodec            string
	bitstreamFilter       string
	videoToolboxSARBSF    string
	videoToolboxOutW      int
	videoToolboxOutH      int
	videoToolboxOrient    vtSourceOrientation
	videoToolboxUncertain bool
	toneMapMode           tonemap.Mode
	toneMapFilter         string
	hwAccel               string
	softwareEncode        bool
	nvdecHigh10           bool
}

func (r emittedStreamRecipe) compatibleWith(other emittedStreamRecipe) bool {
	if r.videoToolboxUncertain || other.videoToolboxUncertain {
		return false
	}
	return r == other
}

func emittedRecipeOf(opts TranscodeOpts) emittedStreamRecipe {
	vtOutW, vtOutH, vtSARBSF, vtOrient, vtUncertain := videoToolboxEmittedGeometry(opts)
	return emittedStreamRecipe{
		videoCodec:            strings.ToLower(strings.TrimSpace(opts.TargetCodecVideo)),
		bitstreamFilter:       strings.TrimSpace(opts.VideoBitstreamFilter),
		videoToolboxSARBSF:    vtSARBSF,
		videoToolboxOutW:      vtOutW,
		videoToolboxOutH:      vtOutH,
		videoToolboxOrient:    vtOrient,
		videoToolboxUncertain: vtUncertain,
		toneMapMode:           opts.ToneMapMode,
		toneMapFilter:         strings.TrimSpace(opts.ToneMapFilter),
		hwAccel:               strings.ToLower(strings.TrimSpace(opts.HWAccel)),
		softwareEncode:        opts.softwareEncode,
		nvdecHigh10:           opts.nvdecHigh10 != nil,
	}
}

// cleanStaleOutputForRestart removes output the replacement generation must not
// inherit. Old segments are only reusable when their originating recipe is
// compatible with the next generation: a recipe change (copy to an encoded
// target, a tone-map mode or filter switch, a different hardware backend, or a
// VideoToolbox orientation/SAR change) invalidates wrong-generation segments
// and the manifest describing a stream the new process will not produce.
//
// Incompatible encoded segments are invalidated across the entire retained
// range (not just at/after startSegment) so backward seeks or later restarts
// cannot serve stale files written by an earlier generation. Pre-start copy
// segments remain intact across a copy -> encoded switch.
//
// Copy-mode restarts always clean at/after startSegment, recipe change or not:
// a copy generation's segment boundaries follow source keyframes, so a re-seek
// re-cuts the timeline even when the recipe is identical.
//
// It reports whether it cleaned, so callers can log the decision.
func (s *TranscodeSession) cleanStaleOutputForRestart(previous, next TranscodeOpts, startSegment int) bool {
	cleaned, _ := s.cleanStaleOutputForRestartErr(previous, next, startSegment)
	return cleaned
}

func (s *TranscodeSession) cleanStaleOutputForRestartErr(previous, next TranscodeOpts, startSegment int) (bool, error) {
	prevRecipe := emittedRecipeOf(previous)
	nextRecipe := emittedRecipeOf(next)

	s.mu.Lock()
	pendingCleanup := s.staleCleanupPending
	s.mu.Unlock()

	hasKnownIncompatible := false
	for segNum, segRecipe := range s.segmentRecipes {
		if !segRecipe.compatibleWith(nextRecipe) && (segNum >= startSegment || segRecipe.videoCodec != "copy") {
			hasKnownIncompatible = true
			break
		}
	}
	needsCleanup := strings.EqualFold(next.TargetCodecVideo, "copy") ||
		!prevRecipe.compatibleWith(nextRecipe) ||
		pendingCleanup ||
		hasKnownIncompatible

	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		if os.IsNotExist(err) {
			clear(s.segmentRecipes)
			s.mu.Lock()
			s.clearStaleCleanupPendingLocked()
			s.mu.Unlock()
			return needsCleanup, nil
		}
		if needsCleanup {
			s.mu.Lock()
			s.markStaleCleanupPendingLocked()
			s.mu.Unlock()
			return false, fmt.Errorf("read transcode output directory: %w", err)
		}
		return false, nil
	}

	if s.segmentRecipes == nil {
		s.segmentRecipes = make(map[int]emittedStreamRecipe)
	}
	present := make(map[int]struct{}, len(entries))
	hasManifest := false
	for _, entry := range entries {
		name := entry.Name()
		if name == "stream.m3u8" {
			hasManifest = true
			continue
		}
		if name == hlsInitSegmentName {
			continue
		}
		segNum, parseErr := ParseSegmentNumber(name)
		if parseErr != nil {
			continue
		}
		present[segNum] = struct{}{}
		if _, known := s.segmentRecipes[segNum]; !known {
			s.segmentRecipes[segNum] = prevRecipe
		}
	}
	for segNum := range s.segmentRecipes {
		if _, ok := present[segNum]; !ok {
			delete(s.segmentRecipes, segNum)
		}
	}

	if strings.EqualFold(next.TargetCodecVideo, "copy") {
		if rmErr := s.cleanStaleSegmentsErr(startSegment); rmErr != nil {
			s.mu.Lock()
			s.markStaleCleanupPendingLocked()
			s.mu.Unlock()
			return false, rmErr
		}
		s.mu.Lock()
		s.clearStaleCleanupPendingLocked()
		s.mu.Unlock()
		return true, nil
	}

	cleaned := false
	var firstErr error
	for _, entry := range entries {
		name := entry.Name()
		if name == "stream.m3u8" || name == hlsInitSegmentName {
			continue
		}
		segNum, parseErr := ParseSegmentNumber(name)
		if parseErr != nil {
			continue
		}
		segRecipe := s.segmentRecipes[segNum]
		if segRecipe.compatibleWith(nextRecipe) {
			continue
		}
		if segNum < startSegment && segRecipe.videoCodec == "copy" {
			continue
		}
		if rmErr := os.Remove(filepath.Join(s.outputDir, name)); rmErr != nil && !os.IsNotExist(rmErr) {
			if firstErr == nil {
				firstErr = fmt.Errorf("remove stale segment %s: %w", name, rmErr)
			}
			// Keep s.segmentRecipes[segNum] until removal actually succeeds.
			continue
		}
		delete(s.segmentRecipes, segNum)
		cleaned = true
	}

	if cleaned || firstErr != nil || !prevRecipe.compatibleWith(nextRecipe) || pendingCleanup {
		if hasManifest {
			if rmErr := os.Remove(filepath.Join(s.outputDir, "stream.m3u8")); rmErr != nil && !os.IsNotExist(rmErr) && firstErr == nil {
				firstErr = fmt.Errorf("remove stale manifest stream.m3u8: %w", rmErr)
			}
		}
	}
	if firstErr != nil {
		s.mu.Lock()
		s.markStaleCleanupPendingLocked()
		s.mu.Unlock()
		return false, firstErr
	}
	if pendingCleanup {
		s.mu.Lock()
		s.clearStaleCleanupPendingLocked()
		s.mu.Unlock()
	}
	return cleaned || !prevRecipe.compatibleWith(nextRecipe) || pendingCleanup, nil
}

// cleanSegmentsForAudioSwitch removes the manifest and every segment when next
// emits another audio recipe than the segments on disk, and reports whether it
// did. Segments before the restart point go too: a backward seek would replay
// the old track, and recovery can encode any of them again. A copy session
// can't always do that, since its recovery needs FFmpeg's playlist to list the
// segment, so it keeps them (see cleanStaleOutputForRestart).
//
// The recipe is only advanced after cleanup succeeds, so a failed cleanup keeps
// retrying until stale audio-track segments are actually removed.
func (s *TranscodeSession) cleanSegmentsForAudioSwitch(next TranscodeOpts) (bool, error) {
	previous, current := s.segmentAudioRecipe, audioRecipeKey(next)
	if previous == "" || previous == current || strings.EqualFold(next.TargetCodecVideo, "copy") {
		s.segmentAudioRecipe = current
		return false, nil
	}
	if err := s.cleanStaleSegmentsErr(0); err != nil {
		s.mu.Lock()
		s.markStaleCleanupPendingLocked()
		s.mu.Unlock()
		return false, err
	}
	s.segmentAudioRecipe = current
	s.mu.Lock()
	s.clearStaleCleanupPendingLocked()
	s.mu.Unlock()
	return true, nil
}

// pendingCleanupMaxAge bounds how long a stopped session with a pending
// stale-output cleanup failure stays registered if its playback session is
// never explicitly closed or expired.
var pendingCleanupMaxAge = NoProgressSessionGrace

func (s *TranscodeSession) markStaleCleanupPendingLocked() {
	s.staleCleanupPending = true
	if s.pendingCleanupSince.IsZero() {
		s.pendingCleanupSince = time.Now()
	}
}

func (s *TranscodeSession) clearStaleCleanupPendingLocked() {
	s.staleCleanupPending = false
	s.pendingCleanupSince = time.Time{}
	s.pendingCleanupTarget = nil
}

func (s *TranscodeSession) pendingCleanupExpired(now time.Time, maxAge time.Duration) bool {
	if s == nil || maxAge <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.staleCleanupPending && !s.running && s.restarting == nil && !s.closing &&
		!s.pendingCleanupSince.IsZero() && !s.pendingCleanupSince.Add(maxAge).After(now)
}

// NeedsCleanupRecovery reports whether this session is stopped with a pending
// stale-output cleanup failure that a lifecycle-locked restart can retry.
func (s *TranscodeSession) NeedsCleanupRecovery() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.staleCleanupPending && !s.running && s.restarting == nil && !s.closing
}

// RecoverPendingCleanup retries the failed restart whose stale-output cleanup
// was blocked, using the previously requested target position (or the current
// session start position when unset). Callers hold the per-session lifecycle
// lock around this call. Check cancellation before committing to the restart.
// Once started, the shared restart outlives the request and its deadline.
func (s *TranscodeSession) RecoverPendingCleanup(ctx context.Context) error {
	_, _, err := s.recoverPendingCleanup(ctx)
	return err
}

// recoverPendingCleanup returns the saved target when it takes the restart.
// The caller holds the lifecycle lock, just as for an ordinary seek.
func (s *TranscodeSession) recoverPendingCleanup(ctx context.Context) (SegmentRecoveryTarget, bool, error) {
	if s == nil {
		return SegmentRecoveryTarget{}, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return SegmentRecoveryTarget{}, false, err
	}
	if !s.staleCleanupPending || s.running || s.restarting != nil || s.closing {
		s.mu.Unlock()
		return SegmentRecoveryTarget{}, false, nil
	}
	target := SegmentRecoveryTarget{
		SeekSeconds:            s.opts.SeekSeconds,
		StartSegmentNumber:     s.opts.StartSegmentNumber,
		StreamOriginSeconds:    s.opts.StreamOriginSeconds,
		CopySeekAnchorResolved: s.opts.CopySeekAnchorResolved,
	}
	if s.pendingCleanupTarget != nil {
		target = *s.pendingCleanupTarget
	}
	s.mu.Unlock()
	err := s.restart(context.WithoutCancel(ctx), target.SeekSeconds, target.StartSegmentNumber, target.StreamOriginSeconds, target.CopySeekAnchorResolved)
	return target, true, err
}

// Restart kills the current ffmpeg process and starts a new one seeking to
// the given position. startSegment sets -hls_segment_start_number so that
// output filenames align with the expected segment numbering. Existing segment
// files are preserved so backward seeks can reuse them, but only while the
// replacement generation emits the same recipe; copy-mode restarts and
// recipe-changing restarts clean the manifest and the segments at or after the
// restart point (see cleanStaleOutputForRestart), and an encoded session's
// audio switch cleans every segment (see cleanSegmentsForAudioSwitch).
func (s *TranscodeSession) Restart(ctx context.Context, seekSeconds float64, startSegment int) error {
	return s.restart(ctx, seekSeconds, startSegment, 0, false)
}

// RestartWithCopySeekAnchor restarts a copy-video stream with the keyframe
// origin resolved for this specific seek. Keeping this metadata explicit
// prevents a prior seek's origin from being reused after an audio switch.
func (s *TranscodeSession) RestartWithCopySeekAnchor(
	ctx context.Context,
	seekSeconds float64,
	startSegment int,
	streamOriginSeconds float64,
) error {
	return s.restart(ctx, seekSeconds, startSegment, streamOriginSeconds, true)
}

// RestartSegment resolves and applies one missing-segment recovery as a single
// operation. Callers hold their session lifecycle lock around this method so
// the manifest used for copy-anchor mapping cannot be replaced by another
// restart before the resolved numbering is applied.
func (s *TranscodeSession) RestartSegment(ctx context.Context, segNum int) (SegmentRecoveryTarget, bool, error) {
	return s.RestartSegmentSince(ctx, segNum, time.Time{})
}

// RestartSegmentSince is RestartSegment for a request that decided to restart
// while the FFmpeg started at seenGeneration (its decision's
// Progress.GenerationStartedAt) was running. If another restart has replaced
// that FFmpeg since, and the new one already has the segment or is about to
// write it, the request waits for it instead of replacing that run: two
// requests for nearby segments far ahead must not restart one after the
// other, each discarding the other's run. A zero seenGeneration restarts
// unless a planned session already has the segment assembled on disk.
//
// An encoded session restarts at the lowest segment of the run of requests
// waiting just below segNum (see lowestWaitingSegment), so the new FFmpeg
// writes those too.
func (s *TranscodeSession) RestartSegmentSince(ctx context.Context, segNum int, seenGeneration time.Time) (SegmentRecoveryTarget, bool, error) {
	// A request can wait on the lifecycle lock behind another restart, and a
	// player that seeks again abandons it. Restarting for it would move FFmpeg
	// to a position nobody wants and delay the restart the player now waits
	// on. Once started, a restart runs to completion (see restart).
	if err := ctx.Err(); err != nil {
		return SegmentRecoveryTarget{}, false, err
	}
	// The restart this request waited behind may have found the end: a
	// restart past it writes nothing.
	if s.pastEndOfStream(segNum) {
		return SegmentRecoveryTarget{}, false, pastEndOfStreamError(segNum)
	}
	copyVideo := s.IsCopyVideo()
	if s.copyPlan == nil && !seenGeneration.IsZero() && s.runCoversSince(segNum, seenGeneration) {
		return SegmentRecoveryTarget{StartSegmentNumber: segNum, Joined: true}, true, nil
	}
	restartAt := segNum
	if !copyVideo {
		restartAt = s.lowestWaitingSegment(segNum)
	}
	target, ok, err := s.ResolveSegmentRecoveryTarget(ctx, restartAt)
	if !ok && copyVideo && s.copyPlan == nil && (err == nil || errors.Is(err, errManifestTimelineRead)) {
		// A surviving playlist can still place a newer seek. If cleanup
		// left it missing or unreadable, retry the saved seek. Keep the
		// original read error when there is no pending cleanup.
		if saved, retried, retryErr := s.recoverPendingCleanup(ctx); retried || retryErr != nil {
			return saved, retried, retryErr
		}
	}
	if err != nil || !ok {
		return SegmentRecoveryTarget{}, ok, err
	}
	if !seenGeneration.IsZero() && s.plannedRunCoversSince(segNum, seenGeneration) {
		return target, true, nil
	}
	if s.copyGroups != nil && s.copyGroups.segmentOnDisk(segNum) {
		// Assembled while this request waited to restart: the FFmpeg that
		// wrote it is the one a restart would replace.
		return target, true, nil
	}
	// The restart reset the request frontier to the requests waiting on its
	// run; this request is the new run's.
	defer s.noteSegmentRequest(segNum)

	if target.CopySeekAnchorResolved {
		err = s.RestartWithCopySeekAnchor(
			ctx,
			target.SeekSeconds,
			target.StartSegmentNumber,
			target.StreamOriginSeconds,
		)
	} else {
		err = s.Restart(ctx, target.SeekSeconds, target.StartSegmentNumber)
	}
	return target, true, err
}

// errSessionClosing is a restart of a session whose Close has begun. It is
// ErrSessionSuperseded to callers: the handle is no longer the live session.
var errSessionClosing = fmt.Errorf("%w: the session is closing", ErrSessionSuperseded)

// restartFlight carries the outcome of an in-flight restart so a concurrent
// caller waits for it and receives the result instead of assuming success and
// falling through to a stream the failed restart never produced.
type restartFlight struct {
	done chan struct{}
	err  error
	// startSegment is the first segment the replacement FFmpeg writes.
	startSegment int
}

// ffmpegFilterSetupFailure is the line FFmpeg prints when it cannot configure
// a filter graph. Silo runs FFmpeg at -loglevel error, so FFmpeg's reason for
// rebuilding a graph mid-stream (an info line) is never captured; this is.
const ffmpegFilterSetupFailure = "Error reinitializing filters!"

// gpuDecodeFailedFilterSetupLocked reports whether the last generation decoded
// on an Intel GPU and exited by itself because FFmpeg could not configure its
// filter graph. That is how a QSV or VAAPI transcode dies when the VAAPI
// decoder replaces its frames context mid-stream: the rebuilt graph cannot
// feed hardware frames to the encoder that is already open, and it fails at
// the same frame on every restart. CPU-decoded frames reach the same graph
// through an upload, so the restart takes that route once. The same goes for
// a generation stopped at FFmpeg's AV1 decoder rejection
// (ffmpegAV1HardwareDecodeUnavailable): the same command would be stopped
// again. The caller holds s.mu.
//
// The line also follows unrelated graph failures. Those sessions were failing
// anyway and lose only GPU decode. NVENC is left out: with CPU decode an
// explicit NVENC setting encodes on libx264.
func (s *TranscodeSession) gpuDecodeFailedFilterSetupLocked() bool {
	if s.running || s.waitErr == nil || s.stderr == nil || s.opts.SoftwareVideoDecode || s.opts.gpuDecodeFailed {
		return false
	}
	if s.opts.HWAccel != transcodeHWQSV && s.opts.HWAccel != transcodeHWVAAPI {
		return false
	}
	stderr := s.stderr.String()
	// A failed subtitle transfer can also trigger a generic graph error.
	// Keep the decoder when changing the compositor can fix the failure.
	return strings.Contains(stderr, ffmpegAV1HardwareDecodeUnavailable) ||
		(strings.Contains(stderr, ffmpegFilterSetupFailure) && !gpuCompositeFailure(s.opts, stderr))
}

// gpuCompositeFailedLocked reports a GPU subtitle failure. A restart can
// composite on the CPU and retain hardware decode and encode. The caller
// holds s.mu.
func (s *TranscodeSession) gpuCompositeFailedLocked() bool {
	if s.running || s.waitErr == nil || s.stderr == nil {
		return false
	}
	return gpuCompositeFailure(s.opts, s.stderr.String())
}

func (s *TranscodeSession) gpuSubtitleScaleFailedLocked() bool {
	return !s.running && s.waitErr != nil && s.stderr != nil && gpuSubtitleScaleFailure(s.opts, s.stderr.String())
}

// crashState reports, in one read, whether FFmpeg exited with an error and has
// not been restarted, and whether the next restart can recover by changing
// the decoder, subtitle compositor or scaler. A session stopped with a pending
// stale-output cleanup failure is not a crashed encode: keeping it registered
// preserves its pending restart target until a retry cleans up or the session
// expires.
func (s *TranscodeSession) crashState() (crashed, restartsOnCPU bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running || s.waitErr == nil || s.staleCleanupPending || errors.Is(s.waitErr, ErrTranscodeCleanupFailed) {
		return false, false
	}
	return true, s.gpuDecodeFailedFilterSetupLocked() || s.gpuCompositeFailedLocked() || s.gpuSubtitleScaleFailedLocked()
}

// restartToneMapValidationTimeout bounds the tone-map source recheck on a
// restart. It is deliberately shorter than the caller's post-restart segment
// wait (30s) so a slow validation cannot consume the entire recovery window.
var restartToneMapValidationTimeout = 20 * time.Second

// restartHookTimeout bounds a restart hook. A restart runs under the session
// lifecycle lock, and a stop takes that lock before it closes the session, so
// the close that cancels the hook's FFmpeg context cannot reach a hook that
// waits on it, as the throttler's settings read does when the database stalls.
var restartHookTimeout = 5 * time.Second

func (s *TranscodeSession) restart(
	ctx context.Context,
	seekSeconds float64,
	startSegment int,
	streamOriginSeconds float64,
	copySeekAnchorResolved bool,
) error {
	s.mu.Lock()
	// Single-flight: a second caller arriving while a restart is in
	// progress must not kill the process the first restart just started.
	// It waits for the in-flight restart's outcome and returns it, so a
	// failed validation is never reported as a successful restart.
	if s.restarting != nil {
		flight := s.restarting
		s.mu.Unlock()
		<-flight.done
		return flight.err
	}
	if s.closing {
		s.mu.Unlock()
		return errSessionClosing
	}
	flight := &restartFlight{done: make(chan struct{}), startSegment: startSegment}
	s.restarting = flight
	opts := s.opts
	// The run being replaced used these options. Keep them before the
	// fallbacks below change the recipe opts describes.
	previousOpts := opts
	scaleFailed := s.gpuSubtitleScaleFailedLocked()
	compositeOnCPU := !scaleFailed && s.gpuCompositeFailedLocked()
	decodeOnCPU := !scaleFailed && s.gpuDecodeFailedFilterSetupLocked()
	cancelCurrent := s.cancel
	done := s.done
	s.mu.Unlock()
	if scaleFailed {
		opts.gpuSubtitleScaleFailed = true
	}
	if decodeOnCPU {
		// The same command would fail the same way at the same frame. Decide
		// before the tone-map recheck below, so it validates the route this
		// restart will run.
		opts.gpuDecodeFailed = true
	}
	if compositeOnCPU {
		opts.gpuCompositeFailed = true
	}
	// Validate before stopping a working generation. A planned remux
	// can retain segments from that generation across seeks, so it must
	// never fill a gap with bytes from a replacement file.
	validationCtx, cancelValidation := context.WithTimeout(context.WithoutCancel(ctx), restartToneMapValidationTimeout)
	if s.copyPlan != nil {
		flight.err = s.copyPlan.checkSource(validationCtx, opts.InputPath)
	} else if err := validateToneMapSource(validationCtx, opts); err != nil {
		flight.err = fmt.Errorf("validate tone-map source before restart: %w", err)
	}
	cancelValidation()
	if flight.err != nil {
		s.mu.Lock()
		s.restarting = nil
		s.mu.Unlock()
		close(flight.done)
		return flight.err
	}
	previousThrottleSeconds := s.StopThrottler()
	if s.copyGroups != nil && done != nil {
		// Let the run being replaced set the session's timeline first.
		s.copyGroups.awaitTimeline(ctx, done)
	}

	// Kill current process without removing output directory.
	if cancelCurrent != nil {
		cancelCurrent()
	}
	if done != nil {
		<-done
	}
	s.closeSubtitleSpan()

	// A planned stream restarts at the requested segment: its groups match
	// the plan wherever FFmpeg starts. The seek aims before the segment's
	// first keyframe, so the run covers all of it whatever caller asked.
	requestedSegment := startSegment
	if s.copyPlan != nil {
		startSegment = min(max(startSegment, 0), len(s.copyPlan.durations)-1)
		seekSeconds = s.copyPlan.restartSeekSeconds(startSegment)
		// The plan's timeline doesn't move: a resume's stays at its origin.
		streamOriginSeconds, copySeekAnchorResolved = 0, true
		if s.copyPlan.resumes() {
			streamOriginSeconds = s.planStreamOrigin
		}
	}

	s.mu.Lock()
	if s.closing {
		// Close began while this restart validated or stopped the previous
		// generation: stop before touching the output or starting FFmpeg.
		flight.err = errSessionClosing
		s.restarting = nil
		s.mu.Unlock()
		close(flight.done)
		return flight.err
	}
	s.running = false
	s.waitErr = nil
	if s.stderr != nil {
		s.stderr.Reset()
	}
	s.restartCount++
	s.segmentGeneration++
	generation := s.segmentGeneration
	s.segmentPruneRunning = false
	preStartRangePrunable := opts.SegmentRetentionSeconds > 0 && s.lastPruneFloor < startSegment
	s.lastRequestedSegment = startSegment
	s.lastCompletedSegment = startSegment - 1
	s.unplacedSegmentAt = time.Time{}
	// The new run's first requests are the ones waiting at and just above
	// its start, including those about to join it.
	s.requestFrontier = s.waitingRunEndLocked(startSegment-1, 1)
	if preStartRangePrunable {
		// Every restart preserves files below startSegment. Keep an older prune
		// cursor reachable until replacement downloads age out that range, even
		// when the reported restart position trails the download high-water mark.
		s.pruneBeforeStart = true
	} else {
		s.lastPruneFloor = startSegment - 1
		s.pruneBeforeStart = false
	}
	s.lastPruneHighWater = startSegment - 1
	hwWorkloadDevice := s.hwWorkloadDevice
	s.mu.Unlock()

	opts.vulkanQueue, opts.vulkanQueueRetry = false, false
	opts.SeekSeconds = seekSeconds
	opts.StartSegmentNumber = startSegment
	if strings.EqualFold(opts.TargetCodecVideo, "copy") {
		// A seek restart describes a new emitted timeline. Never retain the
		// previous copy seek's keyframe origin when the caller has not resolved
		// a replacement; falling back to SeekSeconds is conservative and matches
		// the behavior of recipes created before copy anchors were introduced.
		opts.StreamOriginSeconds = streamOriginSeconds
		opts.CopySeekAnchorResolved = copySeekAnchorResolved
	}
	opts.FastStart = false // a seek restart is not a fresh start
	// The first frame cannot establish orientation after a seek.
	opts.resetHigh10NVDEC()
	opts.vtOrientation = vtOrientationUnset
	opts, _ = resolveVideoToolboxSAROrientationContext(context.WithoutCancel(ctx), opts)
	if subtitleRenditionActive(opts) {
		s.mu.Lock()
		opts.subtitleCueFile = subtitleCueFileName(s.subtitleCueBase + s.segmentGeneration)
		s.mu.Unlock()
	}

	// Old segments are only reusable when this generation emits the same recipe
	// as the previous one; otherwise they, and the manifest describing them,
	// have to go before the replacement process starts.
	var cleanErr error
	if s.copyGroups != nil {
		// Segments already assembled belong to the plan, not to a run, so
		// they stay; only the previous run's groups go.
		opts.copyGroupPrefix = s.copyGroups.startRun(startSegment, audioRecipeKey(opts), generation)
	} else if audioCleaned, err := s.cleanSegmentsForAudioSwitch(opts); err != nil {
		cleanErr = err
	} else if audioCleaned {
		log.Printf("playback: cleaned transcode output of the previous audio track before restart at segment %d", startSegment)
	} else if staleCleaned, err := s.cleanStaleOutputForRestartErr(previousOpts, opts, startSegment); err != nil {
		cleanErr = err
	} else if staleCleaned {
		log.Printf("playback: cleaned stale transcode output before restart at segment %d (video %q -> %q)",
			startSegment, previousOpts.TargetCodecVideo, opts.TargetCodecVideo)
	}
	if cleanErr != nil {
		wrapped := fmt.Errorf("%w: %w", ErrTranscodeCleanupFailed, cleanErr)
		s.mu.Lock()
		s.markStaleCleanupPendingLocked()
		s.pendingCleanupTarget = &SegmentRecoveryTarget{
			SeekSeconds:            seekSeconds,
			StartSegmentNumber:     startSegment,
			StreamOriginSeconds:    streamOriginSeconds,
			CopySeekAnchorResolved: copySeekAnchorResolved,
		}
		flight.err = wrapped
		s.restarting = nil
		s.waitErr = wrapped
		s.mu.Unlock()
		close(flight.done)
		return wrapped
	}

	// The previous process released its reservation before closing done. Keep
	// this session on the same concrete GPU while accounting for the replacement
	// process as a new active workload.
	releaseHWDevice := func() {}
	if hwWorkloadDevice != "" {
		releaseHWDevice = reserveConcreteHWDevice(hwWorkloadDevice)
	}

	// Recheck device load after reserving the replacement. Another
	// viewer may have joined or left since the previous generation.
	if opts.HWAccel == transcodeHWQSV {
		if qsvGPUTextSubtitleEligible(opts) {
			opts, _ = resolveGPUTextSubtitleContext(context.WithoutCancel(ctx), opts)
		}
		opts.sdrCaps.qsvDecodeAhead = sdrCapFlag(qsvDecodeAhead(opts, effectiveTargetVideoCodec(opts)))
		opts.sdrCaps.qsvSubtitleScale, opts.sdrCaps.qsvOneThread, opts.sdrCaps.qsvImages = qsvSubtitleScaleCapability(context.WithoutCancel(ctx), ResolveFFmpegPath(opts.FFmpegPath), opts)
	}
	args := buildFFmpegArgs(opts)
	bin := opts.FFmpegPath
	if bin == "" {
		bin = ffmpegBinary()
	}

	log.Printf("playback: ffmpeg restart cmd: %s %s", bin, fspath.RedactRelayed(strings.Join(args, " ")))
	if decodeOnCPU {
		slog.WarnContext(ctx, "transcode failed on GPU decoding; restarting with CPU decoding",
			"component", "playback",
			"playback_session_id", opts.LogSessionID(),
			"hw_accel", opts.HWAccel,
		)
	}
	s.logFFmpegEvent(ctx, "ffmpeg process restart", "")

	// As on initial start, the caller bounds synchronous validation; the new
	// FFmpeg process keeps running after the segment request completes.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := fspath.CommandContext(ctx, bin, args...)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		releaseHWDevice()
		s.mu.Lock()
		flight.err = err
		s.restarting = nil
		s.waitErr = err
		s.mu.Unlock()
		close(flight.done)
		return fmt.Errorf("create stdin pipe: %w", err)
	}
	cmd.Dir = opts.OutputDir
	cmd.Stderr = s.newStderrWriter(ctx, cmd)
	cmd.WaitDelay = 3 * time.Second

	// As in StartTranscode, stamp the generation before the process can write.
	inheritedManifest := statManifest(opts.OutputDir)
	releaseHWDevice = trackEncoder(opts, releaseHWDevice)
	startedAt := time.Now()
	if err := cmd.Start(); err != nil {
		processmetrics.Record(processmetrics.Transcode, nil, err, ctx.Err())
		cancel()
		releaseHWDevice()
		s.mu.Lock()
		flight.err = err
		s.restarting = nil
		s.waitErr = err
		s.mu.Unlock()
		close(flight.done)
		s.logFFmpegEvent(ctx, "ffmpeg process exit error", err.Error())
		return fmt.Errorf("restart ffmpeg: %w", err)
	}

	s.mu.Lock()
	if s.closing {
		// Close began while this generation started: end it here, before
		// the flight lets Close read the session's generation.
		s.mu.Unlock()
		cancel()
		_ = cmd.Wait()
		releaseHWDevice()
		s.mu.Lock()
		flight.err = errSessionClosing
		s.restarting = nil
		s.mu.Unlock()
		close(flight.done)
		return flight.err
	}
	if s.stdinPipe != nil {
		s.stdinPipe.Close()
	}
	s.cmd = cmd
	s.cancel = cancel
	// An audio switch sets its options, then waits to restart FFmpeg behind
	// this restart, which began with the old ones: keep the switch's.
	latest := s.opts
	s.opts = opts
	s.opts.AudioTrackIndex = latest.AudioTrackIndex
	s.opts.RequireAudioTrack = latest.RequireAudioTrack
	s.opts.SourceAudioChannels = latest.SourceAudioChannels
	s.running = true
	s.restarting = nil
	s.stdinPipe = stdinPipe
	s.lastRequestedSegment = requestedSegment
	s.lastCompletedSegment = startSegment - 1
	s.generationStartedAt = startedAt
	s.inheritedManifest = inheritedManifest
	s.startSubtitleSpanLocked(opts)
	s.done = make(chan struct{})
	hook := s.restartHook
	s.mu.Unlock()
	s.saveSubtitleSpans()
	close(flight.done)

	go s.monitorFFmpeg(ctx, cmd, s.done, releaseHWDevice, opts, inheritedManifest, startedAt)

	if hook != nil {
		hookCtx, cancelHook := context.WithTimeout(ctx, restartHookTimeout)
		hook(hookCtx)
		if errors.Is(hookCtx.Err(), context.DeadlineExceeded) {
			// A hook that gave up before it started a throttler leaves the new
			// process unthrottled. Keep the threshold this session had instead.
			// A first start that finished during this restart armed its
			// throttler on the replaced process's pipe after StopThrottler
			// ran, so its threshold is the newer one; re-arming also stops it.
			s.mu.Lock()
			armed := s.throttler
			current := armed != nil && armed.stdinPipe == s.stdinPipe
			s.mu.Unlock()
			if !current {
				threshold := previousThrottleSeconds
				if armed != nil {
					threshold = armed.thresholdSeconds
				}
				s.StartThrottler(threshold)
			}
			slog.WarnContext(ctx, "transcode restart hook timed out; the transcode throttle may not match its settings until the next restart",
				"component", "playback",
				"playback_session_id", opts.LogSessionID(),
				"timeout", restartHookTimeout,
			)
		}
		cancelHook()
	}

	return nil
}

// WaitForSegment polls until the named segment file exists on disk or the
// timeout expires. Returns the segment file path on success.
//
// Segments are served as soon as they appear on disk. The -hls_flags temp_file
// flag ensures ffmpeg writes to a .tmp file and atomically renames on completion,
// so a successful stat means the segment is fully written.
func (s *TranscodeSession) WaitForSegment(name string, timeout time.Duration) (string, error) {
	clean := filepath.Base(name)
	segPath := filepath.Join(s.outputDir, clean)

	deadline := time.After(timeout)
	for {
		s.mu.Lock()
		blocked := s.staleCleanupPending && clean != hlsInitSegmentName
		s.mu.Unlock()
		if !blocked {
			info, statErr := os.Stat(segPath)
			if statErr == nil && info.Size() > 0 {
				return segPath, nil
			}
		}

		s.mu.Lock()
		running := s.running
		restarting := s.restarting != nil
		waitErr := s.waitErr
		s.mu.Unlock()

		if restarting {
			select {
			case <-deadline:
				return "", ErrSegmentNotFound
			case <-time.After(outputPollInterval):
				continue
			}
		}

		if !running && waitErr != nil {
			if errors.Is(waitErr, ErrTranscodeCleanupFailed) {
				return "", waitErr
			}
			return "", fmt.Errorf("%w: %w", ErrTranscodeFailed, waitErr)
		}
		// If ffmpeg finished cleanly but the segment doesn't exist,
		// it won't appear later — fail fast.
		if !running {
			return "", ErrSegmentNotFound
		}

		select {
		case <-deadline:
			return "", ErrSegmentNotFound
		case <-time.After(outputPollInterval):
		}
	}
}

// WaitForOpenSegmentContext is the opened-file counterpart to WaitForSegment.
// It closes the stat-to-open race for HTTP serving while preserving the same
// restart and ffmpeg-exit error contract. It returns ctx.Err() as soon as ctx
// ends, so a request the client abandoned stops polling, and does not stop
// FFmpeg.
func (s *TranscodeSession) WaitForOpenSegmentContext(ctx context.Context, name string, timeout time.Duration) (*SegmentLease, error) {
	deadline := time.After(timeout)
	for {
		segment, err := s.OpenSegment(name)
		if err == nil {
			return segment, nil
		}
		if !errors.Is(err, ErrSegmentNotFound) {
			return nil, err
		}

		s.mu.Lock()
		running := s.running
		restarting := s.restarting != nil
		waitErr := s.waitErr
		closing := s.closing
		s.mu.Unlock()

		if restarting {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-deadline:
				return nil, ErrSegmentNotFound
			case <-time.After(outputPollInterval):
				continue
			}
		}
		// A session being stopped killed its own FFmpeg: the segment won't
		// come, but nothing failed.
		if !running && closing {
			return nil, ErrSegmentNotFound
		}
		if !running && waitErr != nil {
			if errors.Is(waitErr, ErrTranscodeCleanupFailed) {
				return nil, waitErr
			}
			return nil, fmt.Errorf("%w: %w", ErrTranscodeFailed, waitErr)
		}
		if !running {
			return nil, ErrSegmentNotFound
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			return nil, ErrSegmentNotFound
		case <-time.After(outputPollInterval):
		}
	}
}

// RewriteManifestPaths prefixes relative segment references in an HLS manifest
// with segPrefix (e.g. "segment/") and optionally appends rawQuery as a query
// string. This ensures the HLS player's segment requests match server routes
// and preserve any auth or cache-busting parameters from the manifest URL.
func RewriteManifestPaths(manifest []byte, segPrefix, rawQuery string) ([]byte, error) {
	return rewriteManifestPaths(manifest, segPrefix, rawQuery, false)
}

// RewriteManifestPathsWithSubstitution is RewriteManifestPaths for a session
// whose client negotiated hls_variable_substitution_v1: a credential-sized
// query (see minRewrittenURISavings) is carried once through variable
// substitution.
func RewriteManifestPathsWithSubstitution(manifest []byte, segPrefix, rawQuery string) ([]byte, error) {
	return rewriteManifestPaths(manifest, segPrefix, rawQuery, true)
}

func rewriteManifestPaths(manifest []byte, segPrefix, rawQuery string, substitute bool) ([]byte, error) {
	if err := validateManifestHeader(manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}

	lines := bytes.Split(manifest, []byte("\n"))
	var suffix, definition string
	if rawQuery != "" {
		suffix = "?" + rawQuery
	}
	// Never define a variable beside the input's own definitions.
	if substitute && rawQuery != "" && !bytes.Contains(manifest, []byte("#EXT-X-DEFINE:")) {
		var reference string
		definition, reference = manifestVariable(manifestQueryVariable, rawQuery, minRewrittenURISavings)
		if definition != "" {
			suffix = "?" + reference
		}
	}
	size, err := manifestSize(len(manifest), countManifestURIs(lines), len(segPrefix)+len(suffix))
	if err != nil {
		return nil, err
	}
	if definition != "" {
		lines = insertManifestDefinition(lines, definition)
	}

	// One buffer of the final size: a line of its own per URI would hold a
	// large playlist twice.
	var out bytes.Buffer
	out.Grow(size + len(definition))
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-MAP:")):
			rewritten, err := rewriteMapURI(trimmed, segPrefix, suffix)
			if err != nil {
				return nil, err
			}
			out.Write(rewritten)
		case len(trimmed) == 0 || trimmed[0] == '#':
			out.Write(line)
		default:
			// Segment filename line.
			out.WriteString(segPrefix)
			out.Write(trimmed)
			out.WriteString(suffix)
		}
	}
	return out.Bytes(), nil
}

// rewriteMapURI rewrites the URI value inside an #EXT-X-MAP tag.
func rewriteMapURI(line []byte, segPrefix, suffix string) ([]byte, error) {
	uriStart := bytes.Index(line, []byte(`URI="`))
	if uriStart < 0 {
		return nil, fmt.Errorf("invalid #EXT-X-MAP line: missing URI attribute")
	}
	uriStart += 5 // skip past URI="
	uriEnd := bytes.IndexByte(line[uriStart:], '"')
	if uriEnd < 0 {
		return nil, fmt.Errorf("invalid #EXT-X-MAP line: unterminated URI attribute")
	}
	uriEnd += uriStart

	oldURI := string(line[uriStart:uriEnd])
	newURI := segPrefix + oldURI + suffix

	result := make([]byte, 0, len(line)+len(newURI)-len(oldURI))
	result = append(result, line[:uriStart]...)
	result = append(result, []byte(newURI)...)
	result = append(result, line[uriEnd:]...)
	return result, nil
}

// AppendManifestQueryParam appends a single "key=value" query parameter to every
// segment, variant, #EXT-X-MAP init, and #EXT-X-MEDIA rendition URI in an HLS
// playlist, preserving any query the URI already carries (using "?" or "&" as
// appropriate). The value is appended verbatim — callers must supply a URL-safe
// value (a signed stream token is base64url and safe). A manifest without a valid #EXTM3U header is returned
// unchanged so a non-manifest body is never corrupted.
//
// It exists for the API proxy boundary: a transcode node builds its manifest from
// the forwarded request query, which deliberately omits the signed stream token
// ("st") so the token never reaches the node URL or its logs. That leaves the
// node-built segment URIs token-less, so a later segment fetch after a node/API
// restart cannot reconstruct the session. Re-injecting the client-facing token
// here keeps reconstruction working without ever exposing it to the node.
//
// A value that would make the playlist larger than maxManifestBytes is
// ErrManifestQueryTooLong.
func AppendManifestQueryParam(manifest []byte, key, value string) ([]byte, error) {
	return appendManifestQueryParam(manifest, key, value, false)
}

// AppendManifestQueryParamWithSubstitution is AppendManifestQueryParam for a
// session whose client negotiated hls_variable_substitution_v1: in a media
// playlist the value is carried once through variable substitution (a
// "silo_<key>" EXT-X-DEFINE) under the same rule as
// RewriteManifestPathsWithSubstitution. A multivariant playlist keeps the
// literal value.
func AppendManifestQueryParamWithSubstitution(manifest []byte, key, value string) ([]byte, error) {
	return appendManifestQueryParam(manifest, key, value, true)
}

func appendManifestQueryParam(manifest []byte, key, value string, substitute bool) ([]byte, error) {
	if key == "" || !bytes.Equal(firstNonEmptyManifestLine(manifest), []byte("#EXTM3U")) {
		return manifest, nil
	}
	param := key + "=" + value
	lines := bytes.Split(manifest, []byte("\n"))
	var definition string
	name := manifestParamVariablePrefix + key
	if substitute && isManifestVariableName(name) && isMediaPlaylist(lines) && !bytes.Contains(manifest, []byte(`NAME="`+name+`"`)) {
		var reference string
		definition, reference = manifestVariable(name, value, minRewrittenURISavings)
		if definition != "" {
			param = key + "=" + reference
		}
	}
	size, err := manifestSize(len(manifest), countManifestURIs(lines), len("&")+len(param))
	if err != nil {
		return nil, err
	}
	if definition != "" {
		lines = insertManifestDefinition(lines, definition)
	}
	var out bytes.Buffer
	out.Grow(size + len(definition))
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		trimmed := bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(trimmed, []byte("#EXT-X-MAP:")), bytes.HasPrefix(trimmed, []byte("#EXT-X-MEDIA:")):
			// A multivariant playlist's subtitle rendition carries its
			// playlist URI as an attribute, exactly like an init segment.
			out.Write(appendMapURIQueryParam(trimmed, param))
		case len(trimmed) == 0 || trimmed[0] == '#':
			out.Write(line)
		default:
			out.Write(trimmed)
			if bytes.IndexByte(trimmed, '?') >= 0 {
				out.WriteByte('&')
			} else {
				out.WriteByte('?')
			}
			out.WriteString(param)
		}
	}
	return out.Bytes(), nil
}

// appendMapURIQueryParam appends a "key=value" param to the URI inside an
// #EXT-X-MAP tag. A line without a well-formed URI attribute is returned
// unchanged.
func appendMapURIQueryParam(line []byte, param string) []byte {
	uriStart := bytes.Index(line, []byte(`URI="`))
	if uriStart < 0 {
		return line
	}
	uriStart += 5 // skip past URI="
	uriEnd := bytes.IndexByte(line[uriStart:], '"')
	if uriEnd < 0 {
		return line
	}
	uriEnd += uriStart

	sep := []byte("?")
	if bytes.IndexByte(line[uriStart:uriEnd], '?') >= 0 {
		sep = []byte("&")
	}
	result := make([]byte, 0, len(line)+len(sep)+len(param))
	result = append(result, line[:uriEnd]...)
	result = append(result, sep...)
	result = append(result, param...)
	result = append(result, line[uriEnd:]...)
	return result
}

func (s *TranscodeSession) manifestTimeoutError(timeout time.Duration) error {
	s.mu.Lock()
	running := s.running
	waitErr := s.waitErr
	opts := s.opts
	retained := ""
	if s.stderr != nil {
		retained = s.stderr.String()
	}
	s.mu.Unlock()
	stderr := truncateStderr(retained)

	switch {
	case errors.Is(waitErr, ErrTranscodeCleanupFailed):
		return waitErr
	case waitErr != nil && stderr != "":
		return classifyGenerationFailure(fmt.Errorf("%w after %s: ffmpeg exited: %w (stderr: %s)", ErrManifestNotReady, timeout, waitErr, stderr), opts, retained)
	case waitErr != nil:
		return fmt.Errorf("%w after %s: ffmpeg exited: %w", ErrManifestNotReady, timeout, waitErr)
	case running:
		return fmt.Errorf("%w after %s: ffmpeg still running", ErrManifestNotReady, timeout)
	default:
		return fmt.Errorf("%w after %s: ffmpeg is no longer running", ErrManifestNotReady, timeout)
	}
}

// IsCopyVideo reports whether this session is repackaging video without
// re-encoding. Copy-mode manifests must reflect FFmpeg's real fragment timing.
func (s *TranscodeSession) IsCopyVideo() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.EqualFold(s.opts.TargetCodecVideo, "copy")
}

// SegmentStartTime reports the source-timeline start time of the requested
// segment using the current on-disk manifest. The bool return is false when
// the segment is not present in the manifest yet.
func (s *TranscodeSession) SegmentStartTime(segNum int) (float64, bool, error) {
	baseSeekSeconds, timeline, err := s.manifestTimelineSnapshot()
	if err != nil {
		return 0, false, err
	}

	currentTime := baseSeekSeconds
	for _, entry := range timeline.entries {
		if entry.number == segNum {
			return currentTime, true, nil
		}
		currentTime += entry.duration
	}

	return 0, false, nil
}

// Distinguish playlist I/O failures from parse and copy-anchor probe errors.
var errManifestTimelineRead = errors.New("read manifest")

func (s *TranscodeSession) manifestTimelineSnapshot() (float64, manifestTimeline, error) {
	s.mu.Lock()
	manifestPath := filepath.Join(s.outputDir, "stream.m3u8")
	baseSeekSeconds := s.opts.SeekSeconds
	opts := s.opts
	generation, restarting := s.segmentGeneration, s.restarting != nil
	if strings.EqualFold(s.opts.TargetCodecVideo, "copy") && s.opts.CopySeekAnchorResolved {
		baseSeekSeconds = s.opts.StreamOriginSeconds
	}
	s.mu.Unlock()
	if restarting {
		return 0, manifestTimeline{}, ErrManifestNotReady
	}

	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, manifestTimeline{}, ErrManifestNotReady
		}
		return 0, manifestTimeline{}, fmt.Errorf("%w: %w", errManifestTimelineRead, err)
	}

	timeline, err := s.fileTimeline(manifest)
	if err != nil {
		return 0, manifestTimeline{}, fmt.Errorf("parse manifest timeline: %w", err)
	}

	if len(timeline.entries) == 0 {
		return 0, manifestTimeline{}, ErrManifestNotReady
	}
	if strings.EqualFold(opts.TargetCodecVideo, "copy") && opts.CopySeekAnchorResolved {
		baseSeekSeconds, err = s.copyManifestOrigin(opts, generation, timeline)
		if err != nil {
			return 0, manifestTimeline{}, err
		}
	}
	return baseSeekSeconds, timeline, nil
}

const copySegmentStartMatchTolerance = 50 * time.Millisecond

// segmentNumberAtSourceTime maps an actual copied packet timestamp back onto
// the existing playlist. Copy HLS segment durations follow source keyframes,
// so fixed-duration arithmetic cannot preserve the URI numbering after a
// restart. The timestamp must match a real segment boundary; returning false is
// safer than publishing shifted content when the bounded manifest no longer
// contains the preceding anchor.
func (s *TranscodeSession) segmentNumberAtSourceTime(sourceSeconds float64) (int, bool, error) {
	baseSeekSeconds, timeline, err := s.manifestTimelineSnapshot()
	if err != nil {
		return 0, false, err
	}

	currentTime := baseSeekSeconds
	for _, entry := range timeline.entries {
		if math.Abs(currentTime-sourceSeconds) <= copySegmentStartMatchTolerance.Seconds() {
			return entry.number, true, nil
		}
		currentTime += entry.duration
	}

	return 0, false, nil
}

// SegmentRecoveryTarget describes the FFmpeg seek and HLS numbering for one
// missing-segment recovery. Copy-video recovery may begin before the requested
// segment when the demuxer emits pre-roll; encoded recovery remains exact.
type SegmentRecoveryTarget struct {
	SeekSeconds            float64
	StreamOriginSeconds    float64
	StartSegmentNumber     int
	CopySeekAnchorResolved bool
	// Joined reports that FFmpeg was not restarted: a run another request
	// started since covers the segment, and the request waits for it.
	Joined bool
}

// ResolveSegmentRecoveryTarget preserves the existing manifest's
// URI-to-source-time mapping across a missing-segment restart.
func (s *TranscodeSession) ResolveSegmentRecoveryTarget(ctx context.Context, segNum int) (SegmentRecoveryTarget, bool, error) {
	if s.copyPlan != nil {
		if segNum < 0 || segNum >= len(s.copyPlan.durations) {
			return SegmentRecoveryTarget{}, false, nil
		}
		// A planned stream restarts at the segment itself; see restart.
		return SegmentRecoveryTarget{
			SeekSeconds:            s.copyPlan.restartSeekSeconds(segNum),
			StartSegmentNumber:     segNum,
			CopySeekAnchorResolved: true,
		}, true, nil
	}
	seekSeconds, ok, err := s.RestartSeekTarget(segNum)
	if err != nil || !ok {
		return SegmentRecoveryTarget{}, ok, err
	}

	target := SegmentRecoveryTarget{SeekSeconds: seekSeconds, StartSegmentNumber: segNum}
	opts := s.Opts()
	if !strings.EqualFold(opts.TargetCodecVideo, "copy") {
		return target, true, nil
	}

	streamOriginSeconds, _, err := ResolveCopySeekAnchor(
		ctx,
		opts.FFmpegPath,
		opts.InputPath,
		seekSeconds,
		opts.SegmentDuration,
	)
	if err != nil {
		return SegmentRecoveryTarget{}, false, err
	}
	startSegmentNumber, ok, err := s.segmentNumberAtSourceTime(streamOriginSeconds)
	if err != nil || !ok {
		return SegmentRecoveryTarget{}, ok, err
	}

	target.StreamOriginSeconds = streamOriginSeconds
	target.StartSegmentNumber = startSegmentNumber
	target.CopySeekAnchorResolved = true
	return target, true, nil
}

// RestartSeekTarget resolves the source-timeline time to restart FFmpeg for
// the requested segment. Copy-mode sessions prefer the current manifest's real
// timing when available; encoded sessions use fixed-duration seek math
// matching the synthetic VOD manifest.
func (s *TranscodeSession) RestartSeekTarget(segNum int) (float64, bool, error) {
	if strings.EqualFold(s.Opts().TargetCodecVideo, "copy") {
		seekSeconds, ok, err := s.SegmentStartTime(segNum)
		switch {
		case err == nil && ok:
			return seekSeconds, true, nil
		case err != nil && !errors.Is(err, ErrManifestNotReady):
			return 0, false, err
		}
		// Copy-mode fragments have variable durations, so the encoded
		// `seg×dur` math would seek FFmpeg to the wrong source time and
		// desync A/V after restart. When the manifest can't resolve this
		// segment yet (ok=false with no error, including ErrManifestNotReady
		// in a freshly reconstructed window), report the seek target as
		// unresolved (0, false, nil) rather than guessing. The caller treats
		// this as a retryable miss so the session keeps producing manifest
		// until real timing is available.
		return 0, false, nil
	}

	segDuration := defaultSegmentDuration
	if opts := s.Opts(); opts.SegmentDuration > 0 {
		segDuration = opts.SegmentDuration
	}
	return float64(segNum * segDuration), true, nil
}

// ReportSegmentDownloaded records that the client has downloaded the given
// segment number. Only updates if segNum exceeds the current high-water mark.
func (s *TranscodeSession) ReportSegmentDownloaded(segNum int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportSegmentDownloadedLocked(segNum)
}

// ReportSegmentDownloadedForGeneration records completion only if the served
// file belongs to the current ffmpeg timeline.
func (s *TranscodeSession) ReportSegmentDownloadedForGeneration(segNum int, generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation != s.segmentGeneration {
		return
	}
	s.reportSegmentDownloadedLocked(segNum)
}

// ReportSegmentDownloadedForGenerationToken records a completion relayed over
// HTTP only when it belongs to this exact session object and FFmpeg timeline.
// The opaque incarnation prevents a delayed proxy acknowledgement from matching
// a reconstructed session whose numeric generation restarted at zero.
func (s *TranscodeSession) ReportSegmentDownloadedForGenerationToken(segNum int, generationToken string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if generationToken == "" || generationToken != s.segmentGenerationTokenLocked() {
		return
	}
	s.reportSegmentDownloadedLocked(segNum)
}

func (s *TranscodeSession) segmentGenerationTokenLocked() string {
	return s.segmentIncarnation + ":" + strconv.FormatUint(s.segmentGeneration, 10)
}

func (s *TranscodeSession) reportSegmentDownloadedLocked(segNum int) {
	if segNum > s.lastRequestedSegment {
		s.lastRequestedSegment = segNum
	}
	if segNum > s.lastCompletedSegment {
		s.lastCompletedSegment = segNum
	}
	s.scheduleSegmentPruneLocked()
}

// LastRequestedSegment returns the highest segment number downloaded by the client.
func (s *TranscodeSession) LastRequestedSegment() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRequestedSegment
}

// StartThrottler creates and starts a throttler for this session, replacing
// one already running: a first start can finish after a restart hook armed its
// own. No-op if thresholdSeconds <= 0, stdinPipe is nil, or the session is
// closing.
func (s *TranscodeSession) StartThrottler(thresholdSeconds int) {
	s.mu.Lock()
	if s.stdinPipe == nil || thresholdSeconds <= 0 || s.closing {
		s.mu.Unlock()
		return
	}
	replaced := s.throttler
	t := NewTranscodeThrottler(s, s.stdinPipe, thresholdSeconds, s.opts.SegmentDuration)
	s.throttler = t
	s.mu.Unlock()
	if replaced != nil {
		replaced.Stop()
	}
	t.Start()
}

// StopThrottler stops the throttler if one is running and returns its
// threshold in seconds, or zero when none was.
func (s *TranscodeSession) StopThrottler() int {
	s.mu.Lock()
	t := s.throttler
	s.throttler = nil
	s.mu.Unlock()
	if t == nil {
		return 0
	}
	t.Stop()
	return t.thresholdSeconds
}

type ffmpegStderrWriter struct {
	session *TranscodeSession
	ctx     context.Context
	partial []byte
	// cmd is the process writing this stderr. exec.Cmd.Start sets its Process
	// before it starts copying stderr here.
	cmd *exec.Cmd
	// sessionID is the playback session the writer's lines are filed under;
	// transportID names a node process within it (TranscodeOpts.logTransportID).
	sessionID, transportID string
	stopped                bool
	// demuxError records that this FFmpeg's demuxer stopped on a read
	// error (ffmpegDemuxErrorLine), after which it still exits 0.
	demuxError bool
}

func (w *ffmpegStderrWriter) line(line string) {
	w.session.logFFmpegLine(w.ctx, line)
}

func (w *ffmpegStderrWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// The sink can block while the copy assembler serves a playlist.
	// Check the new bytes first, including a marker split across writes.
	start := max(0, len(w.partial)-len(ffmpegDemuxErrorLine)+1)
	w.partial = append(w.partial, p...)
	if !w.demuxError && bytes.Contains(w.partial[start:], []byte(ffmpegDemuxErrorLine)) {
		w.demuxError = true
		if w.session != nil && w.session.copyGroups != nil {
			w.session.copyGroups.processFailed.Store(true)
		}
	}
	for {
		idx := bytes.IndexByte(w.partial, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(string(w.partial[:idx]), "\r")
		w.line(line)
		w.stopOnHardwareDecodeUnavailable(line)
		w.partial = append([]byte(nil), w.partial[idx+1:]...)
	}
	return len(p), nil
}

// stopOnHardwareDecodeUnavailable kills FFmpeg when line says its AV1
// decoder has no hardware to run on (see ffmpegAV1HardwareDecodeUnavailable).
// It runs on the stderr copy. No frame can follow, and the process would
// otherwise read the whole input first. The retained stderr already holds the
// line (the session's tail buffer is written before this writer), so the
// exit classifies as
// ErrHardwareDecodeUnsupported and startup, or download preparation, walks
// CPU decoding at once. A writer without a session only does this stop.
//
// Only the decoder's own line counts, on a command that asked for GPU
// decoding: FFmpeg echoes input paths in other lines, and a file named after
// the message must not stop a transcode that is working.
func (w *ffmpegStderrWriter) stopOnHardwareDecodeUnavailable(line string) {
	if w.stopped || w.cmd == nil || w.cmd.Process == nil ||
		!strings.HasPrefix(line, ffmpegAV1DecoderLogPrefix) ||
		!strings.Contains(line, ffmpegAV1HardwareDecodeUnavailable) ||
		!slices.Contains(w.cmd.Args, "-hwaccel") {
		return
	}
	w.stopped = true
	// Wait reaps FFmpeg before it finishes copying stderr, so this line can
	// arrive after FFmpeg exited on its own. Its group id may then belong to
	// another process, which procgroup.Kill must not signal. The process
	// handle knows whether it was reaped. The kill follows at once, so the
	// window between the check and the signal stays as short as it can be.
	if errors.Is(w.cmd.Process.Signal(syscall.Signal(0)), os.ErrProcessDone) {
		return
	}
	// The whole group: a configured FFmpeg path may be a wrapper script whose
	// real FFmpeg would otherwise read on, outside the device allocator.
	if errors.Is(procgroup.Kill(w.cmd), os.ErrProcessDone) {
		return
	}
	logger := slog.Default()
	if w.transportID != "" {
		logger = logger.With("transport_id", w.transportID)
	}
	logger.WarnContext(w.ctx, "ffmpeg has no hardware AV1 decoder for this source; stopped it",
		"component", "playback",
		"playback_session_id", w.sessionID,
	)
}

// finish runs after Wait, when no more stderr bytes can arrive.
func (w *ffmpegStderrWriter) finish() (string, bool) {
	if w == nil {
		return "", false
	}
	line := strings.TrimRight(string(w.partial), "\r")
	w.partial = nil
	return line, w.demuxError || strings.Contains(line, ffmpegDemuxErrorLine)
}

func (s *TranscodeSession) newStderrWriter(ctx context.Context, cmd *exec.Cmd) io.Writer {
	s.mu.Lock()
	defer s.mu.Unlock()
	lineWriter := &ffmpegStderrWriter{session: s, ctx: ctx, cmd: cmd, sessionID: s.opts.LogSessionID(), transportID: s.opts.logTransportID()}
	if s.stderr == nil {
		s.stderr = newBoundedTailBuffer(stderrTailMaxBytes)
	}
	s.stderrWriter = lineWriter
	return io.MultiWriter(s.stderr, lineWriter)
}

func (s *TranscodeSession) logFFmpegLine(ctx context.Context, line string) {
	if s == nil {
		return
	}

	line = strings.ToValidUTF8(line, "\uFFFD")
	if strings.TrimSpace(line) == "" {
		return
	}
	trimmed, truncated := truncateUTF8String(line, maxPersistedFFmpegChars)
	if truncated {
		trimmed += "...[truncated]"
	}

	// Capture the process identity and counters together, then let the
	// sink run without blocking session state or segment requests.
	s.mu.Lock()
	sink := s.opts.FFmpegLogSink
	if sink == nil {
		s.mu.Unlock()
		return
	}
	if s.stderrLinesLogged >= maxPersistedFFmpegLines || s.stderrBytesLogged+len(trimmed) > maxPersistedFFmpegBytes {
		s.stderrDroppedLines++
		if s.stderrCapLogged {
			s.mu.Unlock()
			return
		}
		s.stderrCapLogged = true
		sessionID := s.opts.LogSessionID()
		attrs := s.ffmpegAttrsLocked()
		attrs.DroppedLines = s.stderrDroppedLines
		s.mu.Unlock()
		sink.WriteEvent(ctx, sessionID, attrs, "ffmpeg stderr logging capped")
		return
	}

	s.stderrLinesLogged++
	s.stderrBytesLogged += len(trimmed)
	s.stderrLineIndex++
	sessionID := s.opts.LogSessionID()
	attrs := s.ffmpegAttrsLocked()
	attrs.LineIndex = s.stderrLineIndex
	s.mu.Unlock()
	sink.WriteLine(ctx, sessionID, attrs, trimmed)
}

func (s *TranscodeSession) logFFmpegEvent(ctx context.Context, message, exitError string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	sink, sessionID := s.opts.FFmpegLogSink, s.opts.LogSessionID()
	attrs := s.ffmpegAttrsLocked()
	attrs.ExitError = exitError
	s.mu.Unlock()
	if sink != nil {
		sink.WriteEvent(ctx, sessionID, attrs, message)
	}
}

func (s *TranscodeSession) logWaitResult(ctx context.Context, waitErr error) {
	if waitErr == nil {
		s.logFFmpegEvent(ctx, "ffmpeg process exited", "")
		return
	}
	s.logFFmpegEvent(ctx, "ffmpeg process exit error", formatWaitError(waitErr))
}

func (s *TranscodeSession) ffmpegAttrsLocked() FFmpegLogAttrs {
	return FFmpegLogAttrs{
		NodeType:           s.opts.NodeType,
		ExecutionMode:      s.opts.ExecutionMode,
		InputPath:          s.opts.InputPath,
		OutputDir:          s.opts.OutputDir,
		TransportID:        s.opts.logTransportID(),
		TargetResolution:   s.opts.TargetResolution,
		TargetVideoCodec:   s.opts.TargetCodecVideo,
		TargetAudioCodec:   s.opts.TargetCodecAudio,
		HWAccel:            s.opts.HWAccel,
		SeekSeconds:        s.opts.SeekSeconds,
		StartSegmentNumber: s.opts.StartSegmentNumber,
		RestartCount:       s.restartCount,
		DroppedLines:       s.stderrDroppedLines,
	}
}

// LogSessionID is the playback_session_id this transcode's log lines carry:
// the playback session a node process serves, else SessionID.
func (o TranscodeOpts) LogSessionID() string {
	if o.PlaybackSessionID != "" {
		return o.PlaybackSessionID
	}
	return o.SessionID
}

// logTransportID is the process id to log beside LogSessionID when the two
// differ, so one process's lines stay distinguishable within the session.
func (o TranscodeOpts) logTransportID() string {
	if o.PlaybackSessionID == "" || o.PlaybackSessionID == o.SessionID {
		return ""
	}
	return o.SessionID
}

func formatWaitError(err error) string {
	if err == nil {
		return ""
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			return fmt.Sprintf("exit_code=%d: %v", status.ExitStatus(), err)
		}
	}
	return err.Error()
}
