package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/access/review"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const preferenceSettingsAdvisoryClass int32 = 0x53494c4f // "SILO"

// preferenceSettingsExecutor is implemented by both pgxpool.Pool and pgx.Tx.
// Keeping the SQL helpers on this narrow interface lets ordinary store calls
// and the atomic legacy/canonical synchronization path share the same queries.
type preferenceSettingsExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type preferenceSettingsTx struct {
	exec   preferenceSettingsExecutor
	userID int
	// defaults is the store's administrator defaults (adminDefaults).
	defaults settingsresolve.ServerSettings
}

var _ userstore.PreferenceSettingsTransactioner = (*PostgresUserStore)(nil)

// LockAccountForImport takes, in tx, the account-level locks every import
// takes before touching data (userdata.Preparer): the preference-settings
// lock (profile creation, setting mutations), then the section-override lock
// (section override writes, profile deletion). Profile deletion takes the
// section-override lock before deleting a profile's rows, so an import that
// holds it first can never wait on deletion while holding rows it needs.
func LockAccountForImport(ctx context.Context, tx pgx.Tx, userID int) error {
	if err := lockPreferenceSettings(ctx, tx, userID); err != nil {
		return err
	}
	return lockSectionOverrides(ctx, tx, userID)
}

// lockPreferenceSettings takes, in tx, the account lock
// WithPreferenceSettingsTransaction takes. The id is cast in SQL, which is
// the same key as the int32 the other callers pass.
func lockPreferenceSettings(ctx context.Context, tx pgx.Tx, userID int) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2::integer)", preferenceSettingsAdvisoryClass, userID); err != nil {
		return fmt.Errorf("locking the account's preference settings: %w", err)
	}
	return nil
}

func (s *PostgresUserStore) WithPreferenceSettingsTransaction(
	ctx context.Context,
	fn func(userstore.PreferenceSettingsWriter) error,
) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning preference settings transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := review.Lock(ctx, tx); err != nil {
		return err
	}
	// Serialize preference planning, profile creation and canonical setting
	// mutations for this account across every server replica.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)",
		preferenceSettingsAdvisoryClass, int32(s.userID)); err != nil {
		return fmt.Errorf("locking preference settings transaction: %w", err)
	}

	if err := fn(&preferenceSettingsTx{exec: tx, userID: s.userID, defaults: s.adminDefaults}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing preference settings transaction: %w", err)
	}
	return nil
}

var _ userstore.AuditedProfileWriter = (*preferenceSettingsTx)(nil)

// AuditTx is the PostgreSQL transaction WithPreferenceSettingsTransaction
// runs the writer in.
func (tx *preferenceSettingsTx) AuditTx() pgx.Tx {
	pgTx, _ := tx.exec.(pgx.Tx)
	return pgTx
}

// GetProfile reads a profile inside the writer's transaction.
func (tx *preferenceSettingsTx) GetProfile(ctx context.Context, id string) (*userstore.Profile, error) {
	return getProfile(ctx, tx.exec, tx.userID, id)
}

