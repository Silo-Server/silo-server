package nodeauth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	relayNodeKey  = "snk1_7_node-key-for-relay-tests"
	relayNodeID   = 7
	relayProxyKey = "snk1_3_proxy-key-for-relay-tests"
	relayProxyID  = 3
	relayNodeURL  = "http://node.test/worker"
)

func transportPermit(ops ...string) RelayPermit {
	return RelayPermit{ProxyID: relayProxyID, NodeID: relayNodeID, Transport: "tr-abc_1", Ops: ops, Exp: RelayPermitExpiry(testNow)}
}

func mintForTest(t *testing.T, permit RelayPermit) (string, []byte) {
	t.Helper()
	encoded, key, err := mintRelayPermit(relayNodeKey, permit, testNow)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return encoded, key
}

// received rebuilds a signed client request the way the node receives it:
// from the request line, without the path prefix of the node's URL, with the
// headers a relay sends and the body bytes on the wire.
func received(client *http.Request, body []byte) *http.Request {
	target := workerPath(client.URL, relayNodeURL)
	if client.URL.RawQuery != "" {
		target += "?" + client.URL.RawQuery
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	server := httptest.NewRequest(client.Method, target, reader)
	for _, name := range []string{"Authorization", RelayStreamTokenHeader, RelayGenerationHeader} {
		if values := client.Header.Values(name); len(values) > 0 {
			server.Header[name] = append([]string(nil), values...)
		}
	}
	return server
}

// relayedRequest signs a proxy's request to the node under permit and returns
// it as the node receives it.
func relayedRequest(t *testing.T, method, path string, header http.Header, permit string, key []byte, signedAt time.Time) *http.Request {
	t.Helper()
	client, err := http.NewRequest(method, relayNodeURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		client.Header[name] = values
	}
	if err := signRelay(client, relayNodeURL, permit, key, signedAt); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return received(client, nil)
}

// forgedRequest is a request a proxy signs without SignRelay's own scope
// check: whatever it likes, with the signing key it holds.
func forgedRequest(method, target, permit string, key []byte, body []byte, signedAt time.Time) *http.Request {
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	timestamp := strconv.FormatInt(signedAt.Unix(), 10)
	sum := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(sum[:])
	mac := relayRequestMAC(key, permit, timestamp, method, r.URL.EscapedPath(), r.URL.RawQuery, bodyHash, "", "")
	r.Header.Set("Authorization", RelayScheme+" p="+permit+",t="+timestamp+",b="+bodyHash+",sig="+hex.EncodeToString(mac))
	return r
}

func TestRelayPermitRoundTrip(t *testing.T) {
	transport := transportPermit(RelayOpRemux, RelayOpSegmentAck, RelayOpManifest, RelayOpSegment, RelayOpManifest)
	artifact := RelayPermit{ProxyID: relayProxyID, NodeID: relayNodeID, Artifact: "art_9", Ops: []string{RelayOpArtifact}, Exp: RelayPermitExpiry(testNow)}
	for _, tc := range []struct {
		name         string
		permit       RelayPermit
		method, path string
		header       http.Header
	}{
		{"manifest", transport, http.MethodGet, "/transcode/tr-abc_1/master.m3u8?api_key=x", http.Header{RelayStreamTokenHeader: {"stream.token"}}},
		{"segment", transport, http.MethodGet, "/transcode/tr-abc_1/segment/seg-00012.m4s", http.Header{RelayStreamTokenHeader: {"stream.token"}}},
		{"segment ack", transport, http.MethodPost, "/transcode/tr-abc_1/segment/seg-00012.m4s/downloaded", http.Header{RelayGenerationHeader: {"gen-4"}}},
		{"remux head", transport, http.MethodHead, "/remux/tr-abc_1", nil},
		{"artifact", artifact, http.MethodGet, "/downloads/artifacts/art_9", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The core mints and wraps; the proxy unwraps and signs; the node verifies.
			encoded, key := mintForTest(t, tc.permit)
			wrapped, err := WrapRelayKey(relayProxyKey, encoded, key)
			if err != nil {
				t.Fatalf("wrap: %v", err)
			}
			if strings.Contains(encoded+wrapped, hex.EncodeToString(key)) || strings.Contains(encoded+wrapped, base64.RawURLEncoding.EncodeToString(key)) {
				t.Fatal("the answer carries the signing key in the clear")
			}
			unwrapped, err := UnwrapRelayKey(relayProxyKey, encoded, wrapped)
			if err != nil {
				t.Fatalf("unwrap: %v", err)
			}
			r := relayedRequest(t, tc.method, tc.path, tc.header, encoded, unwrapped, testNow)
			if auth := r.Header.Get("Authorization"); strings.Contains(auth, relayNodeKey) || strings.Contains(auth, hex.EncodeToString(key)) {
				t.Fatal("Authorization carries a key")
			}
			got, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow)
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			want := tc.permit
			want.V = RelayPermitVersion
			want.Ops = canonicalRelayOps(want.Ops)
			if !reflect.DeepEqual(*got, want) {
				t.Fatalf("permit = %+v, want %+v", *got, want)
			}
		})
	}
}

