package watchsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"
)

// HandleLocalListEvent mirrors a real-time local list change (add/remove of a
// favorite or watchlist item) to the providers bound to that list kind. It is
// fire-and-forget so the originating API request is never blocked on provider
// I/O.
func (s *Service) HandleLocalListEvent(ctx context.Context, event LocalListEvent) error {
	if event.UserID == 0 || event.ProfileID == "" || len(event.Items) == 0 {
		return nil
	}
	if event.List == "" {
		event.List = ListKindFavorites
	}
	go func() { //nolint:gosec // G118: the dispatch must outlive the API request
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.processLocalListEvent(bg, event); err != nil {
			slog.WarnContext(ctx, "failed to dispatch local list provider event", "component", "watchsync", "list", event.List, "change", event.Change, "user_id", event.UserID, "profile_id", event.ProfileID, "error", err)
		}
	}()
	return nil
}

func (s *Service) processLocalListEvent(ctx context.Context, event LocalListEvent) error {
	b, ok := s.bindingForKind(event.List)
	if !ok {
		return fmt.Errorf("unknown list kind %q", event.List)
	}
	at := s.now()
	work, markErr := s.prepareLocalListEvent(ctx, event, b, at)
	for _, entry := range work {
		if err := ctx.Err(); err != nil {
			return errors.Join(markErr, err)
		}
		if err := s.repo.WithListSyncLock(ctx, entry.conn.ID, b.kind, func(ctx context.Context) error {
			return s.dispatchLocalListEvent(ctx, entry, b, event.Change, at)
		}); err != nil && !errors.Is(err, errListAccountChanged) && !errors.Is(err, ErrConnectionNotFound) {
			s.recordListEventError(ctx, entry.conn, err)
			if event.Change == ListChangeRemoved {
				return errors.Join(markErr, err)
			}
		}
	}
	return markErr
}

type localListEventWork struct {
	conn  Connection
	items []LocalFavorite
}

func (s *Service) prepareLocalListEvent(ctx context.Context, event LocalListEvent, b listBinding, at time.Time) ([]localListEventWork, error) {
	if event.Change == ListChangeRemoved {
		// SQLite only records this removal in the shadow through its event.
		// Record all eligible connections before any provider can block dispatch.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listResultWriteTimeout)
		defer cancel()
		ctx = writeCtx
	}
	conns, err := s.repo.ListListEventConnections(ctx, event.UserID, event.ProfileID, b.kind)
	if err != nil {
		return nil, err
	}
	var work []localListEventWork
	var markErr error
	for _, conn := range conns {
		items := event.Items
		if event.Change == ListChangeRemoved {
			var err error
			items, err = s.markLocalListEventRemovals(ctx, conn, b, items, at)
			if err != nil {
				if !errors.Is(err, errListAccountChanged) {
					markErr = errors.Join(markErr, err)
				}
				continue
			}
		}
		if len(items) > 0 {
			work = append(work, localListEventWork{conn, items})
		}
	}
	return work, markErr
}

func (s *Service) markLocalListEventRemovals(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, at time.Time) ([]LocalFavorite, error) {
	// The shadow writes check the binding themselves. A SQLite removal needs
	// to reach the shadow even while a sync holds the advisory binding guard.
	absent, err := s.markAbsentListItems(ctx, conn, b, items, at)
	if err == nil || errors.Is(err, errListAccountChanged) {
		return absent, err
	}
	// Only this event knows about a SQLite removal. If presence cannot be
	// read, mark it and let scheduled reconciliation check.
	s.recordListEventError(ctx, conn, err)
	var fallbackErr error
	for _, item := range items {
		fallbackErr = errors.Join(fallbackErr, s.repo.MarkListItemLocalRemoved(ctx, conn, b.kind, item.MediaItemID, at))
	}
	return nil, fallbackErr
}

func (s *Service) dispatchLocalListEvent(ctx context.Context, entry localListEventWork, b listBinding, change ListChange, at time.Time) error {
	provider, ok := s.registry.Get(entry.conn.Provider)
	if !ok {
		return nil
	}
	caps := provider.Capabilities()
	enabled := func(conn Connection) bool {
		if !b.exportEnabled(conn) {
			return false
		}
		switch change {
		case ListChangeAdded:
			return b.capExport(caps)
		case ListChangeRemoved:
			return b.removalsEnabled(conn) && b.capRemove(caps)
		default:
			return false
		}
	}
	conn, cfg, err := s.prepareLockedListConnection(ctx, entry.conn, provider, enabled)
	if err != nil || conn.ID == "" {
		return err
	}
	if change == ListChangeRemoved {
		return s.removeLocalListItems(ctx, conn, cfg, provider, b, entry.items, at)
	}
	return s.exportLocalListItems(ctx, conn, cfg, provider, b, entry.items)
}

