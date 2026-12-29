package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// MaxUserSettingBatchEntries caps entries per PUT /api/v2/settings/values/batch.
const MaxUserSettingBatchEntries = MaxAdminSettingBatchEntries

// UserSettingBatchEntry is one write or clear in a self-service settings batch.
type UserSettingBatchEntry struct {
	Identity SettingIdentityRequest
	Value    json.RawMessage
	Delete   bool
}

type userBatchPreparedWrite struct {
	write  adminBatchWrite
	device DeviceMetadata
}

// BatchSettingValues validates every entry through self-service sessionIdentity
// (defaulting to X-Profile-Id, enforcing mayActFor on sibling profiles, and
// verifying device ownership), then applies all entries inside a single atomic
// transaction. Nothing is written if any entry fails validation or authorization.
func (h *SettingValuesHandler) BatchSettingValues(
	ctx context.Context,
	userID int,
	entries []UserSettingBatchEntry,
) ([]ExplicitSettingValueView, error) {
	if len(entries) == 0 {
		return nil, fieldError("entries", "entries must contain at least one entry")
	}
	if len(entries) > MaxUserSettingBatchEntries {
		return nil, fieldError("entries", fmt.Sprintf("A batch holds at most %d entries", MaxUserSettingBatchEntries))
	}
	store, apiErr := h.storeOf(ctx, userID)
	if apiErr != nil {
		return nil, apiErr
	}
	transactioner, ok := store.(userstore.SettingMutationTransactioner)
	if !ok {
		return nil, apiError(http.StatusNotImplemented, "capability_unsupported",
			"This account's settings store cannot apply a batch atomically")
	}

	prepared := make([]userBatchPreparedWrite, 0, len(entries))
	claimed := make(map[userstore.SettingIdentity]int, len(entries))
	for i, entry := range entries {
		write, apiErr := h.prepareSessionBatchWrite(ctx, store, entry)
		if apiErr != nil {
			return nil, &SettingBatchEntryError{Index: i, Err: apiErr}
		}
		for _, row := range write.rows() {
			if prior, taken := claimed[row]; taken {
				return nil, &SettingBatchEntryError{Index: i, Err: fieldError(settingFieldKey,
					fmt.Sprintf("Entry %d already changes this stored value; send one entry per value", prior))}
			}
			claimed[row] = i
		}
		prepared = append(prepared, userBatchPreparedWrite{write: write, device: entry.Identity.Device})
	}

	failed := -1
	err := transactioner.WithSettingMutationTransaction(ctx, "", func(writer userstore.SettingMutationWriter) error {
		for i := range prepared {
			failed = i
			if err := applyAdminBatchWrite(ctx, writer, &prepared[i].write); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if failed >= 0 && (errors.Is(err, userstore.ErrInvalidSettingIdentity) || errors.Is(err, userstore.ErrInvalidSettingValue)) {
			return nil, &SettingBatchEntryError{Index: failed, Err: fieldError(settingFieldValue, err.Error())}
		}
		slog.ErrorContext(ctx, "failed to apply a self-service settings batch",
			"component", "api", "entries", len(prepared), "error", err)
		return nil, apiError(http.StatusInternalServerError, policyErrorInternal, "Failed to store the settings")
	}

	acting := actingProfileID(ctx)
	out := make([]ExplicitSettingValueView, 0, len(prepared))
	for _, item := range prepared {
		write := item.write
		identity := write.identity
		if write.stored != nil && identity.Scope == settingscontract.ScopeProfileDevice {
			if identity.DeviceID == item.device.DeviceID && identity.ProfileID == acting {
				h.DeviceSightings.Record(ctx, store, identity.ProfileID, item.device)
			}
		}
		h.announceAdminBatchWrite(ctx, userID, write)
		view := ExplicitSettingValueView{
			Key: identity.Key, Scope: string(identity.Scope), ProfileID: identity.ProfileID,
			ClientFamily: string(identity.ClientFamily), DeviceID: identity.DeviceID,
			LibraryID: identity.LibraryID, SeriesID: identity.SeriesID,
		}
		if write.stored != nil {
			view.IsSet = true
			view.Value = write.stored.Value
			view.Revision = write.stored.Revision
			view.UpdatedAt = write.stored.UpdatedAt
		}
		out = append(out, view)
	}
	return out, nil
}

func (h *SettingValuesHandler) prepareSessionBatchWrite(
	ctx context.Context,
	store userstore.UserStore,
	entry UserSettingBatchEntry,
) (adminBatchWrite, *APIError) {
	identity, apiErr := h.sessionIdentity(ctx, store, entry.Identity)
	if apiErr != nil {
		return adminBatchWrite{}, apiErr
	}
	if identity.Key == settingskeys.NavShortcuts {
		return adminBatchWrite{}, codedFieldError(http.StatusBadRequest, settingErrorAtomicRequired,
			settingFieldKey, navigationShortcutAtomicUpdateMessage)
	}
	write := adminBatchWrite{identity: identity, delete: entry.Delete, mirrorIdentity: identity}
	if entry.Delete {
		if len(entry.Value) > 0 {
			return adminBatchWrite{}, fieldError(settingFieldValue, "A delete entry carries no value")
		}
		write.mirrorIdentity.Key, write.hasMirror = settingscontract.MirrorKey(identity.Key)
		write.column = h.legacyIntroSkipColumnCleared(identity.Key)
		return write, nil
	}
	def, apiErr := h.definition(identity.Key)
	if apiErr != nil {
		return adminBatchWrite{}, apiErr
	}
	if len(entry.Value) == 0 {
		return adminBatchWrite{}, fieldError(settingFieldValue, "value is required unless the entry deletes")
	}
	normalized, err := def.ValueSchema.NormalizeValue(entry.Value, settingscontract.ObjectSchemas())
	if err != nil {
		return adminBatchWrite{}, codedFieldError(http.StatusBadRequest, settingErrorInvalidValue, settingFieldValue, err.Error())
	}
	mirror, hasMirror, err := settingscontract.MirrorWrite(identity.Key, normalized)
	if err != nil {
		slog.ErrorContext(ctx, "settings mirror could not convert a normalized value",
			"component", "api", "key", identity.Key, "error", err)
		return adminBatchWrite{}, apiError(http.StatusInternalServerError, policyErrorInternal, "Failed to store the setting")
	}
	write.value = normalized
	write.mirror, write.hasMirror = mirror, hasMirror
	write.mirrorIdentity.Key = mirror.Key
	write.column = legacyIntroSkipColumnWrite(identity.Key, normalized, mirror, hasMirror)
	return write, nil
}
