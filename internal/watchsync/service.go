package watchsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

type Service struct {
	repo           Repository
	registry       *Registry
	now            func() time.Time
	matcher        mediaMatcher
	watchState     watchStateImporter
	storeProvider  userstore.UserStoreProvider
	ratings        ratingStore
	signals        SignalsChangedNotifier
	dropped        droppedStore
	profileAccess  ProfileAccessFunc
	titles         atomic.Pointer[watchlistTitlesRef]
	locks          sync.Map
	scrobbleQueues sync.Map
}

type scrobbleQueue struct {
	mu   sync.Mutex
	tail chan struct{}
}

type confirmedScrobbleTarget struct {
	provider   Provider
	scrobbler  Scrobbler
	connection Connection
}

type mediaMatcher interface {
	Match(ctx context.Context, record historyimport.Record) (*historyimport.Match, string, error)
}

// batchMediaMatcher is implemented by a matcher that matches many records in a
// few catalog reads.
type batchMediaMatcher interface {
	MatchAll(ctx context.Context, records []historyimport.Record) ([]*historyimport.Match, []string, error)
}

type watchedLeafMatcher interface {
	MatchLeaves(ctx context.Context, record historyimport.Record) ([]historyimport.Match, string, error)
}

type watchStateImporter interface {
	RecordImportedWatchIfNewerWithSource(ctx context.Context, userID int, profileID, targetID string, duration, position float64, completed bool, updatedAt time.Time, watchedAt *time.Time, source userstore.WatchHistorySource) (bool, error)
}

// SignalsChangedNotifier records that a profile's recommendation signals
// changed, so its taste profile and cached recommendations get rebuilt.
// *recommendations.Worker implements it.
type SignalsChangedNotifier interface {
	NotifySignalsChanged(ctx context.Context, userID int, profileID string)
}

const (
	// signalsNotifyTimeout bounds reporting a sync run's signal changes,
	// which happens after the run's own context may have ended.
	signalsNotifyTimeout = 10 * time.Second

	manualSyncCooldown = time.Hour
	manualSyncTimeout  = 10 * time.Minute
	// ConfirmedStopDispatchTimeout bounds one provider's confirmed stop. A
	// completed stop may require a cold metadata lookup in a provider plugin.
	// Match the plugin-host watch-sync deadline so the durable confirmation path
	// does not cancel valid provider work before the RPC can finish. The reclaim
	// lease must remain longer than that entire dispatch and finalization window
	// so a second request cannot take over while the first is still valid.
	// Callers of ScrobbleStopConfirmed must leave at least this much time.
	ConfirmedStopDispatchTimeout = 2 * time.Minute
	confirmedStopLease           = ConfirmedStopDispatchTimeout + 30*time.Second

	// importedWatchSamePlayWindow is how close a provider's watch time must be
	// to a scrobble stop the connection sent for a watched import to treat it
	// as that scrobbled play. A scrobble carries no watch time, so the provider
	// stamps its copy when the stop arrives, within a second of it; the window
	// covers clock skew and a slow provider. A second play of the same item
	// can't finish inside it unless the item is shorter than the window.
	importedWatchSamePlayWindow = 2 * time.Minute
)

// ErrConfirmedStopInProgress means another dispatch of the same confirmed stop
// still holds its claim, so its outcome is not known yet.
var ErrConfirmedStopInProgress = errors.New("watch provider stop confirmation already in progress")

func NewService(repo Repository, registry *Registry) *Service {
	return &Service{
		repo:     repo,
		registry: registry,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) WithMatcher(matcher mediaMatcher) *Service {
	if s != nil {
		s.matcher = matcher
	}
	return s
}

func (s *Service) WithWatchState(watchState watchStateImporter) *Service {
	if s != nil {
		s.watchState = watchState
	}
	return s
}

func (s *Service) WithUserStoreProvider(provider userstore.UserStoreProvider) *Service {
	if s != nil {
		s.storeProvider = provider
	}
	return s
}

func (s *Service) WithDefaultWatchState(provider userstore.UserStoreProvider) *Service {
	return s.WithUserStoreProvider(provider).WithWatchState(watchstate.NewService(provider))
}

// ProfileAccess is what a connection's profile may open.
type ProfileAccess struct {
	// AllowedLibraryIDs are the libraries it may see: nil for every library,
	// an empty slice for none.
	AllowedLibraryIDs []int
	// Accessible reports which of the content IDs it may open, by every
	// access rule (libraries, maturity limits). Nil allows all.
	Accessible func(ctx context.Context, contentIDs []string) (map[string]bool, error)
}

// ProfileAccessFunc resolves a profile's ProfileAccess.
type ProfileAccessFunc func(ctx context.Context, userID int, profileID string) (ProfileAccess, error)

// WithProfileAccess installs how an import learns what the connection's profile
// may open. A resume point is saved only for a title it may open. A whole-series
// marker expands only to episodes the profile may open, so a provider marker
// cannot record, or a second provider's export reveal, episodes of a library it
// can't see or a series above its maturity limits. Without it both imports act
// as for a profile that may open everything.
func (s *Service) WithProfileAccess(resolve ProfileAccessFunc) *Service {
	if s != nil {
		s.profileAccess = resolve
	}
	return s
}

// accessibleLeaves keeps the matched movies and episodes the profile may open.
func accessibleLeaves(ctx context.Context, profile ProfileAccess, matches []historyimport.Match) ([]historyimport.Match, error) {
	if profile.Accessible == nil || len(matches) == 0 {
		return matches, nil
	}
	ids := make([]string, len(matches))
	for i, match := range matches {
		ids[i] = match.MediaItemID
	}
	open, err := profile.Accessible(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("check the profile's access: %w", err)
	}
	kept := matches[:0:0]
	for _, match := range matches {
		if open[match.MediaItemID] {
			kept = append(kept, match)
		}
	}
	return kept, nil
}

// WithSignalsChangedNotifier installs where a sync run reports that its
// imports changed the profile's recommendation signals.
func (s *Service) WithSignalsChangedNotifier(notifier SignalsChangedNotifier) *Service {
	if s != nil {
		s.signals = notifier
	}
	return s
}

func (s *Service) ListProviders() []ProviderSummary {
	return s.registry.List()
}

func (s *Service) GetConnectionStatus(ctx context.Context, userID int, profileID string, providerKey string) (ConnectionStatus, error) {
	provider, ok := s.registry.Get(providerKey)
	if !ok {
		return ConnectionStatus{}, UnknownProviderError{Key: providerKey}
	}
	authMethod := authMethodOf(provider)
	credentialsConfigured := authMethod == AuthMethodAPIKey
	if plugin, ok := provider.(interface {
		CredentialsConfigured(context.Context) (bool, error)
	}); ok {
		configured, err := plugin.CredentialsConfigured(ctx)
		if err != nil {
			// Let the profile try; the plugin reports a missing app config
			// itself when it is asked to connect.
			slog.WarnContext(ctx, "watch provider plugin config check failed", "component", "watchsync",
				"provider", providerKey, "error", err)
			configured = true
		}
		credentialsConfigured = configured
	} else if !credentialsConfigured {
		cfg, _ := s.serverConfig(ctx, providerKey)
		credentialsConfigured = cfg.Configured()
	}
	conn, connected, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
	if err != nil {
		return ConnectionStatus{}, err
	}
	missingAccessToken := connected && strings.TrimSpace(conn.AccessToken) == ""
	status := ConnectionStatus{
		Provider:                     providerKey,
		DisplayName:                  provider.DisplayName(),
		Capabilities:                 provider.Capabilities(),
		AuthMethod:                   authMethod,
		Connected:                    connected && !missingAccessToken,
		CredentialsConfigured:        credentialsConfigured,
		ImportWatchedEnabled:         true,
		ImportProgressEnabled:        true,
		ExportWatchedEnabled:         true,
		ExportUnwatchedEnabled:       false,
		ImportFavoritesEnabled:       true,
		ExportFavoritesEnabled:       true,
		SyncFavoriteRemovalsEnabled:  false,
		ImportWatchlistEnabled:       true,
		ExportWatchlistEnabled:       true,
		SyncWatchlistRemovalsEnabled: false,
		SyncWatchlistOrderEnabled:    true,
		ScrobbleEnabled:              true,
		ImportRatingsEnabled:         true,
		ExportRatingsEnabled:         true,
		SyncDroppedEnabled:           true,
	}
	if configurable, ok := provider.(connectionConfigProvider); ok {
		status.ConnectionConfigSchema = configurable.ConnectionConfigSchema()
	}
	status.ConnectionSettings = providerConnectionSettings(provider)
	status.ConnectionSettingValues = connectionSettingValues(status.ConnectionSettings, conn.ConnectionSettings)
	if connected {
		status.Version = ConnectionVersion{ID: conn.ID, UpdatedAt: conn.UpdatedAt}
		status.ProviderUsername = conn.ProviderUsername
		status.ImportWatchedEnabled = conn.ImportWatchedEnabled
		status.ImportProgressEnabled = conn.ImportProgressEnabled
		status.ExportWatchedEnabled = conn.ExportWatchedEnabled
		status.ExportUnwatchedEnabled = conn.ExportUnwatchedEnabled
		status.ImportFavoritesEnabled = conn.ImportFavoritesEnabled
		status.ExportFavoritesEnabled = conn.ExportFavoritesEnabled
		status.SyncFavoriteRemovalsEnabled = conn.SyncFavoriteRemovalsEnabled
		status.ImportWatchlistEnabled = conn.ImportWatchlistEnabled
		status.ExportWatchlistEnabled = conn.ExportWatchlistEnabled
		status.SyncWatchlistRemovalsEnabled = conn.SyncWatchlistRemovalsEnabled
		status.SyncWatchlistOrderEnabled = conn.SyncWatchlistOrderEnabled
		status.ScrobbleEnabled = conn.ScrobbleEnabled
		status.ImportRatingsEnabled = conn.ImportRatingsEnabled
		status.ExportRatingsEnabled = conn.ExportRatingsEnabled
		status.SyncDroppedEnabled = conn.SyncDroppedEnabled
		status.LastInboundSyncAt = conn.LastInboundSyncAt
		status.LastProgressSyncAt = conn.LastProgressSyncAt
		status.LastOutboundSyncAt = conn.LastOutboundSyncAt
		status.LastFavoritesSyncAt = conn.LastFavoritesSyncAt
		status.LastWatchlistSyncAt = conn.LastWatchlistSyncAt
		status.LastScrobbleErrorAt = conn.LastScrobbleErrorAt
		status.LastError = conn.LastError
	}
	if missingAccessToken {
		status.LastError = fmt.Sprintf("%s connection is missing an access token; reconnect the provider", providerKey)
	}
	return status, nil
}

func (s *Service) UpdateConnection(ctx context.Context, userID int, profileID string, providerKey string, update ConnectionUpdate) (ConnectionStatus, error) {
	return s.updateConnectionSettings(ctx, userID, profileID, providerKey, nil, update)
}

func (s *Service) UpdateConnectionConditional(ctx context.Context, userID int, profileID, providerKey string, expected ConnectionVersion, update ConnectionUpdate) (ConnectionStatus, error) {
	return s.updateConnectionSettings(ctx, userID, profileID, providerKey, &expected, update)
}

func (s *Service) updateConnectionSettings(ctx context.Context, userID int, profileID, providerKey string, expected *ConnectionVersion, update ConnectionUpdate) (ConnectionStatus, error) {
	if len(update.ConnectionSettings) > 0 {
		provider, ok := s.registry.Get(providerKey)
		if !ok {
			return ConnectionStatus{}, UnknownProviderError{Key: providerKey}
		}
		if err := validateConnectionSettingsUpdate(providerConnectionSettings(provider), update.ConnectionSettings); err != nil {
			return ConnectionStatus{}, err
		}
	}
	_, err := s.repo.UpdateConnectionSettings(ctx, providerKey, userID, profileID, expected, update, func(current Connection) error {
		if current.SyncWatchlistOrderEnabled && update.SyncWatchlistOrderEnabled != nil && !*update.SyncWatchlistOrderEnabled {
			// The selected user store can share the connection repository's
			// PostgreSQL pool. Bound pool acquisition during this separate
			// write so an exhausted pool (including max=1) fails closed.
			cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := s.clearWatchlistOrder(cleanupCtx, current); err != nil {
				return fmt.Errorf("%w: %w", ErrSettingsCleanupUnavailable, err)
			}
		}
		return nil
	})
	if err != nil {
		return ConnectionStatus{}, err
	}
	return s.GetConnectionStatus(ctx, userID, profileID, providerKey)
}

func (s *Service) clearWatchlistOrder(ctx context.Context, conn Connection) error {
	if s.storeProvider == nil {
		return nil
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return fmt.Errorf("open user store to clear watchlist order: %w", err)
	}
	if err := store.ReplaceWatchlistOrder(ctx, conn.ProfileID, nil); err != nil {
		return fmt.Errorf("clear watchlist order: %w", err)
	}
	return nil
}

func (s *Service) DeleteConnection(ctx context.Context, userID int, profileID string, providerKey string) error {
	// Wait for any rating reconciliation of the connection to end, so once a
	// disconnect returns no run imports or sends with the removed connection.
	// Wait for an in-flight token refresh before removing its connection.
	// Token refresh never takes the rating lock, so this order cannot deadlock.
	// The row is read again under the locks and deleted only if it is still
	// the one locked; a reconnect that replaced it meanwhile is locked in turn.
	for {
		conn, ok, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
		if err != nil || !ok {
			return err
		}
		replaced := false
		_, err = s.repo.WithRatingSyncLock(ctx, conn.ID, true, func(ctx context.Context) error {
			return s.repo.WithTokenRefreshLock(ctx, conn.ID, func(ctx context.Context) error {
				current, ok, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
				if err != nil || !ok {
					return err
				}
				if current.ID != conn.ID {
					replaced = true
					return nil
				}
				return s.repo.DeleteConnection(ctx, providerKey, userID, profileID)
			})
		})
		if err != nil || !replaced {
			return err
		}
	}
}

func (s *Service) RequestManualSync(ctx context.Context, userID int, profileID string, providerKey string) (ManualSyncResult, error) {
	admitted, err := s.repo.AdmitSyncRun(ctx, Connection{
		Provider: providerKey, UserID: userID, ProfileID: profileID,
	}, SyncRun{Trigger: manualSyncTrigger, StartedAt: s.now()})
	if errors.Is(err, ErrConnectionNotFound) {
		// Preserve the frozen v1 handler's existing error message as well as
		// the sentinel used by v2's problem mapping.
		return ManualSyncResult{}, ErrConnectionNotFound
	}
	if err != nil {
		return ManualSyncResult{}, err
	}
	if admitted.RetryAfterSeconds > 0 {
		return ManualSyncResult{}, SyncCooldownError{RetryAfterSeconds: admitted.RetryAfterSeconds}
	}
	if !admitted.Created {
		return ManualSyncResult{Run: admitted.Run}, nil
	}
	conn, run := admitted.Connection, admitted.Run

	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), manualSyncTimeout)
		defer cancel()
		if _, err := s.syncConnectionWithRun(runCtx, conn, run); err != nil {
			slog.WarnContext(ctx, "manual watch provider sync failed", "component", "watchsync", "provider", conn.Provider, "user_id", conn.UserID, "profile_id", conn.ProfileID, "error", err)
		}
	}()

	return ManualSyncResult{Run: run}, nil
}

