package scanner

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

// ErrPrimaryVideoNotFound reports that FFprobe completed successfully but did
// not describe a playable primary video stream.
var ErrPrimaryVideoNotFound = mediaprobe.ErrPrimaryVideoNotFound

// ffprobeOutput represents the top-level JSON output from ffprobe.
type ffprobeOutput struct {
	Format   ffprobeFormat    `json:"format"`
	Streams  []ffprobeStream  `json:"streams"`
	Chapters []ffprobeChapter `json:"chapters"`
	Packets  []tailPacket     `json:"packets"`
	Frames   []openingFrame   `json:"frames"`
}

type ffprobeScalarString = mediaprobe.ScalarString

// ffprobeFormat represents the "format" section of ffprobe JSON output.
type ffprobeFormat struct {
	Filename       string            `json:"filename"`
	FormatName     string            `json:"format_name"`
	FormatLongName string            `json:"format_long_name"`
	ProbeScore     int               `json:"probe_score"`
	StartTime      string            `json:"start_time"`
	Duration       string            `json:"duration"`
	Size           string            `json:"size"`
	BitRate        string            `json:"bit_rate"`
	Tags           map[string]string `json:"tags"`
}

type ffprobeStream = mediaprobe.Stream

type ffprobeChapter struct {
	ID        int                 `json:"id"`
	Start     ffprobeScalarString `json:"start"`
	End       ffprobeScalarString `json:"end"`
	TimeBase  string              `json:"time_base"`
	StartTime ffprobeScalarString `json:"start_time"`
	EndTime   ffprobeScalarString `json:"end_time"`
	Tags      map[string]string   `json:"tags"`
}

type ffprobeSideData = mediaprobe.SideData
type ffprobeDisp = mediaprobe.Disposition

// probeLimits bounds ProbeFile's ffprobe runs. Reading a file's format,
// streams, and chapters touches its header and index, which takes seconds
// even on network storage, so a probe still running after two minutes is
// stalled on its storage. The packet scan reads the whole file, so it gets
// the longer of packetsMinimum and the time to read the file at
// packetsBytesPerSecond: 30 minutes reads a 4 GB file at 2.2 MB/s, and
// 10 MB/s is about the rate a 4K remux plays at.
type probeLimits struct {
	probe                 time.Duration
	packetsMinimum        time.Duration
	packetsBytesPerSecond float64
	// waitDelay bounds how long a killed ffprobe's output may stay open,
	// which a child it started, as a wrapper script does, can hold.
	waitDelay time.Duration
	// inputOptions are extra ffprobe options for the stream probe, such as a
	// longer analysis window (see deepProbeLimits).
	inputOptions []string
	// unsettledTailFails fails the probe when the read of the file's end
	// settles nothing, instead of treating the file as whole
	// (checkMediaReachesEnd). Probes of a file already marked damaged set it
	// (markedProbeLimits).
	unsettledTailFails bool
}

// markedProbeLimits are limits for a probe of a file already marked damaged:
// a read of its end that settles nothing fails the probe, so the probe cannot
// clear the mark of a file cut short without checking it. The probe is
// retried later.
func markedProbeLimits(limits probeLimits) probeLimits {
	limits.unsettledTailFails = true
	return limits
}

var defaultProbeLimits = probeLimits{
	probe:                 2 * time.Minute,
	packetsMinimum:        30 * time.Minute,
	packetsBytesPerSecond: 10_000_000,
	waitDelay:             5 * time.Second,
}

// packetScan is the deadline of a packet scan of a file of size bytes, or of
// unknown size when size is not positive.
func (l probeLimits) packetScan(size int64) time.Duration {
	read := time.Duration(float64(max(size, 0)) / l.packetsBytesPerSecond * float64(time.Second))
	return max(l.packetsMinimum, read.Round(time.Second))
}

// errProbeTimeout reports an ffprobe run killed at its deadline. It wraps
// neither the process's exit error nor context.DeadlineExceeded:
// IsProbeRejection must not take the kill for ffprobe refusing the file,
// and scan loops take a context error for the end of the whole scan.
var errProbeTimeout = errors.New("ffprobe timed out")

// errUnsupportedFormat reports an ffprobe run that returned a format_name
// outside the containers Silo catalogs (mediacontainer.AdmitsFormat).
var errUnsupportedFormat = errors.New("ffprobe reported an unadmitted container format")

// probeTimedOut reports whether runCtx, made from ctx with an ffprobe run's
// deadline, expired while ctx was still live: the run was killed at its own
// deadline, not canceled by the caller.
func probeTimedOut(ctx, runCtx context.Context) bool {
	return ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded)
}

// ProbeFile reads technical metadata and verifies the tail of indexed media.
// ffprobePath selects the FFprobe binary for files the container reader cannot settle.
// A PQ primary video also has its first frame read for HDR10+ metadata, and
// an MP4 or Matroska file has its last second read to check that its data
// reaches the end its header gives (checkMediaReachesEnd).
// A run that does not finish within its deadline is killed and fails with a
// timeout, which IsProbeRejection does not count against the file.
func ProbeFile(ctx context.Context, ffprobePath string, filePath string) (*ProbeData, error) {
	return probeFileWithin(ctx, ffprobePath, filePath, defaultProbeLimits)
}

// ProbeAudioFile runs ffprobe for an audiobook file, always recording
// AudioDetails and PreciseDuration even when the container carries a video
// stream without the attached_pic disposition (such as chapter artwork tracks).
func ProbeAudioFile(ctx context.Context, ffprobePath string, filePath string) (*ProbeData, error) {
	return probeMediaFile(ctx, ffprobePath, filePath, defaultProbeLimits, false, true)
}

// probeFileStreamsOnly is ProbeFile without the first-frame read. Playback's
// probe repair runs under a short budget and does not need HDR10+ status (an
// unchecked HDR10+ file plays as HDR10), so it leaves the track unchecked for
// the next library scan. It still checks that the file's data reaches its
// end: a repair probe that skipped it would clear the damaged mark of a file
// cut short.
func probeFileStreamsOnly(ctx context.Context, ffprobePath string, filePath string) (*ProbeData, error) {
	return probeMediaFile(ctx, ffprobePath, filePath, defaultProbeLimits, false, false)
}

// probeMarkedFileStreamsOnly is probeFileStreamsOnly for a file already
// marked damaged (markedProbeLimits).
func probeMarkedFileStreamsOnly(ctx context.Context, ffprobePath string, filePath string) (*ProbeData, error) {
	return probeMediaFile(ctx, ffprobePath, filePath, markedProbeLimits(defaultProbeLimits), false, false)
}

// probeMarkedAudioFile is ProbeAudioFile for a file already marked damaged
// (markedProbeLimits).
func probeMarkedAudioFile(ctx context.Context, ffprobePath string, filePath string) (*ProbeData, error) {
	return probeMediaFile(ctx, ffprobePath, filePath, markedProbeLimits(defaultProbeLimits), false, true)
}

func probeFileWithin(ctx context.Context, ffprobePath string, filePath string, limits probeLimits) (*ProbeData, error) {
	return probeMediaFile(ctx, ffprobePath, filePath, limits, true, false)
}

