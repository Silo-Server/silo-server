package playback

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Most lines of a SubRip track are plain text, which FFmpeg copies into
// WebVTT as it is. An on-demand segment whose window holds only such lines is
// written here instead of starting an FFmpeg for it. Anything else in the
// window sends all of it to FFmpeg, so both ways give the same bytes.

// Longer texts and cues than these are left to FFmpeg, which has limits.
const (
	plainMaxText     = 64 << 10
	plainMaxDuration = time.Hour
)

// plainStyled matches styled text whose tags FFmpeg writes back as they are:
// lowercase, closed and not nested.
var plainStyled = regexp.MustCompile(`<i>([^<>]+)</i>|<b>([^<>]+)</b>|<u>([^<>]+)</u>`)

// plainWindowWebVTT returns the WebVTT FFmpeg converts a window's packets to,
// or false when any of them needs FFmpeg.
func plainWindowWebVTT(in *SubtitlePacketInput) ([]byte, bool) {
	if in.validate() != nil || in.Stream != nil || in.Track.CodecID != "S_TEXT/UTF8" ||
		in.Index.TimestampScale != int64(time.Millisecond) {
		return nil, false
	}
	var out bytes.Buffer
	out.WriteString("WEBVTT\n")
	var previous time.Duration
	for _, p := range in.Packets {
		// FFmpeg moves cues that start before zero or out of order.
		at := p.PTS - in.SourceStartTime
		if p.PTS < 0 || at < previous || at%time.Millisecond != 0 || !p.Standalone() || p.Duration > plainMaxDuration || len(p.Data) > plainMaxText {
			return nil, false
		}
		previous = at
		text := strings.ReplaceAll(string(p.Data), "\r\n", "\n")
		if !plainSubRip(text) {
			return nil, false
		}
		fmt.Fprintf(&out, "\n%s --> %s\n%s\n", webVTTTimestamp(at), webVTTTimestamp(at+p.Duration), text)
	}
	return out.Bytes(), true
}

// plainSubRip reports whether text is one FFmpeg copies unchanged: no markup,
// control character or byte order mark read backwards (U+FFFE), and no line that
// is blank or that starts or ends with a space.
func plainSubRip(text string) bool {
	special := func(r rune) bool {
		return r != '\n' && unicode.IsControl(r) || strings.ContainsRune("<>{}\\&\uFFFE", r)
	}
	if !utf8.ValidString(text) || strings.ContainsFunc(plainStyled.ReplaceAllString(text, "$1$2$3"), special) {
		return false
	}
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimSpace(line) == "" || strings.Trim(line, " ") != line {
			return false
		}
	}
	return true
}

// webVTTTimestamp formats d as FFmpeg's WebVTT muxer does, without the hours
// when there are none.
func webVTTTimestamp(d time.Duration) string {
	ms := d.Milliseconds()
	timestamp := fmt.Sprintf("%02d:%02d.%03d", ms/60_000%60, ms/1000%60, ms%1000)
	if hours := ms / 3_600_000; hours > 0 {
		return fmt.Sprintf("%02d:%s", hours, timestamp)
	}
	return timestamp
}
