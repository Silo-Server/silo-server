package appkeys

import (
	"bytes"
	"crypto/hkdf"
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudflare/circl/kem/mlkem/mlkem768"
)

// The protocol's test vectors, copied unchanged by scripts/sync-app-key-vectors.
// Every client implements the same protocol from them, so a server that
// drifts from any case stops talking to those clients. Each valid case must
// verify or be reproduced byte for byte, each invalid one must be refused,
// and a case type this test doesn't read fails it, so a refreshed file can't
// skip cases silently.

type vectorFile struct {
	Protocol string           `json:"protocol"`
	Cases    []map[string]any `json:"cases"`
}

func loadVectors(t *testing.T, name string) vectorFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "vectors", "v2", name))
	if err != nil {
		t.Fatal(err)
	}
	var f vectorFile
	// Silo Sync publishes example origins. Compare the same join and scan
	// cases using the public site this installation builds into its links.
	if name == "links.json" {
		data = bytes.ReplaceAll(data, []byte("https://sync-demo.test/join#"), []byte(joinLinkHTTPS))
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if f.Protocol != Protocol || len(f.Cases) == 0 {
		t.Fatalf("%s: protocol %q with %d cases", name, f.Protocol, len(f.Cases))
	}
	return f
}

// vectorCase reads typed fields from one case.
type vectorCase struct {
	t *testing.T
	m map[string]any
}

func (c vectorCase) str(name string) string {
	c.t.Helper()
	s, ok := c.m[name].(string)
	if !ok {
		c.t.Fatalf("case field %q is not a string: %v", name, c.m[name])
	}
	return s
}

func (c vectorCase) bytes(name string) []byte {
	c.t.Helper()
	b, err := encoding.DecodeString(c.str(name))
	if err != nil {
		c.t.Fatalf("case field %q: %v", name, err)
	}
	return b
}

func (c vectorCase) raw(name string) []byte {
	c.t.Helper()
	v, ok := c.m[name]
	if !ok {
		c.t.Fatalf("case has no %q", name)
	}
	b, err := json.Marshal(v)
	if err != nil {
		c.t.Fatal(err)
	}
	return b
}

func (c vectorCase) key(name string) PublicKey {
	c.t.Helper()
	k, err := ParsePublicKey(c.str(name))
	if err != nil {
		c.t.Fatalf("case key %q: %v", name, err)
	}
	return k
}

func (c vectorCase) valid() bool { return c.m["valid"] == true }

func (c vectorCase) has(name string) bool { _, ok := c.m[name]; return ok }

// expectRefusal fails unless err refuses the case, with the case's code when
// it is one this package distinguishes.
func (c vectorCase) expectRefusal(err error, known map[Code]bool) {
	c.t.Helper()
	if err == nil {
		c.t.Fatalf("accepted; want %v (%v)", c.m["error"], c.m["reason"])
	}
	want := Code(c.str("error"))
	if known[want] && CodeOf(err) != want {
		c.t.Fatalf("refused with %v, want %s (%v)", err, want, c.m["reason"])
	}
}

// caseFields are the fields each case type may carry: the ones its handler
// reads. A refreshed file that adds a field fails here, as a new case type
// does, rather than passing with the field unchecked.
var caseFields = map[string][]string{
	"passkey-approval": {"type", "name", "valid", "reason", "error", "server_id", "account_id", "purpose", "person_key_id", "device_key",
		"challenge", "reply_key", "record_id", "credential_id", "prf", "seed", "key", "tag", "input", "sig"},
	"signed-message": {"type", "name", "valid", "reason", "error", "purpose", "now", "server_id", "signer_private_key",
		"signer_public_key", "device_private_key", "device_public_key", "payload_json", "payload", "signing_input", "sig",
		"device_sig", "envelope", "body", "verify_key", "grant_signer_private_key", "grant_signer_public_key"},
	"sealed-reply": {"type", "name", "valid", "reason", "error", "challenge", "reply_private_key", "reply_public_key",
		"coins", "kem_ciphertext", "z", "kdf_input", "key", "nonce", "plaintext_json", "sealed"},
	"key":            {"type", "name", "valid", "private_key", "public_key", "kid"},
	"token-hash":     {"type", "name", "valid", "token", "token_hash"},
	"public-key":     {"type", "name", "valid", "reason", "error", "public_key"},
	"origin":         {"type", "name", "valid", "reason", "error", "input", "origin"},
	"server-address": {"type", "name", "valid", "reason", "error", "input", "address"},
	"scan-code":      {"type", "name", "valid", "reason", "error", "string", "length", "address", "app_code"},
	"join-link":      {"type", "name", "valid", "reason", "error", "form", "string", "address", "app_code"},
}