func (tx *preferenceSettingsTx) ListProfileNames(ctx context.Context) ([]userstore.ProfileName, error) {
	rows, err := tx.exec.Query(ctx, "SELECT id, name FROM user_profiles WHERE user_id = $1 ORDER BY created_at, id", tx.userID)
	if err != nil {
		return nil, fmt.Errorf("listing profile names: %w", err)
	}
	defer rows.Close()
	var out []userstore.ProfileName
	for rows.Next() {
		var p userstore.ProfileName
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			return nil, fmt.Errorf("scanning profile name: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (tx *preferenceSettingsTx) ListProfileIDs(ctx context.Context) ([]string, error) {
	rows, err := tx.exec.Query(ctx,
		"SELECT id FROM user_profiles WHERE user_id = $1 ORDER BY created_at, id", tx.userID)
	if err != nil {
		return nil, fmt.Errorf("listing profile ids: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning profile id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (tx *preferenceSettingsTx) NewProfileSubtitles(ctx context.Context) (string, error) {
	var raw string
	err := tx.exec.QueryRow(ctx, "SELECT COALESCE((SELECT value FROM server_settings WHERE key = $1), '')", settingscontract.NewProfileSubtitlesKey).Scan(&raw)
	return raw, err
}

func (tx *preferenceSettingsTx) CreateProfile(ctx context.Context, profile userstore.Profile) error {
	return createProfile(ctx, tx.exec, tx.userID, profile)
}

func (tx *preferenceSettingsTx) ListSettings(ctx context.Context) ([]userstore.SettingEntry, error) {
	rows, err := tx.exec.Query(ctx,
		"SELECT key, value FROM user_settings WHERE user_id = $1 ORDER BY key", tx.userID)
	if err != nil {
		return nil, fmt.Errorf("listing settings: %w", err)
	}
	defer rows.Close()
	var entries []userstore.SettingEntry
	for rows.Next() {
		var entry userstore.SettingEntry
		if err := rows.Scan(&entry.Key, &entry.Value); err != nil {
			return nil, fmt.Errorf("scanning setting: %w", err)
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (tx *preferenceSettingsTx) UpdateProfile(
	ctx context.Context,
	id string,
	u userstore.UpdateProfileInput,
) error {
	update := func() error { return updateProfile(ctx, tx.exec, tx.userID, id, u) }
	if pgTx := tx.AuditTx(); pgTx != nil {
		return review.Run(ctx, pgTx, update)
	}
	return update()
}

func (tx *preferenceSettingsTx) SetSubtitlePreference(ctx context.Context, pref userstore.SubtitlePreference) error {
	return setSubtitlePreference(ctx, tx.exec, tx.userID, pref)
}

func (tx *preferenceSettingsTx) DeleteSubtitlePreference(ctx context.Context, profileID, seriesID string) error {
	return deleteSubtitlePreference(ctx, tx.exec, tx.userID, profileID, seriesID)
}

func (tx *preferenceSettingsTx) SetAudioPreference(ctx context.Context, pref userstore.AudioPreference) error {
	return setAudioPreference(ctx, tx.exec, tx.userID, pref)
}

func (tx *preferenceSettingsTx) DeleteAudioPreference(ctx context.Context, profileID, seriesID string) error {
	return deleteAudioPreference(ctx, tx.exec, tx.userID, profileID, seriesID)
}

func (tx *preferenceSettingsTx) UpsertLibraryPlaybackPreference(ctx context.Context, pref userstore.LibraryPlaybackPreference) error {
	return upsertLibraryPlaybackPreference(ctx, tx.exec, tx.userID, pref)
}

func (tx *preferenceSettingsTx) DeleteLibraryPlaybackPreference(ctx context.Context, profileID string, libraryID int) error {
	return deleteLibraryPlaybackPreference(ctx, tx.exec, tx.userID, profileID, libraryID)
}

func (tx *preferenceSettingsTx) GetSettingValue(ctx context.Context, id userstore.SettingIdentity) (*userstore.SettingValue, error) {
	return getSettingValue(ctx, tx.exec, tx.userID, id)
}

func (tx *preferenceSettingsTx) SetSetting(ctx context.Context, key, value string) error {
	_, err := tx.exec.Exec(ctx,
		`INSERT INTO user_settings (user_id, key, value) VALUES ($1, $2, $3)
		 ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value`,
		tx.userID, key, value,
	)
	if err != nil {
		return fmt.Errorf("setting %q: %w", key, err)
	}
	return nil
}

func (tx *preferenceSettingsTx) DeleteSetting(ctx context.Context, key string) error {
	_, err := tx.exec.Exec(ctx, "DELETE FROM user_settings WHERE user_id = $1 AND key = $2", tx.userID, key)
	if err != nil {
		return fmt.Errorf("deleting setting %q: %w", key, err)
	}
	return nil
}

func (tx *preferenceSettingsTx) SetDeviceSetting(ctx context.Context, entry userstore.DeviceSettingEntry) error {
	if _, err := tx.exec.Exec(ctx, `INSERT INTO user_devices
		(user_id, profile_id, device_id, device_name, device_platform, last_seen_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT(user_id, profile_id, device_id) DO UPDATE SET
			device_name = CASE WHEN excluded.device_name <> '' THEN excluded.device_name ELSE user_devices.device_name END,
			device_platform = CASE WHEN excluded.device_platform <> '' THEN excluded.device_platform ELSE user_devices.device_platform END,
			last_seen_at = NOW()`,
		tx.userID, entry.ProfileID, entry.DeviceID, entry.DeviceName, entry.DevicePlatform); err != nil {
		return fmt.Errorf("registering device %q: %w", entry.DeviceID, err)
	}
	_, err := tx.exec.Exec(ctx, `INSERT INTO user_device_settings
		(user_id, profile_id, device_id, key, value, device_name, device_platform, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT(user_id, profile_id, device_id, key) DO UPDATE SET
			value = excluded.value, device_name = excluded.device_name,
			device_platform = excluded.device_platform, updated_at = NOW()`,
		tx.userID, entry.ProfileID, entry.DeviceID, entry.Key, entry.Value,
		entry.DeviceName, entry.DevicePlatform,
	)
	if err != nil {
		return fmt.Errorf("setting device setting %q for device %q: %w", entry.Key, entry.DeviceID, err)
	}
	return nil
}

func (tx *preferenceSettingsTx) DeleteDeviceSetting(ctx context.Context, profileID, deviceID, key string) error {
	_, err := tx.exec.Exec(ctx,
		"DELETE FROM user_device_settings WHERE user_id = $1 AND profile_id = $2 AND device_id = $3 AND key = $4",
		tx.userID, profileID, deviceID, key,
	)
	if err != nil {
		return fmt.Errorf("deleting device setting %q for device %q: %w", key, deviceID, err)
	}
	return nil
}

func (tx *preferenceSettingsTx) UpsertSettingValue(
	ctx context.Context,
	id userstore.SettingIdentity,
	value json.RawMessage,
) (*userstore.SettingValue, error) {
	return upsertSettingValue(ctx, tx.exec, tx.userID, tx.defaults, id, value)
}

func (tx *preferenceSettingsTx) DeleteSettingValue(ctx context.Context, id userstore.SettingIdentity) (bool, error) {
	return deleteSettingValue(ctx, tx.exec, tx.userID, tx.defaults, id)
}

func (tx *preferenceSettingsTx) CheckProfilePINRevision(ctx context.Context, id string, revision int64) (bool, error) {
	var matches bool
	err := tx.exec.QueryRow(ctx, "SELECT pin_revision = $3 FROM user_profiles WHERE user_id = $1 AND id = $2 FOR UPDATE", tx.userID, id, revision).Scan(&matches)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return matches, err
}
