package apiv2

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/engine"
	"tailscale.com/derp"
	"tailscale.com/types/key"

	"github.com/Silo-Server/silo-server/internal/directconn"
)

const (
	directRegistrationPath = Prefix + "/direct-connections/registration"
	directNetmapPath       = Prefix + "/direct-connections/netmap"
)

// directPost sends a registration the way the engine's client does: JSON with no
// Content-Type header.
func directPost(t *testing.T, h http.Handler, ticket, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, directRegistrationPath, strings.NewReader(body))
	if ticket != "" {
		r.Header.Set(directconn.SignalingTicketHeader, ticket)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func directGetNetmap(t *testing.T, h http.Handler, ticket, version string) *httptest.ResponseRecorder {
	t.Helper()
	path := directNetmapPath
	if version != "" {
		path += "?version=" + version
	}
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if ticket != "" {
		r.Header.Set(directconn.SignalingTicketHeader, ticket)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// directRegistrationBody is a valid registration for key.
func directRegistrationBody(t *testing.T, key protocol.NodeKey, endpoints ...netip.AddrPort) string {
	t.Helper()
	if endpoints == nil {
		endpoints = []netip.AddrPort{netip.MustParseAddrPort("203.0.113.9:4000")}
	}
	body, err := json.Marshal(protocol.Registration{NodeKey: key, DiscoKey: protocol.DiscoKey{0xD1}, Endpoints: endpoints})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The enroll operation records the caller's login session in the entry: the
// session "s1" behind directLoginToken. Ending another session leaves the entry;
// ending s1 withdraws it.
func TestDirectEnrollmentRecordsTheCallersLoginSession(t *testing.T) {
	e := newDirectTestEnv(t)
	enrollment := e.mustEnroll(e.handler(), directLoginToken, "tv", directTestKey(1))

	e.coord.RevokeSession(t.Context(), 1, "s2")
	if _, _, err := e.coord.Authorize(t.Context(), enrollment.Ticket); err != nil {
		t.Fatalf("entry after another session ended: %v", err)
	}
	e.coord.RevokeSession(t.Context(), 1, "s1")
	if _, _, err := e.coord.Authorize(t.Context(), enrollment.Ticket); !errors.Is(err, directconn.ErrInvalidTicket) {
		t.Fatalf("entry after its issuing session ended: %v, want invalid", err)
	}
}

// A ticket names the login session that enrolled the entry. When another session
// of the account renews the same device and key, the older issuer's ticket gets
// 401 on registration and netmap, and the newer ticket still works.
func TestDirectSignalingRefusesAStaleIssuersTicket(t *testing.T) {
	e := newDirectTestEnv(t)
	h := e.handler()
	nodeKey := directTestKey(1)
	older := e.mustEnroll(h, directLoginToken, "tv", nodeKey)
	newer, err := e.coord.Enroll(t.Context(), directconn.EnrollRequest{UserID: 1, ProfileID: "p-owner", SessionID: "s2", DeviceID: "tv", NodeKey: nodeKey, ConnectionPath: "automatic"})
	if err != nil {
		t.Fatal(err)
	}

	requireProblem(t, directPost(t, h, older.Ticket, directRegistrationBody(t, nodeKey)), TypeInvalidToken)
	requireProblem(t, directGetNetmap(t, h, older.Ticket, ""), TypeInvalidToken)
	if rec := directPost(t, h, newer.Ticket, directRegistrationBody(t, nodeKey)); rec.Code != http.StatusNoContent {
		t.Fatalf("registration with the newer issuer's ticket = %d: %s", rec.Code, rec.Body.String())
	}
}

const (
	directCoordinationBase = Prefix + "/direct-connections"
	directSignalPath       = directCoordinationBase + "/signal"
)

// directWait polls until cond holds or the deadline passes.
func directWait(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(within); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", within, what)
		}
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // Real sockets and engines have no event to wait on.
	}
}

// directFlow serves the real registry over TLS, as a device's engine reaches it,
// and keeps the headers of every coordination request.
type directFlow struct {
	t    *testing.T
	env  *directTestEnv
	srv  *httptest.Server
	tls  *tls.Config
	mu   sync.Mutex
	h    http.Handler
	seen []http.Header
	// signals counts the signal upgrades the handler received. The API engine's
	// stream is in-process, so each one is a device's stream being opened.
	signals int
}

func newDirectFlow(t *testing.T, env *directTestEnv) *directFlow {
	t.Helper()
	f := &directFlow{t: t, env: env, h: env.handler()}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	f.tls = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return f
}

func (f *directFlow) handler() http.Handler {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h
}

func (f *directFlow) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, directCoordinationBase+"/") && !strings.HasSuffix(r.URL.Path, "/enrollment") {
		f.mu.Lock()
		f.seen = append(f.seen, r.Header.Clone())
		if r.URL.Path == directSignalPath {
			f.signals++
		}
		f.mu.Unlock()
	}
	f.handler().ServeHTTP(w, r)
}

