package pgfault

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestTransient(t *testing.T) {
	// A real dial against a listener that is gone, for the error pgx returns.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	_, unreachable := pgconn.Connect(t.Context(), "postgres://user@"+address+"/db?sslmode=disable")
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, canceledDial := pgconn.Connect(canceledCtx, "postgres://user@"+address+"/db?sslmode=disable")

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"server unreachable", unreachable, true},
		{"wait ran out", fmt.Errorf("lookup: %w", context.DeadlineExceeded), true},
		{"connection reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"connection dropped mid-reply", io.ErrUnexpectedEOF, true},
		{"connection already closed", fmt.Errorf("exec: %w", pgconn.ErrConnClosed), true},
		{"server shutting down", fmt.Errorf("save: %w", &pgconn.PgError{Code: "57P01"}), true},
		{"connection exception class", &pgconn.PgError{Code: "08006"}, true},

		{"no error", nil, false},
		{"caller canceled", canceledDial, false},
		{"constraint violation", &pgconn.PgError{Code: "23514"}, false},
		{"protocol violation", &pgconn.PgError{Code: "08P01"}, false},
		{"any other error", errors.New("invalid plan"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Transient(tc.err); got != tc.want {
				t.Fatalf("Transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
