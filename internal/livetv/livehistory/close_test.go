package livehistory

import (
	"context"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestAnOutageLosesNoRow: a database that refuses connections, as one that is
// restarted does for half a minute, is asked again for as long as it takes.
func TestAnOutageLosesNoRow(t *testing.T) {
	config, err := pgxpool.ParseConfig("postgres://silo@127.0.0.1/silo?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{})
	config.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
		select {
		case asked <- struct{}{}:
		case <-ctx.Done():
		}
		return nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := New(pool, nil)
	r.Start(t.Context())
	r.Record(livetv.Session{ID: "a", EndReason: livetv.EndServerStopped, CreatedAt: time.Now(), EndedAt: time.Now()})
	for try := range 5 {
		select {
		case <-asked:
		case <-time.After(10 * time.Second):
			t.Fatalf("the row was given up after %d tries", try)
		}
	}
	closing, cancel := context.WithCancel(t.Context())
	cancel()
	_ = r.Close(closing)
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the recorder goes on trying after Close gave up")
	}
}

// TestCloseStopsWritingWhenItGivesUp: with a database that never answers,
// the rows queued at shutdown are not written for as long as each write's own
// timeout allows: once Close gives up, the recorder stops with it.
func TestCloseStopsWritingWhenItGivesUp(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held := make(chan net.Conn, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held <- c // accepted and never answered
		}
	}()
	t.Cleanup(func() {
		for {
			select {
			case c := <-held:
				_ = c.Close()
			default:
				return
			}
		}
	})
	pool, err := pgxpool.New(context.Background(), "postgres://silo:silo@"+ln.Addr().String()+"/silo?sslmode=disable&connect_timeout=60")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	r := New(pool, nil)
	r.Start(context.Background())
	for i := range 3 {
		r.Record(livetv.Session{ID: string(rune('a' + i)), EndReason: livetv.EndStopped, CreatedAt: time.Now(), EndedAt: time.Now()})
	}
	closing, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := r.Close(closing); err == nil {
		t.Fatal("Close finished writing to a database that never answers")
	}
	select {
	case <-r.done:
	case <-time.After(2 * time.Second):
		t.Fatal("the recorder goes on writing after Close gave up")
	}
}
