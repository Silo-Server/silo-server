package backup

import (
	"fmt"
	"slices"
	"testing"
)

// TestCarrySmartRulesOnASchemaWithoutRuleFunctionsDB covers a restore that reads
// a backup older than the migration adding the SQL functions behind the
// subtitle-language and Dolby Vision rules. Evaluating an allowed smart
// collection that uses either rule must still work there; otherwise the
// account's live credentials are dropped as if its authority had grown.
func TestCarrySmartRulesOnASchemaWithoutRuleFunctionsDB(t *testing.T) {
	pool, _ := testDB(t)
	functions := []string{"jsonb_sidecar_subtitle_language_codes", "jsonb_tracks_have_dolby_vision"}
	for _, tc := range []struct{ name, rules string }{
		{"subtitle language", `{"field":"subtitle_language","op":"is","value":"te"}`},
		{"dolby vision", `{"field":"dolby_vision","op":"is","value":true}`},
		{"same file", `{"field":"subtitle_language","op":"is","value":"te"},{"field":"dolby_vision","op":"is","value":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(ctx, sql, args...); err != nil {
					t.Fatalf("exec %s: %v", sql, err)
				}
			}

			f := setupServerCollectionAuthFixture(t, ctx, tx)
			query := fmt.Sprintf(`{"library_ids":[%d],"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[%s]}]}`, f.libA, tc.rules)
			exec(`UPDATE library_collections SET query_definition = $1::jsonb WHERE id = $2`, query, f.smartID)
			exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.maskedMovie, f.libA)
			exec(`INSERT INTO media_files(content_id,media_folder_id,file_path,external_subtitles,video_tracks)
				VALUES($1,$2,$3,'[{"language":"TE"}]','[{"dolby_vision":"Profile 8.1"}]')`, f.maskedMovie, f.libA, "/"+f.prefix+".mkv")

			live, err := readAuthority(ctx, tx, []int{f.userID})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{f.smartID + ":" + f.maskedMovie}
			if kid := live[f.userID].profiles["kid"]; kid.smartEvalFailed || !slices.Equal(kid.evaluatedSmartTitles, want) {
				t.Fatalf("migrated schema evaluated %v (failed=%v), want %v", kid.evaluatedSmartTitles, kid.smartEvalFailed, want)
			}

			// Rolled back with the transaction: the schema now reads as a backup
			// taken before the functions existed.
			for _, fn := range functions {
				exec("ALTER FUNCTION public." + fn + "(jsonb) RENAME TO hidden_" + fn)
			}
			old, err := readAuthority(ctx, tx, []int{f.userID})
			if err != nil {
				t.Fatal(err)
			}
			if kid := old[f.userID].profiles["kid"]; kid.smartEvalFailed || !slices.Equal(kid.evaluatedSmartTitles, want) {
				t.Errorf("schema without the functions evaluated %v (failed=%v), want %v", kid.evaluatedSmartTitles, kid.smartEvalFailed, want)
			}

			accounts, err := readLiveAccounts(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			if err := sameAccounts(ctx, tx, accounts); err != nil {
				t.Fatal(err)
			}
			if err := carriedOwners(ctx, tx, live); err != nil {
				t.Fatal(err)
			}
			var carried bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM carried_owners WHERE id = $1)`, f.userID).Scan(&carried); err != nil {
				t.Fatal(err)
			}
			if !carried {
				t.Error("the account's live credentials were dropped")
			}
		})
	}
}
