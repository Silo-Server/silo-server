package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// StreamSigningKeysSettingKey is the server_settings row that holds the
// core's Ed25519 stream token keys, private halves included. It is encrypted
// at rest (serversettings.SensitiveSettingKeys), written only by the server
// itself, and shared by every API server of a deployment. A proxy never reads
// it: proxies get the public halves in their configuration document.
const StreamSigningKeysSettingKey = config.StreamSigningKeysSettingKey

const (
	// StreamSigningKeyIDPrefix starts every key id this server generates:
	// "st1-" and 128 random bits in lowercase hex.
	StreamSigningKeyIDPrefix = "st1-"

	// StreamSigningPublishLead is how long a new key is published before a
	// token is signed with it, so every API server and every proxy has read
	// a key set that holds it. Both read theirs at least twice a minute.
	StreamSigningPublishLead = 10 * time.Minute
	// StreamSigningIssuanceGrace is how long after an activation an API
	// server may still sign with the key it replaced: a server signs only
	// with keys it read within this long (StreamTokens), so this is the
	// last moment a token can be issued under the previous key.
	StreamSigningIssuanceGrace = 10 * time.Minute
	// StreamSigningOverlap is how long a replaced key stays accepted after
	// its last possible issuance: an hour more than the longest stream token
	// lifetime (playback.MaxTokenTTL, 24 hours).
	StreamSigningOverlap = 25 * time.Hour

	// maxStreamSigningKeys bounds the stored set. A rotation that would
	// exceed it is refused: a key that is still accepted is never dropped to
	// make room.
	maxStreamSigningKeys = 8

	streamSigningKeysVersion = 1
)

var (
	// ErrStreamSigningKeysFull refuses a rotation while the set already
	// holds maxStreamSigningKeys keys that are still accepted.
	ErrStreamSigningKeysFull = errors.New("stream signing keys: every stored key is still accepted; rotate again after the oldest retires")
	// ErrNoStreamSigningKeys reports a rotation asked of a deployment that
	// has no stream signing keys yet.
	ErrNoStreamSigningKeys = errors.New("stream signing keys: none are stored")
)

// StreamSigningKey is one Ed25519 stream token key. A key is published from
// CreatedAt, signs from ActivatedAt until a later key is activated, and is
// accepted until NotAfter, which is zero while it has no successor.
type StreamSigningKey struct {
	ID          string
	CreatedAt   time.Time
	ActivatedAt time.Time
	NotAfter    time.Time

	private ed25519.PrivateKey
}

// StreamSigningKeys is one immutable reading of the stored keys. Its methods
// never change it; a rotation step returns a new one.
type StreamSigningKeys struct {
	keys []StreamSigningKey
}

// storedStreamSigningKeys is the JSON kept in server_settings. Times are Unix
// seconds; private_key is the 32-byte Ed25519 seed in unpadded base64url.
type storedStreamSigningKeys struct {
	Version int                      `json:"version"`
	Keys    []storedStreamSigningKey `json:"keys"`
}

type storedStreamSigningKey struct {
	ID          string `json:"kid"`
	PrivateKey  string `json:"private_key"`
	CreatedAt   int64  `json:"created_at"`
	ActivatedAt int64  `json:"activated_at,omitempty"`
	NotAfter    int64  `json:"not_after,omitempty"`
}

var streamSigningSeedEncoding = base64.RawURLEncoding.Strict()

// StreamSigningKeysStore is the server_settings surface the stream signing
// keys need: the conditional and locked writes the shared secret is
// provisioned with. serversettings.EncryptedSettingsRepo satisfies it.
type StreamSigningKeysStore = JWTSecretStore

func newStreamSigningKeyID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generating stream signing key id: %w", err)
	}
	return StreamSigningKeyIDPrefix + hex.EncodeToString(raw), nil
}