func (s *Service) ListSyncRuns(ctx context.Context, userID int, profileID string, providerKey string, limit int) ([]SyncRun, error) {
	conn, ok, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrConnectionNotFound
	}
	return s.repo.ListSyncRuns(ctx, conn.ID, limit)
}

func (s *Service) HandleLocalWatchEvent(ctx context.Context, event LocalWatchEvent) error {
	if event.UserID == 0 || event.ProfileID == "" || len(event.Plays) == 0 {
		return nil
	}
	plays := make([]LocalPlay, 0, len(event.Plays))
	for _, play := range event.Plays {
		if play.ProviderItemKey == "" {
			play.ProviderItemKey = providerItemKeyForLocalPlay(play)
		}
		if play.ProviderItemKey == "" {
			continue
		}
		plays = append(plays, play)
	}
	if len(plays) == 0 {
		return nil
	}
	go func() {
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.processLocalWatchEvent(bg, LocalWatchEvent{
			Kind:      event.Kind,
			UserID:    event.UserID,
			ProfileID: event.ProfileID,
			Plays:     plays,
		}); err != nil {
			slog.WarnContext(ctx, "failed to dispatch local watch provider event", "component", "watchsync", "kind", event.Kind, "user_id", event.UserID, "profile_id", event.ProfileID, "error", err)
		}
	}()
	return nil
}

func (s *Service) processLocalWatchEvent(ctx context.Context, event LocalWatchEvent) error {
	conns, err := s.repo.ListLocalWatchEventConnections(ctx, event.UserID, event.ProfileID, event.Kind)
	if err != nil {
		return err
	}
	if len(conns) == 0 {
		return nil
	}
	event.Plays = s.withPlayTitles(ctx, event.Plays)
	for _, conn := range conns {
		provider, ok := s.registry.Get(conn.Provider)
		if !ok {
			continue
		}
		cfg, err := s.serverConfig(ctx, conn.Provider)
		if err != nil {
			s.recordLocalWatchEventError(ctx, conn, err)
			continue
		}
		switch event.Kind {
		case LocalWatchEventMarkedWatched:
			if !provider.Capabilities().ExportWatched {
				continue
			}
			exporter, ok := provider.(WatchedExporter)
			if !ok {
				continue
			}
			// A mark unwatched that landed after the event was queued, or
			// while an earlier connection exported, keeps the play in history
			// but stops it counting as watched, and no removal follows it to
			// the provider. Send only plays that still count; the next
			// scheduled export finds nothing to send for the rest.
			plays, err := s.playsStillWatched(ctx, event.UserID, event.ProfileID, event.Plays)
			if err != nil {
				s.recordLocalWatchEventError(ctx, conn, err)
				continue
			}
			if err := s.exportLocalPlays(ctx, conn, cfg, exporter, plays); err != nil {
				s.recordLocalExportError(ctx, conn, err)
			}
		}
	}
	return nil
}

// recordLocalExportError defers a rate-limited connection and records any
// other export failure on it.
func (s *Service) recordLocalExportError(ctx context.Context, conn Connection, err error) {
	limited, ok := AsRateLimited(err)
	if !ok {
		s.recordLocalWatchEventError(ctx, conn, err)
		return
	}
	if deferErr := s.deferRateLimitedConnection(ctx, conn, limited); deferErr != nil {
		s.recordLocalWatchEventError(ctx, conn, errors.Join(err, deferErr))
	}
}

func (s *Service) recordLocalWatchEventError(ctx context.Context, conn Connection, err error) {
	if err == nil {
		return
	}
	if updateErr := s.repo.UpdateConnectionSyncState(ctx, conn.ID, connectionError(err.Error())); updateErr != nil {
		slog.WarnContext(ctx, "failed to record local watch provider event error", "component", "watchsync", "provider", conn.Provider, "connection_id", conn.ID, "error", updateErr)
	}
}

func (s *Service) StartDeviceAuth(
	ctx context.Context,
	userID int,
	profileID string,
	providerKey string,
) (DeviceAuthSession, error) {
	if userID <= 0 {
		return DeviceAuthSession{}, fmt.Errorf("user id is required")
	}
	if profileID == "" {
		return DeviceAuthSession{}, fmt.Errorf("profile id is required")
	}
	provider, ok := s.registry.Get(providerKey)
	if !ok {
		return DeviceAuthSession{}, UnknownProviderError{Key: providerKey}
	}
	authProvider, ok := provider.(AuthProvider)
	if !ok {
		return DeviceAuthSession{}, ProviderCapabilityError{Key: providerKey, What: "does not support auth"}
	}

	cfg, err := s.serverConfig(ctx, providerKey)
	if err != nil {
		return DeviceAuthSession{}, err
	}
	session, err := authProvider.StartDeviceAuth(ctx, cfg)
	if err != nil {
		return DeviceAuthSession{}, err
	}

	session.Provider = providerKey
	session.UserID = userID
	session.ProfileID = profileID
	return s.repo.UpsertAuthSession(ctx, session)
}

func (s *Service) PollDeviceAuth(
	ctx context.Context,
	userID int,
	profileID string,
	providerKey string,
	sessionID string,
) (Connection, error) {
	if userID <= 0 {
		return Connection{}, fmt.Errorf("user id is required")
	}
	if profileID == "" {
		return Connection{}, fmt.Errorf("profile id is required")
	}
	if sessionID == "" {
		return Connection{}, fmt.Errorf("auth session id is required")
	}
	provider, ok := s.registry.Get(providerKey)
	if !ok {
		return Connection{}, UnknownProviderError{Key: providerKey}
	}
	authProvider, ok := provider.(AuthProvider)
	if !ok {
		return Connection{}, ProviderCapabilityError{Key: providerKey, What: "does not support auth"}
	}

	session, err := s.repo.GetAuthSession(ctx, sessionID)
	if err != nil {
		return Connection{}, err
	}
	if session.UserID != userID || session.ProfileID != profileID || session.Provider != providerKey {
		return Connection{}, ErrAuthSessionMismatch
	}
	if session.CompletedAt != nil {
		return Connection{}, ErrAuthSessionCompleted
	}
	if !session.ExpiresAt.IsZero() && !session.ExpiresAt.After(s.now()) {
		return Connection{}, ErrAuthSessionExpired
	}

	cfg, err := s.serverConfig(ctx, providerKey)
	if err != nil {
		return Connection{}, err
	}
	tokens, err := authProvider.PollDeviceAuth(ctx, cfg, session)
	if err != nil {
		var pending deviceAuthorizationPendingError
		if errors.As(err, &pending) {
			updated := pending.session
			// Keep host-owned scope and identity authoritative even if a provider
			// accidentally copied or zeroed those fields in its pending state.
			updated.ID = session.ID
			updated.Provider = session.Provider
			updated.UserID = session.UserID
			updated.ProfileID = session.ProfileID
			updated.UserCode = session.UserCode
			updated.VerificationURL = session.VerificationURL
			updated.CompletedAt = session.CompletedAt
			if _, persistErr := s.repo.UpsertAuthSession(ctx, updated); persistErr != nil {
				// A storage failure, not a pending answer: the provider's
				// updated challenge was lost, so the poll must not read as
				// "approve the code and try again".
				return Connection{}, fmt.Errorf("persist pending auth session: %w", persistErr)
			}
		}
		return Connection{}, err
	}

	account, err := authProvider.LookupAccount(ctx, cfg, connectionWithTokens(Connection{}, tokens))
	if err != nil {
		return Connection{}, err
	}
	conn, err := s.persistConnection(ctx, providerKey, userID, profileID, tokens, account)
	if err != nil {
		return Connection{}, err
	}

	completedAt := s.now()
	session.CompletedAt = &completedAt
	if _, err := s.repo.UpsertAuthSession(ctx, session); err != nil {
		return Connection{}, err
	}

	return conn, nil
}

func (s *Service) ConnectAPIKeyWithConfig(
	ctx context.Context,
	userID int,
	profileID string,
	providerKey string,
	apiKey string,
	connectionConfig ConnectionConfigValues,
) (Connection, error) {
	if userID <= 0 {
		return Connection{}, fmt.Errorf("user id is required")
	}
	if profileID == "" {
		return Connection{}, fmt.Errorf("profile id is required")
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return Connection{}, fmt.Errorf("api key is required")
	}
	provider, ok := s.registry.Get(providerKey)
	if !ok {
		return Connection{}, UnknownProviderError{Key: providerKey}
	}
	authProvider, ok := provider.(APIKeyAuthProvider)
	if !ok {
		return Connection{}, ProviderCapabilityError{Key: providerKey, What: "does not support api-key auth"}
	}

	var tokens TokenSet
	var account ProviderAccount
	var err error
	if configured, ok := provider.(configuredAPIKeyAuthProvider); ok {
		tokens, account, err = configured.ConnectWithAPIKeyConfig(ctx, apiKey, connectionConfig)
	} else {
		if len(connectionConfig) > 0 {
			return Connection{}, ProviderCapabilityError{Key: providerKey, What: "does not accept connection configuration"}
		}
		tokens, account, err = authProvider.ConnectWithAPIKey(ctx, apiKey)
	}
	if err != nil {
		return Connection{}, err
	}
	if strings.TrimSpace(tokens.AccessToken) == "" {
		if sourced, ok := provider.(sourcedProvider); ok && sourced.ProviderSource() == providerSourcePlugin {
			return Connection{}, errors.New("watch sync plugin returned no access token")
		}
		tokens.AccessToken = apiKey
	}
	return s.persistConnection(ctx, providerKey, userID, profileID, tokens, account)
}

func (s *Service) persistConnection(
	ctx context.Context,
	providerKey string,
	userID int,
	profileID string,
	tokens TokenSet,
	account ProviderAccount,
) (Connection, error) {
	conn, ok, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
	if err != nil {
		return Connection{}, err
	}
	if !ok {
		// Enable every bidirectional sync by default; per-list removal stays
		// opt-in. Toggles a provider can't serve are skipped at sync time via
		// the capability check, so enabling them here is harmless.
		conn = Connection{
			ImportWatchedEnabled:      true,
			ImportProgressEnabled:     true,
			ExportWatchedEnabled:      true,
			ImportFavoritesEnabled:    true,
			ExportFavoritesEnabled:    true,
			ImportWatchlistEnabled:    true,
			ExportWatchlistEnabled:    true,
			SyncWatchlistOrderEnabled: true,
			ScrobbleEnabled:           true,
			ImportRatingsEnabled:      true,
			ExportRatingsEnabled:      true,
			SyncDroppedEnabled:        true,
		}
	}
	rebound := ok && conn.ProviderAccountID != "" && account.ID != "" && account.ID != conn.ProviderAccountID
	if rebound {
		// Rating and dropped-show read cursors belong to the previous account.
		conn.SyncCursors = withoutDroppedCursors(withoutRatingCursors(conn.SyncCursors))
	}
	conn.Provider = providerKey
	conn.UserID = userID
	conn.ProfileID = profileID
	conn = connectionWithTokens(conn, tokens)
	conn.ProviderAccountID = account.ID
	conn.ProviderUsername = account.Username
	conn.LastError = ""

	if !rebound {
		return s.repo.UpsertConnection(ctx, conn)
	}
	// A switch waits for any rating reconciliation of the connection to end,
	// so no run applies the previous account's ratings after the switch.
	var saved Connection
	_, err = s.repo.WithRatingSyncLock(ctx, conn.ID, true, func(ctx context.Context) error {
		var err error
		saved, err = s.repo.UpsertConnection(ctx, conn)
		if err != nil {
			return err
		}
		// Agreed ratings are scoped to their account, so the previous
		// account's rows are already ignored; dropping them only after the
		// new binding is saved means a failed save never leaves the old
		// account without them.
		if err := s.repo.ClearRatingSyncStates(ctx, saved.ID, saved.ProviderAccountID); err != nil {
			slog.WarnContext(ctx, "failed to clear agreed ratings of a previous provider account", "component", "watchsync", "provider", providerKey, "connection_id", saved.ID, "error", err)
		}
		if err := s.repo.ClearDroppedSyncStates(ctx, saved.ID, saved.ProviderAccountID); err != nil {
			slog.WarnContext(ctx, "failed to clear agreed drops of a previous provider account", "component", "watchsync", "provider", providerKey, "connection_id", saved.ID, "error", err)
		}
		return nil
	})
	return saved, err
}

