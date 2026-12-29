package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

var errContainerProbe = errors.New("container probe needs FFprobe")

var containerRevisionOpens = fspath.NewOpenLimit(cap(containerProbeReadSlots))

func containerProbeFormat(filePath string) string {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".mkv", ".webm":
		return mediaprobe.MatroskaFormat
	case ".mp4", ".m4v", ".mov":
		return mediaprobe.MP4Format
	default:
		return ""
	}
}

func canReadContainer(ffprobePath, path string, limits probeLimits) bool {
	base := filepath.Base(ffprobePath)
	return (base == "ffprobe" || base == "ffprobe.exe") && !fspath.IsRelayed(path) &&
		len(limits.inputOptions) == 0 && limits.probe == defaultProbeLimits.probe
}

type preverifiedTail struct {
	info   os.FileInfo
	format string
	from   float64
	end    float64
	whole  bool
	seek   float64
	readPQ bool
}

func probeFileInfo(ctx context.Context, path string) (os.FileInfo, error) {
	statCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return containerRevisionOpens.StatOpenContext(statCtx, path)
}

func (t preverifiedTail) matches(info os.FileInfo) bool {
	return t.info != nil && info != nil && info.Size() == t.info.Size() &&
		info.ModTime().Equal(t.info.ModTime()) && fspath.SameFile(info, t.info)
}

func (t preverifiedTail) sameFile(ctx context.Context, path string) bool {
	info, err := probeFileInfo(ctx, path)
	return err == nil && t.matches(info)
}

// changed reports a different size or modification time. A failed stat or
// another inode is not proof: a mount can be busy, and SMB, FUSE and mergerfs
// can renumber an unchanged file. Those only make the hint unusable.
func (t preverifiedTail) changed(ctx context.Context, path string) bool {
	info, err := probeFileInfo(ctx, path)
	return err == nil && t.differs(info)
}

// recheck returns errMP4Changed for a changed file, and errContainerProbe when
// the hint can no longer be trusted and FFprobe has to read the file itself.
func (t preverifiedTail) recheck(ctx context.Context, path string) error {
	info, err := probeFileInfo(ctx, path)
	switch {
	case err == nil && t.matches(info):
		return nil
	case err == nil && t.differs(info):
		return errMP4Changed
	default:
		return errContainerProbe
	}
}

func (t preverifiedTail) differs(info os.FileInfo) bool {
	return t.info != nil && info != nil &&
		(info.Size() != t.info.Size() || !info.ModTime().Equal(t.info.ModTime()))
}

func readProbeContainer(ctx context.Context, path, format string) (mediaprobe.ContainerProbeResult, os.FileInfo, error) {
	// The bounded reader can time out while the worker is still running.
	// Cancel parser work as soon as that happens or the caller gives up. The
	// deadline also tells the parser when to hand a slow read to FFprobe.
	parseCtx, cancel := context.WithTimeout(ctx, containerProbeTimeout)
	defer cancel()
	return readBoundedProbeFile(ctx, path, func(r io.ReaderAt, size int64) (mediaprobe.ContainerProbeResult, error) {
		return mediaprobe.ProbeContainer(parseCtx, r, size, format, truncatedTailSeconds, nil), nil
	}, true)
}

