package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

// activityRows hands on each row the activity log is given.
type activityRows chan activitylog.LogEntry

func (r activityRows) Write(entry activitylog.LogEntry) { r <- entry }
func (activityRows) Close() error                       { return nil }

// peerOf is a server that forwards live TV to the owner at origin.
func peerOf(origin, ownerID, secret string) *liveCoordinator {
	c := &liveCoordinator{local: "follower", client: http.DefaultClient, secret: func() string { return secret }}
	c.owner.Store(&liveOwner{id: ownerID, peer: origin, until: time.Now().Add(time.Minute)})
	return c
}

// The owner records a request that a peer forwarded under the client address
// and the request id it had there, and believes neither from anybody whose
// signature does not cover them.
func TestTheLiveOwnerRecordsWhoAskedItsPeer(t *testing.T) {
	const client, requestID, path = "203.0.113.9", "id-on-the-follower", "/api/v2/admin/tv/sources"
	activity := make(activityRows, 1)
	var core atomic.Pointer[liveTV]
	core.Store(&liveTV{coordinator: &liveCoordinator{local: "owner", secret: func() string { return "shared" }}})
	var forwarded http.Header
	router := chi.NewRouter()
	useBaseMiddleware(router, Dependencies{ClientIPResolver: clientip.NewResolver(nil), ActivityLogWriter: activity, liveCore: &core})
	router.Post(path, func(_ http.ResponseWriter, r *http.Request) { forwarded = r.Header.Clone() })
	owner := httptest.NewServer(router)
	t.Cleanup(owner.Close)
	recorded := func(ask func()) activitylog.LogEntry {
		t.Helper()
		ask()
		select {
		case row := <-activity:
			return row
		case <-time.After(5 * time.Second):
			t.Fatal("the owner recorded nothing")
			return activitylog.LogEntry{}
		}
	}
	through := func(peer *liveCoordinator) func() {
		return func() {
			ctx := context.WithValue(clientip.SetContext(t.Context(), client), chimw.RequestIDKey, requestID)
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader("{}"))
			// What a client says of itself does not travel.
			request.Header.Set(liveClientIPHeader, "198.51.100.1")
			request.Header.Set(liveRequestIDHeader, "chosen-by-the-client")
			if ok, err := peer.forward(httptest.NewRecorder(), request); !ok || err != nil {
				t.Errorf("forward: %t, %v", ok, err)
			}
		}
	}
	if row := recorded(through(peerOf(owner.URL, "owner", "shared"))); row.ClientIP != client || row.RequestID != requestID {
		t.Fatalf("a forwarded request is recorded as %s, %s", row.ClientIP, row.RequestID)
	}
	signed := forwarded
	direct := func(change func(http.Header)) func() {
		return func() {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, owner.URL+path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{livePeerHeader, liveClientIPHeader, liveRequestIDHeader} {
				request.Header.Set(name, signed.Get(name))
			}
			change(request.Header)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
		}
	}
	for name, ask := range map[string]func(){
		"no signature":                     direct(func(h http.Header) { h.Del(livePeerHeader) }),
		"another address under the same":   direct(func(h http.Header) { h.Set(liveClientIPHeader, "198.51.100.7") }),
		"another id under the same":        direct(func(h http.Header) { h.Set(liveRequestIDHeader, "forged") }),
		"a signature for another server":   through(peerOf(owner.URL, "third", "shared")),
		"a signature under another secret": through(peerOf(owner.URL, "owner", "guessed")),
	} {
		if row := recorded(ask); row.ClientIP != "127.0.0.1" || row.RequestID == requestID || row.RequestID == "forged" || row.RequestID == "" {
			t.Errorf("%s: recorded as %s, %s; want the connection's own address and a new id", name, row.ClientIP, row.RequestID)
		}
	}
}

