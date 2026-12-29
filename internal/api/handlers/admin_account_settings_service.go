package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func (h *SettingValuesHandler) ListAdminAccountSettings(ctx context.Context, userID int, after userstore.SettingIdentity, limit int) ([]SettingValueView, bool, error) {
	return h.ListAdminAccountSettingsFiltered(ctx, userID, userstore.AdminSettingValueFilter{}, after, limit)
}

// ListAdminAccountSettingsFiltered pages the account's stored values that
// match filter, in the same keyset order as the unfiltered page. A filter
// naming a profile that is not on the account is 404, as the admin writes
// answer it.
func (h *SettingValuesHandler) ListAdminAccountSettingsFiltered(ctx context.Context, userID int, filter userstore.AdminSettingValueFilter, after userstore.SettingIdentity, limit int) ([]SettingValueView, bool, error) {
	store, err := h.storeOf(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	pager, ok := store.(userstore.AdminSettingValuePager)
	if !ok {
		return nil, false, apiError(501, "capability_unsupported", "Administrator settings pagination is unavailable")
	}
	if filter.ProfileID != "" {
		profile, err := store.GetProfile(ctx, filter.ProfileID)
		if err != nil {
			return nil, false, &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal, Message: "Failed to load target profile", cause: err}
		}
		if profile == nil {
			return nil, false, apiError(http.StatusNotFound, policyErrorNotFound, "Target profile not found")
		}
	}
	rows, more, pageErr := pager.ListAdminSettingValuesPage(ctx, filter, after, limit)
	if pageErr != nil {
		return nil, false, pageErr
	}
	out := make([]SettingValueView, 0, len(rows))
	for _, row := range rows {
		out = append(out, settingValueToResponse(row))
	}
	return out, more, nil
}

// SettingMemberErrors lists every member of one request that a setting
// operation refused, each a 400 bad_request on its own Field, in request
// order. The *APIError the operation returns is the first of them, with this
// list as its cause, so a renderer that reports every refused member finds
// them with errors.As and one that does not reports the first.
type SettingMemberErrors []*APIError

func (e SettingMemberErrors) Error() string {
	messages := make([]string, 0, len(e))
	for _, err := range e {
		messages = append(messages, err.Field+": "+err.Message)
	}
	return strings.Join(messages, "; ")
}

// memberErrors returns errs as one refusal: nil when errs is empty.
func memberErrors(errs []*APIError) *APIError {
	if len(errs) == 0 {
		return nil
	}
	first := *errs[0]
	return first.WithCause(SettingMemberErrors(errs))
}

// adminIdentityMember is one identity member an admin setting request may
// name beside the key and scope: used reports whether the requested scope
// stores it, and missing is the refusal when the scope uses it and the
// request leaves it out.
type adminIdentityMember struct {
	field   string
	value   string
	used    bool
	missing string
}

