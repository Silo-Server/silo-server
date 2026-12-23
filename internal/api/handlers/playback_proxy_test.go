package handlers

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

func TestRelayToTranscodeNodeAcknowledgesOnlyFullDownstreamResponse(t *testing.T) {
	const (
		body       = "complete segment"
		generation = "17"
	)
	tests := []struct {
		name        string
		rangeHeader string
		wantStatus  int
		wantAck     int32
	}{
		{name: "ordinary get", wantStatus: http.StatusOK, wantAck: 1},
		{name: "whole-file range", rangeHeader: "bytes=0-", wantStatus: http.StatusPartialContent, wantAck: 1},
		{name: "partial range", rangeHeader: "bytes=1-", wantStatus: http.StatusPartialContent},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var acknowledgements atomic.Int32
			seenRange := make(chan string, 1)
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					if r.Header.Get(transcodeproxy.RequestHeader) != "1" {
						t.Error("segment request omitted proxy marker")
					}
					seenRange <- r.Header.Get("Range")
					w.Header().Set(transcodeproxy.GenerationHeader, generation)
					http.ServeContent(w, r, "seg_00007.ts", time.Time{}, strings.NewReader(body))
				case http.MethodPost:
					if r.Header.Get(transcodeproxy.GenerationHeader) != generation {
						t.Errorf("ack generation = %q, want %q", r.Header.Get(transcodeproxy.GenerationHeader), generation)
					}
					acknowledgements.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
				}
			}))
			defer node.Close()

			handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
			req := withPlaybackRouteParam(
				httptest.NewRequest(http.MethodGet, "/playback/transcode/public/segment/seg_00007.ts", nil),
				"session_id",
				"public",
			)
			req.Header.Set("Range", tt.rangeHeader)
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/segment/seg_00007.ts"); err != nil {
				t.Fatalf("relay error = %v", err)
			}

			if rr.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %q", rr.Code, tt.wantStatus, rr.Body.String())
			}
			if got := <-seenRange; got != tt.rangeHeader {
				t.Fatalf("forwarded Range = %q, want %q", got, tt.rangeHeader)
			}
			if got := rr.Header().Get(transcodeproxy.GenerationHeader); got != "" {
				t.Fatalf("internal generation leaked downstream: %q", got)
			}
			waitForAcks(t, &acknowledgements, tt.wantAck)
		})
	}
}