func (s *Service) SyncDueConnections(ctx context.Context) error {
	conns, err := s.repo.ListConnectionsDueForSync(ctx, s.now())
	if err != nil {
		return fmt.Errorf("list due watch provider connections: %w", err)
	}
	for _, conn := range conns {
		// Re-read each connection before syncing: an earlier connection in
		// this batch may have rate-limited the shared provider account and
		// deferred its siblings after the snapshot was taken.
		if current, ok, err := s.repo.GetConnectionByID(ctx, conn.ID); err == nil && ok {
			conn = current
		}
		if conn.RateLimitedUntil != nil && conn.RateLimitedUntil.After(s.now()) {
			continue
		}
		if err := s.SyncConnection(ctx, conn, "scheduled"); err != nil {
			slog.WarnContext(ctx, "watch provider connection sync failed", "component", "watchsync", "provider", conn.Provider, "user_id", conn.UserID, "profile_id", conn.ProfileID, "error", err)
		}
	}
	return nil
}

func (s *Service) SyncConnection(ctx context.Context, conn Connection, trigger string) error {
	if conn.ID == "" {
		return fmt.Errorf("connection id is required")
	}
	admitted, err := s.repo.AdmitSyncRun(ctx, conn, SyncRun{Trigger: trigger, StartedAt: s.now()})
	if err != nil {
		return err
	}
	if !admitted.Created {
		return nil
	}
	// Both producers reserve before taking the local execution guard. Taking
	// the guard first could make the manual worker and scheduled admission
	// each skip in favor of the other, leaving neither to perform the sync.
	_, err = s.syncConnectionWithRun(ctx, admitted.Connection, admitted.Run)
	return err
}

func (s *Service) syncConnectionWithRun(ctx context.Context, conn Connection, run SyncRun) (SyncRun, error) {
	if conn.ID == "" {
		return SyncRun{}, fmt.Errorf("connection id is required")
	}
	unlock, ok := s.tryLock(conn.ID)
	if !ok {
		run.Status = string(SyncRunStatusWarning)
		run.Warning = fmt.Sprintf("watch provider sync already running for connection %s", conn.ID)
		completed, err := s.completeSyncRun(ctx, run)
		if err != nil {
			return SyncRun{}, err
		}
		return completed, nil
	}
	defer unlock()

	return s.executeSyncRun(ctx, conn, run)
}

func (s *Service) tryLock(connectionID string) (func(), bool) {
	value, _ := s.locks.LoadOrStore(connectionID, &sync.Mutex{})
	mu := value.(*sync.Mutex) //nolint:errcheck,forcetypeassert // locks stores only *sync.Mutex
	if !mu.TryLock() {
		return nil, false
	}
	return mu.Unlock, true
}

func (s *Service) executeSyncRun(ctx context.Context, conn Connection, run SyncRun) (SyncRun, error) {
	// Imports commit as they go, so a run that fails partway still reports
	// the signal changes it made, once, when it ends.
	signalsChanged := false
	defer func(userID int, profileID string) {
		if signalsChanged {
			s.notifySignalsChanged(ctx, userID, profileID)
		}
	}(conn.UserID, conn.ProfileID)
	provider, ok := s.registry.Get(conn.Provider)
	if !ok {
		run.Status = string(SyncRunStatusFailed)
		run.Error = fmt.Sprintf("unknown provider %q", conn.Provider)
		completed, completeErr := s.completeSyncRun(ctx, run)
		if completeErr != nil {
			return SyncRun{}, completeErr
		}
		return completed, fmt.Errorf("%s", run.Error)
	}
	cfg, err := s.serverConfig(ctx, conn.Provider)
	if err != nil {
		run.Status = string(SyncRunStatusFailed)
		run.Error = err.Error()
		completed, completeErr := s.completeSyncRun(ctx, run)
		if completeErr != nil {
			return SyncRun{}, completeErr
		}
		return completed, err
	}
	caps := provider.Capabilities()
	if providerSyncNeedsAccessToken(caps) && strings.TrimSpace(conn.AccessToken) == "" {
		err := fmt.Errorf("%s connection is missing an access token; reconnect the provider", conn.Provider)
		run.Status = string(SyncRunStatusFailed)
		run.Error = err.Error()
		completed, completeErr := s.completeSyncRun(ctx, run)
		if completeErr != nil {
			return SyncRun{}, completeErr
		}
		return completed, err
	}
	conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
	if err != nil {
		run.Status = string(SyncRunStatusFailed)
		run.Error = err.Error()
		completed, completeErr := s.completeSyncRun(ctx, run)
		if completeErr != nil {
			return SyncRun{}, completeErr
		}
		return completed, err
	}
	// Clear an expired deferral after refresh, which reloads the connection.
	// Each successful flow's ClearRateLimitBy persists the cleared value.
	if conn.RateLimitedUntil != nil && !conn.RateLimitedUntil.After(s.now()) {
		conn.RateLimitedUntil = nil
	}

	// The first RateLimitedError stops the remaining flows: the provider
	// rejects everything until its quota window resets, so continuing would
	// only burn more of the account's request budget.
	var flowErrors []string
	var rateLimited *RateLimitedError
	recordFlowError := func(label string, err error) {
		flowErrors = append(flowErrors, label+": "+err.Error())
		if rle, ok := AsRateLimited(err); ok && rateLimited == nil {
			rateLimited = &rle
		}
	}
	// After a flow succeeds, the next one starts from the stored connection.
	// A connection disconnected meanwhile ends the run, whether the flow
	// succeeded or failed on the missing connection: nothing is left to sync
	// it for.
	disconnected := false
	reload := func(label string) {
		refreshed, err := s.reloadConnection(ctx, conn)
		if err != nil {
			flowErrors = append(flowErrors, label+" connection refresh: "+err.Error())
			disconnected = disconnected || errors.Is(err, ErrConnectionNotFound)
			return
		}
		conn = refreshed
	}
	afterFlow := func(label string, err error) {
		if err != nil {
			recordFlowError(label, err)
			disconnected = disconnected || errors.Is(err, ErrConnectionNotFound)
			return
		}
		reload(label)
	}
	halted := func() bool { return rateLimited != nil || disconnected }
	// Dropped shows run first: they cost a request or two, and a large
	// history read that exhausts the provider's rate limit must not starve
	// them. Order does not change the merge: imported history keeps its
	// original watch time, and providers undrop a show that is watched.
	if conn.SyncDroppedEnabled && provider.Capabilities().SyncDropped {
		result, err := s.syncDropped(ctx, conn, cfg, provider)
		run.Warning = appendWarning(run.Warning, result.Warnings)
		afterFlow("dropped shows", err)
	}
	watchedFailed := false
	if !halted() && conn.ImportWatchedEnabled && provider.Capabilities().ImportWatched {
		importer, ok := provider.(WatchedImporter)
		if !ok {
			flowErrors = append(flowErrors, fmt.Sprintf("provider %q does not implement watched import", conn.Provider))
		} else {
			result, err := s.ImportWatched(ctx, conn, cfg, importer)
			run.InboundWatchedFound = result.Found
			run.InboundWatchedImported = result.Imported
			signalsChanged = signalsChanged || result.Imported > 0 || result.ProgressUpdated > 0
			run.Warning = appendWarning(run.Warning, result.Warnings)
			watchedFailed = err != nil
			afterFlow("watched import", err)
		}
	}
	// The plays decide which pauses are out of date (withoutOutdatedPoints), and
	// a saved pause stays. Without them the pauses wait for the next run.
	if !halted() && !watchedFailed && conn.ImportProgressEnabled && provider.Capabilities().ImportProgress {
		importer, ok := provider.(ProgressImporter)
		if !ok {
			flowErrors = append(flowErrors, fmt.Sprintf("provider %q does not implement progress import", conn.Provider))
		} else {
			result, err := s.ImportProgress(ctx, conn, cfg, importer)
			run.InboundProgressFound = result.Found
			run.InboundProgressImported = result.Imported
			signalsChanged = signalsChanged || result.Imported > 0
			run.Warning = appendWarning(run.Warning, result.Warnings)
			afterFlow("progress import", err)
		}
	}
	if !halted() && conn.ExportWatchedEnabled && provider.Capabilities().ExportWatched {
		exporter, ok := provider.(WatchedExporter)
		if !ok {
			flowErrors = append(flowErrors, fmt.Sprintf("provider %q does not implement watched export", conn.Provider))
		} else {
			result, err := s.ExportWatched(ctx, conn, cfg, exporter)
			run.OutboundFound = result.LocalFound
			run.OutboundSent = result.Sent
			afterFlow("watched export", err)
		}
	}
	// Favorites and watchlist share one pipeline, run per list kind.
	for _, b := range s.listBindings() {
		if halted() {
			break
		}
		caps := provider.Capabilities()
		importFailed := false
		if b.importEnabled(conn) && b.capImport(caps) {
			result, err := s.importList(ctx, conn, cfg, provider, b)
			b.setImportCounts(&run, result.Found, result.Imported)
			signalsChanged = signalsChanged || result.changedLocalList()
			run.Warning = appendWarning(run.Warning, result.Warnings)
			importFailed = err != nil
			afterFlow(string(b.kind)+" import", err)
		}
		if !halted() && b.exportEnabled(conn) && b.capExport(caps) {
			result, err := s.exportList(ctx, conn, cfg, provider, b)
			b.setExportCounts(&run, result.LocalFound, result.Sent)
			run.Warning = appendWarning(run.Warning, result.Warnings)
			afterFlow(string(b.kind)+" export", err)
		}
		// The import decides which pending removals a newer provider listing
		// supersedes. One that failed partway may not have reached that
		// listing, so the removals wait for a run whose import completes.
		if !halted() && !importFailed && b.removalsEnabled(conn) && b.capRemove(caps) {
			removed, err := s.removePendingListItems(ctx, conn, cfg, provider, b)
			b.setRemovalCount(&run, removed)
			if err != nil {
				recordFlowError(string(b.kind)+" removal", err)
			}
		}
	}
	if !halted() && (conn.ImportRatingsEnabled || conn.ExportRatingsEnabled) &&
		(provider.Capabilities().ImportRatings || provider.Capabilities().ExportRatings) {
		result, err := s.syncRatings(ctx, conn, cfg, provider)
		run.InboundRatingsFound = result.RemoteFound
		run.InboundRatingsImported = result.Imported
		signalsChanged = signalsChanged || result.Imported > 0
		run.OutboundRatingsFound = result.LocalFound
		run.OutboundRatingsSent = result.Sent
		run.Warning = appendWarning(run.Warning, result.Warnings)
		afterFlow("ratings", err)
	}

	if rateLimited != nil && !disconnected {
		if err := s.deferRateLimitedConnection(ctx, conn, *rateLimited); err != nil {
			flowErrors = append(flowErrors, "record rate limit deferral: "+err.Error())
		}
	}
	if len(flowErrors) > 0 {
		run.Status = string(SyncRunStatusFailed)
		run.Error = strings.Join(flowErrors, "; ")
		completed, completeErr := s.completeSyncRun(ctx, run)
		if completeErr != nil {
			return SyncRun{}, completeErr
		}
		return completed, fmt.Errorf("%s", run.Error)
	}
	run.Status = string(SyncRunStatusSuccess)
	return s.completeSyncRun(ctx, run)
}

// notifySignalsChanged reports that a sync run changed the profile's
// recommendation signals.
func (s *Service) notifySignalsChanged(ctx context.Context, userID int, profileID string) {
	if s.signals == nil {
		return
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signalsNotifyTimeout)
	defer cancel()
	s.signals.NotifySignalsChanged(notifyCtx, userID, profileID)
}

// deferRateLimitedConnection records when the provider's rate limit is
// expected to clear so scheduled syncs skip the connection until then. The
// provider limit applies to the API key/account rather than the Silo profile,
// so the deferral is stamped on every connection bound to the same provider
// account. The pending export/removal rows are left untouched and picked up
// by the first run after the deferral expires.
func (s *Service) deferRateLimitedConnection(ctx context.Context, conn Connection, rle RateLimitedError) error {
	// A reconnect can reuse the row while the RPC is in flight. Apply the
	// throttle to the account that actually received the request.
	retryAfter := rle.RetryAfter
	switch {
	case retryAfter <= 0:
		retryAfter = time.Hour
	case retryAfter < time.Second:
		retryAfter = time.Second
	case retryAfter > 24*time.Hour:
		retryAfter = 24 * time.Hour
	}
	rle.RetryAfter = retryAfter
	until := s.now().Add(retryAfter)
	lastError := fmt.Sprintf("%s; sync deferred until %s", rle.Error(), until.Format(time.RFC3339))
	deferred := 1
	if strings.TrimSpace(conn.ProviderAccountID) != "" {
		var err error
		deferred, err = s.repo.DeferConnectionsForAccount(ctx, conn.Provider, conn.ProviderAccountID, until, lastError)
		if err != nil {
			return err
		}
	} else {
		update := connectionError(lastError)
		update.RateLimitedUntil = &until
		update.ExpectedProviderAccountID = &conn.ProviderAccountID
		if err := s.repo.UpdateConnectionSyncState(ctx, conn.ID, update); err != nil {
			return err
		}
	}
	slog.InfoContext(ctx, "watch provider sync deferred by rate limit", "component", "watchsync",
		"provider", conn.Provider, "user_id", conn.UserID, "profile_id", conn.ProfileID,
		"until", until, "connections_deferred", deferred)
	return nil
}

func (s *Service) reloadConnection(ctx context.Context, conn Connection) (Connection, error) {
	if conn.ID == "" {
		return conn, nil
	}
	refreshed, ok, err := s.repo.GetConnectionByID(ctx, conn.ID)
	if err != nil {
		return Connection{}, err
	}
	if !ok {
		return Connection{}, fmt.Errorf("watch provider connection %s: %w", conn.ID, ErrConnectionNotFound)
	}
	return refreshed, nil
}

