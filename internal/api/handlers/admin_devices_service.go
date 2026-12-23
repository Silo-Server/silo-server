package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// ReadAdminDevices lists every account's devices, in no particular order.
//
// When the user store keeps every account in this handler's database (the
// Postgres provider), the read is a fixed number of statements however many
// accounts there are: one over users and one batch of four over the inventory
// tables. The device list reads it once per page. Otherwise, which is the
// SQLite provider (one database per account), it reads each account's store,
// eight at a time.
func (h *AdminHandler) ReadAdminDevices(ctx context.Context) ([]AdminDeviceSummaryView, error) {
	if h.userRepo == nil || h.storeProv == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Device settings not configured")
	}

	users, err := h.userRepo.List(ctx)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list devices")
	}

	read := h.readDevicesPerAccount
	if h.accountsShareDatabase() {
		read = h.readSharedDevices
	}
	devices, err := read(ctx, users)
	if err != nil {
		slog.ErrorContext(ctx, "admin list devices failed", "component", "api", "error", err)
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list devices")
	}

	return devices, nil
}

// accountsShareDatabase reports whether every account's device rows live in
// this handler's own database, so one statement can read them all.
func (h *AdminHandler) accountsShareDatabase() bool {
	if h.pool == nil {
		return false
	}
	shared, ok := h.storeProv.(interface{ StoresAccountsIn(*pgxpool.Pool) bool })
	return ok && shared.StoresAccountsIn(h.pool)
}

// readSharedDevices is ReadAdminDevices over the shared tables.
func (h *AdminHandler) readSharedDevices(ctx context.Context, users []*models.User) ([]AdminDeviceSummaryView, error) {
	ids := make([]int, len(users))
	for i, user := range users {
		ids[i] = user.ID
	}
	inventories, err := pgstore.NewAccountDevices(h.pool).ReadInventories(ctx, ids)
	if err != nil {
		return nil, err
	}
	devices := make([]AdminDeviceSummaryView, 0, len(users))
	for _, user := range users {
		if inventory := inventories[user.ID]; inventory != nil {
			devices = append(devices, buildAdminDeviceSummaries(user.ID, user.Username, user.Email, inventory.Settings, inventory.Values, inventory.Devices, inventory.ProfileNames)...)
		}
	}
	return devices, nil
}

// readDevicesPerAccount is ReadAdminDevices with a bounded fanout across the
// account stores.
func (h *AdminHandler) readDevicesPerAccount(ctx context.Context, users []*models.User) ([]AdminDeviceSummaryView, error) {
	perUser := make([][]AdminDeviceSummaryView, len(users))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, user := range users {
		g.Go(func() error {
			store, err := h.storeProv.ForUser(gctx, user.ID)
			if err != nil {
				return fmt.Errorf("user store: %w", err)
			}
			entries, err := store.ListAllDeviceSettings(gctx)
			if err != nil {
				return fmt.Errorf("list device settings: %w", err)
			}
			canonicalValues, err := store.ListAllSettingValues(gctx)
			if err != nil {
				return fmt.Errorf("list canonical setting values: %w", err)
			}
			devices, err := listRegisteredDevices(gctx, store)
			if err != nil {
				return fmt.Errorf("list devices: %w", err)
			}
			profileNames, err := listProfileNamesByID(gctx, store)
			if err != nil {
				slog.WarnContext(ctx, "admin list devices profile lookup failed", "component", "api",
					"user_id", user.ID,
					"error", err,
				)
				profileNames = map[string]string{}
			}
			perUser[i] = buildAdminDeviceSummaries(
				user.ID,
				user.Username,
				user.Email,
				entries,
				canonicalValues,
				devices,
				profileNames,
			)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return slices.Concat(perUser...), nil
}

// ReadAdminDevice includes the legacy settings array for bridge compatibility.
// Canonical overrides are read separately through the settings-values service.
func (h *AdminHandler) ReadAdminDevice(ctx context.Context, userIDRawInput, deviceIDInput string) (*AdminDeviceDetailView, error) {
	if h.userRepo == nil || h.storeProv == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Device settings not configured")
	}

	userIDRaw := strings.TrimSpace(userIDRawInput)
	userID, err := strconv.Atoi(userIDRaw)
	if err != nil || userID <= 0 {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Invalid user id")
	}
	deviceID := strings.TrimSpace(deviceIDInput)
	if deviceID == "" {
		return nil, apiError(http.StatusBadRequest, "bad_request", "Device id is required")
	}

	user, err := h.userRepo.GetByID(ctx, userID)
	if err != nil || user == nil {
		return nil, apiError(http.StatusNotFound, "not_found", "User not found")
	}
	store, err := h.storeProv.ForUser(ctx, userID)
	if err != nil {
		return nil, apiError(500, "internal_error", "Failed to access user store")
	}
	if store == nil {
		return nil, apiError(404, "not_found", "User store not found")
	}
	entries, err := store.ListAllDeviceSettings(ctx)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load device")
	}
	canonicalValues, err := store.ListAllSettingValues(ctx)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load device")
	}
	registeredDevices, err := listRegisteredDevices(ctx, store)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to load device")
	}
	profileNames, err := listProfileNamesByID(ctx, store)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to list profiles")
	}

	deviceEntries := make([]userstore.DeviceSettingEntry, 0)
	for _, entry := range entries {
		if entry.DeviceID == deviceID {
			deviceEntries = append(deviceEntries, entry)
		}
	}
	deviceRegistrations := make([]userstore.DeviceEntry, 0)
	for _, entry := range registeredDevices {
		if entry.DeviceID == deviceID {
			deviceRegistrations = append(deviceRegistrations, entry)
		}
	}
	deviceCanonicalValues := make([]userstore.SettingValue, 0)
	for _, value := range canonicalValues {
		if value.Scope == settingscontract.ScopeProfileDevice && value.DeviceID == deviceID {
			deviceCanonicalValues = append(deviceCanonicalValues, value)
		}
	}
	summaries := buildAdminDeviceSummaries(
		user.ID,
		user.Username,
		user.Email,
		deviceEntries,
		deviceCanonicalValues,
		deviceRegistrations,
		profileNames,
	)
	if len(summaries) == 0 {
		return nil, apiError(http.StatusNotFound, "not_found", "Device not found")
	}

	summary := summaries[0]
	return &AdminDeviceDetailView{
		UserID:         user.ID,
		Username:       user.Username,
		Email:          user.Email,
		DeviceID:       summary.DeviceID,
		DeviceName:     summary.DeviceName,
		DevicePlatform: summary.DevicePlatform,
		ClientVersion:  summary.ClientVersion,
		ClientBuild:    summary.ClientBuild,
		OverrideCount:  summary.OverrideCount,
		ProfileCount:   summary.ProfileCount,
		Profiles:       summary.Profiles,
		LastUpdated:    summary.LastUpdated,
		Settings:       buildAdminDeviceSettingsResponse(user.ID, profileNames, deviceEntries).Settings,
	}, nil
}

