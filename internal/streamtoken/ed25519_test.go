package streamtoken

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testKID        = "k1"
	testSharedKey  = "shared-secret-for-hs256-tokens"
	testProxyA     = 7
	testProxyB     = 8
	testNodeKeyA   = "snk1_7_proxy-a-node-key"
	testNodeKeyB   = "snk1_8_proxy-b-node-key"
	testSessionID  = "session-1"
	testMethod     = "direct"
	testMediaPath  = "/media/movies/Film (2001)/Film.mkv"
	testTokenTTL   = 24 * time.Hour
	testRetireTime = time.Hour
)

type edFixture struct {
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	signer *Ed25519Signer
	keys   KeySet
	t0     time.Time
}

func nodeKeyFor(id int) (string, error) {
	switch id {
	case testProxyA:
		return testNodeKeyA, nil
	case testProxyB:
		return testNodeKeyB, nil
	}
	return "", errors.New("no such proxy")
}

func newEdFixture(t testing.TB) *edFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := NewEd25519Signer(testKID, priv, nodeKeyFor)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	signer.now = func() time.Time { return t0 }
	return &edFixture{pub: pub, priv: priv, signer: signer, keys: KeySet{{ID: testKID, Key: pub}}, t0: t0}
}

func boundClaims(proxyID int) Claims {
	return Claims{SessionID: testSessionID, PlayMethod: testMethod, MediaPath: testMediaPath, RoutingEgressNodeID: proxyID}
}

