package ingest

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Bounds of a playlist document beyond the contract's size and line bounds,
// so that a hostile or huge document costs a bounded amount of memory and
// work whatever it holds.
const (
	// MaxAttributes is how many attributes of one information line are
	// read; the rest of the line is ignored.
	MaxAttributes = 64
	// MaxAttributeBytes bounds one attribute value. A longer channel id,
	// guide id, number, name or group is cut (the key rule bounds keys
	// again); a longer logo address is dropped.
	MaxAttributeBytes = 2048
)

// ErrTooLarge is a document past the byte, line or entry limit.
// A refresh reports it as
// livetv.FailureTooLarge, and keeps the channels the source had.
var ErrTooLarge = fmt.Errorf("%w: document too large", livetv.ErrUnsupportedSource)

// Document is a parsed playlist: its entries in document order and the
// entries left out by reason.
type Document struct {
	Entries  []livetv.PlaylistEntry
	Rejected map[livetv.RejectReason]int
}

// The header every extended playlist opens with, a list of channels and an HLS
// playlist alike, and an entry's information line.
const (
	headerTag = "#EXTM3U"
	infoTag   = "#EXTINF:"
	groupTag  = "#EXTGRP:"
)

// streamTags are the tags only a stream's own playlist has, a media
// playlist's segments or a master's variants: a document that has one,
// wherever it stands, is not a list of channels. Other tags, such as session
// data, a version or a start point, are passed over.
var streamTags = map[string]bool{
	"#EXT-X-TARGETDURATION": true, "#EXT-X-MEDIA-SEQUENCE": true, "#EXT-X-DISCONTINUITY-SEQUENCE": true,
	"#EXT-X-PLAYLIST-TYPE": true, "#EXT-X-ENDLIST": true, "#EXT-X-KEY": true, "#EXT-X-MAP": true,
	"#EXT-X-BYTERANGE": true, "#EXT-X-PART-INF": true, "#EXT-X-STREAM-INF": true,
	"#EXT-X-I-FRAME-STREAM-INF": true, "#EXT-X-MEDIA": true,
}

// isStreamTag reports whether a line is one of streamTags.
func isStreamTag(line []byte) bool {
	name, _, _ := bytes.Cut(line, []byte(":"))
	return streamTags[string(name)]
}