func (s *Service) recordListEventError(ctx context.Context, conn Connection, err error) {
	update := connectionError(err.Error())
	update.ExpectedProviderAccountID = &conn.ProviderAccountID
	update.ExpectedListBindingGeneration = &conn.ListBindingGeneration
	if err := s.repo.UpdateConnectionSyncState(ctx, conn.ID, update); err != nil {
		slog.WarnContext(ctx, "failed to record local list event error", "component", "watchsync", "provider", conn.Provider, "connection_id", conn.ID, "error", err)
	}
}

func (s *Service) removeLocalListItems(ctx context.Context, conn Connection, cfg ServerConfig, provider Provider, b listBinding, items []LocalFavorite, markedAt time.Time) error {
	var toRemove []LocalFavorite
	err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
		// A user can re-add the item after the event records its removal.
		absent, err := s.undoReAddedListItems(ctx, conn, b, items, markedAt)
		if err != nil {
			return err
		}
		toRemove, err = s.listItemsReleasedLocally(ctx, conn, b, absent)
		return err
	})
	if err != nil || len(toRemove) == 0 {
		return err
	}
	result, ok, err := b.removeItems(ctx, cfg, conn, provider, toRemove)
	if !ok {
		return nil
	}
	_, recordErr := s.recordRemovedListItems(ctx, conn, b, toRemove, result, markedAt)
	if err != nil {
		// The other rows keep remote_present, so the scheduled reconcile retries them.
		s.recordListEventError(ctx, conn, err)
	}
	return recordErr
}

// stillAbsentLocally drops the library items the profile's own list store
// holds. Titles outside the library aren't in that store and count as absent,
// as does every item when the binding can't look presence up.
func (s *Service) stillAbsentLocally(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite) ([]LocalFavorite, error) {
	if s.storeProvider == nil || b.localPresent == nil || len(items) == 0 {
		return items, nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if _, isTitle := watchlistTitleFromListItemID(item.MediaItemID); isTitle {
			continue
		}
		ids = append(ids, item.MediaItemID)
	}
	if len(ids) == 0 {
		return items, nil
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return nil, fmt.Errorf("open user store: %w", err)
	}
	present, err := b.localPresent(ctx, store, conn, ids)
	if err != nil {
		return nil, err
	}
	absent := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if present[item.MediaItemID] {
			continue
		}
		absent = append(absent, item)
	}
	return absent, nil
}

// listRemovalKeysStillAbsent checks the current list for each pending item
// and every library alias of its provider key, including aliases on later
// pages and SQLite entries whose shadow still says they are absent.
func (s *Service) listRemovalKeysStillAbsent(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite) ([]LocalFavorite, error) {
	if s.storeProvider == nil || b.localPresent == nil || len(items) == 0 {
		return items, nil
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		if item.ProviderItemKey != "" {
			keys = append(keys, item.ProviderItemKey)
		}
	}
	aliases, err := s.repo.ListListItemAliases(ctx, conn.ID, b.kind, keys)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool, len(items)+len(aliases))
	for _, item := range s.checkableListItems(b, items) {
		ids[item.MediaItemID] = true
	}
	for _, alias := range aliases {
		ids[alias.MediaItemID] = true
	}
	if len(ids) == 0 {
		return items, nil
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return nil, fmt.Errorf("open user store: %w", err)
	}
	present := make(map[string]bool)
	for batch := range slices.Chunk(slices.Collect(maps.Keys(ids)), 100) {
		listed, err := b.localPresent(ctx, store, conn, batch)
		if err != nil {
			return nil, err
		}
		maps.Copy(present, listed)
	}
	type providerEntry struct{ kind, key string }
	held := make(map[providerEntry]bool)
	for _, alias := range aliases {
		if present[alias.MediaItemID] {
			held[providerEntry{alias.Kind, alias.ProviderItemKey}] = true
		}
	}
	absent := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if !present[item.MediaItemID] && !held[providerEntry{item.Kind, item.ProviderItemKey}] {
			absent = append(absent, item)
		}
	}
	return absent, nil
}

