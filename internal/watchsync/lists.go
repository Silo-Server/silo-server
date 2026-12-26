package watchsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// This file generalizes the personal-list sync pipeline (import, export,
// removal, and real-time local-change propagation) so it runs once for both the
// favorites list and the watchlist. The only things that differ between the two
// lists are the provider endpoints, the local store operations, the connection
// toggles, and which counters/timestamps a run records — all captured by a
// listBinding.

// listRow is the kind-neutral shape of a local list membership row (a favorite
// or a watchlist entry): just the media item id and its added-at timestamp.
type listRow struct {
	MediaItemID string
	AddedAt     string
}

// listBinding captures everything that differs between the favorites and
// watchlist pipelines so the shared machinery can operate on either list.
type listBinding struct {
	kind ListKind

	importEnabled   func(Connection) bool
	exportEnabled   func(Connection) bool
	removalsEnabled func(Connection) bool

	capImport func(Capabilities) bool
	capExport func(Capabilities) bool
	capRemove func(Capabilities) bool

	// Provider interface resolution. ok=false means the provider does not
	// implement the capability for this list kind.
	fetchBatch  func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider) (batch FavoriteImportBatch, ok bool, err error)
	exportItems func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (result ExportResult, ok bool, err error)
	removeItems func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (result ExportResult, ok bool, err error)

	// Local list operations against the per-user store.
	// localAdd reports whether the item was new to the local list.
	// localRemove applies a removal conn's provider reported, which must not
	// reach the profile's other providers as a removal made in Silo.
	localAdd     func(ctx context.Context, store userstore.UserStore, profileID, mediaItemID string, at time.Time) (bool, error)
	localRemove  func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemID string) error
	localList    func(ctx context.Context, store userstore.UserStore, profileID string, limit, offset int) ([]listRow, error)
	localPresent func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemIDs []string) (map[string]bool, error)

	setLastSync     func(update *ConnectionSyncUpdate, at time.Time)
	setImportCounts func(run *SyncRun, found, imported int)
	setExportCounts func(run *SyncRun, found, sent int)
	setRemovalCount func(run *SyncRun, removed int)

	// Optional order mirroring (watchlist only): when all three are set and
	// gated true, importList mirrors the provider's returned item order locally.
	orderEnabled func(Connection) bool
	capOrder     func(Capabilities) bool
	applyOrder   func(ctx context.Context, store userstore.UserStore, profileID string, orderedIDs []string) error
}

func (s *Service) favoritesBinding() listBinding {
	return listBinding{
		kind:            ListKindFavorites,
		importEnabled:   func(c Connection) bool { return c.ImportFavoritesEnabled },
		exportEnabled:   func(c Connection) bool { return c.ExportFavoritesEnabled },
		removalsEnabled: func(c Connection) bool { return c.SyncFavoriteRemovalsEnabled },
		capImport:       func(c Capabilities) bool { return c.ImportFavorites },
		capExport:       func(c Capabilities) bool { return c.ExportFavorites },
		capRemove:       func(c Capabilities) bool { return c.RemoveFavorites },
		fetchBatch: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider) (FavoriteImportBatch, bool, error) {
			importer, ok := provider.(FavoriteImporter)
			if !ok {
				return FavoriteImportBatch{}, false, nil
			}
			if batchImporter, ok := provider.(FavoriteBatchImporter); ok {
				batch, err := batchImporter.FetchFavoritesBatch(ctx, cfg, conn)
				return batch, true, err
			}
			rows, err := importer.FetchFavorites(ctx, cfg, conn)
			if err != nil {
				return FavoriteImportBatch{}, true, err
			}
			return FavoriteImportBatch{Rows: rows}, true, nil
		},
		exportItems: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (ExportResult, bool, error) {
			exporter, ok := provider.(FavoriteExporter)
			if !ok {
				return ExportResult{}, false, nil
			}
			res, err := exporter.ExportFavorites(ctx, cfg, conn, items)
			return res, true, err
		},
		removeItems: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (ExportResult, bool, error) {
			remover, ok := provider.(FavoriteRemover)
			if !ok {
				return ExportResult{}, false, nil
			}
			res, err := remover.RemoveFavorites(ctx, cfg, conn, items)
			return res, true, err
		},
		localAdd: func(ctx context.Context, store userstore.UserStore, profileID, mediaItemID string, at time.Time) (bool, error) {
			return store.AddSyncedFavorite(ctx, profileID, mediaItemID, at)
		},
		localRemove: func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemID string) error {
			_, err := store.RemoveSyncedFavorite(ctx, conn.ProfileID, mediaItemID, conn.ID)
			return err
		},
		localList: func(ctx context.Context, store userstore.UserStore, profileID string, limit, offset int) ([]listRow, error) {
			favorites, err := store.ListFavorites(ctx, profileID, limit, offset)
			if err != nil {
				return nil, err
			}
			rows := make([]listRow, 0, len(favorites))
			for _, fav := range favorites {
				rows = append(rows, listRow{MediaItemID: fav.MediaItemID, AddedAt: fav.AddedAt})
			}
			return rows, nil
		},
		localPresent: func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemIDs []string) (map[string]bool, error) {
			if !conn.SyncFavoriteRemovalsEnabled {
				return store.ListFavoritesByMediaItems(ctx, conn.ProfileID, mediaItemIDs)
			}
			return store.ListFavoritesByMediaItemsForSync(ctx, conn.ProfileID, conn.ID, mediaItemIDs)
		},
		setLastSync: func(update *ConnectionSyncUpdate, at time.Time) { update.LastFavoritesSyncAt = &at },
		setImportCounts: func(run *SyncRun, found, imported int) {
			run.InboundFavoritesFound, run.InboundFavoritesImported = found, imported
		},
		setExportCounts: func(run *SyncRun, found, sent int) {
			run.OutboundFavoritesFound, run.OutboundFavoritesSent = found, sent
		},
		setRemovalCount: func(run *SyncRun, removed int) { run.FavoriteRemovalsSent = removed },
	}
}

