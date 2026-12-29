package tunerfixture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// FFmpeg makes channels' streams with FFmpeg: a moving test pattern with the
// channel's number and a running clock burned in, over a tone of the
// channel's own pitch, or a file looped as it is.
type FFmpeg struct {
	// Path is the FFmpeg binary.
	Path string
	// LoopFile is the transport stream file ProfileFile channels loop.
	LoopFile string
	// Text burns the channel's number and the clock in; it needs FFmpeg's
	// drawtext filter (CheckFFmpeg says whether it has one).
	Text bool
	Log  *slog.Logger
}

// ErrNoFFmpeg is FFmpeg not found where the fixture was told to look.
var ErrNoFFmpeg = errors.New("FFmpeg not found")

// CheckFFmpeg finds FFmpeg at path (a name on PATH or a file) and reports
// whether it has the drawtext filter.
func CheckFFmpeg(ctx context.Context, path string) (resolved string, drawtext bool, err error) {
	resolved, err = exec.LookPath(path)
	if err != nil {
		return "", false, fmt.Errorf("%w at %q: install FFmpeg or pass -ffmpeg with its path", ErrNoFFmpeg, path)
	}
	out, err := fspath.CommandContext(ctx, resolved, "-hide_banner", "-filters").Output()
	if err != nil {
		return "", false, fmt.Errorf("running %s -filters: %w", resolved, err)
	}
	return resolved, bytes.Contains(out, []byte(" drawtext ")), nil
}

