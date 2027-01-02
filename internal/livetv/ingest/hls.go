package ingest

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A playlist source's channel may be segmented: its address answers with an
// HLS playlist of transport stream segments rather than with a transport
// stream. The playlist adapter decides by what the address answers
// (looksLikeHLS), follows a master playlist to one variant, and reads the
// media playlist's live window into one continuous transport stream
// (hlsInput), which is validated and handed to the feeder as any other. Sound
// with a playlist of its own is put into it on the way (hlsSound).
//
// Segments encrypted with AES-128 whose key is the key itself are fetched
// and decrypted (hlsKey). What a live playlist says of its channel can be a
// kind the server cannot play, livetv.ErrUnsupportedSource, and the feeder
// then marks the channel unplayable: segments in fragmented MP4 (a map tag),
// byte-range segments, other encryption (sample encryption, a key a DRM
// system delivers, a key at an address that is not http or https), and a
// master playlist that names only codecs the packager does not take.
//
// Anything else that is refused may be something else at the next start, and
// is livetv.ErrStreamUnreadable: a finished recording whatever its kind (an
// end-list tag, or a VOD playlist type, at open), which is how some sources
// say that a channel is off the air, a master playlist with no variant to
// read for another reason, a master that leads to another master, and a
// playlist that is broken or that this package cannot read within its
// bounds. A document that opens like a playlist but has neither variants nor
// a target duration (a list of channels) is one of these.

// Bounds of reading one HLS playlist, master or media.
const (
	// maxHLSPlaylistBytes bounds one playlist body. A live window of a few
	// minutes is a few kilobytes; this leaves room for a provider that
	// keeps hours of it.
	maxHLSPlaylistBytes = 4 << 20
	// maxHLSPlaylistLines bounds the lines of one playlist, blank ones
	// included.
	maxHLSPlaylistLines = 100_000
	// hlsKeptSegments is how many segments of a media playlist's window are
	// kept, the newest: a reader never starts further back than
	// liveStartSegments, and jumps forward when maxBehindSegments behind.
	hlsKeptSegments = 32
	// maxHLSVariants is how many variants of a master playlist are
	// considered; the rest are passed over.
	maxHLSVariants = 64
	// maxHLSAttributes bounds the attributes read from one tag.
	maxHLSAttributes = 32
	// minTargetDuration and maxTargetDuration clamp a playlist's target
	// duration where it sets the reader's timing.
	minTargetDuration = 1 * time.Second
	maxTargetDuration = 30 * time.Second
)

// hlsSniffBytes is how much of an answer is looked at to tell a playlist
// from a transport stream.
const hlsSniffBytes = 512

// looksLikeHLS reports whether the answer br begins is an HLS playlist: its
// first line, after a byte order mark and blank space, is the playlist
// header. A transport stream, an HTML page or any other document is not.
// It reads nothing from br; it peeks at most hlsSniffBytes.
func looksLikeHLS(br *bufio.Reader) bool {
	// Peek gives what it has on a short body.
	head, _ := br.Peek(hlsSniffBytes)
	// A byte order mark may stand alone on a line after blank ones.
	head = bytes.TrimLeft(trimBOM(bytes.TrimLeft(head, " \t\r\n")), " \t\r\n")
	return bytes.HasPrefix(head, []byte(headerTag))
}

// sniffPlaylist says what an answer that should be a playlist is, from what
// br holds: nil for a playlist; errDocument for a page or a message, as a
// channel off the air answers; livetv.ErrStreamUnreadable for anything
// else, another format's manifest among it. It peeks at the window
// isDocument reads and the manifest roots after it, and reads nothing.
func sniffPlaylist(br *bufio.Reader) error {
	if looksLikeHLS(br) {
		return nil
	}
	head, _ := br.Peek(manifestSniffBytes)
	if isDocument(head) {
		return errDocument
	}
	return livetv.ErrStreamUnreadable
}

// manifestSniffBytes is how much of an answer that is not a playlist is
// looked at, for another format's manifest root behind a long preamble.
const manifestSniffBytes = 4096

