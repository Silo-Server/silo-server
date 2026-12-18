package nodeauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A relay permit lets a proxy that holds no transcode node's key relay one
// transport or one download artifact from one node. The core, which holds the
// node's key, mints the permit and derives a signing key from it:
//
//	signing key = HMAC-SHA256(HKDF(node key, "silo/relay-permit/v1"), permit)
//
// The proxy gets the permit and that signing key (wrapped under the proxy's
// own key, see WrapRelayKey) and signs each relayed request with it. The node
// derives the same signing key from the permit it is shown, so it keeps no
// record of the permits in use. The permit carries no tag of its own: a
// changed permit has another signing key, which only a holder of the node key
// can compute, so the signing key a proxy holds authorizes that permit and no
// other.

// RelayScheme is the Authorization scheme of a request signed under a relay
// permit.
const RelayScheme = "Silo-Relay-HMAC-SHA256"

const (
	// RelayPermitVersion is the permit format this package mints and accepts.
	RelayPermitVersion = 1
	// RelayPermitLifetime is how long a permit may live: MintRelayPermit
	// refuses a later expiry.
	RelayPermitLifetime = 30 * time.Second
	// RelayExpiryLeeway is how long past its expiry a node still accepts a
	// permit, for a node whose clock runs ahead of the core's: the clock
	// skew a signed node request tolerates (maxSkew).
	RelayExpiryLeeway = maxSkew

	// RelayStreamTokenHeader and RelayGenerationHeader are the two headers a
	// relay signature covers besides the request line and the body: the
	// stream token a node rebuilds a lost session from, and the generation a
	// segment acknowledgement answers. Both are signed as sent, empty when
	// absent, so set them before signing.
	RelayStreamTokenHeader = "X-Silo-Stream-Token" //nolint:gosec // a header name, not a credential
	RelayGenerationHeader  = "X-Silo-Transcode-Segment-Generation"

	// relayKeyLabel is the HKDF info string of the key that derives relay
	// signing keys from a node key. Nothing else uses it.
	relayKeyLabel = "silo/relay-permit/v1"
	// relayCanonicalVersion opens the signed string of a relayed request.
	relayCanonicalVersion = "silo-relay-request-v1"

	// maxRelayAuthorizationBytes bounds the Authorization value a node parses.
	maxRelayAuthorizationBytes = 2048
	// relaySigningKeySize is the size of a permit's signing key.
	relaySigningKeySize = sha256.Size
)

var (
	// ErrRelayPermit reports a relay permit that is malformed, not in
	// canonical form, or names something no permit may.
	ErrRelayPermit = errors.New("node auth: invalid relay permit")
	// ErrRelayExpired reports a relay permit past its expiry, or one that
	// expires later than a permit may live.
	ErrRelayExpired = errors.New("node auth: relay permit is outside its lifetime")
	// ErrRelayScope reports a request a relay permit does not cover: another
	// node, operation, transport or artifact, or a route no permit covers.
	ErrRelayScope = errors.New("node auth: relay permit does not cover this request")
)

// refuseRelay is VerifyRelay's refusal for reason. It matches ErrUnauthorized,
// so a caller that only answers 401 need not tell the reasons apart.
func refuseRelay(reason error) error {
	return fmt.Errorf("%w: %w", ErrUnauthorized, reason)
}

// IsRelayRequest reports whether r presents a relay permit, so a receiver that
// accepts both knows whether VerifyRelay or VerifySigned judges it. It says
// nothing about whether the permit is valid.
func IsRelayRequest(r *http.Request) bool {
	scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, RelayScheme)
}

// MintRelayPermit encodes permit for the transcode node that holds nodeKey
// and returns it with the signing key that node will accept for it. A zero V
// is the current version, and Ops are put in canonical order. The expiry must
// be ahead by at most RelayPermitLifetime (see RelayPermitExpiry).
//
// The signing key is a credential: hand it to a proxy only through
// WrapRelayKey.
func MintRelayPermit(nodeKey string, permit RelayPermit) (string, []byte, error) {
	return mintRelayPermit(nodeKey, permit, time.Now())
}