func providerSyncNeedsAccessToken(caps Capabilities) bool {
	return caps.ImportWatched ||
		caps.ImportProgress ||
		caps.ExportWatched ||
		caps.ImportFavorites ||
		caps.ExportFavorites ||
		caps.RemoveFavorites ||
		caps.ImportWatchlist ||
		caps.ExportWatchlist ||
		caps.RemoveWatchlist ||
		caps.ScrobblePlayback ||
		caps.ImportRatings ||
		caps.ExportRatings ||
		caps.SyncDropped
}

func (s *Service) completeSyncRun(ctx context.Context, run SyncRun) (SyncRun, error) {
	completedAt := s.now()
	run.CompletedAt = &completedAt
	// Persist terminal state even after a manual deadline or task cancellation.
	// Provider work continues to use its original context.
	completeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signalsNotifyTimeout)
	defer cancel()
	return s.repo.CompleteSyncRun(completeCtx, run)
}

func retryAfterSeconds(now time.Time, reference time.Time, cooldown time.Duration) int {
	if reference.IsZero() {
		return 0
	}
	return ceilSeconds(cooldown - now.Sub(reference))
}

func ceilSeconds(remaining time.Duration) int {
	if remaining <= 0 {
		return 0
	}
	seconds := int(remaining / time.Second)
	if remaining%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		return 1
	}
	return seconds
}

func appendWarning(existing string, warnings []string) string {
	if len(warnings) == 0 {
		return existing
	}
	parts := make([]string, 0, len(warnings)+1)
	if existing != "" {
		parts = append(parts, existing)
	}
	parts = append(parts, summarizeWarnings(warnings)...)
	return strings.Join(parts, "; ")
}

const maxSyncWarningReasons = 20

func summarizeWarnings(warnings []string) []string {
	counts := make(map[string]int)
	for _, warning := range warnings {
		warning = strings.TrimSpace(warning)
		if warning == "" {
			continue
		}
		counts[warning]++
	}
	if len(counts) == 0 {
		return nil
	}
	type warningCount struct {
		reason string
		count  int
	}
	items := make([]warningCount, 0, len(counts))
	for reason, count := range counts {
		items = append(items, warningCount{reason: reason, count: count})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].count != items[j].count {
			return items[i].count > items[j].count
		}
		return items[i].reason < items[j].reason
	})
	limit := len(items)
	if limit > maxSyncWarningReasons {
		limit = maxSyncWarningReasons
	}
	summary := make([]string, 0, limit+1)
	for _, item := range items[:limit] {
		if item.count == 1 {
			summary = append(summary, item.reason)
			continue
		}
		summary = append(summary, fmt.Sprintf("%s (%d items)", item.reason, item.count))
	}
	if remaining := len(items) - limit; remaining > 0 {
		summary = append(summary, fmt.Sprintf("%d more unmatched reasons omitted", remaining))
	}
	return summary
}

type ImportWatchedResult struct {
	Found    int
	Imported int
	// ProgressUpdated counts provider copies of Silo's own plays that added
	// no history row but moved the item's progress.
	ProgressUpdated int
	Unmatched       int
	Warnings        []string
}

func (s *Service) ImportWatched(
	ctx context.Context,
	conn Connection,
	cfg ServerConfig,
	importer WatchedImporter,
) (ImportWatchedResult, error) {
	if s.matcher == nil {
		return ImportWatchedResult{}, fmt.Errorf("watch provider matcher is not configured")
	}
	if s.watchState == nil {
		return ImportWatchedResult{}, fmt.Errorf("watch state service is not configured")
	}
	batch, err := fetchWatchedImportBatch(ctx, cfg, conn, importer)
	if err != nil {
		return ImportWatchedResult{}, err
	}
	rows := batch.Rows
	result := ImportWatchedResult{Found: len(rows), Warnings: append([]string{}, batch.Warnings...)}
	var profile ProfileAccess
	if s.profileAccess != nil {
		if profile, err = s.profileAccess(ctx, conn.UserID, conn.ProfileID); err != nil {
			return result, fmt.Errorf("resolve the profile's access: %w", err)
		}
	}
	// lastWatched holds each matched item's latest watch.
	lastWatched := make(map[string]time.Time)
	addLeaf := func(match historyimport.Match, watchedAt time.Time) {
		if existing, ok := lastWatched[match.MediaItemID]; !ok || watchedAt.After(existing) {
			lastWatched[match.MediaItemID] = watchedAt
		}
	}
	// fresh holds what the provider returned this sync: its current state,
	// which replaces any watch kept from an earlier one.
	fresh := make(map[pendingWatchKey]bool, len(rows))
	// keep is what stays kept after this sync: unmatched watches, and
	// aggregate markers with the episodes they covered. applied is what
	// leaves the store.
	var keep []PendingWatch
	var applied []RemoteWatch
	matched, reasons, err := s.matchWatchedRows(ctx, rows, profile)
	if err != nil {
		return result, err
	}
	for i, row := range rows {
		fresh[pendingKeyOf(row)] = true
		matches, reason := matched[i], reasons[i]
		if len(matches) == 0 {
			result.Unmatched++
			if reason != "" {
				result.Warnings = append(result.Warnings, reason)
			}
			pending := PendingWatch{Watch: row}
			if aggregateMarker(row) {
				pending.AppliedEpisodes = historyimport.LeafSetHash(nil)
			}
			keep = append(keep, pending)
			continue
		}
		if row.LastWatchedAt == nil {
			continue
		}
		if aggregateMarker(row) {
			keep = append(keep, PendingWatch{Watch: row, AppliedEpisodes: historyimport.LeafSetHash(matches)})
		} else {
			applied = append(applied, row)
		}
		for _, match := range matches {
			addLeaf(match, *row.LastWatchedAt)
		}
	}
	pending, keepsPending := s.repo.(pendingWatchStore)
	if keepsPending {
		retried, changed, err := s.retryPendingWatches(ctx, pending, conn, profile, fresh, addLeaf)
		if err != nil {
			return result, err
		}
		applied = append(applied, retried...)
		keep = append(keep, changed...)
	}
	if err := s.recordImportedWatches(ctx, conn, profile, lastWatched, historySourceForProvider(importer), &result); err != nil {
		return result, err
	}
	// The kept watches are settled before the cursor moves past them, so a
	// failure here leaves the provider's rows to be read again. Imported ones
	// leave first, so a save at the cap trims only what is still unmatched.
	if keepsPending {
		if err := pending.DeletePendingWatches(ctx, conn.ID, conn.ProviderAccountID, applied); err != nil {
			return result, err
		}
		if err := pending.SavePendingWatches(ctx, conn.ID, conn.ProviderAccountID, keep); err != nil {
			return result, err
		}
	}
	now := s.now()
	update := flowSucceeded(now)
	update.LastInboundSyncAt = &now
	update.SyncCursors = batch.UpdatedCursors
	if err := s.repo.UpdateConnectionSyncState(ctx, conn.ID, update); err != nil {
		return result, err
	}
	return result, nil
}

// recordImportedWatches records each matched item's latest watch and counts
// what it wrote in result. A provider returns the same history on every sync, so the watches
// Silo already holds are found in one read and skipped; only the rest are
// written, one at a time, by the same guarded writes.
func (s *Service) recordImportedWatches(
	ctx context.Context,
	conn Connection,
	profile ProfileAccess,
	lastWatched map[string]time.Time,
	source userstore.WatchHistorySource,
	result *ImportWatchedResult,
) error {
	if len(lastWatched) == 0 {
		return nil
	}
	mediaItemIDs := slices.Sorted(maps.Keys(lastWatched))
	var store userstore.UserStore
	var scrobbleStops map[string][]time.Time
	if s.storeProvider != nil {
		var err error
		if store, err = s.storeProvider.ForUser(ctx, conn.UserID); err != nil {
			return fmt.Errorf("open user store: %w", err)
		}
		if scrobbleStops, err = s.repo.ListScrobbleStops(ctx, conn.ID, mediaItemIDs); err != nil {
			return err
		}
	}
	// scrobbled reports the provider's copy of a play this connection
	// scrobbled: Silo recorded the play, but a later completion still counts.
	scrobbled := func(mediaItemID string) bool {
		return playNear(scrobbleStops[mediaItemID], lastWatched[mediaItemID], importedWatchSamePlayWindow)
	}
	watches := make([]userstore.ImportedWatch, len(mediaItemIDs))
	for i, mediaItemID := range mediaItemIDs {
		watches[i] = userstore.ImportedWatch{MediaItemID: mediaItemID, WatchedAt: lastWatched[mediaItemID]}
	}
	states, err := userstore.CheckImportedWatches(ctx, store, conn.ProfileID, watches)
	if err != nil {
		return err
	}
	changed := make([]string, 0, len(mediaItemIDs))
	for i, mediaItemID := range mediaItemIDs {
		if !states[i].ProgressSettled || (!states[i].HistorySettled && !scrobbled(mediaItemID)) {
			changed = append(changed, mediaItemID)
		}
	}
	durations, err := s.mediaDurations(ctx, changed, profile.AllowedLibraryIDs)
	if err != nil {
		return err
	}
	for _, mediaItemID := range changed {
		watchedAt, duration := lastWatched[mediaItemID], durations[mediaItemID]
		if scrobbled(mediaItemID) {
			wrote, err := store.SetProgressIfNewer(ctx, conn.ProfileID, mediaItemID, 0, duration, true, watchedAt)
			if err != nil {
				return err
			}
			if wrote {
				result.ProgressUpdated++
			}
			continue
		}
		created, err := s.watchState.RecordImportedWatchIfNewerWithSource(
			ctx, conn.UserID, conn.ProfileID, mediaItemID, duration, 0, true, watchedAt, &watchedAt, source)
		if err != nil {
			return err
		}
		if created {
			result.Imported++
		}
	}
	return nil
}

// retryPendingWatches matches the watches kept from earlier syncs again and
// passes each match to add. It skips a kept watch the provider returned again
// this sync. It returns the movie and episode watches that matched, which
// leave the store, and the aggregate markers whose set of covered episodes
// changed since they were last applied, applied again and with the new set.
// Applying again is safe: an episode already marked keeps its play. A kept
// watch that still matches nothing adds no warning: its sync already
// reported it.
func (s *Service) retryPendingWatches(
	ctx context.Context,
	store pendingWatchStore,
	conn Connection,
	profile ProfileAccess,
	fresh map[pendingWatchKey]bool,
	add func(historyimport.Match, time.Time),
) (retried []RemoteWatch, changed []PendingWatch, err error) {
	kept, err := store.ListPendingWatches(ctx, conn.ID, conn.ProviderAccountID)
	if err != nil {
		return nil, nil, err
	}
	// reapply applies a marker again when the episodes it covers (hash,
	// a historyimport.LeafSetHash) differ from those it was last applied to.
	reapply := func(pending PendingWatch, hash string) error {
		if hash == pending.AppliedEpisodes {
			return nil
		}
		matches, _, err := s.matchWatchedLeaves(ctx, pending.Watch, profile)
		if err != nil {
			return err
		}
		for _, match := range matches {
			add(match, *pending.Watch.LastWatchedAt)
		}
		changed = append(changed, PendingWatch{Watch: pending.Watch, AppliedEpisodes: historyimport.LeafSetHash(matches)})
		return nil
	}
	var batched []PendingWatch
	var records []historyimport.Record
	for _, pending := range kept {
		if fresh[pendingKeyOf(pending.Watch)] {
			continue
		}
		if batchMatchable(pending.Watch) {
			batched = append(batched, pending)
			records = append(records, pending.Watch.HistoryRecord())
			continue
		}
		matches, _, err := s.matchWatchedLeaves(ctx, pending.Watch, profile)
		if err != nil {
			return nil, nil, err
		}
		if err := reapply(pending, historyimport.LeafSetHash(matches)); err != nil {
			return nil, nil, err
		}
	}
	if len(records) == 0 {
		return nil, changed, nil
	}
	matches, err := store.MatchPendingWatches(ctx, records)
	if err != nil {
		return nil, nil, err
	}
	var markers []PendingWatch
	var seriesIDs []string
	var cutoffs []time.Time
	for i, match := range matches {
		pending := batched[i]
		if pending.Watch.Kind == historyimport.KindSeries {
			if match == nil {
				if err := reapply(pending, historyimport.LeafSetHash(nil)); err != nil {
					return nil, nil, err
				}
				continue
			}
			markers = append(markers, pending)
			seriesIDs = append(seriesIDs, match.MediaItemID)
			cutoffs = append(cutoffs, *pending.Watch.LastWatchedAt)
			continue
		}
		if match == nil {
			continue
		}
		add(*match, *pending.Watch.LastWatchedAt)
		retried = append(retried, pending.Watch)
	}
	// A series the profile may not open covers nothing for it.
	if profile.Accessible != nil && len(seriesIDs) > 0 {
		open, err := profile.Accessible(ctx, seriesIDs)
		if err != nil {
			return nil, nil, fmt.Errorf("check the profile's access: %w", err)
		}
		for i, id := range seriesIDs {
			if !open[id] {
				seriesIDs[i] = ""
			}
		}
	}
	hashes, err := store.SeriesLeafHashes(ctx, seriesIDs, cutoffs, profile.AllowedLibraryIDs)
	if err != nil {
		return nil, nil, err
	}
	for i, pending := range markers {
		if err := reapply(pending, hashes[i]); err != nil {
			return nil, nil, err
		}
	}
	return retried, changed, nil
}