// TestRelayToTranscodeNodeCarriesLongTitleTokenOnce pins the relay's playlist
// form: the node's playlist names no token, and the API carries the client's
// signed token once instead of on every segment URI, already on the first
// fetch of a still-growing EVENT playlist of unknown length, but only for a
// token minted for a client that negotiated hls_variable_substitution_v1.
// A request that carries the token in its path (the form plans publish) gets
// the node's playlist with no token at all: its relative URIs resolve under
// that path. Either way the length is exact and the node gets the token.
func TestRelayToTranscodeNodeCarriesLongTitleTokenOnce(t *testing.T) {
	const secret = "proxy-test-secret"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has(streamTokenParam) {
			t.Error("stream token reached the node URL")
		}
		if r.Header.Get("X-Silo-Stream-Token") == "" {
			t.Error("the node did not get the stream token it reconstructs from")
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n"+
			"#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-MAP:URI=\"segment/init.mp4\"\n"+
			"#EXTINF:2.002000,\nsegment/seg_00000.m4s\n#EXTINF:2.002000,\nsegment/seg_00001.m4s\n")
	}))
	defer node.Close()

	for _, tc := range []struct {
		name       string
		substitute bool
		inPath     bool
		want       []string
	}{
		{name: "path reference", inPath: true, want: []string{
			"#EXT-X-VERSION:7",
			`#EXT-X-MAP:URI="segment/init.mp4"`,
			"\nsegment/seg_00001.m4s\n",
		}},
		{name: "negotiated", substitute: true, want: []string{
			"#EXT-X-VERSION:8",
			`#EXT-X-DEFINE:NAME="silo_st",VALUE="`,
			`#EXT-X-MAP:URI="segment/init.mp4?st={$silo_st}"`,
			"segment/seg_00001.m4s?st={$silo_st}",
		}},
		{name: "not negotiated", want: []string{
			"#EXT-X-VERSION:7",
			`#EXT-X-MAP:URI="segment/init.mp4?st=`,
			"segment/seg_00001.m4s?st=",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token, err := streamtoken.Sign(streamtoken.Claims{SessionID: "public", HLSVariableSubstitution: tc.substitute}, secret, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			handler := &PlaybackHandler{JWTSecret: secret, NodeKeys: nodeauthtest.SameKey(secret)}
			req := withPlaybackRouteParam(
				httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8?st="+token, nil),
				"session_id",
				"public",
			)
			if tc.inPath {
				req = withPlaybackRouteParam(
					httptest.NewRequest(http.MethodGet, transcodeManifestURL("public", token, false), nil),
					"session_id",
					"public",
				)
				chi.RouteContext(req.Context()).URLParams.Add(streamTokenParam, token)
			}
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/master.m3u8"); err != nil {
				t.Fatalf("relay error = %v", err)
			}

			body := rr.Body.String()
			copies := 3 // the init segment and both media segments
			if tc.substitute {
				copies = 1
			}
			if tc.inPath {
				copies = 0
			}
			if rr.Code != http.StatusOK || strings.Count(body, token) != copies {
				t.Fatalf("status = %d, token copies = %d, want 200 with %d:\n%s", rr.Code, strings.Count(body, token), copies, body)
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Fatalf("relayed playlist missing %q:\n%s", want, body)
				}
			}
			if got := rr.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
				t.Fatalf("Content-Length = %q, want %d", got, len(body))
			}
		})
	}
}

func TestRelayToTranscodeNodeDoesNotAcknowledgeFailedDownstreamWrite(t *testing.T) {
	const body = "complete segment"
	var acknowledgements atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			acknowledgements.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(transcodeproxy.GenerationHeader, "21")
		http.ServeContent(w, r, "seg_00007.ts", time.Time{}, strings.NewReader(body))
	}))
	defer node.Close()

	handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
	req := withPlaybackRouteParam(
		httptest.NewRequest(http.MethodGet, "/playback/transcode/public/segment/seg_00007.ts", nil),
		"session_id",
		"public",
	)
	w := &failingProxyResponseWriter{header: make(http.Header), remaining: 5}
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler { //nolint:errorlint // sentinel compared by identity, as net/http does
				t.Fatalf("failed downstream transfer ended with %v, want panic(http.ErrAbortHandler)", recovered)
			}
		}()
		_ = handler.relayToTranscodeNode(w, req, node.URL, "/transcode/remote/segment/seg_00007.ts")
	}()

	waitForAcks(t, &acknowledgements, 0)
}

// A player that seeks drops the segment request it had in flight. That is not
// a server failure, so the relay must not log one, and it still answers 502
// for the HTTP/1.1 half-close case where the client is still reading.
func TestRelayToTranscodeNodeDoesNotLogAnAbandonedSegment(t *testing.T) {
	arrived := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done()
	}))
	defer node.Close()
	logs := captureDefaultLog(t)

	handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
	ctx, cancel := context.WithCancel(t.Context())
	req := withPlaybackRouteParam(
		httptest.NewRequestWithContext(ctx, http.MethodGet, "/playback/transcode/public/segment/seg_00059.ts", nil),
		"session_id",
		"public",
	)
	defer cancel()
	go func() {
		select {
		case <-arrived:
			cancel()
		case <-ctx.Done():
		}
	}()
	rr := httptest.NewRecorder()
	if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/segment/seg_00059.ts"); err != nil {
		t.Fatalf("relay error = %v, want nil (an abandoned request does not move the transcode)", err)
	}
	select {
	case <-arrived:
	default:
		t.Fatal("the relay never reached the node, so nothing was abandoned")
	}
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rr.Code)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an abandoned segment request was logged as a failure: %q", logs.String())
	}
}