func mintRelayPermit(nodeKey string, permit RelayPermit, now time.Time) (string, []byte, error) {
	if nodeKey == "" {
		return "", nil, ErrNoSecret
	}
	if permit.V == 0 {
		permit.V = RelayPermitVersion
	}
	permit.Ops = canonicalRelayOps(permit.Ops)
	if err := permit.validate(); err != nil {
		return "", nil, err
	}
	if remaining := time.Unix(permit.Exp, 0).Sub(now); remaining <= 0 || remaining > RelayPermitLifetime {
		return "", nil, ErrRelayExpired
	}
	encoded, err := permit.encode()
	if err != nil {
		return "", nil, err
	}
	key, err := relaySigningKey(nodeKey, encoded)
	if err != nil {
		return "", nil, err
	}
	return encoded, key, nil
}

// RelayPermitExpiry is the Exp of a permit minted at now with the full
// lifetime.
func RelayPermitExpiry(now time.Time) int64 {
	return now.Add(RelayPermitLifetime).Unix()
}

// relaySigningKey derives the signing key of permit, the encoded string as
// minted and as sent, under nodeKey.
func relaySigningKey(nodeKey, permit string) ([]byte, error) {
	key, err := derivedMACKey(relayKeyLabel, nodeKey)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(permit))
	return mac.Sum(nil), nil
}

// SignRelay authenticates req for the transcode node registered at nodeURL
// under permit, with the signing key the core derived for it. The signature
// covers the method, the path relative to nodeURL, the query, the body hash,
// and the RelayStreamTokenHeader and RelayGenerationHeader values, so call it
// once those are final and just before sending. A request the permit does
// not cover is refused here (ErrRelayScope) and never sent. The permit's
// expiry is the node's to judge, by its own clock.
func SignRelay(req *http.Request, nodeURL, permit string, signingKey []byte) error {
	return signRelay(req, nodeURL, permit, signingKey, time.Now())
}

func signRelay(req *http.Request, nodeURL, permit string, signingKey []byte, now time.Time) error {
	if len(signingKey) != relaySigningKeySize {
		return ErrNoSecret
	}
	parsed, err := ParseRelayPermit(permit)
	if err != nil {
		return err
	}
	path := workerPath(req.URL, nodeURL)
	if route, ok := RelayRouteOf(req.Method, path); !ok || !parsed.Allows(route) {
		return ErrRelayScope
	}
	token, generation, ok := relaySignedHeaders(req.Header)
	if !ok {
		return fmt.Errorf("node auth: %s or %s is set more than once", RelayStreamTokenHeader, RelayGenerationHeader)
	}
	bodyHash, err := outgoingBodyHash(req)
	if err != nil {
		return fmt.Errorf("node auth: hash request body: %w", err)
	}
	timestamp := strconv.FormatInt(now.Unix(), 10)
	body := hex.EncodeToString(bodyHash)
	mac := relayRequestMAC(signingKey, permit, timestamp, req.Method, path, req.URL.RawQuery, body, token, generation)
	req.Header.Set("Authorization", RelayScheme+" p="+permit+",t="+timestamp+",b="+body+",sig="+hex.EncodeToString(mac))
	return nil
}

// VerifyRelay checks that r was signed under a relay permit the core minted
// for the transcode node nodeID that holds nodeKey, and that the permit covers
// r: its node, its lifetime, and the operation and transport or artifact of
// r's route. It returns the permit. Every refusal matches ErrUnauthorized;
// ErrRelayPermit, ErrRelayExpired and ErrRelayScope say why.
//
// Like VerifySigned it checks the MAC before it reads the permit or any body,
// enforces the 30-second window on the request's timestamp and the 1 MiB body
// bound, and leaves a verified body readable for the handler. It keeps no
// state: a captured request verifies again until its timestamp or its permit
// expires, with nothing in it changed.
func VerifyRelay(r *http.Request, nodeKey string, nodeID int) (*RelayPermit, error) {
	return verifyRelay(r, nodeKey, nodeID, time.Now())
}