func runVectorCases(t *testing.T, file string, handlers map[string]func(vectorCase), skip map[string]string) {
	for _, m := range loadVectors(t, file).Cases {
		typ, _ := m["type"].(string)
		name, _ := m["name"].(string)
		t.Run(typ+"/"+name, func(t *testing.T) {
			if why, ok := skip[typ]; ok {
				t.Skip(why)
			}
			handle, ok := handlers[typ]
			if !ok {
				t.Fatalf("case type %q is not read by this test", typ)
			}
			for field := range m {
				if !slices.Contains(caseFields[typ], field) {
					t.Fatalf("case field %q is not read by this test", field)
				}
			}
			handle(vectorCase{t: t, m: m})
		})
	}
}

// privateOf checks that a case's private key derives its public key.
func (c vectorCase) privateOf(private, public string) {
	c.t.Helper()
	if !c.has(private) {
		return
	}
	priv, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), c.bytes(private))
	if err != nil {
		c.t.Fatal(err)
	}
	if sha256.Sum256(priv.PublicKey().Bytes()) != c.key(public).raw {
		c.t.Fatalf("%s does not derive %s", private, public)
	}
}

var signedMessageCodes = map[Code]bool{
	CodeBodyMalformed: true, CodeEnvelopeMalformed: true, CodeSignatureInvalid: true, CodeKidMismatch: true,
	CodePayloadMalformed: true, CodePurposeMismatch: true, CodeDeviceSignatureInvalid: true, CodeFieldInvalid: true,
	CodeServerMismatch: true, CodeExpired: true, CodeNotYetValid: true, CodeLifetimeTooLong: true,
	CodeOriginNotGranted: true, CodeGrantInvalid: true, CodeGrantExpired: true,
}

// These shared vectors exercise both supported purposes and a signature
// whose purpose changed. The private PRF inputs remain client-side.
func TestPasskeyApprovalVectors(t *testing.T) {
	runVectorCases(t, "passkey-approval.json", map[string]func(vectorCase){"passkey-approval": func(c vectorCase) {
		reply, err := mlkem.NewEncapsulationKey768(c.bytes("reply_key"))
		if err != nil {
			c.t.Fatal(err)
		}
		p := Payload{ServerID: c.str("server_id"), Purpose: Purpose(c.str("purpose")), Challenge: c.bytes("challenge"), ReplyKey: reply}
		if err := p.parsePasskeyApproval(json.RawMessage(`{"tag":"` + c.str("tag") + `","sig":"` + c.str("sig") + `"}`)); err != nil {
			c.t.Fatal(err)
		}
		userID, err := strconv.Atoi(c.str("account_id"))
		if err != nil {
			c.t.Fatal(err)
		}
		key, err := p.ApprovalSigner(userID, c.str("person_key_id"), c.key("device_key"))
		if c.valid() {
			if err != nil || key != c.key("key") {
				c.t.Fatalf("approval signer mismatch: %v", err)
			}
		} else if CodeOf(err) != CodeFieldInvalid {
			c.t.Fatalf("expected an invalid approval, got %v", err)
		}
	}}, nil)
}

func TestSignedMessageVectors(t *testing.T) {
	runVectorCases(t, "signed-messages.json", map[string]func(vectorCase){"signed-message": checkSignedMessage}, nil)
}

