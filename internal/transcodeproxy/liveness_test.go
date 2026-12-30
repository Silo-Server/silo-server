package transcodeproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// shortLiveness shortens the liveness timings for one test.
func shortLiveness(t *testing.T) livenessTiming {
	t.Helper()
	timing := livenessTiming{grace: 100 * time.Millisecond, probeTimeout: 200 * time.Millisecond, interval: 100 * time.Millisecond}
	liveness.Store(&timing)
	t.Cleanup(func() {
		liveness.Store(nil)
		notAnswering.Clear()
	})
	return timing
}

// frozenNode accepts connections and never answers anything, health included,
// as a stopped process does. It counts health probes.
func frozenNode(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var probes atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			probes.Add(1)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server, &probes
}

func nodeGet(t *testing.T, ctx context.Context, nodeURL string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nodeURL+"/transcode/t/segment/seg_00001.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	return DoNode(NodeClient(), req, nodeURL, "stream")
}

// boundedContext bounds a call whose node answers only once probes arrive, so a
// watch that stops probing fails the test instead of hanging it.
func boundedContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestDoNodeFailsCallToHungNode(t *testing.T) {
	timing := shortLiveness(t)
	node, _ := frozenNode(t)

	started := time.Now()
	resp, err := nodeGet(t, context.Background(), node.URL)
	took := time.Since(started)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, nodepool.ErrNodeNotAnswering) || !nodepool.IsConnectFailure(err) {
		t.Fatalf("err = %v, want ErrNodeNotAnswering counted as a connect failure", err)
	}
	if bound := timing.grace + 2*timing.probeTimeout + time.Second; took > bound {
		t.Fatalf("hung node detected after %v, want within %v", took, bound)
	}
	if _, known := notAnswering.Load(nodepool.NormalizeNodeURL(node.URL)); !known {
		t.Fatal("a node found hung is not remembered for its other calls")
	}
}

func TestDoNodeWaitsOnSlowLiveNode(t *testing.T) {
	shortLiveness(t)
	var probes atomic.Int32
	probedAlive := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			if probes.Add(1) == 3 {
				close(probedAlive)
			}
			w.WriteHeader(http.StatusServiceUnavailable) // any answer means alive
			return
		}
		// Answer only after several probes have found the node alive.
		select {
		case <-probedAlive:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "segment")
	}))
	t.Cleanup(node.Close)

	resp, err := nodeGet(t, boundedContext(t), node.URL)
	if err != nil {
		t.Fatalf("slow live node failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "segment" {
		t.Fatalf("body = %q", body)
	}
	if got := probes.Load(); got < 2 {
		t.Fatalf("probes = %d, want the node probed while the call waited", got)
	}
}

// bodyNode controls the response and health transports without real sockets.
// Closing the request context interrupts the body just as net/http does.
func bodyNode(t *testing.T, health func(context.Context) error) (*http.Client, *io.PipeWriter) {
	t.Helper()
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close() })
	previous := probeClient
	probeClient = &http.Client{Transport: livenessRoundTrip(func(req *http.Request) (*http.Response, error) {
		if err := health(req.Context()); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header)}, nil
	})}
	t.Cleanup(func() { probeClient = previous })
	client := &http.Client{Transport: livenessRoundTrip(func(req *http.Request) (*http.Response, error) {
		stop := context.AfterFunc(req.Context(), func() { _ = reader.CloseWithError(req.Context().Err()) })
		t.Cleanup(func() { stop() })
		return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
	})}
	return client, writer
}

type livenessRoundTrip func(*http.Request) (*http.Response, error)

func (f livenessRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDoNodeFailsHungBodyRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timing := shortLiveness(t)
		client, writer := bodyNode(t, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		go func() { _, _ = io.WriteString(writer, "partial") }()
		ctx, cancel := context.WithTimeout(context.Background(), timing.grace+2*timing.probeTimeout+time.Second)
		defer cancel()
		const nodeURL = "http://body-node.test"
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, nodeURL+"/segment", nil)
		resp, err := DoNode(client, req, nodeURL, "stream")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		started := time.Now()
		body, err := io.ReadAll(resp.Body)
		if string(body) != "partial" || !errors.Is(err, nodepool.ErrNodeNotAnswering) || !nodepool.IsConnectFailure(err) {
			t.Fatalf("body = %q, err = %v, want partial body and ErrNodeNotAnswering counted as a connect failure", body, err)
		}
		if took, bound := time.Since(started), timing.grace+2*timing.probeTimeout; took > bound {
			t.Fatalf("hung body detected after %v, want within %v", took, bound)
		}
		if _, known := notAnswering.Load(nodepool.NormalizeNodeURL(nodeURL)); !known {
			t.Fatal("a node with a hung body is not remembered")
		}
	})
}

// TestDoNodeKeepsCallWhenOneProbeIsLost pins the retry: a live node whose first
// probe goes unanswered (a lost packet) but answers the retry keeps its call.
func TestDoNodeKeepsCallWhenOneProbeIsLost(t *testing.T) {
	shortLiveness(t)
	var probes atomic.Int32
	retried := make(chan struct{})
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			switch probes.Add(1) {
			case 1:
				<-r.Context().Done()
				return
			case 2:
				close(retried)
			}
			_, _ = io.WriteString(w, "{}")
			return
		}
		// Answer only once the lost probe has been retried.
		select {
		case <-retried:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "segment")
	}))
	t.Cleanup(node.Close)

	resp, err := nodeGet(t, boundedContext(t), node.URL)
	if err != nil {
		t.Fatalf("live node with one lost probe failed: %v", err)
	}
	_ = resp.Body.Close()
	if got := probes.Load(); got < 2 {
		t.Fatalf("probes = %d, want the lost probe retried", got)
	}
	if _, known := notAnswering.Load(nodepool.NormalizeNodeURL(node.URL)); known {
		t.Fatal("a node that answered the retry is remembered as hung")
	}
}
