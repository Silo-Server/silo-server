package httpstream

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStalledClientReaped proves the wrapper still bounds a genuinely stalled
// connection: a client that stops reading must cause a write error within
// roughly the stall window, not never.
func TestStalledClientReaped(t *testing.T) {
	type result struct {
		err     error
		outcome StreamOutcome
	}
	handlerDone := make(chan result, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := newRollingDeadlineWriter(w, 500*time.Millisecond, 0)
		sw.WriteHeader(http.StatusOK)
		buf := make([]byte, 1<<20)
		var err error
		for i := 0; i < 256; i++ { // up to 256 MB >> any socket buffer
			if _, err = sw.Write(buf); err != nil {
				break
			}
			sw.Flush()
		}
		handlerDone <- result{err: err, outcome: sw.Outcome(r.Context())}
	}))
	srv.Config.WriteTimeout = 0 // isolate: only the rolling deadline may reap
	srv.Start()
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
	// Read just the status line, then stop reading entirely.
	if _, err := bufio.NewReader(io.LimitReader(conn, 32)).ReadString('\n'); err != nil {
		t.Fatalf("status line: %v", err)
	}

	select {
	case got := <-handlerDone:
		if got.err == nil {
			t.Fatal("handler finished 256MB into a non-reading client without error")
		}
		if got.outcome != OutcomeStalledReap {
			t.Fatalf("outcome = %q, want %q (error: %v)", got.outcome, OutcomeStalledReap, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("stalled client was never reaped by the rolling deadline")
	}
}

func TestCompletedFullResponse(t *testing.T) {
	const body = "complete segment"
	tests := []struct {
		name             string
		rangeHeader      string
		method           string
		cancelAfterWrite bool
		want             bool
	}{
		{name: "ordinary get", method: http.MethodGet, want: true},
		{name: "completed get with canceled context", method: http.MethodGet, cancelAfterWrite: true, want: true},
		{name: "open ended full range", method: http.MethodGet, rangeHeader: "bytes=0-", want: true},
		{name: "explicit full range", method: http.MethodGet, rangeHeader: "bytes=0-15", want: true},
		{name: "partial range", method: http.MethodGet, rangeHeader: "bytes=1-", want: false},
		{name: "head", method: http.MethodHead, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			sw := newRollingDeadlineWriter(rr, time.Second, 0)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			req := httptest.NewRequest(tt.method, "/segment.ts", nil).WithContext(ctx)
			req.Header.Set("Range", tt.rangeHeader)
			http.ServeContent(sw, req, "segment.ts", time.Time{}, strings.NewReader(body))
			if tt.cancelAfterWrite {
				cancel()
			}
			if got := sw.CompletedFullResponse(int64(len(body))); got != tt.want {
				t.Fatalf("CompletedFullResponse = %v, want %v (status=%d range=%q bytes=%d)",
					got, tt.want, sw.StatusCode(), rr.Header().Get("Content-Range"), sw.BytesWritten())
			}
		})
	}
}