// Args are the FFmpeg arguments of a channel's stream, written to standard
// output.
func (f FFmpeg) Args(ch Channel) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if ch.Profile == ProfileFile {
		return append(args, "-stream_loop", "-1", "-re", "-i", f.LoopFile, "-map", "0", "-c", "copy", "-f", "mpegts", "pipe:1")
	}
	size, rate, label := "1280x720", "30000/1001", "H.264 720p progressive, AAC"
	switch ch.Profile {
	case ProfileMPEG2:
		size, rate, label = "1920x1080", "60000/1001", "MPEG-2 1080i, AC-3"
	case ProfileH264Interlaced:
		size, rate, label = "1920x1080", "60000/1001", "H.264 1080i, AAC"
	case ProfileH264AC3:
		label = "H.264 720p progressive, AC-3"
	case ProfileOpenGOP:
		label = "H.264 720p open GOP, AAC"
	case ProfileAACLowRate:
		label = "H.264 720p progressive, AAC 24 kHz"
	case ProfileHEVC:
		rate, label = "50", "HEVC 720p SDR, AAC"
	case ProfileHEVCHDR:
		rate, label = "50", "HEVC 720p HDR10, E-AC-3"
	}
	tone := 300 + (ch.Index%20)*40
	args = append(args,
		"-re", "-f", "lavfi", "-i", "testsrc2=size="+size+":rate="+rate,
		"-re", "-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(tone)+":sample_rate=48000")
	var filters []string
	if f.Text {
		// The text is quoted for the filter graph: the clock's colons are
		// the expansion's own.
		filters = append(filters,
			"drawtext=text='CH "+ch.GuideNumber()+"  %{localtime}':fontsize=h/12:fontcolor=white:box=1:boxcolor=black@0.6:boxborderw=12:x=(w-tw)/2:y=h/8",
			"drawtext=text='"+label+"':fontsize=h/24:fontcolor=white:box=1:boxcolor=black@0.6:boxborderw=8:x=(w-tw)/2:y=h-h/6")
	}
	switch ch.Profile {
	case ProfileMPEG2:
		// 59.94 progressive frames woven into 29.97 interlaced ones, top
		// field first, coded as interlaced as broadcast is.
		filters = append(filters, "interlace=scan=tff")
		args = append(args, "-vf", strings.Join(filters, ","),
			"-c:v", "mpeg2video", "-b:v", "8M", "-maxrate", "8M", "-bufsize", "4M", "-g", "15", "-bf", "2",
			"-flags", "+ilme+ildct", "-top", "1", "-pix_fmt", "yuv420p",
			"-c:a", "ac3", "-b:a", "192k", "-ac", "2")
	case ProfileH264Interlaced:
		filters = append(filters, "interlace=scan=tff", "format=yuv420p")
		args = append(args, "-vf", strings.Join(filters, ","),
			"-c:v", "libx264", "-preset", "veryfast", "-flags", "+ilme+ildct", "-x264-params", "interlaced=1:tff=1:keyint=30:scenecut=0",
			"-b:v", "6M", "-maxrate", "6M", "-bufsize", "6M",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2")
	case ProfileOpenGOP:
		// B pictures, and an open group of pictures: after the first, every
		// keyframe is a recovery point, as some broadcasters send.
		filters = append(filters, "format=yuv420p")
		args = append(args, "-vf", strings.Join(filters, ","),
			"-c:v", "libx264", "-preset", "veryfast", "-bf", "3", "-x264-params", "keyint=60:min-keyint=60:scenecut=0:open-gop=1",
			"-b:v", "2500k", "-maxrate", "2500k", "-bufsize", "5M",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2")
	case ProfileHEVC, ProfileHEVCHDR:
		args = append(args, hevcArgs(ch.Profile, filters)...)
	default:
		audio := stereo("aac", "128k")
		switch ch.Profile {
		case ProfileH264AC3:
			audio = stereo("ac3", "192k")
		case ProfileAACLowRate:
			audio = append(stereo("aac", "64k"), "-ar", "24000")
		}
		filters = append(filters, "format=yuv420p")
		args = append(args, "-vf", strings.Join(filters, ","),
			"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0",
			"-b:v", "2500k", "-maxrate", "2500k", "-bufsize", "5M")
		args = append(args, audio...)
	}
	return append(args, "-f", "mpegts", "pipe:1")
}

// hevcArgs encode a channel of HEVC, with a keyframe every two seconds.
func hevcArgs(p Profile, filters []string) []string {
	x265, format, audio := "open-gop=0", "format=yuv420p", stereo("aac", "128k")
	if p == ProfileHEVCHDR {
		x265 = "open-gop=1:hdr10=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"
		format, audio = "format=yuv420p10le", stereo("eac3", "192k")
	}
	return append([]string{"-vf", strings.Join(append(filters, format), ","),
		"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=none:keyint=100:min-keyint=100:scenecut=0:repeat-headers=1:" + x265,
		"-b:v", "4M", "-maxrate", "4M", "-bufsize", "8M"}, audio...)
}

// stereo is the arguments of a stereo audio encode.
func stereo(codec, bitrate string) []string {
	return []string{"-c:a", codec, "-b:a", bitrate, "-ac", "2"}
}

// Source is the Source that runs FFmpeg.
func (f FFmpeg) Source() Source {
	log := f.Log
	if log == nil {
		log = slog.Default()
	}
	return func(ctx context.Context, ch Channel) (io.ReadCloser, error) {
		if ch.Profile == ProfileFile && f.LoopFile == "" {
			return nil, errors.New("a file channel needs -loop-file")
		}
		if seconds, ok := loopClipSeconds[ch.Profile]; ok {
			clip, err := f.loopClip(ctx, seconds)
			if err != nil {
				return nil, err
			}
			if ch.Profile == ProfileLoopClipFlagged {
				clip = append(seamFlag(), clip...)
			}
			return repeat(ctx, clip, time.Duration(seconds)*time.Second), nil
		}
		cmd := fspath.CommandContext(ctx, f.Path, f.Args(ch)...)
		stderr := &tail{limit: 4 << 10}
		cmd.Stderr = stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("starting FFmpeg: %w", err)
		}
		return &process{ReadCloser: stdout, wait: func() {
			err := cmd.Wait()
			if err != nil && ctx.Err() == nil {
				log.ErrorContext(ctx, "FFmpeg ended with an error", "channel", ch.Index, "err", err, "stderr", stderr.String())
			}
		}}, nil
	}
}

// process is FFmpeg's standard output; Close waits for the process, which
// the hub has stopped by then or which has ended by itself.
type process struct {
	io.ReadCloser
	wait func()
}

func (p *process) Close() error {
	p.wait()
	return nil
}

// tail keeps the last limit bytes written to it.
type tail struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
