package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/bookid"
)

// ApplyWorkClaimsTx writes the work ids metadata answers claimed for an
// audiobook or ebook to media_item_work_ids, in the caller's transaction, which
// must hold the item's row lock. Each answer replaces its source's claims: the
// keys it holds are upserted, and the item's other rows from that source are
// deleted unless the answer's work_lookup_failed names the key's catalog. An
// answer that holds a work id or names a failed catalog comes from a source
// that looks works up, so it also replaces the claims that have no source
// (rows the migration moved from media_item_provider_ids) under the same rule;
// an answer that says nothing about works leaves those alone. Rows from
// another named source stay. A claim read from the book's files
// (bookid.SourceFile) is never replaced or deleted here, and no answer may take
// that source. Other item types are left alone.
func ApplyWorkClaimsTx(ctx context.Context, tx pgx.Tx, contentID, itemType string, claims []bookid.WorkClaims) error {
	if !bookid.HasWorkIDs(itemType) || len(claims) == 0 {
		return nil
	}
	if strings.TrimSpace(contentID) == "" {
		return errors.New("content_id is required")
	}
	for _, answer := range claims {
		source := strings.TrimSpace(answer.Source)
		if source == "" || source == bookid.SourceFile {
			continue
		}
		keep := make([]string, 0, len(answer.Claims)+len(answer.LookupFailed))
		for _, claim := range answer.Claims {
			key, isWork := bookid.WorkKey(claim.Provider)
			value := strings.TrimSpace(claim.ProviderID)
			if !isWork || value == "" {
				continue
			}
			keep = append(keep, key)
			if _, err := tx.Exec(ctx, `
				INSERT INTO media_item_work_ids (content_id, provider, provider_id, evidence, source, created_at, updated_at)
				VALUES ($1, $2, $3, $4, $5, NOW(), NOW())
				ON CONFLICT (content_id, provider) DO UPDATE
				SET provider_id = EXCLUDED.provider_id,
				    evidence = EXCLUDED.evidence,
				    source = EXCLUDED.source,
				    updated_at = NOW()
				WHERE media_item_work_ids.source <> $6
				  AND (media_item_work_ids.provider_id, media_item_work_ids.evidence, media_item_work_ids.source)
				      IS DISTINCT FROM (EXCLUDED.provider_id, EXCLUDED.evidence, EXCLUDED.source)
			`, contentID, key, value, bookid.NormalizeEvidence(claim.Evidence), source, bookid.SourceFile); err != nil {
				return fmt.Errorf("storing work id %s for %s: %w", key, contentID, err)
			}
		}
		keep = append(keep, answer.KeptKeys()...)
		sources := []string{source}
		if len(keep) > 0 {
			sources = append(sources, "")
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM media_item_work_ids
			WHERE content_id = $1 AND source = ANY($2::text[]) AND provider <> ALL($3::text[])
		`, contentID, sources, keep); err != nil {
			return fmt.Errorf("clearing work ids %s no longer claims for %s: %w", source, contentID, err)
		}
	}
	return nil
}

// DeleteWorkClaimsTx removes the work id claims an item's match supplied, for a
// reset or an Identify that replaces the match. A claim read from the book's
// files stays: it did not come from the match, and the files still make it.
func DeleteWorkClaimsTx(ctx context.Context, tx pgx.Tx, contentID string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_work_ids WHERE content_id = $1 AND source <> $2`,
		contentID, bookid.SourceFile); err != nil {
		return fmt.Errorf("clearing work ids for %s: %w", contentID, err)
	}
	return nil
}

// DeleteOutrankedWorkClaimsSQL runs before a merge moves the work id claims of
// item $1 to item $2. It deletes each provider claim of $2 for a key that a
// file of $1 names, since the merge moves that file to $2 and a file's id beats
// a provider's.
const DeleteOutrankedWorkClaimsSQL = `
	DELETE FROM media_item_work_ids dest
	USING media_item_work_ids src
	WHERE dest.content_id = $2 AND src.content_id = $1
	  AND dest.provider = src.provider
	  AND src.source = 'file' AND dest.source <> 'file'`

// SyncFileWorkClaimsTx sets an item's claims from files to the work ids its
// present files name (book_info_files), in the caller's transaction, which must
// hold the item's row lock. A file's id replaces a provider's claim for the
// same key; a claim no present file makes is removed. When two files of the
// item name different works, the one read last wins. An item whose files are
// all missing keeps its claims.
func SyncFileWorkClaimsTx(ctx context.Context, tx pgx.Tx, contentID string) error {
	const claims = `
		SELECT DISTINCT ON (w.key) w.key AS provider, w.value AS provider_id
		FROM book_info_files b, jsonb_each_text(b.work_ids) w
		WHERE b.content_id = $1 AND w.value <> '' AND EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path
			  AND mf.content_id = b.content_id AND mf.missing_since IS NULL)
		ORDER BY w.key, b.updated_at DESC, b.root_path`
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_work_ids (content_id, provider, provider_id, evidence, source, created_at, updated_at)
		SELECT $1, c.provider, c.provider_id, $2, $3, NOW(), NOW() FROM (`+claims+`) c
		ON CONFLICT (content_id, provider) DO UPDATE
		SET provider_id = EXCLUDED.provider_id,
		    evidence = EXCLUDED.evidence,
		    source = EXCLUDED.source,
		    updated_at = NOW()
		WHERE (media_item_work_ids.provider_id, media_item_work_ids.evidence, media_item_work_ids.source)
		      IS DISTINCT FROM (EXCLUDED.provider_id, EXCLUDED.evidence, EXCLUDED.source)
	`, contentID, bookid.EvidenceFile, bookid.SourceFile); err != nil {
		return fmt.Errorf("storing work ids from the files of %s: %w", contentID, err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM media_item_work_ids w
		WHERE w.content_id = $1 AND w.source = $2
		  AND w.provider NOT IN (SELECT c.provider FROM (`+claims+`) c)
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = $1 AND mf.missing_since IS NULL)
	`, contentID, bookid.SourceFile); err != nil {
		return fmt.Errorf("clearing work ids the files of %s no longer name: %w", contentID, err)
	}
	return nil
}

// ReplaceByContentIDWithWorkClaims replaces the item's durable provider IDs, as
// ReplaceByContentID does, and applies its work claims (ApplyWorkClaimsTx) in
// the same transaction. When providerIDs holds no durable edition identifier
// once a book's work keys and the keys Replace never stores (such as
// _filepath) are taken out, the stored provider IDs stay as they are, so an
// answer that holds only a work id cannot clear them.
func (r *ProviderIDRepository) ReplaceByContentIDWithWorkClaims(
	ctx context.Context,
	contentID string,
	providerIDs map[string]string,
	claims []bookid.WorkClaims,
) error {
	return r.inItemLockedTx(ctx, contentID, func(tx pgx.Tx, itemType string) error {
		if entries := durableEditionIDs(itemType, providerIDs); len(entries) > 0 {
			if err := replaceDurableProviderIDsTx(ctx, tx, contentID, itemType, entries); err != nil {
				return err
			}
		}
		return ApplyWorkClaimsTx(ctx, tx, contentID, itemType, claims)
	})
}