type failingProxyResponseWriter struct {
	header    http.Header
	status    int
	remaining int
}

func (w *failingProxyResponseWriter) Header() http.Header { return w.header }

func (w *failingProxyResponseWriter) WriteHeader(status int) { w.status = status }

func (w *failingProxyResponseWriter) Write(p []byte) (int, error) {
	if w.remaining <= 0 {
		return 0, io.ErrClosedPipe
	}
	n := min(len(p), w.remaining)
	w.remaining -= n
	return n, io.ErrClosedPipe
}

// TestRelayToTranscodeNodeReusesNodeConnections guards the API→node relay pool.
// The relay holds a node connection while it streams a segment to the viewer,
// so many sessions on one node keep many connections in flight at once. A pool
// that keeps only two idle connections per host (http.DefaultClient) closes the
// rest after every wave and dials them again for the next segment and its ack.
func TestRelayToTranscodeNodeReusesNodeConnections(t *testing.T) {
	const (
		concurrency = 20
		waves       = 2
	)
	handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}

	t.Run("sequential", func(t *testing.T) {
		node := newConnCountingTranscodeNode(t, false)
		for range concurrency {
			relaySegment(t, handler, node)
			node.waitReturned(t, 2)
		}
		if got := node.acks.Load(); got != concurrency {
			t.Fatalf("acknowledgements = %d, want %d", got, concurrency)
		}
		t.Logf("new node connections for %d sequential segments and acks: %d", concurrency, node.dials.Load())
		if got := node.dials.Load(); got != 1 {
			t.Fatalf("new node connections = %d, want 1", got)
		}
	})

	t.Run("concurrent waves", func(t *testing.T) {
		node := newConnCountingTranscodeNode(t, true)
		for range waves {
			var wg sync.WaitGroup
			for range concurrency {
				wg.Go(func() { relaySegment(t, handler, node) })
			}
			node.releaseWave(t, concurrency)
			wg.Wait()
			node.waitReturned(t, 2*concurrency)
		}
		if got := node.acks.Load(); got != concurrency*waves {
			t.Fatalf("acknowledgements = %d, want %d", got, concurrency*waves)
		}
		t.Logf("new node connections for %d waves of %d concurrent segments and acks: %d", waves, concurrency, node.dials.Load())
		if got := node.dials.Load(); got > concurrency {
			t.Fatalf("new node connections = %d, want at most %d (one per concurrent relay)", got, concurrency)
		}
	})
}

// waitForAcks waits for the segment acknowledgements, which are sent after the
// relay has answered its client.
func waitForAcks(t *testing.T, acks *atomic.Int32, want int32) {
	t.Helper()
	// A relay has started its acknowledgement by the time it returns, so once
	// none is running, all of them have been counted, a wrongly sent one too.
	deadline := time.Now().Add(10 * time.Second)
	for (acks.Load() < want || acknowledging()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond) //nolint:forbidigo // polls what a background acknowledgement changes
	}
	if got := acks.Load(); got != want {
		t.Fatalf("acknowledgements = %d, want %d", got, want)
	}
}

// acknowledging reports whether a segment acknowledgement is still running.
func acknowledging() bool {
	stacks := make([]byte, 4<<20)
	return bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("transcodeproxy.AcknowledgeAsync"))
}

// A client's segment ends when the relay returns, so a node slow to take the
// acknowledgement must not hold the segment open.
func TestRelayToTranscodeNodeDoesNotWaitForTheAcknowledgement(t *testing.T) {
	acked, release := make(chan struct{}), make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			close(acked)
			<-release
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(transcodeproxy.GenerationHeader, "7")
		http.ServeContent(w, r, "seg_00007.ts", time.Time{}, strings.NewReader("segment bytes"))
	}))
	defer node.Close()
	defer close(release)
	handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
	req := withPlaybackRouteParam(
		httptest.NewRequest(http.MethodGet, "/playback/transcode/public/segment/seg_00007.ts", nil),
		"session_id",
		"public",
	)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		_ = handler.relayToTranscodeNode(httptest.NewRecorder(), req, node.URL, "/transcode/remote/segment/seg_00007.ts")
	}()
	select {
	case <-acked:
	case <-time.After(10 * time.Second):
		t.Fatal("the node was sent no acknowledgement")
	}
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("the relay waited for the acknowledgement")
	}
}