// ParseDocument reads an extended playlist: a header line, then pairs of an
// information line and an address line, with other directive lines between
// them ignored. Exceeding any playlist bound, even on one line, refuses
// the whole document with ErrTooLarge. Anything other than a playlist of
// channels is livetv.ErrUnsupportedSource.
// Entries whose address is not http or https are rejected
// as unsupported_scheme, and ones whose address names a manifest the
// server does not read (a list of channels, a segmented stream other than
// HLS) as not_a_transport_stream. A stored video file (a film, an episode)
// is rejected as stored_file, and counts toward none of the bounds but that
// of the whole document: a provider can list its whole catalog of them
// beside its channels.
func ParseDocument(r io.Reader) (Document, error) {
	doc := Document{Rejected: map[livetv.RejectReason]int{}}
	limited := &countingReader{r: io.LimitReader(r, livetv.MaxPlaylistDocumentBytes+1)}
	lines := newLineReader(limited, livetv.MaxPlaylistLineBytes)

	header := false
	// The entry being read: its information line, parsed once its address
	// says it is a channel, and the group a group line gives it.
	var info []byte
	var group string
	pending := false
	take := func() livetv.PlaylistEntry {
		if !pending {
			return livetv.PlaylistEntry{}
		}
		pending = false
		entry := parseInfo(string(info))
		if strings.TrimSpace(entry.Group) == "" && group != "" {
			entry.Group = group
		}
		return entry
	}
	// Where the entry being read starts, and the bytes of stored files so far.
	var entryStart, fileBytes int64
	// entries counts every entry the document lists, those refused for
	// their address too: the bound is of the document.
	entries := 0
	count := func() bool {
		entries++
		return entries <= livetv.MaxPlaylistEntries
	}
	add := func(entry livetv.PlaylistEntry) bool {
		if !count() {
			return false
		}
		doc.Entries = append(doc.Entries, entry)
		return true
	}
	fail := func(err error) (Document, error) { return Document{Rejected: map[livetv.RejectReason]int{}}, err }
	for {
		lineStart := lines.n
		line, tooLong, err := lines.next()
		switch {
		case tooLong, limited.n > livetv.MaxPlaylistDocumentBytes, lines.n-fileBytes > livetv.MaxPlaylistBytes:
			return fail(ErrTooLarge)
		case err != nil && !errors.Is(err, io.EOF):
			return fail(err)
		}
		switch {
		case len(line) == 0:
		case !header:
			if !bytes.HasPrefix(trimBOM(line), []byte(headerTag)) {
				return fail(livetv.ErrUnsupportedSource)
			}
			header = true
		case isStreamTag(line):
			// A media or master playlist (a stream's own, not channels), its
			// tags wherever they stand: a list of channels has none of them.
			return fail(livetv.ErrUnsupportedSource)
		case bytes.HasPrefix(line, []byte(infoTag)):
			// An information line with no address after it is an entry
			// with no address; the key rule counts it.
			if pending && !add(take()) {
				return fail(ErrTooLarge)
			}
			info, group, pending = append(info[:0], line[len(infoTag):]...), "", true
			entryStart = lineStart
		case bytes.HasPrefix(line, []byte(groupTag)):
			// A group line: the group of the entry above it, when its
			// information line named none. One before any entry is no
			// one's.
			if pending && group == "" {
				group = cutBytes(strings.TrimSpace(validText(string(line[len(groupTag):]))), MaxAttributeBytes)
			}
		case line[0] == '#':
			// Another directive: player option, comment.
		default:
			address := string(line)
			parsed, reason, ok := checkAddress(address)
			if ok && isStoredFile(parsed.Path) {
				if !pending {
					entryStart = lineStart
				}
				fileBytes += lines.n - entryStart
				pending = false
				doc.Rejected[livetv.RejectStoredFile]++
				break
			}
			if !ok {
				pending = false
				if !count() {
					return fail(ErrTooLarge)
				}
				doc.Rejected[reason]++
				break
			}
			entry := take()
			entry.Address = livetv.NewSecret(address)
			if !add(entry) {
				return fail(ErrTooLarge)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if !header {
		return fail(livetv.ErrUnsupportedSource)
	}
	if pending && !add(take()) {
		return fail(ErrTooLarge)
	}
	return doc, nil
}

func trimBOM(line []byte) []byte { return bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) }

// manifestExtensions name a manifest this server does not read: a list of
// channels, or a segmented stream of another format. An HLS playlist's own
// extension is not among them: such an address is a channel, and the
// adapter reads it by what it answers when it is opened.
var manifestExtensions = map[string]bool{".m3u": true, ".mpd": true, ".ism": true, ".f4m": true}

// storedExtensions name a stored video file: a film or an episode, which no
// adapter can play as a channel. A server could answer a live stream under
// such a name; that channel is given up.
var storedExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true, ".webm": true,
	".divx": true, ".vob": true, ".3gp": true, ".rmvb": true,
}

// isStoredFile reports whether an address's path is a stored video file's.
// A device can stream live under .mpg, so that is a file only where a
// provider keeps its films and series.
func isStoredFile(p string) bool {
	switch ext := strings.ToLower(path.Ext(p)); ext {
	case ".mpg", ".mpeg":
		return strings.HasPrefix(p, "/movie/") || strings.HasPrefix(p, "/series/")
	default:
		return storedExtensions[ext]
	}
}

// addressReason says why an address is not a web address to fetch, or ok.
func addressReason(address string) (livetv.RejectReason, bool) {
	_, reason, ok := checkAddress(address)
	return reason, ok
}

// checkAddress parses an address, and says why it can be no channel, or ok.
func checkAddress(address string) (*url.URL, livetv.RejectReason, bool) {
	parsed, err := url.Parse(address)
	// What the guard refuses at every fetch can never play: another scheme, no
	// host, or a user name and password in the authority.
	if err != nil || livetv.CheckURL(parsed) != nil {
		return nil, livetv.RejectScheme, false
	}
	if manifestExtensions[strings.ToLower(path.Ext(parsed.Path))] {
		return nil, livetv.RejectNotStream, false
	}
	return parsed, "", true
}

// channelIDAttributes are the names an entry's own channel id goes by.
var channelIDAttributes = []string{"channel-id", "channel_id", "channelid", "cuid"}

// parseInfo reads what follows an information line's tag: a duration, the
// attributes, a comma and the title. A comma inside a quoted value is part
// of the value.
func parseInfo(rest string) livetv.PlaylistEntry {
	attrs, title := splitInfo(rest)
	entry := livetv.PlaylistEntry{
		GuideID: attrs["tvg-id"],
		Name:    attrs["tvg-name"],
		Number:  firstNonEmpty(attrs["tvg-chno"], attrs["channel-number"], attrs["tvg-num"]),
		Group:   attrs["group-title"],
	}
	for _, name := range channelIDAttributes {
		if v := attrs[name]; v != "" {
			entry.ChannelID = v
			break
		}
	}
	if strings.TrimSpace(entry.Name) == "" {
		entry.Name = cutBytes(strings.TrimSpace(validText(title)), MaxAttributeBytes)
	}
	// Only a web address is a logo: a file or any other scheme is dropped
	// here, and a logo fetch goes through the guard all the same. A small
	// logo stands in for a list that names no other usable one.
	for _, name := range []string{"tvg-logo", "tvg-logo-small"} {
		if logo := strings.TrimSpace(attrs[name]); logo != "" {
			if _, web := addressReason(logo); web {
				entry.Logo = livetv.NewSecret(logo)
				break
			}
		}
	}
	return entry
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// validText is s as text the database takes: valid UTF-8 with no control
// character but a tab. A byte that is not UTF-8 is read as Windows-1252, which
// is what lists that are not UTF-8 are commonly written in.
func validText(s string) string {
	control := func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7F }
	if utf8.ValidString(s) && !strings.ContainsFunc(s, control) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r = charmap.Windows1252.DecodeByte(s[i])
		}
		if !control(r) && r != utf8.RuneError {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// isLogoAttribute reports an attribute that holds a logo's address.
func isLogoAttribute(name string) bool { return name == "tvg-logo" || name == "tvg-logo-small" }

// splitInfo splits an information line into its attributes (names in lower
// case) and its title. At most MaxAttributes are read, each value but an
// address made valid text (validText) and cut to MaxAttributeBytes; a cut logo
// is left out, since a cut address is wrong.
func splitInfo(s string) (map[string]string, string) {
	attrs := map[string]string{}
	i := 0
	// The duration, up to the first space or comma.
	for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != ',' {
		i++
	}
	for len(attrs) < MaxAttributes {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] == ',' {
			break
		}
		start := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != ',' {
			i++
		}
		name := strings.ToLower(s[start:i])
		if i >= len(s) || s[i] != '=' {
			continue
		}
		i++
		var value string
		if i < len(s) && (s[i] == '"' || s[i] == '\'') {
			quote := s[i]
			i++
			end := strings.IndexByte(s[i:], quote)
			if end < 0 {
				value, i = s[i:], len(s)
			} else {
				value, i = s[i:i+end], i+end+1
			}
		} else {
			start := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != ',' {
				i++
			}
			value = s[start:i]
		}
		if !isLogoAttribute(name) {
			value = validText(value)
		}
		if len(value) > MaxAttributeBytes && !slices.Contains(channelIDAttributes, name) {
			// A channel id is kept whole: the key rule bounds it by a
			// digest, so two ids that differ late stay two channels.
			if isLogoAttribute(name) {
				continue
			}
			value = cutBytes(value, MaxAttributeBytes)
		}
		if _, seen := attrs[name]; !seen {
			attrs[name] = value
		}
	}
	title := ""
	if comma := indexUnquoted(s, i); comma >= 0 {
		title = s[comma+1:]
	}
	return attrs, title
}

// indexUnquoted finds the first comma at or after from that is outside
// quotes.
func indexUnquoted(s string, from int) int {
	var quote byte
	for i := from; i < len(s); i++ {
		switch {
		case quote != 0:
			if s[i] == quote {
				quote = 0
			}
		case s[i] == '"':
			quote = s[i]
		case s[i] == ',':
			return i
		}
	}
	return -1
}

// cutBytes cuts s to at most limit bytes on a rune boundary.
func cutBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// lineReader reads lines of at most max bytes; a longer line is reported
// once, as too long, without holding it.
type lineReader struct {
	r   *bufio.Reader
	max int
	// n is the bytes of the lines read so far, their ends included.
	n int64
}

func newLineReader(r io.Reader, maxLine int) *lineReader {
	return &lineReader{r: bufio.NewReaderSize(r, maxLine+2), max: maxLine}
}

// next returns the next line without its end of line and surrounding space,
// or tooLong with no line. err is io.EOF with the last line.
func (l *lineReader) next() (line []byte, tooLong bool, err error) {
	raw, err := l.r.ReadSlice('\n')
	l.n += int64(len(raw))
	// Both callers refuse the document immediately. Stop at the first
	// oversized fragment, without waiting for the rest of the line.
	if errors.Is(err, bufio.ErrBufferFull) {
		return nil, true, nil
	}
	if content, found := bytes.CutSuffix(raw, []byte("\n")); found {
		raw = bytes.TrimSuffix(content, []byte("\r"))
	}
	if len(raw) > l.max {
		return nil, true, err
	}
	return bytes.TrimSpace(raw), false, err
}
