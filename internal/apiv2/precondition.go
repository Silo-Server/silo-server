package apiv2

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/httpetag"
)

// Optimistic concurrency on the wire (docs/architecture/api-contract.md,
// "Optimistic concurrency"): the mapping of each RFC 9110 precondition
// outcome onto the problem catalog. The entity-tag grammar and comparisons
// are httpetag's. Silo renders only strong tags here; the parser accepts weak
// ones because clients may send them.
//
// A guarded handler loads the resource first (a missing or hidden resource is
// 404 before any precondition), evaluates If-Match with EvaluateIfMatch, then
// performs the storage compare-and-update; a version mismatch there surfaces
// as ErrStaleVersion and maps to the same 412 through StaleVersionProblem.

// EntityTag is the shared RFC 9110 entity-tag type. The grammar and the
// strong and weak comparisons live in httpetag; this file maps their outcomes
// onto the problem catalog.
type EntityTag = httpetag.EntityTag

// RenderETag produces the strong, quoted validator for one row version of one
// resource in one representation scope. The scope keeps differently redacted
// editor representations of the same row from sharing a validator; the
// resource id keeps two resources at the same version from sharing one, so a
// tag copied from one resource never authorizes a mutation of another. The
// (scope, id) binding is a SHA-256 over a length-prefixed encoding: resource
// ids may be client-selected, so a client must not be able to search for two
// ids that share a binding the way a 64-bit non-cryptographic hash would
// allow. The text is opaque to clients: a stable encoding, not the decimal
// version.
func RenderETag(scope, id string, version int64) EntityTag {
	h := sha256.New()
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(scope)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(scope))
	binary.BigEndian.PutUint64(n[:], uint64(len(id)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(id))
	digest := h.Sum(nil)
	// 96 bits of the digest name the resource; XOR of the version with a
	// further 64 bits is a bijection in version for a fixed resource, so two
	// versions of one resource never collide and the text is not the
	// version in plain decimal.
	binding := hex.EncodeToString(digest[:12])
	mask := binary.BigEndian.Uint64(digest[12:20])
	return EntityTag{Opaque: binding + "." + strconv.FormatUint(uint64(version)^mask, 36)}
}

const (
	ifMatchField     = "If-Match"
	ifNoneMatchField = "If-None-Match"
	// emptyETagList is the spelling joinPreconditionFields gives a present
	// but empty precondition field: one empty list element, which the
	// RFC 9110 5.6.1 #-rule tolerates and httpetag.ParseList reads as no tags.
	emptyETagList = ","
	etagField     = "ETag"
)

// EvaluateIfMatch decides a guarded mutation's precondition once the resource
// is known to exist. It returns nil when the field is "*" or lists a strong
// tag equal to current; 428 precondition_required when the field is absent;
// 412 precondition_failed carrying the current ETag when no tag matches (a
// weak tag never matches); 400 malformed_request when the field does not
// parse. The rejected value is never echoed.
func EvaluateIfMatch(ifMatch string, current EntityTag) *Problem {
	if ifMatch == "" {
		return NewProblem(TypePreconditionRequired,
			"This operation requires the If-Match header field carrying the resource's current ETag.")
	}
	tags, star, err := httpetag.ParseList(ifMatch)
	if err != nil {
		return malformedETagList(ifMatchField)
	}
	if star {
		return nil
	}
	for _, t := range tags {
		if httpetag.StrongMatch(t, current) {
			return nil
		}
	}
	return StaleVersionProblem(current)
}

// EvaluateIfNoneMatch evaluates a conditional read. It reports matched=true
// when the field is "*" or any listed tag weakly matches current, in which
// case the handler answers 304 (see NotModified). A field that does not
// parse is 400 malformed_request; an absent field matches nothing.
func EvaluateIfNoneMatch(ifNoneMatch string, current EntityTag) (matched bool, p *Problem) {
	matched, err := httpetag.IfNoneMatch(ifNoneMatch, current)
	if err != nil {
		return false, malformedETagList(ifNoneMatchField)
	}
	return matched, nil
}

// EvaluateCreateOnly evaluates If-None-Match on a write with a
// client-selected resource ID. existing is nil when no resource is stored at
// that ID. "*" against an existing resource, or any weak match against it,
// is 412 precondition_failed with the existing ETag; an absent field is nil;
// a field that does not parse is 400 malformed_request.
func EvaluateCreateOnly(ifNoneMatch string, existing *EntityTag) *Problem {
	if ifNoneMatch == "" {
		return nil
	}
	tags, star, err := httpetag.ParseList(ifNoneMatch)
	if err != nil {
		return malformedETagList(ifNoneMatchField)
	}
	if existing == nil {
		return nil
	}
	if star {
		return NewProblem(TypePreconditionFailed, "A resource already exists at this identifier.").
			WithHeader(etagField, existing.String())
	}
	for _, t := range tags {
		if httpetag.WeakMatch(t, *existing) {
			return NewProblem(TypePreconditionFailed, "A resource already exists at this identifier.").
				WithHeader(etagField, existing.String())
		}
	}
	return nil
}

