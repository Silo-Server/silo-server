// Package appkeystest signs app key messages the way an app does, for tests
// outside internal/auth that need a device to sign in by key.
package appkeystest

import (
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/appkeys"
)

// Key is an ML-DSA-44 key pair a test signs with.
type Key struct {
	priv *mldsa.PrivateKey
	pub  appkeys.PublicKey
}

// NewKey makes a fresh key.
func NewKey(t testing.TB) Key {
	t.Helper()
	priv, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	commitment := sha256.Sum256(priv.PublicKey().Bytes())
	pub, err := appkeys.PublicKeyFromBytes(commitment[:])
	if err != nil {
		t.Fatal(err)
	}
	return Key{priv: priv, pub: pub}
}

// Public is the key's public half.
func (k Key) Public() appkeys.PublicKey { return k.pub }

// Sign packs the full verification key with the ML-DSA signature.
func (k Key) Sign(t testing.TB, purpose appkeys.Purpose, encodedPayload string) string {
	t.Helper()
	input := []byte(appkeys.Protocol + "." + string(purpose) + "." + encodedPayload)
	sig, err := k.priv.Sign(nil, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(append(k.priv.PublicKey().Bytes(), sig...))
}

// ReplyKey supplies a one-time recipient for tests that only inspect the request.
func ReplyKey(t testing.TB) string {
	t.Helper()
	key, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(key.EncapsulationKey().Bytes())
}

// Envelope signs payload, with its purpose field set, as a message for
// purpose.
func (k Key) Envelope(t testing.TB, purpose appkeys.Purpose, payload map[string]any) appkeys.Envelope {
	t.Helper()
	fields := map[string]any{"purpose": string(purpose)}
	for name, value := range payload {
		fields[name] = value
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	return appkeys.Envelope{KeyID: k.pub.KeyID(), Payload: encoded, Sig: k.Sign(t, purpose, encoded)}
}

// SignIn is a device key's sign-in message to serverID on challenge, issued
// at now.
func (k Key) SignIn(t testing.TB, serverID, challenge string, now time.Time) appkeys.Envelope {
	t.Helper()
	return k.Envelope(t, appkeys.PurposeSignIn, map[string]any{
		"server_id": serverID, "challenge": challenge,
		"iat": now.Unix() - 10, "exp": now.Unix() + 110,
		"origin": "https://media.example.test", "reply_key": ReplyKey(t),
	})
}

// Redeem is an app's redeem of code to serverID on challenge, issued at now:
// signed by k, the person key, with device's device_sig.
func (k Key) Redeem(t testing.TB, device Key, serverID, challenge, code string, now time.Time) appkeys.Envelope {
	t.Helper()
	return k.withDevice(t, appkeys.PurposeRedeem, device, serverID, challenge, now, map[string]any{"code": code})
}

// Introduce is a person key's introduce of device to serverID on challenge,
// issued at now: signed by k, the person key, with device's device_sig.
func (k Key) Introduce(t testing.TB, device Key, serverID, challenge string, now time.Time) appkeys.Envelope {
	t.Helper()
	return k.withDevice(t, appkeys.PurposeIntroduce, device, serverID, challenge, now, nil)
}

// withDevice is k's message for purpose that enrolls device, with extra
// fields, signed by k with device's device_sig.
func (k Key) withDevice(t testing.TB, purpose appkeys.Purpose, device Key, serverID, challenge string, now time.Time, extra map[string]any) appkeys.Envelope {
	t.Helper()
	payload := map[string]any{
		"server_id": serverID, "challenge": challenge,
		"iat": now.Unix() - 10, "exp": now.Unix() + 110,
		"origin": "https://media.example.test", "reply_key": ReplyKey(t),
		"device_key": device.Public().String(), "device_name": "Phone", "device_platform": "ios",
	}
	for name, value := range extra {
		payload[name] = value
	}
	env := k.Envelope(t, purpose, payload)
	deviceSig := device.Sign(t, purpose, env.Payload)
	env.DeviceSig = &deviceSig
	return env
}
