package audiobooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// ABSEreaderDeviceStore persists the e-reader devices Audiobookshelf users
// save for themselves (abs_ereader_devices), one list per account profile.
type ABSEreaderDeviceStore struct {
	Pool *pgxpool.Pool
}

var _ abs.EreaderDeviceStore = (*ABSEreaderDeviceStore)(nil)

// ListDevices returns the principal's devices, empty when none.
func (s *ABSEreaderDeviceStore) ListDevices(ctx context.Context, userID, profileID string) ([]abs.EreaderDevice, error) {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return nil, fmt.Errorf("abs_ereader_device_store: invalid user id %q: %w", userID, err)
	}
	var raw []byte
	err = s.Pool.QueryRow(ctx, `
		SELECT devices FROM abs_ereader_devices
		 WHERE user_id = $1
		   AND COALESCE(profile_id, '00000000-0000-0000-0000-000000000000'::uuid)
		       = COALESCE($2::uuid, '00000000-0000-0000-0000-000000000000'::uuid)`,
		uid, profileArg(profileID)).Scan(&raw)
	out := []abs.EreaderDevice{}
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("abs_ereader_device_store: list: %w", err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("abs_ereader_device_store: decode: %w", err)
	}
	return out, nil
}

// ReplaceDevices stores devices as the principal's whole list.
func (s *ABSEreaderDeviceStore) ReplaceDevices(ctx context.Context, userID, profileID string, devices []abs.EreaderDevice) error {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		return fmt.Errorf("abs_ereader_device_store: invalid user id %q: %w", userID, err)
	}
	if devices == nil {
		devices = []abs.EreaderDevice{}
	}
	raw, _ := json.Marshal(devices)
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO abs_ereader_devices (user_id, profile_id, devices, updated_at)
		VALUES ($1, $2::uuid, $3, now())
		ON CONFLICT (user_id, COALESCE(profile_id, '00000000-0000-0000-0000-000000000000'::uuid))
		DO UPDATE SET devices = EXCLUDED.devices, updated_at = now()`,
		uid, profileArg(profileID), raw)
	if err != nil {
		return fmt.Errorf("abs_ereader_device_store: replace: %w", err)
	}
	return nil
}