// A supported MP4 can use FFprobe for a PQ frame or a tail that exceeds
// the native reader's byte budget. errContainerProbe requests the full
// FFprobe fallback, optionally carrying a native tail verdict.
func tryContainerProbeWithTail(ctx context.Context, ffprobePath, path string, limits probeLimits, readFrameSideData bool) (*ProbeData, preverifiedTail, error) {
	format := containerProbeFormat(path)
	if format == "" || ctx.Err() != nil {
		return nil, preverifiedTail{}, errContainerProbe
	}
	// Wrappers and unsupported versions always need FFprobe. Check the
	// binary before reading the container or walking its indexed tail.
	revision, ok := readFFprobeRevision(ctx, ffprobePath)
	if !ok {
		return nil, preverifiedTail{}, errContainerProbe
	}
	result, info, err := readProbeContainer(ctx, path, format)
	if err != nil || ctx.Err() != nil {
		return nil, preverifiedTail{}, errContainerProbe
	}
	// Playback repair has a shorter deadline. A slow tail read must
	// not cost it the opening metadata it could already have saved.
	if readFrameSideData && revision.tailPacket && result.PacketSeek > 0 {
		return nil, preverifiedTail{
			info: info, format: format, seek: result.PacketSeek,
			readPQ: revision.pqFrame,
		}, errContainerProbe
	}
	if !result.Whole && result.Probe == nil {
		return nil, preverifiedTail{}, errContainerProbe
	}
	tail := preverifiedTail{info: info, format: format, from: result.VerifiedFrom, end: result.VerifiedEnd, whole: result.Whole}
	if !tail.sameFile(ctx, path) {
		return nil, preverifiedTail{}, errContainerProbe
	}
	p := result.Probe
	if p == nil || !durationIsReasonable(p.Duration) || format == mediaprobe.MatroskaFormat && needsMatroskaTrackTimes(p) {
		return nil, tail, errContainerProbe
	}
	primary := false
	for i := range p.Streams {
		s := &p.Streams[i]
		if !mediaprobe.IsPrimaryVideoStream(*s) {
			continue
		}
		var opening []openingFrame
		if !primary && format == mediaprobe.MP4Format && tail.whole && parseFloat(s.StartTime)-p.Start >= 5 {
			// The index proves the sample exists but it may not decode.
			// Keep the native facts for the other tracks on success.
			deep, err := probeDelayedPicture(ctx, ffprobePath, path, s.Index)
			if err != nil {
				return nil, preverifiedTail{}, err
			}
			if err := tail.recheck(ctx, path); err != nil {
				return nil, preverifiedTail{}, err
			}
			if deep == nil || !sameVideoTrack(*s, deep.Streams[0]) {
				// Keep the opening identity across the fallback, but require
				// FFprobe to check the end independently.
				return nil, preverifiedTail{info: info, format: format}, errContainerProbe
			}
			opening = deep.Frames
		}
		if !primary && readFrameSideData && mediaprobe.NeedsFrameSideData(*s) {
			// Keep the stream probe for Dolby Vision and other layouts.
			// Matroska stream and frame color tags can disagree.
			if format != mediaprobe.MP4Format || s.CodecName != "hevc" && len(opening) == 0 || len(s.SideDataList) != 0 {
				return nil, tail, errContainerProbe
			}
			if err := applyPrimaryVideoFrameSideData(ctx, ffprobePath, path, p.Streams, opening); err != nil {
				return nil, preverifiedTail{}, err
			}
			if !tail.sameFile(ctx, path) {
				return nil, preverifiedTail{}, errContainerProbe
			}
		}
		primary = true
		s.Refs = revision.refs
	}
	if !primary {
		return nil, tail, errContainerProbe
	}
	bps := float64(info.Size()) * 8 * 1e6 / math.Round(p.Duration*1e6)
	if bps <= 0 || bps >= math.MaxInt64 {
		return nil, tail, errContainerProbe
	}
	raw := ffprobeOutput{
		Format: ffprobeFormat{
			Filename: path, FormatName: format, Tags: p.Tags, Size: strconv.FormatInt(info.Size(), 10),
			Duration: probeSeconds(p.Duration), StartTime: probeSeconds(p.Start), BitRate: strconv.FormatInt(int64(bps), 10),
		},
		Streams: p.Streams,
	}
	for _, c := range p.Chapters {
		raw.Chapters = append(raw.Chapters, ffprobeChapter{
			StartTime: ffprobeScalarString(probeSeconds(c.Start)), EndTime: ffprobeScalarString(probeSeconds(c.End)),
			Tags: map[string]string{"title": c.Title},
		})
	}
	probe := convertProbeData(&raw)
	if probe.Duration == 0 || mergeMatroskaSubtitleTracks(p.MatroskaTracks, probe) != nil {
		return nil, tail, errContainerProbe
	}
	if !tail.whole {
		err := checkMediaReachesEnd(ctx, ffprobePath, path, &raw, limits, preverifiedTail{})
		if !tail.sameFile(ctx, path) {
			return nil, preverifiedTail{}, errContainerProbe
		}
		if err != nil {
			return nil, preverifiedTail{}, err
		}
	}
	return probe, tail, nil
}