func probeMediaFile(ctx context.Context, ffprobePath string, filePath string, limits probeLimits, readFrameSideData, forceAudioDetails bool) (*ProbeData, error) {
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}
	var preverified preverifiedTail
	canUseIndex := !forceAudioDetails && canReadContainer(ffprobePath, filePath, limits)
	if canUseIndex && !limits.unsettledTailFails {
		probe, tail, err := tryContainerProbeWithTail(ctx, ffprobePath, filePath, limits, readFrameSideData)
		if !errors.Is(err, errContainerProbe) {
			return probe, err
		}
		preverified = tail
	} else if canUseIndex && containerProbeFormat(filePath) == mediaprobe.MP4Format {
		// Keep the opening file identity for a possible delayed video read.
		// This is not a tail verdict. Marked files still need a packet check.
		preverified.info, _ = probeFileInfo(ctx, filePath)
		preverified.format = mediaprobe.MP4Format
	}
	if !limits.unsettledTailFails && preverified.info != nil && !preverified.sameFile(ctx, filePath) {
		if preverified.format == mediaprobe.MP4Format && preverified.changed(ctx, filePath) {
			return nil, errMP4Changed
		}
		preverified = preverifiedTail{}
	}
	raw, err := probeStreamMetadata(ctx, ffprobePath, filePath, limits, preverified)
	if err != nil {
		return nil, err
	}
	if !mediacontainer.AdmitsFormat(raw.Format.FormatName) {
		return nil, fmt.Errorf("%w: %s (%q)", errUnsupportedFormat, filePath, raw.Format.FormatName)
	}
	if demuxer := guessedContainerDemuxer(raw.Format, filePath); demuxer != "" {
		if err := confirmContainer(ctx, ffprobePath, filePath, demuxer, raw.Format, limits); err != nil {
			return nil, err
		}
	}
	if err := checkMediaReachesEnd(ctx, ffprobePath, filePath, raw, limits, preverified); err != nil {
		return nil, err
	}
	// Joint packet reads check identity when consuming the packet. A
	// canceled independent tail must still leave ordinary metadata usable.
	indexedMP4 := preverified.info != nil && preverified.format == mediaprobe.MP4Format && preverified.seek == 0
	if indexedMP4 && raw.Format.FormatName == mediaprobe.MP4Format && (preverified.whole || limits.unsettledTailFails) {
		if err := recoverDelayedMP4Video(ctx, ffprobePath, filePath, raw, preverified, frameSideDataProbeTimeout); err != nil {
			return nil, err
		}
	}
	if readFrameSideData {
		if err := applyPrimaryVideoFrameSideData(ctx, ffprobePath, filePath, raw.Streams, raw.Frames); err != nil {
			return nil, err
		}
	}
	if err := applyPrimaryHEVCDecPicBuffering(ctx, ffprobePath, filePath, raw.Streams, forceAudioDetails, limits); err != nil {
		return nil, err
	}

	if indexedMP4 && preverified.changed(ctx, filePath) {
		return nil, errMP4Changed
	}
	probe := convertProbeDataForKind(raw, forceAudioDetails)
	applyMatroskaSubtitleTracks(ctx, filePath, probe)
	if probe.Duration == 0 {
		if frameRate, hasVideo := primaryVideoFrameRate(raw.Streams); hasVideo {
			// A failed or empty packet scan must not discard the codec and
			// track metadata that already parsed successfully: callers persist
			// the partial probe, and the repair layer retries rows whose
			// duration is still unknown.
			size, _ := strconv.ParseInt(raw.Format.Size, 10, 64)
			duration, packetErr := probeVideoPacketDuration(ctx, ffprobePath, filePath, frameRate, limits.packetScan(size), limits.waitDelay)
			if packetErr == nil && duration > 0 {
				probe.Duration = duration
			}
			if errors.Is(packetErr, errProbeTimeout) {
				slog.WarnContext(ctx, "scanner: ffprobe packet scan timed out; the duration stays unknown until a later probe",
					"component", "scanner",
					"path", filePath,
					"error", packetErr,
				)
			}
		}
	}

	return probe, nil
}

func probeStreamMetadata(ctx context.Context, ffprobePath, filePath string, limits probeLimits, hint preverifiedTail) (*ffprobeOutput, error) {
	// Errors go to stderr (kept on the *exec.ExitError) so IsProbeRejection
	// can tell an unreadable source from damaged content; stdout stays JSON.
	args := slices.Concat(limits.inputOptions, []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_data_hash", "sha256",
		"-show_chapters",
	})
	if !fspath.IsRelayed(filePath) {
		args = append(args, "-protocol_whitelist", "file", "-format_whitelist", mediacontainer.FormatWhitelist())
	}
	args = append(args, filePath)
	metadata := args
	if hint.readPQ {
		metadata = slices.Concat([]string{"-silo_pq_frame", "-show_entries",
			"frame=media_type,stream_index,color_range:frame_side_data=side_data_type"}, args)
	}
	if hint.seek > 0 {
		// A failed interval or an older FFprobe cannot reject the file.
		// Retry the original metadata command unless storage failed.
		combined, stderr, err := probeTail(ctx, ffprobePath, filePath, tailInterval{hint.seek, hint.seek + 1}, limits, metadata)
		if err != nil && !errors.Is(err, errTailUnsettled) {
			return nil, err
		}
		if !hint.readPQ {
			combined.Frames = nil
		}
		if err == nil && stderr == "" && combined.Format.FormatName == hint.format &&
			len(combined.Streams) > 0 && combined.Format.ProbeScore > probeScoreRetry && hint.sameFile(ctx, filePath) {
			return &combined, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A stalled combined read must leave the plain metadata command
	// its own budget. Both still respect the caller's deadline.
	probeCtx, cancel := context.WithTimeout(ctx, limits.probe)
	defer cancel()
	cmd := fspath.CommandContext(probeCtx, ffprobePath, args...)
	cmd.WaitDelay = limits.waitDelay

	output, err := cmd.Output()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, probeCtx.Err())
	if err != nil {
		if probeTimedOut(ctx, probeCtx) {
			return nil, fmt.Errorf("%w: no result for %s within %s", errProbeTimeout, filePath, limits.probe)
		}
		return nil, fmt.Errorf("ffprobe failed for %s: %w", filePath, err)
	}

	var raw ffprobeOutput
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, fmt.Errorf("ffprobe JSON parse failed for %s: %w", filePath, err)
	}
	raw.Packets, raw.Frames = nil, nil
	return &raw, nil
}

// probeScoreRetry is FFmpeg's AVPROBE_SCORE_RETRY. A format detected at or
// below it is a guess: FFmpeg warns "misdetection possible" when it settles
// on one.
const probeScoreRetry = 25

// guessedContainerDemuxer returns the demuxer filePath's extension names when
// ffprobe only guessed the format and guessed a different one, such as an AVI
// with a damaged header read as a bare MPEG-4 stream at score 5. It returns
// "" for a confident reading, a guess the extension agrees with, and an
// extension with no entry in containerDemuxers.
func guessedContainerDemuxer(format ffprobeFormat, filePath string) string {
	if format.ProbeScore <= 0 || format.ProbeScore > probeScoreRetry {
		return ""
	}
	demuxer := containerDemuxers[strings.ToLower(filepath.Ext(filePath))]
	if demuxer == "" || slices.Contains(strings.Split(format.FormatName, ","), demuxer) {
		return ""
	}
	return demuxer
}

// confirmContainer decides whether a guessed format stands. It asks ffprobe
// to read filePath with demuxer, the one its extension names. A file that
// reads is healthy and keeps the guess: a stream of a few frames scores low
// too, and FFmpeg detects the same format again when the file is played.
//
// A file that does not read may still be healthy under the wrong extension:
// an admitted bare stream (such as m4v or mpegvideo) at a high bitrate scores
// low because FFmpeg's default look-ahead holds only a few of its frames. So
// ffprobe detects the format once more over probeWideFormatBytes, and a
// confident reading of the same format there keeps the guess as well. Non-container
// bare streams outside mediacontainer.Demuxers are refused up front by
// -format_whitelist, matching relayed transcode nodes. A confident reading of another
// format settles nothing: the guess is not stored, and the file is not
// called damaged either, so the failure is one IsProbeRejection lets pass. Otherwise the file fails with the exit error of the
// demuxer read, which IsProbeRejection classifies like any other refusal.
// A demuxer read that failed on storage says nothing about the file and is
// returned as it is. When the wider detection itself fails, its error is
// returned instead, so a timeout or a storage failure there stays retryable.
func confirmContainer(ctx context.Context, ffprobePath, filePath, demuxer string, guess ffprobeFormat, limits probeLimits) error {
	_, err := runFormatProbe(ctx, ffprobePath, filePath, limits, "-f", demuxer)
	if err == nil || errors.Is(err, errProbeTimeout) {
		return err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && probeStderrAccessFailure(exitErr.Stderr) != nil {
		return fmt.Errorf("ffprobe failed for %s: %w", filePath, err)
	}
	output, wideErr := runFormatProbe(ctx, ffprobePath, filePath, limits, "-formatprobesize", probeWideFormatBytes)
	if wideErr != nil {
		if errors.Is(wideErr, errProbeTimeout) {
			return wideErr
		}
		return fmt.Errorf("ffprobe failed for %s: %w", filePath, wideErr)
	}
	var wide ffprobeOutput
	if err := json.Unmarshal(output, &wide); err != nil {
		return fmt.Errorf("ffprobe JSON parse failed for %s: %w", filePath, err)
	}
	if wide.Format.ProbeScore > probeScoreRetry {
		if wide.Format.FormatName == guess.FormatName {
			return nil
		}
		return fmt.Errorf("ffprobe guessed that %s is %s (probe score %d), but it reads as %s (probe score %d) over %s bytes",
			filePath, guess.FormatName, guess.ProbeScore, wide.Format.FormatName, wide.Format.ProbeScore, probeWideFormatBytes)
	}
	return fmt.Errorf("ffprobe only guessed that %s is %s (probe score %d) and could not read it as %s: %w",
		filePath, guess.FormatName, guess.ProbeScore, demuxer, err)
}

// probeWideFormatBytes is how much of a file ffprobe may read to detect its
// format when confirmContainer asks again: five times FFmpeg's default limit
// of 1 MiB.
const probeWideFormatBytes = "5242880"

// runFormatProbe runs ffprobe on filePath with inputOptions and returns its
// JSON output, which holds the format without the streams.
func runFormatProbe(ctx context.Context, ffprobePath, filePath string, limits probeLimits, inputOptions ...string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, limits.probe)
	defer cancel()
	args := append(slices.Clone(inputOptions), "-v", "error", "-print_format", "json", "-show_entries", "format=format_name,probe_score")
	if !fspath.IsRelayed(filePath) {
		args = append(args, "-protocol_whitelist", "file")
		if !slices.Contains(inputOptions, "-f") {
			args = append(args, "-format_whitelist", mediacontainer.FormatWhitelist())
		}
	}
	args = append(args, filePath)
	cmd := fspath.CommandContext(runCtx, ffprobePath, args...)
	cmd.WaitDelay = limits.waitDelay
	output, err := cmd.Output()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, runCtx.Err())
	if err != nil && probeTimedOut(ctx, runCtx) {
		return nil, fmt.Errorf("%w: no result for %s within %s", errProbeTimeout, filePath, limits.probe)
	}
	return output, err
}