// adminSettingIdentity builds the identity an administrator's write or
// delete addresses. Every scope uses exactly the members its stored rows
// carry (account none; profile profile_id; profile_client, profile_device,
// profile_library and profile_series profile_id and one more), and the
// request may name no other: a member the scope does not use is refused
// rather than ignored, so a write meant for a narrower scope never lands on
// a broader one. Every refused member, missing or extra, is reported at its
// own field before any lookup.
func (h *SettingValuesHandler) adminSettingIdentity(ctx context.Context, store userstore.UserStore, req SettingIdentityRequest) (userstore.SettingIdentity, *APIError) {
	key, scope, err := h.keyedScopeFor(req.Key, req.Scope)
	if err != nil {
		return userstore.SettingIdentity{}, err
	}
	if !scope.IsRemote() {
		return userstore.SettingIdentity{}, fieldError(settingFieldScope,
			"scope must be one of account, profile, profile_client, profile_device, profile_library or profile_series")
	}
	identity := userstore.SettingIdentity{Key: key, Scope: scope}
	members := []adminIdentityMember{
		{settingFieldProfileID, req.ProfileID, scope != settingscontract.ScopeAccount, "A target profile is required"},
		{settingFieldClientFamily, req.ClientFamily, scope == settingscontract.ScopeProfileClient,
			"client_family is required for a client override: tv, mobile, tablet, desktop or web"},
		{settingFieldDeviceID, req.DeviceID, scope == settingscontract.ScopeProfileDevice, "device_id is required for a device override"},
		{settingFieldLibraryID, req.LibraryID, scope == settingscontract.ScopeProfileLibrary, "library_id is required for a library override"},
		{settingFieldSeriesID, req.SeriesID, scope == settingscontract.ScopeProfileSeries, "series_id is required for a series override"},
	}
	var refused []*APIError
	for _, m := range members {
		value := strings.TrimSpace(m.value)
		switch {
		case m.used && value == "":
			refused = append(refused, fieldError(m.field, m.missing))
		case !m.used && value != "":
			refused = append(refused, fieldError(m.field,
				m.field+" is not part of a "+string(scope)+" value's identity; drop it or choose the scope that uses it"))
		}
	}
	if family := settingscontract.ClientFamily(strings.TrimSpace(req.ClientFamily)); scope == settingscontract.ScopeProfileClient && family != "" && !family.Valid() {
		refused = append(refused, fieldError(settingFieldClientFamily, "client_family must be one of tv, mobile, tablet, desktop or web"))
	}
	if err := memberErrors(refused); err != nil {
		return userstore.SettingIdentity{}, err
	}

	if scope != settingscontract.ScopeAccount {
		identity.ProfileID = strings.TrimSpace(req.ProfileID)
		profile, err := store.GetProfile(ctx, identity.ProfileID)
		if err != nil {
			return identity, apiError(500, "internal_error", "Failed to load target profile")
		}
		if profile == nil {
			// The field locates the profile in a batch entry; the single
			// writes render the 404 as it is.
			return identity, codedFieldError(http.StatusNotFound, policyErrorNotFound, settingFieldProfileID, "Target profile not found")
		}
	}
	identity.ClientFamily = settingscontract.ClientFamily(strings.TrimSpace(req.ClientFamily))
	identity.DeviceID = strings.TrimSpace(req.DeviceID)
	return h.completeIdentityFor(ctx, req.LibraryID, req.SeriesID, identity)
}

func (h *SettingValuesHandler) SetAdminAccountSetting(ctx context.Context, userID int, req SettingIdentityRequest, value json.RawMessage) (SettingValueView, error) {
	store, err := h.storeOf(ctx, userID)
	if err != nil {
		return SettingValueView{}, err
	}
	identity, err := h.adminSettingIdentity(ctx, store, req)
	if err != nil {
		return SettingValueView{}, err
	}
	result, err := h.writeSettingValue(ctx, store, userID, identity, value, "", req.Device)
	if err != nil {
		return SettingValueView{}, err
	}
	return result.response, nil
}
func (h *SettingValuesHandler) DeleteAdminAccountSetting(ctx context.Context, userID int, req SettingIdentityRequest) error {
	store, err := h.storeOf(ctx, userID)
	if err != nil {
		return err
	}
	identity, err := h.adminSettingIdentity(ctx, store, req)
	if err != nil {
		return err
	}
	if identity.Key == settingskeys.NavShortcuts {
		return fieldError(settingFieldKey, adminNavigationShortcutRepairMessage)
	}
	if err := h.clearSettingValue(ctx, store, userID, identity); err != nil {
		return err
	}
	return nil
}

// AdminEffectiveSettingsQuery is an administrator's effective resolution for
// another account. Everything a session read takes from the request — the
// acting profile, the declared device, the access scope — is named here.
type AdminEffectiveSettingsQuery struct {
	// Keys empty means every remote definition, as on the session read.
	Keys []string
	// ProfileID is the profile to resolve for; the caller has confirmed it is
	// on the account. Empty resolves the account scope and defaults only.
	ProfileID string
	// DeviceID is a registered device of the profile whose profile_device
	// values take part; empty leaves that layer out.
	DeviceID     string
	ClientFamily string
	LibraryIDs   []int
	SeriesIDs    []string
	// Scope is the profile's own access scope: it caps values by policy and
	// filters language suggestions. Nil applies neither.
	Scope *access.Scope
}

func (q AdminEffectiveSettingsQuery) session() EffectiveSettingsQuery {
	return EffectiveSettingsQuery{
		Keys: q.Keys, ActiveProfileID: q.ProfileID, DeviceID: q.DeviceID, ClientFamily: q.ClientFamily,
		LibraryIDs: q.LibraryIDs, SeriesIDs: q.SeriesIDs,
	}
}

