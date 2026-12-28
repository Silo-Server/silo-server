package backup

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// scrubInto runs in the restored database: each row takes its address and
// credentials from the live row with its key (live, a JSON array), and a
// row the live server does not have gets its credentials cleared and is
// turned off; those with any credential are reported in result.Cleared.
// Only the columns the restored schema has are written: a backup taken
// before a credential column was added has no such credential to clear.
func (t secretTable) scrubInto(ctx context.Context, tx pgx.Tx, live string, result *CarriedCredentials) error {
	s := t.scrub
	columns, err := tableColumns(ctx, tx, t.name)
	if err != nil {
		return err
	}
	has := func(col string) bool { return slices.Contains(columns, col) }
	rows := fmt.Sprintf(`json_populate_recordset(NULL::%s, $1::json) r`, t.name)
	var set, unkept []string
	for _, col := range s.fromLive {
		if !has(col) {
			// The backup can predate borrowing. A live link it cannot
			// store must not turn into a connection using its own fields.
			if _, linked := s.fromLiveRefs[col]; linked {
				unkept = append(unkept, fmt.Sprintf(`r.%s::text IN (
					SELECT x->>'%s' FROM json_array_elements($1::json) x WHERE x->>'%s' IS NOT NULL)`, s.key, s.key, col))
			}
			continue
		}
		if ref, ok := s.fromLiveRefs[col]; ok {
			table, key, _ := strings.Cut(ref, ".")
			missing := fmt.Sprintf("r.%s IS NOT NULL AND NOT EXISTS (SELECT 1 FROM %s x WHERE x.%s = r.%s)", col, table, key, col)
			set = append(set, fmt.Sprintf("%s = CASE WHEN %s THEN NULL ELSE r.%s END", col, missing, col))
			unkept = append(unkept, missing)
			continue
		}
		set = append(set, fmt.Sprintf("%s = r.%s", col, col))
	}
	if len(unkept) > 0 && s.off != "" && has(s.off) {
		missing := strings.Join(unkept, " OR ")
		limited, err := collectStrings(ctx, tx, fmt.Sprintf(`SELECT %s || ': turned off, since it borrows a connection the backup does not have'
			FROM %s t, %s WHERE t.%s = r.%s AND (%s)`, s.describe, t.name, rows, s.key, s.key, missing), live)
		if err != nil {
			return err
		}
		result.Limited = append(result.Limited, limited...)
		set = append(set, fmt.Sprintf("%s = CASE WHEN %s THEN false ELSE t.%s END", s.off, missing, s.off))
	}
	fromLive := set
	absent := fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM %s WHERE r.%s = t.%s)`, rows, s.key, s.key)
	var holds, vacate []string
	set = nil
	for _, col := range slices.Sorted(maps.Keys(s.cleared)) {
		if has(col) {
			set = append(set, fmt.Sprintf("%s = %s", col, s.cleared[col]))
			if slices.Contains(s.fromLive, col) {
				vacate = append(vacate, fmt.Sprintf("%s = %s", col, s.cleared[col]))
			}
			holds = append(holds, fmt.Sprintf("t.%s IS DISTINCT FROM %s", col, s.cleared[col]))
		}
	}
	if len(holds) > 0 {
		cleared, err := collectStrings(ctx, tx, fmt.Sprintf(`SELECT %s FROM %s t WHERE %s AND (%s)`,
			s.describe, t.name, absent, strings.Join(holds, " OR ")), live)
		if err != nil {
			return err
		}
		result.Cleared = append(result.Cleared, cleared...)
	}
	if s.off != "" && has(s.off) {
		set = append(set, s.off+" = false")
	}
	// The rows the live server lacks are cleared first, and the rows it has
	// give up what they are about to be given, before any live value is
	// written: a value under a unique index (a tuner source's device) may
	// have moved since the backup to a row that another restored row still
	// names, and the index is checked row by row.
	if len(set) > 0 {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s t SET %s WHERE %s`, t.name, strings.Join(set, ", "), absent), live); err != nil {
			return err
		}
	}
	if len(fromLive) == 0 {
		return nil
	}
	if len(vacate) > 0 {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s t SET %s FROM %s WHERE t.%s = r.%s`,
			t.name, strings.Join(vacate, ", "), rows, s.key, s.key), live); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, fmt.Sprintf(`UPDATE %s t SET %s FROM %s WHERE t.%s = r.%s`,
		t.name, strings.Join(fromLive, ", "), rows, s.key, s.key), live)
	return err
}

// tableColumns lists the written columns of table, in order.
func tableColumns(ctx context.Context, tx pgx.Tx, table string) ([]string, error) {
	return collectStrings(ctx, tx, `
		SELECT attname::text FROM pg_attribute
		WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''
		ORDER BY attnum`, table)
}