func verifyRelay(r *http.Request, nodeKey string, nodeID int, now time.Time) (*RelayPermit, error) {
	if nodeKey == "" {
		return nil, ErrNoSecret
	}
	if nodeID <= 0 {
		return nil, ErrNoNodeIdentity
	}
	fields, ok := relayAuthorization(r.Header)
	if !ok {
		return nil, ErrUnauthorized
	}
	seconds, err := strconv.ParseInt(fields.timestamp, 10, 64)
	if err != nil || strconv.FormatInt(seconds, 10) != fields.timestamp {
		return nil, ErrUnauthorized
	}
	got, err := hex.DecodeString(fields.signature)
	if err != nil || len(got) != sha256.Size {
		return nil, ErrUnauthorized
	}
	bodyHash, err := hex.DecodeString(fields.body)
	if err != nil || len(bodyHash) != sha256.Size {
		return nil, ErrUnauthorized
	}
	// The signature covers one value of each header; a second copy could
	// carry a token or a generation it does not cover.
	token, generation, ok := relaySignedHeaders(r.Header)
	if !ok {
		return nil, ErrUnauthorized
	}
	key, err := relaySigningKey(nodeKey, fields.permit)
	if err != nil {
		return nil, ErrUnauthorized
	}
	path := r.URL.EscapedPath()
	want := relayRequestMAC(key, fields.permit, fields.timestamp, r.Method, path, r.URL.RawQuery, fields.body, token, generation)
	if !hmac.Equal(got, want) {
		if suppressed, ok := badSignatureLog.allow(); ok {
			slog.WarnContext(r.Context(), "refused a relayed request with an invalid signature; check that the core mints relay permits with this node's current key and that nothing in front of the node rewrites the request path, query or stream token",
				"component", "nodeauth", "direction", "relay", "remote_addr", r.RemoteAddr, "suppressed", suppressed)
		}
		return nil, ErrUnauthorized
	}
	// A matching MAC means a holder of the node key minted exactly these
	// permit bytes, so everything read from them below is the core's word.
	permit, err := ParseRelayPermit(fields.permit)
	if err != nil {
		warnRelayRefusal(r, nil, "the core minted a permit this node cannot read; check that both run compatible versions")
		return nil, refuseRelay(ErrRelayPermit)
	}
	if permit.NodeID != nodeID {
		warnRelayRefusal(r, permit, "the permit was minted for another node")
		return nil, refuseRelay(ErrRelayScope)
	}
	expiry := time.Unix(permit.Exp, 0)
	if now.Sub(expiry) > RelayExpiryLeeway || expiry.Sub(now) > RelayPermitLifetime+maxSkew {
		if suppressed, ok := relayExpiredLog.allow(); ok {
			slog.WarnContext(r.Context(), "refused a relay permit outside its lifetime; check that the clocks of this node and the core agree",
				"component", "nodeauth", "direction", "relay", "remote_addr", r.RemoteAddr, "proxy_id", permit.ProxyID,
				"expired_seconds_ago", int64(now.Sub(expiry).Seconds()), "suppressed", suppressed)
		}
		return nil, refuseRelay(ErrRelayExpired)
	}
	if skew := now.Sub(time.Unix(seconds, 0)); skew > maxSkew || skew < -maxSkew {
		if suppressed, ok := staleLog.allow(); ok {
			slog.WarnContext(r.Context(), "refused a relayed request outside the 30-second window; check that the clocks of this node and the proxy agree",
				"component", "nodeauth", "direction", "relay", "remote_addr", r.RemoteAddr, "proxy_id", permit.ProxyID,
				"offset_seconds", int64(skew.Seconds()), "suppressed", suppressed)
		}
		return nil, ErrUnauthorized
	}
	if route, ok := RelayRouteOf(r.Method, path); !ok || !permit.Allows(route) {
		warnRelayRefusal(r, permit, "the permit does not cover this operation, transport or artifact")
		return nil, refuseRelay(ErrRelayScope)
	}
	if !bodyMatches(r, bodyHash) {
		if suppressed, ok := badBodyLog.allow(); ok {
			slog.WarnContext(r.Context(), "refused a relayed request whose body does not match its signature; check that nothing in front of the node changes request bodies",
				"component", "nodeauth", "direction", "relay", "remote_addr", r.RemoteAddr, "suppressed", suppressed)
		}
		return nil, ErrUnauthorized
	}
	return permit, nil
}

