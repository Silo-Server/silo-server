package streamtoken

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	receiptProxyKey = "snk1_7_proxy-seven-key-material"
	receiptOtherKey = "snk1_8_proxy-eight-key-material"
)

func nodeReceiptClaims(host string) Claims {
	return Claims{
		PlayMethod: PlayMethodConnectionReceipt, UserID: 42, DeviceID: "tv-1",
		Host: host, ConnectionClass: ConnectionClassRegular,
	}
}

func receiptKeys(keys map[int]string) func(int) (string, error) {
	return func(id int) (string, error) {
		if key, ok := keys[id]; ok {
			return key, nil
		}
		return "", errors.New("not a keyed proxy")
	}
}

// TestNodeReceiptRoundTrip: a proxy's receipt carries kid node:<id> and
// verifies with that proxy's key, and only with it.
func TestNodeReceiptRoundTrip(t *testing.T) {
	receipt, err := SignNodeReceipt(nodeReceiptClaims("node:7"), 2*time.Minute, 7, receiptProxyKey)
	if err != nil {
		t.Fatal(err)
	}
	if kid, ok := ReceiptKeyID(receipt); !ok || kid != "node:7" {
		t.Fatalf("kid = %q, %v", kid, ok)
	}
	claims, err := VerifyNodeReceipt(receipt, receiptKeys(map[int]string{7: receiptProxyKey}))
	if err != nil || claims.Host != "node:7" || claims.UserID != 42 || claims.DeviceID != "tv-1" {
		t.Fatalf("verify = %+v, %v", claims, err)
	}
	// Another proxy's key, or no key for node 7, refuses it.
	for name, keys := range map[string]map[int]string{
		"another proxy's key": {7: receiptOtherKey},
		"no key for node 7":   {8: receiptOtherKey},
	} {
		if _, err := VerifyNodeReceipt(receipt, receiptKeys(keys)); err == nil {
			t.Fatalf("%s: receipt verified", name)
		}
	}
	// The node key signs nothing directly: an HS256 receipt under the raw key
	// is not a node receipt.
	raw := jwt.NewWithClaims(jwt.SigningMethodHS256, withTimes(nodeReceiptClaims("node:7"), time.Minute))
	raw.Header["kid"] = "node:7"
	rawReceipt, err := raw.SignedString([]byte(receiptProxyKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyNodeReceipt(rawReceipt, receiptKeys(map[int]string{7: receiptProxyKey})); err == nil {
		t.Fatal("a receipt signed with the raw node key verified")
	}
}

func withTimes(c Claims, ttl time.Duration) Claims {
	now := time.Now()
	c.RegisteredClaims = jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(ttl))}
	return c
}