// IsProbeRejection reports whether err, returned by ProbeFile for filePath
// under ctx, means ffprobe ran to completion and refused the file's content:
// a non-zero exit status while the caller's context was still live, for a file
// this process can read, with no sign that ffprobe itself hit a read failure.
// Zero-byte, corrupt, and truncated media end this way, and so does a file
// whose format ffprobe only guessed and whose own container demuxer then
// refused it (confirmContainer). A file cut short behind an intact header,
// which ffprobe reads without an error, counts too (errTruncatedMedia).
//
// ffprobe exits the same way when it cannot read the file (permission denied,
// an I/O error or timeout on a network mount, a stale handle, a file that
// vanished). Those say nothing about the content and stay retryable, so two
// independent checks run before the failure is blamed on the file: ffprobe's
// own error output is searched for operating-system access errors, which
// catches a read that failed anywhere in the file; and the file is opened and
// read at its start and its end, where container indexes live, which catches
// the failure without depending on ffprobe's wording. Either one finding an
// access problem logs it and answers false. A canceled or timed-out probe, a
// process killed by a signal, a missing binary, or unparseable output is not a
// rejection either, and neither is an exit status of 126 or 127, which
// means ffprobe never got as far as opening the file.
func IsProbeRejection(ctx context.Context, filePath string, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var accessErr error
	var exitErr *exec.ExitError
	switch {
	case errors.Is(err, errTruncatedMedia):
		// checkMediaReachesEnd already ruled out a read error ffprobe reported.
	case errors.Is(err, errUnsupportedFormat):
		// ffprobe read the file and reported a container Silo does not catalog.
	case !errors.As(err, &exitErr):
		return false
	default:
		// ffprobe refuses input with exit status 1; 126 and 127 come from the
		// shell or the dynamic loader when ffprobe itself cannot start.
		if code := exitErr.ExitCode(); code <= 0 || code == 126 || code == 127 {
			return false
		}
		accessErr = probeStderrAccessFailure(exitErr.Stderr)
	}
	if accessErr == nil {
		accessErr = boundedProbeInputReadable(ctx, filePath)
	}
	if accessErr != nil {
		slog.WarnContext(ctx, "scanner: ffprobe failed because the file could not be read; check its permissions and the storage it lives on",
			"component", "scanner",
			"path", filePath,
			"error", accessErr,
		)
		return false
	}
	return true
}

// probeAccessFailureMarkers are operating-system error strings (strerror text,
// lowercased) that mean ffprobe could not read its input, as opposed to
// reading it and finding the content invalid.
var probeAccessFailureMarkers = []string{
	"input/output error",
	"permission denied",
	"operation not permitted",
	"no such file or directory",
	"stale file handle",
	"stale nfs file handle",
	"timed out",
	"transport endpoint is not connected",
	"host is down",
	"no route to host",
	"network is unreachable",
	"network is down",
	"connection reset",
	"connection refused",
	"resource temporarily unavailable",
	"too many open files",
	"cannot allocate memory",
	"no such device",
}

// probeStderrAccessFailure returns the first ffprobe error line that names an
// access failure, or nil when its output only describes the content.
func probeStderrAccessFailure(stderr []byte) error {
	for _, line := range strings.Split(string(stderr), "\n") {
		lower := strings.ToLower(line)
		for _, marker := range probeAccessFailureMarkers {
			if strings.Contains(lower, marker) {
				return fmt.Errorf("ffprobe: %s", strings.TrimSpace(line))
			}
		}
	}
	return nil
}

// The storage check after a failed probe touches the same storage ffprobe just
// failed on, so on a stalled network mount its open or read can block in the
// kernel indefinitely. It therefore runs off the caller's goroutine, bounded by
// the caller's context and probeReadableTimeout. A check that does not answer
// in time is reported as a storage problem: the failure is not blamed on the
// file and stays retryable.
//
// A blocked syscall cannot be canceled, so the goroutine of a timed-out check
// lingers until the kernel returns. probeReadableSlots caps how many such
// goroutines can exist: a check holds its slot until its syscalls return, not
// until its caller gives up, and when every slot is taken the check is skipped
// and the failure is treated as a storage problem rather than queueing more
// work behind the stall.
var (
	probeReadableTimeout = 5 * time.Second
	probeReadableSlots   = make(chan struct{}, 4)
	// probeReadableCheck is the check itself; tests substitute it.
	probeReadableCheck = probeInputReadable
)

var (
	errProbeReadableTimeout = errors.New("storage check did not finish in time; the storage may be stalled")
	errProbeReadableBusy    = errors.New("storage checks are already waiting on stalled storage; skipped")
)

// boundedProbeInputReadable runs probeReadableCheck within the bounds above
// and returns its error, or a storage-problem error when it was skipped,
// timed out, or abandoned because ctx ended.
func boundedProbeInputReadable(ctx context.Context, filePath string) error {
	// One read of each setting: the lingering goroutine must release the slot
	// it took, not whatever the variables hold by the time its syscall returns.
	slots, check, timeout := probeReadableSlots, probeReadableCheck, probeReadableTimeout
	select {
	case slots <- struct{}{}:
	default:
		return errProbeReadableBusy
	}
	done := make(chan error, 1)
	go func() {
		err := check(filePath)
		// Free the slot before publishing: a caller that receives the
		// answer and immediately checks again must find it available.
		<-slots
		done <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errProbeReadableTimeout
	case <-ctx.Done():
		return fmt.Errorf("storage check abandoned: %w", ctx.Err())
	}
}

// probeInputReadableBytes is how much probeInputReadable reads at each end of
// the file: enough to touch real storage, small next to ffprobe's own reads.
const probeInputReadableBytes = 64 << 10

// probeInputReadable reports why this process cannot read filePath, or nil
// when it can. It reads the start and the end of the file, where container
// headers and indexes (an MP4 moov atom written last) live. An empty file is
// readable: its emptiness is a content problem.
func probeInputReadable(filePath string) error {
	f, err := fspath.Open(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filePath)
	}
	buf := make([]byte, probeInputReadableBytes)
	if _, err := f.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if tail := info.Size() - probeInputReadableBytes; tail > 0 {
		if _, err := f.ReadAt(buf, tail); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}
	return nil
}

// ProbePrimaryVideoTrack runs a bounded metadata-only FFprobe and returns the
// first playable video stream using the scanner's authoritative normalization.
// It does not scan packets or persist any result.
func ProbePrimaryVideoTrack(ctx context.Context, ffprobePath, filePath string) (models.VideoTrack, error) {
	return mediaprobe.ProbePrimaryVideoTrack(ctx, ffprobePath, filePath)
}

// FFprobePathFromFFmpeg derives the sibling ffprobe binary path from a configured ffmpeg path.
func FFprobePathFromFFmpeg(ffmpegPath string) string {
	return mediaprobe.FFprobePathFromFFmpeg(ffmpegPath)
}

// convertProbeData transforms raw ffprobe JSON output into ProbeData.
func convertProbeData(raw *ffprobeOutput) *ProbeData {
	return convertProbeDataForKind(raw, false)
}

