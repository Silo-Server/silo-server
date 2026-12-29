package pgstore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// AccountDevices reads the device inventory of several accounts at once, from
// the shared tables every account's rows live in. It is the cross-account form
// of the four reads an administrator's device list makes on one account's store
// (ListAllDeviceSettings, ListAllSettingValues, ListDevices and ListProfiles),
// and it is its own type, as TitleAllowances is, so a decorated user store
// provider cannot hide it.
type AccountDevices struct {
	pool *pgxpool.Pool
}

// NewAccountDevices returns the inventory read over pool, which must hold the
// accounts' rows (PostgresProvider.StoresAccountsIn).
func NewAccountDevices(pool *pgxpool.Pool) *AccountDevices {
	return &AccountDevices{pool: pool}
}

// DeviceInventory is one account's rows from the four per-store reads, in the
// order each of them returns.
type DeviceInventory struct {
	// Settings are the account's saved per-device settings.
	Settings []userstore.DeviceSettingEntry
	// Values are the account's device-level setting values: the identity and
	// update time of each profile_device row, without the stored value.
	Values []userstore.SettingValue
	// Devices are the account's registered devices.
	Devices []userstore.DeviceEntry
	// ProfileNames maps a profile ID to its trimmed name.
	ProfileNames map[string]string
}

// ReadInventories reads the inventory of every account in userIDs with one
// batch of four statements, however many accounts there are. The result holds
// an entry, possibly empty, for each account that has any row; an account with
// none has no entry, and an empty ID list sends nothing. Each statement is the
// per-store one with user_id = ANY($1) in place of user_id = $1, and a leading
// user_id in its ordering, so each account's rows come in the order its own
// store returns them. Setting values and profiles are narrowed to the rows and
// columns an inventory uses.
func (a *AccountDevices) ReadInventories(ctx context.Context, userIDs []int) (map[int]*DeviceInventory, error) {
	inventories := make(map[int]*DeviceInventory, len(userIDs))
	if len(userIDs) == 0 {
		return inventories, nil
	}
	inventoryOf := func(userID int) *DeviceInventory {
		inventory, ok := inventories[userID]
		if !ok {
			inventory = &DeviceInventory{ProfileNames: map[string]string{}}
			inventories[userID] = inventory
		}
		return inventory
	}

	batch := &pgx.Batch{}
	batch.Queue(
		`SELECT user_id, profile_id, device_id, device_name, device_platform, key, value, updated_at::text
		 FROM user_device_settings
		 WHERE user_id = ANY($1::bigint[])
		 ORDER BY user_id, updated_at DESC, profile_id ASC, key ASC, device_name ASC, device_id ASC`,
		userIDs,
	)
	batch.Queue(`
		SELECT user_id, key, profile_id, device_id, updated_at
		FROM user_setting_values
		WHERE user_id = ANY($1::bigint[]) AND scope = 'profile_device'
		ORDER BY user_id, key, profile_id, device_id`,
		userIDs,
	)
	batch.Queue(
		`SELECT user_id, profile_id, device_id, device_name, device_platform, client_version, client_build, last_seen_at
		 FROM user_devices
		 WHERE user_id = ANY($1::bigint[])
		 ORDER BY user_id, last_seen_at DESC, profile_id ASC, device_name ASC, device_id ASC`,
		userIDs,
	)
	batch.Queue(
		`SELECT user_id, id, name FROM user_profiles WHERE user_id = ANY($1::bigint[]) ORDER BY user_id, created_at ASC`,
		userIDs,
	)

	results := a.pool.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()

	if err := readBatchRows(results, "device settings", func(rows pgx.Rows) error {
		var userID int
		var entry userstore.DeviceSettingEntry
		if err := rows.Scan(&userID, &entry.ProfileID, &entry.DeviceID, &entry.DeviceName, &entry.DevicePlatform, &entry.Key, &entry.Value, &entry.UpdatedAt); err != nil {
			return fmt.Errorf("scanning device setting: %w", err)
		}
		inventory := inventoryOf(userID)
		inventory.Settings = append(inventory.Settings, entry)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readBatchRows(results, "setting values", func(rows pgx.Rows) error {
		var userID int
		var updatedAt time.Time
		value := userstore.SettingValue{SettingIdentity: userstore.SettingIdentity{Scope: settingscontract.ScopeProfileDevice}}
		if err := rows.Scan(&userID, &value.Key, &value.ProfileID, &value.DeviceID, &updatedAt); err != nil {
			return fmt.Errorf("scanning setting value: %w", err)
		}
		value.UpdatedAt = timeToString(updatedAt)
		inventory := inventoryOf(userID)
		inventory.Values = append(inventory.Values, value)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readBatchRows(results, "devices", func(rows pgx.Rows) error {
		var userID int
		var entry userstore.DeviceEntry
		// LastSeenAt is RFC3339 across every store; see ListDevices.
		var lastSeen time.Time
		if err := rows.Scan(&userID, &entry.ProfileID, &entry.DeviceID, &entry.DeviceName, &entry.DevicePlatform, &entry.ClientVersion, &entry.ClientBuild, &lastSeen); err != nil {
			return fmt.Errorf("scanning device: %w", err)
		}
		entry.LastSeenAt = lastSeen.UTC().Format(time.RFC3339Nano)
		inventory := inventoryOf(userID)
		inventory.Devices = append(inventory.Devices, entry)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := readBatchRows(results, "profiles", func(rows pgx.Rows) error {
		var userID int
		var id, name string
		if err := rows.Scan(&userID, &id, &name); err != nil {
			return fmt.Errorf("scanning profile: %w", err)
		}
		inventoryOf(userID).ProfileNames[id] = strings.TrimSpace(name)
		return nil
	}); err != nil {
		return nil, err
	}
	return inventories, nil
}

// readBatchRows reads the next statement's result of a batch and passes each
// row to scan. what names the rows in the "listing <what>" error. A scan error
// is returned as scan gave it, after the rows are closed.
func readBatchRows(results pgx.BatchResults, what string, scan func(pgx.Rows) error) error {
	rows, err := results.Query()
	if err != nil {
		return fmt.Errorf("listing %s: %w", what, err)
	}
	for rows.Next() {
		if err := scan(rows); err != nil {
			rows.Close()
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("listing %s: %w", what, err)
	}
	return nil
}
