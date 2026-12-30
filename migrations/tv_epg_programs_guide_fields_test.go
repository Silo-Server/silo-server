package migrations

import (
	"strings"
	"testing"
)

const tvEPGProgramsGuideFieldsMigration = "20261209005953_add_tv_epg_programs_guide_fields"

// The guide fields' year check is added NOT VALID, so adding it scans no
// row under the table's ACCESS EXCLUSIVE lock, and is validated by a
// statement of its own, under a lock that lets guide reads and writes go
// on. Up and Down each run again after an interruption.
func TestTVEPGProgramsGuideFieldsCheckIsValidatedApartPostgres(t *testing.T) {
	tx, schema := adminMigrationFixture(t)
	// The table as it was before the migration.
	migrationExec(t, tx, `
CREATE TABLE tv_epg_programs (LIKE public.tv_epg_programs INCLUDING ALL);
ALTER TABLE tv_epg_programs
    DROP CONSTRAINT IF EXISTS tv_epg_programs_release_year_check,
    DROP COLUMN IF EXISTS icon_ciphertext, DROP COLUMN IF EXISTS external_ids, DROP COLUMN IF EXISTS language,
    DROP COLUMN IF EXISTS credits, DROP COLUMN IF EXISTS star_rating, DROP COLUMN IF EXISTS previously_shown,
    DROP COLUMN IF EXISTS is_premiere, DROP COLUMN IF EXISTS release_year;`)
	validated := func() (bool, bool) {
		t.Helper()
		var exists, ok bool
		if err := tx.QueryRow(t.Context(), `
SELECT count(*) > 0, coalesce(bool_and(convalidated), false) FROM pg_constraint
WHERE conrelid = 'tv_epg_programs'::regclass AND conname = 'tv_epg_programs_release_year_check'`).Scan(&exists, &ok); err != nil {
			t.Fatal(err)
		}
		return exists, ok
	}
	up := adminMigrationSQL(t, tvEPGProgramsGuideFieldsMigration, schema, false)
	var validate []string
	for _, statement := range strings.Split(up, ";\n") {
		if strings.Contains(statement, "VALIDATE CONSTRAINT") {
			validate = append(validate, statement)
			continue
		}
		migrationExec(t, tx, statement)
	}
	if exists, ok := validated(); !exists || ok {
		t.Fatalf("after the statements that add it, the year check exists %v and is validated %v; want it added NOT VALID", exists, ok)
	}
	if len(validate) == 0 {
		t.Fatal("the migration has no VALIDATE CONSTRAINT statement")
	}
	for _, statement := range validate {
		migrationExec(t, tx, statement)
	}
	if exists, ok := validated(); !exists || !ok {
		t.Fatalf("after VALIDATE the year check exists %v and is validated %v", exists, ok)
	}

	// Run again, as after an interruption, then down twice and up again.
	migrationExec(t, tx, up)
	down := adminMigrationSQL(t, tvEPGProgramsGuideFieldsMigration, schema, true)
	migrationExec(t, tx, down)
	migrationExec(t, tx, down)
	migrationExec(t, tx, up)
	if exists, ok := validated(); !exists || !ok {
		t.Fatalf("after down and up the year check exists %v and is validated %v", exists, ok)
	}
}