func checkSignedMessage(c vectorCase) {
	purpose := Purpose(c.str("purpose"))
	serverID := c.str("server_id")
	now := time.Unix(int64(c.m["now"].(float64)), 0)
	var payload *Payload
	var err error
	switch {
	case c.has("body"):
		var key PublicKey
		var env Envelope
		key, env, err = ParseKeyBody(c.raw("body"), purpose)
		if err == nil {
			payload, err = Verify(env, purpose, key, serverID, now)
		}
	case purpose == PurposeGrantRedeem:
		var env Envelope
		env, err = ParseEnvelope(c.raw("envelope"), purpose)
		if err == nil {
			signer := c.key("grant_signer_public_key")
			payload, _, err = VerifyGrantRedeem(env, serverID, now, func(string) (PublicKey, error) { return signer, nil })
		}
	default:
		var env Envelope
		env, err = ParseEnvelope(c.raw("envelope"), purpose)
		if err == nil {
			payload, err = Verify(env, purpose, c.key("verify_key"), serverID, now)
		}
	}
	if !c.valid() {
		// Every refusal of a signed message is a code this package
		// answers, compared by name: a code renamed here without the
		// vectors, or the reverse, fails instead of passing on any refusal.
		if want := Code(c.str("error")); !signedMessageCodes[want] {
			c.t.Fatalf("the case's error %q is not a code this package answers", want)
		}
		c.expectRefusal(err, signedMessageCodes)
		return
	}
	if err != nil {
		c.t.Fatalf("refused: %v", err)
	}
	if c.has("payload_json") && payload.ServerID != serverID {
		c.t.Fatalf("payload server_id %q", payload.ServerID)
	}
	if c.has("device_public_key") && purpose.enrollsDeviceKey() && payload.DeviceKey.String() != c.str("device_public_key") {
		c.t.Fatalf("device key %s, want %s", payload.DeviceKey, c.str("device_public_key"))
	}
	if c.has("signing_input") {
		env := Envelope{Payload: c.str("payload")}
		if string(env.signingInput(purpose)) != c.str("signing_input") {
			c.t.Fatalf("signing input differs")
		}
	}
	checkSignedMessageInputs(c)
}

// Check the key relationships and reproduce deterministic signatures.
func checkSignedMessageInputs(c vectorCase) {
	c.privateOf("signer_private_key", "signer_public_key")
	c.privateOf("device_private_key", "device_public_key")
	c.privateOf("grant_signer_private_key", "grant_signer_public_key")
	if c.has("payload_json") {
		if decoded, err := encoding.DecodeString(c.str("payload")); err != nil || string(decoded) != c.str("payload_json") {
			c.t.Fatalf("payload does not encode payload_json")
		}
	}
	for _, pair := range []struct{ field, seed string }{{"sig", "signer_private_key"}, {"device_sig", "device_private_key"}} {
		if !c.has(pair.field) {
			continue
		}
		priv, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), c.bytes(pair.seed))
		if err != nil {
			c.t.Fatal(err)
		}
		sig, err := priv.SignDeterministic([]byte(c.str("signing_input")), nil)
		if err != nil || !bytes.Equal(append(priv.PublicKey().Bytes(), sig...), c.bytes(pair.field)) {
			c.t.Fatalf("%s differs: %v", pair.field, err)
		}
	}
}

func TestSealedReplyVectors(t *testing.T) {
	runVectorCases(t, "sealed-reply.json", map[string]func(vectorCase){"sealed-reply": checkSealedReply}, nil)
}

func checkSealedReply(c vectorCase) {
	var sealed SealedReply
	if err := json.Unmarshal(c.raw("sealed"), &sealed); err != nil {
		c.t.Fatal(err)
	}
	challenge := c.bytes("challenge")
	opened, err := Open(c.bytes("reply_private_key"), challenge, sealed)
	if !c.valid() {
		c.expectRefusal(err, map[Code]bool{CodeOpenFailed: true})
		return
	}
	if err != nil || string(opened) != c.str("plaintext_json") {
		c.t.Fatalf("opened %q, %v", opened, err)
	}
	priv, err := mlkem.NewDecapsulationKey768(c.bytes("reply_private_key"))
	if err != nil {
		c.t.Fatal(err)
	}
	pub := priv.EncapsulationKey().Bytes()
	if !bytes.Equal(pub, c.bytes("reply_public_key")) {
		c.t.Fatal("reply key differs")
	}
	// crypto/mlkem uses its own entropy. CIRCL can replay the vector's coins.
	var keyForVector mlkem768.PublicKey
	if err := keyForVector.Unpack(pub); err != nil {
		c.t.Fatal(err)
	}
	e, z := make([]byte, mlkem768.CiphertextSize), make([]byte, mlkem768.SharedKeySize)
	keyForVector.EncapsulateTo(e, z, c.bytes("coins"))
	if !bytes.Equal(e, c.bytes("kem_ciphertext")) || !bytes.Equal(z, c.bytes("z")) {
		c.t.Fatal("encapsulation differs")
	}
	resealed, err := sealWith(z, e, pub, c.bytes("nonce"), challenge, opened)
	if err != nil || resealed != sealed {
		c.t.Fatalf("sealed reply differs: %v", err)
	}
	input := append(append(append([]byte(nil), z...), e...), pub...)
	if !bytes.Equal(input, c.bytes("kdf_input")) {
		c.t.Fatal("kdf_input differs")
	}
	key, err := hkdf.Key(sha256.New, input, challenge, ReplyLabel, sealKeySize)
	if err != nil || !bytes.Equal(key, c.bytes("key")) {
		c.t.Fatalf("key differs: %v", err)
	}
}