func (s *Service) watchlistBinding() listBinding {
	return listBinding{
		kind:            ListKindWatchlist,
		importEnabled:   func(c Connection) bool { return c.ImportWatchlistEnabled },
		exportEnabled:   func(c Connection) bool { return c.ExportWatchlistEnabled },
		removalsEnabled: func(c Connection) bool { return c.SyncWatchlistRemovalsEnabled },
		capImport:       func(c Capabilities) bool { return c.ImportWatchlist },
		capExport:       func(c Capabilities) bool { return c.ExportWatchlist },
		capRemove:       func(c Capabilities) bool { return c.RemoveWatchlist },
		fetchBatch: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider) (FavoriteImportBatch, bool, error) {
			importer, ok := provider.(WatchlistImporter)
			if !ok {
				return FavoriteImportBatch{}, false, nil
			}
			if batchImporter, ok := provider.(WatchlistBatchImporter); ok {
				batch, err := batchImporter.FetchWatchlistBatch(ctx, cfg, conn)
				return batch, true, err
			}
			rows, err := importer.FetchWatchlist(ctx, cfg, conn)
			if err != nil {
				return FavoriteImportBatch{}, true, err
			}
			return FavoriteImportBatch{Rows: rows}, true, nil
		},
		exportItems: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (ExportResult, bool, error) {
			exporter, ok := provider.(WatchlistExporter)
			if !ok {
				return ExportResult{}, false, nil
			}
			res, err := exporter.ExportWatchlist(ctx, cfg, conn, items)
			return res, true, err
		},
		removeItems: func(ctx context.Context, cfg ServerConfig, conn Connection, provider Provider, items []LocalFavorite) (ExportResult, bool, error) {
			remover, ok := provider.(WatchlistRemover)
			if !ok {
				return ExportResult{}, false, nil
			}
			res, err := remover.RemoveWatchlist(ctx, cfg, conn, items)
			return res, true, err
		},
		localAdd: func(ctx context.Context, store userstore.UserStore, profileID, mediaItemID string, at time.Time) (bool, error) {
			return store.AddSyncedWatchlistEntry(ctx, profileID, mediaItemID, at)
		},
		localRemove: func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemID string) error {
			_, err := store.RemoveSyncedWatchlistEntry(ctx, conn.ProfileID, mediaItemID, conn.ID)
			return err
		},
		localList: func(ctx context.Context, store userstore.UserStore, profileID string, limit, offset int) ([]listRow, error) {
			entries, err := store.ListWatchlist(ctx, profileID, limit, offset)
			if err != nil {
				return nil, err
			}
			rows := make([]listRow, 0, len(entries))
			for _, entry := range entries {
				rows = append(rows, listRow{MediaItemID: entry.MediaItemID, AddedAt: entry.AddedAt})
			}
			return rows, nil
		},
		localPresent: func(ctx context.Context, store userstore.UserStore, conn Connection, mediaItemIDs []string) (map[string]bool, error) {
			if !conn.SyncWatchlistRemovalsEnabled {
				return store.ListWatchlistByMediaItems(ctx, conn.ProfileID, mediaItemIDs)
			}
			return store.ListWatchlistByMediaItemsForSync(ctx, conn.ProfileID, conn.ID, mediaItemIDs)
		},
		setLastSync: func(update *ConnectionSyncUpdate, at time.Time) { update.LastWatchlistSyncAt = &at },
		setImportCounts: func(run *SyncRun, found, imported int) {
			run.InboundWatchlistFound, run.InboundWatchlistImported = found, imported
		},
		setExportCounts: func(run *SyncRun, found, sent int) {
			run.OutboundWatchlistFound, run.OutboundWatchlistSent = found, sent
		},
		setRemovalCount: func(run *SyncRun, removed int) { run.WatchlistRemovalsSent = removed },
		orderEnabled:    func(c Connection) bool { return c.SyncWatchlistOrderEnabled },
		capOrder:        func(c Capabilities) bool { return c.ProvidesWatchlistOrder },
		applyOrder: func(ctx context.Context, store userstore.UserStore, profileID string, orderedIDs []string) error {
			return store.ReplaceWatchlistOrder(ctx, profileID, orderedIDs)
		},
	}
}

