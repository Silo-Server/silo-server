package pgstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TitleAllowances keeps every account's title and collection allowances in
// the shared tables. The access scope reads the result through
// userstore.Profile.AllowedTitleIDs. Every write that changes a row also
// advances the account's access_policy_revision in the same transaction.
//
// It is its own store rather than optional methods on PostgresUserStore so a
// decorated user store provider cannot hide it.
type TitleAllowances struct {
	pool *pgxpool.Pool
}

// NewTitleAllowances returns the allowance store over pool, which must hold
// the accounts' profiles (PostgresProvider.StoresAccountsIn).
func NewTitleAllowances(pool *pgxpool.Pool) *TitleAllowances {
	return &TitleAllowances{pool: pool}
}

// ListTitleAllowances lists one page of the profile's own title allowances,
// newest first: at most limit rows after the given keyset position, or from
// the newest when after is nil. CreatedAt carries full precision so it can
// resume a page.
func (s *TitleAllowances) ListTitleAllowances(ctx context.Context, userID int, profileID string, after *userstore.ListKey, limit int) ([]userstore.TitleAllowance, error) {
	args := []any{userID, profileID}
	query := `
		SELECT content_id, created_at FROM profile_title_allowances
		WHERE user_id = $1 AND profile_id = $2`
	if after != nil {
		createdAt, err := time.Parse(time.RFC3339Nano, after.AddedAt)
		if err != nil {
			return nil, fmt.Errorf("parsing allowance list key: %w", err)
		}
		args = append(args, createdAt, after.MediaItemID)
		query += `
		  AND (created_at, content_id) < ($3::timestamptz, $4)`
	}
	args = append(args, limit)
	query += fmt.Sprintf(`
		ORDER BY created_at DESC, content_id DESC
		LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing title allowances: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.TitleAllowance, error) {
		var a userstore.TitleAllowance
		var createdAt time.Time
		if err := row.Scan(&a.ContentID, &createdAt); err != nil {
			return a, err
		}
		a.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		return a, nil
	})
}

// HasTitleAllowance reports whether the profile has its own allowance for
// contentID.
func (s *TitleAllowances) HasTitleAllowance(ctx context.Context, userID int, profileID, contentID string) (bool, error) {
	var found bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM profile_title_allowances
		WHERE user_id = $1 AND profile_id = $2 AND content_id = $3)`, userID, profileID, contentID).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking title allowance: %w", err)
	}
	return found, nil
}

func (s *TitleAllowances) SetTitleAllowance(ctx context.Context, m userstore.AllowanceManager, profileID, contentID string, allowed bool) (bool, error) {
	if allowed {
		return s.changeAllowances(ctx, m, toggleAudit(profileID, auditFieldAllowedTitle, contentID, true), `
			INSERT INTO profile_title_allowances (user_id, profile_id, content_id)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, m.UserID, profileID, contentID)
	}
	return s.changeAllowances(ctx, m, toggleAudit(profileID, auditFieldAllowedTitle, contentID, false), `
		DELETE FROM profile_title_allowances
		WHERE user_id = $1 AND profile_id = $2 AND content_id = $3`, m.UserID, profileID, contentID)
}

func (s *TitleAllowances) ListCollectionAllowances(ctx context.Context, userID int, profileID string) ([]userstore.CollectionAllowance, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.name,
		       (SELECT count(*) FROM user_personal_collection_items ci
		        WHERE ci.user_id = c.user_id AND ci.collection_id = c.id),
		       c.collection_type = 'manual' AND COALESCE(creator.is_primary, false),
		       ca.created_at
		FROM profile_collection_allowances ca
		JOIN user_personal_collections c ON c.user_id = ca.user_id AND c.id = ca.collection_id
		LEFT JOIN user_profiles creator ON creator.user_id = c.user_id AND creator.id = c.creator_profile_id
		WHERE ca.user_id = $1 AND ca.profile_id = $2
		ORDER BY ca.created_at DESC, c.id DESC`, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing collection allowances: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.CollectionAllowance, error) {
		var a userstore.CollectionAllowance
		var createdAt time.Time
		if err := row.Scan(&a.CollectionID, &a.Name, &a.ItemCount, &a.Live, &createdAt); err != nil {
			return a, err
		}
		a.CreatedAt = timeToString(createdAt)
		return a, nil
	})
}

