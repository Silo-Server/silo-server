package nodecontrol

import (
	"encoding/json"
	"fmt"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// Defaults a proxy applies when its document does not carry the setting.
const (
	// DefaultGrantCacheMillis is how long a proxy may reuse an authorized
	// /stream/v3 grant before asking the core again.
	DefaultGrantCacheMillis = 2000
	// DefaultSyncMillis is how often a proxy reconciles what it serves with
	// the core's revocations.
	DefaultSyncMillis = 1000
)

// StreamTokenKeys is the public Ed25519 stream token key set in a proxy's
// document: streamtoken.KeySet in its JSON form, a JWK set
// ({"keys":[{"kty":"OKP","crv":"Ed25519","kid":"...","x":"...","not_after":0}]}).
// It never holds a private key; the reader refuses one.
type StreamTokenKeys struct {
	streamtoken.KeySet
}

// Schema describes the JWK set form, which the Go type (a slice) does not
// show.
func (StreamTokenKeys) Schema(huma.Registry) *huma.Schema {
	text := func(description string) *huma.Schema {
		return &huma.Schema{Type: huma.TypeString, Description: description}
	}
	key := &huma.Schema{
		Type:                 huma.TypeObject,
		AdditionalProperties: false,
		Required:             []string{"kty", "crv", "kid", "x"},
		Properties: map[string]*huma.Schema{
			"kty": {Type: huma.TypeString, Enum: []any{"OKP"}},
			"crv": {Type: huma.TypeString, Enum: []any{"Ed25519"}},
			"kid": text("Key id: the kid header of the tokens signed with this key."),
			"x":   text("The 32-byte public key in unpadded base64url."),
			"not_after": {Type: huma.TypeInteger, Format: "int64",
				Description: "Unix second after which tokens naming this key are refused. Absent while the key is not being retired."},
		},
	}
	return &huma.Schema{
		Type:                 huma.TypeObject,
		Description:          "Public Ed25519 stream token keys, as a JWK set.",
		AdditionalProperties: false,
		Required:             []string{"keys"},
		Properties:           map[string]*huma.Schema{"keys": {Type: huma.TypeArray, Items: key}},
	}
}

// proxyStreamTokenKeys is the key set a proxy's document carries for keys, or
// nil for none. It encodes the set once to check it: the document's revision
// is a hash of its JSON, and a set that does not encode would leave the hash
// of nothing.
func proxyStreamTokenKeys(keys streamtoken.KeySet) (*StreamTokenKeys, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if _, err := json.Marshal(keys); err != nil {
		return nil, fmt.Errorf("stream token keys for a proxy document: %w", err)
	}
	return &StreamTokenKeys{KeySet: keys}, nil
}

// TokenKeys is the public stream token key set of the document, nil when it
// carries none.
func (p *ProxyConfig) TokenKeys() streamtoken.KeySet {
	if p == nil || p.StreamTokenKeys == nil {
		return nil
	}
	return p.StreamTokenKeys.KeySet
}

// GrantCacheMS is how long the proxy may reuse an authorized grant, in
// milliseconds: the document's grant_cache_ms, where 0 is never, or
// DefaultGrantCacheMillis when the document does not say.
func (p *ProxyConfig) GrantCacheMS() int {
	if p == nil || p.GrantCacheMillis == nil || *p.GrantCacheMillis < 0 {
		return DefaultGrantCacheMillis
	}
	return *p.GrantCacheMillis
}

// SyncMS is how often the proxy reconciles with the core, in
// milliseconds: the document's sync_ms, or DefaultSyncMillis when the
// document does not say or names no positive interval.
func (p *ProxyConfig) SyncMS() int {
	if p == nil || p.SyncMillis == nil || *p.SyncMillis <= 0 {
		return DefaultSyncMillis
	}
	return *p.SyncMillis
}