func relaySegment(t *testing.T, handler *PlaybackHandler, node *connCountingTranscodeNode) {
	t.Helper()
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		PutIdleConn: func(error) { node.returned <- struct{}{} },
	})
	req := withPlaybackRouteParam(
		httptest.NewRequestWithContext(ctx, http.MethodGet, "/playback/transcode/public/segment/seg_00007.ts", nil),
		"session_id",
		"public",
	)
	rr := httptest.NewRecorder()
	if err := handler.relayToTranscodeNode(rr, req, node.server.URL, "/transcode/remote/segment/seg_00007.ts"); err != nil {
		t.Errorf("relay error = %v", err)
	}
	if rr.Code != http.StatusOK {
		t.Errorf("relay status = %d, want 200", rr.Code)
	}
}

// connCountingTranscodeNode is a transcode node that counts accepted TCP
// connections. With gate set, every segment request waits until the test
// releases its wave, so a wave's requests are all in flight at once.
type connCountingTranscodeNode struct {
	server  *httptest.Server
	dials   atomic.Int32
	acks    atomic.Int32
	arrived chan struct{}
	release chan struct{}
	// returned gets a value each time the relay is done with a connection.
	returned chan struct{}
}

func newConnCountingTranscodeNode(t *testing.T, gate bool) *connCountingTranscodeNode {
	t.Helper()
	node := &connCountingTranscodeNode{returned: make(chan struct{}, 64)}
	if gate {
		node.arrived = make(chan struct{})
		node.release = make(chan struct{})
	}
	done := make(chan struct{})
	node.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			node.acks.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if gate {
			select {
			case node.arrived <- struct{}{}:
			case <-done:
				return
			}
			select {
			case <-node.release:
			case <-done:
				return
			}
		}
		w.Header().Set(transcodeproxy.GenerationHeader, "7")
		http.ServeContent(w, r, "seg_00007.ts", time.Time{}, strings.NewReader("segment bytes"))
	}))
	node.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			node.dials.Add(1)
		}
	}
	node.server.Start()
	t.Cleanup(node.server.Close)
	t.Cleanup(func() { close(done) })
	return node
}

// waitReturned waits until the relay is done with count connections: a segment
// uses one and its acknowledgement, sent after the relay has answered, another.
func (n *connCountingTranscodeNode) waitReturned(t *testing.T, count int) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for range count {
		select {
		case <-n.returned:
		case <-timeout:
			t.Fatal("the relay did not return its node connections")
		}
	}
}

// releaseWave waits until n segment requests are in flight, then lets them all
// respond.
func (n *connCountingTranscodeNode) releaseWave(t *testing.T, count int) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for range count {
		select {
		case <-n.arrived:
		case <-timeout:
			t.Fatal("segment requests did not reach the node")
		}
	}
	for range count {
		n.release <- struct{}{}
	}
}

// TestRelayToTranscodeNodeRefusesNodeRedirectsOnNativeV2: a node redirect
// relayed verbatim sends the client, and the credentials it attached for this
// server, to another origin. Routes wrapped in RefuseRelayRedirects answer 502
// instead; a 304 answers a conditional request and is still relayed.
func TestRelayToTranscodeNodeRefusesNodeRedirectsOnNativeV2(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nodeStatus int
		wantStatus int
	}{
		{"redirect", http.StatusTemporaryRedirect, http.StatusBadGateway},
		{"not modified", http.StatusNotModified, http.StatusNotModified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.nodeStatus != http.StatusNotModified {
					w.Header().Set("Location", "https://elsewhere.example/master.m3u8")
				}
				w.WriteHeader(tc.nodeStatus)
			}))
			defer node.Close()

			handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
			serve := RefuseRelayRedirects(func(w http.ResponseWriter, r *http.Request) {
				if err := handler.relayToTranscodeNode(w, r, node.URL, "/transcode/remote/master.m3u8"); err != nil {
					t.Fatalf("relay error = %v", err)
				}
			})
			req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8", nil), "session_id", "public")
			rr := httptest.NewRecorder()
			serve(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rr.Code, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusBadGateway && rr.Header().Get("Location") != "" {
				t.Fatalf("refused redirect still carries Location %q", rr.Header().Get("Location"))
			}
		})
	}
}

