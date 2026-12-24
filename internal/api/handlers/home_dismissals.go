package handlers

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

type HomeDismissalHandler struct {
	storeProvider userstore.UserStoreProvider
	EventsHub     *evt.Hub

	ebookProgress     EbookReaderProgressLister
	seriesDrops       seriesDropStore
	droppedDispatcher LocalDroppedEventDispatcher
	// dropAccess checks that the viewer may see a series before it is
	// dropped, since a drop is sent on to the profile's watch providers.
	dropAccess interface {
		EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
	}
}

// seriesDropStore records dropped series. catalog.DroppedSeriesRepo satisfies it.
type seriesDropStore interface {
	ResolveDropSeries(ctx context.Context, itemID string) (string, bool, error)
	Drop(ctx context.Context, userID int, profileID, seriesID string) error
	Undrop(ctx context.Context, userID int, profileID, seriesID string) error
}

// LocalDroppedEventDispatcher sends a profile's dropped-series changes to its
// watch providers.
type LocalDroppedEventDispatcher interface {
	HandleLocalDroppedEvent(ctx context.Context, event watchsync.LocalDroppedEvent) error
}

func NewHomeDismissalHandler(provider userstore.UserStoreProvider) *HomeDismissalHandler {
	return &HomeDismissalHandler{storeProvider: provider}
}

// SetEbookReaderProgressStore gives the list of dismissals the progress of ebooks,
// which the user store does not have. Without it their dismissals are not listed.
func (h *HomeDismissalHandler) SetEbookReaderProgressStore(store EbookReaderProgressLister) {
	h.ebookProgress = store
}

// SetSeriesDrops makes dismissing an episode or series drop the whole series.
// Without it every dismissal hides only the dismissed card. access, when set,
// refuses a drop of a series outside the viewer's library access.
func (h *HomeDismissalHandler) SetSeriesDrops(drops seriesDropStore, access interface {
	EnsureAccessible(ctx context.Context, contentID string, filter catalog.AccessFilter) error
}) {
	h.seriesDrops = drops
	h.dropAccess = access
}

// SetLocalDroppedEventDispatcher configures where dropped-series changes are
// sent for watch-provider sync.
func (h *HomeDismissalHandler) SetLocalDroppedEventDispatcher(dispatcher LocalDroppedEventDispatcher) {
	h.droppedDispatcher = dispatcher
}

// HomeDismissalCommand is a validated dismissal: the profile, the home
// surface, the item, and the surface-specific anchor (the progress stamp a
// Continue Watching dismissal holds for, or the series a Next Up dismissal
// belongs to).
type HomeDismissalCommand struct {
	UserID            int
	ProfileID         string
	Surface           string
	ItemID            string
	SeriesID          string
	ProgressUpdatedAt string
	// Access is the profile's catalog access filter, which a dropped series
	// must pass. Nil reads the request's own viewer (AccessFilterFromContext);
	// an administrator acting on another account's profile passes that
	// profile's filter.
	Access *catalog.AccessFilter
}

// viewerAccess is the filter a dropped series must pass.
func (c HomeDismissalCommand) viewerAccess(ctx context.Context) catalog.AccessFilter {
	if c.Access != nil {
		return *c.Access
	}
	return AccessFilterFromContext(ctx, "")
}

// validate applies the per-surface requirements the v1 handler enforces.
func (c HomeDismissalCommand) validate() error {
	switch c.Surface {
	case userstore.HomeSurfaceContinueWatching:
		if c.ProgressUpdatedAt == "" {
			return fieldError("progress_updated_at", "progress_updated_at is required")
		}
	case userstore.HomeSurfaceNextUp:
		if c.SeriesID == "" {
			return fieldError("series_id", "series_id is required")
		}
	}
	return nil
}

// DismissHomeItem records the dismissal and publishes the user-state event.
// It is an idempotent upsert: repeating it refreshes the dismissal stamp.
//
// Dismissing an episode or a series from either surface drops the whole
// series instead: every card of it leaves Next Up and Continue Watching until
// the profile watches it again or undoes the dismissal, and the drop is sent
// to the profile's watch providers.
func (h *HomeDismissalHandler) DismissHomeItem(ctx context.Context, cmd HomeDismissalCommand) error {
	return h.dismissHomeItem(ctx, true, cmd)
}