func TestRelayPermitRejectsDifferentNodeProxyAndWrappingKey(t *testing.T) {
	encoded, key := mintForTest(t, transportPermit(RelayOpManifest))
	const path = "/transcode/tr-abc_1/master.m3u8"

	// Node B holds another key: the permit's signing key means nothing to it.
	r := relayedRequest(t, http.MethodGet, path, nil, encoded, key, testNow)
	if _, err := verifyRelay(r, "snk1_8_another-node-key", 8, testNow); !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrRelayScope) {
		t.Fatalf("another node's key: verify = %v, want a signature refusal", err)
	}
	// A node that somehow shares the key still refuses a permit naming node 7.
	r = relayedRequest(t, http.MethodGet, path, nil, encoded, key, testNow)
	if _, err := verifyRelay(r, relayNodeKey, 8, testNow); !errors.Is(err, ErrRelayScope) || !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("another node id: verify = %v, want ErrRelayScope", err)
	}

	wrapped, err := WrapRelayKey(relayProxyKey, encoded, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapRelayKey("snk1_4_another-proxy-key", encoded, wrapped); !errors.Is(err, ErrRelayKeyWrap) {
		t.Fatalf("another proxy's key: unwrap = %v, want ErrRelayKeyWrap", err)
	}
	if _, err := NewPermitSigner("snk1_4_another-proxy-key", relayProxyID, RelayCredential{NodeURL: relayNodeURL, Permit: encoded, WrappedKey: wrapped}); !errors.Is(err, ErrRelayKeyWrap) {
		t.Fatalf("another proxy's key: signer = %v, want ErrRelayKeyWrap", err)
	}
	// The right key, but the core minted the permit for proxy 3.
	if _, err := NewPermitSigner(relayProxyKey, 4, RelayCredential{NodeURL: relayNodeURL, Permit: encoded, WrappedKey: wrapped}); !errors.Is(err, ErrRelayPermit) {
		t.Fatalf("another proxy id: signer = %v, want ErrRelayPermit", err)
	}
}

// A proxy holds one permit and its signing key. Neither a permit it rewrites
// nor a request outside the permit gets past the node.
func TestRelayPermitRejectsChangedOperationResourceAndExpiry(t *testing.T) {
	honest := transportPermit(RelayOpManifest, RelayOpSegment)
	encoded, key := mintForTest(t, honest)
	t.Run("rewritten permit", func(t *testing.T) { relayRefusesRewrittenPermit(t, honest, key) })
	t.Run("request outside the permit", func(t *testing.T) { relayRefusesRequestOutsidePermit(t, encoded, key) })
	t.Run("lifetime", func(t *testing.T) { relayEnforcesPermitLifetime(t, honest, encoded, key) })
}

