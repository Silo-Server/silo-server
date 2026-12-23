package watchsync

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/watchstate"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	testProviderAccountID    = "account-1"
	testAccessToken          = "access"
	testBearerTokenType      = "Bearer"
	testCursorOne            = "cursor-1"
	testDPoPTokenType        = "DPoP"
	testHistoryExportID      = "export-1"
	testHistoryScope         = "history"
	testMovieMediaID         = "movie-1"
	testMovieProviderItemKey = "movie:tmdb:603"
	testOldAccessToken       = "old-access"
	testOldRefreshToken      = "old-refresh"
	testOneValue             = "one"
	testPluginUsername       = "alice"
	testRefreshToken         = "refresh"
	testReconnectRequired    = "reconnect required"
	testRotatedAccessToken   = "rotated-access"
	testSecretValue          = "secret"
	testValidatedToken       = "validated-token"
)

// serviceFakeRepo implements the Repository methods the kept tests reach; any
// other call panics on the nil embedded interface.
type serviceFakeRepo struct {
	Repository
	connections            map[string]Connection
	watchlistTitlesSince   map[string]time.Time
	dueConnections         []Connection
	sessions               map[string]DeviceAuthSession
	settings               map[string]string
	syncRuns               []SyncRun
	historyExports         []HistoryExport
	historyLookupIDs       []string
	historyLookupLimit     int
	historyPageSizes       []int
	listItemStates         []ListItemState
	listItemVersion        int
	ratingStates           []RatingSyncState
	droppedStates          []DroppedSyncState
	listMedia              map[string]LocalFavorite
	mediaTitles            map[string]MediaTitles
	mediaTitlesRelease     chan struct{} // when set, title lookups stall until it closes
	mediaTitleLookups      [][]string
	scrobbleConnections    []Connection
	scrobbleSessions       []ScrobbleSession
	pendingReconciliations []ScrobbleSession
	reconciledScrobbles    map[string]time.Time
	scrobbleUpdates        []scrobbleUpdate
	reopenedScrobbles      []scrobbleUpdate
	confirmedScrobbles     map[string]bool
	confirmingScrobbles    map[string]time.Time
	markSatisfiedErr       error
	markLocalRemovedErr    error
	upsertListItemErr      error
	markHistoryStatusErr   error
	syncRunMu              sync.Mutex
	scrobbleMu             sync.Mutex
	// ratingLockBusy simulates another node holding a connection's rating
	// sync lock; ratingLocks records each lock taken, with whether it waited.
	ratingLockBusy map[string]bool
	ratingLocks    []string
	// tokenRefreshMu gives the token refresh lock its one-holder-at-a-time
	// behavior. onTokenRefreshWait runs as a caller starts waiting for the
	// lock; beforeTokenRefresh stands in for another holder that finishes just
	// before this caller acquires it.
	tokenRefreshMu     sync.Mutex
	onTokenRefreshWait func()
	beforeTokenRefresh func()
	// upsertRatingErr fails UpsertRatingSyncStates when set.
	upsertRatingErr error
}

type scrobbleUpdate struct {
	playbackSessionID string
	connectionID      string
	action            string
	positionSeconds   float64
	historyID         string
	lastError         string
	stopSentAt        *time.Time
}

func newServiceFakeRepo() *serviceFakeRepo {
	return &serviceFakeRepo{
		connections:         make(map[string]Connection),
		sessions:            make(map[string]DeviceAuthSession),
		confirmedScrobbles:  make(map[string]bool),
		confirmingScrobbles: make(map[string]time.Time),
		reconciledScrobbles: make(map[string]time.Time),
		settings: map[string]string{
			"watchsync.trakt.client_id":     "client-id",
			"watchsync.trakt.client_secret": "client-secret",
			"watchsync.simkl.client_id":     "client-id",
			"watchsync.simkl.client_secret": "client-secret",
		},
	}
}

func (r *serviceFakeRepo) GetServerSetting(_ context.Context, key string) (string, error) {
	return r.settings[key], nil
}

func (r *serviceFakeRepo) UpsertAuthSession(
	_ context.Context,
	session DeviceAuthSession,
) (DeviceAuthSession, error) {
	if session.ID == "" {
		session.ID = "auth-1"
	}
	r.sessions[session.ID] = session
	return session, nil
}

func (r *serviceFakeRepo) GetAuthSession(_ context.Context, id string) (DeviceAuthSession, error) {
	session, ok := r.sessions[id]
	if !ok {
		return DeviceAuthSession{}, errors.New("missing auth session")
	}
	return session, nil
}

func (r *serviceFakeRepo) UpsertConnection(
	ctx context.Context,
	conn Connection,
) (Connection, error) {
	if conn.ID == "" {
		conn.ID = "conn-1"
	}
	key := connectionKey(conn.Provider, conn.UserID, conn.ProfileID)
	if old, ok := r.connections[key]; ok {
		conn.ListBindingGeneration = old.ListBindingGeneration
		if old.ProviderAccountID != conn.ProviderAccountID {
			conn.ListBindingGeneration++
			conn.SyncCursors = signInSyncCursors(maps.Clone(old.SyncCursors), old.ProviderAccountID, conn.ProviderAccountID)
			_, err := r.WithRatingSyncLock(ctx, old.ID, true, func(context.Context) error {
				r.ratingStates = slices.DeleteFunc(r.ratingStates, func(state RatingSyncState) bool {
					return state.ConnectionID == conn.ID && state.ProviderAccountID != conn.ProviderAccountID
				})
				r.droppedStates = slices.DeleteFunc(r.droppedStates, func(state DroppedSyncState) bool {
					return state.ConnectionID == conn.ID && state.ProviderAccountID != conn.ProviderAccountID
				})
				r.connections[key] = cloneConnectionForTest(conn)
				return nil
			})
			if err != nil {
				return Connection{}, err
			}
			return cloneConnectionForTest(conn), nil
		}
	}
	conn = cloneConnectionForTest(conn)
	r.connections[key] = conn
	return cloneConnectionForTest(conn), nil
}

func (r *serviceFakeRepo) GetConnection(
	_ context.Context,
	provider string,
	userID int,
	profileID string,
) (Connection, bool, error) {
	conn, ok := r.connections[connectionKey(provider, userID, profileID)]
	return cloneConnectionForTest(conn), ok, nil
}

func (r *serviceFakeRepo) UpdateConnectionTokens(ctx context.Context, expected, updated Connection) (Connection, error) {
	current, ok, err := r.GetConnectionByID(ctx, expected.ID)
	if err != nil {
		return Connection{}, err
	}
	if !ok {
		return Connection{}, ErrConnectionNotFound
	}
	if !connectionCredentialsMatch(current, expected) {
		return Connection{}, ErrStaleConnection
	}
	current = connectionWithTokens(current, storedTokens(updated))
	if updated.LastError != expected.LastError {
		current.LastError = updated.LastError
	}
	return r.UpsertConnection(ctx, current)
}

func (r *serviceFakeRepo) UpdateConnectionSyncState(_ context.Context, id string, update ConnectionSyncUpdate) error {
	if id == "" {
		return nil
	}
	for key, conn := range r.connections {
		if conn.ID == id {
			r.connections[key] = applyConnectionSyncUpdateForTest(conn, update)
		}
	}
	for i, conn := range r.scrobbleConnections {
		if conn.ID == id {
			r.scrobbleConnections[i] = applyConnectionSyncUpdateForTest(conn, update)
		}
	}
	return nil
}

// applyConnectionSyncUpdateForTest mirrors UpdateConnectionSyncState's SQL.
func applyConnectionSyncUpdateForTest(conn Connection, update ConnectionSyncUpdate) Connection {
	conn = cloneConnectionForTest(conn)
	for _, field := range []struct {
		dst **time.Time
		src *time.Time
	}{
		{&conn.LastInboundSyncAt, update.LastInboundSyncAt},
		{&conn.LastProgressSyncAt, update.LastProgressSyncAt},
		{&conn.LastOutboundSyncAt, update.LastOutboundSyncAt},
		{&conn.LastFavoritesSyncAt, update.LastFavoritesSyncAt},
		{&conn.LastWatchlistSyncAt, update.LastWatchlistSyncAt},
	} {
		if field.src != nil {
			at := *field.src
			*field.dst = &at
		}
	}
	deferred := update.ClearRateLimitBy != nil && conn.RateLimitedUntil != nil &&
		conn.RateLimitedUntil.After(*update.ClearRateLimitBy)
	if update.LastError != nil && (*update.LastError != "" || !deferred) {
		conn.LastError = *update.LastError
	}
	switch {
	case update.RateLimitedUntil != nil:
		until := *update.RateLimitedUntil
		conn.RateLimitedUntil = &until
	case update.ClearRateLimitBy != nil && conn.RateLimitedUntil != nil &&
		!conn.RateLimitedUntil.After(*update.ClearRateLimitBy):
		conn.RateLimitedUntil = nil
	}
	conn.SyncCursors = mergeSyncCursors(conn.SyncCursors, update.SyncCursors)
	return conn
}

func (r *serviceFakeRepo) DeferConnectionsForAccount(
	_ context.Context,
	origin Connection,
	until time.Time,
	lastError string,
) (int, error) {
	current, ok := r.connections[connectionKey(origin.Provider, origin.UserID, origin.ProfileID)]
	if !ok || origin.ProviderAccountID == "" || !sameListBinding(current, origin) {
		return 0, nil
	}
	deferred := 0
	for key, conn := range r.connections {
		if conn.Provider != origin.Provider || conn.ProviderAccountID != origin.ProviderAccountID {
			continue
		}
		untilCopy := until
		conn.RateLimitedUntil = &untilCopy
		conn.LastError = lastError
		r.connections[key] = conn
		deferred++
	}
	return deferred, nil
}

// withConnection stores conn the way a connected profile's row exists before
// a sync, and returns it.
func (r *serviceFakeRepo) withConnection(conn Connection) Connection {
	r.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn
	return conn
}

func (r *serviceFakeRepo) GetConnectionByID(_ context.Context, id string) (Connection, bool, error) {
	for _, conn := range r.connections {
		if conn.ID == id {
			return cloneConnectionForTest(conn), true, nil
		}
	}
	for _, conn := range r.scrobbleConnections {
		if conn.ID == id {
			return cloneConnectionForTest(conn), true, nil
		}
	}
	return Connection{}, false, nil
}

func (r *serviceFakeRepo) DeleteConnection(
	_ context.Context,
	provider string,
	userID int,
	profileID string,
) error {
	delete(r.connections, connectionKey(provider, userID, profileID))
	return nil
}

func (r *serviceFakeRepo) ListConnectionsDueForSync(
	_ context.Context,
	_ time.Time,
) ([]Connection, error) {
	out := make([]Connection, 0, len(r.dueConnections))
	for _, conn := range r.dueConnections {
		out = append(out, cloneConnectionForTest(conn))
	}
	return out, nil
}

func (r *serviceFakeRepo) AdmitSyncRun(ctx context.Context, expected Connection, run SyncRun) (syncRunAdmission, error) {
	r.syncRunMu.Lock()
	defer r.syncRunMu.Unlock()
	if err := ctx.Err(); err != nil {
		return syncRunAdmission{}, err
	}
	conn, ok := r.connections[connectionKey(expected.Provider, expected.UserID, expected.ProfileID)]
	if !ok || (expected.ID != "" && expected.ID != conn.ID) {
		return syncRunAdmission{}, ErrConnectionNotFound
	}
	admitted := syncRunAdmission{Connection: cloneConnectionForTest(conn)}
	now := run.StartedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if conn.RateLimitedUntil != nil && conn.RateLimitedUntil.After(now) {
		admitted.RetryAfterSeconds = ceilSeconds(conn.RateLimitedUntil.Sub(now))
		return admitted, nil
	}
	for i := len(r.syncRuns) - 1; i >= 0; i-- {
		active := &r.syncRuns[i]
		if active.ConnectionID != conn.ID ||
			(active.Status != string(SyncRunStatusQueued) && active.Status != string(SyncRunStatusRunning)) ||
			(run.Trigger != "manual" && active.Trigger != "manual") {
			continue
		}
		if !active.StartedAt.IsZero() && now.Sub(active.StartedAt) <= manualSyncTimeout {
			admitted.Run = *active
			return admitted, nil
		}
		if run.Trigger == "manual" {
			active.Status = string(SyncRunStatusFailed)
			active.Error = "watch provider sync timed out before completion"
			active.CompletedAt = new(now)
		}
	}
	if run.Trigger == "manual" {
		for i := len(r.syncRuns) - 1; i >= 0; i-- {
			latest := r.syncRuns[i]
			if latest.ConnectionID != conn.ID {
				continue
			}
			reference := latest.StartedAt
			if latest.CompletedAt != nil {
				reference = *latest.CompletedAt
			}
			admitted.RetryAfterSeconds = retryAfterSeconds(now, reference, manualSyncCooldown)
			if admitted.RetryAfterSeconds > 0 {
				return admitted, nil
			}
			break
		}
	}
	run.ConnectionID, run.Provider, run.StartedAt = conn.ID, conn.Provider, now
	admitted.Run = r.createSyncRunLocked(run)
	admitted.Created = true
	return admitted, nil
}

