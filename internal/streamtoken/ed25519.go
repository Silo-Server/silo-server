package streamtoken

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// AlgorithmEdDSA is the JWT alg of a stream token signed with the core's
// Ed25519 key. Only the core holds the private key; proxies hold the public
// key set, so a proxy can check a token but never mint one.
const AlgorithmEdDSA = "EdDSA"

var (
	// ErrProxyBinding reports an Ed25519 token that does not name a proxy
	// (renid), or names one other than the verifying proxy.
	ErrProxyBinding = errors.New("stream token: not bound to this proxy")
	// ErrNoSigningKey reports an Ed25519 signer built without a usable key.
	ErrNoSigningKey = errors.New("stream token: signing key is not configured")

	errSharedSecretPath = errors.New("an Ed25519 token carries a shared-secret media path")
	errNoOperation      = errors.New("an Ed25519 token names no session or play method")
	errNoVerifier       = errors.New("stream token: verifier is not configured")
)

// ed25519Claims is the claim set of an Ed25519 token: Claims, with the media
// path sealed for the egress proxy in spath2. An Ed25519 token never carries
// path or spath, which only the shared secret opens.
type ed25519Claims struct {
	Claims
	SealedMediaPathV2 string `json:"spath2,omitempty"`
}

// checkEd25519Binding enforces what every Ed25519 token names: an egress
// proxy, a session and a play method, and no shared-secret sealed path.
func checkEd25519Binding(c *Claims) error {
	if c.RoutingEgressNodeID <= 0 {
		return fmt.Errorf("%w: the token names no egress proxy", ErrProxyBinding)
	}
	if c.SessionID == "" || c.PlayMethod == "" {
		return errNoOperation
	}
	if c.SealedMediaPath != "" {
		return errSharedSecretPath
	}
	return nil
}

func (c *Claims) pathBinding(kid string) pathBinding {
	return pathBinding{kid: kid, sessionID: c.SessionID, method: c.PlayMethod, proxyID: c.RoutingEgressNodeID}
}

func clockNow(now func() time.Time) time.Time {
	if now == nil {
		return time.Now()
	}
	return now()
}

// Ed25519Signer mints Ed25519 stream tokens. It runs on the core only.
type Ed25519Signer struct {
	kid      string
	key      ed25519.PrivateKey
	proxyKey func(proxyID int) (string, error)
	now      func() time.Time
}

var _ Signer = (*Ed25519Signer)(nil)

// NewEd25519Signer returns a signer that signs with key under kid and seals
// media paths with the node key proxyKey returns for the token's egress
// proxy. kid is 1 to 128 bytes of [A-Za-z0-9._:-], the rule KeySet applies.
func NewEd25519Signer(kid string, key ed25519.PrivateKey, proxyKey func(proxyID int) (string, error)) (*Ed25519Signer, error) {
	if !validKeyID(kid) {
		return nil, fmt.Errorf("%w: kid must be 1 to %d of [A-Za-z0-9._:-]", ErrNoSigningKey, maxKeyIDLength)
	}
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: not an Ed25519 private key", ErrNoSigningKey)
	}
	return &Ed25519Signer{kid: kid, key: key, proxyKey: proxyKey, now: time.Now}, nil
}

// Sign mints a token for the proxy named by c.RoutingEgressNodeID. The claims
// must name that proxy, a session and a play method: an Ed25519 token is
// always bound to one proxy and one operation.
func (s *Ed25519Signer) Sign(c Claims, ttl time.Duration) (string, error) {
	if s == nil || !validKeyID(s.kid) || len(s.key) != ed25519.PrivateKeySize {
		return "", ErrNoSigningKey
	}
	if err := checkEd25519Binding(&c); err != nil {
		return "", err
	}
	ec := ed25519Claims{Claims: c}
	if c.MediaPath != "" {
		if s.proxyKey == nil {
			return "", ErrNoProxyKey
		}
		nodeKey, err := s.proxyKey(c.RoutingEgressNodeID)
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrNoProxyKey, err)
		}
		sealed, err := sealMediaPathV2(c.MediaPath, nodeKey, c.pathBinding(s.kid))
		if err != nil {
			return "", err
		}
		ec.MediaPath, ec.SealedMediaPathV2 = "", sealed
	}
	now := clockNow(s.now)
	ec.RegisteredClaims = jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		IssuedAt:  jwt.NewNumericDate(now),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, ec)
	token.Header["kid"] = s.kid
	return token.SignedString(s.key)
}

// ed25519Verifier checks the signature, kid and lifetime of an Ed25519 token
// and opens its sealed path. bind, when set, decides whether the token's
// proxy is acceptable here; pathKey returns the node key its path is sealed
// with.
type ed25519Verifier struct {
	keys    func() KeySet
	now     func() time.Time
	bind    func(proxyID int) error
	pathKey func(proxyID int) (string, error)
}

// keyfunc returns the key for the token's kid and records the kid. It
// refuses every method but EdDSA itself, in addition to the parser's
// algorithm list.
func (v *ed25519Verifier) keyfunc(now time.Time, kid *string) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodEdDSA {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		k, _ := t.Header["kid"].(string)
		var keys KeySet
		if v.keys != nil {
			keys = v.keys()
		}
		pub, err := keys.Lookup(k, now)
		if err != nil {
			return nil, err
		}
		*kid = k
		return pub, nil
	}
}

