package nodeauth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// RelayCredential is what a proxy is given to relay from one transcode node:
// the fields of the core's relay permit answer that sign.
type RelayCredential struct {
	// NodeURL is the node's registered URL, the one requests are built from.
	NodeURL string
	// Permit and WrappedKey are the permit and its signing key, wrapped for
	// this proxy.
	Permit, WrappedKey string
	// ValidFor is how long the core said the permit lives, counted from now
	// on the proxy's own clock, so a proxy whose clock differs from the
	// node's still stops in time. Zero or anything longer than
	// RelayPermitLifetime is RelayPermitLifetime.
	ValidFor time.Duration
	// Refused, when set, is called each time a node answers a request this
	// credential signed with 401 (ReloadKeysSoon): drop the credential and
	// ask the core for a fresh one. It must not block.
	Refused func()
}

// RelaySignError is a PermitSigner declining to sign: the permit has lapsed
// or does not cover the request, or the signer was asked for a key. It
// matches ErrNoNodeKey, so a relay answers it as it answers any node it
// cannot sign for, and Err says why.
type RelaySignError struct {
	Err error
}

func (e *RelaySignError) Error() string {
	return "node auth: relay permit cannot sign this request: " + e.Err.Error()
}

func (e *RelaySignError) Unwrap() []error { return []error{ErrNoNodeKey, e.Err} }

var errPermitHoldsNoKey = errors.New("a relay permit holds no node key")

// PermitSigner is the Keyring of one relay: it signs requests to one
// transcode node under one relay permit, and holds no node key. It never
// changes, so it is safe for the concurrent requests of that relay, the
// segment acknowledgement included; a fresh permit is a new PermitSigner.
type PermitSigner struct {
	base     relayBase
	nodeURL  string
	permit   string
	parsed   RelayPermit
	key      []byte
	deadline time.Time
	refused  func()
}

// NewPermitSigner opens cred for proxy proxyID, which holds proxyKey. It
// refuses a wrapped key that does not open and a permit minted for another
// proxy.
func NewPermitSigner(proxyKey string, proxyID int, cred RelayCredential) (*PermitSigner, error) {
	if proxyKey == "" || proxyID <= 0 {
		return nil, ErrNoNodeIdentity
	}
	base, ok := parseRelayBase(cred.NodeURL)
	if !ok {
		return nil, fmt.Errorf("%w: the relay permit names no usable node URL", ErrUnknownNode)
	}
	key, err := UnwrapRelayKey(proxyKey, cred.Permit, cred.WrappedKey)
	if err != nil {
		return nil, err
	}
	parsed, err := ParseRelayPermit(cred.Permit)
	if err != nil {
		return nil, err
	}
	if parsed.ProxyID != proxyID {
		return nil, fmt.Errorf("%w: minted for proxy %d, not %d", ErrRelayPermit, parsed.ProxyID, proxyID)
	}
	valid := cred.ValidFor
	if valid <= 0 || valid > RelayPermitLifetime {
		valid = RelayPermitLifetime
	}
	return &PermitSigner{
		base: base, nodeURL: cred.NodeURL, permit: cred.Permit, parsed: *parsed, key: key,
		deadline: time.Now().Add(valid), refused: cred.Refused,
	}, nil
}

// KeyFor always fails: a permit holds no key to hand out. SignWith never
// calls it, because the signer is a RequestSigner.
func (s *PermitSigner) KeyFor(Target, string) (string, error) {
	return "", &RelaySignError{Err: errPermitHoldsNoKey}
}

// SignRequest signs req under the permit (see SignRelay). It signs only for
// its own transcode node: another target kind, another nodeURL, or a request
// addressed elsewhere is ErrUnknownNode. A lapsed permit, or a request the
// permit does not cover, is a *RelaySignError. Either way the request goes
// unsigned.
func (s *PermitSigner) SignRequest(req *http.Request, target Target, nodeURL string) error {
	return s.signRequest(req, target, nodeURL, time.Now())
}

func (s *PermitSigner) signRequest(req *http.Request, target Target, nodeURL string, now time.Time) error {
	if target != TargetTranscode {
		return fmt.Errorf("%w: a relay permit signs for its transcode node only", ErrUnknownNode)
	}
	if base, ok := parseRelayBase(nodeURL); !ok || base != s.base || !s.base.serves(req.URL) {
		return fmt.Errorf("%w: the relay permit is for another node", ErrUnknownNode)
	}
	if !now.Before(s.deadline) {
		return &RelaySignError{Err: ErrRelayExpired}
	}
	if err := signRelay(req, s.nodeURL, s.permit, s.key, now); err != nil {
		return &RelaySignError{Err: err}
	}
	return nil
}

// ReloadKeysSoon reports that the node refused a request this signer signed
// (KeyReloader). It calls the credential's Refused hook; the signer itself
// has nothing to reload.
func (s *PermitSigner) ReloadKeysSoon() {
	if s.refused != nil {
		s.refused()
	}
}

// Permit returns what the signer's permit allows.
func (s *PermitSigner) Permit() RelayPermit {
	permit := s.parsed
	permit.Ops = slices.Clone(permit.Ops)
	return permit
}

// NodeURL returns the node URL the signer signs for, as it was given.
func (s *PermitSigner) NodeURL() string { return s.nodeURL }

// Expired reports whether the signer has stopped signing: its permit's
// lifetime, counted on this proxy's clock, is over.
func (s *PermitSigner) Expired() bool { return !time.Now().Before(s.deadline) }

// relayBase is a node URL reduced to what must agree between the URL a
// permit was issued for and the URL a request is signed for: scheme, host
// and path prefix, without a trailing slash.
type relayBase struct {
	scheme, host, prefix string
}

func parseRelayBase(nodeURL string) (relayBase, bool) {
	parsed, err := url.Parse(strings.TrimSpace(nodeURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return relayBase{}, false
	}
	return relayBase{
		scheme: parsed.Scheme,
		host:   strings.ToLower(parsed.Host),
		prefix: strings.TrimRight(parsed.EscapedPath(), "/"),
	}, true
}

// serves reports whether target is addressed to the node at b.
func (b relayBase) serves(target *url.URL) bool {
	return target != nil && strings.EqualFold(target.Scheme, b.scheme) && strings.EqualFold(target.Host, b.host) &&
		strings.HasPrefix(target.EscapedPath(), b.prefix+"/")
}
