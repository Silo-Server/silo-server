package scanner

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

var errContainerProbe = errors.New("container probe needs FFprobe")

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
		!limits.unsettledTailFails && len(limits.inputOptions) == 0 && limits.probe == defaultProbeLimits.probe
}

type containerRead struct {
	probe       *mediaprobe.ContainerProbe
	whole       bool
	verifiedEnd float64
}

type preverifiedTail struct {
	format      string
	verifiedEnd float64
	ok          bool
}

func readProbeContainer(ctx context.Context, path, format string, tailSeek *float64) (containerRead, os.FileInfo, error) {
	return readBoundedProbeFile(ctx, path, func(r io.ReaderAt, size int64) (containerRead, error) {
		res := mediaprobe.ProbeContainer(r, size, format, truncatedTailSeconds, tailSeek)
		return containerRead{
			probe:       res.Probe,
			whole:       res.Whole,
			verifiedEnd: res.VerifiedEnd,
		}, nil
	}, true)
}

func tryContainerProbe(ctx context.Context, ffprobePath, path string, readFrameSideData bool) *ProbeData {
	probe, _ := tryContainerProbeWithTail(ctx, ffprobePath, path, readFrameSideData)
	return probe
}

func tryContainerProbeWithTail(ctx context.Context, ffprobePath, path string, readFrameSideData bool) (*ProbeData, preverifiedTail) {
	format := containerProbeFormat(path)
	if format == "" || ctx.Err() != nil {
		return nil, preverifiedTail{}
	}
	result, info, err := readProbeContainer(ctx, path, format, nil)
	if err != nil || !result.whole || ctx.Err() != nil {
		return nil, preverifiedTail{}
	}
	refs, ok := ffprobeDecoderRefs(ctx, ffprobePath)
	if !ok {
		return nil, preverifiedTail{}
	}
	tail := preverifiedTail{format: format, verifiedEnd: result.verifiedEnd, ok: true}
	p := result.probe
	if p == nil {
		return nil, tail
	}
	primary := false
	for i := range p.Streams {
		s := &p.Streams[i]
		if !mediaprobe.IsPrimaryVideoStream(*s) {
			continue
		}
		if !primary && readFrameSideData && mediaprobe.NeedsFrameSideData(*s) {
			return nil, tail
		}
		primary = true
		s.Refs = refs
	}
	if !primary || !durationIsReasonable(p.Duration) {
		return nil, tail
	}
	bps := float64(info.Size()) * 8 * 1e6 / math.Round(p.Duration*1e6)
	if bps <= 0 || bps >= math.MaxInt64 {
		return nil, tail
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
		return nil, tail
	}
	return probe, tail
}

func probeSeconds(value float64) string { return strconv.FormatFloat(value, 'f', 6, 64) }

// FFprobe <= 8.0 reported the decoder default in refs; 8.1 only prints it
// on frame reads. Read the banner once per binary revision to keep that
// persisted field identical. Wrappers keep the usual subprocess behavior.
type ffprobeRevision struct {
	path string
	info os.FileInfo
	refs int
	ok   bool
}

var (
	lastFFprobeRevision atomic.Pointer[ffprobeRevision]
	ffprobeVersionRead  singleflight.Group
)

func ffprobeDecoderRefs(ctx context.Context, path string) (int, bool) {
	resolved, err := exec.LookPath(fspath.Decode(path))
	if err != nil {
		return 0, false
	}
	info, err := os.Stat(resolved) //nolint:gosec // Executable path configured by the operator.
	if err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	if cached := lastFFprobeRevision.Load(); cached != nil && cached.matches(resolved, info) {
		return cached.refs, cached.ok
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
			cmd := fspath.CommandContext(checkCtx, fspath.Encode(resolved), "-version")
			cmd.Stdout, cmd.WaitDelay = out, 100*time.Millisecond
			err := cmd.Run()
			processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, checkCtx.Err())
			if err != nil {
				return revision, nil
			}
			revision.refs, revision.ok = parseFFprobeDecoderRefs(out.buf.String())
		}
		lastFFprobeRevision.Store(revision)
		return revision, nil
	})
	select {
	case result := <-wait:
		revision, ok := result.Val.(*ffprobeRevision)
		if !ok || !revision.matches(resolved, info) {
			return 0, false
		}
		return revision.refs, revision.ok
	case <-ctx.Done():
		return 0, false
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

func parseFFprobeDecoderRefs(banner string) (int, bool) {
	version, ok := strings.CutPrefix(banner, "ffprobe version ")
	if !ok {
		return 0, false
	}
	major, tail, ok := strings.Cut(strings.TrimPrefix(version, "n"), ".")
	if !ok || len(tail) < 2 || tail[1] != '.' && tail[1] != ' ' && tail[1] != '-' {
		return 0, false
	}
	switch major + "." + tail[:1] {
	case "6.1", "7.1", "8.0":
		return 1, true
	case "8.1":
		return 0, true
	default:
		return 0, false
	}
}
