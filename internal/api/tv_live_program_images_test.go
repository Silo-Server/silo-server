package api

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/config"
)

// Program images need the server's cipher, to read the addresses the
// publisher sealed: without it they are off, and the log says why once.
func TestProgramImagesWithoutTheCipherSayTheyAreOff(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	// Never connected: a pool connects on first use.
	pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = "secret"
	core := &liveTV{}
	if err := buildLiveTVProgramImages(Dependencies{DB: pool, Config: cfg}, core); err != nil {
		t.Fatal(err)
	}
	if core.programImages != nil {
		t.Fatal("program images were built without the cipher")
	}
	if !strings.Contains(logs.String(), "TV program images are off") {
		t.Errorf("no line says program images are off: %q", logs.String())
	}
}