// AdminUserDeviceView is one device of one account: the fleet summary plus
// when the app last registered it. LastSeenAt is the latest registration of
// the device across profiles and ProfileLastSeenAt the latest per profile, as
// RFC 3339; both are empty when the device is known only from saved settings.
type AdminUserDeviceView struct {
	AdminDeviceSummaryView
	LastSeenAt        string
	ProfileLastSeenAt map[string]string
}

// ReadAdminUserDevices lists one account's devices: every device that
// registered with the app or holds saved per-device settings. A missing
// account is auth.ErrNotFound.
func (h *AdminHandler) ReadAdminUserDevices(ctx context.Context, userID int) ([]AdminUserDeviceView, error) {
	if h.userRepo == nil || h.storeProv == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Device settings not configured")
	}
	user, err := h.userRepo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, auth.ErrNotFound
	}
	return h.readAdminUserDevicesOf(ctx, user)
}

// readAdminUserDevicesOf is ReadAdminUserDevices for an account already read.
func (h *AdminHandler) readAdminUserDevicesOf(ctx context.Context, user *models.User) ([]AdminUserDeviceView, error) {
	userID := user.ID
	store, err := h.storeProv.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("user store: %w", err)
	}
	if store == nil {
		return nil, auth.ErrNotFound
	}
	entries, err := store.ListAllDeviceSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("list device settings: %w", err)
	}
	canonicalValues, err := store.ListAllSettingValues(ctx)
	if err != nil {
		return nil, fmt.Errorf("list canonical setting values: %w", err)
	}
	registered, err := listRegisteredDevices(ctx, store)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	profileNames, err := listProfileNamesByID(ctx, store)
	if err != nil {
		slog.WarnContext(ctx, "admin account devices profile lookup failed", "component", "api", "user_id", userID, "error", err)
		profileNames = map[string]string{}
	}
	summaries := buildAdminDeviceSummaries(user.ID, user.Username, user.Email, entries, canonicalValues, registered, profileNames)

	type seen struct {
		device   time.Time
		profiles map[string]time.Time
	}
	byDevice := make(map[string]*seen)
	for _, entry := range registered {
		deviceID := strings.TrimSpace(entry.DeviceID)
		at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(entry.LastSeenAt))
		if deviceID == "" || err != nil {
			continue
		}
		current, ok := byDevice[deviceID]
		if !ok {
			current = &seen{profiles: make(map[string]time.Time)}
			byDevice[deviceID] = current
		}
		if at.After(current.device) {
			current.device = at
		}
		if profileID := strings.TrimSpace(entry.ProfileID); profileID != "" && at.After(current.profiles[profileID]) {
			current.profiles[profileID] = at
		}
	}
	out := make([]AdminUserDeviceView, 0, len(summaries))
	for _, summary := range summaries {
		view := AdminUserDeviceView{AdminDeviceSummaryView: summary, ProfileLastSeenAt: map[string]string{}}
		if current, ok := byDevice[summary.DeviceID]; ok {
			view.LastSeenAt = current.device.UTC().Format(time.RFC3339Nano)
			for profileID, at := range current.profiles {
				view.ProfileLastSeenAt[profileID] = at.UTC().Format(time.RFC3339Nano)
			}
		}
		out = append(out, view)
	}
	return out, nil
}