func decodeRelayManifestBody(t *testing.T, encoding string, body []byte) []byte {
	t.Helper()
	plain, err := httpstream.DecodeBody(encoding, body)
	if err != nil {
		t.Fatalf("decode %q body: %v", encoding, err)
	}
	return plain
}

func writeGzippedRelayError(w http.ResponseWriter, status int, msg string) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = io.WriteString(gz, msg)
	_ = gz.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// manifestRelayNode is a fake transcode node that serves its playlist with
// write, or a gzipped 503 once failing is set, and records what the last
// manifest request asked for and what it sent.
type manifestRelayNode struct {
	*httptest.Server
	playlist []byte

	mu        sync.Mutex
	accept    string
	sentEnc   string
	sentBytes int
	failing   bool
}

// longRelayPlaylist is a 120-segment VOD playlist, over the 1 KiB a node from
// before zstd and br needed before it gzipped.
func longRelayPlaylist() []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"segment/init.mp4\"\n")
	for i := range 120 {
		fmt.Fprintf(&b, "#EXTINF:2.002000,\nsegment/seg_%05d.m4s\n", i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return []byte(b.String())
}

func newManifestRelayNode(t *testing.T, write func(http.ResponseWriter, *http.Request, []byte), playlist []byte) *manifestRelayNode {
	t.Helper()
	n := &manifestRelayNode{playlist: playlist}
	n.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		n.accept = r.Header.Get("Accept-Encoding")
		failing := n.failing
		n.mu.Unlock()
		if failing {
			writeGzippedRelayError(w, http.StatusServiceUnavailable, "manifest not ready on transcode node")
			return
		}
		rec := httptest.NewRecorder()
		write(rec, r, n.playlist)
		n.mu.Lock()
		n.sentEnc, n.sentBytes = rec.Header().Get("Content-Encoding"), rec.Body.Len()
		n.mu.Unlock()
		for k, vv := range rec.Header() {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(n.Close)
	return n
}

// writeOldNodeManifest is WriteHLSManifest as a node from before zstd and br
// ran it: gzip at level 1 for a playlist of 1 KiB or more when the request
// negotiates gzip, and identity otherwise.
func writeOldNodeManifest(w http.ResponseWriter, r *http.Request, playlist []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/vnd.apple.mpegurl")
	h.Set("Cache-Control", "no-store, no-transform, max-age=0")
	h.Set("Pragma", "no-cache")
	h.Add("Vary", "Accept-Encoding")
	body := playlist
	if len(playlist) >= 1024 && httpstream.AcceptsGzip(r.Header.Values("Accept-Encoding")) {
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		_, _ = gz.Write(playlist)
		_ = gz.Close()
		h.Set("Content-Encoding", "gzip")
		body = buf.Bytes()
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (n *manifestRelayNode) last() (accept, sentEnc string, sentBytes int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.accept, n.sentEnc, n.sentBytes
}

// The relay that re-injects the stream token takes gzip from the node,
// decodes it, and encodes the rewritten playlist for the client without
// leaking the node's Content-Encoding, on a 200 or an error.
func TestRelayToTranscodeNodeRewrittenManifestCodings(t *testing.T) {
	const secret = "proxy-test-secret"
	node := newManifestRelayNode(t, playback.WriteHLSManifest, longRelayPlaylist())
	token, err := streamtoken.Sign(streamtoken.Claims{SessionID: "public", HLSVariableSubstitution: true}, secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	handler := &PlaybackHandler{JWTSecret: secret, NodeKeys: nodeauthtest.SameKey(secret)}

	for _, tc := range []struct {
		name, clientAccept, wantEnc string
	}{
		{name: "identity client", clientAccept: "identity", wantEnc: ""},
		{name: "zstd client", clientAccept: "gzip, deflate, br, zstd", wantEnc: "zstd"},
		{name: "gzip client", clientAccept: "gzip", wantEnc: "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8?st="+token, nil), "session_id", "public")
			req.Header.Set("Accept-Encoding", tc.clientAccept)
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/master.m3u8"); err != nil {
				t.Fatalf("relay error = %v", err)
			}
			gotAccept, gotNodeEnc, gotNodeBytes := node.last()
			if gotAccept != "gzip" || gotNodeEnc != "gzip" || gotNodeBytes >= len(node.playlist)/2 {
				t.Fatalf("node hop = (accept=%q, enc=%q, bytes=%d of %d), want gzip compression", gotAccept, gotNodeEnc, gotNodeBytes, len(node.playlist))
			}
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Encoding") != tc.wantEnc || rr.Header().Get("Content-Length") != strconv.Itoa(rr.Body.Len()) {
				t.Fatalf("downstream = (%d, enc=%q, cl=%q len=%d), want (200, %q)", rr.Code, rr.Header().Get("Content-Encoding"), rr.Header().Get("Content-Length"), rr.Body.Len(), tc.wantEnc)
			}
			plain := decodeRelayManifestBody(t, tc.wantEnc, rr.Body.Bytes())
			if !strings.Contains(string(plain), token) || !strings.Contains(string(plain), "segment/seg_00119.m4s?st={$silo_st}") {
				t.Fatalf("rewritten manifest missing expected token/segment:\n%s", string(plain[:min(len(plain), 400)]))
			}
		})
	}

	t.Run("decompressed non-200 error does not leak Content-Encoding", func(t *testing.T) {
		node.mu.Lock()
		node.failing = true
		node.mu.Unlock()
		req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8?st="+token, nil), "session_id", "public")
		rr := httptest.NewRecorder()
		if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/master.m3u8"); err != nil {
			t.Fatalf("relay error = %v", err)
		}
		if rr.Code != http.StatusServiceUnavailable || rr.Header().Get("Content-Encoding") != "" || rr.Body.String() != "manifest not ready on transcode node" {
			t.Fatalf("non-200 = (%d, enc=%q, body=%q)", rr.Code, rr.Header().Get("Content-Encoding"), rr.Body.String())
		}
	})
}