// relayRefusesRewrittenPermit signs under a well-formed permit the proxy
// encoded itself, with the signing key of the permit it was given.
func relayRefusesRewrittenPermit(t *testing.T, honest RelayPermit, key []byte) {
	for _, tc := range []struct {
		name         string
		change       func(p *RelayPermit)
		method, path string
	}{
		{"transport", func(p *RelayPermit) { p.Transport = "tr-other" }, http.MethodGet, "/transcode/tr-other/master.m3u8"},
		{"operation", func(p *RelayPermit) { p.Ops = []string{RelayOpManifest, RelayOpSegment, RelayOpRemux} }, http.MethodGet, "/remux/tr-abc_1"},
		{"artifact", func(p *RelayPermit) { p.Transport, p.Artifact, p.Ops = "", "art_9", []string{RelayOpArtifact} }, http.MethodGet, "/downloads/artifacts/art_9"},
		{"expiry", func(p *RelayPermit) { p.Exp += 20 }, http.MethodGet, "/transcode/tr-abc_1/master.m3u8"},
		{"proxy", func(p *RelayPermit) { p.ProxyID = 99 }, http.MethodGet, "/transcode/tr-abc_1/master.m3u8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forged := honest
			forged.V = RelayPermitVersion
			tc.change(&forged)
			rewritten, err := forged.encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseRelayPermit(rewritten); err != nil {
				t.Fatalf("the rewritten permit must be well formed for this test: %v", err)
			}
			r := forgedRequest(tc.method, tc.path, rewritten, key, nil, testNow)
			if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrRelayScope) {
				t.Fatalf("verify = %v, want a signature refusal", err)
			}
		})
	}
}

// relayRefusesRequestOutsidePermit sends, under the honest permit, requests
// it does not cover: SignRelay refuses them, and so does the node when a
// proxy signs them anyway.
func relayRefusesRequestOutsidePermit(t *testing.T, encoded string, key []byte) {
	for _, tc := range []struct{ name, method, path string }{
		{"another transport", http.MethodGet, "/transcode/tr-other/master.m3u8"},
		{"operation not granted", http.MethodGet, "/remux/tr-abc_1"},
		{"acknowledgement not granted", http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded"},
		{"artifact", http.MethodGet, "/downloads/artifacts/tr-abc_1"},
		{"start", http.MethodPost, "/transcode/start"},
		{"stop", http.MethodDelete, "/transcode/tr-abc_1"},
		{"output bound", http.MethodGet, "/transcode/tr-abc_1/output-bound"},
		{"method", http.MethodPost, "/transcode/tr-abc_1/master.m3u8"},
		{"escaped id", http.MethodGet, "/transcode/tr-abc_%31/master.m3u8"},
		{"trailing slash", http.MethodGet, "/transcode/tr-abc_1/master.m3u8/"},
		{"administration", http.MethodPost, "/admin/force-reload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := http.NewRequest(tc.method, relayNodeURL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := signRelay(client, relayNodeURL, encoded, key, testNow); !errors.Is(err, ErrRelayScope) {
				t.Fatalf("sign = %v, want ErrRelayScope", err)
			}
			if client.Header.Get("Authorization") != "" {
				t.Fatal("a refused request was signed")
			}
			r := forgedRequest(tc.method, tc.path, encoded, key, nil, testNow)
			if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrRelayScope) || !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("verify = %v, want ErrRelayScope", err)
			}
		})
	}
}

func relayEnforcesPermitLifetime(t *testing.T, honest RelayPermit, encoded string, key []byte) {
	expiry := time.Unix(honest.Exp, 0)
	for _, tc := range []struct {
		name string
		at   time.Time
		ok   bool
	}{
		{"just minted", testNow, true},
		{"at the leeway", expiry.Add(RelayExpiryLeeway), true},
		{"past the leeway", expiry.Add(RelayExpiryLeeway + time.Second), false},
		{"node clock behind within the window", testNow.Add(-maxSkew), true},
		{"expiry further ahead than a permit lives", testNow.Add(-maxSkew - time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := relayedRequest(t, http.MethodGet, "/transcode/tr-abc_1/master.m3u8", nil, encoded, key, tc.at)
			_, err := verifyRelay(r, relayNodeKey, relayNodeID, tc.at)
			if tc.ok && err != nil {
				t.Fatalf("verify: %v", err)
			}
			if !tc.ok && (!errors.Is(err, ErrRelayExpired) || !errors.Is(err, ErrUnauthorized)) {
				t.Fatalf("verify = %v, want ErrRelayExpired", err)
			}
		})
	}
	for name, exp := range map[string]int64{
		"already expired":   testNow.Unix(),
		"beyond a lifetime": testNow.Add(RelayPermitLifetime + time.Second).Unix(),
	} {
		permit := honest
		permit.Exp = exp
		if _, _, err := mintRelayPermit(relayNodeKey, permit, testNow); !errors.Is(err, ErrRelayExpired) {
			t.Fatalf("mint %s = %v, want ErrRelayExpired", name, err)
		}
	}
}