var relayExpiredLog, relayScopeLog logThrottle

// warnRelayRefusal logs a refusal of a request whose signature was valid, so
// its permit is the core's: at most one line per ten minutes for all of them.
func warnRelayRefusal(r *http.Request, permit *RelayPermit, reason string) {
	suppressed, ok := relayScopeLog.allow()
	if !ok {
		return
	}
	attrs := []any{"component", "nodeauth", "direction", "relay", "reason", reason, "remote_addr", r.RemoteAddr, "method", r.Method, "suppressed", suppressed}
	if permit != nil {
		attrs = append(attrs, "proxy_id", permit.ProxyID, "permit_node_id", permit.NodeID, "permit_ops", strings.Join(permit.Ops, ","))
	}
	slog.WarnContext(r.Context(), "refused a relayed request with a valid signature; its relay permit does not allow it", attrs...)
}

type relayParams struct {
	permit, timestamp, body, signature string
}

// relayAuthorization reads
// "Silo-Relay-HMAC-SHA256 p=<permit>,t=<unix seconds>,b=<hex body SHA-256>,sig=<hex>"
// from header. The fields may come in any order, but each exactly once and
// nothing else, in one Authorization header of bounded size.
func relayAuthorization(header http.Header) (relayParams, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 || len(values[0]) > maxRelayAuthorizationBytes {
		return relayParams{}, false
	}
	scheme, params, _ := strings.Cut(values[0], " ")
	if !strings.EqualFold(scheme, RelayScheme) {
		return relayParams{}, false
	}
	var fields relayParams
	for part := range strings.SplitSeq(params, ",") {
		name, value, _ := strings.Cut(part, "=")
		var field *string
		switch name {
		case "p":
			field = &fields.permit
		case "t":
			field = &fields.timestamp
		case "b":
			field = &fields.body
		case "sig":
			field = &fields.signature
		}
		if field == nil || *field != "" || value == "" {
			return relayParams{}, false
		}
		*field = value
	}
	ok := fields.permit != "" && len(fields.permit) <= maxRelayPermitBytes &&
		fields.timestamp != "" && fields.body != "" && fields.signature != ""
	return fields, ok
}

// relaySignedHeaders returns the two header values a relay signature covers,
// without the optional whitespace a server trims on receipt. ok is false when
// either header is set more than once.
func relaySignedHeaders(header http.Header) (token, generation string, ok bool) {
	if len(header.Values(RelayStreamTokenHeader)) > 1 || len(header.Values(RelayGenerationHeader)) > 1 {
		return "", "", false
	}
	return strings.Trim(header.Get(RelayStreamTokenHeader), " \t"), strings.Trim(header.Get(RelayGenerationHeader), " \t"), true
}

// relayRequestMAC signs the canonical form of one relayed request with a
// permit's signing key. Each field is written with its length first, so no
// two requests sign alike whatever their path, query or header values hold.
func relayRequestMAC(signingKey []byte, permit, timestamp, method, path, rawQuery, bodyHash, token, generation string) []byte {
	if path == "" {
		path = "/"
	}
	mac := hmac.New(sha256.New, signingKey)
	for _, field := range []string{relayCanonicalVersion, permit, timestamp, method, path, rawQuery, bodyHash, token, generation} {
		writeField(mac, []byte(field))
	}
	return mac.Sum(nil)
}