// markAbsentListItems marks the items off the local list as removed, and
// returns them. An item added back before the mark was written is not marked.
func (s *Service) markAbsentListItems(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, at time.Time) ([]LocalFavorite, error) {
	absent, err := s.stillAbsentLocally(ctx, conn, b, items)
	if err != nil {
		return nil, err
	}
	for _, item := range absent {
		if err := s.repo.MarkListItemLocalRemoved(ctx, conn, b.kind, item.MediaItemID, at); err != nil {
			return nil, err
		}
	}
	return s.undoReAddedListItems(ctx, conn, b, absent, at)
}

// removedListItems reads the versions of absent rows before reading the local
// list. A second removal of the same item will have a different row version.
func (s *Service) removedListItems(ctx context.Context, conn Connection, b listBinding) (map[string]string, error) {
	states, err := s.repo.ListListItemStates(ctx, conn.ID, b.kind)
	if err != nil {
		return nil, err
	}
	return removedListItemVersions(states), nil
}

func removedListItemVersions(states []ListItemState) map[string]string {
	removed := make(map[string]string)
	for _, state := range states {
		if !state.LocalPresent {
			removed[state.MediaItemID] = state.RowVersion
		}
	}
	return removed
}

// A provider import can restore profile membership while this connection
// still owes a removal. A local-list snapshot must not acknowledge that
// imported membership as a re-add for the connection.
func (s *Service) excludePendingRemovals(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, states []ListItemState, removed map[string]string) ([]LocalFavorite, []ListItemState, error) {
	var candidates []LocalFavorite
	for _, item := range items {
		if _, pending := removed[item.MediaItemID]; pending {
			candidates = append(candidates, item)
		}
	}
	left, err := s.stillAbsentLocally(ctx, conn, b, candidates)
	if err != nil {
		return nil, nil, err
	}
	if len(left) == 0 {
		return items, states, nil
	}
	leftIDs := listItemIDs(left)
	states = slices.DeleteFunc(states, func(state ListItemState) bool { return leftIDs[state.MediaItemID] })
	return withoutListItems(items, left), states, nil
}

// recordListedItems marks items a read of the local list found as listed. Such
// an item was added back if it is in removed, which was read before the list.
// A removal with a different row version stays.
func (s *Service) recordListedItems(ctx context.Context, states []ListItemState, removed map[string]string) error {
	for i := range states {
		states[i].KeepRemoval = true
		states[i].RowVersion = removed[states[i].MediaItemID]
	}
	return s.repo.UpsertListItemStates(ctx, states)
}

// checkableListItems returns the items whose place on the local list can be
// looked up, for callers that must not take an unknown item for an absent one.
func (s *Service) checkableListItems(b listBinding, items []LocalFavorite) []LocalFavorite {
	if s.storeProvider == nil || b.localPresent == nil {
		return nil
	}
	library := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if _, isTitle := watchlistTitleFromListItemID(item.MediaItemID); !isTitle {
			library = append(library, item)
		}
	}
	return library
}

func withoutListItems(items, drop []LocalFavorite) []LocalFavorite {
	dropped := listItemIDs(drop)
	kept := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if !dropped[item.MediaItemID] {
			kept = append(kept, item)
		}
	}
	return kept
}

// undoReAddedListItems reverts the removal marks made at markedAt for the items
// back on the local list, and returns the items still off it. A mark left on a
// listed item would have the next scheduled run remove it from the provider.
func (s *Service) undoReAddedListItems(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, markedAt time.Time) ([]LocalFavorite, error) {
	absent, err := s.stillAbsentLocally(ctx, conn, b, items)
	if err != nil {
		return nil, err
	}
	off := listItemIDs(absent)
	for _, item := range items {
		if off[item.MediaItemID] {
			continue
		}
		if err := s.repo.UndoListItemLocalRemoved(ctx, conn, b.kind, item.MediaItemID, markedAt); err != nil {
			return nil, err
		}
	}
	return absent, nil
}

