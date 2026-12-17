package auth

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

var (
	// ErrStreamSigningKeysStale refuses an Ed25519 token while this server
	// has not read the stored keys for StreamSigningIssuanceGrace: the key it
	// holds may have been replaced, and a replaced key is only accepted for a
	// bounded time after that grace.
	ErrStreamSigningKeysStale = errors.New("stream tokens: the signing keys have not been read recently")
	// ErrStreamTokenBinding refuses claims that name another proxy than the
	// one the token is minted for.
	ErrStreamTokenBinding = errors.New("stream tokens: the claims name another proxy")
)

// StreamTokens mints and verifies the core's stream tokens in both formats:
// the shared-secret HS256 token, and the Ed25519 token a proxy that works
// from its own node key verifies. One is shared by everything in an API
// server that signs or checks a stream token.
//
// The zero value is not usable; a nil *StreamTokens refuses every call.
type StreamTokens struct {
	secret   func() string
	hmac     *streamtoken.HMAC
	proxyKey func(proxyID int) (string, error)
	verifier *streamtoken.CoreVerifier
	keys     atomic.Pointer[streamSigningReading]

	// advertises and now are replaced by tests.
	advertises func(*nodepool.Node) bool
	now        func() time.Time
}

// streamSigningReading is one reading of the stored keys, with the signer and
// the public set built from it once.
type streamSigningReading struct {
	public streamtoken.KeySet
	signer *streamtoken.Ed25519Signer
	readAt time.Time
}

// NewStreamTokens returns the service. secret returns auth.jwt_secret, read
// on every call. proxyKey returns a proxy's own node key by its stream_nodes
// id, or an error when that row is not a proxy with a usable key
// (nodepool.KeyRegistry.ProxyKey); nil means no proxy has one, so every token
// is HS256. The service holds no Ed25519 keys until SetKeys or Refresh.
func NewStreamTokens(secret func() string, proxyKey func(proxyID int) (string, error)) *StreamTokens {
	if proxyKey == nil {
		proxyKey = func(int) (string, error) { return "", nodepool.ErrNoNodeKey }
	}
	s := &StreamTokens{
		secret:   secret,
		hmac:     streamtoken.NewHMAC(secret),
		proxyKey: proxyKey,
		now:      time.Now,
		advertises: func(node *nodepool.Node) bool {
			return playback.NodeAdvertisesTransportFeature(node, playback.TransportFeatureStreamTokenEd25519V1)
		},
	}
	s.verifier = streamtoken.NewCoreVerifier(s.hmac, s.PublicKeys, proxyKey)
	return s
}

// SetKeys installs one reading of the stored keys; nil is a deployment that
// has none. The reading is immutable, so signing and verifying never lock.
func (s *StreamTokens) SetKeys(keys *StreamSigningKeys) error {
	if keys == nil {
		s.keys.Store(nil)
		return nil
	}
	kid, private, ok := keys.Signing()
	if !ok {
		return errors.New("stream tokens: the key set has no signing key")
	}
	signer, err := streamtoken.NewEd25519Signer(kid, private, s.proxyKey)
	if err != nil {
		return err
	}
	s.keys.Store(&streamSigningReading{public: keys.Public(), signer: signer, readAt: s.now()})
	return nil
}

// Refresh reads the stored keys and installs them. On an error the previous
// reading stays, and ages.
func (s *StreamTokens) Refresh(ctx context.Context, store StreamSigningKeysStore) error {
	keys, err := LoadStreamSigningKeys(ctx, store)
	if err != nil {
		return err
	}
	return s.SetKeys(keys)
}

// PublicKeys is the public key set as last read: what goes into a proxy's
// configuration document. Nil when the deployment has no keys.
func (s *StreamTokens) PublicKeys() streamtoken.KeySet {
	if s == nil {
		return nil
	}
	reading := s.keys.Load()
	if reading == nil {
		return nil
	}
	return reading.public
}

// MintsEd25519For reports whether a token for proxy node is minted in the
// Ed25519 format: the row is a proxy, its stored capability report advertises
// stream_token_ed25519_v1, and it has a usable node key to seal the media
// path with. Every other node, a nil one included, gets HS256.
//
// The answer is about the proxy alone. Whether this server can sign is not
// part of it, so a proxy that can only verify Ed25519 never gets an HS256
// token because the keys were missing: SignForProxy fails instead.
func (s *StreamTokens) MintsEd25519For(node *nodepool.Node) bool {
	if s == nil || node == nil || node.ID <= 0 || node.Type != nodepool.NodeTypeProxy || !s.advertises(node) {
		return false
	}
	key, err := s.proxyKey(node.ID)
	return err == nil && key != ""
}

