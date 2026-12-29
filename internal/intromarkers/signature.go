package intromarkers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
)

// signatureParts collects the parts of a signature in one buffer. The nightly
// run signs every season it checks, so a string for each file, subtitle, and
// chapter would outweigh the rest of the check.
//
// Season state stores the signatures built from these parts. Their bytes must
// not change, or an upgrade analyzes every season again.
type signatureParts struct {
	buf   []byte
	spans []signatureSpan
}

// signatureSpan is where one part lies in signatureParts.buf.
type signatureSpan struct{ start, end int }

func (p *signatureParts) reset() {
	p.buf, p.spans = p.buf[:0], p.spans[:0]
}

// end closes the part appended to buf since the previous one.
func (p *signatureParts) end() {
	start := 0
	if len(p.spans) > 0 {
		start = p.spans[len(p.spans)-1].end
	}
	p.spans = append(p.spans, signatureSpan{start: start, end: len(p.buf)})
}

// sort puts the parts in byte order. No part may be added after it.
func (p *signatureParts) sort() {
	slices.SortFunc(p.spans, func(a, b signatureSpan) int {
		return bytes.Compare(p.buf[a.start:a.end], p.buf[b.start:b.end])
	})
}

// digest is the SHA-256 of the sorted parts, then last, joined by separator.
func (p *signatureParts) digest(separator byte, last ...string) [sha256.Size]byte {
	p.sort()
	hash := sha256.New()
	joint := []byte{separator}
	for i, span := range p.spans {
		if i > 0 {
			hash.Write(joint)
		}
		hash.Write(p.buf[span.start:span.end])
	}
	for i, part := range last {
		if i > 0 || len(p.spans) > 0 {
			hash.Write(joint)
		}
		hash.Write([]byte(part))
	}
	var sum [sha256.Size]byte
	hash.Sum(sum[:0])
	return sum
}

// join returns the sorted parts joined by separator.
func (p *signatureParts) join(separator byte) string {
	p.sort()
	joined := make([]byte, 0, len(p.buf)+len(p.spans))
	for i, span := range p.spans {
		if i > 0 {
			joined = append(joined, separator)
		}
		joined = append(joined, p.buf[span.start:span.end]...)
	}
	return string(joined)
}

// appendSeconds appends seconds to the millisecond.
func appendSeconds(buf []byte, seconds float64) []byte {
	return strconv.AppendFloat(buf, seconds, 'f', 3, 64)
}

// InputSignature identifies what a season group's analysis read. It also
// covers when the database last invalidated each file's markers: a rematch or
// a new modification time clears the markers the analysis wrote without
// changing anything it reads, and must send the group back to analysis. A file
// that was never invalidated adds nothing, so its signature is the one stored
// before invalidation times existed.
func InputSignature(candidates []Candidate) string {
	size := 0
	for i := range candidates {
		c := &candidates[i]
		size += len(c.FileHash) + len(c.EpisodeID) + len(c.SubtitleInventory) + 80
	}
	parts := signatureParts{buf: make([]byte, 0, size), spans: make([]signatureSpan, 0, len(candidates))}
	for i := range candidates {
		c := &candidates[i]
		buf := strconv.AppendInt(parts.buf, int64(c.FileID), 10)
		buf = append(buf, ':')
		buf = append(buf, c.FileHash...)
		buf = append(buf, ':')
		buf = strconv.AppendInt(buf, c.FileSize, 10)
		buf = append(buf, ':')
		buf = appendSeconds(buf, c.DurationSeconds)
		buf = append(buf, ':')
		buf = append(buf, c.EpisodeID...)
		buf = append(buf, ':')
		buf = append(buf, c.SubtitleInventory...)
		if c.MarkersInvalidatedAt != nil {
			buf = append(buf, ":invalidated="...)
			buf = strconv.AppendInt(buf, c.MarkersInvalidatedAt.UnixMicro(), 10)
		}
		parts.buf = buf
		parts.end()
	}
	sum := parts.digest('\n')
	return hex.EncodeToString(sum[:])
}

// embeddedSubtitle and sidecarSubtitle are the fields of a stored
// models.SubtitleTrack and models.ExternalSubtitle that a file's subtitle
// inventory covers.
type embeddedSubtitle struct {
	Index           int    `json:"index"`
	Language        string `json:"language"`
	Codec           string `json:"codec"`
	Forced          bool   `json:"forced"`
	Default         bool   `json:"default"`
	HearingImpaired bool   `json:"hearing_impaired"`
}

type sidecarSubtitle struct {
	Path            string `json:"path"`
	Language        string `json:"language"`
	Format          string `json:"format"`
	Forced          bool   `json:"forced"`
	Default         bool   `json:"default"`
	HearingImpaired bool   `json:"hearing_impaired"`
}

// subtitleInventory lists a file's subtitles for InputSignature, using parts
// as scratch space.
func subtitleInventory(parts *signatureParts, embedded []embeddedSubtitle, sidecars []sidecarSubtitle) string {
	parts.reset()
	flags := func(buf []byte, forced, isDefault, hearingImpaired bool) []byte {
		buf = append(buf, ':')
		buf = strconv.AppendBool(buf, forced)
		buf = append(buf, ':')
		buf = strconv.AppendBool(buf, isDefault)
		buf = append(buf, ':')
		return strconv.AppendBool(buf, hearingImpaired)
	}
	for i := range sidecars {
		sub := &sidecars[i]
		buf := append(parts.buf, "ext:"...)
		buf = append(buf, sub.Path...)
		buf = append(buf, ':')
		buf = append(buf, sub.Language...)
		buf = append(buf, ':')
		buf = append(buf, sub.Format...)
		parts.buf = flags(buf, sub.Forced, sub.Default, sub.HearingImpaired)
		parts.end()
	}
	for i := range embedded {
		track := &embedded[i]
		buf := append(parts.buf, "emb:"...)
		buf = strconv.AppendInt(buf, int64(track.Index), 10)
		buf = append(buf, ':')
		buf = append(buf, track.Language...)
		buf = append(buf, ':')
		buf = append(buf, track.Codec...)
		parts.buf = flags(buf, track.Forced, track.Default, track.HearingImpaired)
		parts.end()
	}
	if len(parts.spans) == 0 {
		return ""
	}
	return parts.join(',')
}

// chapterDigest is a digest of the titles and bounds of the candidates'
// chapters, or empty when none has chapters. A file's identity does not
// cover them: a new probe of an unchanged file can read them differently.
// Hash the titles the matchers see. A previously settled group may now have
// a new opening anchor or need fallback credits after a chapter withdrawal.
func chapterDigest(candidates []Candidate) string {
	chapters := 0
	for i := range candidates {
		chapters += len(candidates[i].Chapters)
	}
	if chapters == 0 {
		return ""
	}
	parts := signatureParts{buf: make([]byte, 0, 48*chapters), spans: make([]signatureSpan, 0, chapters)}
	for i := range candidates {
		c := &candidates[i]
		for j := range c.Chapters {
			chapter := &c.Chapters[j]
			buf := strconv.AppendInt(parts.buf, int64(c.FileID), 10)
			buf = append(buf, ':')
			buf = strconv.AppendQuote(buf, normalizeChapterTitle(chapter.Title))
			buf = append(buf, ':')
			buf = appendSeconds(buf, chapter.StartSeconds)
			buf = append(buf, ':')
			parts.buf = appendSeconds(buf, chapter.EndSeconds)
			parts.end()
		}
	}
	sum := parts.digest('|')
	return hex.EncodeToString(sum[:8])
}