func (v *ed25519Verifier) verify(tokenString string) (*Claims, error) {
	now := clockNow(v.now)
	parser := jwt.NewParser(
		// Pin the algorithm: the header's alg never chooses how a key is
		// used, so HS256 over the public key bytes and alg none fail here.
		jwt.WithValidMethods([]string{AlgorithmEdDSA}),
		jwt.WithExpirationRequired(),
		jwt.WithStrictDecoding(),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	var ec ed25519Claims
	var kid string
	token, err := parser.ParseWithClaims(tokenString, &ec, v.keyfunc(now, &kid))
	if err != nil {
		return nil, fmt.Errorf("invalid stream token: %w", err)
	}
	if !token.Valid {
		return nil, errors.New("invalid stream token claims")
	}
	claims := ec.Claims
	if claims.MediaPath != "" {
		return nil, fmt.Errorf("invalid stream token claims: %w", errSharedSecretPath)
	}
	if err := checkEd25519Binding(&claims); err != nil {
		return nil, fmt.Errorf("invalid stream token claims: %w", err)
	}
	if v.bind != nil {
		if err := v.bind(claims.RoutingEgressNodeID); err != nil {
			return nil, fmt.Errorf("invalid stream token claims: %w", err)
		}
	}
	if ec.SealedMediaPathV2 != "" {
		path, err := v.openPath(ec.SealedMediaPathV2, claims.pathBinding(kid))
		if err != nil {
			return nil, fmt.Errorf("invalid stream token claims: %w", err)
		}
		claims.MediaPath = path
	}
	return &claims, nil
}

func (v *ed25519Verifier) openPath(sealed string, b pathBinding) (string, error) {
	if v.pathKey == nil {
		return "", ErrNoProxyKey
	}
	nodeKey, err := v.pathKey(b.proxyID)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoProxyKey, err)
	}
	return openMediaPathV2(sealed, nodeKey, b)
}

// ProxyVerifier is a key-based proxy's verifier. It accepts only Ed25519
// tokens signed by a current key in its key set and bound to its own node
// id, and opens their paths with its own node key. It refuses every HS256
// token: a key-based proxy has no shared secret to check one with. A zero
// ProxyVerifier refuses every token.
type ProxyVerifier struct {
	v ed25519Verifier
}

var _ Verifier = (*ProxyVerifier)(nil)

// NewProxyVerifier returns the verifier for the proxy whose stream_nodes id
// proxyID reports and whose node key nodeKey returns. Both are read per call,
// so a reloaded identity or key takes effect at once. An unknown id refuses
// every token.
func NewProxyVerifier(keys func() KeySet, proxyID func() (int, bool), nodeKey func() string) *ProxyVerifier {
	bind := func(tokenProxyID int) error {
		if proxyID == nil {
			return ErrProxyBinding
		}
		own, ok := proxyID()
		if !ok || own <= 0 || own != tokenProxyID {
			return ErrProxyBinding
		}
		return nil
	}
	pathKey := func(int) (string, error) {
		if nodeKey == nil {
			return "", ErrNoProxyKey
		}
		return nodeKey(), nil
	}
	return &ProxyVerifier{v: ed25519Verifier{keys: keys, now: time.Now, bind: bind, pathKey: pathKey}}
}

// Verify checks token for this proxy.
func (p *ProxyVerifier) Verify(token string) (*Claims, error) {
	if p == nil || p.v.bind == nil {
		return nil, ErrProxyBinding
	}
	return p.v.verify(token)
}

// CoreVerifier is the core's verifier. It accepts the shared-secret HS256
// token through hmac and the Ed25519 token through the key set, opening an
// Ed25519 token's path with the node key of the proxy it names. Each format
// is checked by a verifier pinned to its own algorithm, so the header only
// picks which one runs. A zero CoreVerifier refuses every token.
//
// It does not know who presented the token. A core route that verifies a
// token a node sends on a user's behalf must itself compare
// claims.RoutingEgressNodeID with the authenticated node's id, as the proxy
// verifier does for its own id.
type CoreVerifier struct {
	hmac Verifier
	ed   ed25519Verifier
}

var _ Verifier = (*CoreVerifier)(nil)

// NewCoreVerifier returns the core's verifier. proxyKey returns a proxy's
// node key by id.
func NewCoreVerifier(hmac Verifier, keys func() KeySet, proxyKey func(proxyID int) (string, error)) *CoreVerifier {
	return &CoreVerifier{hmac: hmac, ed: ed25519Verifier{keys: keys, now: time.Now, pathKey: proxyKey}}
}

// Verify checks token in either format.
func (c *CoreVerifier) Verify(token string) (*Claims, error) {
	if c == nil {
		return nil, errNoVerifier
	}
	if tokenAlgorithm(token) == AlgorithmEdDSA {
		return c.ed.verify(token)
	}
	if c.hmac == nil {
		return nil, ErrNoSecret
	}
	return c.hmac.Verify(token)
}

// tokenAlgorithm reads the alg header without verifying anything. It only
// routes a token to the verifier for its format, which checks it again.
func tokenAlgorithm(token string) string {
	header, _, ok := strings.Cut(token, ".")
	if !ok {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return ""
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return ""
	}
	return h.Alg
}