// hlsSegment is one segment of a media playlist.
type hlsSegment struct {
	seq int64
	// uri is nil for an address that cannot be parsed; its turn ends the
	// stream as an address the rule refuses.
	uri      *url.URL
	duration time.Duration
	gap      bool
	// key is the segment's encryption, nil when it is in the clear.
	key *hlsKey
	// date is the wall clock at its beginning, by the playlist's program dates,
	// zero without one. came is about when it began to come: as long before
	// the playlist did as the window is from there on.
	date, came time.Time
}

// hlsKey is a key tag's AES-128 encryption: where its key is, and its
// initialization vector when the tag gives one (otherwise the segment's
// media sequence number is).
type hlsKey struct {
	uri   *url.URL
	iv    [16]byte
	hasIV bool
}

// hlsMedia is a media playlist: its target duration, the window's first
// sequence number and length, and its newest segments.
type hlsMedia struct {
	target   time.Duration
	first    int64
	count    int64
	segments []hlsSegment
	ended    bool
}

// last is the sequence number of the window's newest segment; first-1 when
// the window is empty.
func (m *hlsMedia) last() int64 { return m.first + m.count - 1 }

// hlsVariant is one variant of a master playlist.
type hlsVariant struct {
	uri       *url.URL
	bandwidth int64
	codecs    string
	// audioGroup names the variant's alternative audio, when it has one.
	audioGroup string
	// sound is that audio's playlist, where the variant is without
	// (chooseVariant).
	sound *url.URL
}

// hlsPlaylist is a parsed playlist: a master (variants set) or a media
// playlist.
type hlsPlaylist struct {
	variants []hlsVariant
	// muxedAudio identifies groups with at least one rendition carried
	// in the variant, and sounds the playlist to read of each other group: its
	// default rendition, or its first.
	muxedAudio map[string]bool
	sounds     map[string]hlsRendition
	media      *hlsMedia
}

// hlsRendition is audio with a playlist of its own.
type hlsRendition struct {
	uri       *url.URL
	isDefault bool
}

// stamp says of a media playlist's segments when they came, of one that came at
// now.
func (p *hlsPlaylist) stamp(now time.Time) {
	if p.media == nil {
		return
	}
	for i := len(p.media.segments) - 1; i >= 0; i-- {
		seg := &p.media.segments[i]
		now = now.Add(-segmentDuration(*seg, p.media.target))
		seg.came = now
	}
}

