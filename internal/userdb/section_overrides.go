package userdb

import (
	"context"
	"database/sql"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// ListSectionOverrides returns all section overrides for a profile+scope+library.
func ListSectionOverrides(db *sql.DB, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	return listSectionOverrides(context.Background(), db, profileID, scope, libraryID)
}

// listSectionOverrides is ListSectionOverrides on a database or on the
// connection of an open transaction.
func listSectionOverrides(ctx context.Context, db sqlQueryer, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	query := `SELECT id, profile_id, scope, COALESCE(library_id,''), COALESCE(section_id,''),
		position, hidden, removed, COALESCE(section_type,''), COALESCE(title,''),
		featured, item_limit, COALESCE(config,''),
		COALESCE(is_user_added, 0), COALESCE(user_section_type,''),
		COALESCE(user_config,''), COALESCE(user_title,''),
		created_at, updated_at
		FROM profile_section_overrides
		WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?
		ORDER BY COALESCE(position, 999999)`

	rows, err := db.QueryContext(ctx, query, profileID, scope, libraryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var overrides []userstore.SectionOverride
	for rows.Next() {
		var o userstore.SectionOverride
		if err := rows.Scan(
			&o.ID, &o.ProfileID, &o.Scope, &o.LibraryID, &o.SectionID,
			&o.Position, &o.Hidden, &o.Removed, &o.SectionType, &o.Title,
			&o.Featured, &o.ItemLimit, &o.Config,
			&o.IsUserAdded, &o.UserSectionType, &o.UserConfig, &o.UserTitle,
			&o.CreatedAt, &o.UpdatedAt,
		); err != nil {
			return nil, err
		}
		overrides = append(overrides, o)
	}
	return overrides, rows.Err()
}

// sqlQueryer is a database or a transaction.
type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ListAllSectionOverrides returns all overrides in one account database.
func ListAllSectionOverrides(ctx context.Context, db sqlQueryer) ([]userstore.SectionOverride, error) {
	query := `SELECT id, profile_id, scope, COALESCE(library_id,''), COALESCE(section_id,''),
		position, hidden, removed, COALESCE(section_type,''), COALESCE(title,''),
		featured, item_limit, COALESCE(config,''),
		COALESCE(is_user_added, 0), COALESCE(user_section_type,''),
		COALESCE(user_config,''), COALESCE(user_title,''),
		created_at, updated_at
		FROM profile_section_overrides
		ORDER BY profile_id, scope, COALESCE(library_id,''), COALESCE(position, 999999)`

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var overrides []userstore.SectionOverride
	for rows.Next() {
		var o userstore.SectionOverride
		if err := rows.Scan(
			&o.ID, &o.ProfileID, &o.Scope, &o.LibraryID, &o.SectionID,
			&o.Position, &o.Hidden, &o.Removed, &o.SectionType, &o.Title,
			&o.Featured, &o.ItemLimit, &o.Config,
			&o.IsUserAdded, &o.UserSectionType, &o.UserConfig, &o.UserTitle,
			&o.CreatedAt, &o.UpdatedAt,
		); err != nil {
			return nil, err
		}
		overrides = append(overrides, o)
	}
	return overrides, rows.Err()
}

// SaveSectionOverrides replaces all section overrides for a profile+scope+library.
func SaveSectionOverrides(db *sql.DB, profileID, scope, libraryID string, overrides []userstore.SectionOverride) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(
		`DELETE FROM profile_section_overrides WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?`,
		profileID, scope, libraryID,
	)
	if err != nil {
		return err
	}

	for _, o := range overrides {
		now := nowUTC()
		if err := insertSectionOverride(context.Background(), tx, profileID, scope, libraryID, o, now, now); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// saveScopedSectionOverrides replaces only the entries listed or named by
// writes (see userstore.MergeSectionOverrides) and keeps the rest with the
// fields and stamps they were stored with. It reads the page before it writes,
// so it runs on a BEGIN IMMEDIATE transaction: a deferred one cannot upgrade
// to a writer once another writer changed what it read. A refused merge rolls
// back with nothing written.
func (s *SQLiteUserStore) saveScopedSectionOverrides(ctx context.Context, profileID, scope, libraryID string, listed []string, writes []userstore.SectionOverride, demotions []userstore.SectionOverrideDemotion, hero *userstore.SectionOverrideHero) error {
	return s.withImmediateSettingsTransaction(ctx, func(exec preferenceSettingsExecutor) error {
		stored, err := listSectionOverrides(ctx, exec, profileID, scope, libraryID)
		if err != nil {
			return err
		}
		result, err := userstore.MergeSectionOverrides(stored, listed, writes)
		if err != nil {
			return err
		}
		// The merge returns the kept entries first, then the writes.
		keptCount := len(result) - len(writes)
		now := nowUTC()
		result, err = userstore.ApplyFeaturedDemotions(result, demotions, profileID, scope, libraryID, now, generateUUID)
		if err != nil {
			return err
		}
		if hero != nil {
			userstore.DemoteCompetingHeroes(result, *hero, now)
		}
		if _, err := exec.ExecContext(ctx,
			`DELETE FROM profile_section_overrides WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?`,
			profileID, scope, libraryID,
		); err != nil {
			return err
		}
		for i, o := range result {
			createdAt, updatedAt := now, now
			if i < keptCount {
				createdAt, updatedAt = o.CreatedAt, o.UpdatedAt
			}
			if err := insertSectionOverride(ctx, exec, profileID, scope, libraryID, o, createdAt, updatedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// sqlExecer is a database, a transaction, or a pinned connection.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertSectionOverride stores one entry; an empty ID gets a new UUID.
func insertSectionOverride(ctx context.Context, db sqlExecer, profileID, scope, libraryID string, o userstore.SectionOverride, createdAt, updatedAt string) error {
	id := o.ID
	if id == "" {
		id = generateUUID()
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO profile_section_overrides
			(id, profile_id, scope, library_id, section_id, position, hidden, removed,
			 section_type, title, featured, item_limit, config,
			 is_user_added, user_section_type, user_config, user_title,
			 created_at, updated_at)
		VALUES (?, ?, ?, NULLIF(?,''), NULLIF(?,''), ?, ?, ?,
			NULLIF(?,''), NULLIF(?,''), ?, ?, NULLIF(?,''),
			?, NULLIF(?,''), NULLIF(?,''), NULLIF(?,''),
			?, ?)`,
		id, profileID, scope, libraryID, o.SectionID,
		o.Position, o.Hidden, o.Removed,
		o.SectionType, o.Title, o.Featured, o.ItemLimit, o.Config,
		o.IsUserAdded, o.UserSectionType, o.UserConfig, o.UserTitle,
		createdAt, updatedAt,
	)
	return err
}

// ResetSectionOverrides deletes all overrides for a profile+scope+library.
func ResetSectionOverrides(db *sql.DB, profileID, scope, libraryID string) error {
	_, err := db.Exec(
		`DELETE FROM profile_section_overrides WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?`,
		profileID, scope, libraryID,
	)
	return err
}

// RenameCollectionRows retitles the profile-built rows for one collection
// that still carry its old name (see userstore.RenameCollectionRowTitle), in
// one transaction. Each write checks the row still holds what was read, so a
// row edited in between keeps the edit.
func RenameCollectionRows(ctx context.Context, db *sql.DB, kind, collectionID, oldTitle, newTitle string, visibleTo func(profileID string) bool) error {
	// Read before the transaction: SQLite starts it as a reader, and in WAL
	// mode upgrading it to a writer fails at once when another write landed
	// after the read. The conditional updates below keep the edit instead.
	overrides, err := ListAllSectionOverrides(ctx, db)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, o := range overrides {
		read := o
		if visibleTo != nil && !visibleTo(o.ProfileID) {
			continue
		}
		if !userstore.RenameCollectionRowTitle(&o, kind, collectionID, oldTitle, newTitle) {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE profile_section_overrides SET title = NULLIF(?,''), user_title = NULLIF(?,''), updated_at = ?
			WHERE id = ? AND COALESCE(title,'') = ? AND COALESCE(user_title,'') = ?
			AND COALESCE(section_type,'') = ? AND COALESCE(config,'') = ?
			AND COALESCE(user_section_type,'') = ? AND COALESCE(user_config,'') = ?`,
			o.Title, o.UserTitle, nowUTC(), o.ID, read.Title, read.UserTitle,
			read.SectionType, read.Config, read.UserSectionType, read.UserConfig,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}
