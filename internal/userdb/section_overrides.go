package userdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// sectionOverrideColumns are the columns scanSectionOverrides reads.
const sectionOverrideColumns = `id, profile_id, scope, COALESCE(library_id,''), COALESCE(section_id,''),
		position, hidden, removed, COALESCE(section_type,''), COALESCE(title,''),
		featured, item_limit, COALESCE(config,''),
		COALESCE(is_user_added, 0), COALESCE(user_section_type,''),
		COALESCE(user_config,''), COALESCE(user_title,''), COALESCE(section_lock,''),
		created_at, updated_at`

// sqlQueryer is a database or a transaction.
type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanSectionOverrides(rows *sql.Rows) ([]userstore.SectionOverride, error) {
	defer func() { _ = rows.Close() }()
	var overrides []userstore.SectionOverride
	for rows.Next() {
		var o userstore.SectionOverride
		var lock string
		if err := rows.Scan(
			&o.ID, &o.ProfileID, &o.Scope, &o.LibraryID, &o.SectionID,
			&o.Position, &o.Hidden, &o.Removed, &o.SectionType, &o.Title,
			&o.Featured, &o.ItemLimit, &o.Config,
			&o.IsUserAdded, &o.UserSectionType, &o.UserConfig, &o.UserTitle, &lock,
			&o.CreatedAt, &o.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if lock != "" {
			if err := json.Unmarshal([]byte(lock), &o.Lock); err != nil {
				return nil, fmt.Errorf("decoding section lock: %w", err)
			}
		}
		overrides = append(overrides, o)
	}
	return overrides, rows.Err()
}

// ListSectionOverrides returns one profile's section overrides for one page,
// on a database or on the connection of an open transaction.
func ListSectionOverrides(ctx context.Context, db sqlQueryer, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+sectionOverrideColumns+`
		FROM profile_section_overrides
		WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?
		ORDER BY COALESCE(position, 999999)`, profileID, scope, libraryID)
	if err != nil {
		return nil, err
	}
	return scanSectionOverrides(rows)
}

// ListAllSectionOverrides returns all overrides in one account database.
func ListAllSectionOverrides(ctx context.Context, db sqlQueryer) ([]userstore.SectionOverride, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+sectionOverrideColumns+`
		FROM profile_section_overrides
		ORDER BY profile_id, scope, COALESCE(library_id,''), COALESCE(position, 999999)`)
	if err != nil {
		return nil, err
	}
	return scanSectionOverrides(rows)
}

// ListSectionFreezes returns the account's freeze records by profile.
func (s *SQLiteUserStore) ListSectionFreezes(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT key, value FROM user_settings WHERE substr(key, 1, length(?1)) = ?1", userstore.SectionFreezePrefix)
	if err != nil {
		return nil, fmt.Errorf("listing section freezes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	freezes := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("listing section freezes: %w", err)
		}
		freezes[strings.TrimPrefix(key, userstore.SectionFreezePrefix)] = value
	}
	return freezes, rows.Err()
}

// ReadSectionPage implements userstore.UserStore. The two reads need no
// transaction: no write changes both, and each state between them is one the
// profile had.
func (s *SQLiteUserStore) ReadSectionPage(ctx context.Context, profileID, scope, libraryID string) (userstore.SectionPage, error) {
	return readSectionPage(ctx, s.db, profileID, scope, libraryID)
}

type sectionPageReader interface {
	sqlQueryer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func readSectionPage(ctx context.Context, db sectionPageReader, profileID, scope, libraryID string) (page userstore.SectionPage, err error) {
	if page.Freeze, err = sectionFreeze(ctx, db, profileID); err != nil {
		return page, err
	}
	page.Overrides, err = ListSectionOverrides(ctx, db, profileID, scope, libraryID)
	return page, err
}

// sectionFreeze returns the profile's freeze record, empty when it has none.
func sectionFreeze(ctx context.Context, db sectionPageReader, profileID string) (string, error) {
	var freeze string
	err := db.QueryRowContext(ctx, "SELECT value FROM user_settings WHERE key = ?", userstore.SectionFreezeKey(profileID)).Scan(&freeze)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("reading section freeze: %w", err)
	}
	return freeze, nil
}