// ResolveAdminEffectiveSettings resolves effective values for a profile of
// another account, as ResolveEffectiveSettings does for the caller's own
// profile, under the target profile's scope rather than the caller's.
func (h *SettingValuesHandler) ResolveAdminEffectiveSettings(ctx context.Context, userID int, q AdminEffectiveSettingsQuery) ([]EffectiveSettingValueView, error) {
	store, apiErr := h.storeOf(ctx, userID)
	if apiErr != nil {
		return nil, apiErr
	}
	views, apiErr := h.resolveEffective(ctx, store, q.session(), effectiveViewer{scope: q.Scope, admin: true})
	if apiErr != nil {
		return nil, apiErr
	}
	return views, nil
}

// ResolveAdminEffectiveSettingContexts resolves q's keys under several
// content contexts for a profile of another account, as
// ResolveEffectiveSettingContexts does for the caller's own profile.
func (h *SettingValuesHandler) ResolveAdminEffectiveSettingContexts(ctx context.Context, userID int, q AdminEffectiveSettingsQuery, contexts []EffectiveContextRequest) ([]EffectiveSettingContextView, error) {
	return h.resolveEffectiveSettingContextsAs(ctx, userID, q.session(), contexts, effectiveViewer{scope: q.Scope, admin: true})
}

// MaxAdminSettingBatchEntries bounds one administrator batch write, matching
// the 200-member bound of the other settings batches (keys, contexts, page
// size).
const MaxAdminSettingBatchEntries = 200

// AdminSettingBatchEntry is one entry of an administrator batch write: the
// identity it addresses, as setAdminUserSettingValue takes it, and either the
// value to store there or Delete to clear it.
type AdminSettingBatchEntry struct {
	Identity SettingIdentityRequest
	Value    json.RawMessage
	Delete   bool
}

// SettingBatchEntryError is a batch entry the batch refused: Index is the
// entry's position in the request and Err the refusal a single write of that
// entry would answer. Nothing in the batch was written.
type SettingBatchEntryError struct {
	Index int
	Err   *APIError
}

func (e *SettingBatchEntryError) Error() string {
	return fmt.Sprintf("batch entry %d: %s", e.Index, e.Err.Message)
}

func (e *SettingBatchEntryError) Unwrap() error { return e.Err }

// adminBatchWrite is one validated batch entry, ready to apply inside the
// batch's transaction.
type adminBatchWrite struct {
	identity       userstore.SettingIdentity
	delete         bool
	value          json.RawMessage
	mirror         settingscontract.MirroredWrite
	mirrorIdentity userstore.SettingIdentity
	hasMirror      bool
	// column is the legacy intro-skip column value the entry implies; nil
	// when the entry says nothing about it. A clear writes it only when it
	// removed a row, as clearSettingValue does.
	column json.RawMessage

	stored        *userstore.SettingValue
	removed       bool
	mirrorRemoved bool
}

