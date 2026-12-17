package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const (
	nodeReceiptKey7 = "snk1_7_proxy-seven-receipt-key"
	nodeReceiptKey8 = "snk1_8_proxy-eight-receipt-key"
)

// nodeReceiptHandlerV3 is a handler whose key registry knows proxies 7 and 8,
// for an account whose device is enrolled, so every result needs a receipt.
func nodeReceiptHandlerV3() *PlaybackHandler {
	return &PlaybackHandler{
		JWTSecret:   receiptSecretV3,
		DirectState: &directStateV3{enrolled: true},
		NodeReceiptKeys: func(id int) (string, error) {
			switch id {
			case 7:
				return nodeReceiptKey7, nil
			case 8:
				return nodeReceiptKey8, nil
			}
			return "", errors.New("not a keyed proxy")
		},
	}
}

func proxyReceiptClaimsV3(user int, device string, node int) streamtoken.Claims {
	return streamtoken.Claims{
		PlayMethod: streamtoken.PlayMethodConnectionReceipt, UserID: user, DeviceID: device,
		Host: streamtoken.NodeReceiptKeyID(node), ConnectionClass: streamtoken.ConnectionClassRegular,
	}
}

func signNodeReceiptV3(t *testing.T, claims streamtoken.Claims, node int, key string) string {
	t.Helper()
	receipt, err := streamtoken.SignNodeReceipt(claims, time.Minute, node, key)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func regularKeyV3(ctx context.Context) string {
	key, _ := connectionstore.Key(ctx, receiptSecretV3, connectionstore.ClassRegular, "")
	return key
}

// TestNodeReceiptMatchesProxyUserAndDevice: a receipt a key-only proxy signed
// with its own key places the result under the regular key, for the account
// and device it names and no other. (Expiry is streamtoken's
// TestNodeReceiptRefusesAnotherHostOrClass: jwt.ErrTokenExpired, which
// probeResultKeyV3 answers as for any expired receipt.)
func TestNodeReceiptMatchesProxyUserAndDevice(t *testing.T) {
	const user, device = 7001, "tv-1"
	ctx := receiptRequestV3(user)
	h := nodeReceiptHandlerV3()
	receipt := signNodeReceiptV3(t, proxyReceiptClaimsV3(user, device, 7), 7, nodeReceiptKey7)
	key, err := h.probeResultKeyV3(ctx, user, device, receipt)
	if err != nil || key == "" || key != regularKeyV3(ctx) {
		t.Fatalf("proxy receipt = %q, %v; want the regular key %q", key, err, regularKeyV3(ctx))
	}
	for name, got := range map[string]func() (string, error){
		"another account": func() (string, error) { return h.probeResultKeyV3(ctx, user+1, device, receipt) },
		"another device":  func() (string, error) { return h.probeResultKeyV3(ctx, user, "phone-2", receipt) },
	} {
		if key, err := got(); !errors.Is(err, ErrProbeReceiptInvalid) || key != "" {
			t.Fatalf("%s: %q, %v; want ErrProbeReceiptInvalid", name, key, err)
		}
	}
}

// TestNodeReceiptCannotClaimDirectPathOrAnotherHost: a receipt with a kid is
// checked against the key of the proxy the kid names and nothing else. It never
// falls back to the shared secret, and a proxy's key signs for no other host.
func TestNodeReceiptCannotClaimDirectPathOrAnotherHost(t *testing.T) {
	const user, device = 7002, "tv-1"
	ctx := receiptRequestV3(user)
	sharedWithKid := func(kid string, claims streamtoken.Claims) string {
		now := time.Now()
		claims.RegisteredClaims = jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute))}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		token.Header["kid"] = kid
		signed, err := token.SignedString([]byte(receiptSecretV3))
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	direct := proxyReceiptClaimsV3(user, device, 7)
	direct.ConnectionClass, direct.ConnectionKey, direct.PathGeneration = streamtoken.ConnectionClassDirect, "direct:receipt-path-1", 7
	for name, tc := range map[string]struct {
		receipt string
		keys    bool
	}{
		"proxy 7's key under kid node:8": {signNodeReceiptV3(t, proxyReceiptClaimsV3(user, device, 8), 8, nodeReceiptKey7), true},
		"kid of a node with no key":      {signNodeReceiptV3(t, proxyReceiptClaimsV3(user, device, 9), 9, nodeReceiptKey7), true},
		"shared secret under a node kid": {sharedWithKid("node:7", proxyReceiptClaimsV3(user, device, 7)), true},
		"shared secret direct, node kid": {sharedWithKid("node:7", direct), true},
		"shared secret, unknown kid":     {sharedWithKid("st1-00112233445566778899aabbccddeeff", proxyReceiptClaimsV3(user, device, 7)), true},
		"shared secret, api kid":         {sharedWithKid("api", directReceiptClaimsV3(user, device)), true},
		"no proxy keys on this server":   {signNodeReceiptV3(t, proxyReceiptClaimsV3(user, device, 7), 7, nodeReceiptKey7), false},
	} {
		t.Run(name, func(t *testing.T) {
			h := nodeReceiptHandlerV3()
			if !tc.keys {
				h.NodeReceiptKeys = nil
			}
			key, err := h.probeResultKeyV3(ctx, user, device, tc.receipt)
			if !errors.Is(err, ErrProbeReceiptInvalid) || key != "" {
				t.Fatalf("probeResultKeyV3 = %q, %v; want ErrProbeReceiptInvalid", key, err)
			}
		})
	}
}