func (r *serviceFakeRepo) createSyncRunLocked(run SyncRun) SyncRun {
	if run.ID == "" {
		run.ID = "run-" + strconv.Itoa(len(r.syncRuns)+1)
	}
	if run.Status == "" {
		run.Status = string(SyncRunStatusRunning)
	}
	if run.StartedAt.IsZero() {
		run.StartedAt = time.Now()
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = run.StartedAt
	}
	r.syncRuns = append(r.syncRuns, run)
	return run
}

func (r *serviceFakeRepo) CompleteSyncRun(_ context.Context, run SyncRun) (SyncRun, error) {
	r.syncRunMu.Lock()
	defer r.syncRunMu.Unlock()
	for i := range r.syncRuns {
		if r.syncRuns[i].ID == run.ID {
			if run.CreatedAt.IsZero() {
				run.CreatedAt = r.syncRuns[i].CreatedAt
			}
			if run.StartedAt.IsZero() {
				run.StartedAt = r.syncRuns[i].StartedAt
			}
			r.syncRuns[i] = run
			return run, nil
		}
	}
	return SyncRun{}, errors.New("missing sync run")
}

func (r *serviceFakeRepo) ListLocalWatchEventConnections(_ context.Context, userID int, profileID string, kind LocalWatchEventKind) ([]Connection, error) {
	var conns []Connection
	for _, conn := range r.connections {
		if conn.UserID != userID || conn.ProfileID != profileID {
			continue
		}
		if conn.RateLimitedUntil != nil && conn.RateLimitedUntil.After(time.Now()) {
			continue
		}
		if kind == LocalWatchEventMarkedWatched && conn.ExportWatchedEnabled {
			conns = append(conns, cloneConnectionForTest(conn))
		}
	}
	return conns, nil
}

func (r *serviceFakeRepo) UpsertHistoryExports(_ context.Context, exports []HistoryExport) error {
	for _, export := range exports {
		if export.ID == "" {
			export.ID = "export-" + strconv.Itoa(len(r.historyExports)+1)
		}
		replaced := false
		for i := range r.historyExports {
			if r.historyExports[i].HistoryID == export.HistoryID && r.historyExports[i].ConnectionID == export.ConnectionID {
				existing := r.historyExports[i]
				export.ID = existing.ID
				export.AttemptCount = existing.AttemptCount
				if existing.Status == historyExportStatusSent || existing.Status == historyExportStatusSatisfiedByScrobble || existing.Status == historyExportStatusNotFound || existing.AttemptCount >= 5 {
					export.Status = existing.Status
				}
				r.historyExports[i] = export
				replaced = true
				break
			}
		}
		if !replaced {
			r.historyExports = append(r.historyExports, export)
		}
	}
	return nil
}