func (f *edFixture) sign(t testing.TB, c Claims) string {
	t.Helper()
	token, err := f.signer.Sign(c, testTokenTTL)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (f *edFixture) proxy(id int, nodeKey string, at time.Time) *ProxyVerifier {
	p := NewProxyVerifier(
		func() KeySet { return f.keys },
		func() (int, bool) { return id, true },
		func() string { return nodeKey },
	)
	p.v.now = func() time.Time { return at }
	return p
}

func (f *edFixture) core(at time.Time) *CoreVerifier {
	c := NewCoreVerifier(NewHMAC(func() string { return testSharedKey }), func() KeySet { return f.keys }, nodeKeyFor)
	c.ed.now = func() time.Time { return at }
	return c
}

// forge signs claims with an arbitrary method and key, the way an attacker
// or a buggy minter would, bypassing the signer's own checks.
func forge(t testing.TB, method jwt.SigningMethod, claims jwt.Claims, kid string, key any) string {
	t.Helper()
	token := jwt.NewWithClaims(method, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	s, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validTimes(t0 time.Time) jwt.RegisteredClaims {
	return jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(t0.Add(time.Hour)), IssuedAt: jwt.NewNumericDate(t0)}
}

// setTrailingBit sets an unused low bit of the last base64url character, so
// a lenient decoder still reads the same bytes and a strict one refuses it.
func setTrailingBit(s string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	idx := strings.IndexByte(alphabet, s[len(s)-1])
	return s[:len(s)-1] + string(alphabet[idx|1])
}

// acceptAnything is a signing method that verifies every signature. It
// stands in for any method golang-jwt would accept unless the verifier pins
// its own.
type acceptAnything struct{}

func (acceptAnything) Verify(string, []byte, any) error { return nil }
func (acceptAnything) Sign(string, any) ([]byte, error) { return []byte("x"), nil }
func (acceptAnything) Alg() string                      { return "SILO-TEST-ACCEPT-ANY" }

func init() {
	jwt.RegisterSigningMethod(acceptAnything{}.Alg(), func() jwt.SigningMethod { return acceptAnything{} })
}

func (f *edFixture) withClaims(c Claims) Claims {
	c.RegisteredClaims = validTimes(f.t0)
	return c
}

func (f *edFixture) forgeEd(t testing.TB, c jwt.Claims) string {
	t.Helper()
	return forge(t, jwt.SigningMethodEdDSA, c, testKID, f.priv)
}

// The path never travels in the clear, the bound proxy opens it, and the
// core accepts both its own Ed25519 tokens and the shared-secret tokens.
func TestEd25519TokenRoundTrip(t *testing.T) {
	f := newEdFixture(t)
	c := boundClaims(testProxyA)
	c.UserID = 3
	token := f.sign(t, c)

	_, payload, _ := strings.Cut(token, ".")
	payload, _, _ = strings.Cut(payload, ".")
	rawPayload, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPayload), "Film") || !strings.Contains(string(rawPayload), `"spath2"`) {
		t.Fatalf("payload %s: want the path sealed into spath2 only", rawPayload)
	}

	for name, v := range map[string]Verifier{
		"proxy": f.proxy(testProxyA, testNodeKeyA, f.t0),
		"core":  f.core(f.t0),
	} {
		claims, err := v.Verify(token)
		if err != nil {
			t.Fatalf("%s: Verify: %v", name, err)
		}
		if claims.MediaPath != testMediaPath || claims.SessionID != testSessionID || claims.UserID != 3 {
			t.Fatalf("%s: claims = %+v", name, claims)
		}
	}

	legacy, err := Sign(Claims{SessionID: testSessionID, MediaPath: testMediaPath}, testSharedKey, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := f.core(time.Now()).Verify(legacy)
	if err != nil || claims.MediaPath != testMediaPath {
		t.Fatalf("core Verify(HS256) = %+v, %v", claims, err)
	}
}

// The signer refuses what every verifier would refuse, so a minting bug
// fails at the core instead of as a playback error at a proxy.
func TestEd25519SignerRefuses(t *testing.T) {
	f := newEdFixture(t)
	for name, kid := range map[string]string{"empty kid": "", "long kid": strings.Repeat("k", maxKeyIDLength+1), "kid outside charset": "k 1"} {
		if _, err := NewEd25519Signer(kid, f.priv, nodeKeyFor); !errors.Is(err, ErrNoSigningKey) {
			t.Errorf("%s: NewEd25519Signer error = %v, want ErrNoSigningKey", name, err)
		}
	}
	if _, err := NewEd25519Signer(strings.Repeat("k", maxKeyIDLength), f.priv, nodeKeyFor); err != nil {
		t.Errorf("kid of %d bytes: %v", maxKeyIDLength, err)
	}
	if _, err := NewEd25519Signer(testKID, f.priv[:ed25519.SeedSize], nodeKeyFor); !errors.Is(err, ErrNoSigningKey) {
		t.Errorf("seed as key: error = %v, want ErrNoSigningKey", err)
	}

	withSealed := boundClaims(testProxyA)
	withSealed.SealedMediaPath = "sealed-v1"
	noSession, noMethod, unbound := boundClaims(testProxyA), boundClaims(testProxyA), boundClaims(0)
	noSession.SessionID, noMethod.PlayMethod = "", ""
	for name, tt := range map[string]struct {
		signer *Ed25519Signer
		claims Claims
		want   error
	}{
		"no proxy binding": {f.signer, unbound, ErrProxyBinding},
		"no session":       {f.signer, noSession, errNoOperation},
		"no method":        {f.signer, noMethod, errNoOperation},
		"v1 sealed path":   {f.signer, withSealed, errSharedSecretPath},
		"zero signer":      {&Ed25519Signer{}, boundClaims(testProxyA), ErrNoSigningKey},
		"nil signer":       {nil, boundClaims(testProxyA), ErrNoSigningKey},
	} {
		if token, err := tt.signer.Sign(tt.claims, time.Hour); !errors.Is(err, tt.want) {
			t.Errorf("%s: Sign = %q, %v; want %v", name, token, err, tt.want)
		}
	}
}

func TestProxyVerifierRefuses(t *testing.T) {
	f := newEdFixture(t)
	tokenA := f.sign(t, boundClaims(testProxyA))

	otherSigner, err := NewEd25519Signer("k2", f.priv, nodeKeyFor)
	if err != nil {
		t.Fatal(err)
	}
	otherSigner.now = f.signer.now
	unknownKID, err := otherSigner.Sign(boundClaims(testProxyA), testTokenTTL)
	if err != nil {
		t.Fatal(err)
	}

	base := f.withClaims(Claims{SessionID: testSessionID, PlayMethod: testMethod, RoutingEgressNodeID: testProxyA})
	hs256 := forge(t, jwt.SigningMethodHS256, base, testKID, []byte(testSharedKey))
	// Algorithm confusion: HS256 keyed with the public key bytes every proxy holds.
	confused := forge(t, jwt.SigningMethodHS256, base, testKID, []byte(f.pub))
	none := forge(t, jwt.SigningMethodNone, base, testKID, jwt.UnsafeAllowNoneSignatureType)
	acceptAny := forge(t, acceptAnything{}, base, testKID, nil)
	badKID := forge(t, jwt.SigningMethodEdDSA, base, "k 1", f.priv)

	noExpiry := base
	noExpiry.RegisteredClaims = jwt.RegisteredClaims{}
	notYet := base
	notYet.NotBefore = jwt.NewNumericDate(f.t0.Add(time.Minute))
	unbound, noSession, noMethod, clearPath, v1Path := base, base, base, base, base
	unbound.RoutingEgressNodeID = 0
	noSession.SessionID = ""
	noMethod.PlayMethod = ""
	clearPath.MediaPath = "/etc/passwd"
	v1Path.SealedMediaPath = "sealed-v1"

	unknownID := f.proxy(testProxyA, testNodeKeyA, f.t0)
	unknownID.v.bind = NewProxyVerifier(nil, func() (int, bool) { return testProxyA, false }, nil).v.bind
	nilID := f.proxy(testProxyA, testNodeKeyA, f.t0)
	nilID.v.bind = NewProxyVerifier(nil, nil, nil).v.bind
	badKIDSet := f.proxy(testProxyA, testNodeKeyA, f.t0)
	badKIDSet.v.keys = func() KeySet { return KeySet{{ID: "k 1", Key: f.pub}} }
	own := f.proxy(testProxyA, testNodeKeyA, f.t0)

	tests := []struct {
		name  string
		token string
		proxy *ProxyVerifier
		want  error
	}{
		{"token for another proxy", tokenA, f.proxy(testProxyB, testNodeKeyB, f.t0), ErrProxyBinding},
		{"path sealed for A opened with B's key", tokenA, f.proxy(testProxyA, testNodeKeyB, f.t0), errSealedMediaPath},
		{"own id unknown", tokenA, unknownID, ErrProxyBinding},
		{"no own id function", tokenA, nilID, ErrProxyBinding},
		{"zero verifier", tokenA, &ProxyVerifier{}, ErrProxyBinding},
		{"nil verifier", tokenA, nil, ErrProxyBinding},
		{"unknown kid", unknownKID, own, ErrUnknownKey},
		{"kid outside charset", badKID, badKIDSet, ErrUnknownKey},
		{"no proxy binding", f.forgeEd(t, unbound), own, ErrProxyBinding},
		{"no session", f.forgeEd(t, noSession), own, errNoOperation},
		{"no method", f.forgeEd(t, noMethod), own, errNoOperation},
		{"clear path", f.forgeEd(t, clearPath), own, errSharedSecretPath},
		{"v1 sealed path", f.forgeEd(t, v1Path), own, errSharedSecretPath},
		{"spath2 too short to hold a nonce", f.forgeEd(t, ed25519Claims{Claims: base, SealedMediaPathV2: "AAAA"}), own, errSealedMediaPath},
		{"expired", tokenA, f.proxy(testProxyA, testNodeKeyA, f.t0.Add(testTokenTTL+time.Minute)), jwt.ErrTokenExpired},
		{"no expiry", f.forgeEd(t, noExpiry), own, jwt.ErrTokenRequiredClaimMissing},
		{"not yet valid", f.forgeEd(t, notYet), own, jwt.ErrTokenNotValidYet},
		{"signature with trailing bits", setTrailingBit(tokenA), own, jwt.ErrTokenMalformed},
		// The parser's algorithm list refuses these before any key is read.
		{"HS256", hs256, own, jwt.ErrTokenSignatureInvalid},
		{"HS256 over the public key", confused, own, jwt.ErrTokenSignatureInvalid},
		{"alg none", none, own, jwt.ErrTokenSignatureInvalid},
		{"method that accepts any signature", acceptAny, own, jwt.ErrTokenSignatureInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, err := tt.proxy.Verify(tt.token)
			if err == nil || claims != nil {
				t.Fatalf("Verify = %+v, %v; want refusal", claims, err)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("Verify error = %v, want %v", err, tt.want)
			}
		})
	}
}