func (s *Service) listBindings() []listBinding {
	return []listBinding{s.favoritesBinding(), s.watchlistBinding()}
}

var errListAccountChanged = errors.New("watch provider list account changed")

func sameListBinding(current, expected Connection) bool {
	return current.ID == expected.ID && current.ProviderAccountID == expected.ProviderAccountID &&
		current.ListBindingGeneration == expected.ListBindingGeneration
}

// prepareLockedListConnection reloads the configuration of the queued binding
// before any provider call. A new binding must get its own sync or event.
func (s *Service) prepareLockedListConnection(ctx context.Context, expected Connection, provider Provider, enabled func(Connection) bool) (Connection, ServerConfig, error) {
	current, err := s.reloadConnection(ctx, expected)
	if err != nil {
		return Connection{}, ServerConfig{}, err
	}
	if !sameListBinding(current, expected) {
		return Connection{}, ServerConfig{}, errListAccountChanged
	}
	ready := func(conn Connection) bool {
		return enabled(conn) && (conn.RateLimitedUntil == nil || !conn.RateLimitedUntil.After(s.now()))
	}
	if !ready(current) {
		return Connection{}, ServerConfig{}, nil
	}
	cfg, err := s.serverConfig(ctx, current.Provider)
	if err != nil {
		return Connection{}, ServerConfig{}, err
	}
	current, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, current)
	if err != nil {
		return Connection{}, ServerConfig{}, err
	}
	if !sameListBinding(current, expected) {
		return Connection{}, ServerConfig{}, errListAccountChanged
	}
	if !ready(current) {
		return Connection{}, ServerConfig{}, nil
	}
	return current, cfg, nil
}

func (s *Service) bindingForKind(kind ListKind) (listBinding, bool) {
	switch kind {
	case ListKindFavorites:
		return s.favoritesBinding(), true
	case ListKindWatchlist:
		return s.watchlistBinding(), true
	default:
		return listBinding{}, false
	}
}

type ImportListResult struct {
	Found     int
	Imported  int
	Unmatched int
	Removed   int
	Warnings  []string
	// added counts the imported items that were new to the local list;
	// Imported also counts the ones it already held.
	added int
}

// changedLocalList reports whether the import added to or removed from the
// local list.
func (r ImportListResult) changedLocalList() bool {
	return r.added > 0 || r.Removed > 0
}

type importListVersions map[string]string

// advance carries forward a write the import proved it made against its own
// snapshot. A concurrent change breaks the chain for the rest of the batch.
func (versions importListVersions) advance(mediaItemID, previous, next string) {
	if previous != "" && next != "" && versions[mediaItemID] == previous {
		versions[mediaItemID] = next
	}
}

// importList pulls the provider's list (favorites or watchlist) and mirrors it
// into the local list, recording shadow state and reconciling remote removals.
func (s *Service) importList(ctx context.Context, conn Connection, cfg ServerConfig, provider Provider, b listBinding) (ImportListResult, error) {
	if s.matcher == nil {
		return ImportListResult{}, fmt.Errorf("watch provider matcher is not configured")
	}
	if s.storeProvider == nil {
		return ImportListResult{}, fmt.Errorf("user store provider is not configured")
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return ImportListResult{}, fmt.Errorf("open user store: %w", err)
	}
	// A listing can only confirm the local removal or re-add the run knew
	// about before asking the provider for its list.
	states, err := s.repo.ListListItemStates(ctx, conn.ID, b.kind)
	if err != nil {
		return ImportListResult{}, err
	}
	observedVersions := make(importListVersions, len(states))
	for _, state := range states {
		observedVersions[state.MediaItemID] = state.RowVersion
	}
	batch, ok, err := b.fetchBatch(ctx, cfg, conn, provider)
	if err != nil {
		return ImportListResult{}, err
	}
	if !ok {
		return ImportListResult{}, fmt.Errorf("provider %q does not implement %s import", conn.Provider, b.kind)
	}
	var result ImportListResult
	err = s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
		var err error
		result, err = s.applyImportedList(ctx, conn, store, b, provider.Capabilities(), batch, observedVersions)
		return err
	})
	return result, err
}

