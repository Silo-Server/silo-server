package pgstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func sectionOverridesKey(scope, libraryID string) string {
	return fmt.Sprintf("section_overrides:%s:%s", scope, libraryID)
}

func (s *PostgresUserStore) ListSectionOverrides(ctx context.Context, profileID, scope, libraryID string) ([]userstore.SectionOverride, error) {
	page, err := s.ReadSectionPage(ctx, profileID, scope, libraryID)
	return page.Overrides, err
}

// ListAllSectionOverrides returns every section override stored for this
// account, across profiles and page scopes.
func (s *PostgresUserStore) ListAllSectionOverrides(ctx context.Context) ([]userstore.SectionOverride, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT value
		FROM user_settings
		WHERE user_id = $1 AND starts_with(key, 'section_overrides:')`, s.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []userstore.SectionOverride
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		var overrides []userstore.SectionOverride
		if err := json.Unmarshal([]byte(value), &overrides); err != nil {
			return nil, fmt.Errorf("unmarshaling section overrides: %w", err)
		}
		result = append(result, overrides...)
	}
	return result, rows.Err()
}

// ListSectionFreezes returns the account's freeze records by profile.
func (s *PostgresUserStore) ListSectionFreezes(ctx context.Context) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, "SELECT key, value FROM user_settings WHERE user_id = $1 AND starts_with(key, $2)", s.userID, userstore.SectionFreezePrefix)
	if err != nil {
		return nil, fmt.Errorf("listing section freezes: %w", err)
	}
	defer rows.Close()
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

// ReadSectionPage reads both settings in one query: every read of a Home or
// library page runs it.
func (s *PostgresUserStore) ReadSectionPage(ctx context.Context, profileID, scope, libraryID string) (userstore.SectionPage, error) {
	page, _, err := readSectionPage(ctx, s.pool, s.userID, profileID, scope, libraryID)
	return page, err
}

// readSectionPage returns one profile's page, and the other profiles' entries
// that the same setting holds.
func readSectionPage(ctx context.Context, db preferenceSettingsExecutor, userID int, profileID, scope, libraryID string) (page userstore.SectionPage, others []userstore.SectionOverride, err error) {
	freezeKey := userstore.SectionFreezeKey(profileID)
	rows, err := db.Query(ctx, "SELECT key, value FROM user_settings WHERE user_id = $1 AND key = ANY($2)",
		userID, []string{sectionOverridesKey(scope, libraryID), freezeKey})
	if err != nil {
		return page, nil, fmt.Errorf("reading section page: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return page, nil, fmt.Errorf("reading section page: %w", err)
		}
		if key == freezeKey {
			page.Freeze = value
			continue
		}
		var stored []userstore.SectionOverride
		if err := json.Unmarshal([]byte(value), &stored); err != nil {
			return page, nil, fmt.Errorf("unmarshaling section overrides: %w", err)
		}
		for _, o := range stored {
			if o.ProfileID == profileID {
				page.Overrides = append(page.Overrides, o)
			} else {
				others = append(others, o)
			}
		}
	}
	return page, others, rows.Err()
}

// UpdateSectionOverrides implements userstore.UserStore under
// lockSectionOverrides.
func (s *PostgresUserStore) UpdateSectionOverrides(ctx context.Context, profileID, scope, libraryID string, update func(userstore.SectionPage) ([]userstore.SectionOverride, error)) error {
	return s.withSectionLock(ctx, func(tx pgx.Tx) error {
		page, others, err := readSectionPage(ctx, tx, s.userID, profileID, scope, libraryID)
		if err != nil {
			return err
		}
		next, err := update(page)
		if err != nil {
			return err
		}
		now := nowUTC()
		for _, o := range next {
			o.ProfileID, o.Scope, o.LibraryID = profileID, scope, libraryID
			if o.ID == "" {
				o.ID = generateUUID()
			}
			if o.CreatedAt == "" {
				o.CreatedAt, o.UpdatedAt = now, now
			}
			others = append(others, o)
		}
		var value string
		if len(others) > 0 {
			data, err := json.Marshal(others)
			if err != nil {
				return fmt.Errorf("marshaling section overrides: %w", err)
			}
			value = string(data)
		}
		return writeSectionSetting(ctx, tx, s.userID, sectionOverridesKey(scope, libraryID), value)
	})
}

// ResetSectionOverrides implements userstore.UserStore. One setting holds every
// profile's overrides of the page, so it has to be read to keep the others'.
func (s *PostgresUserStore) ResetSectionOverrides(ctx context.Context, profileID, scope, libraryID string) (userstore.SectionPage, error) {
	var was userstore.SectionPage
	err := s.UpdateSectionOverrides(ctx, profileID, scope, libraryID, func(page userstore.SectionPage) ([]userstore.SectionOverride, error) {
		was = page
		return nil, nil
	})
	return was, err
}

// UpdateSectionFreeze implements userstore.UserStore under
// lockSectionOverrides. Profile deletion takes that lock too, so a switch that
// waited for one finds the profile gone.
func (s *PostgresUserStore) UpdateSectionFreeze(ctx context.Context, profileID string, update func(freeze string) (string, error)) error {
	return s.withSectionLock(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2)", s.userID, profileID).Scan(&exists); err != nil {
			return fmt.Errorf("reading profile for section freeze: %w", err)
		}
		if !exists {
			return nil
		}
		key := userstore.SectionFreezeKey(profileID)
		current, err := getSetting(ctx, tx, s.userID, key)
		if err != nil {
			return err
		}
		next, err := update(current)
		if err != nil || next == current {
			return err
		}
		return writeSectionSetting(ctx, tx, s.userID, key, next)
	})
}

// sectionOverridesAdvisoryClass is the advisory-lock class every writer of an
// account's section overrides takes (see lockSectionOverrides).
const sectionOverridesAdvisoryClass int32 = 0x5345434f // "SECO"

// lockSectionOverrides serializes the account's writers of section overrides
// and freeze records for the rest of tx. Each override setting holds every
// profile's overrides for one scope and library, so a writer reads, merges and
// writes the whole value, and two writers that interleave would lose one
// profile's change. The lock also covers a value that does not exist yet,
// which a row lock cannot.
func lockSectionOverrides(ctx context.Context, tx pgx.Tx, userID int) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", sectionOverridesAdvisoryClass, int32(userID)); err != nil {
		return fmt.Errorf("locking section overrides: %w", err)
	}
	return nil
}

// withSectionLock runs fn in a transaction under lockSectionOverrides. An
// error from fn rolls back and is returned as it is.
func (s *PostgresUserStore) withSectionLock(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning section update: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := lockSectionOverrides(ctx, tx, s.userID); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// writeSectionSetting stores value under key, or deletes the setting when
// value is empty.
func writeSectionSetting(ctx context.Context, tx pgx.Tx, userID int, key, value string) error {
	var err error
	if value == "" {
		_, err = tx.Exec(ctx, "DELETE FROM user_settings WHERE user_id = $1 AND key = $2", userID, key)
	} else {
		_, err = tx.Exec(ctx,
			`INSERT INTO user_settings (user_id, key, value) VALUES ($1, $2, $3)
			 ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value`,
			userID, key, value)
	}
	if err != nil {
		return fmt.Errorf("writing section setting: %w", err)
	}
	return nil
}

// RenameCollectionRows retitles every profile's rows for one collection that
// still carry its old name (see userstore.RenameCollectionRowTitle), in one
// transaction under lockSectionOverrides.
func (s *PostgresUserStore) RenameCollectionRows(ctx context.Context, kind, collectionID, oldTitle, newTitle string, visibleTo func(profileID string) bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning collection row rename: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	err = rewriteSectionOverrides(ctx, tx, s.userID, func(overrides []userstore.SectionOverride) ([]userstore.SectionOverride, bool) {
		changed := false
		for i := range overrides {
			if (visibleTo == nil || visibleTo(overrides[i].ProfileID)) &&
				userstore.RenameCollectionRowTitle(&overrides[i], kind, collectionID, oldTitle, newTitle) {
				overrides[i].UpdatedAt = nowUTC()
				changed = true
			}
		}
		return overrides, changed
	})
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
