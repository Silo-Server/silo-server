package playback

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/matroska"
)

// An on-demand window of plain SubRip or WebVTT cues can be written here
// when FFmpeg would produce the same bytes. One ineligible cue sends the
// whole window through FFmpeg.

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
	if in.validate() != nil || in.Stream != nil || in.Index.TimestampScale != int64(time.Millisecond) {
		return nil, false
	}
	codec := in.Track.CodecID
	webVTT := codec == matroska.CodecIDWebVTT || codec == matroska.CodecIDWebMWebVTT
	if codec != "S_TEXT/UTF8" && !webVTT {
		return nil, false
	}
	if webVTT {
		header := string(bytes.TrimRight(in.Track.CodecPrivate, "\r\n"))
		if in.Index.Container != embeddedsub.ContainerMatroska || len(in.Packets) == 0 ||
			in.SourceStartTime%time.Millisecond != 0 || header != "" && header != "WEBVTT" {
			return nil, false
		}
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
		data := p.Data
		if webVTT {
			if p.Duration%time.Millisecond != 0 || at > math.MaxInt64-p.Duration {
				return nil, false
			}
			var ok bool
			data, ok = p.WebVTTTextWithoutMetadata(codec)
			if !ok {
				return nil, false
			}
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		if !plainCueText(text) {
			return nil, false
		}
		fmt.Fprintf(&out, "\n%s --> %s\n%s\n", webVTTTimestamp(at), webVTTTimestamp(at+p.Duration), text)
	}
	return out.Bytes(), true
}

// plainCueText accepts the subset of SubRip and WebVTT text FFmpeg copies
// unchanged: simple styling, no control character or U+FFFE, and no blank
// lines or lines that start or end with a space.
func plainCueText(text string) bool {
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