func (s *Service) applyImportedList(ctx context.Context, conn Connection, store userstore.UserStore, b listBinding, caps Capabilities, batch FavoriteImportBatch, observedVersions importListVersions) (ImportListResult, error) {
	rows := batch.Rows
	result := ImportListResult{Found: len(rows), Warnings: append([]string{}, batch.Warnings...)}
	// Reconciling first lets a promoted title's library item, which takes
	// over the title's row, receive a removal in this batch.
	if err := s.reconcileLocalListTitles(ctx, conn, b, observedVersions); err != nil {
		return result, err
	}
	states, err := s.repo.ListListItemStates(ctx, conn.ID, b.kind)
	if err != nil {
		return result, err
	}
	existingByRemoteKey := listItemStatesByRemoteKey(states, rows)
	var removalsPending map[string]time.Time
	var pendingTitles map[string][]string
	if b.removalsEnabled(conn) {
		removalsPending, pendingTitles = listItemsPendingRemoval(states)
	}
	titlesSince, titlesWired, err := s.listTitlesSince(ctx, conn, b)
	if err != nil {
		return result, err
	}
	seenRemote := make(remoteListPresence, len(rows))
	// orderedIDs records matched local ids in the order the provider returned
	// them, so an order-providing list (e.g. MDBList watchlist) can mirror its
	// sort locally.
	orderedIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Removed {
			unlisted, err := s.applyRemoteListTombstone(ctx, conn, store, b, row, existingByRemoteKey, observedVersions, &result)
			if err != nil {
				return result, err
			}
			// The provider no longer lists them, so a later row in this batch
			// that lists one again is a new add, not the listing a pending
			// local removal waits on.
			for _, id := range unlisted {
				delete(removalsPending, id)
			}
			continue
		}
		// The provider still lists the title even when the row matches no
		// single library item, for example when two items carry its id. Its
		// key format can differ from the one stored at export (Trakt keys
		// shows by TVDB id first), so every id the row carries counts.
		key := row.ProviderItemKey
		if key == "" {
			key = providerItemKeyForRemoteFavorite(row)
		}
		ids := []string{key, prefixedID("imdb", row.IMDbID), prefixedID("tmdb", row.TMDBID), prefixedID("tvdb", row.TVDBID)}
		seenRemote.add(row.Kind, key, ids[1:]...)
		match, reason, err := s.matcher.Match(ctx, row.HistoryRecord())
		if err != nil {
			return result, err
		}
		if match == nil {
			kept, err := s.trackListTitle(ctx, conn, b, row, key, removalsPending, pendingTitles, titlesSince != nil, &result)
			if err != nil {
				return result, err
			}
			if kept {
				continue
			}
			result.Unmatched++
			if reason != "" {
				result.Warnings = append(result.Warnings, reason)
			}
			continue
		}
		waits, err := s.waitsForMatchedListRemoval(ctx, conn, store, b, match.MediaItemID, row, ids, removalsPending, pendingTitles)
		if err != nil {
			return result, err
		}
		if waits {
			continue
		}
		added, err := b.localAdd(ctx, store, conn.ProfileID, match.MediaItemID, row.FavoritedAt)
		if err != nil {
			return result, err
		}
		if added {
			result.added++
		}
		orderedIDs = append(orderedIDs, match.MediaItemID)
		result.Imported++
		listedAt := row.FavoritedAt
		// Each entry is tracked as soon as it is added, so a run that fails on
		// a later row leaves no entry the provider's removals can't reach.
		if err := s.repo.UpsertListItemStates(ctx, []ListItemState{{
			ConnectionID:     conn.ID,
			ListKind:         b.kind,
			MediaItemID:      match.MediaItemID,
			ProviderItemKey:  key,
			Kind:             row.Kind,
			Title:            row.Title,
			Year:             row.Year,
			RemotePresent:    true,
			LocalPresent:     true,
			LastSeenRemoteAt: &listedAt,
			LastSeenLocalAt:  &listedAt,
			KeepRemoval:      true,
			RowVersion:       observedVersions[match.MediaItemID],
		}}); err != nil {
			return result, err
		}
	}
	if !batch.Incremental {
		if err := s.reconcileMissingRemoteListItems(ctx, conn, store, b, seenRemote, &result); err != nil {
			return result, err
		}
	}
	return result, s.completeListImport(ctx, conn, store, b, caps, batch, orderedIDs, titlesSince, titlesWired)
}