// parseHLS reads an HLS playlist whose addresses resolve against base, the
// address it was fetched from after redirects. A live playlist of a kind the
// server cannot play is livetv.ErrUnsupportedSource, one it cannot read
// livetv.ErrStreamUnreadable; a failed read is mapped by readFailure.
func parseHLS(r io.Reader, base *url.URL) (*hlsPlaylist, error) {
	limited := &countingReader{r: io.LimitReader(r, maxHLSPlaylistBytes+1)}
	lines := newLineReader(limited, livetv.MaxPlaylistLineBytes)
	h := &hlsParse{base: base, p: &hlsPlaylist{muxedAudio: map[string]bool{}, sounds: map[string]hlsRendition{}}, m: &hlsMedia{}}
	header := false
	for n := 1; ; n++ {
		line, tooLong, err := lines.next()
		switch {
		case limited.n > maxHLSPlaylistBytes, tooLong, n > maxHLSPlaylistLines:
			return nil, livetv.ErrStreamUnreadable
		case err != nil && !errors.Is(err, io.EOF):
			return nil, readFailure(err)
		}
		switch {
		case !header:
			// A byte order mark may stand alone on a line of its own.
			if text := string(bytes.TrimSpace(trimBOM(line))); text != "" {
				if !strings.HasPrefix(text, headerTag) {
					// A page or a message is told from anything else that
					// is not a playlist before parsing (sniffPlaylist).
					return nil, livetv.ErrStreamUnreadable
				}
				header = true
			}
		case len(line) > 0:
			if err := h.line(string(line)); err != nil {
				return nil, err
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if !header {
		return nil, livetv.ErrStreamUnreadable
	}
	return h.finish()
}

// hlsParse is a playlist being read, past its header.
type hlsParse struct {
	base      *url.URL
	p         *hlsPlaylist
	m         *hlsMedia
	sawTarget bool
	// What the tags before an address line said of it.
	duration time.Duration
	gap      bool
	variant  *hlsVariant
	// date is the next segment's, zero before the first the playlist gives.
	date time.Time
	// key is the encryption of the segments from here on.
	key *hlsKey
	// unsupported is set once a tag named a kind of segment or encryption the
	// server cannot play.
	unsupported bool
}

// line reads one line that is not blank.
func (h *hlsParse) line(text string) error {
	switch {
	case strings.HasPrefix(text, "#"):
		name, value, _ := strings.Cut(text, ":")
		return h.tag(name, value)
	case h.variant != nil:
		if len(h.p.variants) < maxHLSVariants {
			if h.variant.uri = resolveHLS(h.base, text); h.variant.uri != nil {
				h.p.variants = append(h.p.variants, *h.variant)
			}
		}
		h.variant = nil
	default:
		h.m.count++
		if len(h.m.segments) == hlsKeptSegments {
			h.m.segments = append(h.m.segments[:0], h.m.segments[1:]...)
		}
		h.m.segments = append(h.m.segments, hlsSegment{uri: resolveHLS(h.base, text), duration: h.duration, gap: h.gap, key: h.key, date: h.date})
		if !h.date.IsZero() {
			h.date = h.date.Add(h.duration)
		}
		h.duration, h.gap = 0, false
	}
	return nil
}

// tag reads one tag. Tags not named here (discontinuities, which the
// packager finds in the stream itself, partial segments, server controls,
// comments) change nothing.
func (h *hlsParse) tag(name, value string) error {
	switch name {
	case "#EXT-X-TARGETDURATION":
		d, ok := parseSeconds(value)
		if !ok {
			return livetv.ErrStreamUnreadable
		}
		h.m.target, h.sawTarget = d, true
	case "#EXT-X-MEDIA-SEQUENCE":
		seq, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || seq < 0 || seq > math.MaxInt64/2 {
			return livetv.ErrStreamUnreadable
		}
		h.m.first = seq
	case "#EXTINF":
		d, _, _ := strings.Cut(value, ",")
		h.duration, _ = parseSeconds(d)
	case "#EXT-X-PROGRAM-DATE-TIME":
		h.date = parseDate(value)
	case "#EXT-X-GAP":
		h.gap = true
	case "#EXT-X-KEY":
		key, err := parseKey(h.base, value)
		switch {
		case errors.Is(err, livetv.ErrUnsupportedSource):
			h.unsupported = true
		case err != nil:
			return err
		}
		h.key = key
	case "#EXT-X-MAP", "#EXT-X-BYTERANGE":
		// Fragmented MP4 segments, or segments that are ranges of a file:
		// neither is a transport stream to pass on as it is.
		h.unsupported = true
	case "#EXT-X-ENDLIST":
		h.m.ended = true
	case "#EXT-X-PLAYLIST-TYPE":
		if strings.TrimSpace(value) == "VOD" {
			h.m.ended = true
		}
	case "#EXT-X-STREAM-INF":
		attrs := hlsAttributes(value)
		bw, _ := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
		h.variant = &hlsVariant{bandwidth: bw, codecs: attrs["CODECS"], audioGroup: attrs["AUDIO"]}
	case "#EXT-X-MEDIA":
		attrs := hlsAttributes(value)
		if attrs["TYPE"] != "AUDIO" {
			break
		}
		group := attrs["GROUP-ID"]
		if attrs["URI"] == "" {
			h.p.muxedAudio[group] = true
			break
		}
		sound := hlsRendition{uri: resolveHLS(h.base, attrs["URI"]), isDefault: attrs["DEFAULT"] == "YES"}
		if had, ok := h.p.sounds[group]; sound.uri != nil && (!ok || sound.isDefault && !had.isDefault) {
			h.p.sounds[group] = sound
		}
	}
	return nil
}

// finish says what the playlist is: a master, a media playlist, or neither.
func (h *hlsParse) finish() (*hlsPlaylist, error) {
	p, m := h.p, h.m
	switch {
	case len(p.variants) > 0 && m.count > 0:
		// A master and a media playlist at once.
		return nil, livetv.ErrStreamUnreadable
	case len(p.variants) > 0:
		return p, nil
	case !h.sawTarget:
		// No target duration: not a media playlist (a list of channels has
		// the header and addresses too).
		return nil, livetv.ErrStreamUnreadable
	case h.unsupported && m.ended:
		// A clip in the channel's place says nothing of the channel.
		return nil, livetv.ErrStreamUnreadable
	case h.unsupported:
		return nil, livetv.ErrUnsupportedSource
	}
	// The window's numbers, from the media sequence tag wherever it stood.
	for i := range m.segments {
		m.segments[i].seq = m.first + m.count - int64(len(m.segments)) + int64(i)
	}
	m.target = min(max(m.target, minTargetDuration), maxTargetDuration)
	p.media = m
	return p, nil
}

// parseKey reads a key tag. NONE is the clear; AES-128 whose key is the
// key itself (no key format, or "identity") at an http or https address is
// read. Other encryption that the tag names (sample encryption, a key
// delivered by a DRM system, a key at another scheme) is
// livetv.ErrUnsupportedSource; a tag that is broken, livetv.ErrStreamUnreadable.
func parseKey(base *url.URL, value string) (*hlsKey, error) {
	attrs := hlsAttributes(value)
	switch attrs["METHOD"] {
	case "":
		return nil, livetv.ErrStreamUnreadable
	case "NONE":
		return nil, nil
	case "AES-128":
	default:
		return nil, livetv.ErrUnsupportedSource
	}
	if format, ok := attrs["KEYFORMAT"]; ok && format != "identity" {
		return nil, livetv.ErrUnsupportedSource
	}
	address := strings.TrimSpace(attrs["URI"])
	key := &hlsKey{uri: resolveHLS(base, address)}
	switch {
	case address == "", key.uri == nil:
		return nil, livetv.ErrStreamUnreadable
	case key.uri.Scheme != schemeHTTP && key.uri.Scheme != schemeHTTPS:
		return nil, livetv.ErrUnsupportedSource
	}
	if iv, ok := attrs["IV"]; ok {
		// A number of up to 128 bits, its leading zeros left out or not.
		// Exactly one prefix, then the digits.
		digits, ok := strings.CutPrefix(iv, "0x")
		if !ok {
			digits, ok = strings.CutPrefix(iv, "0X")
		}
		if !ok || digits == "" || len(digits) > 2*len(key.iv) {
			return nil, livetv.ErrStreamUnreadable
		}
		raw, err := hex.DecodeString(strings.Repeat("0", 2*len(key.iv)-len(digits)) + digits)
		if err != nil {
			return nil, livetv.ErrStreamUnreadable
		}
		copy(key.iv[:], raw)
		key.hasIV = true
	}
	return key, nil
}

// parseDate reads a program date, zero for one it cannot read. Some sources
// write the zone without its colon.
func parseDate(value string) time.Time {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700"} {
		if at, err := time.Parse(layout, value); err == nil {
			return at
		}
	}
	return time.Time{}
}

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// parseSeconds reads a decimal number of seconds, at most a day.
func parseSeconds(s string) (time.Duration, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f < 0 || f > 86400 || math.IsNaN(f) {
		return 0, false
	}
	return time.Duration(f * float64(time.Second)), true
}

// resolveHLS resolves a playlist's address line against base. An address
// the guard would refuse outright is kept: the fetch refuses it, as it
// refuses every address, and says why.
func resolveHLS(base *url.URL, ref string) *url.URL {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return nil
	}
	return base.ResolveReference(u)
}

// hlsAttributes reads a tag's attribute list: NAME=value pairs separated by
// commas, a value quoted when it holds a comma. Names are upper case by the
// format; values keep their case, without their quotes.
func hlsAttributes(s string) map[string]string {
	attrs := map[string]string{}
	for s != "" && len(attrs) < maxHLSAttributes {
		name, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		name = strings.ToUpper(strings.TrimSpace(name))
		var value string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				value, rest = rest[1:], ""
			} else {
				value, rest = rest[1:1+end], rest[2+end:]
			}
			_, rest, _ = strings.Cut(rest, ",")
		} else {
			value, rest, _ = strings.Cut(rest, ",")
			value = strings.TrimSpace(value)
		}
		if _, seen := attrs[name]; !seen {
			attrs[name] = value
		}
		s = rest
	}
	return attrs
}

