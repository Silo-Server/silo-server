package backup

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestProfileExportCarriesOnNowRowsOnlyWhenItHasSomeDB: a profile export
// leaves the On Now rows unit out when the profile has neither rows of its
// own nor choices, so a server without the unit can still import it, and
// carries it otherwise. Every other unit is in the export either way. An
// import of an export without the unit leaves the target's On Now rows as
// they are, as it leaves any unit the document does not carry; one with the
// unit replaces them, on a pool of one connection.
func TestProfileExportCarriesOnNowRowsOnlyWhenItHasSomeDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	sfx := randomHex(t, 4)
	user := testAccount(t, pool, "ptonnow-"+sfx, "h", nil, nil)
	src, dst := "onnow-src-"+sfx, "onnow-dst-"+sfx
	testProfile(t, pool, user, src, "src", true, "")
	testProfile(t, pool, user, dst, "dst", false, "")
	addRow := func(profileID, id, title string) {
		dbExec(t, pool, `INSERT INTO tv_home_rows (id, user_id, profile_id, title, source, item_limit, sort_order)
			VALUES ($1, $2, $3, $4, 'favorites', 12, 0)`, id, user, profileID, title)
	}
	titles := func(profileID string) []string {
		rows, err := pool.Query(ctx, `SELECT title FROM tv_home_rows WHERE user_id = $1 AND profile_id = $2 ORDER BY title`, user, profileID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var title string
			if err := rows.Scan(&title); err != nil {
				t.Fatal(err)
			}
			out = append(out, title)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	units := func(data []byte) []string {
		var doc struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for id := range doc.Data {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return ids
	}
	transfer := NewProfileTransfer(pool, func(context.Context) (string, error) { return "onnow-server-" + sfx, nil })
	// The profile may watch live TV and is shown its favorites.
	t.Cleanup(tv.SetHomeRowsAccess(func(context.Context, int, string) (tv.HomeRowsAccess, error) {
		return tv.HomeRowsAccess{LiveTV: true, Sees: func(tv.HomeRowSource) (bool, error) { return true, nil }}, nil
	}))
	others := slices.DeleteFunc(UserDataTypeIDs(), func(id string) bool { return id == "tv_home_rows" })
	slices.Sort(others)

	addRow(dst, "onnow-dst-row-"+sfx, "Kept "+sfx)
	empty, err := transfer.Export(ctx, ProfileImportScope{UserID: user, ProfileID: src})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "tv_home_rows") {
		t.Fatal("an export of a profile without On Now rows names the unit")
	}
	if got := units(empty); !slices.Equal(got, others) {
		t.Fatalf("units without On Now rows = %v, want every other unit %v", got, others)
	}
	res, err := transfer.Import(ctx, ProfileImportScope{UserID: user, ProfileID: dst}, empty)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(res.Data, func(d ReportData) bool { return d.Type == "tv_home_rows" }) {
		t.Fatal("an import without the unit reported On Now rows")
	}
	if got := titles(dst); !slices.Equal(got, []string{"Kept " + sfx}) {
		t.Fatalf("after an import without the unit, the target's rows = %v, want them kept", got)
	}

	addRow(src, "onnow-src-row-"+sfx, "Carried "+sfx)
	full, err := transfer.Export(ctx, ProfileImportScope{UserID: user, ProfileID: src})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := units(full), append(slices.Clone(others), "tv_home_rows"); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Fatalf("units with an On Now row = %v", got)
	}
	// What a profile is shown is asked on the pool, so an import must ask
	// before its transaction holds the pool's only connection.
	cfg := pool.Config()
	cfg.MinConns, cfg.MinIdleConns, cfg.MaxConns = 0, 0, 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	t.Cleanup(tv.SetHomeRowsAccess(func(ctx context.Context, _ int, _ string) (tv.HomeRowsAccess, error) {
		ask := func() error { _, err := one.Exec(ctx, `SELECT 1`); return err }
		return tv.HomeRowsAccess{LiveTV: true, Sees: func(tv.HomeRowSource) (bool, error) { return true, ask() }}, ask()
	}))
	bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	transfer = NewProfileTransfer(one, func(context.Context) (string, error) { return "onnow-server-" + sfx, nil })
	if _, err := transfer.Import(bounded, ProfileImportScope{UserID: user, ProfileID: dst}, full); err != nil {
		t.Fatal(err)
	}
	if got := titles(dst); !slices.Equal(got, []string{"Carried " + sfx}) {
		t.Fatalf("after an import with the unit, the target's rows = %v, want the document's", got)
	}
}
