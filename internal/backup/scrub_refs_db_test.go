package backup

import (
	"encoding/json"
	"strings"
	"testing"
)

// A tracker connection's choice to borrow a request server's URL and key
// comes from the live server with its own URL and key. When the live row
// borrows a request server the restore didn't bring back, the backup's choice
// was replaced: the connection borrows nothing and is turned off.
func TestScrubKeepsTheBorrowChoiceWithItsServerDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	var table *secretTable
	for _, candidate := range secretTablesHandled(secretScrubbed) {
		if candidate.name == "issue_tracker_connections" {
			table = &candidate
		}
	}
	if table == nil {
		t.Fatal("issue_tracker_connections is not scrubbed")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	suffix := randomHex(t, 4)
	restored, gone := "srv-"+suffix, "gone-"+suffix
	if _, err := tx.Exec(ctx, `INSERT INTO request_integrations (id, capability_id) VALUES ($1, 'requests')`, restored); err != nil {
		t.Fatal(err)
	}
	conns := map[string]*string{"own-" + suffix: nil, "lent-" + suffix: &restored, "back-" + suffix: &restored}
	for id, borrowed := range conns {
		if _, err := tx.Exec(ctx, `INSERT INTO issue_tracker_connections (id, name, plugin_id, capability_id, base_url, request_integration_id)
			VALUES ($1, $1, 'example.tracker', 'board', 'http://backup', $2)`, id, borrowed); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id, baseURL string, borrowed any) map[string]any {
		return map[string]any{"id": id, "base_url": baseURL, "api_key_ciphertext": "", "config_ciphertext": "",
			"secrets_url": "", "request_integration_id": borrowed}
	}
	live, err := json.Marshal([]map[string]any{
		// Borrowed since the backup, from a server the restore keeps.
		row("own-"+suffix, "", restored),
		// Borrows a server the backup doesn't have, in place of the backup's.
		row("lent-"+suffix, "", gone),
		// Uses its own address since the backup.
		row("back-"+suffix, "http://live", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	var result CarriedCredentials
	if err := table.scrubInto(ctx, tx, string(live), &result); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]struct {
		borrows string
		enabled bool
	}{"own-" + suffix: {restored, true}, "lent-" + suffix: {"", false}, "back-" + suffix: {"", true}} {
		var borrows string
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT COALESCE(request_integration_id, ''), enabled FROM issue_tracker_connections WHERE id = $1`, id).Scan(&borrows, &enabled); err != nil {
			t.Fatal(err)
		}
		if borrows != want.borrows || enabled != want.enabled {
			t.Errorf("%s after the restore: borrows %q, enabled %v; want %q, %v", id, borrows, enabled, want.borrows, want.enabled)
		}
	}
	if len(result.Limited) != 1 || !strings.Contains(result.Limited[0], "lent-"+suffix) {
		t.Errorf("reported %q, want the connection that was turned off", result.Limited)
	}
}