// matchWatchedRows matches each provider watch as matchWatchedLeaves does, by
// index, reading the catalog in batches for the movies and episodes.
func (s *Service) matchWatchedRows(ctx context.Context, rows []RemoteWatch, profile ProfileAccess) ([][]historyimport.Match, []string, error) {
	matches, reasons := make([][]historyimport.Match, len(rows)), make([]string, len(rows))
	var batched []int
	var records []historyimport.Record
	for i, row := range rows {
		if !aggregateMarker(row) {
			batched = append(batched, i)
			records = append(records, row.HistoryRecord())
			continue
		}
		var err error
		if matches[i], reasons[i], err = s.matchWatchedLeaves(ctx, row, profile); err != nil {
			return nil, nil, err
		}
	}
	found, unmatched, err := s.matchRecords(ctx, records)
	if err != nil {
		return nil, nil, err
	}
	for i, row := range batched {
		if found[i] != nil {
			matches[row] = []historyimport.Match{*found[i]}
		}
		reasons[row] = unmatched[i]
	}
	return matches, reasons, nil
}

// matchRecords matches each movie or episode record by index, nil for none with
// the reason, reading the catalog in batches when the matcher can.
func (s *Service) matchRecords(ctx context.Context, records []historyimport.Record) ([]*historyimport.Match, []string, error) {
	if len(records) == 0 {
		return nil, nil, nil
	}
	if batcher, ok := s.matcher.(batchMediaMatcher); ok {
		return batcher.MatchAll(ctx, records)
	}
	matches, reasons := make([]*historyimport.Match, len(records)), make([]string, len(records))
	for i, record := range records {
		var err error
		if matches[i], reasons[i], err = s.matcher.Match(ctx, record); err != nil {
			return nil, nil, err
		}
	}
	return matches, reasons, nil
}

// matchWatchedLeaves matches a provider watch to library items. An aggregate
// marker expands only to episodes the profile may open.
func (s *Service) matchWatchedLeaves(ctx context.Context, row RemoteWatch, profile ProfileAccess) ([]historyimport.Match, string, error) {
	record := row.HistoryRecord()
	record.AllowedLibraryIDs = profile.AllowedLibraryIDs
	if row.Kind == historyimport.KindSeries || row.Kind == historyimport.KindSeason {
		matcher, ok := s.matcher.(watchedLeafMatcher)
		if !ok {
			return nil, "watch provider matcher cannot expand aggregate watched state", nil
		}
		matches, reason, err := matcher.MatchLeaves(ctx, record)
		if err != nil || len(matches) == 0 {
			return matches, reason, err
		}
		matches, err = accessibleLeaves(ctx, profile, matches)
		return matches, "", err
	}
	match, reason, err := s.matcher.Match(ctx, record)
	if err != nil || match == nil {
		return nil, reason, err
	}
	return []historyimport.Match{*match}, "", nil
}

func fetchWatchedImportBatch(
	ctx context.Context,
	cfg ServerConfig,
	conn Connection,
	importer WatchedImporter,
) (WatchedImportBatch, error) {
	if batchImporter, ok := importer.(WatchedBatchImporter); ok {
		return batchImporter.FetchWatchedBatch(ctx, cfg, conn)
	}
	rows, err := importer.FetchWatched(ctx, cfg, conn)
	if err != nil {
		return WatchedImportBatch{}, err
	}
	return WatchedImportBatch{Rows: rows}, nil
}

// mediaDurations returns the items' durations, reading them together when the
// repository can. An item with no known duration is absent or zero.
func (s *Service) mediaDurations(ctx context.Context, mediaItemIDs []string, libraryIDs []int) (map[string]float64, error) {
	if len(mediaItemIDs) == 0 {
		return nil, nil
	}
	resolver, ok := s.repo.(interface {
		GetMediaDurations(ctx context.Context, mediaItemIDs []string, libraryIDs []int) (map[string]float64, error)
	})
	if !ok {
		return nil, nil
	}
	return resolver.GetMediaDurations(ctx, mediaItemIDs, libraryIDs)
}

type ImportProgressResult struct {
	Found     int
	Imported  int
	Skipped   int
	Unmatched int
	Warnings  []string
}

func (s *Service) ImportProgress(
	ctx context.Context,
	conn Connection,
	cfg ServerConfig,
	importer ProgressImporter,
) (ImportProgressResult, error) {
	if s.matcher == nil {
		return ImportProgressResult{}, fmt.Errorf("watch provider matcher is not configured")
	}
	if s.storeProvider == nil {
		return ImportProgressResult{}, fmt.Errorf("user store provider is not configured")
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return ImportProgressResult{}, fmt.Errorf("open user store: %w", err)
	}
	batch, err := fetchProgressImportBatch(ctx, cfg, conn, importer)
	if err != nil {
		return ImportProgressResult{}, err
	}
	result := ImportProgressResult{Found: len(batch.Rows), Warnings: append([]string{}, batch.Warnings...)}
	points, err := s.matchResumePoints(ctx, conn, batch.Rows, &result)
	if err != nil {
		return result, err
	}
	// An account switch waits for this lock, so the account the points were read
	// from is checked and stays connected until they are saved.
	_, err = s.repo.WithRatingSyncLock(ctx, conn.ID, true, func(ctx context.Context) error {
		current, err := s.reloadConnection(ctx, conn)
		if err != nil {
			return err
		}
		if current.ProviderAccountID != conn.ProviderAccountID {
			result.Skipped += len(points)
			result.Warnings = append(result.Warnings, "the connection moved to another provider account before progress synced; progress was not applied")
			return nil
		}
		for _, point := range points {
			wrote, err := saveResumePoint(ctx, store, conn.ProfileID, point)
			if err != nil {
				return err
			}
			if wrote {
				result.Imported++
			} else {
				result.Skipped++
			}
		}
		now := s.now()
		update := flowSucceeded(now)
		update.LastProgressSyncAt = &now
		update.SyncCursors = batch.UpdatedCursors
		return s.repo.UpdateConnectionSyncState(ctx, conn.ID, update)
	})
	return result, err
}

// resumePoint is a provider's resume point in a title the profile may open.
type resumePoint struct {
	mediaItemID        string
	position, duration float64
	pausedAt           time.Time
}

// matchResumePoints places a provider's resume points in the library and counts
// the rest in result. The matcher searches the whole catalog, so a point is kept
// only for a title the connection's profile may open, with a known duration.
func (s *Service) matchResumePoints(ctx context.Context, conn Connection, rows []RemoteProgress, result *ImportProgressResult) ([]resumePoint, error) {
	var profile ProfileAccess
	if s.profileAccess != nil {
		var err error
		if profile, err = s.profileAccess(ctx, conn.UserID, conn.ProfileID); err != nil {
			return nil, fmt.Errorf("resolve the profile's access: %w", err)
		}
	}
	records := make([]historyimport.Record, len(rows))
	for i, row := range rows {
		records[i] = row.HistoryRecord()
	}
	found, reasons, err := s.matchRecords(ctx, records)
	if err != nil {
		return nil, err
	}
	var matches []historyimport.Match
	var matched []RemoteProgress
	for i, match := range found {
		if match == nil {
			result.Unmatched++
			if reasons[i] != "" {
				result.Warnings = append(result.Warnings, reasons[i])
			}
			continue
		}
		matches, matched = append(matches, *match), append(matched, rows[i])
	}
	open, err := accessibleLeaves(ctx, profile, matches)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(open))
	for i, match := range open {
		ids[i] = match.MediaItemID
	}
	// Only a title the profile may open has a duration here.
	durations, err := s.mediaDurations(ctx, ids, profile.AllowedLibraryIDs)
	if err != nil {
		return nil, err
	}
	points := make([]resumePoint, 0, len(open))
	for i, match := range matches {
		duration := durations[match.MediaItemID]
		if duration <= 0 {
			result.Skipped++
			continue
		}
		points = append(points, resumePoint{
			mediaItemID: match.MediaItemID, pausedAt: matched[i].PausedAt,
			position: duration * matched[i].ProgressPercent / 100, duration: duration,
		})
	}
	return s.withoutOutdatedPoints(ctx, conn, points, result)
}

// withoutOutdatedPoints drops the points in shows the profile has watched since
// the pause, and counts them in result. Home offers a show's unfinished episode
// before its next one, so an old pause would hide where the viewer is now.
func (s *Service) withoutOutdatedPoints(ctx context.Context, conn Connection, points []resumePoint, result *ImportProgressResult) ([]resumePoint, error) {
	finder, ok := s.repo.(interface {
		OutdatedResumePoints(ctx context.Context, userID int, profileID string, mediaItemIDs []string, pausedAt []time.Time, positions []float64) (map[int]bool, error)
	})
	if !ok || len(points) == 0 {
		return points, nil
	}
	ids, pausedAt, positions := make([]string, len(points)), make([]time.Time, len(points)), make([]float64, len(points))
	for i, point := range points {
		ids[i], pausedAt[i], positions[i] = point.mediaItemID, point.pausedAt, point.position
	}
	outdated, err := finder.OutdatedResumePoints(ctx, conn.UserID, conn.ProfileID, ids, pausedAt, positions)
	if err != nil {
		return nil, err
	}
	kept := make([]resumePoint, 0, len(points))
	for i, point := range points {
		if outdated[i] {
			result.Skipped++
			continue
		}
		kept = append(kept, point)
	}
	return kept, nil
}

// saveResumePoint saves point unless the profile finished the title, or saved
// newer progress in it, since the pause.
func saveResumePoint(ctx context.Context, store userstore.UserStore, profileID string, point resumePoint) (bool, error) {
	finished, err := hasVisibleCompletedHistoryAtOrAfter(ctx, store, profileID, point.mediaItemID, point.pausedAt)
	if err != nil || finished {
		return false, err
	}
	return store.SetProgressIfNewer(ctx, profileID, point.mediaItemID, point.position, point.duration, false, point.pausedAt)
}

func fetchProgressImportBatch(
	ctx context.Context,
	cfg ServerConfig,
	conn Connection,
	importer ProgressImporter,
) (ProgressImportBatch, error) {
	if batchImporter, ok := importer.(ProgressBatchImporter); ok {
		return batchImporter.FetchProgressBatch(ctx, cfg, conn)
	}
	rows, err := importer.FetchProgress(ctx, cfg, conn)
	if err != nil {
		return ProgressImportBatch{}, err
	}
	return ProgressImportBatch{Rows: rows}, nil
}

func mergeSyncCursors(existing map[string]string, updates map[string]string) map[string]string {
	merged := make(map[string]string, len(existing)+len(updates))
	for key, value := range existing {
		merged[key] = value
	}
	for key, value := range updates {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			continue
		}
		merged[key] = value
	}
	return merged
}

type completedHistoryLister interface {
	ListCompletedHistory(ctx context.Context, query userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error)
}

const completedHistoryPageSize = 500

// listAllCompletedHistory pages by key, so each page reads only its rows and
// a play added or hidden mid-walk cannot shift a neighbor out of the walk.
func listAllCompletedHistory(ctx context.Context, store completedHistoryLister, query userstore.CompletedHistoryQuery) ([]userstore.WatchHistoryEntry, error) {
	var all []userstore.WatchHistoryEntry
	query.Limit = completedHistoryPageSize
	query.Offset = 0 // the cursor pages; an offset would skip rows on every page
	for {
		rows, err := store.ListCompletedHistory(ctx, query)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < completedHistoryPageSize {
			return all, nil
		}
		query.After = rows[len(rows)-1].CompletedHistoryKey()
	}
}

// nearRunDeadline reports whether ctx's deadline is within exportDrainReserve.
func (s *Service) nearRunDeadline(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && deadline.Sub(s.now()) < exportDrainReserve
}

func (s *Service) playsStillWatched(ctx context.Context, userID int, profileID string, plays []LocalPlay) ([]LocalPlay, error) {
	if len(plays) == 0 || s.storeProvider == nil {
		return plays, nil
	}
	store, err := s.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("open user store: %w", err)
	}
	return visiblePlays(ctx, store, userstore.CompletedHistoryQuery{ProfileID: profileID}, plays)
}

// visiblePlays keeps the plays whose history entries still count as watched.
func visiblePlays(ctx context.Context, store completedHistoryLister, query userstore.CompletedHistoryQuery, plays []LocalPlay) ([]LocalPlay, error) {
	if len(plays) == 0 {
		// An empty media filter would read the whole history.
		return plays, nil
	}
	query.MediaItemIDs = make([]string, 0, len(plays))
	seen := make(map[string]bool, len(plays))
	for _, play := range plays {
		if !seen[play.MediaItemID] {
			seen[play.MediaItemID] = true
			query.MediaItemIDs = append(query.MediaItemIDs, play.MediaItemID)
		}
	}
	rows, err := listAllCompletedHistory(ctx, store, query)
	if err != nil {
		return nil, err
	}
	visible := make(map[string]bool, len(rows))
	for _, row := range rows {
		visible[row.ID] = true
	}
	kept := make([]LocalPlay, 0, len(plays))
	for _, play := range plays {
		if visible[play.HistoryID] {
			kept = append(kept, play)
		}
	}
	return kept, nil
}

// playNear reports whether any of times is within window of at, either side.
func playNear(times []time.Time, at time.Time, window time.Duration) bool {
	for _, play := range times {
		if play.Sub(at).Abs() <= window {
			return true
		}
	}
	return false
}

func hasVisibleCompletedHistoryAtOrAfter(ctx context.Context, store completedHistoryLister, profileID, mediaItemID string, at time.Time) (bool, error) {
	rows, err := listAllCompletedHistory(ctx, store, userstore.CompletedHistoryQuery{
		ProfileID:    profileID,
		MediaItemIDs: []string{mediaItemID},
	})
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		watchedAt, err := time.Parse(time.RFC3339, row.WatchedAt)
		if err != nil {
			continue
		}
		if !watchedAt.Before(at) {
			return true, nil
		}
	}
	return false, nil
}

const tokenRefreshSkew = 5 * time.Minute

func (s *Service) tokenNeedsRefresh(conn Connection) bool {
	return conn.TokenExpiresAt != nil && !conn.TokenExpiresAt.After(s.now().Add(tokenRefreshSkew))
}