func TestRelaySignatureBindsMethodPathQueryBodyTokenAndGeneration(t *testing.T) {
	encoded, key := mintForTest(t, transportPermit(RelayOpSegment, RelayOpSegmentAck, RelayOpRemux))
	replace := func(r *http.Request, old, with string) {
		r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), old, with, 1))
	}
	// Every altered request below is still one the permit covers, so only
	// the request signature can refuse it.
	for _, tc := range []struct {
		name         string
		method, path string
		alter        func(r *http.Request)
	}{
		{"method", http.MethodGet, "/remux/tr-abc_1", func(r *http.Request) { r.Method = http.MethodHead }},
		{"path", http.MethodGet, "/transcode/tr-abc_1/segment/seg-1.m4s", func(r *http.Request) { r.URL.Path = "/transcode/tr-abc_1/segment/seg-2.m4s" }},
		{"query", http.MethodGet, "/transcode/tr-abc_1/segment/seg-1.m4s?a=1", func(r *http.Request) { r.URL.RawQuery = "a=2" }},
		{"body", http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("x")) }},
		{"claimed body hash", http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded", func(r *http.Request) {
			other := sha256.Sum256([]byte("x"))
			replace(r, "b="+hex.EncodeToString(emptyBodyHash[:]), "b="+hex.EncodeToString(other[:]))
			r.Body = io.NopCloser(strings.NewReader("x"))
		}},
		{"stream token swapped", http.MethodGet, "/transcode/tr-abc_1/segment/seg-1.m4s", func(r *http.Request) { r.Header.Set(RelayStreamTokenHeader, "another.token") }},
		{"stream token removed", http.MethodGet, "/transcode/tr-abc_1/segment/seg-1.m4s", func(r *http.Request) { r.Header.Del(RelayStreamTokenHeader) }},
		{"second stream token", http.MethodGet, "/transcode/tr-abc_1/segment/seg-1.m4s", func(r *http.Request) { r.Header.Add(RelayStreamTokenHeader, "another.token") }},
		{"generation swapped", http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded", func(r *http.Request) { r.Header.Set(RelayGenerationHeader, "gen-5") }},
		{"generation moved into the token", http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded", func(r *http.Request) {
			r.Header.Set(RelayStreamTokenHeader, "stream.tokengen-4")
			r.Header.Del(RelayGenerationHeader)
		}},
		{"timestamp", http.MethodGet, "/remux/tr-abc_1", func(r *http.Request) { replace(r, "t=1760000000", "t=1760000001") }},
		{"signature", http.MethodGet, "/remux/tr-abc_1", func(r *http.Request) { replace(r, "sig=", "sig=00") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{RelayStreamTokenHeader: {"stream.token"}, RelayGenerationHeader: {"gen-4"}}
			r := relayedRequest(t, tc.method, tc.path, header, encoded, key, testNow)
			tc.alter(r)
			if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrRelayScope) {
				t.Fatalf("verify = %v, want a signature refusal", err)
			}
		})
	}

	t.Run("request window", func(t *testing.T) {
		// Signed 31 seconds before the node's clock, under a permit the node
		// still accepts: the request's own timestamp is what is stale.
		at := testNow.Add(RelayPermitLifetime)
		r := relayedRequest(t, http.MethodGet, "/remux/tr-abc_1", nil, encoded, key, at.Add(-maxSkew-time.Second))
		if _, err := verifyRelay(r, relayNodeKey, relayNodeID, at); !errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrRelayExpired) {
			t.Fatalf("verify = %v, want a stale request refusal", err)
		}
	})
}

