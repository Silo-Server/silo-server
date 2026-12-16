// Package httpetag holds the RFC 9110 entity-tag grammar and comparison
// functions that HTTP surfaces share: parsing one tag or an If-Match /
// If-None-Match list, strong and weak comparison, and a weak tag derived from
// a representation's bytes. It maps no outcome to a status code or problem;
// each surface does that itself (apiv2 in its precondition evaluators).
package httpetag

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// EntityTag is a parsed RFC 9110 entity-tag: the opaque text between the
// quotes and whether the W/ weakness prefix was present.
type EntityTag struct {
	Opaque string
	Weak   bool
}

// IsZero reports whether the tag is the zero value (no tag at all). An empty
// opaque-tag ("") is a valid, non-zero tag only when it was parsed.
func (t EntityTag) IsZero() bool { return t.Opaque == "" && !t.Weak }

// String renders the tag in wire form: `"opaque"` or `W/"opaque"`.
func (t EntityTag) String() string {
	if t.Weak {
		return `W/"` + t.Opaque + `"`
	}
	return `"` + t.Opaque + `"`
}

// ErrMalformed is the error Parse, ParseList and IfNoneMatch return for a
// value outside the grammar. Callers map it to their own 400 without echoing
// the value.
var ErrMalformed = errors.New("httpetag: malformed entity-tag")

// Parse parses one entity-tag (RFC 9110 8.8.3):
//
//	entity-tag = [ weak ] opaque-tag
//	weak       = %s"W/"
//	opaque-tag = DQUOTE *etagc DQUOTE
//	etagc      = %x21 / %x23-7E / obs-text
//
// It accepts no surrounding whitespace; ParseList strips OWS.
func Parse(s string) (EntityTag, error) {
	var t EntityTag
	if strings.HasPrefix(s, "W/") {
		t.Weak = true
		s = s[2:]
	}
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return EntityTag{}, ErrMalformed
	}
	inner := s[1 : len(s)-1]
	for i := 0; i < len(inner); i++ {
		if !isETagChar(inner[i]) {
			return EntityTag{}, ErrMalformed
		}
	}
	t.Opaque = inner
	return t, nil
}

// isETagChar reports whether b is etagc: 0x21, 0x23-0x7E, or obs-text
// (0x80-0xFF). It excludes DQUOTE, controls, SP and HTAB. The comma is etagc,
// so a list cannot be split on commas; ParseList scans quoted elements.
func isETagChar(b byte) bool {
	return b == 0x21 || (b >= 0x23 && b <= 0x7E) || b >= 0x80
}

// ParseList parses an If-Match or If-None-Match field value:
//
//	If-Match = "*" / #entity-tag
//
// following the #-list rule of RFC 9110 5.6.1: elements separated by commas
// with optional whitespace, empty elements tolerated, commas inside a quoted
// tag kept as part of it. It returns star=true for the bare wildcard; "*"
// among other elements is malformed. A field whose elements are all empty
// yields an empty list and no error. Repeated header lines must be joined
// with commas first, as strings.Join(h.Values(name), ",") does.
func ParseList(field string) (tags []EntityTag, star bool, err error) {
	if strings.Trim(field, " \t") == "*" {
		return nil, true, nil
	}
	i := 0
	for i < len(field) {
		// OWS, then either a separator (an empty element) or an entity-tag.
		for i < len(field) && (field[i] == ' ' || field[i] == '\t') {
			i++
		}
		if i == len(field) {
			break
		}
		if field[i] == ',' {
			i++
			continue
		}
		start := i
		if strings.HasPrefix(field[i:], "W/") {
			i += 2
		}
		if i == len(field) || field[i] != '"' {
			return nil, false, ErrMalformed
		}
		i++
		for i < len(field) && field[i] != '"' {
			i++
		}
		if i == len(field) {
			return nil, false, ErrMalformed
		}
		i++ // closing DQUOTE
		t, perr := Parse(field[start:i])
		if perr != nil {
			return nil, false, perr
		}
		tags = append(tags, t)
		// After an element: OWS, then a comma or the end of the field.
		for i < len(field) && (field[i] == ' ' || field[i] == '\t') {
			i++
		}
		if i < len(field) {
			if field[i] != ',' {
				return nil, false, ErrMalformed
			}
			i++
		}
	}
	return tags, false, nil
}

// StrongMatch is RFC 9110 8.8.3.2 strong comparison: both tags are strong
// and their opaque text is byte-equal.
func StrongMatch(a, b EntityTag) bool {
	return !a.Weak && !b.Weak && a.Opaque == b.Opaque
}

// WeakMatch is RFC 9110 8.8.3.2 weak comparison: the opaque text is
// byte-equal regardless of weakness.
func WeakMatch(a, b EntityTag) bool {
	return a.Opaque == b.Opaque
}

// IfNoneMatch reports whether an If-None-Match field value matches current
// under RFC 9110 13.1.2: the field is "*", or a listed tag weakly matches. An
// empty field matches nothing; a field that does not parse returns
// ErrMalformed. Answering 304 for GET and HEAD, or 412 otherwise, is the
// caller's decision.
func IfNoneMatch(field string, current EntityTag) (bool, error) {
	if field == "" {
		return false, nil
	}
	tags, star, err := ParseList(field)
	if err != nil {
		return false, err
	}
	if star {
		return true, nil
	}
	for _, t := range tags {
		if WeakMatch(t, current) {
			return true, nil
		}
	}
	return false, nil
}

// WeakContentTag is a weak validator for a representation's bytes: the first
// 128 bits of their SHA-256, in hex. It is weak because the same tag names
// every content coding of those bytes, which a compressor can apply after the
// tag is set; RFC 9110 8.8.1 lets only a weak tag span codings.
func WeakContentTag(content []byte) EntityTag {
	sum := sha256.Sum256(content)
	return EntityTag{Opaque: hex.EncodeToString(sum[:16]), Weak: true}
}