func convertProbeDataForKind(raw *ffprobeOutput, audioMedia bool) *ProbeData {
	pd := &ProbeData{
		Container: containerForFile(raw.Format.FormatName, raw.Format.Filename),
	}

	if duration, ok := durationFromProbeMetadata(raw); ok {
		pd.Duration = duration
	}

	pd.Bitrate = formatBitrateKbps(raw)

	for _, s := range raw.Streams {
		switch s.CodecType {
		case "video":
			// Embedded cover art is a "video" stream to ffprobe, but it is a
			// still image, not a playable video track. Recording it as one
			// misreports the file twice: an audio file with a cover picks up a
			// video track and stops satisfying MediaFile.IsAudioOnly, so the
			// planner routes an audiobook through the video path; and when the
			// picture is ordered ahead of the real stream, the flat
			// codec_video/resolution/hdr columns describe the poster instead of
			// the movie. Audiobook/podcast containers often carry unflagged
			// image artwork streams (attached_pic=0); skip those too so the
			// file does not look like legacy attached-picture video on rescan.
			if !mediaprobe.IsPrimaryVideoStream(s) || (audioMedia && models.IsImageVideoCodec(s.CodecName)) {
				continue
			}
			track := videoTrackFromStream(s, len(pd.VideoTracks) == 0)
			pd.VideoTracks = append(pd.VideoTracks, track)
			if pd.CodecVideo == "" {
				pd.CodecVideo = s.CodecName
				pd.Resolution = ResolutionLabel(s.Width, s.Height)
				pd.HDR = isHDR(s.ColorTransfer) || track.DVProfile > 0 || track.HDR10Plus
			}
		case "audio":
			track := AudioTrackInfo{
				Title:         firstNonEmpty(s.Tags["title"], s.CodecLongName, strings.ToUpper(s.CodecName)),
				EmbeddedTitle: s.Tags["title"],
				// Preserve BCP 47 region and script subtags (for example pt-BR
				// versus pt-PT) just as we do for subtitle tracks.
				Language:   lang.CompatibleTag(s.Tags["language"]),
				Codec:      s.CodecName,
				Profile:    s.Profile,
				Layout:     s.ChannelLayout,
				Channels:   s.Channels,
				Bitrate:    mediaprobe.StreamBitrateKbps(s),
				SampleRate: parseNumeric(s.SampleRate),
				BitDepth:   parseBitDepth(s),
				Default:    s.Disposition.Default == 1,
			}
			pd.AudioTracks = append(pd.AudioTracks, track)
			if pd.CodecAudio == "" {
				pd.CodecAudio = s.CodecName
				pd.AudioChannels = s.Channels
			}
		case "subtitle":
			track := SubtitleTrackInfo{
				ContainerTrackID: canonicalContainerTrackID(string(s.ID)),
				Index:            s.Index,
				Codec:            s.CodecName,
				Language:         lang.CompatibleTag(s.Tags["language"]),
				Title:            firstNonEmpty(s.Tags["title"], strings.ToUpper(s.CodecName)),
				EmbeddedTitle:    s.Tags["title"],
				Resolution:       subtitleResolutionLabel(s),
				Forced:           s.Disposition.Forced == 1,
				Default:          s.Disposition.Default == 1,
				HearingImpaired:  s.Disposition.HearingImpaired == 1,
			}
			pd.SubtitleTracks = append(pd.SubtitleTracks, track)
		}
	}

	// Tools that re-encode a file often copy the old statistics tags with it.
	// A video track cannot outweigh its file, so such a rate is unknown.
	for i := range pd.VideoTracks {
		if pd.Bitrate > 0 && pd.VideoTracks[i].Bitrate > pd.Bitrate {
			pd.VideoTracks[i].Bitrate = 0
		}
	}

	pd.FormatTags = formatTags(raw)
	chapterLimit := float64(pd.Duration)
	if audioMedia || !hasVideoStream(raw.Streams) {
		chapterLimit = applyAudioProbeDetails(pd, raw)
	}
	pd.Chapters = normalizeChapters(raw.Chapters, chapterLimit)

	return pd
}

func videoTrackFromStream(s ffprobeStream, isPrimary bool) VideoTrackInfo {
	normalized := mediaprobe.NormalizeVideoTrack(s)
	if !isPrimary {
		// Only the primary stream's frame is read, and only its HDR10+ status
		// is used, so a later stream is never left for a backfill that would
		// not read it either.
		normalized.HDR10PlusUnchecked = false
		// FFprobe reads the buffer only for the primary video stream.
		normalized.MaxDecPicBuffering = nil
	}
	return VideoTrackInfo{
		Title:               normalized.Title,
		Codec:               normalized.Codec,
		DolbyVision:         normalized.DolbyVision,
		DVProfile:           normalized.DVProfile,
		DVLevel:             normalized.DVLevel,
		DVBLCompatID:        normalized.DVBLCompatID,
		DVConfigPresent:     normalized.DVConfigPresent,
		DVBLCompatIDPresent: normalized.DVBLCompatIDPresent,
		DVBLPresent:         normalized.DVBLPresent,
		DVRPUPresent:        normalized.DVRPUPresent,
		DVELPresent:         normalized.DVELPresent,
		DVEnhancementLayer:  normalized.DVEnhancementLayer,
		HDR10Plus:           normalized.HDR10Plus,
		Profile:             normalized.Profile,
		Level:               normalized.Level,
		Width:               normalized.Width,
		Height:              normalized.Height,
		AspectRatio:         normalized.AspectRatio,
		Interlaced:          normalized.Interlaced,
		FrameRate:           normalized.FrameRate,
		Bitrate:             normalized.Bitrate,
		BitrateRead:         normalized.BitrateRead,
		VideoRange:          normalized.VideoRange,
		VideoRangeType:      normalized.VideoRangeType,
		ColorRange:          normalized.ColorRange,
		FrameColorRange:     normalized.FrameColorRange,
		ColorPrimaries:      normalized.ColorPrimaries,
		ColorSpace:          normalized.ColorSpace,
		ColorTransfer:       normalized.ColorTransfer,
		BitDepth:            normalized.BitDepth,
		PixelFormat:         normalized.PixelFormat,
		ReferenceFrames:     normalized.ReferenceFrames,
		MaxDecPicBuffering:  normalized.MaxDecPicBuffering,
		HDR10PlusUnchecked:  normalized.HDR10PlusUnchecked,
	}
}

// applyAudioProbeDetails populates PreciseDuration and AudioDetails on pd from
// raw and returns the chapter-limit duration (precise when valid, else whole
// seconds). Used both for audio-only containers and for audiobook files that
// carry an unflagged video stream such as chapter artwork.
func applyAudioProbeDetails(pd *ProbeData, raw *ffprobeOutput) float64 {
	limit := float64(pd.Duration)
	if d := parseFloat(raw.Format.Duration); durationIsPositiveFinite(d) && d <= maxReasonableAudioDurationSeconds {
		pd.PreciseDuration = d
		limit = d
	}
	pd.AudioDetails = audioFileDetails(raw)
	return limit
}

// audioFileDetails reads what an audio-only file's probe says beyond the flat
// fields, the way Audiobookshelf 2.38 reads its probe (server/utils/prober.js
// parseProbeData and scanner/MediaProbeData.js): the default audio stream
// (the only one, else the first marked default, else the first) supplies the
// bit rate, time base, channel layout and language; the first video stream,
// an attached picture in an audio file, names the cover art codec; and the
// meta tags come from the format's tags, or from the default audio stream's
// when the format has none (an Ogg file's Vorbis comments). A file without an
// audio stream gets only its format and cover art.
func audioFileDetails(raw *ffprobeOutput) *models.AudioFileDetails {
	var audio *ffprobeStream
	coverArt := ""
	for i := range raw.Streams {
		s := &raw.Streams[i]
		switch s.CodecType {
		case "audio":
			if audio == nil || (s.Disposition.Default == 1 && audio.Disposition.Default != 1) {
				audio = s
			}
		case "video":
			if coverArt == "" {
				coverArt = s.CodecName
			}
		}
	}
	details := &models.AudioFileDetails{
		Version:          models.AudioFileDetailsVersion,
		Format:           firstNonEmpty(raw.Format.FormatLongName, "Unknown"),
		EmbeddedCoverArt: coverArt,
	}
	tags := raw.Format.Tags
	if audio != nil {
		details.BitRate = audioStreamBitRate(*audio, raw.Format.BitRate)
		details.TimeBase = audio.TimeBase
		details.ChannelLayout = strings.SplitN(audio.ChannelLayout, "(", 2)[0]
		details.Language = normalizeFormatTags(audio.Tags)["language"]
		if len(tags) == 0 {
			tags = audio.Tags
		}
	}
	normalized := normalizeFormatTags(tags)
	for _, tag := range models.AudioMetaTagSources {
		for _, src := range tag.Sources {
			if v := normalized[src]; v != "" {
				if details.Tags == nil {
					details.Tags = make(map[string]string)
				}
				details.Tags[src] = v
			}
		}
	}
	return details
}

