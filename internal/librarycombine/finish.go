package librarycombine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
)

// errMoreToMove: something was still added to the source meanwhile.
var errMoreToMove = errors.New("the library that goes still holds something")

// finish moves the folders and everything on the pages, and deletes the source,
// in one transaction. Until it commits, the source is a whole library.
func (r *run) finish(ctx context.Context) error {
	r.report(r.total, r.total, "Moving folders, rows and collections")
	for range 10 {
		err := r.tx(ctx, r.finishTx)
		if !errors.Is(err, errMoreToMove) {
			return err
		}
		if err := r.moveBooks(ctx); err != nil {
			return err
		}
		if err := r.moveTheRest(ctx); err != nil {
			return err
		}
	}
	return errMoreToMove
}

func (r *run) finishTx(ctx context.Context, tx pgx.Tx) error {
	if err := scanqueue.HoldClaimsTx(ctx, tx); err != nil {
		return err
	}
	if err := lockPages(ctx, tx); err != nil {
		return err
	}
	// From here on nothing can be added to the source.
	if _, err := catalog.LockFolderForUpdateTx(ctx, tx, r.source, nil); err != nil {
		return err
	}
	var more bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_files WHERE media_folder_id = $1)
		    OR EXISTS (SELECT 1 FROM `+catalog.LibraryMembershipsWithHidden+` held WHERE held.media_folder_id = $1)`, r.source).Scan(&more); err != nil {
		return fmt.Errorf("checking for books that were added: %w", err)
	}
	if more {
		return errMoreToMove
	}
	for _, ref := range references {
		if ref.how != moved {
			continue
		}
		if n, err := ref.moveRows(ctx, tx, r.source, r.target, rowBatch, nil); err != nil {
			return err
		} else if n == rowBatch {
			return errMoreToMove
		}
		if err := ref.dropRows(ctx, tx, r.source); err != nil {
			return err
		}
	}
	if err := r.renameInDefinitions(ctx, tx); err != nil {
		return err
	}
	for _, step := range []struct{ what, sql string }{
		{"folders", `UPDATE media_folder_paths SET media_folder_id = $2 WHERE media_folder_id = $1`},
		// Of two waiting scans of the same thing, one is enough.
		{"waiting scans", `DELETE FROM scan_runs s WHERE s.media_folder_id = $1 AND s.status = 'accepted' AND EXISTS (
			SELECT 1 FROM scan_runs t WHERE t.media_folder_id = $2 AND t.mode = s.mode AND t.path = s.path AND t.status = 'accepted')`},
		{"scans", `UPDATE scan_runs SET media_folder_id = $2 WHERE media_folder_id = $1`},
		{"listening sessions", `UPDATE abs_playback_sessions SET library_id = $2::int::text WHERE library_id = $1::int::text AND closed_at IS NULL`},
		{"waiting jobs", `UPDATE admin_jobs SET request_payload = request_payload || (
				SELECT jsonb_object_agg(key, $2::int) FROM jsonb_each_text(request_payload) WHERE key IN ('library_id', 'scan_folder_id') AND value = $1::int::text)
			WHERE status = 'queued' AND $1::int::text IN (request_payload->>'library_id', request_payload->>'scan_folder_id')`},
	} {
		if _, err := tx.Exec(ctx, step.sql, r.source, r.target); err != nil {
			return fmt.Errorf("moving %s: %w", step.what, err)
		}
	}
	// The guards end with the combine. A trigger takes the source out of the
	// access lists, which all have the target too.
	if _, err := tx.Exec(ctx, `UPDATE library_combines SET finished_at = now() WHERE id = $1`, r.id); err != nil {
		return fmt.Errorf("recording the end: %w", err)
	}
	// Another trigger queues the picture for removal.
	if _, err := tx.Exec(ctx, `UPDATE media_folders SET poster_path = '' WHERE id = $1 AND poster_path <> ''`, r.source); err != nil {
		return fmt.Errorf("removing the poster of library %d: %w", r.source, err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, r.source); err != nil {
		return fmt.Errorf("removing library %d: %w", r.source, err)
	}
	return nil
}

// lockPages keeps writers of rows and collections out from reading a rule to
// writing it back. An edit in between would be lost. The writers take these
// tables before the library too.
func lockPages(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `LOCK TABLE library_collections, library_collection_groups, library_collection_libraries, page_sections IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("locking pages: %w", err)
	}
	return nil
}

