package bookworks

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/idgen"
)

// apply carries out p under the locks ensureOnce took, and returns the work
// the edition ended in.
func (s *Service) apply(ctx context.Context, tx pgx.Tx, st *state, p plan) (string, error) {
	workID := p.work
	if workID == "" {
		var err error
		if workID, err = createWork(ctx, tx, st.edition.id, p.newIDs); err != nil {
			return "", err
		}
	}
	source, confidence := p.link.link()
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_editions (edition_content_id, work_content_id, link_source, confidence)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (edition_content_id) DO UPDATE
		SET work_content_id = EXCLUDED.work_content_id, link_source = EXCLUDED.link_source,
		    confidence = EXCLUDED.confidence, updated_at = now()
		WHERE (book_editions.work_content_id, book_editions.link_source, book_editions.confidence)
		      IS DISTINCT FROM (EXCLUDED.work_content_id, EXCLUDED.link_source, EXCLUDED.confidence)`,
		st.edition.id, workID, source, confidence); err != nil {
		return "", fmt.Errorf("linking to work %s: %w", workID, err)
	}
	for _, from := range p.dissolve {
		if err := mergeWork(ctx, tx, from, workID); err != nil {
			return "", err
		}
	}
	if p.rename != "" {
		if _, err := catalog.RenameContentIDsTx(ctx, tx, []string{workID}, []string{p.rename}); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "bookworks: book took its catalog ID", "component", "bookworks", "from", workID, "to", p.rename)
		workID = p.rename
	}
	if p.rename != "" || p.confirmAnchor {
		if _, err := tx.Exec(ctx, `UPDATE book_works SET anchored_at = now() WHERE work_content_id = $1`, workID); err != nil {
			return "", fmt.Errorf("recording the anchor of work %s: %w", workID, err)
		}
	}
	changed := []string{workID}
	if p.left != "" {
		changed = append(changed, p.left)
	}
	if _, err := tx.Exec(ctx, `SELECT sync_book_work_libraries($1)`, changed); err != nil {
		return "", fmt.Errorf("updating the libraries of work %s: %w", workID, err)
	}
	for _, id := range changed {
		if err := s.refreshWork(ctx, tx, id); err != nil {
			return "", err
		}
	}
	return workID, nil
}

// createWork inserts a work for an edition under the first of ids, or a
// generated ID when there is none. It is as old as its edition: a new work is
// not a new arrival.
func createWork(ctx context.Context, tx pgx.Tx, editionID string, ids []string) (string, error) {
	var workID string
	if len(ids) > 0 {
		workID = ids[0]
	} else {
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
	return workID, nil
}

// mergeWork moves the editions and user state of one work onto another and
// deletes it. The work that stays keeps its own locked fields, as an item
// merge does, and takes over a chosen edition only when it has none.
func mergeWork(ctx context.Context, tx pgx.Tx, from, to string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE book_editions SET work_content_id = $2, updated_at = now() WHERE work_content_id = $1`, from, to); err != nil {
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
	if _, err := tx.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1 AND type = 'book'`, from); err != nil {
		return fmt.Errorf("deleting merged work %s: %w", from, err)
	}
	if err := catalog.EnqueueSearchIndexRename(ctx, tx, from, to); err != nil {
		return fmt.Errorf("queueing the search rename %s to %s: %w", from, to, err)
	}
	slog.InfoContext(ctx, "bookworks: merged two works of one book", "component", "bookworks", "from", from, "to", to)
	return nil
}