func (s *Service) completeListImport(
	ctx context.Context, conn Connection, store userstore.UserStore, b listBinding, caps Capabilities,
	batch FavoriteImportBatch, orderedIDs []string, titlesSince *time.Time, titlesWired bool,
) error {
	s.requestQueuedListTitles(ctx, conn, b, titlesSince)
	if titlesWired && titlesSince == nil {
		if err := s.repo.MarkWatchlistTitlesSince(ctx, conn.ID); err != nil {
			return err
		}
	}
	// An incremental response is only a delta; replacing the whole local order
	// with that subset would discard every item absent from the delta.
	if !batch.Incremental && b.applyOrder != nil && b.orderEnabled != nil && b.capOrder != nil &&
		b.orderEnabled(conn) && b.capOrder(caps) {
		if err := b.applyOrder(ctx, store, conn.ProfileID, orderedIDs); err != nil {
			return err
		}
	}
	now := s.now()
	update := flowSucceeded(now)
	b.setLastSync(&update, now)
	update.SyncCursors = batch.UpdatedCursors
	update.ExpectedProviderAccountID = &conn.ProviderAccountID
	update.ExpectedListBindingGeneration = &conn.ListBindingGeneration
	return s.repo.UpdateConnectionSyncState(ctx, conn.ID, update)
}

// listItemsPendingRemoval maps each item whose local removal has not reached
// the provider yet to when it left the local list, when removals sync. The
// provider still lists these items, so an import must not add them back from
// that listing: a failed removal retries later in the run, and a removal held
// because another library item shares the key stays until that item leaves
// too. titles maps each ID and provider key a pending row knows to the media
// item IDs of the rows that know it (see pendingTitleKey), for a listing of
// the title in its other form or under another TMDB ID. One title can have
// several rows: a library item's, and one per TMDB ID it was listed under.
func listItemsPendingRemoval(states []ListItemState) (map[string]time.Time, map[string][]string) {
	pending := make(map[string]time.Time)
	titles := make(map[string][]string)
	for _, state := range states {
		if !state.LocalPresent && state.RemotePresent {
			var removedAt time.Time
			if state.LastRemovedLocalAt != nil {
				removedAt = *state.LastRemovedLocalAt
			}
			pending[state.MediaItemID] = removedAt
			indexPendingTitle(titles, state)
		}
	}
	return pending, titles
}

func listItemStatesByRemoteKey(states []ListItemState, rows []RemoteFavorite) map[string][]ListItemState {
	hasTombstone := false
	for _, row := range rows {
		if row.Removed {
			hasTombstone = true
			break
		}
	}
	if !hasTombstone {
		return nil
	}
	// Several library items can share a key, such as two items for one title
	// with the same IMDb id. A library item that took over title rows at
	// promotion also answers to the keys and IDs those rows knew.
	byRemoteKey := make(map[string][]ListItemState, len(states))
	for _, state := range states {
		keys := []string{strings.TrimSpace(state.ProviderItemKey)}
		if _, title := watchlistTitleFromListItemID(state.MediaItemID); !title {
			keys = append(keys, state.TitleIDs...)
		}
		for i, key := range keys {
			if key != "" && !slices.Contains(keys[:i], key) {
				byRemoteKey[key] = append(byRemoteKey[key], state)
			}
		}
	}
	return byRemoteKey
}

// removedAtProvider reports whether a listed item the provider no longer lists
// was removed there, and so has to leave the local list too. The provider can
// also lack it because it never got it, or because it carried out a removal
// made in Silo before the item was added back. A listed row keeps the time of
// such a removal until the next import or export records the item as listed.
func removedAtProvider(state ListItemState) bool {
	return state.LocalPresent && state.RemotePresent && state.LastRemovedLocalAt == nil
}