func directReceiptClaimsV3(user int, device string) streamtoken.Claims {
	return streamtoken.Claims{PlayMethod: streamtoken.PlayMethodConnectionReceipt, UserID: user, DeviceID: device, Host: streamtoken.ConnectionReceiptHostAPI,
		ConnectionClass: streamtoken.ConnectionClassDirect, ConnectionKey: "direct:receipt-path-1", PathGeneration: 7}
}

// TestLegacyAndAPIReceiptsRemainValid: receipts without a kid, the API host's
// and a database proxy's under the shared secret, are placed as before, with
// or without proxy keys on this server.
func TestLegacyAndAPIReceiptsRemainValid(t *testing.T) {
	const user, device = 7003, "tv-1"
	ctx := receiptRequestV3(user)
	for _, keys := range []bool{true, false} {
		h := nodeReceiptHandlerV3()
		if !keys {
			h.NodeReceiptKeys = nil
		}
		api := signReceiptV3(t, receiptSecretV3, streamtoken.Claims{PlayMethod: streamtoken.PlayMethodConnectionReceipt, UserID: user, DeviceID: device,
			Host: streamtoken.ConnectionReceiptHostAPI, ConnectionClass: streamtoken.ConnectionClassRegular}, time.Minute)
		databaseProxy := signReceiptV3(t, receiptSecretV3, proxyReceiptClaimsV3(user, device, 7), time.Minute)
		for name, receipt := range map[string]string{"api": api, "database proxy": databaseProxy} {
			if key, err := h.probeResultKeyV3(ctx, user, device, receipt); err != nil || key != regularKeyV3(ctx) {
				t.Fatalf("%s receipt (proxy keys %v) = %q, %v; want the regular key", name, keys, key, err)
			}
		}
		directReceipt := signReceiptV3(t, receiptSecretV3, directReceiptClaimsV3(user, device), time.Minute)
		if key, err := h.probeResultKeyV3(ctx, user, device, directReceipt); err != nil || key != "direct:receipt-path-1" {
			t.Fatalf("api direct receipt (proxy keys %v) = %q, %v", keys, key, err)
		}
		forged := signReceiptV3(t, "another-secret", proxyReceiptClaimsV3(user, device, 7), time.Minute)
		if _, err := h.probeResultKeyV3(ctx, user, device, forged); !errors.Is(err, ErrProbeReceiptInvalid) {
			t.Fatalf("receipt under another secret = %v; want ErrProbeReceiptInvalid", err)
		}
	}
}