// refreshConnectionIfNeeded refreshes conn's tokens when they are about to
// expire. Refreshes of one saved connection are serialized across the cluster
// because refresh tokens can be single-use: a provider that spends one on each
// refresh refuses a second caller holding the same token. A caller that waited
// on the lock continues from the stored tokens, which the previous holder has
// usually just refreshed.
func (s *Service) refreshConnectionIfNeeded(ctx context.Context, provider Provider, cfg ServerConfig, conn Connection) (Connection, error) {
	if !s.tokenNeedsRefresh(conn) {
		return conn, nil
	}
	if conn.ID == "" {
		return s.refreshConnectionTokens(ctx, provider, cfg, conn)
	}
	err := s.repo.WithTokenRefreshLock(ctx, conn.ID, func(ctx context.Context) error {
		stored, err := s.reloadConnection(ctx, conn)
		if err != nil {
			return err
		}
		conn = stored
		if !s.tokenNeedsRefresh(conn) {
			return nil
		}
		conn, err = s.refreshConnectionTokens(ctx, provider, cfg, conn)
		return err
	})
	if err != nil {
		return Connection{}, err
	}
	return conn, nil
}

func storedTokens(conn Connection) TokenSet {
	return TokenSet{
		AccessToken:      conn.AccessToken,
		RefreshToken:     conn.RefreshToken,
		TokenExpiresAt:   conn.TokenExpiresAt,
		TokenType:        conn.TokenType,
		Scopes:           conn.Scopes,
		SecretAttributes: conn.SecretAttributes,
	}
}

func (s *Service) refreshConnectionTokens(ctx context.Context, provider Provider, cfg ServerConfig, conn Connection) (Connection, error) {
	if conn.RefreshToken == "" {
		return Connection{}, fmt.Errorf("watch provider token expired and refresh token is missing")
	}
	authProvider, ok := provider.(AuthProvider)
	if !ok {
		return Connection{}, fmt.Errorf("provider %q does not support token refresh", conn.Provider)
	}
	expected := conn
	tokens, err := authProvider.RefreshToken(ctx, cfg, conn)
	_, authoritative := provider.(authoritativeRefreshProvider)
	if authoritative && strings.TrimSpace(tokens.AccessToken) != "" {
		conn = connectionWithTokens(conn, tokens)
	} else if err == nil {
		if tokens.AccessToken != "" {
			conn.AccessToken = tokens.AccessToken
		}
		if tokens.RefreshToken != "" {
			conn.RefreshToken = tokens.RefreshToken
		}
		if tokens.TokenExpiresAt != nil {
			conn.TokenExpiresAt = tokens.TokenExpiresAt
		}
	}
	if err != nil && isWatchSyncInvalidCredentialError(err) {
		conn.LastError = err.Error()
	} else if err == nil {
		conn.LastError = ""
	}
	credentialsReturned := authoritative && strings.TrimSpace(tokens.AccessToken) != ""
	if err == nil || credentialsReturned || isWatchSyncInvalidCredentialError(err) {
		var persisted Connection
		var persistErr error
		if conn.ID == "" {
			persisted, persistErr = s.repo.UpsertConnection(ctx, conn)
		} else {
			persisted, persistErr = s.repo.UpdateConnectionTokens(ctx, expected, conn)
		}
		if persistErr != nil {
			return Connection{}, fmt.Errorf("persist refreshed %s connection: %w", conn.Provider, persistErr)
		}
		conn = persisted
	}
	if err != nil {
		return Connection{}, fmt.Errorf("refresh %s token: %w", conn.Provider, err)
	}
	return conn, nil
}

func connectionWithTokens(conn Connection, tokens TokenSet) Connection {
	conn.AccessToken = tokens.AccessToken
	conn.RefreshToken = tokens.RefreshToken
	conn.TokenExpiresAt = tokens.TokenExpiresAt
	conn.TokenType = tokens.TokenType
	conn.Scopes = append([]string(nil), tokens.Scopes...)
	conn.SecretAttributes = cloneStringMap(tokens.SecretAttributes)
	return conn
}

type ExportWatchedResult struct {
	LocalFound    int
	RemoteFound   int
	Queued        int
	RemotePresent int
	Sent          int
	Failed        int
}

func (s *Service) ExportWatched(
	ctx context.Context,
	conn Connection,
	cfg ServerConfig,
	exporter WatchedExporter,
) (ExportWatchedResult, error) {
	if s.storeProvider == nil {
		return ExportWatchedResult{}, fmt.Errorf("user store provider is not configured")
	}
	store, err := s.storeProvider.ForUser(ctx, conn.UserID)
	if err != nil {
		return ExportWatchedResult{}, fmt.Errorf("open user store: %w", err)
	}
	remote, err := exporter.FetchHistory(ctx, cfg, conn)
	if err != nil {
		return ExportWatchedResult{}, err
	}
	result := ExportWatchedResult{RemoteFound: len(remote)}

	historyQuery := userstore.CompletedHistoryQuery{
		ProfileID:      conn.ProfileID,
		ExcludeSources: []userstore.WatchHistorySource{historySourceForProvider(exporter)},
	}
	historyReadAt := s.now()
	historyRows, err := listAllCompletedHistory(ctx, store, historyQuery)
	if err != nil {
		return result, err
	}
	local := make([]LocalPlay, 0, len(historyRows))
	for _, row := range historyRows {
		play, ok := localPlayFromHistory(row)
		if !ok {
			continue
		}
		local = append(local, play)
	}
	result.LocalFound = len(local)

	exports := reconcileHistoryExports(conn.ID, local, remote, historyMatchPrecision(exporter))
	for _, export := range exports {
		switch export.Status {
		case historyExportStatusRemotePresent:
			result.RemotePresent++
		case historyExportStatusPending:
			result.Queued++
		}
	}
	if err := s.repo.UpsertHistoryExports(ctx, exports); err != nil {
		return result, err
	}

	localByHistoryID := make(map[string]LocalPlay, len(local))
	for _, play := range local {
		localByHistoryID[play.HistoryID] = play
	}
	// Drain the whole backlog in one run, one provider batch per call. The
	// cursor moves past every export a call tried, so a failed export waits
	// for the next sync instead of being retried in this one. A rate limit
	// ends the run and defers the connection until the provider's window
	// resets. A run with a deadline stops starting calls near it and leaves
	// the rest for the next sync.
	pageSize := min(watchedExportBatchSize(exporter, 100), maxHistoryExportPage)
	var cursor HistoryExportCursor
	calledProvider := false
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		// Checked on every page, including pages that end up with nothing to
		// send, once at least one batch has gone out.
		if calledProvider && s.nearRunDeadline(ctx) {
			break
		}
		pending, err := s.repo.ListPendingHistoryExports(ctx, conn.ID, cursor, pageSize)
		if err != nil {
			return result, err
		}
		if len(pending) == 0 {
			break
		}
		last := pending[len(pending)-1]
		cursor = HistoryExportCursor{WatchedAt: last.WatchedAt, ID: last.ID}
		pendingPlays := make([]LocalPlay, 0, len(pending))
		exportByHistoryID := make(map[string]HistoryExport, len(pending))
		progressed := false
		for _, export := range pending {
			play, ok := localByHistoryID[export.HistoryID]
			if !ok && export.CreatedAt.After(historyReadAt.Add(-exportSnapshotSkew)) {
				// A play watched after this run read local history: its
				// export is not in the snapshot, so leave it for the next run.
				continue
			}
			if !ok {
				if err := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusNotFound, "local history entry not found"); err != nil {
					return result, err
				}
				progressed = true
				continue
			}
			pendingPlays = append(pendingPlays, play)
			exportByHistoryID[export.HistoryID] = export
		}
		// Local history can change while the backlog drains. A play the user
		// marked unwatched after the run read history must not go out as
		// watched; its export waits for the next run, whose read retires it.
		pendingPlays, err = visiblePlays(ctx, store, historyQuery, pendingPlays)
		if err != nil {
			return result, err
		}
		if len(pendingPlays) == 0 {
			continue
		}
		pendingPlays = s.withPlayTitles(ctx, pendingPlays)
		exportResult, err := exporter.ExportHistory(ctx, cfg, conn, pendingPlays)
		calledProvider = true
		_, limited := AsRateLimited(err)
		retryable := isRetryableProviderError(err)
		if err != nil && isWatchSyncInvalidCredentialError(err) {
			return result, errors.Join(err, s.persistConnectionError(ctx, conn, err.Error()))
		}
		if err != nil && !limited && !retryable {
			var markErr error
			for _, play := range pendingPlays {
				export := exportByHistoryID[play.HistoryID]
				if export.ID != "" {
					if statusErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusFailed, err.Error()); statusErr != nil {
						markErr = errors.Join(markErr, statusErr)
					}
				}
			}
			result.Failed += len(pendingPlays)
			return result, errors.Join(err, markErr)
		}
		// Commit per-event outcomes even when the provider also returned a
		// connection-wide rate limit so successfully applied events are not
		// retried after the deferral.
		for _, historyID := range exportResult.Sent {
			export := exportByHistoryID[historyID]
			if export.ID == "" {
				continue
			}
			if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusSent, ""); markErr != nil {
				return result, markErr
			}
			result.Sent++
			progressed = true
		}
		for _, historyID := range exportResult.NotFound {
			export := exportByHistoryID[historyID]
			if export.ID == "" {
				continue
			}
			if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusNotFound, "provider item not found"); markErr != nil {
				return result, markErr
			}
			progressed = true
		}
		for historyID, message := range exportResult.Failed {
			export := exportByHistoryID[historyID]
			if export.ID == "" {
				continue
			}
			if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusFailed, message); markErr != nil {
				return result, markErr
			}
			result.Failed++
			progressed = true
		}
		if limited || retryable {
			// Leave unmentioned events pending for a later retry.
			return result, err
		}
		// A plugin call can rotate the connection's credentials. Read them
		// back so later calls and the final save use the current ones.
		if conn, err = s.reloadConnection(ctx, conn); err != nil {
			return result, err
		}
		if !progressed {
			break
		}
	}

	now := s.now()
	update := flowSucceeded(now)
	update.LastOutboundSyncAt = &now
	if err := s.repo.UpdateConnectionSyncState(ctx, conn.ID, update); err != nil {
		return result, err
	}
	return result, nil
}

func (s *Service) exportLocalPlays(
	ctx context.Context,
	conn Connection,
	cfg ServerConfig,
	exporter WatchedExporter,
	local []LocalPlay,
) error {
	exports := make([]HistoryExport, 0, len(local))
	for _, play := range local {
		if play.HistoryID == "" || play.ProviderItemKey == "" {
			continue
		}
		exports = append(exports, HistoryExport{
			ConnectionID:    conn.ID,
			HistoryID:       play.HistoryID,
			MediaItemID:     play.MediaItemID,
			WatchedAt:       play.WatchedAt,
			ProviderItemKey: play.ProviderItemKey,
			Status:          historyExportStatusPending,
		})
	}
	if len(exports) == 0 {
		return nil
	}
	if err := s.repo.UpsertHistoryExports(ctx, exports); err != nil {
		return err
	}
	historyIDs := make([]string, 0, len(exports))
	for _, export := range exports {
		historyIDs = append(historyIDs, export.HistoryID)
	}
	// A live watch event must not wait behind a connection's historical
	// backlog. Scheduled sync still drains that backlog oldest-first, while
	// this path selects only the events the user just created.
	pending, err := s.repo.ListPendingHistoryExportsByHistoryIDs(
		ctx,
		conn.ID,
		historyIDs,
		watchedExportBatchSize(exporter, len(historyIDs)),
	)
	if err != nil {
		return err
	}
	localByHistoryID := make(map[string]LocalPlay, len(local))
	for _, play := range local {
		localByHistoryID[play.HistoryID] = play
	}
	exportByHistoryID := make(map[string]HistoryExport, len(pending))
	pendingPlays := make([]LocalPlay, 0, len(pending))
	for _, export := range pending {
		play, ok := localByHistoryID[export.HistoryID]
		if !ok {
			continue
		}
		pendingPlays = append(pendingPlays, play)
		exportByHistoryID[export.HistoryID] = export
	}
	if len(pendingPlays) == 0 {
		return nil
	}
	exportResult, err := exporter.ExportHistory(ctx, cfg, conn, pendingPlays)
	_, limited := AsRateLimited(err)
	retryable := isRetryableProviderError(err)
	if err != nil && isWatchSyncInvalidCredentialError(err) {
		return errors.Join(err, s.persistConnectionError(ctx, conn, err.Error()))
	}
	if err != nil && !limited && !retryable {
		var markErr error
		for _, play := range pendingPlays {
			export := exportByHistoryID[play.HistoryID]
			if export.ID != "" {
				if statusErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusFailed, err.Error()); statusErr != nil {
					markErr = errors.Join(markErr, statusErr)
				}
			}
		}
		return errors.Join(err, markErr)
	}
	for _, historyID := range exportResult.Sent {
		export := exportByHistoryID[historyID]
		if export.ID == "" {
			continue
		}
		if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusSent, ""); markErr != nil {
			return markErr
		}
	}
	for _, historyID := range exportResult.NotFound {
		export := exportByHistoryID[historyID]
		if export.ID == "" {
			continue
		}
		if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusNotFound, "provider item not found"); markErr != nil {
			return markErr
		}
	}
	for historyID, message := range exportResult.Failed {
		export := exportByHistoryID[historyID]
		if export.ID == "" {
			continue
		}
		if markErr := s.repo.MarkHistoryExportStatus(ctx, export.ID, historyExportStatusFailed, message); markErr != nil {
			return markErr
		}
	}
	if limited || retryable {
		return err
	}
	now := s.now()
	update := flowSucceeded(now)
	update.LastOutboundSyncAt = &now
	return s.repo.UpdateConnectionSyncState(ctx, conn.ID, update)
}

func (s *Service) persistConnectionError(ctx context.Context, conn Connection, message string) error {
	update := connectionError(message)
	update.ExpectedProviderAccountID = &conn.ProviderAccountID
	return s.repo.UpdateConnectionSyncState(ctx, conn.ID, update)
}

