package nodeauth

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func newTestSigner(t *testing.T, refused func(), ops ...string) *PermitSigner {
	t.Helper()
	permit := transportPermit(ops...)
	permit.Exp = RelayPermitExpiry(time.Now())
	encoded, key, err := MintRelayPermit(relayNodeKey, permit)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	wrapped, err := WrapRelayKey(relayProxyKey, encoded, key)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	signer, err := NewPermitSigner(relayProxyKey, relayProxyID, RelayCredential{
		NodeURL: relayNodeURL + "/", Permit: encoded, WrappedKey: wrapped, ValidFor: 20 * time.Second, Refused: refused,
	})
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return signer
}

// A relay's keyring signs for the one node and the one permit it was made
// for, through the same SignTranscode every relay already calls.
func TestPermitSignerSignsOnlyForItsNodeAndPermit(t *testing.T) {
	refusals := 0
	signer := newTestSigner(t, func() { refusals++ }, RelayOpManifest, RelayOpSegment)
	request := func(method, target string) *http.Request {
		req, err := http.NewRequest(method, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	const manifest = relayNodeURL + "/transcode/tr-abc_1/master.m3u8"

	req := request(http.MethodGet, manifest)
	// The download relay signs against a normalized copy of the node URL.
	if err := SignTranscode(req, relayNodeURL, signer); err != nil {
		t.Fatalf("SignTranscode: %v", err)
	}
	permit, err := VerifyRelay(received(req, nil), relayNodeKey, relayNodeID)
	if err != nil {
		t.Fatalf("the node refused the signer's request: %v", err)
	}
	if permit.ProxyID != relayProxyID || permit.Transport != signer.Permit().Transport {
		t.Fatalf("permit = %+v", permit)
	}

	for _, tc := range []struct {
		name    string
		req     *http.Request
		sign    func(req *http.Request) error
		want    error
		wantWhy error
	}{
		{"proxy target", request(http.MethodGet, manifest),
			func(req *http.Request) error { return SignWith(req, TargetProxy, relayNodeURL, signer) }, ErrUnknownNode, nil},
		{"another node URL", request(http.MethodGet, "http://other.test/worker/transcode/tr-abc_1/master.m3u8"),
			func(req *http.Request) error { return SignTranscode(req, "http://other.test/worker", signer) }, ErrUnknownNode, nil},
		{"request addressed elsewhere", request(http.MethodGet, "http://other.test/worker/transcode/tr-abc_1/master.m3u8"),
			func(req *http.Request) error { return SignTranscode(req, relayNodeURL, signer) }, ErrUnknownNode, nil},
		{"request outside the permit", request(http.MethodDelete, relayNodeURL+"/transcode/tr-abc_1"),
			func(req *http.Request) error { return SignTranscode(req, relayNodeURL, signer) }, ErrNoNodeKey, ErrRelayScope},
		{"lapsed", request(http.MethodGet, manifest),
			func(req *http.Request) error {
				return signer.signRequest(req, TargetTranscode, relayNodeURL, signer.deadline)
			}, ErrNoNodeKey, ErrRelayExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.sign(tc.req)
			if !errors.Is(err, tc.want) || (tc.wantWhy != nil && !errors.Is(err, tc.wantWhy)) {
				t.Fatalf("sign = %v, want %v (%v)", err, tc.want, tc.wantWhy)
			}
			if tc.req.Header.Get("Authorization") != "" {
				t.Fatal("a refused request was signed")
			}
		})
	}

	if err := signer.signRequest(request(http.MethodGet, manifest), TargetTranscode, relayNodeURL, signer.deadline.Add(-time.Second)); err != nil {
		t.Fatalf("a second before the deadline: %v", err)
	}
	if remaining := time.Until(signer.deadline); remaining > 20*time.Second || remaining < 15*time.Second || signer.Expired() {
		t.Fatalf("deadline in %v, want the 20 s the core answered", remaining)
	}
	if key, err := signer.KeyFor(TargetTranscode, relayNodeURL); key != "" || !errors.Is(err, ErrNoNodeKey) {
		t.Fatalf("KeyFor = %q, %v, want no key", key, err)
	}
	// A node's 401 reaches the relay as ReloadAfterRefusal on its keyring.
	ReloadAfterRefusal(signer)
	if refusals != 1 {
		t.Fatalf("Refused ran %d time(s), want 1", refusals)
	}
}