// audioStreamBitRate is an audio stream's bit rate in bits per second, read
// as Audiobookshelf reads it (prober.js tryGrabBitRate, then MediaProbeData's
// fallback to the container's): the stream's own; for a stream without tags,
// the container's; else its BPS statistics tag, else NUMBER_OF_BYTES over a
// DURATION given in plain seconds, else 112000. A stream or BPS rate of zero
// also falls back to the container's. 0 when the container has none.
func audioStreamBitRate(s ffprobeStream, formatBitRate string) int64 {
	if bps, ok := absNumber(s.BitRate); ok {
		return cmp.Or(int64(bps), absBitRate(formatBitRate))
	}
	if len(s.Tags) == 0 {
		return absBitRate(formatBitRate)
	}
	tag := func(names ...string) string {
		for _, name := range names {
			if v := s.Tags[name]; v != "" {
				return v
			}
		}
		return ""
	}
	if bps, ok := absNumber(tag("BPS", "BPS-eng", "BPS_eng")); ok {
		return cmp.Or(int64(bps), absBitRate(formatBitRate))
	}
	seconds, okSeconds := absNumber(tag("DURATION", "DURATION-eng", "DURATION_eng"))
	bytes, okBytes := absNumber(tag("NUMBER_OF_BYTES", "NUMBER_OF_BYTES-eng", "NUMBER_OF_BYTES_eng"))
	if okSeconds && okBytes && seconds > 0 {
		if bps := int64(math.Floor(bytes * 8 / seconds)); bps != 0 {
			return bps
		}
	}
	return 112000
}

// absBitRate is a container bit rate as Audiobookshelf reads it; 0 when
// absent or not a number.
func absBitRate(value string) int64 {
	bps, _ := absNumber(value)
	return int64(bps)
}

