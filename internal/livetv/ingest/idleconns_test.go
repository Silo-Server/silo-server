package ingest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// connCounter counts a test server's open connections, idle ones included:
// what a provider that counts connections against an account sees.
type connCounter struct {
	mu   sync.Mutex
	open map[net.Conn]http.ConnState
}

func countConns(srv *httptest.Server) *connCounter {
	c := &connCounter{open: map[net.Conn]http.ConnState{}}
	srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if state == http.StateClosed || state == http.StateHijacked {
			delete(c.open, conn)
			return
		}
		c.open[conn] = state
	}
	return c
}

func (c *connCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.open)
}

// settles waits for the count to reach want, as a connection closed by the
// client is seen by the server a moment later; it answers the last count.
func (c *connCounter) settles(want int) int {
	deadline := time.Now().Add(2 * time.Second)
	for c.count() != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // the server learns of a close by reading, which nothing signals
	}
	return c.count()
}

// A source's documents leave no connection open behind them: a provider
// that counts an idle connection against the account's streams is not
// charged for a refresh.
func TestDocumentsLeaveNoConnectionOpen(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,One\nhttp://h.example/1.ts\n")
	}))
	conns := countConns(srv)
	srv.Start()
	defer srv.Close()
	allow(t, srv)
	a := NewPlaylist("")
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(srv.URL + "/list")}}}
	if _, err := a.Lineup(t.Context(), livetv.SourceRef{ID: "stored", ConfigGeneration: 1}, config); err != nil {
		t.Fatal(err)
	}
	if n := conns.settles(0); n != 0 {
		t.Errorf("%d connections left open after a refresh", n)
	}
}

// A segmented channel's stream, once closed, leaves none of its segment
// connections open.
func TestAClosedSegmentedStreamLeavesNoConnectionOpen(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	conns := l.conns
	s, err := hlsAdapter(clock).Open(context.Background(), testRef, hlsConfig(), livetv.NewSecret(l.url("/live/media.m3u8")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := readMarkers(t, s, 4); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if n := conns.settles(0); n != 0 {
		t.Errorf("%d connections left open after the stream closed", n)
	}
}

// A transport stream, once closed, leaves its connection closed.
func TestAClosedStreamLeavesNoConnectionOpen(t *testing.T) {
	stream := h264Stream(400)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := w.Write(stream); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	conns := countConns(srv)
	srv.Start()
	defer srv.Close()
	allow(t, srv)
	a := NewPlaylist("")
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	s, err := a.Open(t.Context(), livetv.SourceRef{ID: "stored", ConfigGeneration: 1}, config, livetv.NewSecret(srv.URL+"/1.ts"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(s, make([]byte, 10*tsBytes))
	_ = s.Close()
	if n := conns.settles(0); n != 0 {
		t.Errorf("%d connections left open after the stream closed", n)
	}
}

// Whatever an open of a stream ends in (refused, an HTML page, a playlist
// that cannot be read, a redirect to the stream, a stream that ended by
// itself or was closed), no connection to the source is left open behind
// it: a provider that counts connections counts an idle one as a stream.
func TestAStreamLeavesNoIdleConnection(t *testing.T) {
	stream := h264Stream(400)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denied.ts":
			http.Error(w, "no", http.StatusForbidden)
		case "/page.ts":
			_, _ = io.WriteString(w, "<html><body>off the air</body></html>")
		case "/bad.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nseg.m4s\n")
		case "/portal.ts":
			http.Redirect(w, r, "/edge.ts", http.StatusFound)
		case "/short.ts":
			_, _ = w.Write(stream)
		default:
			for {
				if _, err := w.Write(stream); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}))
	conns := countConns(srv)
	srv.Start()
	defer srv.Close()
	allow(t, srv)
	a := NewPlaylist("")
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	ref := livetv.SourceRef{ID: "stored", ConfigGeneration: 1}
	for _, path := range []string{"/denied.ts", "/page.ts", "/bad.m3u8", "/portal.ts", "/short.ts"} {
		s, err := a.Open(t.Context(), ref, config, livetv.NewSecret(srv.URL+path))
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(s, 1<<20))
			_ = s.Close()
		}
		if n := conns.settles(0); n != 0 {
			t.Errorf("%s: %d connections left open", path, n)
		}
	}
}

// A stream reached through a redirect to another host keeps no connection
// to the first while it plays: a provider that counts connections counts
// the portal's idle one as a second stream.
func TestARedirectedStreamKeepsNoPortalConnection(t *testing.T) {
	stream := h264Stream(400)
	play := func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := w.Write(stream); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	var back string
	edge := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/back" {
			http.Redirect(w, r, back, http.StatusFound)
			return
		}
		play(w, r)
	}))
	edgeConns := countConns(edge)
	edge.Start()
	defer edge.Close()
	portal := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1.ts":
			http.Redirect(w, r, edge.URL+"/edge.ts", http.StatusFound)
		case "/2.ts":
			http.Redirect(w, r, edge.URL+"/back", http.StatusFound)
		default:
			play(w, r)
		}
	}))
	portalConns := countConns(portal)
	portal.Start()
	defer portal.Close()
	back = portal.URL + "/portal.ts"
	allow(t, portal, edge)
	a := NewPlaylist("")
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	for _, tt := range []struct {
		path         string
		portal, edge int
	}{{"/1.ts", 0, 1}, {"/2.ts", 1, 0}} { // the second ends where it began
		s, err := a.Open(t.Context(), livetv.SourceRef{ID: "stored", ConfigGeneration: 1}, config, livetv.NewSecret(portal.URL+tt.path))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadFull(s, make([]byte, 10*tsBytes))
		if n := portalConns.settles(tt.portal); n != tt.portal {
			t.Errorf("%s: %d connections to the portal while the stream plays, want %d", tt.path, n, tt.portal)
		}
		if n := edgeConns.settles(tt.edge); n != tt.edge {
			t.Errorf("%s: %d connections to the edge while the stream plays, want %d", tt.path, n, tt.edge)
		}
		_ = s.Close()
	}
}

// The same holds for a master playlist whose variant redirects elsewhere.
func TestARedirectedVariantKeepsNoPortalConnection(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	portal := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/variant.m3u8" {
			http.Redirect(w, r, l.url("/live/media.m3u8"), http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8\n")
	}))
	conns := countConns(portal)
	portal.Start()
	defer portal.Close()
	allow(t, portal)
	s, err := openHLSChannel(t, hlsAdapter(clock), portal.URL+"/master.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readMarkers(t, s, 2); err != nil {
		t.Fatal(err)
	}
	if n := conns.settles(0); n != 0 {
		t.Errorf("%d connections to the portal open while the channel plays", n)
	}
}