// FFprobe can give a subtitle or attachment the container duration.
// When the media tags indicate an earlier end, audioVideoSpan needs
// FFprobe's track timestamps to decide whether to shorten the movie.
func needsMatroskaTrackTimes(p *mediaprobe.ContainerProbe) bool {
	var other, short bool
	for _, s := range p.Streams {
		if s.CodecType != codecTypeVideo && s.CodecType != codecTypeAudio {
			other = true
		} else if length, ok := trackLength(s); ok {
			if p.Duration-length < trackSpanShortfallSeconds {
				return false
			}
			short = true
		}
	}
	return other && short
}

// FFprobe can finish its first five seconds on audio alone. Recover
// missing video facts only after checking the tail with the original
// timestamps. A marked file still needs its independent packet check.
func recoverDelayedMP4Video(ctx context.Context, ffprobePath, path string, raw *ffprobeOutput, tail preverifiedTail, budget time.Duration) error {
	// Select a track by its index. The earliest picture in a movie
	// with multiple angles may belong to a different stream.
	const maxAngles = 4
	var delayed []int
	start, duration := parseFloat(raw.Format.StartTime), parseFloat(raw.Format.Duration)
	for i, s := range raw.Streams {
		if !mediaprobe.IsPrimaryVideoStream(s) || s.PixFmt != "" {
			continue
		}
		delay := parseFloat(s.StartTime) - start
		if delay >= 5 && delay < duration && mediaprobe.NormalizeVideoTrack(s).BitDepth == 0 {
			delayed = append(delayed, i)
			if len(delayed) == maxAngles {
				break
			}
		}
	}
	if len(delayed) == 0 {
		return nil
	}
	if !tail.whole {
		whole, err := tail.verifyMarkedMP4(ctx, ffprobePath, path)
		if err != nil || !whole {
			return err
		}
	}
	// Bound all optional picture reads together. The verified MP4
	// media fits within the container reader's 16 MiB limit.
	recoveryCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, i := range delayed {
		s := &raw.Streams[i]
		deep, err := probeDelayedPicture(recoveryCtx, ffprobePath, path, s.Index)
		if errors.Is(err, context.DeadlineExceeded) {
			// Keep the verified opening and any pictures already read
			// unless the scan itself reached its deadline.
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if deep == nil {
			continue
		}
		v := deep.Streams[0]
		if strconv.FormatInt(tail.info.Size(), 10) != raw.Format.Size {
			return errMP4Changed
		}
		if deep.Format.FormatName != raw.Format.FormatName || deep.Format.Size != raw.Format.Size ||
			deep.Format.StartTime != raw.Format.StartTime || deep.Format.Duration != raw.Format.Duration || !sameVideoTrack(*s, v) {
			err := verifyMP4Opening(recoveryCtx, ffprobePath, path, raw, i)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			continue
		}
		// Preserve FFprobe's original track identities, labels and side data.
		s.PixFmt, s.BitsPerRawSample = v.PixFmt, v.BitsPerRawSample
		s.Profile, s.Level, s.FieldOrder = v.Profile, v.Level, v.FieldOrder
		s.ColorRange, s.ColorSpace = v.ColorRange, v.ColorSpace
		s.ColorPrimaries, s.ColorTransfer = v.ColorPrimaries, v.ColorTransfer
		if raw.Frames == nil {
			raw.Frames = deep.Frames
		}
	}
	return nil
}

// A decoded picture can disagree with an MP4 sample entry. Keep the
// original fields if a second opening confirms them. Comparing size and
// mtime alone would miss a rewrite that restored the modification time.
func verifyMP4Opening(ctx context.Context, ffprobePath, path string, raw *ffprobeOutput, i int) error {
	opening, err := probeStreamMetadata(ctx, ffprobePath, path, defaultProbeLimits, preverifiedTail{})
	if ctx.Err() != nil {
		// The conflicting results could belong to different files. Retry
		// the scan later if the shared picture budget ran out.
		return errProbeTimeout
	}
	if err != nil {
		return err
	}
	if i >= len(opening.Streams) || !reflect.DeepEqual(raw.Format, opening.Format) || !reflect.DeepEqual(raw.Streams[i], opening.Streams[i]) {
		return errMP4Changed
	}
	return nil
}

// Marked files bypass the native reader at startup. Before extending
// analysis, require a complete media read on the same revision.
func (t preverifiedTail) verifyMarkedMP4(ctx context.Context, ffprobePath, path string) (bool, error) {
	if _, ok := readFFprobeRevision(ctx, ffprobePath); !ok {
		return false, nil
	}
	result, info, err := readProbeContainer(ctx, path, mediaprobe.MP4Format)
	if err != nil {
		// This read is optional. Keep FFprobe's metadata unless the scan
		// itself is over.
		return false, ctx.Err()
	}
	if t.differs(info) {
		return false, errMP4Changed
	}
	return result.Whole && t.matches(info), nil
}

func sameVideoTrack(s, v ffprobeStream) bool {
	id := canonicalContainerTrackID(string(s.ID))
	return id != "" && id == canonicalContainerTrackID(string(v.ID)) && mediaprobe.IsPrimaryVideoStream(v) &&
		v.Index == s.Index && v.CodecName == s.CodecName && v.StartTime == s.StartTime && v.Width == s.Width && v.Height == s.Height
}

var errMP4Changed = errors.New("MP4 changed during video analysis")

// A longer analysis can infer a pixel format from damaged packets. Require
// one clean decoded picture before trusting the additional stream fields.
func probeDelayedPicture(ctx context.Context, ffprobePath, path string, index int) (*ffprobeOutput, error) {
	runCtx, cancel := context.WithTimeout(ctx, frameSideDataProbeTimeout)
	defer cancel()
	cmd := fspath.CommandContext(runCtx, ffprobePath,
		"-v", "error", "-read_intervals", "%+#1", "-select_streams", strconv.Itoa(index),
		"-analyzeduration", "120000000", "-probesize", "16777216", "-err_detect", "explode",
		"-protocol_whitelist", "file", "-format_whitelist", mediacontainer.FormatWhitelist(),
		"-print_format", "json", "-show_entries",
		"format=format_name,size,start_time,duration:stream=index,id,codec_type,codec_name,width,height,start_time,"+
			"pix_fmt,bits_per_raw_sample,profile,level,field_order,color_range,color_space,color_primaries,color_transfer:"+
			"frame=media_type,stream_index,color_range:frame_side_data=side_data_type", path)
	cmd.WaitDelay = defaultProbeLimits.waitDelay
	out := cappedBuffer{limit: truncationReadMaxOutput}
	diagnostics := cappedBuffer{limit: truncationReadMaxOutput}
	cmd.Stdout, cmd.Stderr = &out, &diagnostics
	err := cmd.Run()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, runCtx.Err())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if accessErr := probeStderrAccessFailure(diagnostics.buf.Bytes()); accessErr != nil {
		return nil, accessErr
	}
	if err != nil || diagnostics.buf.Len() > 0 {
		// An optional read cannot turn a successful opening into a rejection.
		return nil, nil
	}
	var deep ffprobeOutput
	if json.Unmarshal(out.buf.Bytes(), &deep) != nil || len(deep.Streams) != 1 || len(deep.Frames) != 1 ||
		deep.Frames[0].MediaType != codecTypeVideo || deep.Frames[0].Index == nil || *deep.Frames[0].Index != index {
		return nil, nil
	}
	return &deep, nil
}

