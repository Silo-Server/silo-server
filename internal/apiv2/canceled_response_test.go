package apiv2

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// net/http cancels the request context when an HTTP/1.1 client half-closes
// its side, though that client is still reading. Its server error has to
// arrive: a handler that writes nothing gets net/http's empty 200 instead.
func TestHalfClosedClientGetsServerError(t *testing.T) {
	handlerDone := make(chan error, 1)
	srv := httptest.NewServer(observe(bufferResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // the half-close has reached the server
		handlerDone <- r.Context().Err()
		writeProblem(w, r, NewProblem(TypeInternalError, "An unexpected error occurred."))
	}))))
	t.Cleanup(srv.Close)

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "POST "+Prefix+"/libraries HTTP/1.1\r\nHost: silo\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("reading response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if ctxErr := <-handlerDone; ctxErr != context.Canceled { //nolint:errorlint // net/http cancels with the bare sentinel
		t.Fatalf("request context ended with %v, want context.Canceled", ctxErr)
	}
	if resp.StatusCode != http.StatusInternalServerError || len(body) == 0 {
		t.Fatalf("half-closed client got %s with body %q, want the 500 problem", resp.Status, body)
	}
}