// The five relay routes are the whole of what a permit can cover, and an id
// is taken only as the plain segment the node's own routes accept.
func TestRelayRouteOfNamesOnlyTheRelayRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         RelayRoute
	}{
		{http.MethodGet, "/transcode/tr-1/master.m3u8", RelayRoute{Op: RelayOpManifest, Transport: "tr-1"}},
		{http.MethodGet, "/transcode/tr-1/segment/seg%2F1.m4s", RelayRoute{Op: RelayOpSegment, Transport: "tr-1"}},
		{http.MethodPost, "/transcode/tr-1/segment/init.mp4/downloaded", RelayRoute{Op: RelayOpSegmentAck, Transport: "tr-1"}},
		{http.MethodGet, "/remux/tr-1", RelayRoute{Op: RelayOpRemux, Transport: "tr-1"}},
		{http.MethodHead, "/remux/tr-1", RelayRoute{Op: RelayOpRemux, Transport: "tr-1"}},
		{http.MethodHead, "/downloads/artifacts/art_1", RelayRoute{Op: RelayOpArtifact, Artifact: "art_1"}},
	} {
		if got, ok := RelayRouteOf(tc.method, tc.path); !ok || got != tc.want {
			t.Errorf("RelayRouteOf(%s %s) = %+v, %v, want %+v", tc.method, tc.path, got, ok, tc.want)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodHead, "/transcode/tr-1/master.m3u8"},
		{http.MethodHead, "/transcode/tr-1/segment/seg-1.m4s"},
		{http.MethodGet, "/transcode/tr-1/segment/seg-1.m4s/downloaded"},
		{http.MethodGet, "/transcode/tr-1/segment/"},
		{http.MethodDelete, "/remux/tr-1"},
		{http.MethodDelete, "/downloads/artifacts/art_1"},
		{http.MethodGet, "/downloads/artifacts"},
		{http.MethodGet, "/downloads/prepare/art_1/progress"},
		{http.MethodGet, "/remux/tr%2D1"},
		{http.MethodGet, "/remux/tr.1"},
		{http.MethodGet, "/remux/"},
		{http.MethodGet, "//remux/tr-1"},
		{http.MethodGet, "remux/tr-1"},
		{http.MethodGet, "/worker/remux/tr-1"},
		{http.MethodGet, ""},
	} {
		if got, ok := RelayRouteOf(tc.method, tc.path); ok {
			t.Errorf("RelayRouteOf(%s %q) = %+v, want no relay route", tc.method, tc.path, got)
		}
	}
}

// A relay signature and a node-key signature never stand in for each other,
// in either direction, even with the scheme name swapped.
func TestRelayAndExistingNodeSignaturesAreDirectionSeparated(t *testing.T) {
	encoded, key := mintForTest(t, transportPermit(RelayOpRemux))
	const path = "/remux/tr-abc_1"

	relayed := relayedRequest(t, http.MethodGet, path, nil, encoded, key, testNow)
	if err := verifySignedAt(relayed, relayNodeKey, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a relay signature as a node signature: %v, want ErrUnauthorized", err)
	}
	if index, signed := MatchSignature(relayed, relayNodeKey); index != -1 || signed {
		t.Fatalf("MatchSignature on a relay signature = %d, %v", index, signed)
	}
	_, params, _ := strings.Cut(relayed.Header.Get("Authorization"), " ")
	relayed.Header.Set("Authorization", Scheme+" "+params)
	if err := verifySignedAt(relayed, relayNodeKey, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a relay signature under the node scheme: %v, want ErrUnauthorized", err)
	}
	// The permit's signing key is not a node key either.
	withSigningKey := httptest.NewRequest(http.MethodPost, "/transcode/start", nil)
	if err := sign(withSigningKey, "", string(key), testNow); err != nil {
		t.Fatal(err)
	}
	if err := verifySignedAt(withSigningKey, relayNodeKey, testNow); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("a request signed with a permit's signing key: %v, want ErrUnauthorized", err)
	}

	for name, signNode := range map[string]func(r *http.Request) error{
		"core to node": func(r *http.Request) error { return sign(r, "", relayNodeKey, testNow) },
		"node to core": func(r *http.Request) error { return signToCore(r, "", relayNodeID, relayNodeKey, testNow) },
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			if err := signNode(r); err != nil {
				t.Fatal(err)
			}
			if IsRelayRequest(r) {
				t.Fatal("a node signature reads as a relay request")
			}
			if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("a node signature as a relay signature: %v, want ErrUnauthorized", err)
			}
			fields, ok := parseParams(strings.TrimPrefix(r.Header.Get("Authorization"), Scheme+" "))
			if !ok {
				t.Fatal("unsigned")
			}
			r.Header.Set("Authorization", RelayScheme+" p="+encoded+",t="+fields.timestamp+",b="+fields.body+",sig="+fields.signature)
			if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("a node signature under the relay scheme: %v, want ErrUnauthorized", err)
			}
		})
	}
}