// absNumber reads a probe value the way Audiobookshelf's prober tests one
// (value && !isNaN(value)): a non-empty decimal number, surrounding spaces
// allowed. ok is false for an empty or non-numeric value.
func absNumber(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// formatTags returns the file-level tags. Ogg (Vorbis, Opus) stores its
// Vorbis comments per stream, so ffprobe reports a book's title, artist and
// narrator on the audio stream and leaves format.tags empty; there the first
// audio stream fills the keys format.tags lacks. Other containers' stream
// tags (language, handler_name) describe the track, not the file.
func formatTags(raw *ffprobeOutput) map[string]string {
	tags := normalizeFormatTags(raw.Format.Tags)
	if detectContainer(raw.Format.FormatName) != containerOgg {
		return tags
	}
	for _, s := range raw.Streams {
		if s.CodecType != "audio" {
			continue
		}
		for k, v := range normalizeFormatTags(s.Tags) {
			if _, ok := tags[k]; !ok {
				if tags == nil {
					tags = make(map[string]string, len(s.Tags))
				}
				tags[k] = v
			}
		}
		break
	}
	return tags
}

const (
	maxReasonableMediaDurationSeconds = 100_000
	// Corroborated metadata and packet-derived durations have stronger evidence
	// than a lone container timestamp, so they may use the same bounded ceiling
	// as long-form audio. This supports multi-day video without accepting the
	// multi-year timelines seen in malformed containers.
	maxValidatedMediaDurationSeconds = 1_000_000
	// Audio-only files (audiobooks, podcasts) legitimately exceed the video
	// ceiling, but still need a cap so malformed containers cannot persist
	// multi-year durations.
	maxReasonableAudioDurationSeconds = maxValidatedMediaDurationSeconds

	longVideoDurationAbsoluteToleranceSeconds = 1
	longVideoDurationRelativeTolerance        = 0.001

	// trackSpanToleranceSeconds and trackSpanRelativeTolerance bound how far
	// a container duration and a track length may differ and still count as
	// the same end: a subtitle track's length ends at its last cue while the
	// container rounds to its last block, which can differ by a few seconds.
	trackSpanToleranceSeconds  = 5
	trackSpanRelativeTolerance = 0.01
	// trackSpanShortfallSeconds is how far video and audio may fall short of
	// the container before their span replaces it. It is far below the
	// tolerance: a transcode's playlist lists two-second segments to the
	// stored duration, and every one past the streams' end is a segment
	// FFmpeg never writes.
	trackSpanShortfallSeconds = 1
)

// formatBitrateKbps is the container's overall bitrate without attachments.
// Matroska has no bitrate field, so FFmpeg derives bit_rate from the file
// size and duration, which counts attached files such as the fonts fansub
// releases embed. Those are read once at load, not streamed, and counting
// them can double a file's rate and push it past a client's bandwidth limit.
func formatBitrateKbps(raw *ffprobeOutput) int {
	bps, err := strconv.ParseInt(raw.Format.BitRate, 10, 64)
	if err != nil || bps <= 0 {
		return 0
	}
	var attachmentBytes int64
	for _, s := range raw.Streams {
		if s.CodecType == "attachment" && s.ExtradataSize > 0 {
			attachmentBytes += s.ExtradataSize
		}
	}
	if duration := parseFloat(raw.Format.Duration); attachmentBytes > 0 && durationIsPositiveFinite(duration) {
		if streamBps := bps - int64(float64(attachmentBytes)*8/duration); streamBps > 0 {
			bps = streamBps
		}
	}
	return int(bps / 1000)
}

func durationFromProbeMetadata(raw *ffprobeOutput) (int, bool) {
	if raw == nil {
		return 0, false
	}

	formatDuration := parseFloat(raw.Format.Duration)
	if !hasVideoStream(raw.Streams) &&
		durationIsPositiveFinite(formatDuration) && formatDuration <= maxReasonableAudioDurationSeconds {
		return truncatedDuration(formatDuration), true
	}
	if durationIsReasonable(formatDuration) && !durationLooksImplausible(raw, formatDuration) {
		if span, ok := audioVideoSpan(raw, formatDuration); ok && !durationLooksImplausible(raw, span) {
			// Rounded up: the container's length no longer covers a partial
			// last second, and truncating it would drop that segment from a
			// transcode's playlist.
			return int(math.Ceil(span)), true
		}
		return truncatedDuration(formatDuration), true
	}

	for _, stream := range raw.Streams {
		if !mediaprobe.IsPrimaryVideoStream(stream) {
			continue
		}
		streamDuration := parseFloat(stream.Duration)
		if durationIsReasonable(streamDuration) && !durationLooksImplausible(raw, streamDuration) {
			return truncatedDuration(streamDuration), true
		}
		duration := durationAfterStart(streamDuration, parseFloat(stream.StartTime))
		if duration > 0 && !durationLooksImplausible(raw, duration) {
			return truncatedDuration(duration), true
		}
	}

	duration := durationAfterStart(formatDuration, parseFloat(raw.Format.StartTime))
	if duration > 0 && !durationLooksImplausible(raw, duration) {
		return truncatedDuration(duration), true
	}
	if duration, ok := corroboratedLongVideoDuration(raw, formatDuration); ok {
		return truncatedDuration(duration), true
	}
	return 0, false
}

// audioVideoSpan returns how long a video file's video and audio run when a
// subtitle or other non-A/V track is what made formatDuration longer. A
// container duration covers every track (Matroska's segment duration does),
// so a subtitle track that runs past the film, such as one holding its cue
// list twice, stretches it, and every consumer of the stored duration (seek
// previews, runtime, progress) then reaches past the end of the video.
//
// It answers only when every primary video and audio track reports a
// length, the longest falls short of formatDuration by more than a second,
// and another track that ends after them accounts for formatDuration. A
// missing or unparseable length is unknown, not short, and the last
// condition keeps track lengths that understate the media (stale Matroska
// statistics tags) from shortening a file on their own: with nothing else
// explaining the container duration, it stands.
//
// A track that starts late ends at its offset plus its length. Muxers
// disagree on whether a DURATION tag already counts that offset (ffmpeg
// writes the end, mkvmerge the span), so video and audio take the later
// reading, which can only keep a duration longer, and another track
// accounts for the container duration under either reading.
func audioVideoSpan(raw *ffprobeOutput, formatDuration float64) (float64, bool) {
	tolerance := max(trackSpanToleranceSeconds, formatDuration*trackSpanRelativeTolerance)
	formatStart := parseFloat(raw.Format.StartTime)
	// accountedEnd is the latest end among the tracks that account for the
	// container duration, and nearEnd the latest among those that end within
	// trackSpanToleranceSeconds of it.
	var audioVideo, accountedEnd, nearEnd float64
	hasVideo := false
	for _, stream := range raw.Streams {
		length, known := trackLength(stream)
		end := max(0, parseFloat(stream.StartTime)-formatStart) + length
		switch {
		case mediaprobe.IsPrimaryVideoStream(stream) || stream.CodecType == "audio":
			if !known {
				return 0, false
			}
			hasVideo = hasVideo || stream.CodecType == "video"
			audioVideo = max(audioVideo, end)
		case stream.CodecType == "video":
			// Attached pictures carry no timeline.
		case known && (math.Abs(formatDuration-length) <= tolerance || math.Abs(formatDuration-end) <= tolerance):
			accountedEnd = max(accountedEnd, end)
			if math.Abs(formatDuration-end) <= trackSpanToleranceSeconds {
				nearEnd = max(nearEnd, end)
			}
		}
	}
	shortfall := formatDuration - audioVideo
	if !hasVideo || accountedEnd <= audioVideo || !durationIsPositiveFinite(audioVideo) || shortfall <= trackSpanShortfallSeconds {
		return 0, false
	}
	// A shortfall inside the tolerance needs a track that ends with the
	// container, within 5 s before or after it, not just within the relative
	// tolerance (72 s on a two-hour file): otherwise video and audio tags
	// that understate a long file by seconds would shorten it whenever a
	// subtitle ends a little after them.
	if shortfall <= tolerance && nearEnd <= audioVideo {
		return 0, false
	}
	return audioVideo, true
}

// trackLength is a stream's own length: ffprobe's duration when it reports
// one, else the DURATION statistics tag Matroska muxers write per track.
// ffprobe names a tag with a language DURATION-<language>; with several, the
// longest counts, and one that does not parse leaves the length unknown.
func trackLength(stream ffprobeStream) (float64, bool) {
	if duration := parseFloat(stream.Duration); durationIsPositiveFinite(duration) {
		return duration, true
	}
	var length float64
	for key, value := range stream.Tags {
		key = strings.ToUpper(key)
		if key != "DURATION" && !strings.HasPrefix(key, "DURATION-") {
			continue
		}
		parsed, ok := parseMatroskaTagDuration(value)
		if !ok {
			return 0, false
		}
		length = max(length, parsed)
	}
	return length, length > 0
}

// parseMatroskaTagDuration parses a Matroska DURATION tag,
// HH:MM:SS.nnnnnnnnn.
func parseMatroskaTagDuration(value string) (float64, bool) {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, errH := strconv.Atoi(parts[0])
	minutes, errM := strconv.Atoi(parts[1])
	seconds, errS := strconv.ParseFloat(parts[2], 64)
	if errH != nil || errM != nil || errS != nil || hours < 0 || minutes < 0 || minutes >= 60 || seconds < 0 || seconds >= 60 {
		return 0, false
	}
	duration := float64(hours)*3600 + float64(minutes)*60 + seconds
	return duration, durationIsPositiveFinite(duration)
}

// corroboratedLongVideoDuration accepts an extended-range video duration only
// when the container and the primary video stream independently report nearly the
// same value. A small absolute/relative tolerance covers container rounding
// and stream-boundary differences without trusting a lone malformed timeline.
func corroboratedLongVideoDuration(raw *ffprobeOutput, formatDuration float64) (float64, bool) {
	if raw == nil {
		return 0, false
	}

	for _, stream := range raw.Streams {
		if !mediaprobe.IsPrimaryVideoStream(stream) {
			continue
		}
		streamDuration := parseFloat(stream.Duration)
		formatStart := parseFloat(raw.Format.StartTime)
		streamStart := parseFloat(stream.StartTime)

		// Some MPEG-TS/HLS timelines report duration as an absolute end
		// timestamp. Use normalized spans to reconcile raw end timestamps that
		// disagree, or when matching timestamps have a dominant start offset that
		// strongly indicates the absolute-end shape. Ordinary non-zero starts remain
		// part of an already corroborated raw duration.
		normalizedFormatDuration := durationAfterStartWithinValidatedLimit(
			formatDuration,
			formatStart,
		)
		normalizedStreamDuration := durationAfterStartWithinValidatedLimit(
			streamDuration,
			streamStart,
		)
		rawDurationsAgree := longVideoDurationsAgree(formatDuration, streamDuration)
		normalizedDurationsAgree := longVideoDurationsAgree(normalizedFormatDuration, normalizedStreamDuration)
		matchingAbsoluteEnds := rawDurationsAgree &&
			durationHasDominantStartOffset(formatDuration, formatStart) &&
			durationHasDominantStartOffset(streamDuration, streamStart)
		if normalizedDurationsAgree && (!rawDurationsAgree || matchingAbsoluteEnds) &&
			!durationLooksImplausible(raw, normalizedFormatDuration) {
			return normalizedFormatDuration, true
		}
		if matchingAbsoluteEnds {
			// Dominant starts identify the raw values as absolute end
			// timestamps. If their normalized spans do not corroborate, reject
			// the metadata for packet repair instead of persisting an inflated
			// raw end timestamp.
			return 0, false
		}

		if rawDurationsAgree &&
			!durationLooksImplausible(raw, formatDuration) {
			return formatDuration, true
		}
		return 0, false
	}

	return 0, false
}

func longVideoDurationsAgree(first, second float64) bool {
	if first <= maxReasonableMediaDurationSeconds ||
		!durationIsWithinValidatedLimit(first) ||
		!durationIsWithinValidatedLimit(second) {
		return false
	}
	tolerance := max(
		longVideoDurationAbsoluteToleranceSeconds,
		max(first, second)*longVideoDurationRelativeTolerance,
	)
	return math.Abs(first-second) <= tolerance
}

// durationHasDominantStartOffset identifies the conservative absolute-end
// shape where the start timestamp occupies at least half of the reported end.
// Smaller starts are common media offsets and cannot disambiguate a duration
// field from an absolute end timestamp.
func durationHasDominantStartOffset(end, start float64) bool {
	return start > 0 && end > start && start >= end-start
}

func durationLooksImplausible(raw *ffprobeOutput, duration float64) bool {
	if raw == nil {
		return false
	}
	size := int64(parseFloat(raw.Format.Size))
	return models.VideoDurationImplausible(duration, size, hasVideoStream(raw.Streams))
}

func durationAfterStart(end, start float64) float64 {
	if start <= 0 || end <= start {
		return 0
	}
	duration := end - start
	if !durationIsReasonable(duration) {
		return 0
	}
	return duration
}

func durationAfterStartWithinValidatedLimit(end, start float64) float64 {
	if start <= 0 || end <= start {
		return 0
	}
	duration := end - start
	if !durationIsWithinValidatedLimit(duration) {
		return 0
	}
	return duration
}

func durationIsReasonable(duration float64) bool {
	return durationIsPositiveFinite(duration) && duration <= maxReasonableMediaDurationSeconds
}

func durationIsWithinValidatedLimit(duration float64) bool {
	return durationIsPositiveFinite(duration) && duration <= maxValidatedMediaDurationSeconds
}

func durationIsPositiveFinite(duration float64) bool {
	return duration > 0 && !math.IsNaN(duration) && !math.IsInf(duration, 0)
}

func roundedDuration(duration float64) int {
	return max(1, int(math.Round(duration)))
}

func truncatedDuration(duration float64) int {
	return max(1, int(duration))
}

func hasVideoStream(streams []ffprobeStream) bool {
	return slices.ContainsFunc(streams, mediaprobe.IsPrimaryVideoStream)
}

func primaryVideoFrameRate(streams []ffprobeStream) (string, bool) {
	for _, stream := range streams {
		if mediaprobe.IsPrimaryVideoStream(stream) {
			return stream.AvgFrameRate, true
		}
	}
	return "", false
}

// frameSideDataProbeTimeout bounds each first-frame read that looks for HDR10+
// metadata. A 4K HEVC frame decodes in well under a second; the margin covers
// slow network storage and the longer read of a stream that starts mid-GOP.
const frameSideDataProbeTimeout = 30 * time.Second

// applyPrimaryVideoFrameSideData reads the first decoded frame of the primary
// video stream when that stream is PQ, and records the frame's side data and
// color range on the stream so normalization can see HDR10+ metadata and the
// range the decoder takes from the bitstream. Only the primary stream is
// checked because it is the one playback and the badges describe.
//
// A failed frame read is not fatal: the file keeps its stream-level facts,
// plays and labels as HDR10, and stays unchecked, so the HDR10+ backfill reads
// it again. A failure is never stored as "not HDR10+", because a misbehaving
// ffprobe would otherwise mark every file that way. A canceled or expired
// caller context is returned, so a half-finished probe is not stored.
func applyPrimaryVideoFrameSideData(ctx context.Context, ffprobePath, filePath string, streams []ffprobeStream, opening []openingFrame) error {
	for i := range streams {
		if !mediaprobe.IsPrimaryVideoStream(streams[i]) {
			continue
		}
		if !mediaprobe.NeedsFrameSideData(streams[i]) {
			return nil
		}
		// Only reuse a decoded frame from the primary stream. Otherwise
		// keep the separate first-packet probe and its longer retries.
		var frame firstVideoFrame
		var err error
		if len(opening) == 1 && opening[0].MediaType == codecTypeVideo && opening[0].Index != nil &&
			*opening[0].Index == streams[i].Index && (streams[i].CodecName == "hevc" || streams[i].CodecName == "h264") {
			frame = firstVideoFrame{ColorRange: opening[0].ColorRange, SideData: opening[0].SideDataList}
		} else {
			frame, err = probeFirstVideoFrame(ctx, ffprobePath, filePath, strconv.Itoa(streams[i].Index))
		}
		// A separate tail read may have been canceled after FFprobe
		// returned the opening frame.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			slog.WarnContext(ctx, "scanner: could not read the first video frame to check for HDR10+; the HDR10+ backfill will read it again",
				"component", "scanner",
				"path", filePath,
				"error", err,
			)
			return nil
		}
		streams[i].FrameSideDataList = frame.SideData
		streams[i].FrameColorRange = frame.ColorRange
		streams[i].FrameSideDataRead = true
		return nil
	}
	return nil
}