// upgrade sends a WebSocket upgrade for the signal operation and returns the
// response; the caller closes its body. An empty protocols header offers none.
func (f *directFlow) upgrade(ticket, protocols string) *http.Response {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet, f.srv.URL+directSignalPath, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
	if protocols != "" {
		req.Header.Set("Sec-WebSocket-Protocol", protocols)
	}
	if ticket != "" {
		req.Header.Set(directconn.SignalingTicketHeader, ticket)
	}
	resp, err := f.srv.Client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp
}

// TestSignalUpgradeRefusals: every refusal of the signal operation happens
// before the upgrade, and a valid ticket upgrades with the derp subprotocol.
func TestSignalUpgradeRefusals(t *testing.T) {
	e := newDirectTestEnv(t)
	f := newDirectFlow(t, e)
	enrollment := e.mustEnroll(f.handler(), directLoginToken, "tv", directTestKey(1))
	status := func(ticket, protocols string) (int, http.Header) {
		resp := f.upgrade(ticket, protocols)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}
	if code, header := status(enrollment.Ticket, "derp"); code != http.StatusSwitchingProtocols || header.Get("Sec-WebSocket-Protocol") != "derp" {
		t.Fatalf("a valid ticket: status %d, subprotocol %q; want 101 selecting derp", code, header.Get("Sec-WebSocket-Protocol"))
	}
	if code, _ := status(enrollment.Ticket, "derp, other"); code != http.StatusSwitchingProtocols {
		t.Fatalf("derp among other subprotocols: status %d, want 101", code)
	}
	for name, tc := range map[string]struct {
		ticket, protocols string
		want              int
	}{
		"a valid ticket with no subprotocol":     {enrollment.Ticket, "", http.StatusBadRequest},
		"a valid ticket for another subprotocol": {enrollment.Ticket, "other", http.StatusBadRequest},
	} {
		if code, _ := status(tc.ticket, tc.protocols); code != tc.want {
			t.Errorf("%s: status %d, want %d", name, code, tc.want)
		}
	}
	// A plain GET with a valid ticket never upgrades.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+directSignalPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(directconn.SignalingTicketHeader, enrollment.Ticket)
	resp, err := f.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 400 || resp.StatusCode >= 500 {
		t.Errorf("a GET that is not an upgrade: status %d, want a 4xx refusal", resp.StatusCode)
	}

	// A refusal before the upgrade is a Problem Details document, as on every
	// other operation.
	answered := map[int]bool{}
	refused := func(ticket string, want ProblemType) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, directSignalPath, nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")))
		r.Header.Set("Sec-WebSocket-Protocol", "derp")
		if ticket != "" {
			r.Header.Set(directconn.SignalingTicketHeader, ticket)
		}
		rec := httptest.NewRecorder()
		f.handler().ServeHTTP(rec, r)
		requireProblem(t, rec, want)
		answered[rec.Code] = true
		return rec
	}
	refused("", TypeInvalidToken)
	refused("bad-ticket", TypeInvalidToken)
	e.host.host.Enabled = false
	refused(enrollment.Ticket, TypeCapabilityDisabled)
	e.host.host.Enabled, e.host.host.Available = true, false
	if got := refused(enrollment.Ticket, TypeDependencyUnavailable).Header().Get("Retry-After"); got != "5" {
		t.Errorf("a replica without the engine: Retry-After %q, want 5", got)
	}
	refused("bad-ticket", TypeInvalidToken) // The ticket is checked first.
	e.host.host.Available = true
	e.host.err = errors.New("settings read failed")
	refused(enrollment.Ticket, TypeInternalError)
	e.host.err = unreadSettingsError()
	if got := refused(enrollment.Ticket, TypeDependencyUnavailable).Header().Get("Retry-After"); got != "5" {
		t.Errorf("unread settings: Retry-After %q, want 5", got)
	}
	refused("bad-ticket", TypeInvalidToken) // The ticket is checked before the settings are.
	e.host.err = nil
	e.clock.Advance(directTestLease)
	refused(enrollment.Ticket, TypeInvalidToken)

	// The operation declares every status its gate answered.
	var declared map[string]any
	if op, ok := generatedDocument(t)["paths"].(map[string]any)[directSignalPath].(map[string]any)["get"].(map[string]any); ok {
		declared, _ = op["responses"].(map[string]any)
	}
	for code := range answered {
		if _, ok := declared[strconv.Itoa(code)]; !ok {
			t.Errorf("the signal operation answers %d before the upgrade but does not declare it; declared %v", code, slices.Sorted(maps.Keys(declared)))
		}
	}
}