// codecSupport says what a variant's codecs attribute tells of it: whether
// the packager can take every codec it names, whether it names a video
// codec, and whether it names audio alone. A codec the list does not know
// may be video, and is left to the stream's own validation, which reads the
// program map.
func codecSupport(codecs string) (playable, video, audioOnly bool) {
	if strings.TrimSpace(codecs) == "" {
		return true, false, false
	}
	audio, unknown := false, false
	for codec := range strings.SplitSeq(codecs, ",") {
		c := strings.ToLower(strings.TrimSpace(codec))
		prefix, rest, _ := strings.Cut(c, ".")
		switch {
		case prefix == "avc1", prefix == "avc3", prefix == "mp2v", prefix == "mpgv", prefix == "hvc1", prefix == "hev1",
			// MPEG-2 video by its object type (RFC 6381).
			prefix == "mp4v" && strings.HasPrefix(rest, "6"):
			video = true
		case prefix == "dvh1", prefix == "dvhe", prefix == "av01", prefix == "vp09",
			prefix == "vp8", prefix == "vp9":
			// Video the packager does not take.
			return false, true, false
		case prefix == "ac-4":
			return false, video, false
		case prefix == "mp4a", prefix == "ac-3", prefix == "ec-3", prefix == "mp3", prefix == "opus":
			audio = true
		default:
			unknown = true
		}
	}
	return true, video, audio && !video && !unknown
}

