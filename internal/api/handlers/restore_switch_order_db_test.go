package handlers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// A selective restore that turns app keys off writes through
// ApplyAdminSettingsInTx in its own transaction and sweeps key sessions. It
// must form no cycle with a plugin write that guards sign-in (installation
// row, then the settings lock). Both cases below deadlocked before their
// fixes. The sweep taking no installation row of its own
// (endKeySessionsTx) is enough for both, so this test guards that: the
// second case fails if the sweep takes rows again. The restore still takes
// every installation row before the settings lock, kept for the one order
// every path shares, not because the sweep needs them. Staged: a holder keeps
// the settings lock; the restore asks for it first, the plugin write takes
// its installation row and asks second; then the holder lets go.
//
//   - installed before the restore: with the installation rows taken after
//     the settings lock, the restore got the settings lock, its sweep waited
//     on the installation the plugin write held, and the plugin write waited
//     on the settings lock: Postgres aborted one.
//   - installed after the restore took the rows: a sweep that took the rows
//     again under the settings lock waited on the new installation the
//     plugin write held, the same cycle. The sweep takes no installation row
//     of its own (endKeySessionsTx).
func TestRestoreSwitchOffAgainstPluginWriteDB(t *testing.T) {
	for _, installedAfter := range []bool{false, true} {
		name := map[bool]string{false: "installed before the restore", true: "installed after the restore took the rows"}[installedAfter]
		t.Run(name, func(t *testing.T) { restoreSwitchOffAgainstPluginWrite(t, installedAfter) })
	}
}

func restoreSwitchOffAgainstPluginWrite(t *testing.T, installedAfter bool) {
	f := newSwitchWriteFixture(t)
	ctx := t.Context()
	h := &AdminHandler{SettingsRepo: serversettings.NewServerSettingsRepo(f.pool), pool: f.pool}
	existing, err := h.AccountsAtRisk(ctx, auth.ChangeAppKeysOff)
	if err != nil {
		t.Fatalf("reading the accounts at risk: %v", err)
	}
	if len(existing) > 0 {
		t.Skipf("%d accounts that sign in only with keys already in the database: every switch-off would be refused", len(existing))
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM server_settings WHERE key = ANY($1)`, switchSettingKeys); err != nil {
		t.Fatal(err)
	}
	var installation int
	install := func() {
		if err := f.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
			VALUES ($1, '0', '/nonexistent/'||$1, true, 'manual', 'plugin') RETURNING id`, "restore-order-"+f.suffix).Scan(&installation); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, installation)
		})
		if _, err := f.pool.Exec(ctx, `INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, 'oidc', false)`, installation); err != nil {
			t.Fatal(err)
		}
	}
	if !installedAfter {
		install()
	}
	restore := func(ctx context.Context) error {
		return pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
			_, _, err := h.ApplyAdminSettingsInTx(ctx, tx, map[string]string{config.AuthAppKeySignInSettingKey: "false"}, nil)
			return err
		})
	}
	bindings := plugins.NewRuntimeConfigStore(f.pool)
	pluginWrite := func(ctx context.Context) error {
		return bindings.UpsertAuthBinding(ctx, plugins.AuthBinding{InstallationID: installation, CapabilityID: "oidc", Enabled: false})
	}

	hold, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Rollback(context.Background()) })
	if _, err := hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, config.ServerSettingsMutationLock); err != nil {
		t.Fatal(err)
	}
	var holder uint32
	if err := hold.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	results := [2]chan error{make(chan error, 1), make(chan error, 1)}
	returned := make(chan error, 2)
	start := func(i int, run func(context.Context) error) {
		go func() {
			err := run(deadline)
			results[i] <- err
			returned <- fmt.Errorf("party %d: %w", i+1, err)
		}()
	}
	// The restore takes the installation rows there are and waits on the
	// settings lock; the plugin write then waits behind the holder or the
	// restore.
	start(0, restore)
	first := f.blockedBy(t, holder, returned)
	if installedAfter {
		install()
	}
	start(1, pluginWrite)
	f.blockedByEither(t, []uint32{holder, first}, returned)
	if err := hold.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"the restore", "the plugin write"} {
		if err := <-results[i]; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// blockedByEither waits until a backend of the fixture's pool other than
// those in holders waits on a lock one of holders holds.
func (f *switchWriteFixture) blockedByEither(t *testing.T, holders []uint32, returned <-chan error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var waiting bool
		if err := f.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = current_setting('application_name')
				AND pg_blocking_pids(pid) && $1::int[] AND NOT (pid = ANY($1::int[])))`, holders).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing waited on %v", holders)
		}
		select {
		case err := <-returned:
			t.Fatalf("a party returned before it waited: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// blockedBy waits until a backend of the fixture's pool (its
// application_name, so never another test's) waits on a lock the backend
// holder holds, and answers its pid; a party that answers on
// returned first fails the test at once with its answer.
func (f *switchWriteFixture) blockedBy(t *testing.T, holder uint32, returned <-chan error) uint32 {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var pid uint32
		err := f.pool.QueryRow(t.Context(), `SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = current_setting('application_name')
				AND $1 = ANY(pg_blocking_pids(pid)) LIMIT 1`, holder).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing waited on backend %d", holder)
		}
		select {
		case err := <-returned:
			t.Fatalf("a party returned before it waited: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
