package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ExpectBookLinkTx records, in the transaction that changes an audiobook or
// ebook, that its book has yet to follow. The caller runs bookworks'
// Service.EnsureWork after the commit, which takes the record away. When the
// server stops in between, the record is due after a few minutes, and the next
// full scan or grouping job does the work. Nothing else would: a scan skips the
// file as unchanged.
func ExpectBookLinkTx(ctx context.Context, tx pgx.Tx, contentID string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_link_retries (edition_content_id, failures, next_attempt_at)
		SELECT content_id, 0, now() + interval '5 minutes' FROM media_items
		WHERE content_id = $1 AND type IN ('audiobook', 'ebook')
		ON CONFLICT (edition_content_id) DO UPDATE
		SET next_attempt_at = LEAST(book_link_retries.next_attempt_at, EXCLUDED.next_attempt_at)`, contentID); err != nil {
		return fmt.Errorf("recording that the book of %s has to follow: %w", contentID, err)
	}
	return nil
}