// applyRemoteListTombstone applies a provider removal to the rows with its key
// and returns the media items it marked as no longer listed by the provider.
func (s *Service) applyRemoteListTombstone(
	ctx context.Context,
	conn Connection,
	store userstore.UserStore,
	b listBinding,
	row RemoteFavorite,
	existingByRemoteKey map[string][]ListItemState,
	observedVersions importListVersions,
	result *ImportListResult,
) ([]string, error) {
	key := strings.TrimSpace(row.ProviderItemKey)
	// Point into the map's rows so a later tombstone for the key in this
	// batch sees them already removed.
	existing := existingByRemoteKey[key]
	var states []*ListItemState
	for i := range existing {
		if row.Kind == "" || existing[i].Kind == "" || existing[i].Kind == row.Kind {
			states = append(states, &existing[i])
		}
	}
	if key == "" || len(states) == 0 {
		result.Warnings = append(result.Warnings, "watch sync provider returned an unknown list removal")
		return nil, nil
	}
	// Copies of one title share a kind and all leave. A movie and a series
	// with the same key are different titles, and a tombstone without a kind
	// cannot say which one left.
	if !sameListItemKind(states) {
		result.Warnings = append(result.Warnings, "watch sync provider returned a list removal for "+key+" that matches more than one title")
		return nil, nil
	}
	now := s.now()
	unlisted := make([]string, 0, len(states))
	for _, state := range states {
		removed, version, err := s.applyImportedListRemoval(ctx, conn, store, b, *state, now, result)
		if err != nil {
			return nil, err
		}
		if removed {
			state.LocalPresent = false
		}
		if version != "" {
			observedVersions.advance(state.MediaItemID, state.RowVersion, version)
			state.RowVersion = version
		}
		state.RemotePresent = false
		unlisted = append(unlisted, state.MediaItemID)
	}
	return unlisted, nil
}

// sameListItemKind reports whether the rows name one kind of title. A row
// without a kind matches any.
func sameListItemKind(states []*ListItemState) bool {
	kind := ""
	for _, state := range states {
		switch {
		case state.Kind == "":
		case kind == "":
			kind = state.Kind
		case state.Kind != kind:
			return false
		}
	}
	return true
}

func (s *Service) reconcileMissingRemoteListItems(ctx context.Context, conn Connection, store userstore.UserStore, b listBinding, seenRemote remoteListPresence, result *ImportListResult) error {
	states, err := s.repo.ListListItemStates(ctx, conn.ID, b.kind)
	if err != nil {
		return err
	}
	missing := make([]ListItemState, 0, len(states))
	for _, state := range states {
		if state.RemotePresent && state.ProviderItemKey != "" && !seenRemote.listed(state.Kind, state.ProviderItemKey) {
			missing = append(missing, state)
		}
	}
	heldIDs, err := s.heldTitleIDs(ctx, conn, b, missing)
	if err != nil {
		return err
	}
	now := s.now()
	for _, state := range missing {
		// A title row, or a library item that took over one at promotion,
		// stays while the provider lists the title under another of its IDs,
		// and takes that listing's key so a removal reaches it.
		ids := state.TitleIDs
		if title, ok := watchlistTitleFromListItemID(state.MediaItemID); ok && heldIDs != nil {
			ids = heldIDs[title]
		}
		if key, ok := seenRemote.listedKeyForAny(state.Kind, ids); ok {
			if err := s.repo.SetListItemProviderKey(ctx, conn.ID, b.kind, state.MediaItemID, key); err != nil {
				return err
			}
			continue
		}
		if _, _, err := s.applyImportedListRemoval(ctx, conn, store, b, state, now, result); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applyImportedListRemoval(ctx context.Context, conn Connection, store userstore.UserStore, b listBinding, state ListItemState, at time.Time, result *ImportListResult) (bool, string, error) {
	remove := b.removalsEnabled(conn) && removedAtProvider(state)
	if remove {
		if err := s.removeLocalListItem(ctx, store, conn, b, state); err != nil {
			return false, "", err
		}
		result.Removed++
	}
	version, err := s.repo.MarkListItemImportedRemoval(ctx, conn, state, at, remove)
	return remove, version, err
}

type ExportListResult struct {
	LocalFound int
	Queued     int
	Sent       int
	Failed     int
	Warnings   []string
}

// exportList pushes the local list (favorites or watchlist) to the provider,
// sending only items not yet known-present remotely.
func (s *Service) exportList(ctx context.Context, conn Connection, cfg ServerConfig, provider Provider, b listBinding) (ExportListResult, error) {
	if s.storeProvider == nil {
		return ExportListResult{}, fmt.Errorf("user store provider is not configured")
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return ExportListResult{}, fmt.Errorf("open user store: %w", err)
	}
	removed, err := s.removedListItems(ctx, conn, b)
	if err != nil {
		return ExportListResult{}, err
	}
	rows, err := b.localList(ctx, store, conn.ProfileID, 10000, 0)
	if err != nil {
		return ExportListResult{}, err
	}
	result := ExportListResult{LocalFound: len(rows)}
	items, states, warnings, err := s.localItemsFromRows(ctx, conn, b, rows)
	if err != nil {
		return result, err
	}
	result.Warnings = append(result.Warnings, warnings...)
	if b.removalsEnabled(conn) {
		items, states, err = s.excludePendingRemovals(ctx, conn, b, items, states, removed)
		if err != nil {
			return result, err
		}
	}
	titleItems, titleStates, err := s.localListTitles(ctx, conn, b)
	if err != nil {
		return result, err
	}
	result.LocalFound += len(titleItems)
	items = append(items, titleItems...)
	states = append(states, titleStates...)
	if err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
		return s.recordListedItems(ctx, states, removed)
	}); err != nil {
		return result, err
	}
	for {
		pending, err := s.repo.ListPendingListItemExports(ctx, conn.ID, b.kind, 100)
		if err != nil {
			return result, err
		}
		if len(pending) == 0 {
			break
		}
		byMedia := make(map[string]LocalFavorite, len(items))
		for _, item := range items {
			byMedia[item.MediaItemID] = item
		}
		toSend := make([]LocalFavorite, 0, len(pending))
		var unsendable []LocalFavorite
		for _, state := range pending {
			if item, ok := byMedia[state.MediaItemID]; ok {
				toSend = append(toSend, item)
			} else {
				unsendable = append(unsendable, LocalFavorite{MediaItemID: state.MediaItemID})
			}
		}
		// An item can leave the list after the read above.
		left, err := s.stillAbsentLocally(ctx, conn, b, s.checkableListItems(b, toSend))
		if err != nil {
			return result, err
		}
		toSend = withoutListItems(toSend, left)
		if err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
			return s.settleUnsendableListItems(ctx, conn, b, append(unsendable, left...))
		}); err != nil {
			return result, err
		}
		if len(toSend) == 0 {
			continue
		}
		result.Queued += len(toSend)
		exportResult, ok, err := b.exportItems(ctx, cfg, conn, provider, toSend)
		if !ok {
			return result, fmt.Errorf("provider %q does not implement %s export", conn.Provider, b.kind)
		}
		unsent, recordErr := s.recordExportedListItems(ctx, conn, b, toSend, exportResult)
		result.Sent += len(toSend) - len(unsent)
		if errors.Is(recordErr, errListAccountChanged) {
			return result, recordErr
		}
		if err != nil {
			// Rate-limited items are not failures: leave them pending so the
			// next run (after the deferral) retries without churning state.
			if _, limited := AsRateLimited(err); limited {
				return result, errors.Join(err, recordErr)
			}
			for _, item := range unsent {
				if writeErr := s.repo.MarkListItemError(ctx, conn, b.kind, item.MediaItemID, err.Error()); errors.Is(writeErr, errListAccountChanged) {
					return result, writeErr
				}
			}
			result.Failed += len(unsent)
			return result, errors.Join(err, recordErr)
		}
		if recordErr != nil {
			return result, recordErr
		}
		for _, item := range unsent {
			// Anything not confirmed sent (not_found, failed, or omitted from the
			// provider response) is marked with an error so it leaves the pending
			// set this run; the next run's UpsertListItemStates clears the error
			// and re-attempts, so transient failures still retry.
			msg := exportFailureReason(exportResult, item, b.kind)
			if err := s.repo.MarkListItemError(ctx, conn, b.kind, item.MediaItemID, msg); err != nil {
				return result, err
			}
			result.Warnings = append(result.Warnings, msg+": "+item.MediaItemID)
		}
	}
	now := s.now()
	update := flowSucceeded(now)
	b.setLastSync(&update, now)
	update.ExpectedProviderAccountID = &conn.ProviderAccountID
	update.ExpectedListBindingGeneration = &conn.ListBindingGeneration
	if err := s.repo.UpdateConnectionSyncState(ctx, conn.ID, update); err != nil {
		return result, err
	}
	return result, nil
}

