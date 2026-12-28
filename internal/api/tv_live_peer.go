package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	livePeerHeader  = "X-Silo-TV-Hop"
	liveAckHeader   = "X-Silo-TV-Ack"
	liveControlPath = "/api/internal/tv/control"

	// A forwarded request's client address and request id, as the server
	// that took it knows them. The hop's signature covers both.
	liveClientIPHeader  = "X-Silo-TV-Client-IP"
	liveRequestIDHeader = "X-Silo-TV-Request-ID"
)

// A hop targets a specific process, even if its address has since been
// reused. Public operations still go through the owner's normal gates.
// Control requests also sign their complete payload.
func (c *liveCoordinator) signature(owner, stamp string, r *http.Request, body []byte) string {
	secret := c.secret()
	if secret == "" {
		return ""
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "silo/live-tv/peer/v1", sha256.Size)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s\n%s\n%s\n%s\n", owner, stamp, r.Method, r.URL.RequestURI())
	for _, field := range []string{"Authorization", "X-Profile-Id", "X-Profile-Token", liveClientIPHeader, liveRequestIDHeader} {
		_, _ = fmt.Fprintln(mac, r.Header.Get(field))
	}
	_, _ = mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (c *liveCoordinator) verified(r *http.Request, body []byte) bool {
	stamp, sig, ok := strings.Cut(r.Header.Get(livePeerHeader), ".")
	if !ok || sig == "" {
		return false
	}
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || time.Since(time.Unix(seconds, 0)).Abs() > 30*time.Second {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(c.signature(c.local, stamp, r, body)))
}

func (c *liveCoordinator) send(owner *liveOwner, r *http.Request, body []byte) (*http.Response, error) {
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	sig := c.signature(owner.id, stamp, r, body)
	if sig == "" {
		return nil, livetv.ErrCoordination
	}
	r.Header.Set(livePeerHeader, stamp+"."+sig)
	// A viewer supplies only the path and query. The destination must
	// be the direct origin advertised by this exact process.
	if !livePeerOrigin(owner.peer) || r.URL.Scheme+"://"+r.URL.Host != strings.TrimSuffix(owner.peer, "/") || r.URL.User != nil || r.URL.Opaque != "" {
		return nil, livetv.ErrOwnerUnreachable
	}
	response, err := c.client.Do(r) //nolint:gosec // G704: the origin is pinned above, and this client refuses redirects.
	if err != nil {
		// A transport error can include the grant or a source address.
		return nil, livetv.ErrOwnerUnreachable
	}
	return response, nil
}

// verifiedHop reports that a peer forwarded this public operation: its
// signature is good for this process, this request and now.
func (c *liveCoordinator) verifiedHop(r *http.Request) bool {
	return r.Header.Get(livePeerHeader) != "" && (strings.HasPrefix(r.URL.Path, "/api/v2/tv/") ||
		strings.HasPrefix(r.URL.Path, "/api/v2/admin/tv/")) && c.verified(r, nil)
}

// adoptLiveHop gives a request that a peer forwarded the client address and
// the request id it has on that peer, so that the access checks, the audit
// rows and the logs here name the same client and request as there. Any other
// request keeps its own, whatever headers it carries. core is the router's,
// empty until the router has built it.
func adoptLiveHop(core *atomic.Pointer[liveTV]) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if live := core.Load(); live != nil && live.coordinator != nil && live.coordinator.verifiedHop(r) {
				ctx := context.WithValue(r.Context(), chimw.RequestIDKey, r.Header.Get(liveRequestIDHeader))
				r = r.WithContext(clientip.SetContext(ctx, r.Header.Get(liveClientIPHeader)))
			}
			next.ServeHTTP(w, r)
		})
	}
}