// namesHEVC reports a variant whose codecs attribute names H.265 video.
func namesHEVC(codecs string) bool {
	codecs = strings.ToLower(codecs)
	return strings.Contains(codecs, "hvc1") || strings.Contains(codecs, "hev1")
}

// chooseVariant picks the highest bandwidth compatible variant, with
// ties going to the first listed. One whose sound is in a playlist of its own is
// taken only when no other has any: it takes twice the requests, and its sound
// has to be put to its picture. An H.265 variant is taken only when no
// other has a picture: every player shows the others without a conversion. Of one
// picture listed with several kinds of sound, AAC is taken, which every player
// that is given the stream as it came plays.
func chooseVariant(p *hlsPlaylist) (hlsVariant, bool) {
	var best hlsVariant
	var usable []hlsVariant
	for _, v := range p.variants {
		playable, _, audioOnly := codecSupport(v.codecs)
		if !playable || audioOnly {
			continue
		}
		if v.audioGroup != "" && !p.muxedAudio[v.audioGroup] {
			if v.sound = p.sounds[v.audioGroup].uri; v.sound == nil {
				continue
			}
		}
		if len(usable) == 0 || v.betterThan(best) {
			best = v
		}
		usable = append(usable, v)
	}
	if best.sound != nil && !namesAAC(best.codecs) {
		picture := *best.uri
		for _, v := range usable {
			if v.sound != nil && namesAAC(v.codecs) && *v.uri == picture && (!namesAAC(best.codecs) || v.betterThan(best)) {
				best = v
			}
		}
	}
	return best, len(usable) > 0
}

func (v hlsVariant) betterThan(best hlsVariant) bool {
	switch hevc, bestHEVC := namesHEVC(v.codecs), namesHEVC(best.codecs); {
	case (v.sound == nil) != (best.sound == nil):
		return v.sound == nil
	case hevc != bestHEVC:
		return bestHEVC
	}
	return v.bandwidth > best.bandwidth
}

// namesAAC reports a variant whose codecs attribute names AAC.
func namesAAC(codecs string) bool { return strings.Contains(strings.ToLower(codecs), "mp4a.40") }