// removePendingListItems pushes pending local removals to the provider (items
// dropped locally but still present remotely).
func (s *Service) removePendingListItems(ctx context.Context, conn Connection, cfg ServerConfig, provider Provider, b listBinding) (int, error) {
	if err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
		return s.reconcileLocalListTitles(ctx, conn, b, nil)
	}); err != nil {
		return 0, err
	}
	removed := 0
	// Advance past rows held by a local re-add and rows the provider did not
	// accept. They stay pending for the next run. The visited set also keeps
	// rows whose sort fields change meanwhile from being attempted twice.
	attempted := make(map[string]bool)
	var after *ListItemState
	for {
		var pending []ListItemState
		var items []LocalFavorite
		if err := s.repo.WithListBinding(ctx, conn, func(ctx context.Context) error {
			var err error
			pending, err = s.repo.ListPendingListItemRemovals(ctx, conn.ID, b.kind, after, 100)
			if err != nil || len(pending) == 0 {
				return err
			}
			items = make([]LocalFavorite, 0, len(pending))
			for _, state := range pending {
				if attempted[state.MediaItemID] {
					continue
				}
				attempted[state.MediaItemID] = true
				items = append(items, LocalFavorite{
					MediaItemID:     state.MediaItemID,
					ProviderItemKey: state.ProviderItemKey,
					Kind:            state.Kind,
					Title:           state.Title,
					Year:            state.Year,
				})
			}
			items, err = s.listRemovalKeysStillAbsent(ctx, conn, b, items)
			return err
		}); err != nil {
			return removed, err
		}
		if len(pending) == 0 {
			return removed, nil
		}
		after = &pending[len(pending)-1]
		if len(items) == 0 {
			continue
		}
		result, ok, err := b.removeItems(ctx, cfg, conn, provider, items)
		if !ok {
			return removed, fmt.Errorf("provider %q does not implement %s removal", conn.Provider, b.kind)
		}
		recorded, recordErr := s.recordRemovedListItems(ctx, conn, b, items, result, s.now())
		removed += recorded
		if err := errors.Join(err, recordErr); err != nil {
			// The other rows stay pending, so the next scheduled run retries them.
			return removed, err
		}
	}
}

