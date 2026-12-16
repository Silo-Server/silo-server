package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// A sign-in counts from, and makes known, only an address that says where
// the person is: never a forwarder's own address, this host's loopback, or a
// network access provider's connection, which strangers share.
func TestSignInSource(t *testing.T) {
	trusted, err := clientip.ParseCIDRs("10.0.0.0/8,127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	resolver := clientip.NewResolver(trusted)
	tailscale := func(peer string) *netaccess.Path {
		path := netaccess.Path{Provider: "tailscale", InstallationID: 1}
		if peer != "" {
			path.Peer = netip.MustParseAddr(peer)
		}
		return &path
	}

	for _, tc := range []struct {
		name         string
		remoteAddr   string
		forwardedFor string
		overlay      *netaccess.Path
		want         string
	}{
		{name: "direct client", remoteAddr: "198.51.100.7:4000", want: "198.51.100.7"},
		{name: "client named by a trusted proxy", remoteAddr: "10.0.0.2:4000", forwardedFor: "198.51.100.7", want: "198.51.100.7"},
		{name: "untrusted forwarder", remoteAddr: "203.0.113.5:4000", forwardedFor: "198.51.100.7"},
		{name: "trusted proxy relaying an untrusted forwarder", remoteAddr: "10.0.0.2:4000", forwardedFor: "198.51.100.7, 203.0.113.5"},
		{name: "loopback", remoteAddr: "127.0.0.1:4000"},
		{name: "overlay peer", remoteAddr: "127.0.0.1:4000", overlay: tailscale("100.101.102.103"), want: "overlay:1:100.101.102.103"},
		{name: "overlay without a peer", remoteAddr: "127.0.0.1:4000", overlay: tailscale("")},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/auth/login", nil)
		req.RemoteAddr = tc.remoteAddr
		if tc.forwardedFor != "" {
			req.Header.Set("X-Forwarded-For", tc.forwardedFor)
		}
		var got string
		clientip.Middleware(resolver)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if tc.overlay != nil {
				r = r.WithContext(netaccess.WithPath(r.Context(), *tc.overlay))
			}
			got = signInSource(r.Context())
		})).ServeHTTP(httptest.NewRecorder(), req)
		if got != tc.want {
			t.Errorf("%s: source %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A refused sign-in's log record names the reason an admin can act on, and
// on an overlay also the peer the provider vouched for, since client_ip is
// then the provider's own connection.
func TestLogRefusedSignInReason(t *testing.T) {
	logs := captureSignInLogs(t)
	overlay := netaccess.WithPath(clientip.SetContext(t.Context(), "127.0.0.1"),
		netaccess.Path{Provider: "tailscale", InstallationID: 7, Peer: netip.MustParseAddr("100.64.0.9")})
	timedOut, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	<-timedOut.Done()
	cases := []struct {
		label   string
		overlay bool
		err     error
		reason  string
		peer    string
	}{
		{"no Silo account for a directory person", false, ErrAccountRequired, "no account on this server", ""},
		{"directory identity of another account", false, ErrIdentityLinkedElsewhere, "directory identity linked to another account", ""},
		{"disabled provider installation", false, pluginCallError(t.Context(), 1, "authenticate", plugins.ErrInstallationDisabled), "sign-in provider turned off", ""},
		{"internal timeout while the client waits", false, fmt.Errorf("looking up user: %w", timedOut.Err()), "error", ""},
		{"wrong password over an overlay", true, &signInRefusalError{err: ErrInvalidCredentials, reason: "wrong password"}, "wrong password", "100.64.0.9"},
		{"locked name over an overlay", true, &SignInThrottledError{RetryAfter: time.Minute, KnownAddress: true}, "too many attempts", "100.64.0.9"},
	}
	for _, tc := range cases {
		logs.reset()
		ctx := t.Context()
		if tc.overlay {
			ctx = overlay
		}
		logRefusedSignIn(ctx, nil, tc.err)
		logs.mu.Lock()
		records := logs.records
		logs.mu.Unlock()
		if len(records) != 1 || records[0]["msg"] != signInRefusedMessage {
			t.Errorf("%s: records = %v, want one sign-in refusal", tc.label, records)
			continue
		}
		if got := records[0]["reason"]; got != tc.reason {
			t.Errorf("%s: reason = %q, want %q", tc.label, got, tc.reason)
		}
		if _, hasError := records[0]["error"]; hasError != (tc.reason == "error") {
			t.Errorf("%s: error attribute present = %v, want it only for an unexpected failure", tc.label, hasError)
		}
		if got := records[0]["overlay_peer"]; got != tc.peer {
			t.Errorf("%s: overlay_peer = %q, want %q", tc.label, got, tc.peer)
		}
	}
}

// A Jellyfin "bob#x" spends the budget of "bob" and signs in to whichever
// account a lookup finds. Its attempt ID depends on the typed text, never on
// that lookup, or whether a repeat counts would tell a stranger which
// accounts exist; another typed name is still another check.
func TestSignInAttemptIDDependsOnlyOnTypedText(t *testing.T) {
	svc := NewService(nil, NewJWTService("synthetic-attempt-id-secret-0123456789", time.Minute, time.Hour), nil, nil, nil, nil, nil)
	id := func(typed, resolved string) string {
		ctx := WithSignInTypedName(context.Background(), typed)
		return svc.signInAttemptID(svc.newSignInSpend(ctx, "bob", resolved), signInPasswordRole, "", "pw")
	}
	if whole, split := id("bob#x", "bob#x"), id("bob#x", "bob"); whole == "" || whole != split {
		t.Fatalf("same typed name, different accounts found: IDs %q and %q, want one", whole, split)
	}
	if id("bob#x", "bob") == id("bob#y", "bob") {
		t.Fatal("two typed names share an attempt ID")
	}
}
