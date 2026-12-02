package chapterthumbs

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Remote extraction of an SDR Dolby Vision base layer with software HDR tone
// mapping disabled schedules a software fallback locally, so the HTTP request
// timeout must include that software fallback budget too.
func TestRemoteFrameExtractorBudgetsSDRBaseLayerSoftwareFallback(t *testing.T) {
	const key = "snk1_1_chapter-key"
	var budget time.Duration
	extractor := &httpRemoteFrameExtractor{
		client: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				deadline, ok := r.Context().Deadline()
				if !ok {
					t.Fatal("request has no deadline")
				}
				budget = time.Until(deadline)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"image/jpeg"}},
					Body:       io.NopCloser(bytes.NewReader([]byte("jpeg"))),
				}, nil
			}),
		},
	}
	_, _, err := extractor.ExtractFrame(t.Context(), &nodepool.Node{URL: "http://node.invalid"}, nodeauthtest.NodeKey(key),
		RemoteExtractRequest{
			InputPath:            "/media/dv-sdr.mkv",
			SeekSeconds:          12,
			ToneMap:              true,
			ToneMapSource:        tonemap.SourceSDRBT2020,
			AllowSoftwareToneMap: false,
		})
	if err != nil {
		t.Fatalf("ExtractFrame() error = %v", err)
	}
	wantMin := extractTimeoutForAttempt(true, true) + extractTimeoutForAttempt(false, true)
	if budget < wantMin {
		t.Fatalf("request deadline budget = %s, want at least %s (hardware + software fallback)", budget, wantMin)
	}
}

// A node that answers with more than the frame limit is refused rather than
// read into memory.
func TestRemoteFrameExtractorRefusesAnOversizedFrame(t *testing.T) {
	const key = "snk1_1_chapter-key"
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(make([]byte, 64<<20+1))
	}))
	t.Cleanup(node.Close)

	data, reason, err := (&httpRemoteFrameExtractor{}).ExtractFrame(t.Context(), &nodepool.Node{URL: node.URL}, nodeauthtest.NodeKey(key),
		RemoteExtractRequest{InputPath: "/media/movie.mkv", SeekSeconds: 12})
	if err == nil || data != nil || reason != chapterThumbnailNodeUnavailableReason {
		t.Fatalf("ExtractFrame = %d bytes, %q, %v; want %q and an error", len(data), reason, err, chapterThumbnailNodeUnavailableReason)
	}
}
