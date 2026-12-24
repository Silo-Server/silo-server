package pgfault

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// tlsReplyServer reads one TLS request, sends reply and closes the connection.
// PostgreSQL replies "N" when it has TLS off.
func tlsReplyServer(t *testing.T, reply string) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := io.ReadFull(conn, make([]byte, 8)); err == nil {
			_, _ = conn.Write([]byte(reply))
		}
	}()
	return listener.Addr().String()
}

func TestTransient(t *testing.T) {
	// A real dial against a listener that is gone, for the error pgx returns.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	_, unreachable := pgconn.Connect(t.Context(), "postgres://user@"+address+"/db?sslmode=disable")
	_, refusedTLS := pgconn.Connect(t.Context(), "postgres://user@"+tlsReplyServer(t, "N")+"/db?sslmode=require")
	_, closedInTLS := pgconn.Connect(t.Context(), "postgres://user@"+tlsReplyServer(t, "")+"/db?sslmode=require")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, canceledDial := pgconn.Connect(canceledCtx, "postgres://user@"+address+"/db?sslmode=disable")

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"server unreachable", unreachable, true},
		{"connection dropped mid-reply", io.ErrUnexpectedEOF, true},
		{"connection dropped during TLS setup", closedInTLS, true},
		{"connection already closed", pgconn.ErrConnClosed, true},
		{"write reached a demoted primary", fmt.Errorf("save: %w", &pgconn.PgError{Code: "25006"}), true},
		{"connection exception class", &pgconn.PgError{Code: "08006"}, true},

		{"caller canceled", canceledDial, false},
		{"TLS required but not offered", refusedTLS, false},
		{"TLS refused by the server", &net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}, false},
		{"constraint violation", &pgconn.PgError{Code: "23514"}, false},
		{"protocol violation", &pgconn.PgError{Code: "08P01"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Transient(tc.err); got != tc.want {
				t.Fatalf("Transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
