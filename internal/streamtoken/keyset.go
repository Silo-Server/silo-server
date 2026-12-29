package streamtoken

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

var (
	// ErrUnknownKey reports a token whose kid names no key in the verifier's
	// key set, or a key set that names it ambiguously.
	ErrUnknownKey = errors.New("stream token: unknown signing key")
	// ErrRetiredKey reports a token signed with a key whose not_after has
	// passed.
	ErrRetiredKey = errors.New("stream token: signing key is retired")
)

const (
	// maxKeyIDLength bounds a kid. The kid format itself is not fixed yet;
	// the length and character rule only keep a header from carrying
	// arbitrary payloads, and the signer, the verifiers and the key set
	// apply the same rule.
	maxKeyIDLength = 128
	// maxKeySetKeys bounds a key set: the current key plus the few still in
	// a rotation overlap.
	maxKeySetKeys = 64
	// maxKeySetJSONBytes bounds the JSON form before it is decoded.
	maxKeySetJSONBytes = 16 << 10
	// maxNotAfterUnix (3000-01-01) refuses a not_after that is not Unix
	// seconds, such as milliseconds, which would never retire the key, and
	// keeps a key set's not_after values representable after a round trip.
	maxNotAfterUnix = 32503680000
)

// validKeyID reports whether kid is 1 to maxKeyIDLength bytes of
// [A-Za-z0-9._:-].
func validKeyID(kid string) bool {
	if kid == "" || len(kid) > maxKeyIDLength {
		return false
	}
	for i := 0; i < len(kid); i++ {
		c := kid[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// PublicKey is one Ed25519 stream-token verification key.
type PublicKey struct {
	// ID is the key's kid, the JWT header that names it.
	ID  string
	Key ed25519.PublicKey
	// NotAfter retires the key: once now is after it, tokens naming the key
	// are refused even if they have not expired. Zero means the key is not
	// scheduled for retirement. A rotation keeps the previous key with a
	// NotAfter no earlier than the end of the longest token lifetime, so
	// tokens minted just before the rotation keep working.
	NotAfter time.Time
}

// KeySet is the list of public keys a verifier accepts. It holds a handful of
// keys (the current one and the ones still overlapping a rotation), so
// lookups are linear.
type KeySet []PublicKey

// Lookup returns the key named kid if it is usable at now. A key is usable up
// to and including its NotAfter.
func (s KeySet) Lookup(kid string, now time.Time) (ed25519.PublicKey, error) {
	if !validKeyID(kid) {
		return nil, ErrUnknownKey
	}
	var found *PublicKey
	for i := range s {
		if s[i].ID != kid {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%w: kid %q is listed twice", ErrUnknownKey, kid)
		}
		found = &s[i]
	}
	if found == nil {
		return nil, ErrUnknownKey
	}
	if len(found.Key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: kid %q has a malformed key", ErrUnknownKey, kid)
	}
	if !found.NotAfter.IsZero() && now.After(found.NotAfter) {
		return nil, ErrRetiredKey
	}
	return found.Key, nil
}

// The key set's JSON form is a JWK set (RFC 8037 OKP keys) with one extra
// member, not_after, in Unix seconds like the JWT exp claim:
//
//	{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"...","x":"<base64url>","not_after":1767225600}]}
//
// It carries public keys only, so it can go to every proxy. The reader refuses
// any other member, a repeated member and a private key ("d").
type jsonPublicKey struct {
	Kty      string  `json:"kty"`
	Crv      string  `json:"crv"`
	Kid      string  `json:"kid"`
	X        string  `json:"x"`
	NotAfter *int64  `json:"not_after,omitempty"`
	D        *string `json:"d,omitempty"`
}

type jsonKeySet struct {
	Keys []jsonPublicKey `json:"keys"`
}

const (
	jwkKeyTypeOKP   = "OKP"
	jwkCurveEd25519 = "Ed25519"
)

var keyEncoding = base64.RawURLEncoding.Strict()

// MarshalJSON writes the JWK set form. A sub-second NotAfter is truncated to
// the second, which retires the key slightly early, never late.
func (s KeySet) MarshalJSON() ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	out := jsonKeySet{Keys: make([]jsonPublicKey, 0, len(s))}
	for _, k := range s {
		entry := jsonPublicKey{Kty: jwkKeyTypeOKP, Crv: jwkCurveEd25519, Kid: k.ID, X: keyEncoding.EncodeToString(k.Key)}
		if !k.NotAfter.IsZero() {
			notAfter := k.NotAfter.Unix()
			entry.NotAfter = &notAfter
		}
		out.Keys = append(out.Keys, entry)
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads the JWK set form and refuses anything that is not a
// well-formed Ed25519 public key with a unique, valid kid.
func (s *KeySet) UnmarshalJSON(data []byte) error {
	if len(data) > maxKeySetJSONBytes {
		return fmt.Errorf("stream token key set: %d bytes, at most %d", len(data), maxKeySetJSONBytes)
	}
	if err := rejectRepeatedMembers(data); err != nil {
		return fmt.Errorf("stream token key set: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var in jsonKeySet
	if err := dec.Decode(&in); err != nil {
		return fmt.Errorf("stream token key set: %w", err)
	}
	keys := make(KeySet, 0, len(in.Keys))
	for _, entry := range in.Keys {
		key, err := entry.publicKey()
		if err != nil {
			return fmt.Errorf("stream token key set: kid %q: %w", entry.Kid, err)
		}
		keys = append(keys, key)
	}
	if err := keys.validate(); err != nil {
		return err
	}
	*s = keys
	return nil
}

func (entry jsonPublicKey) publicKey() (PublicKey, error) {
	if entry.D != nil {
		return PublicKey{}, errors.New("carries a private key")
	}
	if entry.Kty != jwkKeyTypeOKP || entry.Crv != jwkCurveEd25519 {
		return PublicKey{}, fmt.Errorf("is %s/%s, not OKP/Ed25519", entry.Kty, entry.Crv)
	}
	// The decoder skips CR and LF even in strict mode; a key never has them.
	if strings.ContainsAny(entry.X, "\r\n") {
		return PublicKey{}, errors.New("x has a line break")
	}
	raw, err := keyEncoding.DecodeString(entry.X)
	if err != nil {
		return PublicKey{}, err
	}
	key := PublicKey{ID: entry.Kid, Key: ed25519.PublicKey(raw)}
	if entry.NotAfter != nil {
		// validate refuses a value outside 1970 to 3000, such as milliseconds.
		key.NotAfter = time.Unix(*entry.NotAfter, 0).UTC()
	}
	return key, nil
}

func (s KeySet) validate() error {
	if len(s) > maxKeySetKeys {
		return fmt.Errorf("stream token key set: %d keys, at most %d", len(s), maxKeySetKeys)
	}
	seen := make(map[string]struct{}, len(s))
	for _, k := range s {
		if !validKeyID(k.ID) {
			return fmt.Errorf("stream token key set: kid %q is not 1 to %d of [A-Za-z0-9._:-]", k.ID, maxKeyIDLength)
		}
		if _, dup := seen[k.ID]; dup {
			return fmt.Errorf("stream token key set: kid %q is listed twice", k.ID)
		}
		seen[k.ID] = struct{}{}
		if len(k.Key) != ed25519.PublicKeySize {
			return fmt.Errorf("stream token key set: kid %q has a %d-byte key, want %d", k.ID, len(k.Key), ed25519.PublicKeySize)
		}
		if !k.NotAfter.IsZero() && (k.NotAfter.Unix() < 0 || k.NotAfter.Unix() > maxNotAfterUnix) {
			return fmt.Errorf("stream token key set: kid %q has not_after %s outside 1970 to 3000", k.ID, k.NotAfter)
		}
	}
	return nil
}

// rejectRepeatedMembers refuses a JSON document in which an object names the
// same member twice; encoding/json would silently keep the last one.
func rejectRepeatedMembers(data []byte) error {
	type frame struct {
		object    bool
		expectKey bool
		keys      map[string]struct{}
	}
	var stack []*frame
	afterValue := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
			top := stack[n-1]
			if tok == json.Delim('}') {
				stack = stack[:n-1]
				afterValue()
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return errors.New("malformed object")
			}
			if _, dup := top.keys[key]; dup {
				return fmt.Errorf("member %q is repeated", key)
			}
			top.keys[key] = struct{}{}
			top.expectKey = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{object: true, expectKey: true, keys: map[string]struct{}{}})
		case json.Delim('['):
			stack = append(stack, &frame{})
		case json.Delim(']'):
			stack = stack[:len(stack)-1]
			afterValue()
		default:
			afterValue()
		}
	}
}
