package bookworks

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/idgen"
)

// apply carries out what decide found, under the locks ensureTx took, and returns
// the work of each of editionIDs. Works that neither gain, lose nor change anything
// are left alone, except those editions' own, which are refreshed.
func (s *Service) apply(ctx context.Context, tx pgx.Tx, st *state, groups []*group, editionIDs []string) (map[string]string, error) {
	touched := make(map[*work]bool)
	changed := false
	// Merged and renamed works free their IDs before new works are created.
	for _, g := range groups {
		for _, from := range g.dissolve {
			if err := mergeWork(ctx, tx, from.id, g.work.id); err != nil {
				return nil, err
			}
			touched[g.work], changed = true, true
		}
	}
	for _, g := range st.renames {
		if err := renameWork(ctx, tx, g.work.id, g.rename); err != nil {
			return nil, err
		}
	}
	for _, g := range groups {
		if g.rename != "" || g.weighed {
			if _, err := tx.Exec(ctx, `UPDATE book_works SET anchored_at = now() WHERE work_content_id = $1`, cmp.Or(g.rename, g.work.id)); err != nil {
				return nil, fmt.Errorf("recording the anchor of work %s: %w", g.work.id, err)
			}
		}
	}
	created, err := createWorksFor(ctx, tx, groups)
	if err != nil {
		return nil, err
	}
	workOf := make(map[string]string, len(editionIDs))
	var editions, works, sources, linked []string
	var confidences []float64
	for _, g := range groups {
		to := cmp.Or(g.work, created[g])
		id := cmp.Or(g.rename, to.id)
		for i, e := range g.editions {
			if slices.Contains(editionIDs, e.id) {
				workOf[e.id], touched[to] = id, true
			}
			source, confidence := g.links[i].link()
			// A new work can have the ID that the edition's old one just gave up.
			moved := g.work == nil || e.workID != to.id
			if !moved && e.linkSource == source {
				continue
			}
			editions, works = append(editions, e.id), append(works, id)
			sources, confidences = append(sources, source), append(confidences, confidence)
			if e.workID == "" {
				linked = append(linked, e.id)
			}
			if moved {
				touched[to], changed = true, true
				if left := st.works[e.workID]; left != nil && !dissolved(groups, left) {
					touched[left] = true
				}
			}
		}
		to.id = id
	}
	if len(editions) > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO book_editions (edition_content_id, work_content_id, link_source, confidence)
			SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::float8[])
			ON CONFLICT (edition_content_id) DO UPDATE
			SET work_content_id = EXCLUDED.work_content_id, link_source = EXCLUDED.link_source,
			    confidence = EXCLUDED.confidence, updated_at = now(),
			    created_at = CASE WHEN book_editions.work_content_id = EXCLUDED.work_content_id THEN book_editions.created_at ELSE now() END`,
			editions, works, sources, confidences); err != nil {
			return nil, fmt.Errorf("linking editions: %w", err)
		}
		// The search index lists the book instead of an edition from now on.
		if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, linked); err != nil {
			return nil, fmt.Errorf("queueing the search update of linked editions: %w", err)
		}
		if err := editionsMoved(ctx, tx, editions, works); err != nil {
			return nil, err
		}
	}
	ids := make([]string, 0, len(touched))
	for w := range touched {
		ids = append(ids, w.id)
	}
	slices.Sort(ids)
	if changed {
		if _, err := tx.Exec(ctx, `SELECT sync_book_work_libraries($1)`, ids); err != nil {
			return nil, fmt.Errorf("updating the libraries of works %q: %w", ids, err)
		}
	}
	if err := s.refreshWorks(ctx, tx, ids); err != nil {
		return nil, err
	}
	return workOf, nil
}

func dissolved(groups []*group, w *work) bool {
	return slices.ContainsFunc(groups, func(g *group) bool { return slices.Contains(g.dissolve, w) })
}

// createWorksFor creates the works of the groups that have none.
func createWorksFor(ctx context.Context, tx pgx.Tx, groups []*group) (map[*group]*work, error) {
	var without []*group
	var editionIDs, workIDs []string
	for _, g := range groups {
		if g.work == nil {
			without, editionIDs, workIDs = append(without, g), append(editionIDs, g.editions[0].id), append(workIDs, g.newID)
		}
	}
	workIDs, err := createWorks(ctx, tx, editionIDs, workIDs)
	if err != nil {
		return nil, err
	}
	created := make(map[*group]*work, len(without))
	for i, g := range without {
		created[g] = &work{id: workIDs[i]}
	}
	return created, nil
}

// createWorks inserts a work for each edition under the ID at the same place in
// workIDs, or a generated ID when that is empty, and returns the IDs. A work is as
// old as its edition: a new one is not a new arrival.
func createWorks(ctx context.Context, tx pgx.Tx, editionIDs, workIDs []string) ([]string, error) {
	if len(editionIDs) == 0 {
		return nil, nil
	}
	ids := slices.Clone(workIDs)
	for i, id := range ids {
		if id != "" {
			continue
		}
		var err error
		if ids[i], err = idgen.NextID(); err != nil {
			return nil, fmt.Errorf("generating a work ID: %w", err)
		}
	}
	tag, err := tx.Exec(ctx, createWorksSQL, ids, editionIDs)
	if err != nil {
		return nil, fmt.Errorf("creating works %q: %w", ids, err)
	}
	if tag.RowsAffected() != int64(len(ids)) {
		return nil, errBooksChanged
	}
	if _, err := tx.Exec(ctx, `INSERT INTO book_works (work_content_id) SELECT unnest($1::text[])`, ids); err != nil {
		return nil, fmt.Errorf("creating works %q: %w", ids, err)
	}
	if err := reattribute.NoteBookCreated(ctx, tx, ids...); err != nil {
		return nil, err
	}
	if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, ids); err != nil {
		return nil, fmt.Errorf("queueing the search update of new works: %w", err)
	}
	return ids, nil
}

func renameWork(ctx context.Context, tx pgx.Tx, from, to string) error {
	if err := reattribute.MoveRenamedBook(ctx, tx, from, to); err != nil {
		return err
	}
	if _, err := catalog.RenameContentIDsTx(ctx, tx, []string{from}, []string{to}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "bookworks: book changed its ID", "component", "bookworks", "from", from, "to", to)
	return nil
}

// mergeWork moves the editions and user state of one work onto another and
// deletes it. The work that stays keeps its own locked fields, as an item
// merge does, and takes over a chosen edition only when it has none.
func mergeWork(ctx context.Context, tx pgx.Tx, from, to string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE book_editions SET work_content_id = $2, created_at = now(), updated_at = now() WHERE work_content_id = $1`, from, to); err != nil {
		return fmt.Errorf("moving the editions of work %s to %s: %w", from, to, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE book_works dest SET chosen_edition_id = src.chosen_edition_id, updated_at = now()
		FROM book_works src
		WHERE dest.work_content_id = $2 AND src.work_content_id = $1
		  AND dest.chosen_edition_id IS NULL AND src.chosen_edition_id IS NOT NULL`, from, to); err != nil {
		return fmt.Errorf("moving the chosen edition of work %s to %s: %w", from, to, err)
	}
	if err := reattribute.MergeBooks(ctx, tx, from, to); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1 AND type = 'book'`, from); err != nil {
		return fmt.Errorf("deleting merged work %s: %w", from, err)
	}
	if err := catalog.EnqueueSearchIndexRename(ctx, tx, from, to); err != nil {
		return fmt.Errorf("queueing the search rename %s to %s: %w", from, to, err)
	}
	slog.InfoContext(ctx, "bookworks: merged two works of one book", "component", "bookworks", "from", from, "to", to)
	return nil
}
