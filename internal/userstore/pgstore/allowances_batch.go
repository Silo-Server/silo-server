package pgstore

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const auditFieldAllowedTitlesRemoved = "allowed_titles_removed"

// PatchTitleAllowances atomically adds addIDs and removes removeIDs for
// profileID inside one transaction, taking the preference-settings lock before
// locking the account and acting manager profile, checking the manager PIN
// revision, advancing access_policy_revision, and recording the domain audit row.
// Reports whether at least one allowance row changed.
func (s *TitleAllowances) PatchTitleAllowances(
	ctx context.Context,
	m userstore.AllowanceManager,
	profileID string,
	addIDs, removeIDs []string,
) (bool, error) {
	cleanAdd := compactMediaItemIDs(addIDs)
	cleanRemove := compactMediaItemIDs(removeIDs)
	if len(cleanAdd) == 0 && len(cleanRemove) == 0 {
		return false, nil
	}
	slices.Sort(cleanAdd)
	slices.Sort(cleanRemove)

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, fmt.Errorf("beginning allowance batch change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// A profile edit can hold the manager's profile while it advances the
	// account's policy revision. Serialize with it before locking the account
	// here, matching changeAllowancesCountWithHooks.
	if err := lockPreferenceSettings(ctx, tx, m.UserID); err != nil {
		return false, err
	}
	if err := auditmutation.LockAccountWithActors(ctx, tx, m.UserID, auditmutation.AccountNoKeyUpdate); err != nil {
		return false, err
	}
	if err := checkAllowanceManager(ctx, tx, m); err != nil {
		return false, err
	}

	var addedCount, removedCount int64
	if len(cleanAdd) > 0 {
		tag, err := tx.Exec(ctx, `
			INSERT INTO profile_title_allowances (user_id, profile_id, content_id)
			SELECT $1, $2, id
			FROM unnest($3::text[]) AS id
			ORDER BY id
			ON CONFLICT DO NOTHING`,
			m.UserID, profileID, cleanAdd,
		)
		if err != nil {
			return false, fmt.Errorf("inserting title allowances batch: %w", err)
		}
		addedCount = tag.RowsAffected()
	}

	if len(cleanRemove) > 0 {
		tag, err := tx.Exec(ctx, `
			DELETE FROM profile_title_allowances
			WHERE user_id = $1 AND profile_id = $2 AND content_id = ANY($3::text[])`,
			m.UserID, profileID, cleanRemove,
		)
		if err != nil {
			return false, fmt.Errorf("deleting title allowances batch: %w", err)
		}
		removedCount = tag.RowsAffected()
	}

	if addedCount == 0 && removedCount == 0 {
		return false, nil
	}

	if _, err := tx.Exec(ctx, "UPDATE users SET access_policy_revision = access_policy_revision + 1 WHERE id = $1", m.UserID); err != nil {
		return false, fmt.Errorf("advancing access policy revision: %w", err)
	}

	var changes []auditmutation.Change
	if addedCount > 0 {
		changes = append(changes, auditmutation.Created(auditFieldAllowedTitlesAdd, addedCount)...)
	}
	if removedCount > 0 {
		changes = append(changes, auditmutation.Removed(auditFieldAllowedTitlesRemoved, removedCount)...)
	}
	entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile,
		profileID, http.StatusNoContent, changes)
	if err != nil {
		return false, fmt.Errorf("recording allowance batch change: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing allowance batch change: %w", err)
	}
	auditmutation.CommitMutation(ctx, entry)
	return true, nil
}