// A public operation spends its budget on entry. Counting a verified hop
// again would charge both the caller and all viewers behind that peer's
// address. The owner still runs authentication and access checks.
func (c *liveCoordinator) limitIngress(limit func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		limited := limit(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.verifiedHop(r) {
				next.ServeHTTP(w, r)
				return
			}
			limited.ServeHTTP(w, r)
		})
	}
}

// forward returns true once the response belongs to a peer. The origin
// always comes from the lease. A hop that reached a follower is never sent
// on again. Only public TV operations declared by apiv2 reach this method.
func (c *liveCoordinator) forward(w http.ResponseWriter, r *http.Request) (bool, error) {
	o := c.lease(r.Context())
	if o == nil {
		return false, c.ownerless()
	}
	if r.Header.Get(livePeerHeader) != "" && (o.id != c.local || !c.verified(r, nil)) {
		return false, livetv.ErrOwnerUnreachable
	}
	if o.id == c.local {
		return false, nil
	}
	timeout := livetv.StartTimeout + 20*time.Second
	if strings.HasPrefix(r.URL.Path, "/api/v2/admin/") {
		// Testing a guide or source can include a bounded download.
		timeout = 6 * time.Minute
	}
	stream := strings.HasPrefix(r.URL.Path, livetv.DeliveryPrefix) && strings.HasSuffix(r.URL.Path, "/"+livetv.StreamName)
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	heard := func() {}
	if stream {
		ctx, heard, cancel = c.untilStopped(r.Context(), timeout)
	} else {
		ctx, cancel = context.WithTimeout(r.Context(), timeout)
	}
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, r.Method, o.peer, r.Body)
	if err != nil {
		return false, livetv.ErrOwnerUnreachable
	}
	out.URL.Path, out.URL.RawPath = r.URL.Path, r.URL.RawPath
	out.URL.RawQuery, out.URL.ForceQuery = r.URL.RawQuery, r.URL.ForceQuery
	out.ContentLength = r.ContentLength
	for _, header := range []string{"Authorization", "X-Profile-Id", "X-Profile-Token",
		"X-Silo-Device-Id", "X-Silo-Device-Platform", "X-Silo-Client", "X-Silo-Client-Version",
		"Accept", "Content-Type", "If-Match", "If-None-Match", "If-Range", "Range", "User-Agent"} {
		for _, value := range r.Header.Values(header) {
			out.Header.Add(header, value)
		}
	}
	out.Header.Set(liveClientIPHeader, clientip.FromContext(r.Context()))
	out.Header.Set(liveRequestIDHeader, chimw.GetReqID(r.Context()))
	response, err := c.send(o, out, nil)
	if err != nil {
		return false, err
	}
	heard()
	defer func() { _ = response.Body.Close() }()
	for _, header := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges",
		"Cache-Control", "X-Accel-Buffering", "Retry-After", "Location", "ETag", "Last-Modified", "WWW-Authenticate"} {
		if value := response.Header.Get(header); value != "" {
			w.Header().Set(header, value)
		}
	}
	// The client's socket is here. The owner's write deadline only
	// protects the connection between the two API servers.
	if strings.HasPrefix(r.URL.Path, livetv.DeliveryPrefix) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(delivery.DefaultSegmentWriteTimeout))
	}
	w.WriteHeader(response.StatusCode)
	if stream && r.Method != http.MethodHead && response.StatusCode == http.StatusOK {
		delivery.Pass(w, response.Body, heard)
		return true, nil
	}
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, response.Body); err != nil {
			// Never issue a second response or report a truncated segment
			// as complete after its headers have been sent.
			panic(http.ErrAbortHandler)
		}
	}
	return true, nil
}

// peerSilence is how long another server may send nothing of a stream before it is
// taken for lost. A source that is silent for less is dialed again, which ends the
// stream (ingest.Watchdog).
const peerSilence = 30 * time.Second

