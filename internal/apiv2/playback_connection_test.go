package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
)

type fakeConnectionService struct{ *fakePlaybackService }

func (fakeConnectionService) PlaybackConnection(context.Context, string, bool) (connectionstore.State, error) {
	return connectionstore.State{Connection: "remote"}, nil
}

// TestPlaybackConnectionStreamLocation: stream_location is the answer that
// picks the bitrate limit for the same request, not the connection label,
// which names where readings are kept. A tunnel that forwards from a private
// address without a header counts as local; admins rely on seeing that.
func TestPlaybackConnectionStreamLocation(t *testing.T) {
	deps, _ := catalogDeps(t)
	deps.Playback = fakeConnectionService{&fakePlaybackService{}}
	api := newTestHandler(t, deps)
	trusted, err := clientip.ParseCIDRs("10.0.0.20/32")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, peer, forwarded, provider, want string }{
		{name: "home network", peer: "192.168.1.7:4000", want: "local"},
		{name: "public address", peer: "203.0.113.7:4000", want: "remote"},
		{name: "untrusted forwarder", peer: "10.0.0.21:4000", forwarded: "203.0.113.7", want: "remote"},
		{name: "network provider", peer: "192.168.1.7:4000", provider: "tailscale", want: "remote"},
		{name: "tunnel without a forwarding header", peer: "10.0.0.21:4000", want: "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var limit int
			h := clientip.Middleware(clientip.NewResolver(trusted))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				limit = streamlocation.BitrateCap(r.Context(), 1, 2)
				api.ServeHTTP(w, r)
			}))
			r := httptest.NewRequest(http.MethodGet, Prefix+"/playback/connection", nil)
			r = r.WithContext(netaccess.WithPath(r.Context(), netaccess.Path{Provider: tc.provider}))
			r.RemoteAddr = tc.peer
			for k, v := range viewerHeaders() {
				r.Header.Set(k, v)
			}
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			var body struct {
				StreamLocation string `json:"stream_location"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("status %d (%v): %s", rec.Code, err, rec.Body)
			}
			applied := map[int]string{1: "local", 2: "remote"}[limit]
			if body.StreamLocation != tc.want || applied != tc.want {
				t.Fatalf("stream_location %q, limit applied %q, want %q", body.StreamLocation, applied, tc.want)
			}
		})
	}
}