// renameInDefinitions moves the source's collections, rows and choices, and puts
// the target in its place wherever they name it.
func (r *run) renameInDefinitions(ctx context.Context, tx pgx.Tx) error {
	for _, step := range []func(context.Context, pgx.Tx) error{lockPages, r.finishCollections, r.finishRows, r.choices} {
		if err := step(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) finishCollections(ctx context.Context, tx pgx.Tx) error {
	changes, err := r.m.planCollections(ctx, tx)
	if err != nil {
		return err
	}
	maps.Copy(r.m.collections, changes.twins)
	if _, err := tx.Exec(ctx, `DELETE FROM library_collections WHERE id = ANY($1::text[])`, slices.Collect(maps.Keys(changes.twins))); err != nil {
		return fmt.Errorf("removing collections that both libraries had: %w", err)
	}
	for _, c := range changes.queries {
		// The new generation makes the next count find the collection's books again.
		if _, err := tx.Exec(ctx, `
			UPDATE library_collections SET query_definition = $2, smart_rule_generation = smart_rule_generation + 1 WHERE id = $1`, c.id, c.config); err != nil {
			return fmt.Errorf("updating the rules of collection %s: %w", c.id, err)
		}
	}
	for _, c := range changes.sources {
		if _, err := tx.Exec(ctx, `UPDATE library_collections SET source_config = $2 WHERE id = $1`, c.id, c.config); err != nil {
			return fmt.Errorf("updating the source of collection %s: %w", c.id, err)
		}
	}
	for id, key := range changes.keys {
		if _, err := tx.Exec(ctx, `UPDATE library_collections SET management_key = $2 WHERE id = $1`, id, key); err != nil {
			return fmt.Errorf("updating the key of collection %s: %w", id, err)
		}
	}
	if err := r.moveGroups(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id, slug FROM library_collections WHERE library_id = $1 ORDER BY id`, r.source)
	if err != nil {
		return fmt.Errorf("reading the collections to move: %w", err)
	}
	type collection struct{ ID, Slug string }
	collections, err := pgx.CollectRows(rows, pgx.RowToStructByPos[collection])
	if err != nil {
		return fmt.Errorf("reading the collections to move: %w", err)
	}
	for _, c := range collections {
		if err := catalog.MoveCollectionToLibraryTx(ctx, tx, c.ID, c.Slug, r.target); err != nil {
			return fmt.Errorf("moving collection %s: %w", c.ID, err)
		}
	}
	return nil
}

// moveGroups shows the source's collections in the target, after the target's
// own and in the groups they were in. A group that the target has too, by its
// name or because there is only one of its kind, takes them in.
func (r *run) moveGroups(ctx context.Context, tx pgx.Tx) error {
	// A row names its group and that group's library, so the rows go first and
	// come back.
	rows, err := tx.Query(ctx, `
		WITH gone AS (DELETE FROM library_collection_libraries WHERE library_id = $1 RETURNING collection_id, group_id, sort_order, created_at)
		SELECT to_jsonb(gone) FROM gone`, r.source)
	if err != nil {
		return fmt.Errorf("reading the collections of the library: %w", err)
	}
	shown, err := pgx.CollectRows(rows, pgx.RowTo[map[string]any])
	if err != nil {
		return fmt.Errorf("reading the collections of the library: %w", err)
	}
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err = tx.Query(ctx, `
		SELECT s.id, t.id FROM library_collection_groups s JOIN library_collection_groups t ON t.library_id = $2
		 AND (t.slug = s.slug OR t.label = s.label OR t.kind = s.kind AND t.kind = 'user_collections')
		WHERE s.library_id = $1 ORDER BY t.kind = s.kind`, r.source, r.target)
	if err != nil {
		return fmt.Errorf("comparing collection groups: %w", err)
	}
	twins := make(map[string]string)
	var from, to string
	if _, err := pgx.ForEachRow(rows, []any{&from, &to}, func() error { twins[from] = to; return nil }); err != nil {
		return fmt.Errorf("comparing collection groups: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE library_collection_groups SET library_id = $2,
			sort_order = sort_order + 1 + (SELECT COALESCE(max(sort_order), -1) FROM library_collection_groups WHERE library_id = $2)
		WHERE library_id = $1 AND id <> ALL(COALESCE($3::text[], '{}'))`, r.source, r.target, slices.Collect(maps.Keys(twins))); err != nil {
		return fmt.Errorf("moving collection groups: %w", err)
	}
	for _, row := range shown {
		if group, ok := row["group_id"].(string); ok && twins[group] != "" {
			row["group_id"] = twins[group]
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO library_collection_libraries (collection_id, library_id, group_id, sort_order, created_at)
		SELECT r.collection_id, $1, r.group_id, r.sort_order + 1 + (SELECT COALESCE(max(sort_order), -1) FROM library_collection_libraries WHERE library_id = $1), r.created_at
		FROM jsonb_populate_recordset(NULL::library_collection_libraries, $2) r
		ON CONFLICT (collection_id, library_id) DO NOTHING`, r.target, shown); err != nil {
		return fmt.Errorf("showing the collections in the other library: %w", err)
	}
	return nil
}

func (r *run) finishRows(ctx context.Context, tx pgx.Tx) error {
	changes, err := r.m.planRows(ctx, tx)
	if err != nil {
		return err
	}
	maps.Copy(r.m.sections, changes.twins)
	if _, err := tx.Exec(ctx, `DELETE FROM page_sections WHERE id = ANY($1::text[])`,
		slices.AppendSeq(slices.Clone(changes.generated), maps.Keys(changes.twins))); err != nil {
		return fmt.Errorf("removing rows: %w", err)
	}
	for _, c := range changes.configs {
		if _, err := tx.Exec(ctx, `UPDATE page_sections SET config = $2 WHERE id = $1`, c.id, c.config); err != nil {
			return fmt.Errorf("updating row %s: %w", c.id, err)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE page_sections s SET library_id = $1,
			position = moving.place + (SELECT COALESCE(max(position), -1) FROM page_sections WHERE library_id = $1)
		FROM unnest($2::text[]) WITH ORDINALITY AS moving(id, place) WHERE s.id = moving.id`, r.target, changes.moved); err != nil {
		return fmt.Errorf("moving rows: %w", err)
	}
	return nil
}