func probeSeconds(value float64) string { return strconv.FormatFloat(value, 'f', 6, 64) }

// FFprobe <= 8.0 reported the decoder default in refs; 8.1 only prints it
// on frame reads. Check this and support for reporting metadata before
// a packet seek once per binary revision. Wrappers keep the usual behavior.
type ffprobeRevision struct {
	path       string
	info       os.FileInfo
	refs       int
	tailPacket bool
	pqFrame    bool
	ok         bool
}

var (
	lastFFprobeRevision atomic.Pointer[ffprobeRevision]
	ffprobeVersionRead  singleflight.Group
)

func readFFprobeRevision(ctx context.Context, path string) (*ffprobeRevision, bool) {
	resolved, err := exec.LookPath(fspath.Decode(path))
	if err != nil {
		return nil, false
	}
	info, err := os.Stat(resolved) //nolint:gosec // Executable path configured by the operator.
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	if cached := lastFFprobeRevision.Load(); cached != nil && cached.matches(resolved, info) {
		return cached, cached.ok
	}
	key := resolved + "\x00" + info.ModTime().String() + "\x00" + strconv.FormatInt(info.Size(), 10)
	wait := ffprobeVersionRead.DoChan(key, func() (any, error) {
		if cached := lastFFprobeRevision.Load(); cached != nil && cached.matches(resolved, info) {
			return cached, nil
		}
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		revision := &ffprobeRevision{path: resolved, info: info}
		if nativeFFprobeBinary(resolved, info) {
			out := &cappedBuffer{limit: 16 << 10}
			cmd := fspath.CommandContext(checkCtx, fspath.Encode(resolved), "-v", "error", "-of", "json",
				"-show_entries", "program_version=version,silo_metadata_first,silo_pq_frame,silo_tail_packet")
			cmd.Stdout, cmd.WaitDelay = out, 100*time.Millisecond
			err := cmd.Run()
			processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, checkCtx.Err())
			if err != nil {
				return revision, nil
			}
			var result struct {
				Program struct {
					Version       string `json:"version"`
					MetadataFirst int    `json:"silo_metadata_first"`
					TailPacket    int    `json:"silo_tail_packet"`
					PQFrame       int    `json:"silo_pq_frame"`
				} `json:"program_version"`
			}
			if json.Unmarshal(out.buf.Bytes(), &result) == nil {
				revision.refs, revision.ok = parseFFprobeDecoderRefs(result.Program.Version)
				revision.tailPacket = result.Program.MetadataFirst == 1 && result.Program.TailPacket == 1
				revision.pqFrame = result.Program.PQFrame == 1
			}
		}
		lastFFprobeRevision.Store(revision)
		return revision, nil
	})
	select {
	case result := <-wait:
		revision, ok := result.Val.(*ffprobeRevision)
		if !ok || !revision.matches(resolved, info) {
			return nil, false
		}
		return revision, revision.ok
	case <-ctx.Done():
		return nil, false
	}
}

func (r *ffprobeRevision) matches(path string, info os.FileInfo) bool {
	return path == r.path && info.Size() == r.info.Size() && info.ModTime().Equal(r.info.ModTime()) && os.SameFile(info, r.info)
}

func nativeFFprobeBinary(path string, expected os.FileInfo) bool {
	f, err := os.Open(path) //nolint:gosec // Resolved executable configured by the operator.
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, expected) || !info.Mode().IsRegular() {
		return false
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	switch string(magic[:]) {
	case "\x7fELF", "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe", "\xca\xfe\xba\xbf":
		return true
	default:
		return string(magic[:2]) == "MZ"
	}
}

func parseFFprobeDecoderRefs(version string) (int, bool) {
	major, tail, ok := strings.Cut(strings.TrimPrefix(version, "n"), ".")
	if !ok {
		return 0, false
	}
	// The structured version can end at the minor number.
	if i := strings.IndexAny(tail, ". -"); i >= 0 {
		tail = tail[:i]
	}
	switch major + "." + tail {
	case "6.1", "7.1", "8.0":
		return 1, true
	case "8.1":
		return 0, true
	default:
		return 0, false
	}
}