// untilStopped is the context of an answer without an end: it lasts as long as
// the request and this server do, and while the other one is heard of. Until then
// it has the timeout.
func (c *liveCoordinator) untilStopped(request context.Context, timeout time.Duration) (_ context.Context, heard, _ func()) {
	ctx, cancel := context.WithCancel(request)
	waiting := time.AfterFunc(timeout, cancel)
	go func() {
		defer waiting.Stop()
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() { waiting.Reset(cmp.Or(c.silence, peerSilence)) }, func() {
		cancel()
		waiting.Stop()
	}
}

// ownerless is the refusal of a request with no owner to go to. A fault of
// this server is named: the owner is not what is out of reach then.
func (c *liveCoordinator) ownerless() error {
	if c.fault == "" {
		return livetv.ErrCoordination
	}
	return apiv2.NewProblem(apiv2.TypeDependencyUnavailable, "This server cannot run live TV: "+c.fault+". Its log says more.").
		WithRetryAfter(int(liveLeaseTTL.Seconds()))
}

// An empty request confirms the selected owner. A user ID requests
// local counts, and a revocation includes the reason and affected scope.
type liveControl struct {
	UserID           int
	LoginSessionID   string
	ProfileID        string
	Reason           livetv.EndReason
	ExcludeSessionID string
}

type liveCounts struct {
	Streams    int
	Transcodes int
	Playback   map[string]playback.Reservation
}

func (c *liveCoordinator) control(ctx context.Context, owner *liveOwner, message liveControl) (liveCounts, error) {
	body, _ := json.Marshal(message)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(owner.peer, "/")+liveControlPath, bytes.NewReader(body))
	if err != nil {
		return liveCounts{}, livetv.ErrOwnerUnreachable
	}
	r.Header.Set("Content-Type", "application/json")
	response, err := c.send(owner, r, body)
	if err != nil {
		return liveCounts{}, err
	}
	defer func() { _ = response.Body.Close() }()
	want := c.signature(owner.id, "ack:"+r.Header.Get(livePeerHeader), r, body)
	if want == "" || !hmac.Equal([]byte(response.Header.Get(liveAckHeader)), []byte(want)) {
		return liveCounts{}, livetv.ErrOwnerUnreachable
	}
	if message.UserID == 0 || message.Reason != "" {
		if response.StatusCode != http.StatusNoContent {
			return liveCounts{}, livetv.ErrOwnerUnreachable
		}
		return liveCounts{}, nil
	}
	var counts liveCounts
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&counts) != nil {
		return liveCounts{}, livetv.ErrOwnerUnreachable
	}
	return counts, nil
}

type liveControlKey struct{}

func (c *liveCoordinator) requireTVPeer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.origin == "" || r.Header.Get(livePeerHeader) == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(liveLeaseTimeout))
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
		var m liveControl
		if err != nil || !c.verified(r, body) || json.Unmarshal(body, &m) != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(liveAckHeader, c.signature(c.local, "ack:"+r.Header.Get(livePeerHeader), r, body))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), liveControlKey{}, m)))
	})
}

func (c *liveCoordinator) serveControl(w http.ResponseWriter, r *http.Request) {
	m, ok := r.Context().Value(liveControlKey{}).(liveControl)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if m.UserID > 0 && m.Reason == "" {
		streams, transcodes, err := c.part.store.CountAccount(r.Context(), m.UserID)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		counts := liveCounts{Streams: streams, Transcodes: transcodes}
		if c.part.playback != nil {
			counts.Playback = c.part.playback.PlaybackReservations(m.UserID, m.ExcludeSessionID)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(counts); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	owner := c.current()
	if owner == nil || owner.id != c.local {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if m.UserID == 0 && m.Reason == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if m.UserID <= 0 || (m.Reason != livetv.EndSignedOut && m.Reason != livetv.EndProfileChange) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	filter := livetv.SessionFilter{UserID: m.UserID, LoginSessionID: m.LoginSessionID, ProfileID: m.ProfileID}
	if _, err := c.part.sessions.EndFor(r.Context(), filter, m.Reason); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