func (h *HomeDismissalHandler) dismissHomeItem(ctx context.Context, dropSeries bool, cmd HomeDismissalCommand) error {
	if err := cmd.validate(); err != nil {
		return err
	}
	seriesID, drop, err := h.dropSeriesFor(ctx, dropSeries, cmd.ItemID)
	if err != nil {
		return err
	}
	if drop {
		if h.dropAccess != nil {
			if err := h.dropAccess.EnsureAccessible(ctx, seriesID, cmd.viewerAccess(ctx)); err != nil {
				if errors.Is(err, catalog.ErrItemNotFound) {
					return apiError(http.StatusNotFound, "not_found", "Item not found")
				}
				return apiError(http.StatusInternalServerError, "internal_error", "Failed to check item access")
			}
		}
		if err := h.seriesDrops.Drop(ctx, cmd.UserID, cmd.ProfileID, seriesID); err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to save dismissal")
		}
		publishUserStateEvent(ctx, h.EventsHub, cmd.UserID, cmd.ProfileID, cmd.ItemID, seriesID, "home_dismissal", userStateEventState{})
		h.dispatchDropped(ctx, cmd.UserID, cmd.ProfileID, seriesID)
		return nil
	}
	dismissal := userstore.HomeItemDismissal{
		ProfileID:   cmd.ProfileID,
		Surface:     cmd.Surface,
		MediaItemID: cmd.ItemID,
		DismissedAt: time.Now().UTC().Format(time.RFC3339),
	}
	switch cmd.Surface {
	case userstore.HomeSurfaceContinueWatching:
		progressUpdatedAt := cmd.ProgressUpdatedAt
		dismissal.ProgressUpdatedAt = &progressUpdatedAt
	case userstore.HomeSurfaceNextUp:
		seriesID := cmd.SeriesID
		dismissal.SeriesID = &seriesID
	}

	store, err := h.storeProvider.ForUser(ctx, cmd.UserID)
	if err != nil || store == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := store.UpsertHomeDismissal(ctx, dismissal); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to save dismissal")
	}
	publishUserStateEvent(ctx, h.EventsHub, cmd.UserID, cmd.ProfileID, cmd.ItemID, cmd.SeriesID, "home_dismissal", userStateEventState{})
	return nil
}

// UndismissHomeItem removes the dismissal, if any, and publishes the
// user-state event. Removing an absent dismissal succeeds. For an episode or a
// series it also undrops the series.
func (h *HomeDismissalHandler) UndismissHomeItem(ctx context.Context, userID int, profileID, surface, itemID string) error {
	return h.undismissHomeItem(ctx, true, userID, profileID, surface, itemID)
}

func (h *HomeDismissalHandler) undismissHomeItem(ctx context.Context, dropSeries bool, userID int, profileID, surface, itemID string) error {
	seriesID, drop, err := h.dropSeriesFor(ctx, dropSeries, itemID)
	if err != nil {
		return err
	}
	if drop {
		if err := h.seriesDrops.Undrop(ctx, userID, profileID, seriesID); err != nil {
			return apiError(http.StatusInternalServerError, "internal_error", "Failed to delete dismissal")
		}
	}
	// Per-item dismissals written before series drops existed may remain.
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	if err := store.DeleteHomeDismissal(ctx, profileID, surface, itemID); err != nil {
		return apiError(http.StatusInternalServerError, "internal_error", "Failed to delete dismissal")
	}
	publishUserStateEvent(ctx, h.EventsHub, userID, profileID, itemID, seriesID, "home_dismissal", userStateEventState{})
	if drop {
		h.dispatchDropped(ctx, userID, profileID, seriesID)
	}
	return nil
}

// dropSeriesFor returns the series a dismissal of itemID drops, if any.
// dropSeries is false on the frozen v1 routes, which keep per-card dismissals.
func (h *HomeDismissalHandler) dropSeriesFor(ctx context.Context, dropSeries bool, itemID string) (string, bool, error) {
	if !dropSeries || h.seriesDrops == nil {
		return "", false, nil
	}
	seriesID, ok, err := h.seriesDrops.ResolveDropSeries(ctx, itemID)
	if err != nil {
		return "", false, apiError(http.StatusInternalServerError, "internal_error", "Failed to resolve dismissed item")
	}
	return seriesID, ok, nil
}

func (h *HomeDismissalHandler) dispatchDropped(ctx context.Context, userID int, profileID, seriesID string) {
	if h.droppedDispatcher == nil {
		return
	}
	_ = h.droppedDispatcher.HandleLocalDroppedEvent(ctx, watchsync.LocalDroppedEvent{
		UserID:    userID,
		ProfileID: profileID,
		SeriesIDs: []string{seriesID},
	})
}

// HomeDismissalView is one dismissal that currently hides something from a
// profile's home: a card it hid from Continue Watching or Next Up, or a
// series it dropped, which leaves both rows. Surface and ItemID are what
// UndismissHomeItem takes to restore it.
type HomeDismissalView struct {
	Surface string
	ItemID  string
	// SeriesID is the series a Next Up card belongs to, or the dropped
	// series itself; empty for a Continue Watching card of a movie.
	SeriesID string
	// ProgressUpdatedAt is the progress stamp a Continue Watching dismissal
	// holds for; nil on the other kinds.
	ProgressUpdatedAt *time.Time
	DismissedAt       time.Time
	// DroppedSeries marks a dropped series. Its row names the next_up
	// surface; undismissing it with either surface undrops it.
	DroppedSeries bool
}