func newStreamSigningKey(seed []byte, now time.Time) (StreamSigningKey, error) {
	if len(seed) != ed25519.SeedSize {
		seed = make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return StreamSigningKey{}, fmt.Errorf("generating stream signing key: %w", err)
		}
	}
	id, err := newStreamSigningKeyID()
	if err != nil {
		return StreamSigningKey{}, err
	}
	return StreamSigningKey{ID: id, CreatedAt: now.UTC().Truncate(time.Second), private: ed25519.NewKeyFromSeed(seed)}, nil
}

// newStreamSigningKeys is a deployment's first set: one key, signing at once.
// Nothing verifies a token under it before the set is stored and read back,
// so the first key needs no publish lead.
func newStreamSigningKeys(seed []byte, now time.Time) (*StreamSigningKeys, error) {
	key, err := newStreamSigningKey(seed, now)
	if err != nil {
		return nil, err
	}
	key.ActivatedAt = key.CreatedAt
	return &StreamSigningKeys{keys: []StreamSigningKey{key}}, nil
}

// NewStreamSigningKeysFromSeed returns the stored form of a fresh set whose
// one key is derived from seed (32 random bytes), or "" when it cannot be
// built; an empty row is one the server fills in when it next needs keys. A
// backup restore writes it in place of the backup's keys.
func NewStreamSigningKeysFromSeed(seed []byte) string {
	if len(seed) != ed25519.SeedSize {
		return ""
	}
	keys, err := newStreamSigningKeys(seed, time.Now())
	if err != nil {
		return ""
	}
	stored, err := keys.marshal()
	if err != nil {
		return ""
	}
	return stored
}

// ParseStreamSigningKeys reads the stored form. It refuses anything it does
// not fully understand: a set that is silently repaired could sign with a key
// nobody published.
func ParseStreamSigningKeys(stored string) (*StreamSigningKeys, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(stored)))
	dec.DisallowUnknownFields()
	var doc storedStreamSigningKeys
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("stream signing keys: %w", err)
	}
	if dec.More() {
		return nil, errors.New("stream signing keys: trailing data")
	}
	if doc.Version != streamSigningKeysVersion {
		return nil, fmt.Errorf("stream signing keys: version %d is not %d", doc.Version, streamSigningKeysVersion)
	}
	if len(doc.Keys) == 0 || len(doc.Keys) > maxStreamSigningKeys {
		return nil, fmt.Errorf("stream signing keys: %d keys, want 1 to %d", len(doc.Keys), maxStreamSigningKeys)
	}
	keys := &StreamSigningKeys{keys: make([]StreamSigningKey, 0, len(doc.Keys))}
	for _, entry := range doc.Keys {
		seed, err := streamSigningSeedEncoding.DecodeString(entry.PrivateKey)
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("stream signing keys: kid %q has a malformed private key", entry.ID)
		}
		key := StreamSigningKey{ID: entry.ID, CreatedAt: time.Unix(entry.CreatedAt, 0).UTC(), private: ed25519.NewKeyFromSeed(seed)}
		if entry.ActivatedAt != 0 {
			key.ActivatedAt = time.Unix(entry.ActivatedAt, 0).UTC()
		}
		if entry.NotAfter != 0 {
			key.NotAfter = time.Unix(entry.NotAfter, 0).UTC()
		}
		keys.keys = append(keys.keys, key)
	}
	if err := keys.validate(); err != nil {
		return nil, err
	}
	return keys, nil
}

