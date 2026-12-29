package hls

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"sync"
)

// Bounds of what one epoch's FFmpeg may put in the log.
const (
	maxLogLines = 20
	// maxTail is how many recognized lines are kept to explain an exit.
	maxTail = 6
	// maxPartial bounds a line FFmpeg has not ended yet.
	maxPartial = 4096
)

// FFmpeg reads only standard input, so its arguments hold no address. Its
// messages can still quote what a stream carries: service and provider
// names, metadata, an address a stream announces. Rather than scrub free
// text, which always misses a form, only messages of known shapes are
// logged: each shape is fixed text with numbers in it. Every other line is
// counted and logged as a count.
var (
	// ffmpegErrorText is the text FFmpeg gives its own error codes
	// (av_err2str), the only text a message may end with.
	ffmpegErrorText = `(?:` + strings.Join([]string{
		`Invalid data found when processing input`, `End of file`, `Immediate exit requested`,
		`Input/output error`, `Operation not permitted`, `Cannot allocate memory`, `Invalid argument`,
		`Broken pipe`, `No space left on device`, `Resource temporarily unavailable`,
		`Generic error in an external library`, `Bug detected, please report the issue`,
		`Connection reset by peer`, `Connection timed out`, `Operation timed out`,
		`Decoder not found`, `Encoder not found`, `Error number -?\d+ occurred`,
	}, `|`) + `)`
	ffmpegComponent = `(?:\[[a-z0-9_]{1,32} @ 0x[0-9a-f]{1,16}\] )?`
	ffmpegShapes    = []string{
		`non-existing [PS]PS \d+ referenced`,
		`decode_slice_header error`,
		`no frame!`,
		`mmco: unref short failure`,
		`Missing reference picture, default is \d+`,
		`reference picture missing during reorder`,
		`number of reference frames \(\d+\+\d+\) exceeds max \(\d+; probably corrupt input\), discarding one`,
		`Invalid frame dimensions \d+x\d+\.`,
		`ac-tex damaged at \d+ \d+`,
		`Warning MVs not available`,
		`concealing \d+ DC, \d+ AC, \d+ MV errors in [IPB] frame`,
		`Last message repeated \d+ times`,
		`Packet corrupt \(stream = \d+, dts = -?\d+\)\.?`,
		`PES packet size mismatch`,
		`Timestamps are unset in a packet for stream \d+\.(?: This is deprecated and will stop working in the future\. Fix your code to set the timestamps properly)?`,
		`Non-monotonic DTS; previous: -?\d+, current: -?\d+; changing to -?\d+\. This may result in incorrect timestamps in the output file\.`,
		`Application provided invalid, non monotonically increasing dts to muxer in stream \d+: -?\d+ >= -?\d+`,
		`Invalid data found when processing input`,
		`Error while decoding stream #\d+:\d+: Invalid data found when processing input`,
		`Error muxing a packet`,
		`Conversion failed!`,
		`Past duration \d+\.\d+ too large`,
		`Invalid NAL unit size \(\d+ > \d+\)\.`,
		`Error splitting the input into NAL units\.`,
		`S302 non PCM mode with data type \d+ not supported`,
		`Header missing`,
		`Error while opening encoder for output stream #\d+:\d+ - maybe incorrect parameters such as bit_rate, rate, width or height`,
		`Device creation failed: -?\d+\.`,
		`Generic error in an external library`,
		`No NVENC capable devices found`,
		`Cannot load lib[a-z0-9_]{1,32}\.so(?:\.\d+){0,3}`,
		`Task finished with error code: -?\d+ \(` + ffmpegErrorText + `\)`,
		`Terminating thread with return code -?\d+ \(` + ffmpegErrorText + `\)`,
		`Error during demuxing: ` + ffmpegErrorText,
		`Error retrieving a packet from demuxer: ` + ffmpegErrorText,
		`Nothing was written into output file, because at least one of its streams received no packets\.`,
	}
	ffmpegShape = regexp.MustCompile(`^` + ffmpegComponent + `(?:` + strings.Join(ffmpegShapes, `|`) + `)$`)
)

// diskFullText is what FFmpeg says when the scratch's disk is full; it is
// looked for in every line, and logged as this text alone.
const diskFullText = "No space left on device"

// recognize returns the line as it may be logged, or false.
func recognize(raw string) (string, bool) {
	line := strings.TrimSpace(raw)
	if strings.Contains(line, diskFullText) {
		return diskFullText, true
	}
	if ffmpegShape.MatchString(line) {
		return line, true
	}
	return "", false
}

// stderrLog is FFmpeg's standard error: lines of known shapes logged, up to
// maxLogLines an epoch, the others counted, and the last recognized lines
// kept to explain an exit.
type stderrLog struct {
	logger *slog.Logger
	attrs  []any

	mu         sync.Mutex
	partial    []byte
	lines      int
	dropped    int // recognized, past maxLogLines
	unknown    int // not of a known shape
	tail       []string
	full       bool // the disk under the scratch filled
	overlength bool // the line being read is too long to be a known shape
}

func newStderrLog(logger *slog.Logger, attrs ...any) *stderrLog {
	return &stderrLog{logger: logger, attrs: attrs}
}

func (s *stderrLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			s.partial = append(s.partial, p...)
			if len(s.partial) > maxPartial {
				// Too long for any shape: what matters is a disk-full in it.
				if bytes.Contains(s.partial, []byte(diskFullText)) {
					s.full = true
				}
				s.partial, s.overlength = s.partial[:0], true
			}
			break
		}
		s.partial = append(s.partial, p[:i]...)
		s.lineLocked(string(s.partial))
		s.partial, s.overlength = s.partial[:0], false
		p = p[i+1:]
	}
	return n, nil
}

func (s *stderrLog) lineLocked(raw string) {
	if strings.TrimSpace(raw) == "" {
		return
	}
	line, ok := recognize(raw)
	if s.overlength {
		ok = false
	}
	if line == diskFullText {
		s.full = true
	}
	if !ok {
		s.unknown++
		return
	}
	s.tail = append(s.tail, line)
	if len(s.tail) > maxTail {
		s.tail = s.tail[1:]
	}
	if s.lines >= maxLogLines {
		s.dropped++
		return
	}
	s.lines++
	s.logger.Warn("live packager", append(append([]any{}, s.attrs...), "ffmpeg", line)...)
}

// close flushes a last partial line and says how many lines were not
// logged.
func (s *stderrLog) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.partial) > 0 {
		s.lineLocked(string(s.partial))
		s.partial = nil
	}
	if s.dropped > 0 || s.unknown > 0 {
		s.logger.Warn("live packager: FFmpeg messages not logged",
			append(append([]any{}, s.attrs...), "beyond_limit", s.dropped, "unrecognized", s.unknown)...)
		s.dropped, s.unknown = 0, 0
	}
}

// lastLines is the end of what FFmpeg said, recognized lines only, and how
// many it said that are not shown.
func (s *stderrLog) lastLines() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := strings.Join(s.tail, " | ")
	if s.unknown > 0 {
		if out != "" {
			out += " | "
		}
		out += "other messages not shown"
	}
	return out
}

func (s *stderrLog) diskFull() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.full
}