func (s *TitleAllowances) SetCollectionAllowance(ctx context.Context, m userstore.AllowanceManager, profileID, collectionID string, allowed bool) (bool, error) {
	if allowed {
		return s.changeAllowances(ctx, m, toggleAudit(profileID, auditFieldAllowedCollection, collectionID, true), `
			INSERT INTO profile_collection_allowances (user_id, profile_id, collection_id)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, m.UserID, profileID, collectionID)
	}
	return s.changeAllowances(ctx, m, toggleAudit(profileID, auditFieldAllowedCollection, collectionID, false), `
		DELETE FROM profile_collection_allowances
		WHERE user_id = $1 AND profile_id = $2 AND collection_id = $3`, m.UserID, profileID, collectionID)
}

// ListServerCollectionAllowances lists the profile's allowed server
// collections, newest first. Live is true while the collection's visibility is
// visible and the account can still reach at least one of its libraries. The
// count leaves out episodes and seasons, which an allowance does not reach.
func (s *TitleAllowances) ListServerCollectionAllowances(ctx context.Context, userID int, profileID string) ([]userstore.CollectionAllowance, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT lc.id, lc.title,
		       CASE WHEN lc.collection_type = 'smart'
		            THEN (SELECT count(*) FROM library_collection_smart_members sm
		                  WHERE sm.collection_id = lc.id AND sm.rule_generation = lc.smart_rule_generation)
		            ELSE (SELECT count(*) FROM library_collection_items lci
		                  WHERE lci.collection_id = lc.id AND lci.media_item_id IS NOT NULL)
		       END,
		       lc.visibility = 'visible' AND `+ServerCollectionAccountAccessibleSQL("u", "ag", "lc")+`,
		       sca.created_at
		FROM profile_server_collection_allowances sca
		JOIN library_collections lc ON lc.id = sca.collection_id
		JOIN users u ON u.id = sca.user_id
		LEFT JOIN access_groups ag ON ag.id = u.access_group_id
		WHERE sca.user_id = $1 AND sca.profile_id = $2
		ORDER BY sca.created_at DESC, lc.id DESC`, userID, profileID)
	if err != nil {
		return nil, fmt.Errorf("listing server collection allowances: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.CollectionAllowance, error) {
		var a userstore.CollectionAllowance
		var createdAt time.Time
		if err := row.Scan(&a.CollectionID, &a.Name, &a.ItemCount, &a.Live, &createdAt); err != nil {
			return a, err
		}
		a.CreatedAt = timeToString(createdAt)
		return a, nil
	})
}

// SetServerCollectionAllowance adds or removes one server collection allowance
// and reports whether a row changed. When allowed is true and onAllow is
// non-nil, onAllow runs inside the same transaction right after the allowance
// row is inserted so a smart-collection refresh commits atomically with the
// allowance (and rolls the allowance back on failure). When allowed is false
// and the last profile stops allowing the collection, any materialized smart
// members for it are removed in the same transaction.
func (s *TitleAllowances) SetServerCollectionAllowance(ctx context.Context, m userstore.AllowanceManager, profileID, collectionID string, allowed bool, onAllow func(context.Context, pgx.Tx) error) (bool, error) {
	lockCollection := func(ctx context.Context, tx pgx.Tx) error {
		// Take FOR KEY SHARE on library_collections before touching allowance
		// rows or the smart-members advisory lock so concurrent collection
		// deletion (FOR UPDATE -> cascade) and smart refreshes cannot deadlock.
		var exists int
		err := tx.QueryRow(ctx, `SELECT 1 FROM library_collections WHERE id = $1 FOR KEY SHARE`, collectionID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("locking server collection: %w", err)
		}
		return nil
	}
	if allowed {
		n, err := s.changeAllowancesCountWithHooks(ctx, m, toggleAudit(profileID, auditFieldAllowedServerCollection, collectionID, true), lockCollection, onAllow, `
			INSERT INTO profile_server_collection_allowances (user_id, profile_id, collection_id)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, m.UserID, profileID, collectionID)
		return n > 0, err
	}
	n, err := s.changeAllowancesCountWithHooks(ctx, m, toggleAudit(profileID, auditFieldAllowedServerCollection, collectionID, false), lockCollection, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('smart_members:' || $1, 0))`, collectionID); err != nil {
			return fmt.Errorf("locking smart collection members: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM library_collection_smart_members
			WHERE collection_id = $1
			  AND NOT EXISTS (SELECT 1 FROM profile_server_collection_allowances WHERE collection_id = $1)`, collectionID); err != nil {
			return fmt.Errorf("pruning smart collection members: %w", err)
		}
		return nil
	}, `
		DELETE FROM profile_server_collection_allowances
		WHERE user_id = $1 AND profile_id = $2 AND collection_id = $3`, m.UserID, profileID, collectionID)
	return n > 0, err
}

// UnallowedCollectionTitles lists one page, in the collection's order and
// after the given position, of the movies and series a personal collection
// stores that the profile is not yet allowed, so a repeated copy continues
// where the last one stopped. A zero position starts at the beginning. Smart
// collections store none; their items come from their query.
func (s *TitleAllowances) UnallowedCollectionTitles(ctx context.Context, userID int, profileID, collectionID string, after userstore.CollectionPosition, limit int) ([]userstore.CollectionPosition, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(ci.position, 0), ci.media_item_id FROM user_personal_collection_items ci
		JOIN media_items mi ON mi.content_id = ci.media_item_id AND mi.type = ANY($4)
		WHERE ci.user_id = $1 AND ci.collection_id = $2 AND ci.sub_item_id = ''
		  AND (COALESCE(ci.position, 0), ci.media_item_id) > ($5, $6)
		  AND NOT EXISTS (SELECT 1 FROM profile_title_allowances ta
		      WHERE ta.user_id = ci.user_id AND ta.profile_id = $3 AND ta.content_id = ci.media_item_id)
		ORDER BY COALESCE(ci.position, 0), ci.media_item_id
		LIMIT $7`, userID, collectionID, profileID, userstore.AllowanceTitleTypes, after.Position, after.MediaItemID, limit)
	if err != nil {
		return nil, fmt.Errorf("listing collection titles: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (userstore.CollectionPosition, error) {
		var p userstore.CollectionPosition
		err := row.Scan(&p.Position, &p.MediaItemID)
		return p, err
	})
}

// AllowTitles adds a title allowance for every movie and series among
// contentIDs and returns how many were new.
func (s *TitleAllowances) AllowTitles(ctx context.Context, m userstore.AllowanceManager, profileID string, contentIDs []string) (int, error) {
	if len(contentIDs) == 0 {
		return 0, nil
	}
	changed, err := s.changeAllowancesCount(ctx, m, copyAudit(profileID), `
		INSERT INTO profile_title_allowances (user_id, profile_id, content_id)
		SELECT $1, $2, mi.content_id
		FROM media_items mi
		WHERE mi.content_id = ANY($3) AND mi.type = ANY($4)
		ON CONFLICT DO NOTHING`, m.UserID, profileID, contentIDs, userstore.AllowanceTitleTypes)
	return int(changed), err
}

// Audit fields of an allowance change, recorded as a profile.updated action on
// the profile the allowance is for: an allowance changes what it may see, like
// its rating limit does.
const (
	auditFieldAllowedTitle            = "allowed_title"
	auditFieldAllowedCollection       = "allowed_collection"
	auditFieldAllowedServerCollection = "allowed_server_collection"
	auditFieldAllowedTitlesAdd        = "allowed_titles_added"
)

// allowanceAudit describes the audit row of one allowance write: the profile
// it changes, the response status, and the changes given the rows it wrote.
type allowanceAudit struct {
	profileID string
	status    int
	changes   func(rows int64) []auditmutation.Change
}

func toggleAudit(profileID, field, id string, allowed bool) allowanceAudit {
	return allowanceAudit{profileID: profileID, status: http.StatusNoContent, changes: func(int64) []auditmutation.Change {
		if allowed {
			return auditmutation.Created(field, id)
		}
		return auditmutation.Removed(field, id)
	}}
}

func copyAudit(profileID string) allowanceAudit {
	return allowanceAudit{profileID: profileID, status: http.StatusOK, changes: func(rows int64) []auditmutation.Change {
		return auditmutation.Created(auditFieldAllowedTitlesAdd, rows)
	}}
}

func (s *TitleAllowances) changeAllowances(ctx context.Context, m userstore.AllowanceManager, audit allowanceAudit, query string, args ...any) (bool, error) {
	n, err := s.changeAllowancesCount(ctx, m, audit, query, args...)
	return n > 0, err
}

// changeAllowancesCount runs one allowance write and, when it changed a row,
// advances the account's access_policy_revision and records its audit row in
// the same transaction, the way every other change to what a profile may see
// does. The audit row is written only on a request that records domain
// actions (an Audited v2 operation). It takes the preference-settings lock,
// then locks the account and the acting manager's profile in that order.
// It refuses the change if the manager's PIN changed since authorization.
func (s *TitleAllowances) changeAllowancesCount(ctx context.Context, m userstore.AllowanceManager, audit allowanceAudit, query string, args ...any) (int64, error) {
	return s.changeAllowancesCountWithHooks(ctx, m, audit, nil, nil, query, args...)
}

func (s *TitleAllowances) changeAllowancesCountWithHooks(ctx context.Context, m userstore.AllowanceManager, audit allowanceAudit, beforeWrite, afterWrite func(context.Context, pgx.Tx) error, query string, args ...any) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("beginning allowance change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A profile edit can hold the manager's profile while it advances the
	// account's policy revision. Serialize with it before locking the account
	// here, or each write can wait for the row the other holds.
	if err := lockPreferenceSettings(ctx, tx, m.UserID); err != nil {
		return 0, err
	}
	if err := auditmutation.LockAccountWithActors(ctx, tx, m.UserID, auditmutation.AccountNoKeyUpdate); err != nil {
		return 0, err
	}
	if err := checkAllowanceManager(ctx, tx, m); err != nil {
		return 0, err
	}
	if beforeWrite != nil {
		if err := beforeWrite(ctx, tx); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("changing allowances: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return 0, nil
	}
	if afterWrite != nil {
		if err := afterWrite(ctx, tx); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE users SET access_policy_revision = access_policy_revision + 1 WHERE id = $1", m.UserID); err != nil {
		return 0, fmt.Errorf("advancing access policy revision: %w", err)
	}
	entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile,
		audit.profileID, audit.status, audit.changes(tag.RowsAffected()))
	if err != nil {
		return 0, fmt.Errorf("recording allowance change: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("committing allowance change: %w", err)
	}
	auditmutation.CommitMutation(ctx, entry)
	return tag.RowsAffected(), nil
}

// checkAllowanceManager locks the acting manager's profile and refuses with
// userstore.ErrAllowanceManagerChanged when it is gone or its PIN changed
// since authorization. An account-level manager (no profile) passes.
func checkAllowanceManager(ctx context.Context, tx pgx.Tx, m userstore.AllowanceManager) error {
	if m.ProfileID == "" {
		return nil
	}
	var current bool
	err := tx.QueryRow(ctx, "SELECT pin_revision = $3 FROM user_profiles WHERE user_id = $1 AND id = $2 FOR UPDATE",
		m.UserID, m.ProfileID, m.PINRevision).Scan(&current)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return userstore.ErrAllowanceManagerChanged
	case err != nil:
		return fmt.Errorf("checking the allowance manager: %w", err)
	case !current:
		return userstore.ErrAllowanceManagerChanged
	}
	return nil
}