// The key function is the second algorithm pin: it hands a key only to
// EdDSA, whatever the parser let through.
func TestEd25519KeyfuncRefusesOtherMethods(t *testing.T) {
	f := newEdFixture(t)
	v := ed25519Verifier{keys: func() KeySet { return f.keys }}
	var kid string
	for _, method := range []jwt.SigningMethod{jwt.SigningMethodHS256, acceptAnything{}} {
		key, err := v.keyfunc(f.t0, &kid)(&jwt.Token{Method: method, Header: map[string]any{"kid": testKID}})
		if err == nil {
			t.Errorf("%s: keyfunc returned %T", method.Alg(), key)
		}
	}
}

func TestProxyBindRefusesUnsetOwnID(t *testing.T) {
	bind := NewProxyVerifier(nil, func() (int, bool) { return 0, true }, nil).v.bind
	if err := bind(0); !errors.Is(err, ErrProxyBinding) {
		t.Fatalf("bind(0) with own id 0 = %v, want ErrProxyBinding", err)
	}
}

func TestCoreVerifierFailsClosed(t *testing.T) {
	f := newEdFixture(t)
	ed := f.sign(t, boundClaims(testProxyA))
	hs, err := Sign(Claims{SessionID: testSessionID}, testSharedKey, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var nilCore *CoreVerifier
	for name, tt := range map[string]struct {
		v     *CoreVerifier
		token string
	}{
		"zero, Ed25519": {&CoreVerifier{}, ed},
		"zero, HS256":   {&CoreVerifier{}, hs},
		"nil":           {nilCore, ed},
		"no binding":    {f.core(f.t0), f.forgeEd(t, f.withClaims(Claims{SessionID: testSessionID, PlayMethod: testMethod}))},
	} {
		if claims, err := tt.v.Verify(tt.token); err == nil || claims != nil {
			t.Errorf("%s: Verify accepted=%t, err=%v; want refusal", name, claims != nil, err)
		}
	}
}

// A retired key keeps verifying the tokens it signed up to and including its
// not_after, which is the rotation overlap, and none after.
func TestRetiredKeyHonoursNotAfter(t *testing.T) {
	f := newEdFixture(t)
	f.keys[0].NotAfter = f.t0.Add(testRetireTime)
	token := f.sign(t, boundClaims(testProxyA))

	if _, err := f.proxy(testProxyA, testNodeKeyA, f.t0.Add(testRetireTime)).Verify(token); err != nil {
		t.Fatalf("at not_after: %v", err)
	}
	if _, err := f.proxy(testProxyA, testNodeKeyA, f.t0.Add(testRetireTime+time.Second)).Verify(token); !errors.Is(err, ErrRetiredKey) {
		t.Fatalf("after not_after: err = %v, want ErrRetiredKey", err)
	}
	if _, err := f.core(f.t0.Add(testRetireTime + time.Second)).Verify(token); !errors.Is(err, ErrRetiredKey) {
		t.Fatalf("core after not_after: err = %v, want ErrRetiredKey", err)
	}
}

func TestKeySetLookupRefusesAmbiguousOrMalformedKeys(t *testing.T) {
	f := newEdFixture(t)
	for name, keys := range map[string]KeySet{
		"duplicate kid": {{ID: testKID, Key: f.pub}, {ID: testKID, Key: f.pub}},
		"short key":     {{ID: testKID, Key: f.pub[:16]}},
	} {
		if _, err := keys.Lookup(testKID, f.t0); !errors.Is(err, ErrUnknownKey) {
			t.Errorf("%s: Lookup error = %v, want ErrUnknownKey", name, err)
		}
	}
}

// The vector was computed outside Go (Python, cryptography's AESGCM and
// HKDF by hand) from the format in docs/architecture/proxy-nodes.md: node
// key testNodeKeyA, nonce 00..0b, kid k1, session session-1, method direct,
// proxy 7. It pins the HKDF label and the additional data encoding.
const sealedPathV2Vector = "AAECAwQFBgcICQoLYDpjodbD9IRRI00AbByCYqFCM6qUWc60ZLI5rSrlpmJlvzV28pYJl6baXyIPiT4hyBs"

// The additional data binds a sealed path to its kid, session, method and
// proxy, so it cannot be lifted into another token or opened by another proxy.
func TestSealedMediaPathV2Binding(t *testing.T) {
	bound := pathBinding{kid: testKID, sessionID: testSessionID, method: testMethod, proxyID: testProxyA}
	if got, err := openMediaPathV2(sealedPathV2Vector, testNodeKeyA, bound); err != nil || got != testMediaPath {
		t.Fatalf("open known vector = %q, %v", got, err)
	}
	sealed, err := sealMediaPathV2(testMediaPath, testNodeKeyA, bound)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := openMediaPathV2(sealed, testNodeKeyA, bound); err != nil || got != testMediaPath {
		t.Fatalf("open = %q, %v", got, err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(sealed)
	raw[len(raw)-1] ^= 1
	tampered := base64.RawURLEncoding.EncodeToString(raw)

	with := func(change func(*pathBinding)) pathBinding {
		b := bound
		change(&b)
		return b
	}
	// The same bytes split differently between kid and session.
	moved := pathBinding{kid: "k", sessionID: "1" + testSessionID, method: testMethod, proxyID: testProxyA}
	movedSealed, err := sealMediaPathV2(testMediaPath, testNodeKeyA, moved)
	if err != nil {
		t.Fatal(err)
	}

	for name, open := range map[string]func() (string, error){
		"B's key": func() (string, error) { return openMediaPathV2(sealed, testNodeKeyB, bound) },
		"other proxy": func() (string, error) {
			return openMediaPathV2(sealed, testNodeKeyA, with(func(b *pathBinding) { b.proxyID = testProxyB }))
		},
		"other session": func() (string, error) {
			return openMediaPathV2(sealed, testNodeKeyA, with(func(b *pathBinding) { b.sessionID = "session-2" }))
		},
		"other kid": func() (string, error) {
			return openMediaPathV2(sealed, testNodeKeyA, with(func(b *pathBinding) { b.kid = "k2" }))
		},
		"other method": func() (string, error) {
			return openMediaPathV2(sealed, testNodeKeyA, with(func(b *pathBinding) { b.method = "remux" }))
		},
		"field boundary moved": func() (string, error) {
			return openMediaPathV2(movedSealed, testNodeKeyA, bound)
		},
		"tampered":                 func() (string, error) { return openMediaPathV2(tampered, testNodeKeyA, bound) },
		"shared secret":            func() (string, error) { return openMediaPath(sealed, testNodeKeyA) },
		"too short":                func() (string, error) { return openMediaPathV2("AAAA", testNodeKeyA, bound) },
		"no node key":              func() (string, error) { return openMediaPathV2(sealed, " ", bound) },
		"sealed under no node key": func() (string, error) { return sealMediaPathV2(testMediaPath, " ", bound) },
	} {
		if got, err := open(); err == nil {
			t.Errorf("%s: opened %q", name, got)
		}
	}
}

// A path is never sealed for, or opened as, proxy 0: that is a token with no
// egress proxy.
func TestSealedMediaPathV2RefusesUnboundProxy(t *testing.T) {
	unbound := pathBinding{kid: testKID, sessionID: testSessionID, method: testMethod}
	if _, err := sealMediaPathV2(testMediaPath, testNodeKeyA, unbound); !errors.Is(err, ErrProxyBinding) {
		t.Errorf("seal for proxy 0: error = %v, want ErrProxyBinding", err)
	}
	aead, err := mediaPathV2AEAD(testNodeKeyA)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, aead.NonceSize())
	sealed := base64.RawURLEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(testMediaPath), unbound.additionalData()))
	if _, err := openMediaPathV2(sealed, testNodeKeyA, unbound); !errors.Is(err, ErrProxyBinding) {
		t.Errorf("open for proxy 0: error = %v, want ErrProxyBinding", err)
	}
}

