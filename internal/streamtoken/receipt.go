package streamtoken

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A proxy signs its probe receipts with its own node key: HS256 under a key
// derived from it, with the header kid "node:<id>". The core takes the kid's
// node id, finds that proxy's key, and accepts the receipt only for the host
// the kid names. A receipt without a kid is the API host's shared-secret
// receipt, verified with Verify.
const (
	// NodeReceiptKeyIDPrefix starts the kid of a receipt a proxy signs with
	// its own node key.
	NodeReceiptKeyIDPrefix = "node:"
	// MaxNodeReceiptLifetime bounds the lifetime a node receipt may claim. A
	// proxy signs them for two minutes.
	MaxNodeReceiptLifetime = 5 * time.Minute
	// NodeReceiptClockSkew is how far the signing proxy's clock may run
	// from the verifying server's, as for signed node requests: a receipt
	// is stamped with the proxy's clock and reported moments later.
	NodeReceiptClockSkew = 30 * time.Second

	nodeReceiptKeyInfo = "silo/connection-receipt/v1"
)

var (
	// ErrNodeReceiptKeyID reports a receipt kid that is not "node:<id>" with
	// a positive decimal id.
	ErrNodeReceiptKeyID = errors.New("connection receipt: malformed key id")
	// ErrNodeReceiptClaims reports a node receipt whose claims are not a
	// regular receipt of the host its kid names.
	ErrNodeReceiptClaims = errors.New("connection receipt: claims do not match the signing node")
)

// NodeReceiptKeyID is the kid of node nodeID's receipts.
func NodeReceiptKeyID(nodeID int) string {
	return NodeReceiptKeyIDPrefix + strconv.Itoa(nodeID)
}

// ReceiptKeyID reads the kid header of a receipt without verifying anything,
// and whether the header has one at all. It only routes a receipt to its
// verifier: a receipt with a kid is a node receipt and is verified by
// VerifyNodeReceipt alone, never with the shared secret.
func ReceiptKeyID(token string) (string, bool) {
	header, _, ok := strings.Cut(token, ".")
	if !ok {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return "", false
	}
	var h struct {
		Kid *string `json:"kid"`
	}
	if json.Unmarshal(raw, &h) != nil || h.Kid == nil {
		return "", false
	}
	return *h.Kid, true
}

// parseNodeReceiptKeyID returns the node id of a "node:<id>" kid. Only the
// canonical form passes: a positive decimal id without sign or leading zeros.
func parseNodeReceiptKeyID(kid string) (int, error) {
	digits, ok := strings.CutPrefix(kid, NodeReceiptKeyIDPrefix)
	if !ok {
		return 0, ErrNodeReceiptKeyID
	}
	id, err := strconv.Atoi(digits)
	if err != nil || id <= 0 || strconv.Itoa(id) != digits {
		return 0, ErrNodeReceiptKeyID
	}
	return id, nil
}

// nodeReceiptKey derives the receipt signing key from a node key, so the
// node key itself signs only node requests.
func nodeReceiptKey(nodeKey string) ([]byte, error) {
	if strings.TrimSpace(nodeKey) == "" {
		return nil, ErrNoProxyKey
	}
	return hkdf.Key(sha256.New, []byte(nodeKey), nil, nodeReceiptKeyInfo, 32)
}

// SignNodeReceipt signs a connection receipt as node nodeID with its node key.
// claims must be a regular receipt whose Host is "node:<nodeID>": a proxy
// serves no direct path, and it signs for no host but itself.
func SignNodeReceipt(claims Claims, ttl time.Duration, nodeID int, nodeKey string) (string, error) {
	if nodeID <= 0 {
		return "", ErrNodeReceiptKeyID
	}
	if ttl <= 0 || ttl > MaxNodeReceiptLifetime {
		return "", fmt.Errorf("connection receipt: lifetime %s out of range", ttl)
	}
	kid := NodeReceiptKeyID(nodeID)
	if !nodeReceiptClaimsValid(&claims, kid) {
		return "", ErrNodeReceiptClaims
	}
	key, err := nodeReceiptKey(nodeKey)
	if err != nil {
		return "", err
	}
	now := time.Now()
	claims.RegisteredClaims = jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		IssuedAt:  jwt.NewNumericDate(now),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	token.Header["kid"] = kid
	return token.SignedString(key)
}

// VerifyNodeReceipt checks a receipt signed by SignNodeReceipt. nodeKey
// returns the key of the proxy the kid names, and an error for a node that is
// unknown, not a proxy, or holds no key. The receipt must be HS256 under that
// key, unexpired and not issued in the future (each within
// NodeReceiptClockSkew), with a bounded lifetime, and a regular receipt of
// the host the kid names. Errors wrap the JWT error, so an expired receipt is
// jwt.ErrTokenExpired as with Verify.
func VerifyNodeReceipt(token string, nodeKey func(nodeID int) (string, error)) (*Claims, error) {
	kid, ok := ReceiptKeyID(token)
	if !ok {
		return nil, ErrNodeReceiptKeyID
	}
	nodeID, err := parseNodeReceiptKeyID(kid)
	if err != nil {
		return nil, err
	}
	if nodeKey == nil {
		return nil, ErrNoProxyKey
	}
	claims := &Claims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) {
		raw, err := nodeKey(nodeID)
		if err != nil {
			return nil, err
		}
		return nodeReceiptKey(raw)
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired(), jwt.WithIssuedAt(),
		jwt.WithLeeway(NodeReceiptClockSkew))
	if err != nil {
		return nil, fmt.Errorf("invalid connection receipt: %w", err)
	}
	if !parsed.Valid || claims.IssuedAt == nil || claims.ExpiresAt.Sub(claims.IssuedAt.Time) > MaxNodeReceiptLifetime {
		return nil, ErrNodeReceiptClaims
	}
	if !nodeReceiptClaimsValid(claims, kid) {
		return nil, ErrNodeReceiptClaims
	}
	return claims, nil
}

// nodeReceiptClaimsValid reports whether claims are a regular receipt of the
// host kid names, for an account and a device, carrying nothing else a
// receipt never holds.
func nodeReceiptClaimsValid(c *Claims, kid string) bool {
	return c.PlayMethod == PlayMethodConnectionReceipt && c.Host == kid && c.UserID > 0 && c.DeviceID != "" &&
		c.ConnectionClass == ConnectionClassRegular && c.ConnectionKey == "" && c.PathGeneration == 0 &&
		c.MediaPath == "" && c.SealedMediaPath == "" && c.SessionID == ""
}