// validate checks the shape every stored set has: valid, distinct ids, one
// signing key, at most one key waiting to sign, and a retirement only on a
// key that has signed.
func (k *StreamSigningKeys) validate() error {
	seen := make(map[string]struct{}, len(k.keys))
	signing, waiting := 0, 0
	for _, key := range k.keys {
		if !strings.HasPrefix(key.ID, StreamSigningKeyIDPrefix) || len(key.ID) != len(StreamSigningKeyIDPrefix)+32 {
			return fmt.Errorf("stream signing keys: kid %q is not %s and 32 hex digits", key.ID, StreamSigningKeyIDPrefix)
		}
		if _, err := hex.DecodeString(key.ID[len(StreamSigningKeyIDPrefix):]); err != nil || strings.ToLower(key.ID) != key.ID {
			return fmt.Errorf("stream signing keys: kid %q is not %s and 32 hex digits", key.ID, StreamSigningKeyIDPrefix)
		}
		if _, dup := seen[key.ID]; dup {
			return fmt.Errorf("stream signing keys: kid %q is listed twice", key.ID)
		}
		seen[key.ID] = struct{}{}
		switch {
		case key.ActivatedAt.IsZero() && !key.NotAfter.IsZero():
			return fmt.Errorf("stream signing keys: kid %q is retired but never signed", key.ID)
		case key.ActivatedAt.IsZero():
			waiting++
		case key.NotAfter.IsZero():
			signing++
		}
	}
	if signing != 1 || waiting > 1 {
		return fmt.Errorf("stream signing keys: %d signing and %d waiting keys, want 1 and at most 1", signing, waiting)
	}
	if _, err := k.Public().MarshalJSON(); err != nil {
		return err
	}
	return nil
}

func (k *StreamSigningKeys) marshal() (string, error) {
	if err := k.validate(); err != nil {
		return "", err
	}
	doc := storedStreamSigningKeys{Version: streamSigningKeysVersion, Keys: make([]storedStreamSigningKey, 0, len(k.keys))}
	for _, key := range k.keys {
		entry := storedStreamSigningKey{
			ID:         key.ID,
			PrivateKey: streamSigningSeedEncoding.EncodeToString(key.private.Seed()),
			CreatedAt:  key.CreatedAt.Unix(),
		}
		if !key.ActivatedAt.IsZero() {
			entry.ActivatedAt = key.ActivatedAt.Unix()
		}
		if !key.NotAfter.IsZero() {
			entry.NotAfter = key.NotAfter.Unix()
		}
		doc.Keys = append(doc.Keys, entry)
	}
	encoded, _ := json.Marshal(doc) // strings and numbers only
	return string(encoded), nil
}

// Keys lists the keys without their private halves, oldest first.
func (k *StreamSigningKeys) Keys() []StreamSigningKey {
	if k == nil {
		return nil
	}
	out := make([]StreamSigningKey, len(k.keys))
	for i, key := range k.keys {
		key.private = nil
		out[i] = key
	}
	return out
}

// Signing returns the key tokens are signed with.
func (k *StreamSigningKeys) Signing() (kid string, key ed25519.PrivateKey, ok bool) {
	if k == nil {
		return "", nil, false
	}
	for i := range k.keys {
		if !k.keys[i].ActivatedAt.IsZero() && k.keys[i].NotAfter.IsZero() {
			return k.keys[i].ID, k.keys[i].private, true
		}
	}
	return "", nil, false
}

// waiting returns the index of the key that is published and not yet
// signing, or -1.
func (k *StreamSigningKeys) waiting() int {
	for i := range k.keys {
		if k.keys[i].ActivatedAt.IsZero() {
			return i
		}
	}
	return -1
}

// Public is the set of public keys a verifier accepts: the signing key, the
// key waiting to sign, and every replaced key with the moment it stops being
// accepted. It holds no private key and is what a proxy is sent.
func (k *StreamSigningKeys) Public() streamtoken.KeySet {
	if k == nil {
		return nil
	}
	set := make(streamtoken.KeySet, 0, len(k.keys))
	for _, key := range k.keys {
		public, _ := key.private.Public().(ed25519.PublicKey)
		set = append(set, streamtoken.PublicKey{ID: key.ID, Key: public, NotAfter: key.NotAfter})
	}
	return set
}

// withoutExpired returns a copy without the replaced keys nothing accepts any
// more, and whether it dropped one. A key is accepted up to and including its
// NotAfter second, so it goes only after it.
func (k *StreamSigningKeys) withoutExpired(now time.Time) (*StreamSigningKeys, bool) {
	out := &StreamSigningKeys{keys: make([]StreamSigningKey, 0, len(k.keys))}
	for _, key := range k.keys {
		if !key.NotAfter.IsZero() && now.After(key.NotAfter) {
			continue
		}
		out.keys = append(out.keys, key)
	}
	return out, len(out.keys) != len(k.keys)
}