// UpdateSectionOverrides implements userstore.UserStore. It reads the page
// before it writes, so it runs on a BEGIN IMMEDIATE transaction: a deferred one
// cannot upgrade to a writer once another writer changed what it read.
func (s *SQLiteUserStore) UpdateSectionOverrides(ctx context.Context, profileID, scope, libraryID string, update func(userstore.SectionPage) ([]userstore.SectionOverride, error)) error {
	return s.withImmediateSettingsTransaction(ctx, func(exec preferenceSettingsExecutor) error {
		page, err := readSectionPage(ctx, exec, profileID, scope, libraryID)
		if err != nil {
			return err
		}
		next, err := update(page)
		if err != nil {
			return err
		}
		if err := deleteSectionOverrides(ctx, exec, profileID, scope, libraryID); err != nil {
			return err
		}
		now := nowUTC()
		for _, o := range next {
			if o.CreatedAt == "" {
				o.CreatedAt, o.UpdatedAt = now, now
			}
			if err := insertSectionOverride(ctx, exec, profileID, scope, libraryID, o); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetSectionOverrides implements userstore.UserStore.
func (s *SQLiteUserStore) ResetSectionOverrides(ctx context.Context, profileID, scope, libraryID string) (was userstore.SectionPage, err error) {
	err = s.withImmediateSettingsTransaction(ctx, func(exec preferenceSettingsExecutor) error {
		var err error
		if was, err = readSectionPage(ctx, exec, profileID, scope, libraryID); err != nil {
			slog.WarnContext(ctx, "resetting a page whose saved changes cannot be read", "component", "userdb", "profile_id", profileID, "error", err)
		}
		return deleteSectionOverrides(ctx, exec, profileID, scope, libraryID)
	})
	return was, err
}

func deleteSectionOverrides(ctx context.Context, db sqlExecer, profileID, scope, libraryID string) error {
	_, err := db.ExecContext(ctx,
		`DELETE FROM profile_section_overrides WHERE profile_id = ? AND scope = ? AND COALESCE(library_id,'') = ?`,
		profileID, scope, libraryID)
	return err
}

// UpdateSectionFreeze implements userstore.UserStore.
func (s *SQLiteUserStore) UpdateSectionFreeze(ctx context.Context, profileID string, update func(freeze string) (string, error)) error {
	return s.withImmediateSettingsTransaction(ctx, func(exec preferenceSettingsExecutor) error {
		var exists bool
		if err := exec.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM profiles WHERE id = ?)", profileID).Scan(&exists); err != nil {
			return fmt.Errorf("reading profile for section freeze: %w", err)
		}
		if !exists {
			return nil
		}
		current, err := sectionFreeze(ctx, exec, profileID)
		if err != nil {
			return err
		}
		next, err := update(current)
		if err != nil || next == current {
			return err
		}
		key := userstore.SectionFreezeKey(profileID)
		if next == "" {
			_, err = exec.ExecContext(ctx, "DELETE FROM user_settings WHERE key = ?", key)
		} else {
			_, err = exec.ExecContext(ctx,
				"INSERT INTO user_settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, next)
		}
		if err != nil {
			return fmt.Errorf("writing section freeze: %w", err)
		}
		return nil
	})
}

// sqlExecer is a database, a transaction, or a pinned connection.
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertSectionOverride stores one entry; an empty ID gets a new UUID.
func insertSectionOverride(ctx context.Context, db sqlExecer, profileID, scope, libraryID string, o userstore.SectionOverride) error {
	id := o.ID
	if id == "" {
		id = generateUUID()
	}
	var lock string
	if o.Lock != nil {
		data, err := json.Marshal(o.Lock)
		if err != nil {
			return fmt.Errorf("encoding section lock: %w", err)
		}
		lock = string(data)
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO profile_section_overrides
			(id, profile_id, scope, library_id, section_id, position, hidden, removed,
			 section_type, title, featured, item_limit, config,
			 is_user_added, user_section_type, user_config, user_title, section_lock,
			 created_at, updated_at)
		VALUES (?, ?, ?, NULLIF(?,''), NULLIF(?,''), ?, ?, ?,
			NULLIF(?,''), NULLIF(?,''), ?, ?, NULLIF(?,''),
			?, NULLIF(?,''), NULLIF(?,''), NULLIF(?,''), NULLIF(?,''),
			?, ?)`,
		id, profileID, scope, libraryID, o.SectionID,
		o.Position, o.Hidden, o.Removed,
		o.SectionType, o.Title, o.Featured, o.ItemLimit, o.Config,
		o.IsUserAdded, o.UserSectionType, o.UserConfig, o.UserTitle, lock,
		o.CreatedAt, o.UpdatedAt,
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