func TestMalformedRelayInputIsBoundedAndNeverPanics(t *testing.T) {
	valid := transportPermit(RelayOpManifest, RelayOpSegment)
	valid.V = RelayPermitVersion
	encoded, key := mintForTest(t, valid)
	t.Run("permit", func(t *testing.T) { relayRefusesMalformedPermits(t, valid, encoded, key) })
	t.Run("authorization", func(t *testing.T) { relayRefusesMalformedAuthorization(t, encoded, key) })
	t.Run("body bound", func(t *testing.T) {
		body := bytes.Repeat([]byte("x"), maxBodyBytes+1)
		ackPermit, ackKey := mintForTest(t, transportPermit(RelayOpSegmentAck))
		r := forgedRequest(http.MethodPost, "/transcode/tr-abc_1/segment/seg-1.m4s/downloaded", ackPermit, ackKey, body, testNow)
		if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("verify = %v, want ErrUnauthorized", err)
		}
	})
}

// rawRelayPermit encodes payload as a permit without any check.
func rawRelayPermit(payload string) string {
	return relayPermitPrefix + base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func relayRefusesMalformedPermits(t *testing.T, valid RelayPermit, encoded string, key []byte) {
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, relayPermitPrefix))
	if err != nil {
		t.Fatal(err)
	}
	canonical, raw := string(payload), rawRelayPermit
	if _, err := ParseRelayPermit(raw(canonical)); err != nil {
		t.Fatalf("the canonical permit: %v", err)
	}
	for name, permit := range map[string]string{
		"empty":                 "",
		"no prefix":             strings.TrimPrefix(encoded, relayPermitPrefix),
		"not base64":            relayPermitPrefix + "!!!",
		"padded base64":         encoded + "=",
		"not JSON":              raw("permit"),
		"JSON null":             raw("null"),
		"trailing bytes":        raw(canonical + " "),
		"second document":       raw(canonical + canonical),
		"unknown field":         raw(strings.Replace(canonical, `"exp"`, `"gen":"1","exp"`, 1)),
		"field in another case": raw(strings.Replace(canonical, `"exp"`, `"EXP"`, 1)),
		"repeated field":        raw(strings.Replace(canonical, `"exp"`, `"nid":7,"exp"`, 1)),
		"another version":       raw(strings.Replace(canonical, `"v":1`, `"v":2`, 1)),
		"proxy zero":            raw(strings.Replace(canonical, `"pxy":3`, `"pxy":0`, 1)),
		"fractional node":       raw(strings.Replace(canonical, `"nid":7`, `"nid":7.0`, 1)),
		"negative expiry":       raw(strings.Replace(canonical, `"exp":`, `"exp":-`, 1)),
		"no resource":           raw(strings.Replace(canonical, `"tr":"tr-abc_1",`, ``, 1)),
		"two resources":         raw(strings.Replace(canonical, `"ops"`, `"art":"art_9","ops"`, 1)),
		"id with a slash":       raw(strings.Replace(canonical, `tr-abc_1`, `tr/../x`, 1)),
		"id too long":           raw(strings.Replace(canonical, `tr-abc_1`, strings.Repeat("a", maxRelayIDBytes+1), 1)),
		"no operations":         raw(strings.Replace(canonical, `["manifest","segment"]`, `[]`, 1)),
		"unknown operation":     raw(strings.Replace(canonical, `"segment"`, `"start"`, 1)),
		"operations reordered":  raw(strings.Replace(canonical, `["manifest","segment"]`, `["segment","manifest"]`, 1)),
		"operation repeated":    raw(strings.Replace(canonical, `["manifest","segment"]`, `["manifest","manifest"]`, 1)),
		"artifact operation":    raw(strings.Replace(canonical, `"segment"`, `"artifact"`, 1)),
		"oversized":             raw(`{"v":1,"pad":"` + strings.Repeat("a", maxRelayPermitBytes) + `"}`),
	} {
		if parsed, err := ParseRelayPermit(permit); !errors.Is(err, ErrRelayPermit) {
			t.Errorf("%s: ParseRelayPermit = %+v, %v, want ErrRelayPermit", name, parsed, err)
		}
		// The node never reads a permit before its signature, and a proxy never signs or unwraps under one it cannot read.
		if err := signRelay(httptest.NewRequest(http.MethodGet, "/transcode/tr-abc_1/master.m3u8", nil), "", permit, key, testNow); err == nil {
			t.Errorf("%s: signed under a malformed permit", name)
		}
		if _, err := UnwrapRelayKey(relayProxyKey, permit, strings.Repeat("A", 80)); err == nil {
			t.Errorf("%s: unwrapped beside a malformed permit", name)
		}
	}
	for name, permit := range map[string]RelayPermit{
		"no proxy":           {NodeID: relayNodeID, Transport: "tr", Ops: []string{RelayOpManifest}, Exp: valid.Exp},
		"no node":            {ProxyID: relayProxyID, Transport: "tr", Ops: []string{RelayOpManifest}, Exp: valid.Exp},
		"unknown operation":  {ProxyID: relayProxyID, NodeID: relayNodeID, Transport: "tr", Ops: []string{"start"}, Exp: valid.Exp},
		"mixed resource ops": {ProxyID: relayProxyID, NodeID: relayNodeID, Artifact: "art", Ops: []string{RelayOpArtifact, RelayOpRemux}, Exp: valid.Exp},
	} {
		if _, _, err := mintRelayPermit(relayNodeKey, permit, testNow); !errors.Is(err, ErrRelayPermit) {
			t.Errorf("mint %s = %v, want ErrRelayPermit", name, err)
		}
	}
	if _, _, err := mintRelayPermit("", valid, testNow); !errors.Is(err, ErrNoSecret) {
		t.Errorf("mint without a node key = %v, want ErrNoSecret", err)
	}
}