// AdminAccountPeerNames is what a peer row of the direct-connection list shows
// of one account: its username and the name of each of its devices by device ID.
// A device with no name is absent from DeviceNames or holds an empty name.
type AdminAccountPeerNames struct {
	Username    string
	DeviceNames map[string]string
}

// ErrPeerNamesIncomplete is returned with the names ReadAdminPeerNames did read
// when, on the per-account read, an account or its devices could not be read.
var ErrPeerNamesIncomplete = errors.New("peer names are incomplete")

// ReadAdminPeerNames reads the names of several accounts for the peer list,
// each equal to what ReadAdminUserDevices and the account's username give. An
// account that does not exist has no entry. On the per-account read, an account
// whose devices cannot be read has an entry with its username and no device
// names, and an account whose read fails has none; either way the call returns
// the names it read together with ErrPeerNamesIncomplete.
//
// When the user store keeps every account in this handler's database (the
// Postgres provider), the read is a fixed number of statements however many
// accounts there are: one over users and one batch of four over the inventory
// tables. Otherwise, which is the SQLite provider (one database per account),
// it reads each account with ReadAdminUserDevices' own reads; the count then
// grows with the accounts, an accepted exception.
func (h *AdminHandler) ReadAdminPeerNames(ctx context.Context, userIDs []int) (map[int]AdminAccountPeerNames, error) {
	if h.userRepo == nil || h.storeProv == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Device settings not configured")
	}
	if h.accountsShareDatabase() {
		return h.readSharedPeerNames(ctx, userIDs)
	}
	names := make(map[int]AdminAccountPeerNames, len(userIDs))
	incomplete := false
	for _, userID := range userIDs {
		user, err := h.userRepo.GetByID(ctx, userID)
		if err != nil || user == nil {
			if err != nil && !errors.Is(err, auth.ErrNotFound) {
				slog.WarnContext(ctx, "peer name account read failed", "component", "api", "user_id", userID, "error", err)
				incomplete = true
			}
			continue
		}
		views, err := h.readAdminUserDevicesOf(ctx, user)
		if err != nil {
			// The account was read, so its row keeps the username; only its device
			// names are missing.
			slog.WarnContext(ctx, "peer name device read failed", "component", "api", "user_id", userID, "error", err)
			names[userID] = AdminAccountPeerNames{Username: user.Username}
			incomplete = true
			continue
		}
		entry := AdminAccountPeerNames{Username: user.Username, DeviceNames: make(map[string]string, len(views))}
		for _, view := range views {
			entry.DeviceNames[view.DeviceID] = view.DeviceName
		}
		names[userID] = entry
	}
	if incomplete {
		return names, ErrPeerNamesIncomplete
	}
	return names, nil
}

// readSharedPeerNames is ReadAdminPeerNames over the shared tables.
func (h *AdminHandler) readSharedPeerNames(ctx context.Context, userIDs []int) (map[int]AdminAccountPeerNames, error) {
	names := make(map[int]AdminAccountPeerNames, len(userIDs))
	if len(userIDs) == 0 {
		return names, nil
	}
	rows, err := h.pool.Query(ctx, `
		SELECT id, COALESCE(username, ''), COALESCE(email, '')
		FROM users
		WHERE id = ANY($1::bigint[])`, userIDs)
	if err != nil {
		return nil, fmt.Errorf("loading peer accounts: %w", err)
	}
	defer rows.Close()
	type account struct{ username, email string }
	accounts := make(map[int]account, len(userIDs))
	for rows.Next() {
		var id int
		var found account
		if err := rows.Scan(&id, &found.username, &found.email); err != nil {
			return nil, fmt.Errorf("scanning peer account: %w", err)
		}
		accounts[id] = found
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loading peer accounts: %w", err)
	}
	rows.Close()
	inventories, err := pgstore.NewAccountDevices(h.pool).ReadInventories(ctx, userIDs)
	if err != nil {
		return nil, fmt.Errorf("loading peer device inventory: %w", err)
	}
	for id, found := range accounts {
		entry := AdminAccountPeerNames{Username: found.username, DeviceNames: map[string]string{}}
		if inventory := inventories[id]; inventory != nil {
			summaries := buildAdminDeviceSummaries(id, found.username, found.email, inventory.Settings, inventory.Values, inventory.Devices, inventory.ProfileNames)
			for _, summary := range summaries {
				entry.DeviceNames[summary.DeviceID] = summary.DeviceName
			}
		}
		names[id] = entry
	}
	return names, nil
}

func (h *AdminHandler) AdminDevicesAvailable() bool {
	return h != nil && h.userRepo != nil && h.storeProv != nil
}