// Bound the writes for each provider result, even if its call was canceled
// after the provider applied some changes.
const listResultWriteTimeout = 10 * time.Second

// recordExportedListItems records the items the provider accepted and returns
// the others. Call it even when the export failed: a provider that takes items
// one by one returns the ones it accepted before the failure.
func (s *Service) recordExportedListItems(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, result ExportResult) ([]LocalFavorite, error) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listResultWriteTimeout)
	defer cancel()
	now := s.now()
	var unsent []LocalFavorite
	for i, item := range items {
		if sent, _ := exportItemOutcome(result, item.MediaItemID, item.ProviderItemKey); !sent {
			unsent = append(unsent, item)
			continue
		}
		if err := s.repo.MarkListItemExported(writeCtx, conn, b.kind, item.MediaItemID, now); err != nil {
			return append(unsent, items[i:]...), err
		}
	}
	return unsent, nil
}

// recordRemovedListItems records the items the provider removed (Sent) or
// didn't have (NotFound), and returns how many. Like recordExportedListItems,
// it applies to a failed call too. The other rows stay pending removal.
func (s *Service) recordRemovedListItems(ctx context.Context, conn Connection, b listBinding, items []LocalFavorite, result ExportResult, at time.Time) (int, error) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listResultWriteTimeout)
	defer cancel()
	recorded := 0
	for _, item := range items {
		if sent, notFound := exportItemOutcome(result, item.MediaItemID, item.ProviderItemKey); !sent && !notFound {
			continue
		}
		if err := s.repo.MarkListItemRemoteRemoved(writeCtx, conn, b.kind, item.MediaItemID, at); err != nil {
			return recorded, err
		}
		recorded++
	}
	return recorded, nil
}

func (s *Service) localItemsFromRows(ctx context.Context, conn Connection, b listBinding, rows []listRow) ([]LocalFavorite, []ListItemState, []string, error) {
	ids := make([]string, 0, len(rows))
	addedAtByID := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		ids = append(ids, row.MediaItemID)
		if addedAt, err := time.Parse(time.RFC3339, row.AddedAt); err == nil {
			addedAtByID[row.MediaItemID] = addedAt
		}
	}
	resolved, err := s.resolveListMediaItems(ctx, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	items := make([]LocalFavorite, 0, len(rows))
	states := make([]ListItemState, 0, len(rows))
	var warnings []string
	for _, row := range rows {
		item, ok := resolved[row.MediaItemID]
		if !ok {
			warnings = append(warnings, string(b.kind)+" media item not found: "+row.MediaItemID)
			continue
		}
		item.FavoritedAt = addedAtByID[row.MediaItemID]
		if item.FavoritedAt.IsZero() {
			item.FavoritedAt = s.now()
		}
		if item.Kind != historyimport.KindMovie && item.Kind != historyimport.KindSeries {
			warnings = append(warnings, string(b.kind)+" kind is not supported by provider: "+row.MediaItemID)
			continue
		}
		if item.ProviderItemKey == "" {
			warnings = append(warnings, string(b.kind)+" item has no provider ids: "+row.MediaItemID)
			continue
		}
		items = append(items, item)
		listedAt := item.FavoritedAt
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
	}
	return items, states, warnings, nil
}

type listMediaResolver interface {
	GetListMediaItems(ctx context.Context, mediaItemIDs []string) (map[string]LocalFavorite, error)
}

// resolveListMediaItems loads the identity (kind, title, external ids) of
// movies and series by media item id. Unknown ids are absent from the result.
func (s *Service) resolveListMediaItems(ctx context.Context, ids []string) (map[string]LocalFavorite, error) {
	resolver, ok := s.repo.(listMediaResolver)
	if !ok {
		return nil, fmt.Errorf("list media resolver is not configured")
	}
	return resolver.GetListMediaItems(ctx, ids)
}
