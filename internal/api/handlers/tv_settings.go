package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const tvSettingsBadRequestCode = "bad_request"

// TVSettingsStore is the settings store the TV settings are kept in.
type TVSettingsStore interface {
	tv.SettingsStore
	UpdateAtomic(ctx context.Context, update func(current map[string]string) (map[string]string, error)) error
}

// tvSettingsTxStore is a settings store that writes in a transaction the
// update can write in too: a change of the access mode is audited in it.
// The server's store is one; a store without it records no audit row.
type tvSettingsTxStore interface {
	UpdateAtomicInTransaction(ctx context.Context, update func(current map[string]string, tx pgx.Tx) (map[string]string, error)) error
}

// TVSettingsHandler serves the TV capability and the server's TV settings.
type TVSettingsHandler struct {
	store     TVSettingsStore
	reader    *tv.SettingsReader
	projector *tv.Projector
	// startSchedules, when set, starts a build of every channel's timeline.
	startSchedules func()
	events         *tv.Events
	// liveReady, when set, says the live core is in this build and started.
	liveReady func() bool
	// liveTurnedOn, when set, is told that live channels were just turned
	// on.
	liveTurnedOn func(context.Context)
	// written, when set, is told of every write once it is committed.
	written    func(context.Context)
	accessRepo *tv.Repository
	// importDir is the server's TV import directory (livetv.ImportDirEnv).
	importDir string
	// programImages and checkProgramImageDir are SetProgramImages'.
	programImages        TVProgramImageStorage
	checkProgramImageDir func(ctx context.Context, dir string) error
}

// SetAccessRepository supplies the allowance counts for the access preview.
func (h *TVSettingsHandler) SetAccessRepository(repo *tv.Repository) { h.accessRepo = repo }

func (h *TVSettingsHandler) adminSettings(ctx context.Context, settings tv.Settings, tx pgx.Tx) (tv.AdminSettings, error) {
	out := tv.AdminSettings{Settings: settings, ImportDir: h.importDir}
	repo := h.accessRepo
	if repo == nil {
		return out, nil
	}
	if tx != nil {
		repo = repo.WithTx(tx)
	}
	var err error
	if out.RestrictedAccess, err = repo.RestrictedAccessCounts(ctx); err != nil {
		return out, err
	}
	out.UnratedLiveChannels, err = repo.UnratedLiveChannels(ctx)
	return out, err
}

// SetSettingsWritten installs what is told of every settings write once it
// is committed, before the write answers, on the request's goroutine and
// outside the write's transaction: a cache of the settings on this server
// reads the table back then, so the next request sees the write. It reads
// the table rather than keep the written value, because two writes may
// tell it in another order than they committed. It may block for one
// bounded read.
func (h *TVSettingsHandler) SetSettingsWritten(told func(context.Context)) { h.written = told }

// SetLiveTurnedOn installs what is told when a settings write turns live
// channels on: tv.live_enabled with tv.enabled, whichever of the two the
// write changed. It is called after the write is stored, on the request's
// goroutine with a context that outlives the request, and must not block:
// the live core hands it on to its parts on goroutines of its own.
func (h *TVSettingsHandler) SetLiveTurnedOn(told func(context.Context)) { h.liveTurnedOn = told }

// SetEvents installs where the handler tells connections that TV channels
// were turned on or off. Without it nothing is published.
func (h *TVSettingsHandler) SetEvents(events *tv.Events) { h.events = events }

// SetScheduleStarter installs what starts a build of every scheduled
// channel's timeline. It is called when TV channels are turned on, so the
// guide has programs at once instead of after the next hourly run. It must
// not block: the settings write has already answered.
func (h *TVSettingsHandler) SetScheduleStarter(start func()) { h.startSchedules = start }

// SetLiveReady installs what says that the live core is in this build and
// started. Without it the capability never lists live channels, whatever
// the settings say.
func (h *TVSettingsHandler) SetLiveReady(ready func() bool) { h.liveReady = ready }

func NewTVSettingsHandler(store TVSettingsStore) *TVSettingsHandler {
	return &TVSettingsHandler{store: store, reader: tv.NewSettingsReader(store), importDir: os.Getenv(livetv.ImportDirEnv)}
}

// TVEnabled reports whether TV channels are turned on for the server.
func (h *TVSettingsHandler) TVEnabled(ctx context.Context) (bool, error) {
	return h.reader.Enabled(ctx)
}

// TVCapability reports what TV channels can do on this server.
func (h *TVSettingsHandler) TVCapability(ctx context.Context) (tv.Capability, error) {
	settings, err := h.reader.Settings(ctx)
	if err != nil {
		return tv.Capability{}, err
	}
	return tv.CapabilityOf(settings, h.liveReady != nil && h.liveReady()), nil
}

// SetProjector installs the per-profile projection the capability answers
// from. Without one no profile is allowed TV channels.
func (h *TVSettingsHandler) SetProjector(projector *tv.Projector) { h.projector = projector }

// TVProfileCapability reports what capability means for the scope's profile.
func (h *TVSettingsHandler) TVProfileCapability(ctx context.Context, scope access.Scope, capability tv.Capability) (tv.ProfileCapability, error) {
	if h.projector == nil {
		return tv.ProfileCapability{}, nil
	}
	return h.projector.ProfileCapability(ctx, scope, capability)
}

// ReadAdminTVSettings reads the settings, defaults included.
func (h *TVSettingsHandler) ReadAdminTVSettings(ctx context.Context) (tv.AdminSettings, error) {
	settings, err := h.reader.Settings(ctx)
	if err != nil {
		return tv.AdminSettings{}, err
	}
	out, err := h.adminSettings(ctx, settings, nil)
	if err != nil {
		return tv.AdminSettings{}, err
	}
	out.GuideRatedLiveChannels = h.guideRatedLiveChannels(ctx)
	return out, nil
}

