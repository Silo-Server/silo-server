package apiv2

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
)

// tiebreakerItemID is the CursorScope tiebreaker of a keyset that ends on
// the unique catalog item id.
const tiebreakerItemID = "item_id"

// CursorScope binds a cursor to its operation, security scope, filter, sort
// and tiebreaker. A cursor presented against a different scope is invalid.
type CursorScope struct {
	OperationID string
	// Security is the caller's scope identity: account and profile, and for
	// every collection the viewer access policy filters, viewerScopeDigest
	// as well. A cursor never outlives a change in what the caller may see:
	// when the policy changes mid-pagination, rows that became visible and
	// sort before the key would otherwise be skipped silently, so the client
	// restarts from the first page instead.
	Security string
	Filter   string
	Sort     string
	// Tiebreaker names the unique column that orders equal keys.
	Tiebreaker string
}

func (s CursorScope) key() string {
	return strings.Join([]string{s.OperationID, s.Security, s.Filter, s.Sort, s.Tiebreaker}, "\x00")
}

// cursorFilter builds CursorScope.Filter from named fields. Each is written
// as name=length:value, so the whole reads back one way only: no field's
// text, whatever it holds, can pass for another field or for the boundary
// between two, and two queries share a filter only when they name the same
// fields with the same values. A field left out differs from one with an
// empty value.
type cursorFilter []string

func (f *cursorFilter) add(name, value string) {
	*f = append(*f, name+"="+strconv.Itoa(len(value))+":"+value)
}

func (f *cursorFilter) String() string { return strings.Join(*f, ";") }

// viewerScopeDigest is a stable digest of the visibility-affecting fields of
// the request's effective access policy (policy revision, whether library
// access is restricted at all, allowed and disabled library IDs,
// content-rating ceiling and whether it admits unrated titles). It goes into CursorScope.Security for
// access-filtered collections. "none" stands for a request that resolved no
// viewer scope.
//
// A nil id list and an empty one are different policies (an unrestricted
// profile versus one restricted to nothing), so they serialize differently:
// not every store bumps PolicyRevision when only that distinction changes,
// and a cursor minted under the narrower policy must not survive the wider
// one.
func viewerScopeDigest(ctx context.Context) string {
	scope, ok := scopeFrom(ctx)
	if !ok {
		return labelNone
	}
	return scopeDigest(scope)
}

// scopeDigest is viewerScopeDigest for a scope the caller resolved itself,
// such as the profile an administrator acts on.
func scopeDigest(scope access.Scope) string {
	ids := func(in []int) string {
		if in == nil {
			return "-"
		}
		sorted := slices.Clone(in)
		slices.Sort(sorted)
		parts := make([]string, len(sorted))
		for i, id := range sorted {
			parts[i] = strconv.Itoa(id)
		}
		return strings.Join(parts, ",")
	}
	restricted := "0"
	if scope.LibrariesRestricted {
		restricted = "1"
	}
	parts := []string{
		strconv.FormatInt(scope.PolicyRevision, 10),
		restricted,
		ids(scope.AllowedLibraryIDs),
		ids(scope.DisabledLibraryIDs),
		scope.MaxContentRating,
		strconv.FormatBool(scope.AllowUnratedContent),
	}
	// Appended only when set, so a scope without an advisory-age limit keeps
	// the digest it had before the limit existed and its in-flight cursors
	// survive the upgrade.
	if scope.MaxAdvisoryAge > 0 {
		parts = append(parts, "advisory="+strconv.Itoa(scope.MaxAdvisoryAge))
	}
	// Same rule: only a profile that requires an advisory age changes its
	// digest, so turning the option on or off moves cursors to page 1 while
	// every other scope keeps the digest it had.
	if scope.HidesUnadvised() {
		parts = append(parts, "requireadvisory")
	}
	// Same rule: a live-allowed collection can gain a title without any
	// policy revision, so the allowed titles key the digest themselves.
	if len(scope.AllowedTitleIDs) > 0 {
		parts = append(parts, "allowed="+strings.Join(scope.AllowedTitleIDs, ","))
	}
	// Same rule: the playback-quality ceiling hides movies with no version
	// within it, and a profile can change it without a policy revision.
	if quality := access.NormalizePlaybackQuality(scope.MaxPlaybackQuality); quality != "" {
		parts = append(parts, "quality="+quality)
	}
	// Same rule: excluding a tag changes which rows a page holds.
	if len(scope.ExcludedTags) > 0 {
		parts = append(parts, "excludedtags="+fmt.Sprintf("%q", scope.ExcludedTags))
	}
	canonical := strings.Join(parts, "\x00")
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:8])
}