// unreadSettingsError is the error the service's CapabilityHost returns on a
// replica that has not read the settings yet.
func unreadSettingsError() error {
	return fmt.Errorf("capability host: %w", directconn.ErrSettingsNotRead)
}

// directRevocationEvents are the events that end an entry, each driven through
// the operation the handler calls: sign-out and session deletion call
// RevokeSession for the login session "s1" that enrolled the device, device
// removal runs the real handler, and disabling an account ends all its
// sessions, which revokes the account.
func directRevocationEvents() []struct {
	name string
	run  func(t *testing.T, e *directTestEnv, h http.Handler)
} {
	return []struct {
		name string
		run  func(t *testing.T, e *directTestEnv, h http.Handler)
	}{
		{"session end", func(t *testing.T, e *directTestEnv, _ http.Handler) { e.coord.RevokeSession(t.Context(), 1, "s1") }},
		{"v2 device removal", func(t *testing.T, _ *directTestEnv, h http.Handler) {
			if rec := do(t, h, http.MethodDelete, Prefix+"/devices/tv", "", directViewer(directLoginToken)); rec.Code != http.StatusNoContent {
				t.Fatalf("forgetDevice = %d: %s", rec.Code, rec.Body.String())
			}
		}},
		{"admin account disable", func(t *testing.T, e *directTestEnv, _ http.Handler) { e.coord.RevokeAccount(t.Context(), 1) }},
	}
}

// TestDirectSignalingRevocation: after each revocation event, on a device that
// holds a region stream and on one the peer cache never held, the device's
// registration and netmap get 401 invalid_token, its signal upgrade gets 401
// before any upgrade, and a held stream closes.
func TestDirectSignalingRevocation(t *testing.T) {
	for _, event := range directRevocationEvents() {
		for _, held := range []bool{true, false} {
			name := event.name + "/absent from the cache"
			if held {
				name = event.name + "/holds a region stream"
			}
			t.Run(name, func(t *testing.T) {
				e := newDirectTestEnv(t)
				e.deps.DeviceSettings = newDirectDeviceHandler(t, e.coord)
				f := newDirectFlow(t, e)
				h := f.handler()
				priv := key.NewNode()
				var nodeKey protocol.NodeKey
				priv.Public().AppendTo(nodeKey[:0])
				enrollment := e.mustEnroll(h, directLoginToken, "tv", nodeKey)
				var closed <-chan error
				if held {
					e.register("tv", nodeKey)
					closed = f.holdStream(priv, enrollment.Ticket)
				}

				event.run(t, e, h)

				requireProblem(t, directPost(t, h, enrollment.Ticket, directRegistrationBody(t, nodeKey)), TypeInvalidToken)
				requireProblem(t, directGetNetmap(t, h, enrollment.Ticket, ""), TypeInvalidToken)
				resp := f.upgrade(enrollment.Ticket, "derp")
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("signal upgrade after the event = %d, want 401 before any upgrade", resp.StatusCode)
				}
				if held {
					select {
					case <-closed:
					case <-time.After(5 * time.Second):
						t.Fatal("the held region stream is still open after the event")
					}
				}
			})
		}
	}
}

// holdStream opens a signaling stream for the device and returns a channel that
// receives the error that ends it. It returns once the region has admitted the
// stream.
func (f *directFlow) holdStream(priv key.NodePrivate, ticket string) <-chan error {
	f.t.Helper()
	headers := func(context.Context) (http.Header, error) {
		return http.Header{directconn.SignalingTicketHeader: {ticket}}, nil
	}
	conn, err := engine.WebSocketDialer(f.tls, headers)(f.t.Context(), f.srv.URL+directSignalPath)
	if err != nil {
		f.t.Fatalf("signal upgrade: %v", err)
	}
	f.t.Cleanup(func() { _ = conn.Close() })
	client, err := derp.NewClient(priv, conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn)), f.t.Logf)
	if err != nil {
		f.t.Fatalf("derp handshake: %v", err)
	}
	if _, err := client.Recv(); err != nil {
		f.t.Fatalf("derp server info: %v", err)
	}
	closed := make(chan error, 1)
	go func() {
		for {
			if _, err := client.Recv(); err != nil {
				closed <- err
				return
			}
		}
	}()
	// A ping the region answers shows it admitted the stream.
	if err := client.SendPing([8]byte{1}); err != nil {
		f.t.Fatal(err)
	}
	directWait(f.t, "the region to admit the stream", 5*time.Second, func() bool { return f.env.coord.RegionStats().Connections == 1 })
	return closed
}