// A session that asks without end is told to wait, on the server it asks and
// no other, and costs no other session its requests. A made-up grant names no
// session.
func TestALiveSessionHasItsOwnBudgetOfFetches(t *testing.T) {
	// On a clock that stands still, since the budget fills again as time passes.
	synctest.Test(t, func(t *testing.T) {
		secret := func() string { return "shared" }
		limiter := ratelimit.NewMemoryLimiter()
		t.Cleanup(limiter.Close)
		grants := delivery.NewGrants(secret)
		core := &liveTV{fetchLimiter: limiter, coordinator: &liveCoordinator{local: "owner", secret: secret}}
		core.Grants = grants
		fetch := func(session string) *http.Request {
			grant, err := grants.Issue(session)
			if err != nil {
				t.Fatal(err)
			}
			return httptest.NewRequest(http.MethodGet, livetv.DeliveryPrefix+grant+"/e/1/"+livetv.MediaName, nil)
		}
		admit := func(r *http.Request) time.Duration {
			_, wait, err := core.admitFetch(r)
			if err != nil {
				t.Fatal(err)
			}
			return wait
		}
		for spent := 0; admit(fetch("greedy")) == 0; spent++ {
			if spent > liveFetchRate.Burst {
				t.Fatal("a session's requests are not limited")
			}
		}
		if admit(fetch("other")) != 0 {
			t.Error("one session spent another's budget")
		}
		hop := fetch("greedy")
		stamp := strconv.FormatInt(time.Now().Unix(), 10)
		hop.Header.Set(livePeerHeader, stamp+"."+core.coordinator.signature("owner", stamp, hop, nil))
		if admit(hop) != 0 {
			t.Error("a request counted by the peer that forwarded it was counted again")
		}
		forged := fetch("greedy")
		forged.Header.Set(livePeerHeader, stamp+".forged")
		if admit(forged) == 0 {
			t.Error("a forged hop escaped the budget")
		}
		madeUp := httptest.NewRequest(http.MethodGet, livetv.DeliveryPrefix+strings.Repeat("Q", 91)+"/"+livetv.MasterName, nil)
		if _, _, err := core.admitFetch(madeUp); err == nil {
			t.Error("a made-up grant passed")
		}
	})
}

// A stream that another server answers comes through as it is sent, outlasts what
// any other forwarded request may take, and ends with this server.
func TestAForwardedStreamLastsUntilTheServerStops(t *testing.T) {
	gone := make(chan struct{})
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(gone)
		w.Header().Set("Content-Type", livetv.ContentTypeTS)
		w.Header().Set("X-Accel-Buffering", "no")
		_, _ = w.Write([]byte("first"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(owner.Close)
	peer := peerOf(owner.URL, "owner", "shared")
	peer.done = make(chan struct{})
	here := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ok, err := peer.forward(w, r); !ok || err != nil {
			t.Errorf("forward: %t, %v", ok, err)
		}
	}))
	t.Cleanup(here.Close)
	request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, here.URL+livetv.DeliveryPrefix+"grant/"+livetv.StreamName, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	got := make([]byte, 5)
	if _, err := io.ReadFull(response.Body, got); err != nil || string(got) != "first" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("%q, %v, %v", got, response.Header, err)
	}
	close(peer.done)
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Errorf("it did not end as a whole one: %v", err)
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the owner still sends")
	}
}

// A server that was lost sends nothing more and closes nothing: the player must be
// let go to ask again.
func TestAForwardedStreamEndsWhenItsOwnerFallsSilent(t *testing.T) {
	owner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", livetv.ContentTypeTS)
		_, _ = w.Write([]byte("first"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(owner.Close)
	peer := peerOf(owner.URL, "owner", "shared")
	peer.done, peer.silence = make(chan struct{}), 50*time.Millisecond
	here := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = peer.forward(w, r) }))
	t.Cleanup(here.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, here.URL+livetv.DeliveryPrefix+"grant/"+livetv.StreamName, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if got, err := io.ReadAll(response.Body); err != nil || string(got) != "first" {
		t.Errorf("%q, %v", got, err)
	}
}