// guideRatedWait is how long the settings wait for the ratings of the guide.
const guideRatedWait = 2 * time.Second

// guideRatedLiveChannels counts them for the settings, nil when they cannot
// be read in time: the settings are worth showing without. It may wait for a
// read that needs a database connection, so it is called outside a
// transaction.
func (h *TVSettingsHandler) guideRatedLiveChannels(ctx context.Context) *int {
	if h.accessRepo == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, guideRatedWait)
	defer cancel()
	n, err := h.accessRepo.GuideRatedLiveChannels(ctx)
	if err != nil {
		slog.WarnContext(ctx, "the live channels a guide gives ratings could not be counted", "component", "tv", "error", err)
		return nil
	}
	return &n
}

// UpdateAdminTVSettings merges patch into the settings under the settings
// write lock. guard sees the settings the lock holds and may refuse the
// write; its error is returned as it is. A value outside its bounds answers
// a 400 naming the field.
func (h *TVSettingsHandler) UpdateAdminTVSettings(ctx context.Context, patch tv.SettingsPatch, guard func(tv.AdminSettings) error) (tv.AdminSettings, error) {
	var (
		updated            tv.AdminSettings
		guardErr, patchErr error
		enabledWritten     bool
		before             tv.Settings
		audit              *auditmutation.Entry
	)
	if err := h.checkProgramImages(ctx, patch); err != nil {
		return tv.AdminSettings{}, err
	}
	update := func(all map[string]string, tx pgx.Tx) (map[string]string, error) {
		// Count in the same transaction, before any changes can commit.
		// The preview depends only on accounts and allowances.
		current, err := h.adminSettings(ctx, tv.SettingsFromStored(all), tx)
		if err != nil {
			return nil, err
		}
		updated = current
		before = current.Settings
		if guard != nil {
			if guardErr = guard(current); guardErr != nil {
				return nil, guardErr
			}
		}
		if updated.Settings, patchErr = current.Apply(patch); patchErr != nil {
			return nil, patchErr
		}
		// Store explicit choices even at the default. Omitted settings
		// continue to follow changes to the default.
		stored := updated.Stored()
		values := map[string]string{}
		for _, name := range patch.Names() {
			if row, ok := all[name]; !ok || row != stored[name] {
				values[name] = stored[name]
			}
		}
		_, enabledWritten = values[tv.SettingEnabled]
		if len(values) == 0 {
			return nil, nil
		}
		if updated.AccessMode != current.AccessMode && tx != nil {
			if err := auditmutation.LockActors(ctx, tx); err != nil {
				return nil, err
			}
			if audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVAccessModeChanged, auditmutation.TargetTVAccess,
				auditmutation.TVAccessModeTarget, http.StatusOK, auditmutation.Changes(
					map[string]any{"access_mode": string(current.AccessMode)}, map[string]any{"access_mode": string(updated.AccessMode)})); err != nil {
				return nil, err
			}
		}
		return values, nil
	}
	var err error
	if txStore, ok := h.store.(tvSettingsTxStore); ok {
		err = txStore.UpdateAtomicInTransaction(ctx, update)
	} else {
		err = h.store.UpdateAtomic(ctx, func(all map[string]string) (map[string]string, error) { return update(all, nil) })
	}
	switch {
	case guardErr != nil:
		return tv.AdminSettings{}, guardErr
	case patchErr != nil:
		if field, ok := errors.AsType[*tv.SettingsFieldError](patchErr); ok {
			return tv.AdminSettings{}, &APIError{Status: http.StatusBadRequest, Code: tvSettingsBadRequestCode, Field: field.Setting, Message: field.Detail()}
		}
		return tv.AdminSettings{}, patchErr
	case err != nil:
		return tv.AdminSettings{}, err
	}
	if audit != nil {
		auditmutation.CommitMutation(ctx, audit)
	}
	h.settingsCommitted(ctx, before, updated.Settings, enabledWritten)
	updated.GuideRatedLiveChannels = h.guideRatedLiveChannels(ctx)
	return updated, nil
}

func (h *TVSettingsHandler) settingsCommitted(ctx context.Context, before, updated tv.Settings, enabledWritten bool) {
	wasLive := before.Enabled && before.LiveEnabled
	if h.written != nil {
		h.written(context.WithoutCancel(ctx))
	}
	if enabledWritten {
		slog.InfoContext(ctx, "TV settings saved", "component", "tv", "enabled", updated.Enabled)
	}
	// Every profile may know this much: the capability document says it.
	// Offering live channels, or no longer offering them, changes every
	// lineup as turning TV on or off does.
	offersChanged := updated.Enabled != before.Enabled || (updated.Enabled && updated.LiveEnabled) != wasLive
	// What viewers pick from changed, though no lineup did.
	groupsChanged := updated.Enabled && updated.ShowSourceGroups != before.ShowSourceGroups
	if offersChanged || groupsChanged {
		h.events.AvailabilityChanged(ctx)
	}
	if updated.AccessMode != before.AccessMode {
		// Who reaches which channels changed for every profile that is not
		// an administrator's; each is told only if its own lineup moved.
		h.events.AccessChanged(ctx)
	}
	if updated.Enabled && !before.Enabled && h.startSchedules != nil {
		h.startSchedules()
	}
	if updated.Enabled && updated.LiveEnabled && !wasLive && h.liveTurnedOn != nil {
		h.liveTurnedOn(context.WithoutCancel(ctx))
	}
}