func relayRefusesMalformedAuthorization(t *testing.T, encoded string, key []byte) {
	good := relayedRequest(t, http.MethodGet, "/transcode/tr-abc_1/master.m3u8", nil, encoded, key, testNow).Header.Get("Authorization")
	fields, ok := relayAuthorization(http.Header{"Authorization": {good}})
	if !ok {
		t.Fatal("the signed header does not parse")
	}
	rest := ",t=" + fields.timestamp + ",b=" + fields.body + ",sig=" + fields.signature
	for name, auth := range map[string][]string{
		"none":                nil,
		"scheme only":         {RelayScheme},
		"node scheme":         {Scheme + " p=" + encoded + rest},
		"no permit":           {RelayScheme + " " + strings.TrimPrefix(rest, ",")},
		"no signature":        {RelayScheme + " p=" + encoded + ",t=" + fields.timestamp + ",b=" + fields.body},
		"repeated field":      {good + ",t=" + fields.timestamp},
		"unknown field":       {good + ",n=7"},
		"empty field":         {good + ","},
		"spaced fields":       {strings.ReplaceAll(good, ",", ", ")},
		"timestamp with plus": {strings.Replace(good, "t=", "t=+", 1)},
		"short signature":     {good[:len(good)-2]},
		"signature not hex":   {good[:len(good)-2] + "zz"},
		"body hash not hex":   {strings.Replace(good, "b="+fields.body, "b="+strings.Repeat("z", 64), 1)},
		"oversized permit":    {RelayScheme + " p=" + strings.Repeat("A", maxRelayPermitBytes+1) + rest},
		"oversized header":    {good + "," + strings.Repeat("x", maxRelayAuthorizationBytes)},
		"two headers":         {good, good},
		"another permit":      {RelayScheme + " p=srp1.e30" + rest},
	} {
		body := &countingReader{}
		r := httptest.NewRequest(http.MethodGet, "/transcode/tr-abc_1/master.m3u8", body)
		r.Header["Authorization"] = auth
		if permit, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrUnauthorized) || permit != nil {
			t.Errorf("%s: verify = %+v, %v, want ErrUnauthorized", name, permit, err)
		}
		if body.read != 0 {
			t.Errorf("%s: read %d body bytes of an unauthenticated request", name, body.read)
		}
	}
	// A permit only the node key's holder could have signed for, which
	// this node cannot read: refused as a permit, after the signature.
	unreadable := "srp1.e30"
	unreadableKey, err := relaySigningKey(relayNodeKey, unreadable)
	if err != nil {
		t.Fatal(err)
	}
	r := forgedRequest(http.MethodGet, "/transcode/tr-abc_1/master.m3u8", unreadable, unreadableKey, nil, testNow)
	if _, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow); !errors.Is(err, ErrRelayPermit) || !errors.Is(err, ErrUnauthorized) {
		t.Errorf("an unreadable minted permit: verify = %v, want ErrRelayPermit", err)
	}
	r = httptest.NewRequest(http.MethodGet, "/transcode/tr-abc_1/master.m3u8", nil)
	r.Header.Set("Authorization", good)
	if _, err := verifyRelay(r, "", relayNodeID, testNow); !errors.Is(err, ErrNoSecret) {
		t.Errorf("verify without a node key = %v, want ErrNoSecret", err)
	}
	if _, err := verifyRelay(r, relayNodeKey, 0, testNow); !errors.Is(err, ErrNoNodeIdentity) {
		t.Errorf("verify without a node id = %v, want ErrNoNodeIdentity", err)
	}
}