// withNext adds a key that is published and not yet signing. A set that
// already has one is returned unchanged with that key's id.
func (k *StreamSigningKeys) withNext(now time.Time) (*StreamSigningKeys, string, error) {
	if i := k.waiting(); i >= 0 {
		return k, k.keys[i].ID, nil
	}
	out, _ := k.withoutExpired(now)
	if len(out.keys) >= maxStreamSigningKeys {
		return nil, "", ErrStreamSigningKeysFull
	}
	key, err := newStreamSigningKey(nil, now)
	if err != nil {
		return nil, "", err
	}
	out.keys = append(out.keys, key)
	return out, key.ID, nil
}

// advanced applies what is due at now: a waiting key published for
// StreamSigningPublishLead starts signing, the key it replaces is accepted
// for StreamSigningIssuanceGrace and StreamSigningOverlap more, and replaced
// keys past that are dropped.
func (k *StreamSigningKeys) advanced(now time.Time) (*StreamSigningKeys, bool) {
	out, changed := k.withoutExpired(now)
	i := out.waiting()
	if i < 0 || now.Before(out.keys[i].CreatedAt.Add(StreamSigningPublishLead)) {
		return out, changed
	}
	activated := now.UTC().Truncate(time.Second)
	for j := range out.keys {
		if !out.keys[j].ActivatedAt.IsZero() && out.keys[j].NotAfter.IsZero() {
			// Rounded up, so the key is never retired a fraction early.
			out.keys[j].NotAfter = activated.Add(time.Second + StreamSigningIssuanceGrace + StreamSigningOverlap)
		}
	}
	out.keys[i].ActivatedAt = activated
	return out, true
}

// LoadStreamSigningKeys reads the stored keys. A deployment that has none
// yet is (nil, nil).
func LoadStreamSigningKeys(ctx context.Context, store StreamSigningKeysStore) (*StreamSigningKeys, error) {
	stored, err := store.Get(ctx, StreamSigningKeysSettingKey)
	if err != nil {
		return nil, fmt.Errorf("reading stream signing keys: %w", err)
	}
	if strings.TrimSpace(stored) == "" {
		return nil, nil
	}
	return ParseStreamSigningKeys(stored)
}

// EnsureStreamSigningKeys returns the stored keys, generating and storing a
// first set when none is stored. Servers that start at once each generate
// one, but only the first write lands and every server returns the stored
// set, as EnsureJWTSecret does for the shared secret. A stored set that does
// not parse is an error and is left as it is.
func EnsureStreamSigningKeys(ctx context.Context, store StreamSigningKeysStore, now time.Time) (*StreamSigningKeys, error) {
	stored, err := store.Get(ctx, StreamSigningKeysSettingKey)
	if err != nil {
		return nil, fmt.Errorf("reading stream signing keys: %w", err)
	}
	if strings.TrimSpace(stored) != "" {
		return ParseStreamSigningKeys(stored)
	}
	fresh, err := newStreamSigningKeys(nil, now)
	if err != nil {
		return nil, err
	}
	generated, err := fresh.marshal()
	if err != nil {
		return nil, err
	}
	if stored == "" {
		_, err = store.SetIfAbsent(ctx, StreamSigningKeysSettingKey, generated)
	} else {
		// Whitespace is encrypted at rest, so the conditional write cannot
		// see it as blank; replace it under the key's lock instead.
		err = store.UpdateValueAtomic(ctx, StreamSigningKeysSettingKey, func(current string) (string, error) {
			if strings.TrimSpace(current) != "" {
				return current, nil
			}
			return generated, nil
		})
	}
	if err != nil {
		return nil, fmt.Errorf("storing generated stream signing keys: %w", err)
	}
	winner, err := LoadStreamSigningKeys(ctx, store)
	if err != nil {
		return nil, err
	}
	if winner == nil {
		return nil, errors.New("stream signing keys are still empty after storing a set")
	}
	return winner, nil
}