var (
	// errFrameSideDataTimeout reports a first-frame read that did not finish
	// within frameSideDataProbeTimeout.
	errFrameSideDataTimeout = errors.New("first video frame read timed out")
	// errNoFrameDecoded reports an ffprobe run that returned no frame, as for
	// a stream whose first packet does not decode on its own.
	errNoFrameDecoded = errors.New("ffprobe returned no decoded video frame")
)

// firstVideoFrame is what the scanner reads from a stream's first decoded
// frame.
type firstVideoFrame struct {
	// SideData is the side data FFmpeg attached to the frames read.
	SideData []ffprobeSideData
	// ColorRange is the first frame's range, which the decoder takes from
	// the bitstream before the container's tag. Empty when FFmpeg reported
	// none.
	ColorRange string
}

// probeFirstVideoFrame decodes the first frame of the stream that
// streamSpecifier selects and returns its side data and color range.
//
// One packet normally decodes to the first frame. A stream whose first packet
// does not decode on its own, such as one that starts mid-GOP, is read again
// over frameSideDataFallbackPackets. When its first keyframe lies further in,
// a last read goes up to frameSideDataLongGOPPackets and stops at the first
// decoded frame before the stream counts as having no frame.
func probeFirstVideoFrame(ctx context.Context, ffprobePath, filePath, streamSpecifier string) (firstVideoFrame, error) {
	frame, err := probeFirstVideoFramePackets(ctx, ffprobePath, filePath, streamSpecifier, 1, false)
	if errors.Is(err, errNoFrameDecoded) {
		frame, err = probeFirstVideoFramePackets(ctx, ffprobePath, filePath, streamSpecifier, frameSideDataFallbackPackets, false)
	}
	if errors.Is(err, errNoFrameDecoded) {
		frame, err = probeFirstVideoFramePackets(ctx, ffprobePath, filePath, streamSpecifier, frameSideDataLongGOPPackets, true)
	}
	return frame, err
}

const (
	// frameSideDataFallbackPackets is the second read's packet budget: about
	// a second of video, enough to reach a keyframe in common GOP layouts.
	frameSideDataFallbackPackets = 24
	// frameSideDataLongGOPPackets is the last read's packet budget. It covers
	// the longest default keyframe interval of common encoders (x264 and x265
	// use 250 frames). The read stops at the first decoded frame, so it reads
	// and decodes only a few packets past the first keyframe; decoding all
	// 300 packets of a 4K stream would take most of frameSideDataProbeTimeout.
	frameSideDataLongGOPPackets = 300
)

// probeFirstVideoFramePackets reads up to packets packets of the stream and
// returns the frames ffprobe decoded from them. With stopAtFirstFrame it stops
// ffprobe as soon as the first decoded frame is written, which ffprobe does
// while it is still reading.
func probeFirstVideoFramePackets(ctx context.Context, ffprobePath, filePath, streamSpecifier string, packets int, stopAtFirstFrame bool) (firstVideoFrame, error) {
	probeCtx, cancel := context.WithTimeout(ctx, frameSideDataProbeTimeout)
	defer cancel()
	cmd := fspath.CommandContext(probeCtx, ffprobePath,
		"-v", "error",
		"-read_intervals", "%+#"+strconv.Itoa(packets),
		"-select_streams", streamSpecifier,
		"-show_frames",
		"-show_entries", "frame=media_type,color_range:frame_side_data=side_data_type",
		"-print_format", "json",
		filePath,
	)
	// As for the other ffprobe runs: a wrapper's child dies with it, and a
	// child that still holds stdout cannot keep the read open past its deadline.
	cmd.WaitDelay = defaultProbeLimits.waitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return firstVideoFrame{}, fmt.Errorf("opening ffprobe frame output for %s: %w", filePath, err)
	}
	if err := cmd.Start(); err != nil {
		processmetrics.Record(processmetrics.Probe, nil, err, probeCtx.Err())
		return firstVideoFrame{}, fmt.Errorf("ffprobe frame side data failed for %s: %w", filePath, err)
	}
	// WaitDelay does not reach a pipe read before Wait, so the deadline
	// closes it too, for a child that outlives the killed ffprobe.
	stopClose := context.AfterFunc(probeCtx, func() { _ = stdout.Close() })
	frames, parseErr := decodeProbeFrames(stdout, stopAtFirstFrame)
	stopped := stopAtFirstFrame && parseErr == nil && len(frames) > 0
	if stopped {
		cancel() // kills ffprobe and closes the pipe
	} else {
		// Drain the rest while Wait runs, as cmd.Output does: output after
		// the JSON cannot block ffprobe from exiting, and WaitDelay still
		// ends a read held open by a child that outlives it.
		go func() { _, _ = io.Copy(io.Discard, stdout) }()
	}
	stopClose()
	waitErr := cmd.Wait()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, waitErr, probeCtx.Err())
	switch {
	case stopped:
	case (waitErr != nil || parseErr != nil) && probeTimedOut(ctx, probeCtx):
		return firstVideoFrame{}, fmt.Errorf("%w after %s for %s", errFrameSideDataTimeout, frameSideDataProbeTimeout, filePath)
	case waitErr != nil:
		return firstVideoFrame{}, fmt.Errorf("ffprobe frame side data failed for %s: %w", filePath, waitErr)
	case parseErr != nil:
		return firstVideoFrame{}, fmt.Errorf("ffprobe frame side data JSON parse failed for %s: %w", filePath, parseErr)
	case len(frames) == 0:
		return firstVideoFrame{}, fmt.Errorf("%w for %s", errNoFrameDecoded, filePath)
	}
	frame := firstVideoFrame{ColorRange: frames[0].ColorRange}
	for _, decoded := range frames {
		frame.SideData = append(frame.SideData, decoded.SideDataList...)
	}
	return frame, nil
}

type openingFrame struct {
	probeFrame
	Index     *int   `json:"stream_index"`
	MediaType string `json:"media_type"`
}

type probeFrame struct {
	ColorRange   string            `json:"color_range"`
	SideDataList []ffprobeSideData `json:"side_data_list"`
}

// decodeProbeFrames reads the frames array of ffprobe's JSON output as it
// arrives. With firstOnly it returns once the first frame is complete.
func decodeProbeFrames(r io.Reader, firstOnly bool) ([]probeFrame, error) {
	dec := json.NewDecoder(r)
	if err := expectJSONDelim(dec, '{'); err != nil {
		return nil, err
	}
	var frames []probeFrame
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return frames, err
		}
		if key != "frames" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return frames, err
			}
			continue
		}
		if err := expectJSONDelim(dec, '['); err != nil {
			return frames, err
		}
		for dec.More() {
			var frame probeFrame
			if err := dec.Decode(&frame); err != nil {
				return frames, err
			}
			frames = append(frames, frame)
			if firstOnly {
				return frames, nil
			}
		}
		if err := expectJSONDelim(dec, ']'); err != nil {
			return frames, err
		}
	}
	return frames, expectJSONDelim(dec, '}')
}

func expectJSONDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if tok != want {
		return fmt.Errorf("unexpected JSON token %v, want %v", tok, want)
	}
	return nil
}

// probeVideoPacketDuration derives a duration for files whose duration
// metadata is unusable by scanning video packet timestamps. It intentionally
// demuxes the whole file: the timestamps being repaired are the same ones
// ffprobe would need for reliable interval seeking, so sampling cannot be
// trusted here. The repair layer keeps this one-shot per file.
func probeVideoPacketDuration(
	ctx context.Context,
	ffprobePath string,
	filePath string,
	frameRate string,
	timeout time.Duration,
	waitDelay time.Duration,
) (int, error) {
	packetCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := fspath.CommandContext(packetCtx, ffprobePath,
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "packet=pts_time",
		"-of", "csv=p=0",
		filePath,
	)
	cmd.WaitDelay = waitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, fmt.Errorf("opening ffprobe packet output: %w", err)
	}
	if err := cmd.Start(); err != nil {
		processmetrics.Record(processmetrics.Probe, nil, err, packetCtx.Err())
		return 0, fmt.Errorf("starting ffprobe packet scan: %w", err)
	}

	// WaitDelay does not reach a pipe read before Wait, so the deadline
	// closes it too, for a child that outlives the killed ffprobe.
	stopClose := context.AfterFunc(packetCtx, func() { _ = stdout.Close() })
	duration := estimateVideoPacketDuration(stdout, frameRate)
	stopClose()
	waitErr := cmd.Wait()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, waitErr, packetCtx.Err())
	// A deadline that closed the pipe may have cut the read short, so its
	// estimate is not trusted even when ffprobe itself exited cleanly.
	if probeTimedOut(ctx, packetCtx) {
		return 0, fmt.Errorf("%w: packet scan of %s did not finish within %s", errProbeTimeout, filePath, timeout)
	}
	if err := waitErr; err != nil {
		return 0, fmt.Errorf("ffprobe packet scan failed for %s: %w", filePath, err)
	}
	return duration, nil
}