// The pass-through relay asks the node only for codings the client accepts
// and forwards the node's bytes and length unchanged.
func TestRelayToTranscodeNodePassThroughManifestCodings(t *testing.T) {
	const secret = "proxy-test-secret"
	node := newManifestRelayNode(t, playback.WriteHLSManifest, longRelayPlaylist())
	handler := &PlaybackHandler{JWTSecret: secret, NodeKeys: nodeauthtest.SameKey(secret)}

	for _, tc := range []struct {
		name, clientAccept, wantNodeAccept, wantEnc string
	}{
		{name: "br-only client", clientAccept: "br", wantNodeAccept: "br", wantEnc: "br"},
		{name: "client refusing gzip", clientAccept: "gzip;q=0, zstd", wantNodeAccept: "zstd", wantEnc: "zstd"},
		{name: "client accepting nothing offered", clientAccept: "deflate", wantNodeAccept: "identity", wantEnc: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8", nil), "session_id", "public")
			req.Header.Set("Accept-Encoding", tc.clientAccept)
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/master.m3u8"); err != nil {
				t.Fatalf("relay error = %v", err)
			}
			gotAccept, gotNodeEnc, gotNodeBytes := node.last()
			if gotAccept != tc.wantNodeAccept {
				t.Fatalf("node saw Accept-Encoding %q, want %q", gotAccept, tc.wantNodeAccept)
			}
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Encoding") != tc.wantEnc || gotNodeEnc != tc.wantEnc {
				t.Fatalf("downstream = (%d, enc=%q), node enc=%q, want (200, %q)", rr.Code, rr.Header().Get("Content-Encoding"), gotNodeEnc, tc.wantEnc)
			}
			if rr.Body.Len() != gotNodeBytes || rr.Header().Get("Content-Length") != strconv.Itoa(gotNodeBytes) {
				t.Fatalf("downstream body %d bytes, Content-Length %q; node sent %d", rr.Body.Len(), rr.Header().Get("Content-Length"), gotNodeBytes)
			}
		})
	}
}

