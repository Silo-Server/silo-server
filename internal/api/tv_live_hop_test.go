package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Only a request another server of the installation signed, for this very
// process and within half a minute, is taken for a hop between servers. A
// hop skips the public rate limit and may end an account's live sessions, so
// anything else gets neither: the control route is not there for it, a
// public request is not handled as forwarded, and it is counted.
func TestOnlyASignedHopIsTakenForAPeers(t *testing.T) {
	const self, control = "this-process", `{"UserID":7,"Reason":"signed_out"}`
	coordinator := func(secret string) *liveCoordinator {
		return &liveCoordinator{local: self, origin: "http://self.test", secret: func() string { return secret }}
	}
	local := coordinator("installation secret")
	local.owner.Store(&liveOwner{id: self, until: time.Now().Add(time.Hour)})
	for name, tc := range map[string]struct {
		secret, owner string
		age           time.Duration
		// after changes the request once it was signed.
		after func(*http.Request)
		hop   bool
	}{
		"signed":                     {hop: true},
		"signed with another secret": {secret: "guess"},
		"signed for another process": {owner: "the process before it"},
		"signed over 30 seconds ago": {age: 31 * time.Second},
		"signed for later":           {age: -32 * time.Second},
		"another account's token":    {after: func(r *http.Request) { r.Header.Set("Authorization", "Bearer other") }},
		"another path":               {after: func(r *http.Request) { r.URL.Path += "/x" }},
		"a made-up signature":        {after: func(r *http.Request) { r.Header.Set(livePeerHeader, strconv.FormatInt(time.Now().Unix(), 10)+".AAAA") }},
		"no signature":               {after: func(r *http.Request) { r.Header.Set(livePeerHeader, strconv.FormatInt(time.Now().Unix(), 10)) }},
		"no header":                  {after: func(r *http.Request) { r.Header.Del(livePeerHeader) }},
	} {
		t.Run(name, func(t *testing.T) {
			secret, owner := "installation secret", self
			if tc.secret != "" {
				secret = tc.secret
			}
			if tc.owner != "" {
				owner = tc.owner
			}
			request := func(method, path, body string) *http.Request {
				r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer viewer")
				stamp := strconv.FormatInt(time.Now().Add(-tc.age).Unix(), 10)
				r.Header.Set(livePeerHeader, stamp+"."+coordinator(secret).signature(owner, stamp, r, []byte(body)))
				if tc.after != nil {
					tc.after(r)
				}
				return r
			}

			reached := false
			answer := httptest.NewRecorder()
			local.requireTVPeer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).
				ServeHTTP(answer, request(http.MethodPost, liveControlPath, control))
			if reached != tc.hop || (answer.Code == http.StatusNotFound) == tc.hop {
				t.Errorf("the control route: reached %t, answered %d", reached, answer.Code)
			}

			public := request(http.MethodGet, "/api/v2/tv/sessions/s1", "")
			forwarded, err := local.forward(httptest.NewRecorder(), public)
			// A request with no hop header is a viewer's own.
			wantErr := !tc.hop && public.Header.Get(livePeerHeader) != ""
			if forwarded || errors.Is(err, livetv.ErrOwnerUnreachable) != wantErr {
				t.Errorf("a public request: forwarded %t, %v", forwarded, err)
			}

			limited := 0
			local.limitIngress(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { limited++; next.ServeHTTP(w, r) })
			})(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).
				ServeHTTP(httptest.NewRecorder(), request(http.MethodGet, "/api/v2/tv/sessions/s1", ""))
			if (limited == 0) != tc.hop {
				t.Errorf("counted against the rate limit %d times", limited)
			}
		})
	}

	// The signature covers the control request's body.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, liveControlPath, strings.NewReader(control))
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	r.Header.Set(livePeerHeader, stamp+"."+local.signature(self, stamp, r, []byte(control)))
	r.Body = io.NopCloser(strings.NewReader(strings.Replace(control, "7", "8", 1)))
	answer := httptest.NewRecorder()
	local.requireTVPeer(http.NotFoundHandler()).ServeHTTP(answer, r)
	if answer.Header().Get(liveAckHeader) != "" {
		t.Error("a control request with another body was acknowledged")
	}
}