func TestKeyVectors(t *testing.T) {
	runVectorCases(t, "keys.json", map[string]func(vectorCase){
		"key": func(c vectorCase) {
			c.privateOf("private_key", "public_key")
			key := c.key("public_key")
			if key.KeyID() != c.str("kid") {
				c.t.Fatalf("key ID %s, want %s", key.KeyID(), c.str("kid"))
			}
		},
		"token-hash": func(c vectorCase) {
			if got, err := TokenHash(c.str("token")); err != nil || got != c.str("token_hash") {
				c.t.Fatalf("token hash %q, %v", got, err)
			}
		},
		"public-key": func(c vectorCase) {
			_, err := ParsePublicKey(c.str("public_key"))
			c.expectRefusal(err, map[Code]bool{CodeInvalidCommitment: true})
		},
	}, nil)
}

func TestLinkVectors(t *testing.T) {
	// The web app draws these codes and tests their encoding in scanCode.test.ts.
	// Keep that fixture in step with the server's complete protocol pin.
	data, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "lib", "scanCode.vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var web vectorFile
	if err := json.Unmarshal(data, &web); err != nil {
		t.Fatal(err)
	}
	scanIndex := 0
	address := func(parse func(string) (string, error), field string) func(vectorCase) {
		return func(c vectorCase) {
			got, err := parse(c.str("input"))
			if !c.valid() {
				c.expectRefusal(err, map[Code]bool{CodeNotAnAddress: true})
				return
			}
			if err != nil || got != c.str(field) {
				c.t.Fatalf("got %q, %v; want %q", got, err, c.str(field))
			}
		}
	}
	runVectorCases(t, "links.json", map[string]func(vectorCase){
		"scan-code": func(c vectorCase) {
			i := scanIndex
			scanIndex++
			if i >= len(web.Cases) || !reflect.DeepEqual(c.m, web.Cases[i]) {
				c.t.Fatalf("scan code %d differs from web fixture", i)
			}
		},
		"origin":         address(CanonicalOrigin, "origin"),
		"server-address": address(CanonicalServerAddress, "address"),
		"join-link": func(c vectorCase) {
			link, err := ParseJoinLink(c.str("string"))
			if !c.valid() {
				c.expectRefusal(err, map[Code]bool{
					CodeJoinPrefix: true, CodeJoinParts: true, CodeJoinVersion: true, CodeJoinAddress: true, CodeJoinAppCode: true,
				})
				return
			}
			want := JoinLink{Form: JoinLinkForm(c.str("form")), Address: c.str("address"), AppCode: c.str("app_code")}
			if err != nil || link != want || want.String() != c.str("string") {
				c.t.Fatalf("parsed %+v, %v; built %q", link, err, want.String())
			}
		},
	}, map[string]string{
		"pairing-qr": "pairing QR strings are read by apps, not this server",
		"allow-link": "Allow access links are read by apps, not this server",
	})
	if scanIndex == 0 || scanIndex != len(web.Cases) {
		t.Fatalf("scan code case counts: protocol %d, web %d", scanIndex, len(web.Cases))
	}
}