// signWithReceiptKey signs claims as a node receipt with an arbitrary kid,
// bypassing SignNodeReceipt's own checks, as a forger holding key would.
func signWithReceiptKey(t *testing.T, claims Claims, kid, nodeKey string, ttl time.Duration) string {
	t.Helper()
	key, err := nodeReceiptKey(nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, withTimes(claims, ttl))
	token.Header["kid"] = kid
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// TestNodeReceiptRefusesAnotherHostOrClass: a proxy's key signs receipts for
// its own host only, of the regular class, with a bounded lifetime.
func TestNodeReceiptRefusesAnotherHostOrClass(t *testing.T) {
	keys := receiptKeys(map[int]string{7: receiptProxyKey, 8: receiptOtherKey})
	direct := nodeReceiptClaims("node:7")
	direct.ConnectionClass, direct.ConnectionKey, direct.PathGeneration = ConnectionClassDirect, "direct:k", 3
	for name, receipt := range map[string]string{
		"host of another proxy":  signWithReceiptKey(t, nodeReceiptClaims("node:8"), "node:7", receiptProxyKey, time.Minute),
		"api host":               signWithReceiptKey(t, nodeReceiptClaims(ConnectionReceiptHostAPI), "node:7", receiptProxyKey, time.Minute),
		"kid of another proxy":   signWithReceiptKey(t, nodeReceiptClaims("node:8"), "node:8", receiptProxyKey, time.Minute),
		"direct class":           signWithReceiptKey(t, direct, "node:7", receiptProxyKey, time.Minute),
		"long lifetime":          signWithReceiptKey(t, nodeReceiptClaims("node:7"), "node:7", receiptProxyKey, time.Hour),
		"padded kid":             signWithReceiptKey(t, nodeReceiptClaims("node:07"), "node:07", receiptProxyKey, time.Minute),
		"api kid":                signWithReceiptKey(t, nodeReceiptClaims("node:7"), "api", receiptProxyKey, time.Minute),
		"not a playback receipt": signWithReceiptKey(t, Claims{PlayMethod: PlayMethodDownload, UserID: 42, DeviceID: "tv-1", Host: "node:7", ConnectionClass: ConnectionClassRegular}, "node:7", receiptProxyKey, time.Minute),
		"expired":                signWithReceiptKey(t, nodeReceiptClaims("node:7"), "node:7", receiptProxyKey, -time.Minute),
		"empty kid":              signWithReceiptKey(t, nodeReceiptClaims("node:7"), "", receiptProxyKey, time.Minute),
	} {
		if claims, err := VerifyNodeReceipt(receipt, keys); err == nil {
			t.Fatalf("%s: verified %+v", name, claims)
		}
	}
	if _, err := VerifyNodeReceipt(signWithReceiptKey(t, nodeReceiptClaims("node:7"), "node:7", receiptProxyKey, -time.Minute), keys); !errors.Is(err, jwt.ErrTokenExpired) {
		t.Fatalf("expired receipt error = %v, want jwt.ErrTokenExpired", err)
	}
	if _, err := SignNodeReceipt(nodeReceiptClaims("node:8"), time.Minute, 7, receiptProxyKey); err == nil {
		t.Fatal("proxy 7 signed a receipt for node:8")
	}
	if _, err := SignNodeReceipt(direct, time.Minute, 7, receiptProxyKey); err == nil {
		t.Fatal("a proxy signed a direct receipt")
	}
}

// TestReceiptKeyIDTellsSharedSecretReceiptsApart: a shared-secret receipt has
// no kid, so it keeps its verifier.
func TestReceiptKeyIDTellsSharedSecretReceiptsApart(t *testing.T) {
	receipt, err := Sign(nodeReceiptClaims(ConnectionReceiptHostAPI), "shared-secret", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if kid, ok := ReceiptKeyID(receipt); ok {
		t.Fatalf("shared-secret receipt has kid %q", kid)
	}
	for _, malformed := range []string{"", "garbage", "!!!.x.y"} {
		if _, ok := ReceiptKeyID(malformed); ok {
			t.Fatalf("%q has a kid", malformed)
		}
	}
}

// TestNodeReceiptAllowsProxyClockSkew: a receipt is stamped with the proxy's
// clock, so one from a proxy a few seconds ahead of the verifying server is
// accepted, while one issued further in the future than the allowed skew is
// still refused.
func TestNodeReceiptAllowsProxyClockSkew(t *testing.T) {
	keys := receiptKeys(map[int]string{7: receiptProxyKey})
	sign := func(ahead time.Duration) string {
		t.Helper()
		key, err := nodeReceiptKey(receiptProxyKey)
		if err != nil {
			t.Fatal(err)
		}
		claims := nodeReceiptClaims("node:7")
		issued := time.Now().Add(ahead)
		claims.RegisteredClaims = jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(issued), ExpiresAt: jwt.NewNumericDate(issued.Add(2 * time.Minute))}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		token.Header["kid"] = "node:7"
		signed, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	for _, ahead := range []time.Duration{2 * time.Second, 10 * time.Second} {
		if _, err := VerifyNodeReceipt(sign(ahead), keys); err != nil {
			t.Fatalf("receipt from a proxy %v ahead: %v", ahead, err)
		}
	}
	if _, err := VerifyNodeReceipt(sign(2*time.Minute), keys); !errors.Is(err, jwt.ErrTokenUsedBeforeIssued) {
		t.Fatalf("receipt issued well in the future: %v, want jwt.ErrTokenUsedBeforeIssued", err)
	}
}
