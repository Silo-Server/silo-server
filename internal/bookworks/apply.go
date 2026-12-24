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

// apply carries out what decide found, under the locks ensureOnce took, and
// returns the work of editionID. Works that neither gain, lose nor change
// anything are left alone, except that edition's own, which is refreshed.
func (s *Service) apply(ctx context.Context, tx pgx.Tx, st *state, groups []*group, editionID string) (string, error) {
	touched := make(map[*work]bool)
	changed := false
	// Merged and renamed works free their IDs before new works are created.
	for _, g := range groups {
		for _, from := range g.dissolve {
			if err := mergeWork(ctx, tx, from.id, g.work.id); err != nil {
				return "", err
			}
			touched[g.work], changed = true, true
		}
	}
	for _, g := range st.renames {
		if err := renameWork(ctx, tx, g.work.id, g.rename); err != nil {
			return "", err
		}
	}
	for _, g := range groups {
		if g.rename != "" || g.weighed {
			if _, err := tx.Exec(ctx, `UPDATE book_works SET anchored_at = now() WHERE work_content_id = $1`, cmp.Or(g.rename, g.work.id)); err != nil {
				return "", fmt.Errorf("recording the anchor of work %s: %w", g.work.id, err)
			}
		}
	}
	var own *work
	var editions, works, sources, linked []string
	var confidences []float64
	for _, g := range groups {
		to := g.work
		if to == nil {
			id, err := createWork(ctx, tx, g.editions[0].id, g.newID)
			if err != nil {
				return "", err
			}
			to = &work{id: id}
		}
		id := cmp.Or(g.rename, to.id)
		for i, e := range g.editions {
			if e.id == editionID {
				own, touched[to] = to, true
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
			return "", fmt.Errorf("linking editions: %w", err)
		}
		// The search index lists the book instead of an edition from now on.
		if err := catalog.EnqueueSearchIndexUpserts(ctx, tx, linked); err != nil {
			return "", fmt.Errorf("queueing the search update of linked editions: %w", err)
		}
		if err := reattribute.MoveEditionsToBooks(ctx, tx, editions, works); err != nil {
			return "", err
		}
	}
	ids := make([]string, 0, len(touched))
	for w := range touched {
		ids = append(ids, w.id)
	}
	slices.Sort(ids)
	if changed {
		if _, err := tx.Exec(ctx, `SELECT sync_book_work_libraries($1)`, ids); err != nil {
			return "", fmt.Errorf("updating the libraries of works %q: %w", ids, err)
		}
	}
	for _, id := range ids {
		if err := s.refreshWork(ctx, tx, id); err != nil {
			return "", err
		}
	}
	return own.id, nil
}

func dissolved(groups []*group, w *work) bool {
	return slices.ContainsFunc(groups, func(g *group) bool { return slices.Contains(g.dissolve, w) })
}

// createWork inserts a work for an edition under workID, or a generated ID when
// that is empty. It is as old as its edition: a new work is not a new arrival.
func createWork(ctx context.Context, tx pgx.Tx, editionID, workID string) (string, error) {
	if workID == "" {
		var err error
		if workID, err = idgen.NextID(); err != nil {
			return "", fmt.Errorf("generating a work ID: %w", err)
		}
	}
	// 'matched' keeps works off the lists of titles waiting for a match, which
	// read any other status as unfinished work.
	tag, err := tx.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, created_at)
		SELECT $1, 'book', e.title, 'matched', e.created_at FROM media_items e WHERE e.content_id = $2
		ON CONFLICT (content_id) DO NOTHING`, workID, editionID)
	if err != nil {
		return "", fmt.Errorf("creating work %s: %w", workID, err)
	}
	if tag.RowsAffected() == 0 {
		return "", errBooksChanged
	}
	if _, err := tx.Exec(ctx, `INSERT INTO book_works (work_content_id) VALUES ($1)`, workID); err != nil {
		return "", fmt.Errorf("creating work %s: %w", workID, err)
	}
	if err := reattribute.NoteBookCreated(ctx, tx, workID); err != nil {
		return "", err
	}
	return workID, nil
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
	if _, err := reattribute.Run(ctx, tx, reattribute.Options{FromContentID: from, ToContentID: to, WholeItem: true}); err != nil {
		return fmt.Errorf("moving user state from work %s to %s: %w", from, to, err)
	}
	if err := reattribute.NoteBookMove(ctx, tx, from, to); err != nil {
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