func watchedExportBatchSize(exporter WatchedExporter, fallback int) int {
	bounded, ok := exporter.(batchedWatchedExporter)
	if !ok {
		return max(1, fallback)
	}
	return max(1, bounded.ExportBatchSize())
}

func reconcileHistoryExports(connectionID string, local []LocalPlay, remote []RemotePlay, precision time.Duration) []HistoryExport {
	remoteExact := make(map[string]int, len(remote))
	for _, play := range remote {
		remoteExact[remotePlayKey(play.ProviderItemKey, play.WatchedAt, precision)]++
	}
	exports := make([]HistoryExport, 0, len(local))
	for _, play := range local {
		status := historyExportStatusPending
		key := remotePlayKey(play.ProviderItemKey, play.WatchedAt, precision)
		if remoteExact[key] > 0 {
			remoteExact[key]--
			status = historyExportStatusRemotePresent
		}
		exports = append(exports, HistoryExport{
			ConnectionID:    connectionID,
			HistoryID:       play.HistoryID,
			MediaItemID:     play.MediaItemID,
			WatchedAt:       play.WatchedAt,
			ProviderItemKey: play.ProviderItemKey,
			Status:          status,
		})
	}
	return exports
}

// historyMatchPrecision is the precision history export compares watch times
// at: the provider's own when it declares one coarser than a second.
func historyMatchPrecision(exporter WatchedExporter) time.Duration {
	if declared, ok := exporter.(historyPrecisionExporter); ok && declared.HistoryTimePrecision() > time.Second {
		return declared.HistoryTimePrecision()
	}
	return time.Second
}

func remotePlayKey(providerItemKey string, watchedAt time.Time, precision time.Duration) string {
	return providerItemKey + "|" + watchedAt.UTC().Truncate(precision).Format(time.RFC3339)
}

func localPlayFromHistory(row userstore.WatchHistoryEntry) (LocalPlay, bool) {
	watchedAt, err := time.Parse(time.RFC3339, row.WatchedAt)
	if err != nil || row.ID == "" {
		return LocalPlay{}, false
	}
	play := LocalPlay{
		HistoryID:       row.ID,
		MediaItemID:     row.MediaItemID,
		WatchedAt:       watchedAt,
		DurationSeconds: row.DurationSeconds,
		Source:          row.Source,
		Kind:            row.Identity.StableType,
		SeasonNumber:    intValue(row.Identity.Season),
		EpisodeNumber:   intValue(row.Identity.Episode),
	}
	if row.Identity.ProviderIDs != nil {
		play.IMDbID = row.Identity.ProviderIDs["imdb"]
		play.TMDBID = row.Identity.ProviderIDs["tmdb"]
		play.TVDBID = row.Identity.ProviderIDs["tvdb"]
	}
	if row.Identity.SeriesProviderIDs != nil {
		play.SeriesIMDbID = row.Identity.SeriesProviderIDs["imdb"]
		play.SeriesTMDBID = row.Identity.SeriesProviderIDs["tmdb"]
		play.SeriesTVDBID = row.Identity.SeriesProviderIDs["tvdb"]
	}
	play.ProviderItemKey = providerItemKeyForLocalPlay(play)
	return play, play.ProviderItemKey != ""
}

func LocalPlaysFromHistory(entries []userstore.WatchHistoryEntry) []LocalPlay {
	plays := make([]LocalPlay, 0, len(entries))
	for _, entry := range entries {
		play, ok := localPlayFromHistory(entry)
		if !ok {
			continue
		}
		plays = append(plays, play)
	}
	return plays
}

func providerItemKeyForLocalPlay(play LocalPlay) string {
	if play.Kind == historyimport.KindEpisode {
		switch {
		case play.TVDBID != "":
			return "tvdb:" + play.TVDBID
		case play.TMDBID != "":
			return "tmdb:" + play.TMDBID
		case play.SeriesTVDBID != "":
			return fmt.Sprintf("show:tvdb:%s:s%d:e%d", play.SeriesTVDBID, play.SeasonNumber, play.EpisodeNumber)
		case play.SeriesTMDBID != "":
			return fmt.Sprintf("show:tmdb:%s:s%d:e%d", play.SeriesTMDBID, play.SeasonNumber, play.EpisodeNumber)
		case play.SeriesIMDbID != "":
			return fmt.Sprintf("show:imdb:%s:s%d:e%d", play.SeriesIMDbID, play.SeasonNumber, play.EpisodeNumber)
		}
	}
	switch {
	case play.IMDbID != "":
		return "imdb:" + play.IMDbID
	case play.TMDBID != "":
		return "tmdb:" + play.TMDBID
	case play.TVDBID != "":
		return "tvdb:" + play.TVDBID
	default:
		return ""
	}
}

func providerItemKeyForLocalFavorite(favorite LocalFavorite) string {
	switch {
	case favorite.IMDbID != "":
		return "imdb:" + favorite.IMDbID
	case favorite.TMDBID != "":
		return "tmdb:" + favorite.TMDBID
	case favorite.TVDBID != "":
		return "tvdb:" + favorite.TVDBID
	default:
		return ""
	}
}

func providerItemKeyForRemoteFavorite(favorite RemoteFavorite) string {
	switch {
	case favorite.IMDbID != "":
		return "imdb:" + favorite.IMDbID
	case favorite.TMDBID != "":
		return "tmdb:" + favorite.TMDBID
	case favorite.TVDBID != "":
		return "tvdb:" + favorite.TVDBID
	default:
		return ""
	}
}

// exportItemOutcome reports whether a provider answered for one item as sent or
// as not found. Providers name items by media item id, provider key, or both.
// The id decides whenever the result names it, because items of different
// kinds can share a key such as tmdb:550; the key is only a fallback.
func exportItemOutcome(result ExportResult, mediaItemID, key string) (sent, notFound bool) {
	if mediaItemID != "" {
		_, failed := result.Failed[mediaItemID]
		sent = containsString(result.Sent, mediaItemID)
		notFound = containsString(result.NotFound, mediaItemID)
		if sent || notFound || failed {
			return sent, notFound
		}
	}
	return containsString(result.Sent, key), containsString(result.NotFound, key)
}

func containsString(values []string, candidate string) bool {
	if candidate == "" {
		return false
	}
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

// exportFailureReason explains why an item was not confirmed sent, keyed by the
// provider's failed/not-found result sets, so callers can record a per-item
// error and let the pending queue advance.
func exportFailureReason(result ExportResult, item LocalFavorite, kind ListKind) string {
	if msg, ok := result.Failed[item.MediaItemID]; ok && msg != "" {
		return msg
	}
	if msg, ok := result.Failed[item.ProviderItemKey]; ok && msg != "" {
		return msg
	}
	if containsString(result.NotFound, item.MediaItemID) || containsString(result.NotFound, item.ProviderItemKey) {
		return string(kind) + " item not found by provider"
	}
	return string(kind) + " item not confirmed by provider"
}

func historySourceForProvider(provider any) userstore.WatchHistorySource {
	if sourceProvider, ok := provider.(HistorySourceProvider); ok {
		if source := sourceProvider.HistorySource(); source != "" {
			return source
		}
	}
	return userstore.WatchHistorySourceImport
}

func intValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func parseInt(value string) int {
	parsed, _ := strconv.Atoi(value)
	return parsed
}

const (
	scrobbleActionStart = "start"
	scrobbleActionPause = "pause"
	scrobbleActionStop  = "stop"
)

// stopsEndedSessions reports whether provider must receive a stop, not a
// pause, when a playback session ends without a user stop. Such a provider
// may mirror live sessions and learn one is over only from a stop. The
// first-party plugins that replaced the Simkl and MDBList built-ins
// keep the pause, which saves progress and ends their "watching" state.
func stopsEndedSessions(provider Provider) bool {
	if _, firstParty := FirstPartyPluginID(provider.Key()); firstParty {
		return false
	}
	_, ok := provider.(interface{ stopsEndedSessions() })
	return ok
}

func (s *Service) ScrobbleStart(ctx context.Context, event ScrobbleEvent) error {
	return s.scrobble(ctx, event, scrobbleActionStart, false)
}

func (s *Service) ScrobblePause(ctx context.Context, event ScrobbleEvent) error {
	return s.scrobble(ctx, event, scrobbleActionPause, false)
}

func (s *Service) ScrobbleStop(ctx context.Context, event ScrobbleEvent) error {
	return s.scrobble(ctx, event, scrobbleActionStop, false)
}

// ScrobbleStopConfirmed waits for each provider dispatch and reports provider
// or persistence failures to the caller. It is used when the caller owns a
// durable terminal event that must not be acknowledged after a mere enqueue.
// Connections whose provider is unregistered or cannot scrobble are skipped,
// not reported.
func (s *Service) ScrobbleStopConfirmed(ctx context.Context, event ScrobbleEvent) error {
	return s.scrobble(ctx, event, scrobbleActionStop, true)
}

func (s *Service) scrobble(ctx context.Context, event ScrobbleEvent, action string, confirm bool) error {
	if event.PlaybackSessionID == "" || event.UserID == 0 || event.ProfileID == "" {
		return nil
	}
	if action == scrobbleActionStop {
		if repo := s.repo.partyStore(); repo != nil {
			if err := repo.queueStopBehindPartyStart(ctx, event, confirm); err != nil {
				return err
			}
		}
	}
	conns, err := s.repo.ListScrobbleConnections(ctx, event, confirm)
	if err != nil {
		return err
	}
	// An empty authoritative query means this profile has no enabled scrobble
	// destinations. There is nothing to retain or retry in that case.
	if confirm && len(conns) == 0 {
		return nil
	}
	// The title lookup starts with the first dispatch and is shared by all.
	var titled func() ScrobbleEvent
	startTitles := func() func() ScrobbleEvent {
		if titled == nil {
			titled = s.startScrobbleTitles(ctx, event)
		}
		return titled
	}
	var dispatchErrors []error
	var confirmedTargets []confirmedScrobbleTarget
	for _, conn := range conns {
		// A connection whose provider cannot take a scrobble is skipped, even
		// for a confirmed stop. Failing the stop would make its caller retry
		// the whole event, and the dispatch to every other provider, until the
		// session expires: an unregistered provider may never come back, as
		// when its plugin was removed or now registers under another key. On a
		// connection that exports watched history, a completed play still
		// reaches the provider once it is registered: the history-export sync
		// reconciles all completed local history, not only scrobbled plays.
		provider, ok := s.registry.Get(conn.Provider)
		if !ok {
			if confirm {
				slog.WarnContext(ctx, "skipped scrobble stop for unregistered watch provider", "component", "watchsync", "provider", conn.Provider, "connection_id", conn.ID, "user_id", conn.UserID, "profile_id", conn.ProfileID)
			}
			continue
		}
		if !provider.Capabilities().ScrobblePlayback {
			continue
		}
		scrobbler, ok := provider.(Scrobbler)
		if !ok {
			continue
		}
		connAction := action
		if connAction == scrobbleActionPause && event.SessionEnded && stopsEndedSessions(provider) {
			connAction = scrobbleActionStop
		}
		var writeErr error
		if connAction == scrobbleActionStart {
			writeErr = s.repo.UpsertScrobbleSession(ctx, event, conn.ID, connAction)
		} else if !confirm {
			writeErr = s.repo.UpdateScrobbleSession(ctx, event.PlaybackSessionID, conn.ID, connAction, event.PositionSeconds, event.HistoryID, "", nil)
		}
		if errors.Is(writeErr, errScrobbleSuperseded) {
			continue
		}
		if writeErr != nil {
			return writeErr
		}
		// Persist completed playback before provider I/O. Immediate scrobbling
		// remains the low-latency path; the normal history-export reconciliation
		// retries this desired state after crashes, plugin downtime, or uncertain
		// upstream outcomes.
		if connAction == scrobbleActionStop && event.Completed && provider.Capabilities().ExportWatched {
			if err := s.persistCompletedScrobbleExport(ctx, conn, event); err != nil {
				if confirm {
					dispatchErrors = append(dispatchErrors, err)
					continue
				}
				return err
			}
		}
		if confirm {
			confirmedTargets = append(confirmedTargets, confirmedScrobbleTarget{
				provider: provider, scrobbler: scrobbler, connection: conn,
			})
			continue
		}
		s.dispatchScrobbleAsync(provider, scrobbler, conn, event, startTitles(), connAction)
	}
	if len(confirmedTargets) > 0 {
		confirmedTitles := startTitles()
		results := make(chan error, len(confirmedTargets))
		for _, target := range confirmedTargets {
			go func() {
				providerCtx, cancel := context.WithTimeout(ctx, ConfirmedStopDispatchTimeout)
				defer cancel()
				results <- s.dispatchScrobbleConfirmed(
					providerCtx,
					target.provider,
					target.scrobbler,
					target.connection,
					event,
					confirmedTitles,
				)
			}()
		}
		for range confirmedTargets {
			if err := <-results; err != nil {
				dispatchErrors = append(dispatchErrors, err)
			}
		}
	}
	return errors.Join(dispatchErrors...)
}

func (s *Service) persistCompletedScrobbleExport(ctx context.Context, conn Connection, event ScrobbleEvent) error {
	if event.HistoryID == "" {
		return nil
	}
	providerItemKey := event.ProviderItemKey
	if providerItemKey == "" {
		providerItemKey = providerItemKeyForLocalPlay(LocalPlay{
			MediaItemID:   event.MediaItemID,
			Kind:          event.Kind,
			IMDbID:        event.IMDbID,
			TMDBID:        event.TMDBID,
			TVDBID:        event.TVDBID,
			SeriesIMDbID:  event.SeriesIMDbID,
			SeriesTMDBID:  event.SeriesTMDBID,
			SeriesTVDBID:  event.SeriesTVDBID,
			SeasonNumber:  event.SeasonNumber,
			EpisodeNumber: event.EpisodeNumber,
		})
	}
	if providerItemKey == "" {
		return nil
	}
	return s.repo.UpsertHistoryExports(ctx, []HistoryExport{{
		ConnectionID:    conn.ID,
		HistoryID:       event.HistoryID,
		MediaItemID:     event.MediaItemID,
		WatchedAt:       event.OccurredAt,
		ProviderItemKey: providerItemKey,
		Status:          historyExportStatusPending,
	}})
}

func (s *Service) dispatchScrobbleAsync(provider Provider, scrobbler Scrobbler, conn Connection, event ScrobbleEvent, titled func() ScrobbleEvent, action string) {
	s.enqueueOrderedScrobble(scrobbleDispatchKey(scrobbler, conn, event), func() {
		// Refresh can wait for another node or the provider. Keep it in queue
		// order and independent of the request that submitted this event.
		setup, cancel := context.WithTimeout(context.Background(), ConfirmedStopDispatchTimeout)
		cfg, err := s.serverConfig(setup, conn.Provider)
		var refreshed Connection
		if err == nil {
			refreshed, err = s.refreshConnectionIfNeeded(setup, provider, cfg, conn)
		}
		cancel()
		if err != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.repo.UpdateScrobbleSession(ctx, event.PlaybackSessionID, conn.ID, action, event.PositionSeconds, event.HistoryID, err.Error(), nil)
			return
		}
		if refreshed.ProviderAccountID != conn.ProviderAccountID {
			return
		}
		event := titled()
		if repo := s.repo.partyStore(); repo != nil {
			// Another node may have finished playback during setup or title lookup.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			current, err := repo.canDispatchScrobble(ctx, event.PlaybackSessionID, refreshed)
			cancel()
			if err != nil {
				slog.Warn("failed to check watch provider event", "component", "watchsync", "error", err)
				return
			}
			if !current {
				return
			}
		}
		_ = s.dispatchScrobble(context.Background(), scrobbler, cfg, refreshed, event, action, nil)
	})
}