// Host spellings the frozen vectors don't pin yet. A trailing dot names the
// same host as the name without it, so an address written with one has a
// second spelling. Only the last label decides whether a host is a number:
// all digits, or 0x and zero or more hex digits, as URL parsers read it; a
// LAN name such as 0xroom stays a name. A label is 1 to 63 characters from
// letters, digits, '-' and '_', in any position.
func TestAddressSpellings(t *testing.T) {
	for _, tc := range []struct {
		input string
		ok    bool
	}{
		{input: "https://media.example.com."},
		{input: "https://media.example.com./silo"},
		{input: "http://192.168.1.20.:8080"},
		{input: "http://0xroom:52830", ok: true},
		{input: "http://0x1f:52830"},
		{input: "http://0x:52830"},
		{input: "http://0x1f.example:52830", ok: true},
		{input: "http://room.0x1f:52830"},
		{input: "http://0X1F:52830"},
		{input: "http://my_nas:8096", ok: true},
		{input: "http://-room:8096", ok: true},
		{input: "http://room-:8096", ok: true},
		{input: "http://_:8096", ok: true},
		{input: "http://" + strings.Repeat("a", 63) + ":8096", ok: true},
		{input: "http://" + strings.Repeat("a", 64) + ":8096"},
		{input: "http://a..b:8096"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			_, err := CanonicalOrigin(tc.input)
			if (err == nil) != tc.ok || (!tc.ok && CodeOf(err) != CodeNotAnAddress) {
				t.Fatalf("CanonicalOrigin = %v, want ok %v", err, tc.ok)
			}
			if _, err := CanonicalServerAddress(tc.input); (err == nil) != tc.ok {
				t.Fatalf("CanonicalServerAddress = %v, want ok %v", err, tc.ok)
			}
		})
	}
}

// Go's strict base64url decoder skips CR and LF. A payload with a line break
// in it, signed exactly as sent, would otherwise verify and decode as if the
// break weren't there: one payload, two spellings. It is refused, and so is
// any other character outside the alphabet.
func TestPayloadRefusesCharactersOutsideBase64url(t *testing.T) {
	var signIn vectorCase
	for _, m := range loadVectors(t, "signed-messages.json").Cases {
		if m["name"] == "sign-in" {
			signIn = vectorCase{t: t, m: m}
		}
	}
	priv, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), signIn.bytes("signer_private_key"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(int64(signIn.m["now"].(float64)), 0)
	payload := signIn.str("payload")
	for _, tc := range []struct{ name, payload string }{
		{name: "line feed", payload: payload[:20] + "\n" + payload[20:]},
		{name: "carriage return", payload: payload[:20] + "\r" + payload[20:]},
		{name: "standard alphabet", payload: payload[:20] + "+" + payload[21:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := Envelope{KeyID: signIn.key("signer_public_key").KeyID(), Payload: tc.payload}
			sig, err := priv.Sign(nil, env.signingInput(PurposeSignIn), nil)
			if err != nil {
				t.Fatal(err)
			}
			env.Sig = encoding.EncodeToString(append(priv.PublicKey().Bytes(), sig...))
			if _, err := Verify(env, PurposeSignIn, signIn.key("signer_public_key"), signIn.str("server_id"), now); CodeOf(err) != CodePayloadMalformed {
				t.Fatalf("Verify = %v, want payload_malformed", err)
			}
		})
	}
}

// TestWebJoinLinkVectorsMatch: the web app's join link test reads a copy of
// the valid join-link cases (its CI checkout has only web/). The copy is
// derived from links.json; this fails when the two disagree, so a refreshed
// vector file can't leave the web test checking old links.
func TestWebJoinLinkVectorsMatch(t *testing.T) {
	var want []map[string]any
	for _, c := range loadVectors(t, "links.json").Cases {
		if c["type"] == "join-link" && c["valid"] == true {
			want = append(want, c)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "lib", "joinLink.vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var web struct {
		Cases []map[string]any `json:"cases"`
	}
	if err := json.Unmarshal(data, &web); err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(web.Cases)
	wantJSON, _ := json.Marshal(want)
	if len(want) == 0 || !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("web/src/lib/joinLink.vectors.json does not hold the valid join-link cases of links.json; regenerate it")
	}
}