func (r *serviceFakeRepo) ListPendingHistoryExports(_ context.Context, connectionID string, after HistoryExportCursor, limit int) ([]HistoryExport, error) {
	r.historyPageSizes = append(r.historyPageSizes, limit)
	var exports []HistoryExport
	for _, export := range r.historyExports {
		if export.ConnectionID == connectionID &&
			(export.Status == historyExportStatusPending || export.Status == historyExportStatusFailed) && export.AttemptCount < 5 &&
			(after.ID == "" || export.WatchedAt.After(after.WatchedAt) ||
				(export.WatchedAt.Equal(after.WatchedAt) && export.ID > after.ID)) {
			exports = append(exports, export)
		}
	}
	slices.SortStableFunc(exports, func(a, b HistoryExport) int {
		if c := a.WatchedAt.Compare(b.WatchedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	if limit > 0 && len(exports) > limit {
		exports = exports[:limit]
	}
	return exports, nil
}

func (r *serviceFakeRepo) ListPendingHistoryExportsByHistoryIDs(_ context.Context, connectionID string, historyIDs []string, limit int) ([]HistoryExport, error) {
	r.historyLookupIDs = append([]string(nil), historyIDs...)
	r.historyLookupLimit = limit
	wanted := make(map[string]struct{}, len(historyIDs))
	for _, historyID := range historyIDs {
		wanted[historyID] = struct{}{}
	}
	var exports []HistoryExport
	for _, export := range r.historyExports {
		_, matches := wanted[export.HistoryID]
		if export.ConnectionID == connectionID && matches &&
			(export.Status == historyExportStatusPending || export.Status == historyExportStatusFailed) && export.AttemptCount < 5 {
			exports = append(exports, export)
			if limit > 0 && len(exports) >= limit {
				break
			}
		}
	}
	return exports, nil
}

func (r *serviceFakeRepo) MarkHistoryExportStatus(_ context.Context, id string, status string, lastError string) error {
	if r.markHistoryStatusErr != nil {
		return r.markHistoryStatusErr
	}
	for i := range r.historyExports {
		if r.historyExports[i].ID == id {
			if r.historyExports[i].Status == historyExportStatusSent || r.historyExports[i].Status == historyExportStatusSatisfiedByScrobble || r.historyExports[i].Status == historyExportStatusNotFound {
				return nil
			}
			r.historyExports[i].Status = status
			r.historyExports[i].AttemptCount++
			r.historyExports[i].LastError = lastError
			return nil
		}
	}
	return nil
}

func (r *serviceFakeRepo) MarkHistoryExportSatisfiedByScrobble(_ context.Context, connectionID string, historyID string) error {
	if r.markSatisfiedErr != nil {
		return r.markSatisfiedErr
	}
	for i := range r.historyExports {
		if r.historyExports[i].ConnectionID == connectionID && r.historyExports[i].HistoryID == historyID {
			if r.historyExports[i].Status == historyExportStatusSent || r.historyExports[i].Status == historyExportStatusNotFound {
				return nil
			}
			r.historyExports[i].Status = historyExportStatusSatisfiedByScrobble
			return nil
		}
	}
	return nil
}

func (r *serviceFakeRepo) UpsertListItemStates(_ context.Context, states []ListItemState) error {
	return r.upsertListItemStates(states, false)
}

func (r *serviceFakeRepo) upsertListItemStates(states []ListItemState, handoff bool) error {
	if r.upsertListItemErr != nil {
		return r.upsertListItemErr
	}
	for _, state := range states {
		if state.ListKind == "" {
			state.ListKind = ListKindFavorites
		}
		r.listItemVersion++
		version := strconv.Itoa(r.listItemVersion)
		replaced := false
		for i := range r.listItemStates {
			if r.listItemStates[i].ConnectionID == state.ConnectionID &&
				r.listItemStates[i].ListKind == state.ListKind &&
				r.listItemStates[i].MediaItemID == state.MediaItemID {
				if state.ID == "" {
					state.ID = r.listItemStates[i].ID
				}
				state.CreatedAt = r.listItemStates[i].CreatedAt
				// Mirror Postgres: empty identity fields keep the stored ones,
				// and title IDs add up.
				old := r.listItemStates[i]
				state.ProviderItemKey = cmp.Or(state.ProviderItemKey, old.ProviderItemKey)
				state.Kind = cmp.Or(state.Kind, old.Kind)
				state.Title = cmp.Or(state.Title, old.Title)
				state.Year = cmp.Or(state.Year, old.Year)
				state.TitleIDs = mergeTitleIDsForTest(old.TitleIDs, state.TitleIDs)
				sameVersion := state.RowVersion != "" && old.RowVersion == state.RowVersion
				confirmedListing := state.RemotePresent && state.LastSeenRemoteAt != nil
				state.RemotePresent = state.RemotePresent || old.RemotePresent
				state.LocalPresent = state.LocalPresent && (old.LocalPresent || !state.KeepRemoval || sameVersion || (confirmedListing && old.LastRemovedLocalAt == nil))
				switch {
				case state.LocalPresent && confirmedListing && !handoff && (!state.KeepRemoval || sameVersion):
					state.LastRemovedLocalAt = nil
				case state.KeepRemoval || state.LastRemovedLocalAt == nil:
					state.LastRemovedLocalAt = old.LastRemovedLocalAt
				}
				state.RowVersion = version
				r.listItemStates[i] = state
				replaced = true
				break
			}
		}
		if !replaced {
			if state.ID == "" {
				state.ID = "list-item-" + strconv.Itoa(len(r.listItemStates)+1)
			}
			if state.CreatedAt.IsZero() {
				state.CreatedAt = time.Now()
			}
			state.RowVersion = version
			r.listItemStates = append(r.listItemStates, state)
		}
	}
	return nil
}

func (r *serviceFakeRepo) TryHandOverListTitle(_ context.Context, _ Connection, state ListItemState) (bool, string, error) {
	var matched bool
	for _, current := range r.listItemStates {
		if current.ConnectionID == state.ConnectionID && current.ListKind == state.ListKind && current.MediaItemID == state.MediaItemID {
			matched = state.RowVersion != "" && current.RowVersion == state.RowVersion
			if !current.LocalPresent && !matched {
				return false, "", nil
			}
		}
	}
	state.KeepRemoval = true
	if err := r.upsertListItemStates([]ListItemState{state}, true); err != nil {
		return false, "", err
	}
	if matched {
		return true, strconv.Itoa(r.listItemVersion), nil
	}
	return true, "", nil
}

func (r *serviceFakeRepo) WatchlistTitlesSince(_ context.Context, connectionID string) (*time.Time, error) {
	if since, ok := r.watchlistTitlesSince[connectionID]; ok {
		return &since, nil
	}
	return nil, nil
}

func (r *serviceFakeRepo) MarkWatchlistTitlesSince(_ context.Context, connectionID string) error {
	if _, ok := r.watchlistTitlesSince[connectionID]; ok {
		return nil
	}
	if r.watchlistTitlesSince == nil {
		r.watchlistTitlesSince = map[string]time.Time{}
	}
	r.watchlistTitlesSince[connectionID] = time.Now()
	return nil
}

func mergeTitleIDsForTest(a, b []string) []string {
	out := slices.Clone(a)
	for _, id := range b {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (r *serviceFakeRepo) ListListItemStates(_ context.Context, connectionID string, kind ListKind) ([]ListItemState, error) {
	var states []ListItemState
	for i := range r.listItemStates {
		state := &r.listItemStates[i]
		if state.ConnectionID == connectionID && state.ListKind == kind {
			if state.RowVersion == "" {
				r.listItemVersion++
				state.RowVersion = strconv.Itoa(r.listItemVersion)
			}
			states = append(states, *state)
		}
	}
	return states, nil
}

func (r *serviceFakeRepo) ListPendingListItemRemovals(_ context.Context, connectionID string, kind ListKind, after *ListItemState, limit int) ([]ListItemState, error) {
	var states []ListItemState
	for _, state := range r.listItemStates {
		if state.ConnectionID == connectionID && state.ListKind == kind && !state.LocalPresent && state.RemotePresent && state.LastError == "" &&
			!r.listItemKeyHeldElsewhere(state) && (after == nil || comparePendingListRemovals(state, *after) > 0) {
			states = append(states, state)
		}
	}
	slices.SortFunc(states, comparePendingListRemovals)
	if limit > 0 && len(states) > limit {
		states = states[:limit]
	}
	return states, nil
}

func comparePendingListRemovals(a, b ListItemState) int {
	if order := cmp.Compare(boolRank(a.LastRemovedLocalAt == nil), boolRank(b.LastRemovedLocalAt == nil)); order != 0 {
		return order
	}
	if a.LastRemovedLocalAt != nil {
		if order := a.LastRemovedLocalAt.Compare(*b.LastRemovedLocalAt); order != 0 {
			return order
		}
	}
	if order := a.UpdatedAt.Compare(b.UpdatedAt); order != 0 {
		return order
	}
	return cmp.Compare(a.MediaItemID, b.MediaItemID)
}

func (r *serviceFakeRepo) ListListItemAliases(_ context.Context, connectionID string, kind ListKind, keys []string) ([]LocalFavorite, error) {
	var items []LocalFavorite
	for _, state := range r.listItemStates {
		if state.ConnectionID == connectionID && state.ListKind == kind && containsString(keys, state.ProviderItemKey) {
			items = append(items, LocalFavorite{MediaItemID: state.MediaItemID, Kind: state.Kind, ProviderItemKey: state.ProviderItemKey})
		}
	}
	return items, nil
}

func (r *serviceFakeRepo) listItemKeyHeldElsewhere(state ListItemState) bool {
	if state.ProviderItemKey == "" {
		return false
	}
	for _, other := range r.listItemStates {
		if other.ConnectionID == state.ConnectionID && other.ListKind == state.ListKind &&
			other.ProviderItemKey == state.ProviderItemKey && other.Kind == state.Kind &&
			other.MediaItemID != state.MediaItemID && other.LocalPresent {
			return true
		}
	}
	return false
}

func (r *serviceFakeRepo) SetListItemProviderKey(_ context.Context, connectionID string, kind ListKind, mediaItemID, key string) error {
	r.markListItem(connectionID, kind, mediaItemID, func(state *ListItemState) { state.ProviderItemKey = key })
	return nil
}

func (r *serviceFakeRepo) markListItem(connectionID string, kind ListKind, mediaItemID string, apply func(*ListItemState)) {
	for i := range r.listItemStates {
		if r.listItemStates[i].ConnectionID == connectionID && r.listItemStates[i].ListKind == kind && r.listItemStates[i].MediaItemID == mediaItemID {
			apply(&r.listItemStates[i])
			r.listItemVersion++
			r.listItemStates[i].RowVersion = strconv.Itoa(r.listItemVersion)
		}
	}
}

func (r *serviceFakeRepo) MarkListItemExported(_ context.Context, conn Connection, kind ListKind, mediaItemID string, exportedAt time.Time) error {
	// Mirror Postgres: successful transitions clear last_error.
	r.markListItem(conn.ID, kind, mediaItemID, func(s *ListItemState) {
		s.RemotePresent = true
		if s.LocalPresent {
			s.LastRemovedLocalAt = nil
		} else if s.LastRemovedLocalAt == nil || s.LastRemovedLocalAt.Before(exportedAt) {
			s.LastRemovedLocalAt = &exportedAt
		}
		s.LastExportedAt = &exportedAt
		s.LastError = ""
	})
	return nil
}

func (r *serviceFakeRepo) MarkListItemRemoteRemoved(_ context.Context, conn Connection, kind ListKind, mediaItemID string, removedAt time.Time) error {
	r.markListItem(conn.ID, kind, mediaItemID, func(s *ListItemState) {
		s.RemotePresent = false
		s.LastRemovedRemoteAt = &removedAt
		s.LastError = ""
	})
	return nil
}

func (r *serviceFakeRepo) MarkListItemImportedRemoval(_ context.Context, conn Connection, state ListItemState, removedAt time.Time, removedLocally bool) (string, error) {
	var matched bool
	r.markListItem(conn.ID, state.ListKind, state.MediaItemID, func(s *ListItemState) {
		matched = (removedLocally || state.LastRemovedLocalAt != nil) && s.RowVersion == state.RowVersion
		if removedLocally {
			s.LocalPresent = false
		}
		s.RemotePresent = false
		s.LastRemovedRemoteAt = &removedAt
		s.LastError = ""
	})
	if matched {
		return strconv.Itoa(r.listItemVersion), nil
	}
	return "", nil
}

func (r *serviceFakeRepo) MarkListItemLocalRemoved(_ context.Context, conn Connection, kind ListKind, mediaItemID string, removedAt time.Time) error {
	return r.markListItemLocalRemoved(conn.ID, kind, mediaItemID, removedAt)
}

func (r *serviceFakeRepo) markListItemLocalRemoved(connectionID string, kind ListKind, mediaItemID string, removedAt time.Time) error {
	if r.markLocalRemovedErr != nil {
		return r.markLocalRemovedErr
	}
	r.markListItem(connectionID, kind, mediaItemID, func(s *ListItemState) {
		if !s.LocalPresent {
			return
		}
		s.LocalPresent = false
		s.LastRemovedLocalAt = &removedAt
		s.LastError = ""
	})
	return nil
}

func (r *serviceFakeRepo) MarkListItemError(_ context.Context, conn Connection, kind ListKind, mediaItemID, lastError string) error {
	return r.markListItemError(conn.ID, kind, mediaItemID, lastError)
}

func (r *serviceFakeRepo) markListItemError(connectionID string, kind ListKind, mediaItemID, lastError string) error {
	r.markListItem(connectionID, kind, mediaItemID, func(s *ListItemState) {
		if s.LocalPresent && !s.RemotePresent {
			s.LastError = lastError
		}
	})
	return nil
}

func (r *serviceFakeRepo) UndoListItemLocalRemoved(_ context.Context, conn Connection, kind ListKind, mediaItemID string, removedAt time.Time) error {
	r.markListItem(conn.ID, kind, mediaItemID, func(s *ListItemState) {
		if s.LastRemovedLocalAt != nil && s.LastRemovedLocalAt.Equal(removedAt) {
			s.LocalPresent = true
		}
	})
	return nil
}

func (r *serviceFakeRepo) SettleUnsendableListItemExport(_ context.Context, connectionID string, kind ListKind, mediaItemID string, listed bool, at time.Time, reason string) error {
	if listed {
		return r.markListItemError(connectionID, kind, mediaItemID, reason)
	}
	return r.markListItemLocalRemoved(connectionID, kind, mediaItemID, at)
}

func (r *serviceFakeRepo) ListRatingEventConnections(_ context.Context, userID int, profileID string) ([]Connection, error) {
	var conns []Connection
	for _, conn := range r.connections {
		if conn.UserID == userID && conn.ProfileID == profileID && conn.ExportRatingsEnabled {
			conns = append(conns, cloneConnectionForTest(conn))
		}
	}
	return conns, nil
}

func (r *serviceFakeRepo) ListRatingSyncStates(_ context.Context, connectionID, providerAccountID string, mediaItemIDs []string) ([]RatingSyncState, error) {
	var states []RatingSyncState
	for _, state := range r.ratingStates {
		if state.ConnectionID != connectionID || state.ProviderAccountID != providerAccountID {
			continue
		}
		if mediaItemIDs != nil && !containsString(mediaItemIDs, state.MediaItemID) {
			continue
		}
		states = append(states, state)
	}
	return states, nil
}

func (r *serviceFakeRepo) UpsertRatingSyncStates(_ context.Context, states []RatingSyncState) error {
	if r.upsertRatingErr != nil && len(states) > 0 {
		return r.upsertRatingErr
	}
	for _, state := range states {
		replaced := false
		for i := range r.ratingStates {
			existing := &r.ratingStates[i]
			if existing.ConnectionID == state.ConnectionID && existing.MediaItemID == state.MediaItemID {
				if state.Kind == "" {
					state.Kind = existing.Kind
				}
				if state.ProviderItemKey == "" {
					state.ProviderItemKey = existing.ProviderItemKey
				}
				*existing = state
				replaced = true
				break
			}
		}
		if !replaced {
			r.ratingStates = append(r.ratingStates, state)
		}
	}
	return nil
}

func (r *serviceFakeRepo) WithRatingSyncLock(ctx context.Context, connectionID string, wait bool, fn func(context.Context) error) (bool, error) {
	if r.ratingLockBusy[connectionID] {
		if wait {
			return false, context.DeadlineExceeded
		}
		return false, nil
	}
	mode := "try"
	if wait {
		mode = "wait"
	}
	r.ratingLocks = append(r.ratingLocks, mode+":"+connectionID)
	return true, fn(ctx)
}

func (r *serviceFakeRepo) WithListSyncLock(ctx context.Context, _ string, _ ListKind, fn func(context.Context) error) error {
	return fn(ctx)
}

func (r *serviceFakeRepo) WithListBinding(ctx context.Context, conn Connection, fn func(context.Context) error) error {
	if current, ok, _ := r.GetConnectionByID(ctx, conn.ID); ok && !sameListBinding(current, conn) {
		return errListAccountChanged
	}
	return fn(ctx)
}

func (r *serviceFakeRepo) WithTokenRefreshLock(ctx context.Context, _ string, fn func(context.Context) error) error {
	if r.onTokenRefreshWait != nil {
		r.onTokenRefreshWait()
	}
	r.tokenRefreshMu.Lock()
	defer r.tokenRefreshMu.Unlock()
	if r.beforeTokenRefresh != nil {
		r.beforeTokenRefresh()
	}
	return fn(ctx)
}

func (r *serviceFakeRepo) DeleteRatingSyncStates(_ context.Context, connectionID, providerAccountID string, mediaItemIDs []string) error {
	kept := r.ratingStates[:0]
	for _, state := range r.ratingStates {
		if state.ConnectionID == connectionID && state.ProviderAccountID == providerAccountID && containsString(mediaItemIDs, state.MediaItemID) {
			continue
		}
		kept = append(kept, state)
	}
	r.ratingStates = kept
	return nil
}

func (r *serviceFakeRepo) ListDroppedEventConnections(_ context.Context, userID int, profileID string) ([]Connection, error) {
	var conns []Connection
	for _, conn := range r.connections {
		if conn.UserID == userID && conn.ProfileID == profileID && conn.SyncDroppedEnabled {
			conns = append(conns, cloneConnectionForTest(conn))
		}
	}
	return conns, nil
}

func (r *serviceFakeRepo) ListDroppedSyncStates(_ context.Context, connectionID, providerAccountID string, seriesIDs []string) ([]DroppedSyncState, error) {
	var states []DroppedSyncState
	for _, state := range r.droppedStates {
		if state.ConnectionID != connectionID || state.ProviderAccountID != providerAccountID {
			continue
		}
		if seriesIDs != nil && !containsString(seriesIDs, state.SeriesID) {
			continue
		}
		states = append(states, state)
	}
	return states, nil
}

func (r *serviceFakeRepo) UpsertDroppedSyncStates(_ context.Context, states []DroppedSyncState) error {
	for _, state := range states {
		state.UpdatedAt = time.Now()
		replaced := false
		for i := range r.droppedStates {
			existing := &r.droppedStates[i]
			if existing.ConnectionID == state.ConnectionID && existing.SeriesID == state.SeriesID {
				if state.ProviderItemKey == "" {
					state.ProviderItemKey = existing.ProviderItemKey
				}
				*existing = state
				replaced = true
				break
			}
		}
		if !replaced {
			r.droppedStates = append(r.droppedStates, state)
		}
	}
	return nil
}

func (r *serviceFakeRepo) DeleteDroppedSyncStates(_ context.Context, connectionID, providerAccountID string, seriesIDs []string) error {
	kept := r.droppedStates[:0]
	for _, state := range r.droppedStates {
		if state.ConnectionID == connectionID && state.ProviderAccountID == providerAccountID && containsString(seriesIDs, state.SeriesID) {
			continue
		}
		kept = append(kept, state)
	}
	r.droppedStates = kept
	return nil
}

func (r *serviceFakeRepo) UpdateRatingCursors(_ context.Context, connectionID, providerAccountID string, remove []string, set map[string]string) error {
	for key, conn := range r.connections {
		if conn.ID != connectionID || conn.ProviderAccountID != providerAccountID {
			continue
		}
		cursors := cloneStringMapForTest(conn.SyncCursors)
		for _, k := range remove {
			delete(cursors, k)
		}
		for k, v := range set {
			cursors[k] = v
		}
		conn.SyncCursors = cursors
		r.connections[key] = conn
	}
	return nil
}

func (r *serviceFakeRepo) GetListMediaItems(_ context.Context, mediaItemIDs []string) (map[string]LocalFavorite, error) {
	result := make(map[string]LocalFavorite, len(mediaItemIDs))
	for _, id := range mediaItemIDs {
		if item, ok := r.listMedia[id]; ok {
			result[id] = item
		}
	}
	return result, nil
}

func (r *serviceFakeRepo) GetMediaTitles(ctx context.Context, mediaItemIDs []string) (map[string]MediaTitles, error) {
	r.scrobbleMu.Lock()
	r.mediaTitleLookups = append(r.mediaTitleLookups, append([]string(nil), mediaItemIDs...))
	r.scrobbleMu.Unlock()
	if r.mediaTitlesRelease != nil {
		select {
		case <-r.mediaTitlesRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	result := make(map[string]MediaTitles, len(mediaItemIDs))
	for _, id := range mediaItemIDs {
		if titles, ok := r.mediaTitles[id]; ok {
			result[id] = titles
		}
	}
	return result, nil
}

func (r *serviceFakeRepo) ListScrobbleConnections(_ context.Context, _ ScrobbleEvent, _ bool) ([]Connection, error) {
	conns := make([]Connection, 0, len(r.scrobbleConnections))
	for _, conn := range r.scrobbleConnections {
		if conn.RateLimitedUntil != nil && conn.RateLimitedUntil.After(time.Now()) {
			continue
		}
		conns = append(conns, cloneConnectionForTest(conn))
	}
	return conns, nil
}

func (r *serviceFakeRepo) UpsertScrobbleSession(_ context.Context, _ ScrobbleEvent, _ string, _ string) error {
	return nil
}

func (r *serviceFakeRepo) PrepareConfirmedScrobbleStop(_ context.Context, event ScrobbleEvent, connectionID string, _ time.Time) (confirmedStopPreparation, time.Time, error) {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	key := event.PlaybackSessionID + "|" + connectionID
	if r.confirmedScrobbles[key] {
		return confirmedStopAlreadySent, time.Time{}, nil
	}
	if !r.confirmingScrobbles[key].IsZero() {
		return confirmedStopInProgress, time.Time{}, nil
	}
	claimVersion := time.Now()
	r.confirmingScrobbles[key] = claimVersion
	r.reopenedScrobbles = append(r.reopenedScrobbles, scrobbleUpdate{
		playbackSessionID: event.PlaybackSessionID,
		connectionID:      connectionID,
		action:            "stop",
		positionSeconds:   event.PositionSeconds,
		historyID:         event.HistoryID,
	})
	return confirmedStopPrepared, claimVersion, nil
}

func (r *serviceFakeRepo) CompleteConfirmedScrobbleStop(_ context.Context, playbackSessionID string, connectionID string, positionSeconds float64, historyID string, claimVersion time.Time, stopSentAt time.Time) error {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	key := playbackSessionID + "|" + connectionID
	if !r.confirmingScrobbles[key].Equal(claimVersion) {
		return errConfirmedStopClaimLost
	}
	delete(r.confirmingScrobbles, key)
	r.confirmedScrobbles[key] = true
	r.scrobbleUpdates = append(r.scrobbleUpdates, scrobbleUpdate{
		playbackSessionID: playbackSessionID,
		connectionID:      connectionID,
		action:            "stop_confirmed",
		positionSeconds:   positionSeconds,
		historyID:         historyID,
		stopSentAt:        &stopSentAt,
	})
	if historyID != "" {
		r.pendingReconciliations = append(r.pendingReconciliations, ScrobbleSession{
			PlaybackSessionID: playbackSessionID, ConnectionID: connectionID, HistoryID: historyID,
		})
	}
	return nil
}

func (r *serviceFakeRepo) FailConfirmedScrobbleStop(_ context.Context, playbackSessionID string, connectionID string, positionSeconds float64, historyID string, claimVersion time.Time, lastError string) error {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	key := playbackSessionID + "|" + connectionID
	if !r.confirmingScrobbles[key].Equal(claimVersion) {
		return errConfirmedStopClaimLost
	}
	delete(r.confirmingScrobbles, key)
	r.scrobbleUpdates = append(r.scrobbleUpdates, scrobbleUpdate{
		playbackSessionID: playbackSessionID,
		connectionID:      connectionID,
		action:            "stop_confirming",
		positionSeconds:   positionSeconds,
		historyID:         historyID,
		lastError:         lastError,
	})
	return nil
}

func (r *serviceFakeRepo) UpdateScrobbleSession(ctx context.Context, playbackSessionID string, connectionID string, action string, positionSeconds float64, _ bool, historyID string, lastError string, stopSentAt *time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	r.scrobbleUpdates = append(r.scrobbleUpdates, scrobbleUpdate{
		playbackSessionID: playbackSessionID,
		connectionID:      connectionID,
		action:            action,
		positionSeconds:   positionSeconds,
		historyID:         historyID,
		lastError:         lastError,
		stopSentAt:        stopSentAt,
	})
	if stopSentAt != nil && historyID != "" {
		r.pendingReconciliations = append(r.pendingReconciliations, ScrobbleSession{
			PlaybackSessionID: playbackSessionID, ConnectionID: connectionID, HistoryID: historyID,
		})
	}
	return nil
}

func (r *serviceFakeRepo) withScrobbleSweepLock(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

func (r *serviceFakeRepo) canSweepScrobble(context.Context, ScrobbleSession, Connection) (bool, error) {
	return true, nil
}

func (r *serviceFakeRepo) recordSweptScrobble(ctx context.Context, session ScrobbleSession, action, lastError string, stopSentAt *time.Time) error {
	return r.UpdateScrobbleSession(ctx, session.PlaybackSessionID, session.ConnectionID, action, session.LastProgress, session.Completed, session.HistoryID, lastError, stopSentAt)
}

func (r *serviceFakeRepo) dateConfirmedScrobble(context.Context, ScrobbleSession) error { return nil }

func (r *serviceFakeRepo) listEndedScrobbles(context.Context, []string, []string) ([]ScrobbleSession, error) {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	return append([]ScrobbleSession(nil), r.scrobbleSessions...), nil
}

func (r *serviceFakeRepo) ListScrobbleStops(_ context.Context, connectionID string, mediaItemIDs []string) (map[string][]time.Time, error) {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	stops := make(map[string][]time.Time)
	for _, session := range r.scrobbleSessions {
		if session.ConnectionID == connectionID && session.StopSentAt != nil && session.HistoryID != "" &&
			slices.Contains(mediaItemIDs, session.MediaItemID) {
			stops[session.MediaItemID] = append(stops[session.MediaItemID], *session.StopSentAt)
		}
	}
	return stops, nil
}

func (r *serviceFakeRepo) ListPendingScrobbleReconciliations(_ context.Context) ([]ScrobbleSession, error) {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	return append([]ScrobbleSession(nil), r.pendingReconciliations...), nil
}

func (r *serviceFakeRepo) MarkScrobbleHistoryReconciled(_ context.Context, playbackSessionID, connectionID string, reconciledAt time.Time) error {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	key := playbackSessionID + "|" + connectionID
	r.reconciledScrobbles[key] = reconciledAt
	remaining := r.pendingReconciliations[:0]
	for _, session := range r.pendingReconciliations {
		if session.PlaybackSessionID == playbackSessionID && session.ConnectionID == connectionID {
			continue
		}
		remaining = append(remaining, session)
	}
	r.pendingReconciliations = remaining
	return nil
}

func (r *serviceFakeRepo) scrobbleUpdatesSnapshot() []scrobbleUpdate {
	r.scrobbleMu.Lock()
	defer r.scrobbleMu.Unlock()
	return append([]scrobbleUpdate(nil), r.scrobbleUpdates...)
}

func connectionKey(provider string, userID int, profileID string) string {
	return provider + "|" + strconv.Itoa(userID) + "|" + profileID
}

func cloneConnectionForTest(conn Connection) Connection {
	conn.SyncCursors = cloneStringMapForTest(conn.SyncCursors)
	conn.ConnectionSettings = cloneStringMapForTest(conn.ConnectionSettings)
	return conn
}

func cloneStringMapForTest(values map[string]string) map[string]string {
	if len(values) == 0 {
		return map[string]string{}
	}
	clone := make(map[string]string, len(values))
	for key, value := range values {
		clone[key] = value
	}
	return clone
}

type authProviderStub struct {
	started       bool
	polled        bool
	pollErr       error
	refreshed     bool
	refreshTokens TokenSet
	refreshErr    error
	beforeRefresh func(context.Context, Connection) error
	// refreshEntered, when set, receives once RefreshToken is called, which
	// then waits for refreshRelease: a refresh in flight at the provider.
	refreshEntered chan<- struct{}
	refreshRelease <-chan struct{}
}

func (p *authProviderStub) Key() string {
	return "trakt"
}

func (p *authProviderStub) DisplayName() string {
	return "Trakt"
}

func (p *authProviderStub) Capabilities() Capabilities {
	return Capabilities{}
}

func (p *authProviderStub) StartDeviceAuth(
	context.Context,
	ServerConfig,
) (DeviceAuthSession, error) {
	p.started = true
	return DeviceAuthSession{
		Provider:        "trakt",
		DeviceCode:      "device",
		UserCode:        "CODE",
		VerificationURL: "https://trakt.tv/activate",
		IntervalSeconds: 5,
		ExpiresAt:       time.Now().Add(time.Minute),
	}, nil
}

func (p *authProviderStub) PollDeviceAuth(
	context.Context,
	ServerConfig,
	DeviceAuthSession,
) (TokenSet, error) {
	p.polled = true
	if p.pollErr != nil {
		return TokenSet{}, p.pollErr
	}
	expires := time.Now().Add(time.Hour)
	return TokenSet{AccessToken: testAccessToken, RefreshToken: testRefreshToken, TokenExpiresAt: &expires}, nil
}

func (p *authProviderStub) RefreshToken(ctx context.Context, _ ServerConfig, conn Connection) (TokenSet, error) {
	if p.refreshEntered != nil {
		p.refreshEntered <- struct{}{}
		<-p.refreshRelease
	}
	p.refreshed = true
	if p.beforeRefresh != nil {
		if err := p.beforeRefresh(ctx, conn); err != nil {
			return TokenSet{}, err
		}
	}
	if p.refreshErr != nil {
		return TokenSet{}, p.refreshErr
	}
	return p.refreshTokens, nil
}

func (p *authProviderStub) LookupAccount(
	context.Context,
	ServerConfig,
	Connection,
) (ProviderAccount, error) {
	return ProviderAccount{ID: "trakt-user-1", Username: "alex"}, nil
}

// historyStubBase is the identity the watched-history stubs share: Trakt
// unless key and source say otherwise.
type historyStubBase struct {
	key    string
	source userstore.WatchHistorySource
}

func (p historyStubBase) Key() string {
	if p.key != "" {
		return p.key
	}
	return "trakt"
}

func (historyStubBase) DisplayName() string {
	return "Trakt"
}

func (p historyStubBase) HistorySource() userstore.WatchHistorySource {
	if p.source == "" {
		return userstore.WatchHistorySourceTrakt
	}
	return p.source
}

type watchedImporterStub struct {
	historyStubBase
	rows []RemoteWatch
}

func (p watchedImporterStub) Capabilities() Capabilities {
	return Capabilities{ImportWatched: true}
}

func (p watchedImporterStub) FetchWatched(context.Context, ServerConfig, Connection) ([]RemoteWatch, error) {
	return p.rows, nil
}

type watchedExporterStub struct {
	exportErr    error
	exportResult ExportResult
	exported     *[]LocalPlay
	remote       []RemotePlay
	precision    time.Duration
	onExport     func()
	historyStubBase
}

func (p watchedExporterStub) Capabilities() Capabilities {
	return Capabilities{ExportWatched: true}
}

func (p watchedExporterStub) FetchHistory(context.Context, ServerConfig, Connection) ([]RemotePlay, error) {
	return p.remote, nil
}

func (p watchedExporterStub) HistoryTimePrecision() time.Duration {
	return p.precision
}

func (p watchedExporterStub) ExportHistory(_ context.Context, _ ServerConfig, _ Connection, plays []LocalPlay) (ExportResult, error) {
	if p.exported != nil {
		*p.exported = append(*p.exported, plays...)
	}
	if p.onExport != nil {
		p.onExport()
	}
	return p.exportResult, p.exportErr
}

type scrobblerStub struct {
	stopErr       error
	refreshed     bool
	refreshTokens TokenSet
	refreshErr    error
	stopConns     chan Connection
	stopEvents    chan ScrobbleEvent
	stopStarted   chan struct{}
	stopRelease   chan struct{}
	stopFailures  *atomic.Int32
}

type keyedScrobblerStub struct {
	scrobblerStub
	key string
}

func (p keyedScrobblerStub) Key() string {
	return p.key
}

func (p keyedScrobblerStub) DisplayName() string {
	return p.key
}

func (p scrobblerStub) Key() string {
	return "trakt"
}

func (p scrobblerStub) DisplayName() string {
	return "Trakt"
}

func (p scrobblerStub) Capabilities() Capabilities {
	return Capabilities{ScrobblePlayback: true}
}

type watchedScrobblerStub struct{ scrobblerStub }

func (watchedScrobblerStub) Capabilities() Capabilities {
	return Capabilities{ScrobblePlayback: true, ExportWatched: true}
}

func (p scrobblerStub) Start(context.Context, ServerConfig, Connection, ScrobbleEvent) error {
	return nil
}

func (p scrobblerStub) Pause(context.Context, ServerConfig, Connection, ScrobbleEvent) error {
	return nil
}

func (p scrobblerStub) Stop(_ context.Context, _ ServerConfig, conn Connection, event ScrobbleEvent) error {
	if p.stopStarted != nil {
		p.stopStarted <- struct{}{}
	}
	if p.stopRelease != nil {
		<-p.stopRelease
	}
	if p.stopConns != nil {
		p.stopConns <- conn
	}
	if p.stopEvents != nil {
		p.stopEvents <- event
	}
	if p.stopFailures != nil && p.stopFailures.Add(-1) >= 0 {
		return errors.New("stop failed")
	}
	return p.stopErr
}

func (p *scrobblerStub) RefreshToken(context.Context, ServerConfig, Connection) (TokenSet, error) {
	p.refreshed = true
	if p.refreshErr != nil {
		return TokenSet{}, p.refreshErr
	}
	return p.refreshTokens, nil
}

func (p *scrobblerStub) StartDeviceAuth(context.Context, ServerConfig) (DeviceAuthSession, error) {
	return DeviceAuthSession{}, nil
}

func (p *scrobblerStub) PollDeviceAuth(context.Context, ServerConfig, DeviceAuthSession) (TokenSet, error) {
	return TokenSet{}, nil
}

func (p *scrobblerStub) LookupAccount(context.Context, ServerConfig, Connection) (ProviderAccount, error) {
	return ProviderAccount{}, nil
}

type orderedScrobblerStub struct {
	mu      sync.Mutex
	calls   []string
	started chan string
	release chan struct{}
}

func newOrderedScrobblerStub() *orderedScrobblerStub {
	stub := &orderedScrobblerStub{
		started: make(chan string, 3),
		release: make(chan struct{}),
	}
	return stub
}

func (p *orderedScrobblerStub) Key() string {
	return "simkl"
}

func (p *orderedScrobblerStub) DisplayName() string {
	return "Simkl"
}

func (p *orderedScrobblerStub) Capabilities() Capabilities {
	return Capabilities{ScrobblePlayback: true}
}

func (p *orderedScrobblerStub) ScrobbleOrderingKey(conn Connection, _ ScrobbleEvent) string {
	return "simkl:" + conn.ID
}

func (p *orderedScrobblerStub) Start(context.Context, ServerConfig, Connection, ScrobbleEvent) error {
	return p.record("start")
}

func (p *orderedScrobblerStub) Pause(context.Context, ServerConfig, Connection, ScrobbleEvent) error {
	return p.record("pause")
}

func (p *orderedScrobblerStub) Stop(context.Context, ServerConfig, Connection, ScrobbleEvent) error {
	return p.record("stop")
}

func (p *orderedScrobblerStub) record(action string) error {
	p.started <- action
	<-p.release
	p.mu.Lock()
	p.calls = append(p.calls, action)
	p.mu.Unlock()
	return nil
}

func (p *orderedScrobblerStub) waitCalls(t *testing.T, count int) []string {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		if len(p.calls) >= count {
			calls := append([]string{}, p.calls...)
			p.mu.Unlock()
			return calls
		}
		calls := append([]string{}, p.calls...)
		p.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("calls = %+v, want %d", calls, count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// registryWith returns a registry holding provider.
func registryWith(t *testing.T, provider Provider) *Registry {
	t.Helper()
	reg := NewRegistry()
	if err := reg.Register(provider); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return reg
}

// openUserDB opens an in-memory SQLite user database with the user schema,
// closed when the test ends.
func openUserDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := userdb.InitSchema(db); err != nil {
		t.Fatalf("InitSchema: %v", err)
	}
	return db
}

type staticStoreProvider struct {
	store userstore.UserStore
}

func (p staticStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}

func (p staticStoreProvider) Close() error {
	return nil
}

type matchedMatcherStub struct {
	mediaItemID string
}

func (m matchedMatcherStub) Match(context.Context, historyimport.Record) (*historyimport.Match, string, error) {
	return &historyimport.Match{MediaItemID: m.mediaItemID}, "", nil
}

type recordingWatchState struct {
	sources   []userstore.WatchHistorySource
	updatedAt []time.Time
	watchedAt []*time.Time
	completed []bool
	positions []float64
	durations []float64
	targetIDs []string
}

func (s *recordingWatchState) RecordImportedWatchIfNewerWithSource(
	_ context.Context,
	_ int,
	_ string,
	targetID string,
	duration float64,
	position float64,
	completed bool,
	updatedAt time.Time,
	watchedAt *time.Time,
	source userstore.WatchHistorySource,
) (bool, error) {
	s.sources = append(s.sources, source)
	s.updatedAt = append(s.updatedAt, updatedAt)
	s.watchedAt = append(s.watchedAt, watchedAt)
	s.completed = append(s.completed, completed)
	s.positions = append(s.positions, position)
	s.durations = append(s.durations, duration)
	s.targetIDs = append(s.targetIDs, targetID)
	return true, nil
}

func TestServiceStartsAndPollsDeviceAuthRejectsMismatchedSession(t *testing.T) {
	repo := newServiceFakeRepo()
	provider := &authProviderStub{}
	reg := registryWith(t, provider)
	service := NewService(repo, reg)

	session, err := service.StartDeviceAuth(context.Background(), 7, "profile-1", "trakt")
	if err != nil {
		t.Fatalf("StartDeviceAuth: %v", err)
	}
	_, err = service.PollDeviceAuth(context.Background(), 7, "profile-2", "trakt", session.ID)
	if err == nil {
		t.Fatal("expected mismatched profile to be rejected")
	}
	if provider.polled {
		t.Fatal("provider was polled before session ownership was verified")
	}
}

func TestServicePollDeviceAuthRejectsExpiredOrCompletedSession(t *testing.T) {
	repo := newServiceFakeRepo()
	provider := &authProviderStub{}
	reg := registryWith(t, provider)
	service := NewService(repo, reg)
	now := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }

	repo.sessions["expired"] = DeviceAuthSession{
		ID:        "expired",
		Provider:  "trakt",
		UserID:    7,
		ProfileID: "profile-1",
		ExpiresAt: now.Add(-time.Second),
	}
	if _, err := service.PollDeviceAuth(context.Background(), 7, "profile-1", "trakt", "expired"); err == nil {
		t.Fatal("expected expired session to be rejected")
	}

	completedAt := now.Add(-time.Minute)
	repo.sessions["completed"] = DeviceAuthSession{
		ID:          "completed",
		Provider:    "trakt",
		UserID:      7,
		ProfileID:   "profile-1",
		ExpiresAt:   now.Add(time.Minute),
		CompletedAt: &completedAt,
	}
	if _, err := service.PollDeviceAuth(context.Background(), 7, "profile-1", "trakt", "completed"); err == nil {
		t.Fatal("expected completed session to be rejected")
	}
	if provider.polled {
		t.Fatal("provider was polled for expired or completed session")
	}
}

func TestServicePluginRefreshPersistsAuthoritativeCredentialsBeforeFault(t *testing.T) {
	repo := newServiceFakeRepo()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	expiresAt := now.Add(-time.Minute)
	client := &fakeWatchSyncPluginClient{refreshResponse: &pluginv1.WatchSyncCredentialResponse{
		Credentials: &pluginv1.WatchSyncCredentials{AccessToken: testRotatedAccessToken, TokenType: testBearerTokenType},
		Fault: &pluginv1.WatchSyncFault{
			Code:        pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL,
			SafeMessage: testReconnectRequired,
		},
	}}
	provider := testPluginProvider(t, client)
	service := NewService(repo, NewRegistry())
	service.now = func() time.Time { return now }
	conn := Connection{
		ID:             "conn-1",
		Provider:       provider.Key(),
		UserID:         7,
		ProfileID:      "profile-1",
		AccessToken:    testOldAccessToken,
		RefreshToken:   testOldRefreshToken,
		TokenExpiresAt: &expiresAt,
	}
	repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn

	if _, err := service.refreshConnectionIfNeeded(context.Background(), provider, ServerConfig{}, conn); !isWatchSyncInvalidCredentialError(err) {
		t.Fatalf("error = %#v", err)
	}
	updated := repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)]
	if updated.AccessToken != testRotatedAccessToken || updated.RefreshToken != "" || updated.TokenExpiresAt != nil {
		t.Fatalf("connection credentials = %#v", updated)
	}
	if updated.LastError != testReconnectRequired {
		t.Fatalf("LastError = %q", updated.LastError)
	}
}

// A scrobbled play comes back from the provider stamped when the stop arrived,
// a second or so after Silo's own row (#3433). The import treats a watch within
// two minutes of a stop this connection sent as that play, and records a watch
// with no such stop: a later play of a short item, a play Silo didn't scrobble
// to this provider, or one another connection scrobbled.
func TestServiceImportWatchedSkipsProviderCopyOfScrobbledPlay(t *testing.T) {
	localPlay := time.Date(2026, 11, 3, 1, 8, 27, 0, time.UTC)
	stopSent := localPlay.Add(time.Second)
	tests := []struct {
		name         string
		connectionID string // of the scrobble session; "" for none
		remote       time.Time
		wantRecorded bool
	}{
		{name: "provider stamp at the stop", connectionID: "conn-1", remote: stopSent},
		{name: "provider stamp two minutes before the stop", connectionID: "conn-1", remote: stopSent.Add(-2 * time.Minute)},
		{name: "provider stamp a minute after the stop", connectionID: "conn-1", remote: stopSent.Add(time.Minute)},
		{name: "a second play of a short item", connectionID: "conn-1", remote: stopSent.Add(3 * time.Minute), wantRecorded: true},
		{name: "a play this connection didn't scrobble", remote: stopSent, wantRecorded: true},
		{name: "a play another connection scrobbled", connectionID: "conn-2", remote: stopSent, wantRecorded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := openUserDB(t)
			store := userdb.NewSQLiteUserStore(db)
			if err := userdb.AddHistory(db, userstore.WatchHistoryEntry{
				ID: "history-1", ProfileID: "profile-1", MediaItemID: testMovieMediaID,
				WatchedAt: localPlay.Format(time.RFC3339), DurationSeconds: 7200, Completed: true,
				Source: userstore.WatchHistorySourcePlayback,
			}); err != nil {
				t.Fatalf("AddHistory: %v", err)
			}
			repo := newServiceFakeRepo()
			if tt.connectionID != "" {
				repo.scrobbleSessions = []ScrobbleSession{{
					PlaybackSessionID: "play-1", ConnectionID: tt.connectionID, MediaItemID: testMovieMediaID,
					HistoryID: "history-1", LastAction: "stop", StopSentAt: &stopSent,
				}}
			}
			remote := tt.remote
			provider := watchedImporterStub{
				historyStubBase: historyStubBase{key: "simkl", source: userstore.WatchHistorySourceSimkl},
				rows: []RemoteWatch{{
					Provider: "simkl", Kind: historyimport.KindMovie, Title: "Inception", LastWatchedAt: &remote,
				}},
			}
			watchState := &recordingWatchState{}
			service := NewService(repo, NewRegistry()).
				WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
				WithWatchState(watchState).
				WithUserStoreProvider(staticStoreProvider{store: store})

			result, err := service.ImportWatched(context.Background(), Connection{
				ID: "conn-1", Provider: "simkl", UserID: 7, ProfileID: "profile-1",
			}, ServerConfig{}, provider)
			if err != nil {
				t.Fatalf("ImportWatched: %v", err)
			}
			if recorded := len(watchState.targetIDs) == 1; recorded != tt.wantRecorded || result.Imported != len(watchState.targetIDs) {
				t.Fatalf("recorded %v (result %+v), want recorded = %v", watchState.targetIDs, result, tt.wantRecorded)
			}
			if tt.wantRecorded {
				return
			}
			// A skipped copy still marks the item completed at the provider's time.
			progress, err := store.GetProgress(context.Background(), "profile-1", testMovieMediaID)
			if err != nil {
				t.Fatalf("GetProgress: %v", err)
			}
			if progress == nil || !progress.Completed || result.ProgressUpdated != 1 {
				t.Fatalf("progress = %+v, result %+v; want completed and counted, so the sync refreshes signals", progress, result)
			}
		})
	}
}

func TestServiceCompletedScrobbleDurablyRetriesSatisfiedPersistenceWithoutResendingStop(t *testing.T) {
	repo := newServiceFakeRepo()
	repo.markSatisfiedErr = errors.New("database unavailable")
	service := NewService(repo, NewRegistry())
	conn := Connection{ID: "conn-1", Provider: "trakt"}
	event := ScrobbleEvent{
		PlaybackSessionID: testPlaybackSessionID,
		HistoryID:         testWatchHistoryID,
		Completed:         true,
	}
	repo.historyExports = []HistoryExport{{ID: testHistoryExportID, ConnectionID: conn.ID, HistoryID: event.HistoryID, Status: historyExportStatusPending}}
	if err := service.dispatchScrobble(context.Background(), watchedScrobblerStub{}, ServerConfig{}, conn, event, "stop", nil); err == nil {
		t.Fatal("expected reconciliation persistence failure")
	}
	if repo.historyExports[0].Status != historyExportStatusPending {
		t.Fatalf("history export status = %q", repo.historyExports[0].Status)
	}
	updates := repo.scrobbleUpdatesSnapshot()
	if len(updates) != 1 || updates[0].stopSentAt == nil {
		t.Fatalf("scrobble updates = %#v", updates)
	}
	if len(repo.pendingReconciliations) != 1 {
		t.Fatalf("pending reconciliations = %#v", repo.pendingReconciliations)
	}
	repo.markSatisfiedErr = nil
	if err := service.SweepOpenScrobbles(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repo.historyExports[0].Status != historyExportStatusSatisfiedByScrobble || len(repo.pendingReconciliations) != 0 {
		t.Fatalf("history exports=%#v pending=%#v", repo.historyExports, repo.pendingReconciliations)
	}
	if updates = repo.scrobbleUpdatesSnapshot(); len(updates) != 1 {
		t.Fatalf("sweeper redispatched remote stop: %#v", updates)
	}
}

func TestServiceOrderedScrobblerDispatchesInQueueOrder(t *testing.T) {
	repo := newServiceFakeRepo()
	repo.scrobbleConnections = []Connection{{ID: "conn-1", Provider: "simkl", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: true}}
	provider := newOrderedScrobblerStub()
	reg := registryWith(t, provider)
	service := NewService(repo, reg)
	event := ScrobbleEvent{
		PlaybackSessionID: "session-1",
		UserID:            7,
		ProfileID:         "profile-1",
		Kind:              historyimport.KindMovie,
		MediaItemID:       testMovieMediaID,
		PositionSeconds:   10,
		DurationSeconds:   100,
	}

	if err := service.ScrobbleStart(context.Background(), event); err != nil {
		t.Fatalf("ScrobbleStart: %v", err)
	}
	if action := <-provider.started; action != "start" {
		t.Fatalf("first dispatch = %q, want start", action)
	}
	if err := service.ScrobblePause(context.Background(), event); err != nil {
		t.Fatalf("ScrobblePause: %v", err)
	}
	if err := service.ScrobbleStop(context.Background(), event); err != nil {
		t.Fatalf("ScrobbleStop: %v", err)
	}
	select {
	case action := <-provider.started:
		t.Fatalf("ordered dispatch advanced to %q before start completed", action)
	case <-time.After(25 * time.Millisecond):
	}

	provider.release <- struct{}{}
	if action := <-provider.started; action != "pause" {
		t.Fatalf("second dispatch = %q, want pause", action)
	}
	provider.release <- struct{}{}
	if action := <-provider.started; action != "stop" {
		t.Fatalf("third dispatch = %q, want stop", action)
	}
	provider.release <- struct{}{}
	calls := provider.waitCalls(t, 3)
	if calls[0] != "start" || calls[1] != "pause" || calls[2] != "stop" {
		t.Fatalf("calls = %+v, want start/pause/stop", calls)
	}
}

type endedSessionStopperStub struct{ keyedScrobblerStub }

func (endedSessionStopperStub) stopsEndedSessions() {}

// A session that ended without a user stop reaches a provider that mirrors
// live sessions as a recorded stop, so the startup sweep does not stop it
// again, while other providers keep the pause that saves progress.
func TestServiceEndedSessionPauseStopsOnlyEndedSessionStoppers(t *testing.T) {
	for _, tt := range []struct {
		name         string
		sessionEnded bool
		wantAction   string
	}{
		{"pause stays a pause", false, "pause"},
		{"ended session stops", true, scrobbleActionStop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newServiceFakeRepo()
			for _, key := range []string{"trakt", "plugin"} {
				repo.settings["watchsync."+key+".client_id"] = "client-id"
				repo.settings["watchsync."+key+".client_secret"] = "client-secret"
			}
			repo.scrobbleConnections = []Connection{
				{ID: "conn-trakt", Provider: "trakt", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: true},
				{ID: "conn-plugin", Provider: "plugin", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: true},
			}
			traktStops := make(chan ScrobbleEvent, 1)
			pluginStops := make(chan ScrobbleEvent, 1)
			reg := NewRegistry()
			if err := reg.Register(scrobblerStub{stopEvents: traktStops}); err != nil {
				t.Fatalf("Register trakt: %v", err)
			}
			if err := reg.Register(endedSessionStopperStub{keyedScrobblerStub{
				scrobblerStub: scrobblerStub{stopEvents: pluginStops}, key: "plugin",
			}}); err != nil {
				t.Fatalf("Register plugin: %v", err)
			}
			service := NewService(repo, reg)

			if err := service.ScrobblePause(context.Background(), ScrobbleEvent{
				PlaybackSessionID: "playback-1",
				UserID:            7,
				ProfileID:         "profile-1",
				MediaItemID:       testMovieMediaID,
				PositionSeconds:   120,
				SessionEnded:      tt.sessionEnded,
			}); err != nil {
				t.Fatalf("ScrobblePause: %v", err)
			}
			waitForScrobbleQueues(t, service)

			if got := len(traktStops); got != 0 {
				t.Fatalf("trakt stops = %d, want 0", got)
			}
			wantPluginStops := 0
			if tt.wantAction == scrobbleActionStop {
				wantPluginStops = 1
			}
			if got := len(pluginStops); got != wantPluginStops {
				t.Fatalf("plugin stops = %d, want %d", got, wantPluginStops)
			}
			pluginStopSent := false
			for _, update := range repo.scrobbleUpdatesSnapshot() {
				want := "pause"
				if update.connectionID == "conn-plugin" {
					want = tt.wantAction
					pluginStopSent = pluginStopSent || update.stopSentAt != nil
				}
				if update.action != want {
					t.Fatalf("%s action = %q, want %q", update.connectionID, update.action, want)
				}
				if update.connectionID == "conn-trakt" && update.stopSentAt != nil {
					t.Fatalf("trakt pause recorded a sent stop: %+v", update)
				}
			}
			if pluginStopSent != (wantPluginStops == 1) {
				t.Fatalf("plugin stop recorded as sent = %v, want %v", pluginStopSent, wantPluginStops == 1)
			}
		})
	}
}

// waitForScrobbleQueues waits until every queued provider dispatch finished.
func waitForScrobbleQueues(t *testing.T, service *Service) {
	t.Helper()
	service.scrobbleQueues.Range(func(_, value any) bool {
		queue := value.(*scrobbleQueue)
		queue.mu.Lock()
		tail := queue.tail
		queue.mu.Unlock()
		if tail == nil {
			return true
		}
		select {
		case <-tail:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for queued scrobbles")
		}
		return true
	})
}

func TestServiceConfirmedStopDoesNotResendSuccessfulProvider(t *testing.T) {
	repo := newServiceFakeRepo()
	repo.scrobbleConnections = []Connection{{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: true}}
	provider := scrobblerStub{stopEvents: make(chan ScrobbleEvent, 2)}
	reg := registryWith(t, provider)
	service := NewService(repo, reg)
	event := ScrobbleEvent{
		PlaybackSessionID: "session-1",
		UserID:            7,
		ProfileID:         "profile-1",
		MediaItemID:       testMovieMediaID,
	}

	if err := service.ScrobbleStopConfirmed(context.Background(), event); err != nil {
		t.Fatalf("first ScrobbleStopConfirmed: %v", err)
	}
	if err := service.ScrobbleStopConfirmed(context.Background(), event); err != nil {
		t.Fatalf("retry ScrobbleStopConfirmed: %v", err)
	}
	select {
	case <-provider.stopEvents:
	default:
		t.Fatal("successful confirmed stop was not dispatched")
	}
	select {
	case duplicate := <-provider.stopEvents:
		t.Fatalf("successful provider received duplicate confirmed stop: %+v", duplicate)
	default:
	}
	if len(repo.reopenedScrobbles) != 1 {
		t.Fatalf("confirmed stop preparations = %+v, want one", repo.reopenedScrobbles)
	}
}

func TestServiceConfirmedStopCannotCompleteReclaimedLease(t *testing.T) {
	repo := newServiceFakeRepo()
	repo.scrobbleConnections = []Connection{{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: true}}
	provider := scrobblerStub{
		stopStarted: make(chan struct{}, 1),
		stopRelease: make(chan struct{}),
	}
	reg := registryWith(t, provider)
	service := NewService(repo, reg)
	event := ScrobbleEvent{
		PlaybackSessionID: "session-1",
		UserID:            7,
		ProfileID:         "profile-1",
		MediaItemID:       testMovieMediaID,
	}

	result := make(chan error, 1)
	go func() {
		result <- service.ScrobbleStopConfirmed(context.Background(), event)
	}()
	select {
	case <-provider.stopStarted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for provider stop")
	}

	key := event.PlaybackSessionID + "|conn-1"
	repo.confirmingScrobbles[key] = time.Now().Add(time.Second)
	close(provider.stopRelease)
	if err := <-result; !errors.Is(err, errConfirmedStopClaimLost) {
		t.Fatalf("stale ScrobbleStopConfirmed error = %v, want claim lost", err)
	}
	if repo.confirmedScrobbles[key] {
		t.Fatal("stale provider worker marked the reclaimed stop confirmed")
	}
}

func TestServiceSweepOpenScrobblesRetriesProviderStop(t *testing.T) {
	repo := newServiceFakeRepo()
	repo.connections[connectionKey("trakt", 7, "profile-1")] = Connection{
		ID:              "conn-1",
		Provider:        "trakt",
		UserID:          7,
		ProfileID:       "profile-1",
		AccessToken:     testAccessToken,
		ScrobbleEnabled: true,
	}
	repo.scrobbleSessions = []ScrobbleSession{{
		PlaybackSessionID: "playback-1",
		ConnectionID:      "conn-1",
		MediaItemID:       testMovieMediaID,
		Kind:              "movie",
		TMDBID:            "603",
		HistoryID:         "history-1",
		LastProgress:      5400,
		DurationSeconds:   7200,
		Completed:         true,
		LastAction:        scrobbleActionStop,
	}}
	provider := scrobblerStub{stopEvents: make(chan ScrobbleEvent, 1)}
	reg := registryWith(t, provider)
	now := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	service := NewService(repo, reg)
	service.now = func() time.Time { return now }

	if err := service.SweepOpenScrobbles(context.Background()); err != nil {
		t.Fatalf("SweepOpenScrobbles: %v", err)
	}

	select {
	case event := <-provider.stopEvents:
		if event.PlaybackSessionID != "playback-1" || event.UserID != 7 || event.ProfileID != "profile-1" {
			t.Fatalf("stop event ownership = %+v, want playback/profile context", event)
		}
		if event.TMDBID != "603" || event.DurationSeconds != 7200 || !event.Completed {
			t.Fatalf("stop event media fields = %+v, want persisted event metadata", event)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for provider stop retry")
	}
	foundClosed := false
	updates := repo.scrobbleUpdatesSnapshot()
	for _, update := range updates {
		if update.action == "stop" && update.stopSentAt != nil {
			foundClosed = true
		}
	}
	if !foundClosed {
		t.Fatalf("scrobble updates = %+v, want successful stop to mark session closed", updates)
	}
}

type sweepScrobblerStub struct {
	scrobblerStub
	sent *[]string
}

func (p sweepScrobblerStub) Pause(_ context.Context, _ ServerConfig, _ Connection, event ScrobbleEvent) error {
	*p.sent = append(*p.sent, fmt.Sprintf("pause %.0f", event.PositionSeconds))
	return nil
}

func (p sweepScrobblerStub) Stop(_ context.Context, _ ServerConfig, _ Connection, event ScrobbleEvent) error {
	*p.sent = append(*p.sent, fmt.Sprintf("stop %.0f", event.PositionSeconds))
	return nil
}

type sweepMirrorStub struct{ sweepScrobblerStub }

func (sweepMirrorStub) stopsEndedSessions() {}

// The sweep sends an ended play only what its provider still lacks. A stop to
// one that keeps the pause could mark an unfinished title watched, and the
// start's position would move the viewer's resume point back.
func TestServiceSweepOpenScrobblesSendsWhatTheProviderLacks(t *testing.T) {
	for _, tt := range []struct {
		name       string
		lastAction string
		lastError  string
		endedAgo   time.Duration
		disabled   bool
		want       string
		wantMirror string
	}{
		{name: "delivered pause", lastAction: "pause", wantMirror: "stop 1000"},
		{name: "failed pause", lastAction: "pause", lastError: "offline", want: "pause 1000", wantMirror: "stop 1000"},
		{name: "pause that got too old during the sweep", lastAction: "pause", lastError: "offline", endedAgo: endedScrobbleWindow + time.Minute, wantMirror: "stop 1000"},
		{name: "cut off while playing", lastAction: "start", wantMirror: "stop 1000"},
		{name: "undelivered stop", lastAction: "stop", want: "stop 1000", wantMirror: "stop 1000"},
		{name: "scrobbling turned off", lastAction: "stop", disabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, mirror := range []bool{false, true} {
				repo := newServiceFakeRepo()
				repo.connections[connectionKey("trakt", 7, "profile-1")] = Connection{
					ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", ScrobbleEnabled: !tt.disabled,
				}
				repo.scrobbleSessions = []ScrobbleSession{{
					PlaybackSessionID: "playback-1", ConnectionID: "conn-1", MediaItemID: testMovieMediaID,
					LastAction: tt.lastAction, LastError: tt.lastError, LastProgress: 1000, DurationSeconds: 7200,
					EndedAt: time.Now().Add(-tt.endedAgo),
				}}
				var sent []string
				want := tt.want
				var provider Provider = sweepScrobblerStub{sent: &sent}
				if mirror {
					want = tt.wantMirror
					provider = sweepMirrorStub{sweepScrobblerStub{sent: &sent}}
				}
				if err := NewService(repo, registryWith(t, provider)).SweepOpenScrobbles(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(sent, ","); got != want {
					t.Errorf("provider that mirrors sessions = %v: sent %q, want %q", mirror, got, want)
				}
			}
		})
	}
}

// rateLimitedImporterStub rate-limits watched import and records whether the
// progress flow was still attempted afterwards.
type rateLimitedImporterStub struct {
	progressCalled *bool
	fetchCalls     *int
}

func (p rateLimitedImporterStub) Key() string         { return "trakt" }
func (p rateLimitedImporterStub) DisplayName() string { return "Trakt" }
func (p rateLimitedImporterStub) Capabilities() Capabilities {
	return Capabilities{ImportWatched: true, ImportProgress: true}
}

func (p rateLimitedImporterStub) FetchWatched(context.Context, ServerConfig, Connection) ([]RemoteWatch, error) {
	if p.fetchCalls != nil {
		*p.fetchCalls++
	}
	return nil, RateLimitedError{Provider: "trakt", RetryAfter: 30 * time.Minute}
}

func (p rateLimitedImporterStub) FetchProgress(context.Context, ServerConfig, Connection) ([]RemoteProgress, error) {
	*p.progressCalled = true
	return nil, nil
}

func (p rateLimitedImporterStub) HistorySource() userstore.WatchHistorySource {
	return userstore.WatchHistorySourceTrakt
}

func TestServiceSyncConnectionDefersOnRateLimit(t *testing.T) {
	db := openUserDB(t)

	repo := newServiceFakeRepo()
	progressCalled := false
	provider := rateLimitedImporterStub{progressCalled: &progressCalled}
	reg := registryWith(t, provider)
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	service := NewService(repo, reg).
		WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
		WithWatchState(noopWatchState{}).
		WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(db)})
	service.now = func() time.Time { return now }
	conn := Connection{
		ID:                    "conn-1",
		Provider:              "trakt",
		UserID:                7,
		ProfileID:             "profile-1",
		AccessToken:           testAccessToken,
		ImportWatchedEnabled:  true,
		ImportProgressEnabled: true,
	}
	repo.connections[connectionKey("trakt", 7, "profile-1")] = conn

	err := service.SyncConnection(context.Background(), conn, "scheduled")
	if err == nil {
		t.Fatal("SyncConnection error = nil, want rate limit failure")
	}
	if progressCalled {
		t.Fatal("progress import ran after the watched import was rate limited")
	}
	updated := repo.connections[connectionKey("trakt", 7, "profile-1")]
	wantUntil := now.Add(30 * time.Minute)
	if updated.RateLimitedUntil == nil || !updated.RateLimitedUntil.Equal(wantUntil) {
		t.Fatalf("RateLimitedUntil = %v, want %v", updated.RateLimitedUntil, wantUntil)
	}
	if !strings.Contains(updated.LastError, "rate limit") {
		t.Fatalf("LastError = %q, want rate limit message", updated.LastError)
	}

	// A manual sync during the deferral must be refused with the remaining wait.
	_, err = service.RequestManualSync(context.Background(), 7, "profile-1", "trakt")
	var cooldown SyncCooldownError
	if !errors.As(err, &cooldown) {
		t.Fatalf("RequestManualSync error = %v, want SyncCooldownError", err)
	}
	if cooldown.RetryAfterSeconds != 30*60 {
		t.Fatalf("RetryAfterSeconds = %d, want %d", cooldown.RetryAfterSeconds, 30*60)
	}
}

func TestServiceLocalWatchEventCommitsPartialResultAndDefersRateLimit(t *testing.T) {
	repo := newServiceFakeRepo()
	provider := watchedExporterStub{
		exportErr:    RateLimitedError{Provider: "trakt", RetryAfter: 72 * time.Hour},
		exportResult: ExportResult{Sent: []string{"history-1"}},
	}
	registry := NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)
	service := NewService(repo, registry)
	service.now = func() time.Time { return now }
	conn := Connection{
		ID:                   "conn-1",
		Provider:             "trakt",
		UserID:               7,
		ProfileID:            "profile-1",
		ProviderAccountID:    testProviderAccountID,
		ExportWatchedEnabled: true,
	}
	repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn

	if err := service.processLocalWatchEvent(context.Background(), LocalWatchEvent{
		Kind:      LocalWatchEventMarkedWatched,
		UserID:    conn.UserID,
		ProfileID: conn.ProfileID,
		Plays: []LocalPlay{{
			HistoryID:       "history-1",
			MediaItemID:     testMovieMediaID,
			ProviderItemKey: testMovieProviderItemKey,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(repo.historyExports) != 1 || repo.historyExports[0].Status != historyExportStatusSent {
		t.Fatalf("history exports = %#v", repo.historyExports)
	}
	updated := repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)]
	wantUntil := now.Add(24 * time.Hour)
	if updated.RateLimitedUntil == nil || !updated.RateLimitedUntil.Equal(wantUntil) {
		t.Fatalf("RateLimitedUntil = %v, want %v", updated.RateLimitedUntil, wantUntil)
	}
}

func TestSyncDueConnectionsSkipsSiblingsOfRateLimitedAccount(t *testing.T) {
	db := openUserDB(t)

	repo := newServiceFakeRepo()
	fetchCalls := 0
	progressCalled := false
	provider := rateLimitedImporterStub{progressCalled: &progressCalled, fetchCalls: &fetchCalls}
	reg := registryWith(t, provider)
	now := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	service := NewService(repo, reg).
		WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
		WithWatchState(noopWatchState{}).
		WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(db)})
	service.now = func() time.Time { return now }

	// Two household profiles share one MDBList-style API key (same provider
	// account); the second must not sync after the first exhausts the quota.
	first := Connection{
		ID:                   "conn-1",
		Provider:             "trakt",
		UserID:               7,
		ProfileID:            "profile-1",
		ProviderAccountID:    "acct-1",
		AccessToken:          testAccessToken,
		ImportWatchedEnabled: true,
	}
	second := Connection{
		ID:                   "conn-2",
		Provider:             "trakt",
		UserID:               7,
		ProfileID:            "profile-2",
		ProviderAccountID:    "acct-1",
		AccessToken:          testAccessToken,
		ImportWatchedEnabled: true,
	}
	repo.connections[connectionKey("trakt", 7, "profile-1")] = first
	repo.connections[connectionKey("trakt", 7, "profile-2")] = second
	repo.dueConnections = []Connection{first, second}

	if err := service.SyncDueConnections(context.Background()); err != nil {
		t.Fatalf("SyncDueConnections: %v", err)
	}
	if fetchCalls != 1 {
		t.Fatalf("fetch calls = %d, want 1 (sibling connection must be skipped)", fetchCalls)
	}
	sibling := repo.connections[connectionKey("trakt", 7, "profile-2")]
	wantUntil := now.Add(30 * time.Minute)
	if sibling.RateLimitedUntil == nil || !sibling.RateLimitedUntil.Equal(wantUntil) {
		t.Fatalf("sibling RateLimitedUntil = %v, want %v", sibling.RateLimitedUntil, wantUntil)
	}
}

type favoriteBatchProviderStub struct {
	batch FavoriteImportBatch
}

func (favoriteBatchProviderStub) Key() string         { return "plugin:4:list" }
func (favoriteBatchProviderStub) DisplayName() string { return "List" }
func (favoriteBatchProviderStub) Capabilities() Capabilities {
	return Capabilities{ImportFavorites: true}
}
func (p favoriteBatchProviderStub) FetchFavorites(context.Context, ServerConfig, Connection) ([]RemoteFavorite, error) {
	return p.batch.Rows, nil
}
func (p favoriteBatchProviderStub) FetchFavoritesBatch(context.Context, ServerConfig, Connection) (FavoriteImportBatch, error) {
	return p.batch, nil
}

// favoriteImportFixture returns a SQLite user store, a fake repo, and a plugin
// list connection that imports favorites and syncs their removals.
func favoriteImportFixture(t *testing.T) (*userdb.SQLiteUserStore, *serviceFakeRepo, Connection) {
	t.Helper()
	conn := Connection{
		ID: "conn-1", Provider: "plugin:4:list", UserID: 7, ProfileID: "profile-1",
		ImportFavoritesEnabled: true, SyncFavoriteRemovalsEnabled: true,
	}
	repo := newServiceFakeRepo()
	repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn
	return userdb.NewSQLiteUserStore(openUserDB(t)), repo, conn
}

func TestServiceIncrementalFavoriteAbsenceIsNotRemoval(t *testing.T) {
	store, repo, conn := favoriteImportFixture(t)
	ctx := context.Background()
	if _, err := store.AddFavoriteAt(ctx, "profile-1", testMovieMediaID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	repo.listItemStates = []ListItemState{{
		ConnectionID: conn.ID, ListKind: ListKindFavorites, MediaItemID: testMovieMediaID,
		ProviderItemKey: testMovieProviderItemKey, RemotePresent: true, LocalPresent: true,
	}}
	service := NewService(repo, NewRegistry()).
		WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
		WithUserStoreProvider(staticStoreProvider{store: store})
	provider := favoriteBatchProviderStub{batch: FavoriteImportBatch{Incremental: true}}
	result, err := service.importList(ctx, conn, ServerConfig{}, provider, service.favoritesBinding())
	if err != nil {
		t.Fatal(err)
	}
	favorites, err := store.ListFavorites(ctx, conn.ProfileID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed != 0 || len(favorites) != 1 || !repo.listItemStates[0].RemotePresent || !repo.listItemStates[0].LocalPresent {
		t.Fatalf("result=%#v favorites=%#v state=%#v", result, favorites, repo.listItemStates[0])
	}
}

func TestServiceFavoriteTombstoneForSharedKey(t *testing.T) {
	tests := []struct {
		name          string
		items         map[string]string // media item id -> kind
		tombstoneKind string
		wantRemoved   []string
	}{
		{
			// Two library items for one title carry the same IMDb id.
			name:        "copies of one title all leave",
			items:       map[string]string{"movie:tmdb:550": "movie", "movie:imdb:tt0137523": "movie"},
			wantRemoved: []string{"movie:imdb:tt0137523", "movie:tmdb:550"},
		},
		{
			name:        "a row without a kind is a copy",
			items:       map[string]string{"movie:tmdb:550": "movie", "movie:imdb:tt0137523": ""},
			wantRemoved: []string{"movie:imdb:tt0137523", "movie:tmdb:550"},
		},
		{
			// A movie and a series with the same TMDB id and no IMDb id are
			// different titles; a key-only tombstone cannot say which left.
			name:  "different titles stay",
			items: map[string]string{"movie:tmdb:550": "movie", "series:tmdb:550": "series"},
		},
		{
			name:          "a tombstone with a kind removes that title",
			items:         map[string]string{"movie:tmdb:550": "movie", "series:tmdb:550": "series"},
			tombstoneKind: "movie",
			wantRemoved:   []string{"movie:tmdb:550"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, repo, conn := favoriteImportFixture(t)
			ctx := context.Background()
			for id, kind := range tt.items {
				if _, err := store.AddFavoriteAt(ctx, conn.ProfileID, id, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
				repo.listItemStates = append(repo.listItemStates, ListItemState{
					ConnectionID: conn.ID, ListKind: ListKindFavorites, MediaItemID: id, Kind: kind,
					ProviderItemKey: "shared-key", RemotePresent: true, LocalPresent: true,
				})
			}
			service := NewService(repo, NewRegistry()).
				WithMatcher(matchedMatcherStub{mediaItemID: testMovieMediaID}).
				WithUserStoreProvider(staticStoreProvider{store: store})
			provider := favoriteBatchProviderStub{batch: FavoriteImportBatch{
				Rows:        []RemoteFavorite{{ProviderItemKey: "shared-key", Kind: tt.tombstoneKind, Removed: true}},
				Incremental: true,
			}}
			result, err := service.importList(ctx, conn, ServerConfig{}, provider, service.favoritesBinding())
			if err != nil {
				t.Fatal(err)
			}
			favorites, err := store.ListFavorites(ctx, conn.ProfileID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			if result.Removed != len(tt.wantRemoved) || len(favorites) != len(tt.items)-len(tt.wantRemoved) {
				t.Fatalf("result=%#v favorites=%#v", result, favorites)
			}
			var removed []string
			for _, state := range repo.listItemStates {
				switch {
				case !state.RemotePresent && !state.LocalPresent:
					removed = append(removed, state.MediaItemID)
				case !state.RemotePresent || !state.LocalPresent:
					t.Fatalf("state = %#v, want unchanged or removed on both sides", state)
				}
			}
			slices.Sort(removed)
			if !slices.Equal(removed, tt.wantRemoved) {
				t.Fatalf("removed = %v, want %v", removed, tt.wantRemoved)
			}
		})
	}
}

// Unfavoriting one copy of a title while another copy holds the key leaves
// the key on the provider. An import must not favorite that copy again from
// the listing the removal is waiting on, but a newer listing is a new add.
func TestServiceFavoriteImportAndPendingLocalRemoval(t *testing.T) {
	removedAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		listedAt  time.Time
		guessed   bool
		wantAdded bool
		// storedKey is movie-a's key when the provider has since listed it
		// under another one.
		storedKey string
	}{
		{name: "listing older than the removal", listedAt: removedAt.Add(-24 * time.Hour)},
		{name: "older listing under another key", listedAt: removedAt.Add(-24 * time.Hour), storedKey: "tmdb:549"},
		{name: "listing newer than the removal", listedAt: removedAt.Add(time.Hour), wantAdded: true},
		// A provider that sends no listing time gets the import time.
		{name: "undated listing", listedAt: removedAt.Add(time.Hour), guessed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, repo, conn := favoriteImportFixture(t)
			ctx := context.Background()
			if _, err := store.AddFavoriteAt(ctx, conn.ProfileID, "movie-b", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			repo.listItemStates = []ListItemState{
				{
					ConnectionID: conn.ID, ListKind: ListKindFavorites, MediaItemID: "movie-a", Kind: "movie",
					ProviderItemKey: cmp.Or(tt.storedKey, "imdb:tt0137523"), RemotePresent: true, LastRemovedLocalAt: &removedAt,
				},
				{
					ConnectionID: conn.ID, ListKind: ListKindFavorites, MediaItemID: "movie-b", Kind: "movie",
					ProviderItemKey: "imdb:tt0137523", RemotePresent: true, LocalPresent: true,
				},
			}
			// The provider's row carries a TMDB id only movie-a has, so it matches a.
			service := NewService(repo, NewRegistry()).
				WithMatcher(matchedMatcherStub{mediaItemID: "movie-a"}).
				WithUserStoreProvider(staticStoreProvider{store: store})
			provider := favoriteBatchProviderStub{batch: FavoriteImportBatch{
				Rows: []RemoteFavorite{{
					ProviderItemKey: "imdb:tt0137523", Kind: "movie", IMDbID: "tt0137523", TMDBID: "550",
					FavoritedAt: tt.listedAt, FavoritedAtGuessed: tt.guessed,
				}},
			}}
			result, err := service.importList(ctx, conn, ServerConfig{}, provider, service.favoritesBinding())
			if err != nil {
				t.Fatal(err)
			}
			favorites, err := store.ListFavorites(ctx, conn.ProfileID, 10, 0)
			if err != nil {
				t.Fatal(err)
			}
			wantFavorites := 1
			if tt.wantAdded {
				wantFavorites = 2
			}
			if result.Removed != 0 || len(favorites) != wantFavorites {
				t.Fatalf("result=%#v favorites=%#v", result, favorites)
			}
			if a := repo.listItemStates[0]; a.LocalPresent != tt.wantAdded || !a.RemotePresent || a.ProviderItemKey != "imdb:tt0137523" {
				t.Fatalf("movie-a state = %#v, want local %v under the listed key", a, tt.wantAdded)
			}
		})
	}
}

// favoriteImportRemoverStub serves a favorites batch and records every removal it
// is asked to send.
type favoriteImportRemoverStub struct {
	favoriteBatchProviderStub
	removed *[]string
}

func (favoriteImportRemoverStub) AuthMethod() string { return AuthMethodAPIKey }
func (favoriteImportRemoverStub) Capabilities() Capabilities {
	return Capabilities{ImportFavorites: true, RemoveFavorites: true}
}

func (p favoriteImportRemoverStub) RemoveFavorites(_ context.Context, _ ServerConfig, _ Connection, favorites []LocalFavorite) (ExportResult, error) {
	result := ExportResult{}
	for _, favorite := range favorites {
		*p.removed = append(*p.removed, favorite.MediaItemID)
		result.Sent = append(result.Sent, favorite.MediaItemID)
	}
	return result, nil
}

// failFirstMatcher fails its first call, then matches each row by title.
type failFirstMatcher struct {
	calls   *int
	byTitle map[string]string
}

func (m failFirstMatcher) Match(_ context.Context, record historyimport.Record) (*historyimport.Match, string, error) {
	*m.calls++
	if *m.calls == 1 {
		return nil, "", errors.New("matcher unavailable")
	}
	return &historyimport.Match{MediaItemID: m.byTitle[record.Title]}, "", nil
}

// A list import that fails before it reaches a newer listing of a title
// removed locally must not let the run send that stale removal: it would take
// the provider's newer add off, and the import never added the title back.
func TestSyncConnectionSkipsListRemovalsAfterFailedImport(t *testing.T) {
	store, repo, conn := favoriteImportFixture(t)
	ctx := context.Background()
	conn.AccessToken = testAccessToken
	repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn
	removedAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	repo.listItemStates = []ListItemState{{
		ConnectionID: conn.ID, ListKind: ListKindFavorites, MediaItemID: testMovieMediaID,
		ProviderItemKey: testMovieProviderItemKey, Kind: "movie",
		RemotePresent: true, LocalPresent: false, LastRemovedLocalAt: &removedAt,
	}}
	var removed []string
	provider := favoriteImportRemoverStub{
		favoriteBatchProviderStub: favoriteBatchProviderStub{batch: FavoriteImportBatch{Rows: []RemoteFavorite{
			{ProviderItemKey: "movie:tmdb:1", Kind: "movie", Title: "Other", FavoritedAt: removedAt.Add(-time.Hour)},
			{ProviderItemKey: testMovieProviderItemKey, Kind: "movie", Title: "Readded", FavoritedAt: removedAt.Add(time.Hour)},
		}}},
		removed: &removed,
	}
	calls := 0
	service := NewService(repo, registryWith(t, provider)).
		WithMatcher(failFirstMatcher{calls: &calls, byTitle: map[string]string{"Other": "movie-2", "Readded": testMovieMediaID}}).
		WithUserStoreProvider(staticStoreProvider{store: store})

	if err := service.SyncConnection(ctx, conn, "scheduled"); err == nil {
		t.Fatal("first sync succeeded, want the import failure")
	}
	if len(removed) != 0 {
		t.Fatalf("removals sent after failed import = %v, want none", removed)
	}

	if err := service.SyncConnection(ctx, conn, "scheduled"); err != nil {
		t.Fatalf("retry sync: %v", err)
	}
	if len(removed) != 0 {
		t.Fatalf("removals sent after the newer listing = %v, want none", removed)
	}
	favorites, err := store.ListFavorites(ctx, conn.ProfileID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(favorites, func(f userstore.Favorite) bool { return f.MediaItemID == testMovieMediaID }) {
		t.Fatalf("favorites = %#v, want the re-added title", favorites)
	}
}

func TestServiceLocalWatchEventSkipsPlaysUnmarkedSinceQueued(t *testing.T) {
	db := openUserDB(t)
	store := userdb.NewSQLiteUserStore(db)
	ctx := context.Background()
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "profile-1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	watchedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if err := store.AddHistory(ctx, userstore.WatchHistoryEntry{ID: "history-1", ProfileID: "profile-1", MediaItemID: testMovieMediaID, WatchedAt: watchedAt.Format(time.RFC3339), Completed: true, Source: userstore.WatchHistorySourceManual}); err != nil {
		t.Fatal(err)
	}
	if err := watchstate.NewService(staticStoreProvider{store: store}).RecordManualMarkUnwatched(ctx, 7, "profile-1", []string{testMovieMediaID}); err != nil {
		t.Fatal(err)
	}

	repo := newServiceFakeRepo()
	var exported []LocalPlay
	registry := NewRegistry()
	if err := registry.Register(watchedExporterStub{exported: &exported}); err != nil {
		t.Fatal(err)
	}
	service := NewService(repo, registry).WithUserStoreProvider(staticStoreProvider{store: store})
	conn := Connection{ID: "conn-1", Provider: "trakt", UserID: 7, ProfileID: "profile-1", ProviderAccountID: testProviderAccountID, ExportWatchedEnabled: true}
	repo.connections[connectionKey(conn.Provider, conn.UserID, conn.ProfileID)] = conn

	if err := service.processLocalWatchEvent(ctx, LocalWatchEvent{
		Kind:      LocalWatchEventMarkedWatched,
		UserID:    conn.UserID,
		ProfileID: conn.ProfileID,
		Plays:     []LocalPlay{{HistoryID: "history-1", MediaItemID: testMovieMediaID, ProviderItemKey: testMovieProviderItemKey, WatchedAt: watchedAt}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(exported) != 0 {
		t.Fatalf("exported %+v, want nothing for a play unmarked since the event was queued", exported)
	}
}