// Sign mints the shared-secret HS256 token: for media this server serves
// itself, and for every token no proxy is named for.
func (s *StreamTokens) Sign(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	if s == nil {
		return "", streamtoken.ErrNoSecret
	}
	return s.hmac.Sign(claims, ttl)
}

// SignForProxy mints the token a client presents to proxy node. It is the
// Ed25519 token when MintsEd25519For(node), with renid set to the proxy's id
// and, on a playback token, the delivery proof; otherwise it is Sign, claims
// unchanged. Claims that already name another proxy in renid or pxnid are
// refused in the Ed25519 format, and a failure there is returned, never
// answered with an HS256 token.
func (s *StreamTokens) SignForProxy(node *nodepool.Node, claims streamtoken.Claims, ttl time.Duration) (string, error) {
	if !s.MintsEd25519For(node) {
		return s.Sign(claims, ttl)
	}
	if (claims.RoutingEgressNodeID != 0 && claims.RoutingEgressNodeID != node.ID) ||
		(claims.ProxyNodeID != 0 && claims.ProxyNodeID != node.ID) {
		return "", fmt.Errorf("%w: renid %d, pxnid %d, proxy %d", ErrStreamTokenBinding, claims.RoutingEgressNodeID, claims.ProxyNodeID, node.ID)
	}
	reading := s.keys.Load()
	if reading == nil {
		return "", streamtoken.ErrNoSigningKey
	}
	now := s.now()
	if now.Sub(reading.readAt) > StreamSigningIssuanceGrace {
		return "", ErrStreamSigningKeysStale
	}
	claims.RoutingEgressNodeID = node.ID
	if claims.AuthorizesPlaybackMedia() {
		proof, err := s.DeliveryProof(node.ID, claims.SessionID, now.Add(ttl))
		if err != nil {
			return "", err
		}
		claims.DeliveryProof = proof
	}
	return reading.signer.Sign(claims, ttl)
}

// Verify checks a stream token in either format and returns its claims with
// the media path opened. It does not know who presented the token: a route
// that checks a token a node sends must compare RoutingEgressNodeID with the
// node it authenticated.
func (s *StreamTokens) Verify(token string) (*streamtoken.Claims, error) {
	if s == nil {
		return nil, streamtoken.ErrNoSecret
	}
	return s.verifier.Verify(token)
}

// DeliveryProof returns the core's proof that playback session sessionID was
// routed through proxy proxyID, valid until expires
// (streamtoken.SignDeliveryProof).
func (s *StreamTokens) DeliveryProof(proxyID int, sessionID string, expires time.Time) (string, error) {
	if s == nil || s.secret == nil {
		return "", streamtoken.ErrNoSecret
	}
	return streamtoken.SignDeliveryProof(s.secret(), proxyID, sessionID, expires)
}

// VerifyDeliveryProof checks a delivery proof a proxy returned. proxyID is
// the id of the proxy the request was authenticated as.
func (s *StreamTokens) VerifyDeliveryProof(proof string, proxyID int, sessionID string) error {
	if s == nil || s.secret == nil {
		return streamtoken.ErrNoSecret
	}
	return streamtoken.VerifyDeliveryProof(s.secret(), proof, proxyID, sessionID, s.now())
}

// SignStreamTokenFor mints the stream token a client presents to proxy node,
// or to this server when node is nil. With the token service the proxy
// decides the format (SignForProxy): Ed25519 for a proxy that works from its
// own node key and advertises it, the shared-secret HS256 token for every
// other proxy and for this server. Without the service (a handler built
// without one, as tests build them) every token is HS256 under secret.
func SignStreamTokenFor(tokens *StreamTokens, secret string, node *nodepool.Node, claims streamtoken.Claims, ttl time.Duration) (string, error) {
	if tokens != nil {
		return tokens.SignForProxy(node, claims, ttl)
	}
	return streamtoken.Sign(claims, secret, ttl)
}

// VerifyStreamToken checks a stream token a client or a node presented to
// this server: either format with the token service, the shared-secret
// format under secret without it.
func VerifyStreamToken(tokens *StreamTokens, secret, token string) (*streamtoken.Claims, error) {
	if tokens != nil {
		return tokens.Verify(token)
	}
	return streamtoken.Verify(token, secret)
}