// prepareAdminBatchWrite validates one entry exactly as the single admin
// write or delete would, without touching the store's values.
func (h *SettingValuesHandler) prepareAdminBatchWrite(ctx context.Context, store userstore.UserStore, entry AdminSettingBatchEntry) (adminBatchWrite, *APIError) {
	identity, apiErr := h.adminSettingIdentity(ctx, store, entry.Identity)
	if apiErr != nil {
		return adminBatchWrite{}, apiErr
	}
	write := adminBatchWrite{identity: identity, delete: entry.Delete, mirrorIdentity: identity}
	if entry.Delete {
		if len(entry.Value) > 0 {
			return adminBatchWrite{}, fieldError(settingFieldValue, "A delete entry carries no value")
		}
		if identity.Key == settingskeys.NavShortcuts {
			return adminBatchWrite{}, fieldError(settingFieldKey, adminNavigationShortcutRepairMessage)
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

// rows are the stored rows the entry changes: its own, and its mirrored
// companion's.
func (w adminBatchWrite) rows() []userstore.SettingIdentity {
	if w.hasMirror {
		return []userstore.SettingIdentity{w.identity, w.mirrorIdentity}
	}
	return []userstore.SettingIdentity{w.identity}
}

// BatchAdminAccountSettings stores and clears several of the account's
// setting values as one transaction: every entry is validated first, a
// refused entry is a *SettingBatchEntryError and nothing is written, and a
// store that cannot apply the batch atomically is 501 capability_unsupported.
// Each entry writes as setAdminUserSettingValue or deleteAdminUserSettingValue
// would, mirrored pairs and the legacy intro-skip column included, except that
// deleting a value that is not stored is a no-op rather than a 404, so
// repeating the batch leaves the same state. Two entries that change the same
// stored row, a mirrored pair's companion included, are refused. The result
// is each addressed value after the batch, in request order.
func (h *SettingValuesHandler) BatchAdminAccountSettings(ctx context.Context, userID int, entries []AdminSettingBatchEntry) ([]ExplicitSettingValueView, error) {
	if len(entries) == 0 {
		return nil, fieldError("entries", "entries must contain at least one entry")
	}
	if len(entries) > MaxAdminSettingBatchEntries {
		return nil, fieldError("entries", fmt.Sprintf("A batch holds at most %d entries", MaxAdminSettingBatchEntries))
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

	writes := make([]adminBatchWrite, 0, len(entries))
	claimed := make(map[userstore.SettingIdentity]int, len(entries))
	for i, entry := range entries {
		write, apiErr := h.prepareAdminBatchWrite(ctx, store, entry)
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
		writes = append(writes, write)
	}

	failed := -1
	err := transactioner.WithSettingMutationTransaction(ctx, "", func(writer userstore.SettingMutationWriter) error {
		for i := range writes {
			failed = i
			if err := applyAdminBatchWrite(ctx, writer, &writes[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if failed >= 0 && (errors.Is(err, userstore.ErrInvalidSettingIdentity) || errors.Is(err, userstore.ErrInvalidSettingValue)) {
			return nil, &SettingBatchEntryError{Index: failed, Err: fieldError(settingFieldValue, err.Error())}
		}
		slog.ErrorContext(ctx, "failed to apply an administrator settings batch",
			"component", "api", "entries", len(writes), "error", err)
		return nil, apiError(http.StatusInternalServerError, policyErrorInternal, "Failed to store the settings")
	}

	out := make([]ExplicitSettingValueView, 0, len(writes))
	for _, write := range writes {
		h.announceAdminBatchWrite(ctx, userID, write)
		identity := write.identity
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

// applyAdminBatchWrite applies one validated entry on the batch's writer.
func applyAdminBatchWrite(ctx context.Context, writer userstore.SettingMutationWriter, write *adminBatchWrite) error {
	if !write.delete {
		stored, err := upsertMirroredPair(ctx, writer, write.identity, write.value, write.mirrorIdentity, write.mirror, write.hasMirror)
		if err != nil {
			return err
		}
		write.stored = stored
		return writeLegacyIntroSkipColumn(ctx, writer, write.identity, write.column)
	}
	removed, err := writer.DeleteSettingValue(ctx, write.identity)
	if err != nil {
		return err
	}
	write.removed = removed
	if write.hasMirror {
		if write.mirrorRemoved, err = writer.DeleteSettingValue(ctx, write.mirrorIdentity); err != nil {
			return err
		}
	}
	if !write.removed && !write.mirrorRemoved {
		return nil
	}
	return writeLegacyIntroSkipColumn(ctx, writer, write.identity, write.column)
}

// announceAdminBatchWrite publishes, audits and notifies one committed entry
// as the single admin write or clear does.
func (h *SettingValuesHandler) announceAdminBatchWrite(ctx context.Context, userID int, write adminBatchWrite) {
	identity := write.identity
	switch {
	case write.stored != nil:
		h.announceSettingChange(ctx, userID, identity, settingsAuditActionSet)
	case write.removed:
		h.announceSettingChange(ctx, userID, identity, settingsAuditActionClear)
	case write.mirrorRemoved:
		// The addressed row was already gone; sweeping its companion is a
		// repair, published so clients stop resolving it.
		publishUserSettingsEvent(ctx, h.EventsHub, userID, identity.ProfileID, write.mirrorIdentity.Key, string(identity.Scope))
	}
}

func (h *SettingValuesHandler) announceSettingChange(ctx context.Context, userID int, identity userstore.SettingIdentity, action string) {
	publishUserSettingsEvent(ctx, h.EventsHub, userID, identity.ProfileID, identity.Key, string(identity.Scope))
	notifyScopeSettingChanged(ctx, h.RecWorker, userID, identity.ProfileID, identity.Key)
	auditSettingsForOther(ctx, settingsAuditRecord{
		Action:          action,
		ActorProfileID:  actingProfileID(ctx),
		TargetProfileID: identity.ProfileID,
		TargetUserID:    userID,
		ClientFamily:    string(identity.ClientFamily),
		DeviceID:        identity.DeviceID,
		Key:             identity.Key,
		Scope:           string(identity.Scope),
	})
}
