package handlers

import (
	"fmt"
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

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

// The node counts a segment as delivered only once the client has all of it.
// The relay must not keep the client waiting for the node's answer: this node
// holds it back until the relay has returned.
func TestRelayToTranscodeNodeAcknowledgesOnlyFullDownstreamResponse(t *testing.T) {
	const (
		body       = "complete segment"
		generation = "17"
	)
	transport, ok := transcodeproxy.NodeClient().Transport.(*http.Transport)
	if !ok {
		t.Fatal("node client transport is not *http.Transport")
	}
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

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The node transport serves this scheme in memory, so synctest can
			// tell when no acknowledgement is left running. A scheme can be
			// registered only once per process.
			scheme := fmt.Sprintf("relay-ack-%d-%d", time.Now().UnixNano(), i)
			synctest.Test(t, func(t *testing.T) {
				var acknowledgements atomic.Int32
				relayed := make(chan struct{})
				transport.RegisterProtocol(scheme, relayRoundTrip(func(r *http.Request) (*http.Response, error) {
					node := httptest.NewRecorder()
					if r.Method == http.MethodPost {
						if got := r.Header.Get(transcodeproxy.GenerationHeader); got != generation {
							t.Errorf("ack generation = %q, want %q", got, generation)
						}
						acknowledgements.Add(1)
						select {
						case <-relayed:
						case <-r.Context().Done():
							t.Error("the relay waited for the acknowledgement")
						}
						node.WriteHeader(http.StatusNoContent)
						return node.Result(), nil
					}
					if r.Header.Get(transcodeproxy.RequestHeader) != "1" {
						t.Error("segment request omitted proxy marker")
					}
					if got := r.Header.Get("Range"); got != tt.rangeHeader {
						t.Errorf("forwarded Range = %q, want %q", got, tt.rangeHeader)
					}
					node.Header().Set(transcodeproxy.GenerationHeader, generation)
					http.ServeContent(node, r, "seg_00007.ts", time.Time{}, strings.NewReader(body))
					return node.Result(), nil
				}))

				handler := &PlaybackHandler{JWTSecret: "proxy-test-secret", NodeKeys: nodeauthtest.SameKey("proxy-test-secret")}
				req := withPlaybackRouteParam(
					httptest.NewRequest(http.MethodGet, "/playback/transcode/public/segment/seg_00007.ts", nil),
					"session_id",
					"public",
				)
				req.Header.Set("Range", tt.rangeHeader)
				rr := httptest.NewRecorder()
				if err := handler.relayToTranscodeNode(rr, req, scheme+"://node.test", "/transcode/remote/segment/seg_00007.ts"); err != nil {
					t.Fatalf("relay error = %v", err)
				}
				close(relayed)
				synctest.Wait()

				if rr.Code != tt.wantStatus {
					t.Fatalf("status = %d, want %d; body = %q", rr.Code, tt.wantStatus, rr.Body.String())
				}
				if got := rr.Header().Get(transcodeproxy.GenerationHeader); got != "" {
					t.Fatalf("internal generation leaked downstream: %q", got)
				}
				if got := acknowledgements.Load(); got != tt.wantAck {
					t.Fatalf("acknowledgements = %d, want %d", got, tt.wantAck)
				}
			})
		})
	}
}

type relayRoundTrip func(*http.Request) (*http.Response, error)

func (f relayRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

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

// TestRelayToTranscodeNodeRefusesAnOversizedManifest covers the two playlists
// the node's own size limit can't: one that only the stream token added here
// makes too large, and one from a node that predates the limit, which the
// relay has to hold to encode it for a client that refuses identity. Both
// answer 400, not the 502 of a failed node.
func TestRelayToTranscodeNodeRefusesAnOversizedManifest(t *testing.T) {
	const secret = "proxy-test-secret"
	token, err := streamtoken.Sign(streamtoken.Claims{SessionID: "public", MediaPath: "/" + strings.Repeat("m", 4000)}, secret, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, acceptEncoding string
		node                        http.HandlerFunc
	}{
		{name: "token makes it too large", query: "?st=" + token, node: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "#EXTM3U\n"+strings.Repeat("#EXTINF:2,\ns.ts\n", 50_000))
		}},
		{name: "node predates the limit", acceptEncoding: "br, identity;q=0", node: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "800000000")
			_, _ = io.WriteString(w, "#EXTM3U\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := httptest.NewServer(tc.node)
			defer node.Close()
			handler := &PlaybackHandler{JWTSecret: secret, NodeKeys: nodeauthtest.SameKey(secret)}
			req := withPlaybackRouteParam(httptest.NewRequest(http.MethodGet, "/playback/transcode/public/master.m3u8"+tc.query, nil), "session_id", "public")
			req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			rr := httptest.NewRecorder()
			if err := handler.relayToTranscodeNode(rr, req, node.URL, "/transcode/remote/master.m3u8"); err != nil {
				t.Fatalf("relay error = %v", err)
			}
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d with %d bytes, want 400", rr.Code, rr.Body.Len())
			}
		})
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