func malformedETagList(field string) *Problem {
	return NewProblem(TypeMalformedRequest, "The "+field+" header field is not a valid entity-tag list.").
		WithErrors(ProblemError{Location: "header." + field, Code: "invalid_entity_tag",
			Detail: "expected \"*\" or a comma-separated list of quoted entity-tags"})
}

// ErrStaleVersion is what a storage compare-and-update returns when the row
// version it was told to expect is no longer current. The handler maps it
// with StaleVersionProblem; it never reaches the wire as a 500.
var ErrStaleVersion = errors.New("apiv2: row version is stale")

// EvaluateGuardedPreconditions evaluates a guarded mutation's preconditions
// in RFC 9110 13.2.2 order once the resource is known to exist: If-Match
// first (nil, 428, 412 with the current ETag, or 400), then If-None-Match,
// which on a state-changing request answers 412 when any listed tag weakly
// matches the current representation or the field is "*". A handler whose
// input binds both fields calls this instead of EvaluateIfMatch alone.
func EvaluateGuardedPreconditions(ifMatch, ifNoneMatch string, current EntityTag) *Problem {
	if p := EvaluateIfMatch(ifMatch, current); p != nil {
		return p
	}
	if ifNoneMatch == "" {
		return nil
	}
	tags, star, err := httpetag.ParseList(ifNoneMatch)
	if err != nil {
		return malformedETagList(ifNoneMatchField)
	}
	if star {
		return NewProblem(TypePreconditionFailed,
			"If-None-Match: * refuses the mutation because the resource exists.").
			WithHeader(etagField, current.String())
	}
	for _, t := range tags {
		if httpetag.WeakMatch(t, current) {
			return NewProblem(TypePreconditionFailed,
				"A tag named by If-None-Match matches the current representation; the mutation was not applied.").
				WithHeader(etagField, current.String())
		}
	}
	return nil
}

// EvaluateReadPreconditions evaluates a conditional read's preconditions in
// RFC 9110 13.2.2 order: an optional If-Match first (an absent field passes;
// no tag matching the current representation is 412 with the current ETag;
// a malformed field is 400), then If-None-Match, whose weak match reports
// notModified. A handler binds both fields and calls this instead of
// EvaluateIfNoneMatch alone.
func EvaluateReadPreconditions(ifMatch, ifNoneMatch string, current EntityTag) (notModified bool, p *Problem) {
	if ifMatch != "" {
		if p := EvaluateIfMatch(ifMatch, current); p != nil {
			return false, p
		}
	}
	return EvaluateIfNoneMatch(ifNoneMatch, current)
}

// EvaluateCreateOnlyPreconditions evaluates a create-only write's
// preconditions in RFC 9110 13.2.2 order: an optional If-Match first (an
// absent field passes; against a missing resource any If-Match, even "*",
// is 412 with no ETag; against an existing one a non-matching tag is 412
// with its ETag), then the create-only If-None-Match.
func EvaluateCreateOnlyPreconditions(ifMatch, ifNoneMatch string, existing *EntityTag) *Problem {
	if ifMatch != "" {
		if existing == nil {
			if _, _, err := httpetag.ParseList(ifMatch); err != nil {
				return malformedETagList(ifMatchField)
			}
			return NewProblem(TypePreconditionFailed, "If-Match names a resource, but none exists at this identifier.")
		}
		if p := EvaluateIfMatch(ifMatch, *existing); p != nil {
			return p
		}
	}
	return EvaluateCreateOnly(ifNoneMatch, existing)
}

// IsOverwrite reports whether an If-Match field is the wildcard: the caller
// asked for a deliberate overwrite, so a compare-and-update that loses a race
// to a writer who left the resource in place is re-applied against the
// latest version rather than answered 412. A field that does not parse is
// not an overwrite; EvaluateIfMatch has already rejected it.
func IsOverwrite(ifMatch string) bool {
	_, star, err := httpetag.ParseList(ifMatch)
	return err == nil && star
}

// StaleVersionProblem is the 412 precondition_failed a lost
// compare-and-update race produces, whichever precondition admitted the
// request (an exact If-Match, If-Match: *, or a create-only If-None-Match: *).
// current is the ETag the caller may see; pass the zero value to omit the
// header when the caller may not.
func StaleVersionProblem(current EntityTag) *Problem {
	p := NewProblem(TypePreconditionFailed,
		"The resource changed while the request was being applied; fetch it again and retry against the current ETag.")
	if !current.IsZero() {
		p = p.WithHeader(etagField, current.String())
	}
	return p
}

// NotModified turns a conditional read's output into the 304 answer: Status
// becomes 304, the ETag header field the current tag, and the body stays
// zero; Huma writes no body on 304 and the listener drops Content-Type. The
// output shape (a direct int Status and a direct string `header:"ETag"`) is
// what Register requires of a Conditional operation, so a type that reaches
// here has both.
func NotModified[O any](out *O, current EntityTag) *O {
	v := reflect.ValueOf(out).Elem()
	v.FieldByName("Status").SetInt(http.StatusNotModified)
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		// Direct exported fields only, the same rule Register applies: Huma
		// writes no header from an embedded struct or an unexported field.
		if f := t.Field(i); !f.Anonymous && f.IsExported() && strings.EqualFold(f.Tag.Get("header"), etagField) {
			v.Field(i).SetString(current.String())
		}
	}
	return out
}
