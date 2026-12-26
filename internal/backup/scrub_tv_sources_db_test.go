package backup

import (
	"encoding/json"
	"testing"
)

// A tuner source's device id is unique. Since the backup, the live server
// may have moved a device to another source: to one whose backup row another
// source still names, or by swapping two sources' devices. The restore takes
// each source's device from the live row all the same, and a source the live
// server lacks comes back with no device and turned off.
func TestScrubMovesTunerDevicesBetweenSourcesDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	var table *secretTable
	for _, candidate := range secretTablesHandled(secretScrubbed) {
		if candidate.name == "tv_sources" {
			table = &candidate
		}
	}
	if table == nil {
		t.Fatal("tv_sources is not scrubbed")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	suffix := randomHex(t, 4)
	id := func(name string) string { return name + "-" + suffix }
	// The backup: four sources, each on its own device.
	for name, device := range map[string]string{"a": "d1", "b": "d2", "c": "d3", "d": "d4"} {
		if _, err := tx.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled, config_ciphertext, config_generation, device_id)
			VALUES ($1, 'tuner', $1, true, 'backup', 1, $2)`, id(name), device+"-"+suffix); err != nil {
			t.Fatal(err)
		}
	}
	row := func(name, device string) map[string]any {
		return map[string]any{"id": id(name), "kind": "tuner", "name": id(name), "config_ciphertext": "live", "config_generation": 2, "device_id": device + "-" + suffix}
	}
	// The live server: b was deleted and a took its device; c and d swapped.
	live, err := json.Marshal([]map[string]any{row("a", "d2"), row("c", "d4"), row("d", "d3")})
	if err != nil {
		t.Fatal(err)
	}
	var result CarriedCredentials
	if err := table.scrubInto(ctx, tx, string(live), &result); err != nil {
		t.Fatalf("the restore failed: %v", err)
	}
	for name, want := range map[string]struct {
		device, config string
		enabled        bool
	}{"a": {"d2-" + suffix, "live", true}, "b": {"", "", false}, "c": {"d4-" + suffix, "live", true}, "d": {"d3-" + suffix, "live", true}} {
		var device, config string
		var enabled bool
		if err := tx.QueryRow(ctx, `SELECT device_id, config_ciphertext, enabled FROM tv_sources WHERE id = $1`, id(name)).Scan(&device, &config, &enabled); err != nil {
			t.Fatal(err)
		}
		if device != want.device || config != want.config || enabled != want.enabled {
			t.Errorf("source %s after the restore: device %q, config %q, enabled %v; want %q, %q, %v", name, device, config, enabled, want.device, want.config, want.enabled)
		}
	}
	if len(result.Cleared) != 1 {
		t.Errorf("reported cleared %q, want the one source the live server lacks", result.Cleared)
	}
}
