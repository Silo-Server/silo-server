package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
)

// TestMain drops the template database the backup command tests copy.
func TestMain(m *testing.M) { backuptest.Main(m) }

// Frontends serve catalog requests but never migrate the database. Use a
// private copy so hiding a function cannot affect other tests, and start a
// child process because startup failures exit the process.
func TestFrontendRequiresRuleFunctionsDB(t *testing.T) {
	if os.Getenv("SILO_TEST_FRONTEND_START") == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	pool, dsn := backuptest.Database(t)
	for _, fn := range []string{"jsonb_sidecar_subtitle_language_codes", "jsonb_tracks_have_dolby_vision"} {
		t.Run(fn, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if _, err := pool.Exec(ctx, "ALTER FUNCTION public."+fn+"(jsonb) RENAME TO hidden_rule"); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFrontendRequiresRuleFunctionsDB$")
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"SILO_TEST_FRONTEND_START=1", "MODE=frontend", "PORT=0",
				"DATABASE_URL=" + dsn, "SECRET_KEY=frontend-startup-test-key-0123456789"}
			output, err := cmd.CombinedOutput()
			if _, restoreErr := pool.Exec(t.Context(), "ALTER FUNCTION public.hidden_rule(jsonb) RENAME TO "+fn); restoreErr != nil {
				t.Fatal(restoreErr)
			}
			if err == nil || ctx.Err() != nil || !strings.Contains(string(output), fn) {
				t.Fatalf("frontend did not reject missing %s at startup (exit %v, context %v)", fn, err, ctx.Err())
			}
		})
	}
}