func (s *Service) dispatchScrobbleConfirmed(ctx context.Context, provider Provider, scrobbler Scrobbler, conn Connection, event ScrobbleEvent, titled func() ScrobbleEvent) error {
	dispatch := func() error {
		prepare := func() (confirmedStopPreparation, time.Time, error) {
			return s.repo.PrepareConfirmedScrobbleStop(ctx, event, conn.ID, s.now().Add(-confirmedStopLease))
		}
		preparation, claimVersion, err := prepare()
		// The submitting worker releases its room lock just before recording
		// the reply. Let a racing confirmation use that result. A slow Start
		// leaves a durable pending Stop for the recovery worker.
		for delay := 10 * time.Millisecond; preparation == confirmedPartyStartInProgress && delay <= 320*time.Millisecond; delay *= 2 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
				preparation, claimVersion, err = prepare()
			}
		}
		if err != nil {
			return err
		}
		switch preparation {
		case confirmedStopAlreadySent:
			return nil
		case confirmedStopInProgress, confirmedPartyStartInProgress:
			return ErrConfirmedStopInProgress
		case confirmedPartyStopPrepared:
			// This receipt belongs to the account bound at party start.
			// Recheck the binding after setup, just as a recovery worker does.
			repo := s.repo.partyStore()
			if repo == nil {
				return errConfirmedStopClaimLost
			}
			claim := partyStartClaim{ClaimedAt: claimVersion, ProviderAccountID: conn.ProviderAccountID,
				ScrobbleSession: ScrobbleSession{PlaybackSessionID: event.PlaybackSessionID, ConnectionID: conn.ID,
					HistoryID: event.HistoryID, LastProgress: event.PositionSeconds}}
			return s.deliverPartyStop(ctx, repo, claim, provider, scrobbler, conn, titledWithin(ctx, titled, event))
		}

		cfg, err := s.serverConfig(ctx, conn.Provider)
		if err != nil {
			_ = s.repo.FailConfirmedScrobbleStop(
				ctx, event.PlaybackSessionID, conn.ID,
				event.PositionSeconds, event.HistoryID, claimVersion, err.Error(),
			)
			return err
		}
		refreshedConn, err := s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
		if err != nil {
			_ = s.repo.FailConfirmedScrobbleStop(
				ctx, event.PlaybackSessionID, conn.ID,
				event.PositionSeconds, event.HistoryID, claimVersion, err.Error(),
			)
			return err
		}
		return s.dispatchScrobble(ctx, scrobbler, cfg, refreshedConn, titledWithin(ctx, titled, event), scrobbleActionStop, &claimVersion)
	}
	result := make(chan error, 1)
	s.enqueueOrderedScrobble(scrobbleDispatchKey(scrobbler, conn, event), func() {
		result <- dispatch()
	})
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func scrobbleDispatchKey(scrobbler Scrobbler, conn Connection, event ScrobbleEvent) string {
	if ordered, ok := scrobbler.(OrderedScrobbler); ok {
		if key := strings.TrimSpace(ordered.ScrobbleOrderingKey(conn, event)); key != "" {
			return key
		}
	}
	return conn.ID + ":" + event.PlaybackSessionID
}

func (s *Service) enqueueOrderedScrobble(key string, dispatch func()) {
	value, _ := s.scrobbleQueues.LoadOrStore(key, &scrobbleQueue{})
	queue := value.(*scrobbleQueue) //nolint:errcheck,forcetypeassert // scrobbleQueues stores only *scrobbleQueue

	queue.mu.Lock()
	previous := queue.tail
	current := make(chan struct{})
	queue.tail = current
	queue.mu.Unlock()

	go func() {
		if previous != nil {
			<-previous
		}
		defer close(current)
		dispatch()
	}()
}

func (s *Service) dispatchScrobble(ctx context.Context, scrobbler Scrobbler, cfg ServerConfig, conn Connection, event ScrobbleEvent, action string, confirmedClaim *time.Time) error {
	var err error
	switch action {
	case scrobbleActionPause:
		err = scrobbler.Pause(ctx, cfg, conn, event)
	case scrobbleActionStop:
		err = scrobbler.Stop(ctx, cfg, conn, event)
	default:
		err = scrobbler.Start(ctx, cfg, conn, event)
	}
	if err != nil {
		err, persistErr := s.handleScrobbleError(ctx, conn, err)
		if confirmedClaim != nil {
			_ = s.repo.FailConfirmedScrobbleStop(
				ctx, event.PlaybackSessionID, conn.ID,
				event.PositionSeconds, event.HistoryID, *confirmedClaim, err.Error(),
			)
		} else {
			_ = s.repo.UpdateScrobbleSession(ctx, event.PlaybackSessionID, conn.ID, action, event.PositionSeconds, event.HistoryID, err.Error(), nil)
		}
		return errors.Join(err, persistErr)
	}
	if action == scrobbleActionStop {
		stopSentAt := s.now()
		if confirmedClaim != nil {
			if err := s.repo.CompleteConfirmedScrobbleStop(
				ctx, event.PlaybackSessionID, conn.ID,
				event.PositionSeconds, event.HistoryID, *confirmedClaim, stopSentAt,
			); err != nil {
				return err
			}
		} else if err := s.repo.UpdateScrobbleSession(ctx, event.PlaybackSessionID, conn.ID, action, event.PositionSeconds, event.HistoryID, "", &stopSentAt); err != nil {
			return err
		}
		if event.Completed && event.HistoryID != "" {
			return s.reconcileScrobbleHistory(ctx, ScrobbleSession{
				PlaybackSessionID: event.PlaybackSessionID,
				ConnectionID:      conn.ID,
				HistoryID:         event.HistoryID,
			})
		}
	}
	return nil
}

func (s *Service) handleScrobbleError(ctx context.Context, conn Connection, err error) (error, error) {
	if limited, ok := AsRateLimited(err); ok {
		if deferErr := s.deferRateLimitedConnection(ctx, conn, limited); deferErr != nil {
			err = errors.Join(err, deferErr)
		}
	}
	if isWatchSyncInvalidCredentialError(err) {
		return err, s.persistConnectionError(ctx, conn, err.Error())
	}
	return err, nil
}

func (s *Service) SweepOpenScrobbles(ctx context.Context) error {
	var reconciliationErr error
	pending, err := s.repo.ListPendingScrobbleReconciliations(ctx)
	if err != nil {
		reconciliationErr = err
	} else {
		for _, session := range pending {
			if err := s.reconcileScrobbleHistory(ctx, session); err != nil {
				reconciliationErr = errors.Join(reconciliationErr, err)
			}
		}
	}
	sessions, err := s.repo.ListOpenScrobbleSessions(ctx)
	if err != nil {
		return errors.Join(reconciliationErr, err)
	}
	// One title lookup covers every open session, so a slow catalog costs the
	// sweep one timeout, not one per session.
	mediaItemIDs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		if session.MediaItemID != "" {
			mediaItemIDs = append(mediaItemIDs, session.MediaItemID)
		}
	}
	titles := s.mediaTitles(ctx, mediaItemIDs)
	for _, session := range sessions {
		conn, ok, err := s.repo.GetConnectionByID(ctx, session.ConnectionID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		provider, ok := s.registry.Get(conn.Provider)
		if !ok || !provider.Capabilities().ScrobblePlayback {
			continue
		}
		scrobbler, ok := provider.(Scrobbler)
		if !ok {
			continue
		}
		if session.PartyProviderAccountID != nil {
			// Share the party stop lease with terminal playback and recovery.
			// A reconnect during setup must not redirect this session.
			event := scrobbleEventFromSession(session, conn, s.now())
			call, cancel := context.WithTimeout(ctx, ConfirmedStopDispatchTimeout)
			err := s.dispatchScrobbleConfirmed(call, provider, scrobbler, conn, event, func() ScrobbleEvent {
				return scrobbleWithTitles(event, titles)
			})
			cancel()
			reconciliationErr = errors.Join(reconciliationErr, err)
			continue
		}
		cfg, err := s.serverConfig(ctx, conn.Provider)
		if err != nil {
			_ = s.repo.UpdateScrobbleSession(ctx, session.PlaybackSessionID, session.ConnectionID, "stop", session.LastProgress, session.HistoryID, err.Error(), nil)
			continue
		}
		conn, err = s.refreshConnectionIfNeeded(ctx, provider, cfg, conn)
		if err != nil {
			_ = s.repo.UpdateScrobbleSession(ctx, session.PlaybackSessionID, session.ConnectionID, "stop", session.LastProgress, session.HistoryID, err.Error(), nil)
			continue
		}
		event := scrobbleWithTitles(scrobbleEventFromSession(session, conn, s.now()), titles)
		_ = s.dispatchScrobble(ctx, scrobbler, cfg, conn, event, "stop", nil)
	}
	return reconciliationErr
}

func (s *Service) reconcileScrobbleHistory(ctx context.Context, session ScrobbleSession) error {
	if session.PlaybackSessionID == "" || session.ConnectionID == "" || session.HistoryID == "" {
		return errors.New("scrobble history reconciliation identity is incomplete")
	}
	if err := s.repo.MarkHistoryExportSatisfiedByScrobble(ctx, session.ConnectionID, session.HistoryID); err != nil {
		return fmt.Errorf("mark history export satisfied by scrobble: %w", err)
	}
	if err := s.repo.MarkScrobbleHistoryReconciled(ctx, session.PlaybackSessionID, session.ConnectionID, s.now()); err != nil {
		return err
	}
	return nil
}

func scrobbleEventFromSession(session ScrobbleSession, conn Connection, occurredAt time.Time) ScrobbleEvent {
	return ScrobbleEvent{
		PlaybackSessionID: session.PlaybackSessionID,
		UserID:            conn.UserID,
		ProfileID:         conn.ProfileID,
		MediaItemID:       session.MediaItemID,
		ProviderItemKey:   session.ProviderItemKey,
		Kind:              session.Kind,
		IMDbID:            session.IMDbID,
		TMDBID:            session.TMDBID,
		TVDBID:            session.TVDBID,
		SeriesIMDbID:      session.SeriesIMDbID,
		SeriesTMDBID:      session.SeriesTMDBID,
		SeriesTVDBID:      session.SeriesTVDBID,
		SeasonNumber:      session.SeasonNumber,
		EpisodeNumber:     session.EpisodeNumber,
		HistoryID:         session.HistoryID,
		PositionSeconds:   session.LastProgress,
		DurationSeconds:   session.DurationSeconds,
		Completed:         session.Completed,
		OccurredAt:        occurredAt,
	}
}

func authMethodOf(provider Provider) string {
	if provider, ok := provider.(interface{ AuthMethod() string }); ok {
		return provider.AuthMethod()
	}
	if _, ok := provider.(APIKeyAuthProvider); ok {
		return AuthMethodAPIKey
	}
	return AuthMethodDeviceCode
}

func (s *Service) serverConfig(ctx context.Context, providerKey string) (ServerConfig, error) {
	if provider, ok := s.registry.Get(providerKey); ok {
		if _, pluginConfig := provider.(interface{ usesHostPluginConfig() }); pluginConfig {
			return ServerConfig{}, nil
		}
	}
	if provider, ok := s.registry.Get(providerKey); ok && authMethodOf(provider) == AuthMethodAPIKey {
		// API-key providers carry their credential on the connection itself
		// and don't consult server settings. Return a zero config so sync
		// callers that pass cfg through to provider methods keep working.
		return ServerConfig{}, nil
	}

	clientID, err := s.repo.GetServerSetting(ctx, "watchsync."+providerKey+".client_id")
	if err != nil {
		return ServerConfig{}, err
	}
	clientSecret, err := s.repo.GetServerSetting(ctx, "watchsync."+providerKey+".client_secret")
	if err != nil {
		return ServerConfig{}, err
	}

	cfg := ServerConfig{ClientID: clientID, ClientSecret: clientSecret}
	if !cfg.Configured() {
		return ServerConfig{}, fmt.Errorf("%s credentials are not configured", providerKey)
	}
	return cfg, nil
}