// droppedSeriesLister lists a profile's drops, ended ones included (Active
// false). catalog.DroppedSeriesRepo implements it.
type droppedSeriesLister interface {
	ListDropped(ctx context.Context, userID int, profileID string, seriesIDs []string) ([]catalog.DroppedSeries, error)
}

// ListHomeDismissals lists what hides cards from profileID's home on account
// userID, newest first, by the rules the home rows apply: a Continue Watching
// dismissal while the item's progress still carries the stamp it was
// dismissed at (playing the item again ends it), every stored Next Up card
// dismissal (each hides its card only while that episode is the show's next
// one, which this list does not work out), and every series drop that is
// still active (watching any episode after the drop ends it). The account and profile
// are taken as given, never from the request. The list is complete: the
// stores keep a profile's dismissals in a few rows each and offer no paging.
func (h *HomeDismissalHandler) ListHomeDismissals(ctx context.Context, userID int, profileID string) ([]HomeDismissalView, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil || store == nil {
		return nil, apiError(http.StatusInternalServerError, "internal_error", "Failed to access user store")
	}
	failed := apiError(http.StatusInternalServerError, "internal_error", "Failed to load dismissals")
	var out []HomeDismissalView

	continueWatching, err := store.ListHomeDismissals(ctx, profileID, userstore.HomeSurfaceContinueWatching)
	if err != nil {
		return nil, failed
	}
	if len(continueWatching) > 0 {
		ids := make([]string, len(continueWatching))
		for i, d := range continueWatching {
			ids[i] = d.MediaItemID
		}
		progress, err := store.ListProgressByMediaItems(ctx, profileID, ids)
		if err != nil {
			return nil, failed
		}
		stamps := make(map[string]string, len(ids))
		for id, p := range progress {
			stamps[id] = p.UpdatedAt
		}
		if h.ebookProgress != nil {
			read, err := h.ebookProgress.ListByContentIDs(ctx, userID, profileID, ids)
			if err != nil {
				return nil, failed
			}
			for id, p := range read {
				stamps[id] = p.UpdatedAt.UTC().Format(time.RFC3339) // as on the card
			}
		}
		for _, d := range continueWatching {
			// catalog.HomeDismissalIndex.FilterProgress: the dismissal
			// hides the card only while the stamps match.
			stamp, ok := stamps[d.MediaItemID]
			if !ok || d.ProgressUpdatedAt == nil || *d.ProgressUpdatedAt != stamp {
				continue
			}
			view := homeDismissalViewOf(d)
			if stamp, err := time.Parse(time.RFC3339Nano, *d.ProgressUpdatedAt); err == nil {
				view.ProgressUpdatedAt = &stamp
			}
			out = append(out, view)
		}
	}

	nextUp, err := store.ListHomeDismissals(ctx, profileID, userstore.HomeSurfaceNextUp)
	if err != nil {
		return nil, failed
	}
	for _, d := range nextUp {
		out = append(out, homeDismissalViewOf(d))
	}

	if lister, ok := h.seriesDrops.(droppedSeriesLister); ok {
		drops, err := lister.ListDropped(ctx, userID, profileID, nil)
		if err != nil {
			return nil, failed
		}
		for _, d := range drops {
			if !d.Active {
				continue
			}
			out = append(out, HomeDismissalView{
				Surface: userstore.HomeSurfaceNextUp, ItemID: d.SeriesID, SeriesID: d.SeriesID,
				DismissedAt: d.DroppedAt.UTC(), DroppedSeries: true,
			})
		}
	}

	slices.SortStableFunc(out, func(a, b HomeDismissalView) int {
		if c := b.DismissedAt.Compare(a.DismissedAt); c != 0 {
			return c
		}
		if a.DroppedSeries != b.DroppedSeries {
			// A dropped series sorts after the card dismissals of the same
			// moment, so the order never depends on the store's.
			if a.DroppedSeries {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.Surface, b.Surface), cmp.Compare(a.ItemID, b.ItemID))
	})
	return out, nil
}

// homeDismissalViewOf is a stored per-card dismissal as a view.
func homeDismissalViewOf(d userstore.HomeItemDismissal) HomeDismissalView {
	view := HomeDismissalView{Surface: d.Surface, ItemID: d.MediaItemID}
	if d.SeriesID != nil {
		view.SeriesID = *d.SeriesID
	}
	if at, err := time.Parse(time.RFC3339Nano, d.DismissedAt); err == nil {
		view.DismissedAt = at.UTC()
	}
	return view
}