// A permit that parses is in its one canonical form, and nothing else parses.
func FuzzParseRelayPermit(f *testing.F) {
	valid := transportPermit(RelayOpManifest, RelayOpSegment)
	valid.V = RelayPermitVersion
	encoded, err := valid.encode()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(encoded)
	f.Add(relayPermitPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"pxy":1,"nid":1,"art":"a","ops":["artifact"],"exp":1}`)))
	f.Add(relayPermitPrefix + "e30")
	f.Add("")
	f.Fuzz(func(t *testing.T, permit string) {
		parsed, err := ParseRelayPermit(permit)
		if err != nil {
			if parsed != nil {
				t.Fatalf("a refused permit was returned: %+v", parsed)
			}
			return
		}
		if again, err := parsed.encode(); err != nil || again != permit {
			t.Fatalf("accepted %q, which encodes as %q (%v)", permit, again, err)
		}
		if parsed.validate() != nil || (parsed.Transport == "") == (parsed.Artifact == "") {
			t.Fatalf("accepted an invalid permit: %+v", parsed)
		}
	})
}

// Whatever Authorization value a stranger sends, the node neither panics nor
// accepts it unless it carries the one valid signature.
func FuzzVerifyRelayAuthorization(f *testing.F) {
	encoded, key, err := mintRelayPermit(relayNodeKey, transportPermit(RelayOpManifest), testNow)
	if err != nil {
		f.Fatal(err)
	}
	client, err := http.NewRequest(http.MethodGet, relayNodeURL+"/transcode/tr-abc_1/master.m3u8", nil)
	if err != nil {
		f.Fatal(err)
	}
	if err := signRelay(client, relayNodeURL, encoded, key, testNow); err != nil {
		f.Fatal(err)
	}
	good := client.Header.Get("Authorization")
	signature := good[strings.LastIndex(good, "sig=")+len("sig="):]
	f.Add(good)
	f.Add(RelayScheme + " p=" + encoded + ",t=1760000000,b=,sig=")
	f.Add(RelayScheme + " p=,t=,b=,sig=")
	f.Add(Scheme + " t=1,b=2,sig=3")
	f.Fuzz(func(t *testing.T, auth string) {
		r := httptest.NewRequest(http.MethodGet, "/transcode/tr-abc_1/master.m3u8", nil)
		r.Header.Set("Authorization", auth)
		permit, err := verifyRelay(r, relayNodeKey, relayNodeID, testNow)
		if err != nil {
			if permit != nil || !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("refusal = %+v, %v", permit, err)
			}
			return
		}
		if !strings.Contains(strings.ToLower(auth), signature) {
			t.Fatalf("accepted %q without the valid signature", auth)
		}
	})
}