// settleUnsendableListItems takes pending exports the run can't send out of
// the pending set, or the export loop would read them again forever. Each item
// left the local list, has nothing to send the provider (no provider IDs, or
// no catalog item), or joined the list after the run read it. A title outside
// the library is always sendable while listed, so one here has left the list.
func (s *Service) settleUnsendableListItems(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite) error {
	absent, err := s.stillAbsentLocally(ctx, conn, b, items)
	if err != nil {
		return err
	}
	off := listItemIDs(absent)
	reason := string(b.kind) + " item could not be exported"
	now := s.now()
	for _, item := range items {
		if err := s.repo.SettleUnsendableListItemExport(ctx, conn.ID, b.kind, item.MediaItemID, !off[item.MediaItemID], now, reason); err != nil {
			return err
		}
	}
	// An item added back meanwhile is pending again, and its next pass finds it
	// listed. Left marked, its own export would make it a pending removal.
	_, err = s.undoReAddedListItems(ctx, conn, b, absent, now)
	return err
}

func listItemIDs(items []LocalFavorite) map[string]bool {
	ids := make(map[string]bool, len(items))
	for _, item := range items {
		ids[item.MediaItemID] = true
	}
	return ids
}

// listItemsReleasedLocally drops the removed items whose provider key another
// item on the local list still holds, since removing that key would take the
// other item off the provider's list too. Their rows stay pending removal.
func (s *Service) listItemsReleasedLocally(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite) ([]LocalFavorite, error) {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MediaItemID)
	}
	held, err := s.repo.ListListItemsWithSharedKeyHeld(ctx, conn.ID, b.kind, ids)
	if err != nil {
		return nil, err
	}
	released := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if !held[item.MediaItemID] {
			released = append(released, item)
		}
	}
	return released, nil
}

// exportLocalListItems sends added items to the provider. An item can leave the
// local list at any point meanwhile, so presence is checked before anything is
// written and again after the upsert. A failed check ends the export.
func (s *Service) exportLocalListItems(ctx context.Context, conn Connection, cfg ServerConfig, provider Provider, b listBinding, items []LocalFavorite) error {
	var toSend []LocalFavorite
	err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
		var err error
		toSend, err = s.prepareLocalListExport(ctx, conn, b, items)
		return err
	})
	if err != nil || len(toSend) == 0 {
		return err
	}
	result, ok, err := b.exportItems(ctx, cfg, conn, provider, toSend)
	if !ok {
		return nil
	}
	_, recordErr := s.recordExportedListItems(ctx, conn, b, toSend, result)
	if err := errors.Join(err, recordErr); err != nil {
		return err
	}
	now := s.now()
	update := flowSucceeded(now)
	b.setLastSync(&update, now)
	update.ExpectedProviderAccountID = &conn.ProviderAccountID
	update.ExpectedListBindingGeneration = &conn.ListBindingGeneration
	return s.repo.UpdateConnectionSyncState(ctx, conn.ID, update)
}

func (s *Service) prepareLocalListExport(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite) ([]LocalFavorite, error) {
	removed, err := s.removedListItems(ctx, conn, b)
	if err != nil {
		return nil, err
	}
	left, err := s.stillAbsentLocally(ctx, conn, b, s.checkableListItems(b, items))
	if err != nil {
		return nil, err
	}
	items = withoutListItems(items, left)
	if len(items) == 0 {
		return nil, nil
	}
	states := make([]ListItemState, 0, len(items))
	// toSend carries the normalized items (with a computed ProviderItemKey) so
	// the provider receives the same keys we record in shadow state.
	toSend := make([]LocalFavorite, 0, len(items))
	for _, item := range items {
		if item.ProviderItemKey == "" {
			item.ProviderItemKey = providerItemKeyForLocalFavorite(item)
		}
		if item.ProviderItemKey == "" {
			continue
		}
		listedAt := item.FavoritedAt
		if listedAt.IsZero() {
			listedAt = s.now()
		}
		states = append(states, ListItemState{
			ConnectionID:    conn.ID,
			ListKind:        b.kind,
			MediaItemID:     item.MediaItemID,
			ProviderItemKey: item.ProviderItemKey,
			Kind:            item.Kind,
			Title:           item.Title,
			Year:            item.Year,
			RemotePresent:   false,
			LocalPresent:    true,
			LastSeenLocalAt: &listedAt,
		})
		toSend = append(toSend, item)
	}
	if err := s.recordListedItems(ctx, states, removed); err != nil {
		return nil, err
	}
	left, err = s.markAbsentListItems(ctx, conn, b, s.checkableListItems(b, toSend), s.now())
	if err != nil {
		return nil, err
	}
	return withoutListItems(toSend, left), nil
}