func keySetJSON(entries ...string) string {
	return `{"keys":[` + strings.Join(entries, ",") + `]}`
}

func TestKeySetJSON(t *testing.T) {
	f := newEdFixture(t)
	// Half a second after the epoch truncates to not_after 0, which must stay
	// a retirement rather than vanish as an empty value.
	keys := KeySet{{ID: testKID, Key: f.pub}, {ID: "k0", Key: f.pub, NotAfter: time.Unix(0, 5e8)}}
	data, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	var got KeySet
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].NotAfter.IsZero() || !got[1].NotAfter.Equal(time.Unix(0, 0)) || !got[1].Key.Equal(f.pub) {
		t.Fatalf("round trip = %+v (from %s)", got, data)
	}

	x := base64.RawURLEncoding.EncodeToString(f.pub)
	key := func(kid, extra string) string {
		return `{"kty":"OKP","crv":"Ed25519","kid":"` + kid + `","x":"` + x + `"` + extra + `}`
	}
	many := make([]string, maxKeySetKeys+1)
	for i := range many {
		many[i] = key(fmt.Sprintf("k%d", i), "")
	}
	for name, bad := range map[string]string{
		"duplicate kid":      keySetJSON(key("a", ""), key("a", "")),
		"short key":          keySetJSON(`{"kty":"OKP","crv":"Ed25519","kid":"a","x":"AAAA"}`),
		"line break in x":    keySetJSON(`{"kty":"OKP","crv":"Ed25519","kid":"a","x":"` + x[:20] + `\n` + x[20:] + `"}`),
		"x with spare bits":  keySetJSON(`{"kty":"OKP","crv":"Ed25519","kid":"a","x":"` + setTrailingBit(x) + `"}`),
		"other curve":        keySetJSON(`{"kty":"OKP","crv":"X25519","kid":"a","x":"` + x + `"}`),
		"other key type":     keySetJSON(`{"kty":"EC","crv":"Ed25519","kid":"a","x":"` + x + `"}`),
		"no kid":             keySetJSON(`{"kty":"OKP","crv":"Ed25519","x":"` + x + `"}`),
		"kid outside rule":   keySetJSON(key("a b", "")),
		"private key":        keySetJSON(key("a", `,"d":"`+x+`"`)),
		"unknown member":     keySetJSON(key("a", `,"use":"sig"`)),
		"repeated member":    keySetJSON(key("a", `,"kid":"b"`)),
		"not_after in ms":    keySetJSON(key("a", `,"not_after":1767225600000`)),
		"negative not_after": keySetJSON(key("a", `,"not_after":-1`)),
		"too many keys":      keySetJSON(many...),
		"too large":          keySetJSON(strings.Repeat(" ", maxKeySetJSONBytes)),
	} {
		var ks KeySet
		if err := json.Unmarshal([]byte(bad), &ks); err == nil {
			t.Errorf("%s: accepted %+v", name, ks)
		}
	}

	tooMany := make(KeySet, maxKeySetKeys+1)
	for i := range tooMany {
		tooMany[i] = PublicKey{ID: fmt.Sprintf("k%d", i), Key: f.pub}
	}
	for name, bad := range map[string]KeySet{
		"too many keys":       tooMany,
		"kid outside rule":    {{ID: "a b", Key: f.pub}},
		"not_after past 3000": {{ID: testKID, Key: f.pub, NotAfter: time.Date(3001, 1, 1, 0, 0, 0, 0, time.UTC)}},
	} {
		if _, err := json.Marshal(bad); err == nil {
			t.Errorf("Marshal %s: accepted", name)
		}
	}
}

// Whatever the input, a proxy verifier must not panic and must never return
// claims for a token bound to another proxy.
func FuzzProxyVerify(f *testing.F) {
	fx := newEdFixture(f)
	good, _ := fx.signer.Sign(boundClaims(testProxyA), testTokenTTL)
	other, _ := fx.signer.Sign(boundClaims(testProxyB), testTokenTTL)
	legacy, _ := Sign(Claims{SessionID: testSessionID, MediaPath: testMediaPath}, testSharedKey, time.Hour)
	for _, seed := range []string{good, other, legacy, "", ".", "a.b.c", "eyJhbGciOiJFZERTQSJ9.e30."} {
		f.Add(seed)
	}
	proxy := fx.proxy(testProxyA, testNodeKeyA, fx.t0)
	core := fx.core(fx.t0)
	f.Fuzz(func(t *testing.T, token string) {
		if claims, err := proxy.Verify(token); err == nil && claims.RoutingEgressNodeID != testProxyA {
			t.Fatalf("proxy accepted a token for proxy %d", claims.RoutingEgressNodeID)
		}
		_, _ = core.Verify(token)
	})
}