// Behind a node from before zstd and br, both relay paths answer in a coding
// the client accepts. The pass-through relay encodes the node's identity
// answer again for a client that refuses identity, sends identity when the
// client accepts nothing it produces, and forwards a gzip answer the client
// accepts unchanged; the rewriting relay always encodes for the client.
func TestRelayToTranscodeNodeManifestFromOldNode(t *testing.T) {
	const secret = "proxy-test-secret"
	long := newManifestRelayNode(t, writeOldNodeManifest, longRelayPlaylist())
	short := newManifestRelayNode(t, writeOldNodeManifest, []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=5000000,CODECS=\"avc1.640028,mp4a.40.2\"\nstream.m3u8\n"))
	token, err := streamtoken.Sign(streamtoken.Claims{SessionID: "public"}, secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	handler := &PlaybackHandler{JWTSecret: secret, NodeKeys: nodeauthtest.SameKey(secret)}

	for _, tc := range []struct {
		name                 string
		node                 *manifestRelayNode
		query, clientAccept  string
		wantNodeEnc, wantEnc string
	}{
		{name: "pass-through, br without identity", node: long, clientAccept: "br, identity;q=0", wantNodeEnc: "", wantEnc: "br"},
		{name: "pass-through, short playlist, gzip without identity", node: short, clientAccept: "gzip, identity;q=0", wantNodeEnc: "", wantEnc: "gzip"},
		{name: "pass-through, gzip client", node: long, clientAccept: "gzip, identity;q=0", wantNodeEnc: "gzip", wantEnc: "gzip"},
		{name: "pass-through, nothing offered", node: long, clientAccept: "deflate, identity;q=0", wantNodeEnc: "", wantEnc: ""},
		{name: "rewritten, br without identity", node: long, query: "?st=" + token, clientAccept: "br, identity;q=0", wantNodeEnc: "gzip", wantEnc: "br"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8"+tc.query, nil), "session_id", "public")
			req.Header.Set("Accept-Encoding", tc.clientAccept)
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, tc.node.URL, "/transcode/remote/master.m3u8"); err != nil {
				t.Fatalf("relay error = %v", err)
			}
			if _, gotNodeEnc, _ := tc.node.last(); gotNodeEnc != tc.wantNodeEnc {
				t.Fatalf("node sent Content-Encoding %q, want %q", gotNodeEnc, tc.wantNodeEnc)
			}
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Encoding") != tc.wantEnc || rr.Header().Get("Content-Length") != strconv.Itoa(rr.Body.Len()) {
				t.Fatalf("downstream = (%d, enc=%q, cl=%q len=%d), want (200, %q)", rr.Code, rr.Header().Get("Content-Encoding"), rr.Header().Get("Content-Length"), rr.Body.Len(), tc.wantEnc)
			}
			plain := decodeRelayManifestBody(t, tc.wantEnc, rr.Body.Bytes())
			if tc.query == "" && !bytes.Equal(plain, tc.node.playlist) {
				t.Fatalf("relayed playlist differs from the node's:\n%s", plain[:min(len(plain), 400)])
			}
			if tc.query != "" && !strings.Contains(string(plain), "segment/seg_00119.m4s?st="+token) {
				t.Fatalf("rewritten playlist missing the stream token:\n%s", plain[:min(len(plain), 400)])
			}
		})
	}
}
