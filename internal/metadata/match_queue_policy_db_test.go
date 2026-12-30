package metadata

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
)

// A library without a provider chain of its own asks every installed provider,
// so a title that waits in its queue must become due when one of those changes.
// The same goes for a chain that has no provider for the title's level. The
// providers of other libraries must not wake a library that has a chain.
func TestMatchQueueFingerprintFollowsFallbackProvidersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	queryInt := func(sql string, args ...any) (id int) {
		t.Helper()
		if err := tx.QueryRow(ctx, sql, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	install := func(pluginID string) int {
		t.Helper()
		id := queryInt(`INSERT INTO plugin_installations (plugin_id, version, install_path) VALUES ($1, '1.0.0', '') RETURNING id`, pluginID)
		exec(`INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id) VALUES ($1, 'metadata_provider.v1', 'main')`, id)
		return id
	}
	const insertFolder = `INSERT INTO media_folders (name, type) VALUES ($1, 'movies') RETURNING id`
	withoutChain := queryInt(insertFolder, "Fingerprint without a chain")
	withChain := queryInt(insertFolder, "Fingerprint with a chain")
	otherLevel := queryInt(insertFolder, "Fingerprint with a chain for episodes")
	flatChain := queryInt(insertFolder, "Fingerprint with a flat chain")
	exec(`DELETE FROM library_provider_chains WHERE media_folder_id = ANY($1)`, []int{withoutChain, withChain, otherLevel, flatChain})
	const insertChain = `INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, content_level, priority) VALUES ($1, $2, 'main', $3, 1)`
	chainPlugin := install("test.fingerprint.chain")
	exec(insertChain, withChain, chainPlugin, "movie")
	exec(insertChain, otherLevel, chainPlugin, "episode")
	exec(insertChain, flatChain, chainPlugin, "")

	fingerprint := func(folderID int) (sum string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT `+matchQueueInputFingerprintSQL(`'/films/a.mkv'`, `'movie'`, `$1::integer`, `''`, movieMatcherRevision), folderID).Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	free, other, chained, flat := fingerprint(withoutChain), fingerprint(otherLevel), fingerprint(withChain), fingerprint(flatChain)
	changed := func(what string) {
		t.Helper()
		if now := fingerprint(withoutChain); now == free {
			t.Errorf("%s: the library without a chain kept its fingerprint", what)
		} else {
			free = now
		}
		if now := fingerprint(otherLevel); now == other {
			t.Errorf("%s: the library with a chain for episodes only kept its fingerprint", what)
		} else {
			other = now
		}
		if fingerprint(withChain) != chained {
			t.Errorf("%s: the library with a chain got another fingerprint", what)
		}
		if fingerprint(flatChain) != flat {
			t.Errorf("%s: the library with a flat chain got another fingerprint", what)
		}
	}
	plugin := install("test.fingerprint.fallback")
	changed("plugin installed")
	exec(`UPDATE plugin_installations SET version = '1.0.1' WHERE id = $1`, plugin)
	changed("plugin updated")
	exec(`INSERT INTO plugin_runtime_configs (plugin_installation_id, config_key) VALUES ($1, 'api_key')`, plugin)
	changed("plugin configured")
	exec(`UPDATE plugin_installations SET enabled = false WHERE id = $1`, plugin)
	changed("plugin disabled")
}
