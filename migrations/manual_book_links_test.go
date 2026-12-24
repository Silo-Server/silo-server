package migrations

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// What an admin linked by hand before the update stays one book, and what they
// kept apart or unlinked stays apart. Links that Silo made itself carry over
// nothing.
func TestManualBookLinksBecomeConfirmedPostgres(t *testing.T) {
	conn := migratedContentIDFamilyConn(t)
	migration, err := FS.ReadFile("sql/20261224044759_confirm_manual_book_links.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	for _, sql := range []string{
		`DELETE FROM literary_work_match_decisions`,
		`DELETE FROM literary_work_items`,
		`INSERT INTO media_items (content_id, type, title)
			SELECT id, 'audiobook', id FROM unnest('{a1,a2,a3,b1,b2,b3,b4,c1,c2,d1,d2,e1,e2}'::text[]) id`,
		`INSERT INTO literary_works (work_id, canonical_title, sort_title, normalized_title, primary_author_key) SELECT w, w, w, w, w FROM unnest('{a,b,c,d}'::text[]) w`,
		// a: three linked by hand. b: two added by hand to two automatic ones.
		// c: automatic. d: by hand, but an admin also said they differ.
		`INSERT INTO literary_work_items (work_id, content_id, format_type, link_source, created_at)
			SELECT left(id, 1), id, 'audiobook', source, '2020-01-01'::timestamptz + age * interval '1 day'
			FROM (VALUES ('a1', 'manual', 1), ('a2', 'manual', 2), ('a3', 'manual', 3),
				('b1', 'metadata_match', 2), ('b2', 'external_id', 1), ('b3', 'manual', 3), ('b4', 'manual', 4),
				('c1', 'metadata_match', 1), ('c2', 'metadata_match', 2), ('d1', 'manual', 1), ('d2', 'manual', 2)) v(id, source, age)`,
		// a1 and a2 were confirmed. e1 and e2 were too, and unlinked later.
		`INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision)
			VALUES ('a2', 'a1', 'confirmed'), ('d2', 'd1', 'ignored'), ('e1', 'e2', 'confirmed')`,
		up,
	} {
		if _, err := tx.Exec(t.Context(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	rows, err := tx.Query(t.Context(), `SELECT source_content_id || ' ' || target_content_id || ' ' || decision
		FROM literary_work_match_decisions ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a1 a3 confirmed", "a2 a1 confirmed", "b2 b3 confirmed", "b2 b4 confirmed", "b3 b4 confirmed", "d2 d1 ignored"}; !slices.Equal(got, want) {
		t.Fatalf("decisions = %q, want %q", got, want)
	}
}