// updateStreamSigningKeys rewrites the stored set under its lock and returns
// the set that is stored afterwards. step returns nil to leave it unchanged.
func updateStreamSigningKeys(ctx context.Context, store StreamSigningKeysStore, step func(*StreamSigningKeys) (*StreamSigningKeys, error)) (*StreamSigningKeys, error) {
	var result *StreamSigningKeys
	err := store.UpdateValueAtomic(ctx, StreamSigningKeysSettingKey, func(current string) (string, error) {
		if strings.TrimSpace(current) == "" {
			return "", ErrNoStreamSigningKeys
		}
		keys, err := ParseStreamSigningKeys(current)
		if err != nil {
			return "", err
		}
		next, err := step(keys)
		if err != nil {
			return "", err
		}
		if next == nil {
			result = keys
			return current, nil
		}
		encoded, err := next.marshal()
		if err != nil {
			return "", err
		}
		result = next
		return encoded, nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// BeginStreamSigningRotation publishes a new key that does not sign yet and
// returns its id. AdvanceStreamSigningKeys makes it the signing key once it
// has been published for StreamSigningPublishLead. A rotation already under
// way is returned as it is.
func BeginStreamSigningRotation(ctx context.Context, store StreamSigningKeysStore, now time.Time) (*StreamSigningKeys, string, error) {
	var kid string
	keys, err := updateStreamSigningKeys(ctx, store, func(current *StreamSigningKeys) (*StreamSigningKeys, error) {
		next, id, err := current.withNext(now)
		if err != nil {
			return nil, err
		}
		kid = id
		if next == current {
			return nil, nil
		}
		return next, nil
	})
	if err != nil {
		return nil, "", err
	}
	return keys, kid, nil
}

// ReplaceStreamSigningKeys replaces every stored key with one new key that
// signs at once, and returns its id: the emergency answer to a signing key
// that leaked. Unlike a rotation it has no overlap. Every Ed25519 stream
// token minted before it stops verifying as soon as a proxy reads the new
// set, and until every API server and proxy has read it (each reads at least
// every 30 seconds) a token signed under one set fails on a proxy that holds
// the other; clients that are refused start playback again. A deployment
// with no keys gets ErrNoStreamSigningKeys: there is nothing to replace. The
// stored set is never parsed, so a replacement also repairs one that no
// longer reads.
func ReplaceStreamSigningKeys(ctx context.Context, store StreamSigningKeysStore, now time.Time) (*StreamSigningKeys, string, error) {
	fresh, err := newStreamSigningKeys(nil, now)
	if err != nil {
		return nil, "", err
	}
	encoded, err := fresh.marshal()
	if err != nil {
		return nil, "", err
	}
	err = store.UpdateValueAtomic(ctx, StreamSigningKeysSettingKey, func(current string) (string, error) {
		if strings.TrimSpace(current) == "" {
			return "", ErrNoStreamSigningKeys
		}
		return encoded, nil
	})
	if err != nil {
		return nil, "", err
	}
	return fresh, fresh.keys[0].ID, nil
}

// AdvanceStreamSigningKeys applies the rotation steps due at now (see
// advanced) and returns the stored set and whether it changed. It reads
// before it locks, so the usual call, with nothing due, writes nothing.
func AdvanceStreamSigningKeys(ctx context.Context, store StreamSigningKeysStore, now time.Time) (*StreamSigningKeys, bool, error) {
	current, err := LoadStreamSigningKeys(ctx, store)
	if err != nil || current == nil {
		return nil, false, err
	}
	if _, due := current.advanced(now); !due {
		return current, false, nil
	}
	changed := false
	keys, err := updateStreamSigningKeys(ctx, store, func(stored *StreamSigningKeys) (*StreamSigningKeys, error) {
		next, due := stored.advanced(now)
		if !due {
			return nil, nil
		}
		changed = true
		return next, nil
	})
	if err != nil {
		return nil, false, err
	}
	return keys, changed, nil
}