func estimateVideoPacketDuration(reader io.Reader, frameRate string) int {
	scanner := bufio.NewScanner(reader)
	packetCount := 0
	minTimestamp := math.Inf(1)
	maxTimestamp := math.Inf(-1)

	for scanner.Scan() {
		value := strings.TrimSpace(scanner.Text())
		if value == "" {
			continue
		}
		packetCount++
		timestamp, err := strconv.ParseFloat(value, 64)
		if err != nil {
			continue
		}
		minTimestamp = min(minTimestamp, timestamp)
		maxTimestamp = max(maxTimestamp, timestamp)
	}

	packetSpan := 0.0
	if !math.IsInf(minTimestamp, 1) && !math.IsInf(maxTimestamp, -1) {
		span := maxTimestamp - minTimestamp
		if durationIsWithinValidatedLimit(span) {
			packetSpan = span
		}
	}

	frameDuration := 0.0
	if fps := parseFrameRate(frameRate); fps > 0 && packetCount > 0 {
		frameDuration = float64(packetCount) / fps
	}

	best := packetSpan
	if packetSpan > maxReasonableMediaDurationSeconds &&
		durationIsReasonable(frameDuration) &&
		!longVideoDurationsAgree(packetSpan, frameDuration) {
		// A long PTS span is strong evidence only when a sane frame-count
		// estimate contradicts it. Malformed frame rates can produce finite but
		// unusable estimates and must not veto an otherwise valid packet span.
		best = 0
	}
	if durationIsReasonable(frameDuration) && frameDuration > best {
		best = frameDuration
	}
	if best <= 0 {
		return 0
	}
	return roundedDuration(best)
}

// parseFrameRate parses ffprobe's rational frame-rate shape ("30000/1001")
// or a plain float, returning 0 when unparsable. normalizeFrameRate formats
// the same parse for persistence; keep the parsing logic here only.
func parseFrameRate(raw string) float64 {
	raw = strings.TrimSpace(raw)
	parts := strings.SplitN(raw, "/", 2)
	if len(parts) != 2 {
		fps, _ := strconv.ParseFloat(raw, 64)
		return fps
	}
	numerator, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return 0
	}
	denominator, err := strconv.ParseFloat(parts[1], 64)
	if err != nil || denominator == 0 {
		return 0
	}
	return numerator / denominator
}

func parseNumeric(raw string) int {
	if raw == "" {
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return v
}

func parseFloat(raw string) float64 {
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0
	}
	return value
}

func normalizeChapters(raw []ffprobeChapter, limit float64) []ChapterInfo {
	if len(raw) == 0 {
		return []ChapterInfo{}
	}

	type chapterRange struct {
		title string
		start float64
		end   float64
	}

	ranges := make([]chapterRange, 0, len(raw))
	for _, chapter := range raw {
		start := parseFloat(string(chapter.StartTime))
		end := parseFloat(string(chapter.EndTime))
		if end <= 0 {
			end = parseFloat(string(chapter.End))
		}
		if start <= 0 {
			start = parseFloat(string(chapter.Start))
		}
		if limit > 0 {
			if start < 0 {
				start = 0
			}
			if end > limit {
				end = limit
			}
		}
		if end <= start {
			continue
		}

		title := strings.TrimSpace(firstNonEmpty(
			chapter.Tags["title"],
			chapter.Tags["TITLE"],
		))
		ranges = append(ranges, chapterRange{
			title: title,
			start: start,
			end:   end,
		})
	}

	if len(ranges) == 0 {
		return []ChapterInfo{}
	}

	slices.SortStableFunc(ranges, func(a, b chapterRange) int {
		switch {
		case a.start < b.start:
			return -1
		case a.start > b.start:
			return 1
		case a.end < b.end:
			return -1
		case a.end > b.end:
			return 1
		default:
			return 0
		}
	})

	chapters := make([]ChapterInfo, 0, len(ranges))
	for i, chapter := range ranges {
		end := chapter.end
		if i+1 < len(ranges) && ranges[i+1].start < end {
			end = ranges[i+1].start
		}
		if end <= chapter.start {
			continue
		}

		title := chapter.title
		if title == "" {
			title = fmt.Sprintf("Chapter %02d", len(chapters)+1)
		}
		chapters = append(chapters, ChapterInfo{
			Index:        len(chapters),
			Title:        title,
			StartSeconds: chapter.start,
			EndSeconds:   end,
			Source:       chapterSourceEmbedded,
		})
	}

	return chapters
}

func parseBitDepth(s ffprobeStream) int {
	if v := parseNumeric(string(s.BitsPerRawSample)); v > 0 {
		return v
	}
	return parseNumeric(string(s.BitsPerSample))
}

func subtitleResolutionLabel(s ffprobeStream) string {
	if s.Width <= 0 || s.Height <= 0 {
		return ""
	}
	return fmt.Sprintf("%dx%d", s.Width, s.Height)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// ResolutionLabel converts video dimensions to the standard resolution label
// stored on media_files.resolution. Uses upper-bound bucketing (similar to
// Jellyfin) checking both width and height, which correctly handles
// ultra-wide and non-standard aspect ratios. Admin Insights classifies
// delivered frames with it so source and output share one scale.
func ResolutionLabel(width, height int) string {
	switch {
	case width <= 0 && height <= 0:
		return ""
	case width <= 854 && height <= 480:
		return "480p"
	case width <= 1280 && height <= 962:
		return "720p"
	case width <= 2560 && height <= 1440:
		return "1080p"
	case width <= 4096 && height <= 3072:
		return "2160p"
	case width <= 8192 && height <= 6144:
		return "4320p"
	default:
		return "2160p"
	}
}

// isHDR checks whether the color transfer characteristic indicates HDR content.
func isHDR(colorTransfer string) bool {
	ct := strings.ToLower(colorTransfer)
	return strings.Contains(ct, "smpte2084") || strings.Contains(ct, "arib-std-b67")
}

// normalizeFormatTags lowercases tag keys so callers can look up
// "title", "artist", "album" without worrying about ffprobe's mixed-case
// output. Trims whitespace from values.
func normalizeFormatTags(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return out
}

// containerForFile is detectContainer refined by the file's extension where
// the format name alone is ambiguous. FFprobe names both MPEG-TS (188-byte
// packets) and Blu-ray/AVCHD BDAV streams (192-byte packets, .m2ts/.mts)
// "mpegts", but a client that plays .ts progressively cannot be assumed to
// read BDAV, so those files report "m2ts" and direct play only to clients
// that claim that container.
func containerForFile(formatName, filePath string) string {
	container := detectContainer(formatName)
	if container == containerMPEGTS {
		switch strings.ToLower(filepath.Ext(filePath)) {
		case ".m2ts", ".mts":
			return containerBDAV
		}
	}
	return container
}

const (
	containerMPEGTS = "ts"
	containerBDAV   = "m2ts"
	containerOgg    = "ogg"
)

// Names ffprobe gives its container demuxers, as they appear in format_name
// and as its -f option takes them.
const (
	demuxerMatroska = "matroska"
	demuxerMOV      = "mov"
	demuxerAVI      = "avi"
	demuxerMPEGTS   = "mpegts"
	demuxerASF      = "asf"
	demuxerFLV      = "flv"
	demuxerOgg      = "ogg"
)

// detectContainer maps ffprobe format names to common container names.
func detectContainer(formatName string) string {
	// ffprobe format_name can contain multiple names separated by commas
	// e.g. "mov,mp4,m4a,3gp,3g2,mj2"
	parts := strings.Split(formatName, ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		switch p {
		case "matroska", "webm":
			return containerMKV
		case "mov", "mp4", "m4a":
			return "mp4"
		case "avi":
			return "avi"
		case "mpegts":
			return containerMPEGTS
		case "flv":
			return "flv"
		case "ogg":
			return containerOgg
		case "wmv", "asf":
			return "wmv"
		}
	}
	// Fallback: return first part
	if len(parts) > 0 && parts[0] != "" {
		return strings.TrimSpace(parts[0])
	}
	return formatName
}

// FFprobe emits MP4 track IDs as hexadecimal strings. Keep a canonical decimal
// identifier for players using container IDs; absent IDs must never be guessed.
func canonicalContainerTrackID(raw string) string {
	raw = strings.TrimSpace(raw)
	base := 10
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		raw = raw[2:]
		base = 16
	}
	id, err := strconv.ParseUint(raw, base, 32)
	if err != nil || id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}