// Cursors mints and verifies opaque, tamper-resistant cursors. The position
// payload is caller-defined (typically the last row's sort key plus
// tiebreaker) and must not contain credentials or sensitive metadata: it is
// authenticated, not encrypted.
type Cursors struct {
	secret []byte
}

// NewCursors uses the persisted cluster secret. Missing configuration fails
// closed when pagination is used; constructing the static router stays possible.
func NewCursors(secret []byte) *Cursors {
	return &Cursors{secret: slices.Clone(secret)}
}

type cursorBody struct {
	V   int             `json:"v"`
	Pos json.RawMessage `json:"p"`
}

// Unconfigured is the 503 dependency_unavailable Encode and Decode answer
// when no secret is configured, or nil when one is. A collection that mints a
// cursor on every page checks it before doing any work.
func (c *Cursors) Unconfigured() *Problem {
	if len(c.secret) == 0 {
		return NewProblem(TypeDependencyUnavailable, "Pagination signing is not configured.")
	}
	return nil
}

// Encode mints a cursor for a position within a scope.
func (c *Cursors) Encode(scope CursorScope, position any) (string, error) {
	if p := c.Unconfigured(); p != nil {
		return "", p
	}
	pos, err := json.Marshal(position)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(cursorBody{V: 1, Pos: pos})
	if err != nil {
		return "", err
	}
	mac := c.sign(scope, body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac), nil
}

// Decode verifies a cursor against the scope and unmarshals its position.
// Invalid cursors return invalid_cursor (400); missing server configuration
// returns dependency_unavailable (503).
func (c *Cursors) Decode(scope CursorScope, cursor string, position any) *Problem {
	if p := c.Unconfigured(); p != nil {
		return p
	}
	invalid := NewProblem(TypeInvalidCursor, "The cursor is malformed, tampered with, or belongs to a different query.")
	body64, mac64, ok := strings.Cut(cursor, ".")
	if !ok {
		return invalid
	}
	body, err := base64.RawURLEncoding.DecodeString(body64)
	if err != nil {
		return invalid
	}
	mac, err := base64.RawURLEncoding.DecodeString(mac64)
	if err != nil {
		return invalid
	}
	if !hmac.Equal(mac, c.sign(scope, body)) {
		return invalid
	}
	var cb cursorBody
	if err := json.Unmarshal(body, &cb); err != nil || cb.V != 1 {
		return invalid
	}
	if err := json.Unmarshal(cb.Pos, position); err != nil {
		return invalid
	}
	return nil
}

// seal encrypts a value a cursor carries but its holder must not read, such as
// the id of a collection member the viewer can't open. The cursor's
// signature still covers the sealed value; only a server holding the secret
// can open it.
func (c *Cursors) seal(value string) (string, error) {
	aead, err := c.sealer()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(value), nil)), nil
}

// open is seal's inverse; false when sealed is not a value this server sealed.
func (c *Cursors) open(sealed string) (string, bool) {
	aead, err := c.sealer()
	if err != nil {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", false
	}
	value, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return "", false
	}
	return string(value), true
}

// sealer is the AEAD seal and open use, keyed from the cursor secret apart
// from the signing key.
func (c *Cursors) sealer() (cipher.AEAD, error) {
	h := hmac.New(sha256.New, c.secret)
	h.Write([]byte("silo cursor seal v1"))
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (c *Cursors) sign(scope CursorScope, body []byte) []byte {
	h := hmac.New(sha256.New, c.secret)
	h.Write([]byte(scope.key()))
	h.Write([]byte{0})
	h.Write(body)
	return h.Sum(nil)
}
