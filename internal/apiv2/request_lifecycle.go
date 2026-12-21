package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/jackc/pgx/v5"
)

const opCancelRequest = "cancelRequest"
const opGetWatchProviderConnection = "getWatchProviderConnection"
const opGetWatchProviderSettings = "getWatchProviderSettings"
const opUpdateWatchProviderConnection = "updateWatchProviderConnection"

// RequestLifecycleService preserves the domain's viewer checks for cancellation.
type RequestLifecycleService interface {
	Cancel(context.Context, mediarequests.Viewer, string, string) (*mediarequests.Request, error)
	RemoveFailed(context.Context, mediarequests.Viewer, string) error
	GetFeatureStatus(context.Context, mediarequests.Viewer) (mediarequests.FeatureStatus, error)
	RequestCapabilityAllowed(context.Context, mediarequests.Viewer) (bool, error)
}

type WatchProviderService = handlers.WatchProviderService

type RequestCancelInput struct {
	ID   ID `path:"id"`
	Body struct {
		Reason string `json:"reason,omitempty" maxLength:"2000"`
	}
}
type RequestRemoveInput struct {
	ID ID `path:"id"`
}
type FeatureStatus struct {
	RequestSelectionsSupported bool `json:"request_selections_supported,omitempty" doc:"Use listRequestOptions to find additional versions and manage active selections independently on a title."`
	RequestVersionsSupported   bool `json:"request_versions_supported,omitempty" doc:"List the versions available to this viewer for a title through listRequestOptions."`
	RequestResultsSupported    bool `json:"request_results_supported,omitempty" doc:"Read result_offers through listRequestOptions and send result_intent on createRequest."`
	RequestOptionsSupported    bool `json:"request_options_supported,omitempty" doc:"Whether this viewer can load request settings. Look up choices only for the selected title."`
	Capability
	RequestsEnabled            bool `json:"requests_enabled"`
	RatingRestrictionsEnforced bool `json:"rating_restrictions_enforced"`
	// FollowSupported advertises PUT/DELETE /requests/follows/{media_type}/{tmdb_id}
	// and the following flag on request state.
	FollowSupported bool `json:"follow_supported"`
	// SeasonRequestsSupported advertises seasons on createRequest, the season
	// list on series detail, and season progress on requests.
	SeasonRequestsSupported bool `json:"season_requests_supported"`
	// MissingSeasonsRequestable reports whether a series already in the
	// library can be requested for its missing seasons.
	MissingSeasonsRequestable bool `json:"missing_seasons_requestable" doc:"Whether a series already in the library can be requested for the seasons it is missing. False while a download server that takes series uses a request plugin that cannot fetch individual seasons, so such a series stays already_available."`
	// DownloadProgressSupported advertises download on requests, their
	// targets, and the title detail's request state.
	DownloadProgressSupported bool `json:"download_progress_supported" doc:"Whether the server reports download progress (download on requests, their targets, the title detail's request state, and watchlist titles). Whether a given request has any depends on its download server's request plugin."`
	// WatchlistTitlesSupported advertises the /watchlist/titles operations
	// and in_watchlist on discovery results and title detail. It follows
	// RequestsEnabled because the operations answer 409 capability_disabled
	// while requests are off.
	WatchlistTitlesSupported bool `json:"watchlist_titles_supported" doc:"Whether the server keeps watchlist entries for titles the library doesn't have: the /watchlist/titles operations, and in_watchlist on discovery results and the title detail. False while requests are disabled, when those operations answer 409 capability_disabled, and for a profile blocked from requests, when they answer 403; the entries are kept."`
	// WatchlistRequests is the effective watchlist-requests setting for the
	// viewer.
	WatchlistRequests bool `json:"watchlist_requests" doc:"Whether adding a title the library doesn't have to the watchlist also requests it (or follows its request) for this viewer: requests and watchlist requests are on for the server, the profile has not opted out, and the viewer may request."`
	// DiscoverRowsSupported advertises the admin-defined Discover layout.
	DiscoverRowsSupported bool `json:"discover_rows_supported" doc:"Whether the Discover page follows an admin-defined layout: listDiscoverSections may hold rows beyond the six built-in ones, in any order, and lists every row in row_order; getDiscoverRow pages any title row."`
	// RemoveFailedSupported advertises DELETE /requests/{id}.
	RemoveFailedSupported bool `json:"remove_failed_supported" doc:"Whether removeFailedRequest is available: a requester can delete their own failed request that delivered nothing."`
}
type RequestFeatureStatusOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         FeatureStatus
}
type WatchProviderInput struct {
	Provider string `path:"provider" minLength:"1" maxLength:"255"`
}
type WatchProviderUpdateInput struct {
	WatchProviderInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        watchsync.ConnectionUpdate
}
type WatchProviderPollInput struct {
	WatchProviderInput
	Body struct {
		AuthSessionID string `json:"auth_session_id" format:"uuid"`
	}
}
type WatchProviderAPIKeyInput struct {
	WatchProviderInput
	Body struct {
		APIKey           string                           `json:"api_key" minLength:"1" maxLength:"8192"`
		ConnectionConfig watchsync.ConnectionConfigValues `json:"connection_config,omitempty"`
	}
}
type WatchProviderRunsInput struct {
	WatchProviderInput
	Limit int `query:"limit" default:"10" minimum:"1" maximum:"50" doc:"Maximum recent runs; this bounded activity window does not expose continuation."`
}
type WatchProviderCollectionOutput struct {
	Body Collection[WatchProviderSummary]
}
type WatchProviderConnectionOutput struct {
	Body WatchProviderConnection
}
type WatchProviderSettingsOutput struct {
	ETag string `header:"ETag"`
	Body WatchProviderSettings
}

// WatchProviderSettings contains only connection preferences. Provider
// metadata and runtime capability/configuration state have no place in this
// representation. Its strong validator is the connection row version plus the
// resolved connection_settings, which also depend on the provider's declared
// settings and defaults (see watchConnectionTag).
type WatchProviderSettings struct {
	ImportWatchedEnabled         bool           `json:"import_watched_enabled"`
	ImportProgressEnabled        bool           `json:"import_progress_enabled"`
	ExportWatchedEnabled         bool           `json:"export_watched_enabled"`
	ExportUnwatchedEnabled       bool           `json:"export_unwatched_enabled" doc:"Has no effect: mark unwatched keeps watch history, so Silo sends providers no history removals."`
	ImportFavoritesEnabled       bool           `json:"import_favorites_enabled"`
	ExportFavoritesEnabled       bool           `json:"export_favorites_enabled"`
	SyncFavoriteRemovalsEnabled  bool           `json:"sync_favorite_removals_enabled"`
	ImportWatchlistEnabled       bool           `json:"import_watchlist_enabled"`
	ExportWatchlistEnabled       bool           `json:"export_watchlist_enabled"`
	SyncWatchlistRemovalsEnabled bool           `json:"sync_watchlist_removals_enabled"`
	SyncWatchlistOrderEnabled    bool           `json:"sync_watchlist_order_enabled"`
	ScrobbleEnabled              bool           `json:"scrobble_enabled"`
	ImportRatingsEnabled         bool           `json:"import_ratings_enabled" doc:"Import the provider's movie and series ratings, 1 to 10, unchanged."`
	ExportRatingsEnabled         bool           `json:"export_ratings_enabled" doc:"Send the profile's ratings, 1 to 10, to the provider unchanged and clear removed ones."`
	SyncDroppedEnabled           bool           `json:"sync_dropped_enabled" doc:"Sync dropped shows both ways: dismissing a show, or one of its episodes, from Home drops the show on the provider, shows dropped on the provider are hidden from Continue Watching and the profile-wide Next Up (a single series' Next Up still lists them), and watching a dropped show again undrops it on both sides."`
	ConnectionSettings           map[string]any `json:"connection_settings" doc:"The value of every setting in the provider's connection_settings, keyed by setting key: true or false for a boolean setting. A setting the profile has not changed has its default. Empty when the provider declares none."`
}

func watchProviderSettingsOf(status watchsync.ConnectionStatus) WatchProviderSettings {
	return WatchProviderSettings{
		ImportWatchedEnabled:         status.ImportWatchedEnabled,
		ImportProgressEnabled:        status.ImportProgressEnabled,
		ExportWatchedEnabled:         status.ExportWatchedEnabled,
		ExportUnwatchedEnabled:       status.ExportUnwatchedEnabled,
		ImportFavoritesEnabled:       status.ImportFavoritesEnabled,
		ExportFavoritesEnabled:       status.ExportFavoritesEnabled,
		SyncFavoriteRemovalsEnabled:  status.SyncFavoriteRemovalsEnabled,
		ImportWatchlistEnabled:       status.ImportWatchlistEnabled,
		ExportWatchlistEnabled:       status.ExportWatchlistEnabled,
		SyncWatchlistRemovalsEnabled: status.SyncWatchlistRemovalsEnabled,
		SyncWatchlistOrderEnabled:    status.SyncWatchlistOrderEnabled,
		ScrobbleEnabled:              status.ScrobbleEnabled,
		ImportRatingsEnabled:         status.ImportRatingsEnabled,
		ExportRatingsEnabled:         status.ExportRatingsEnabled,
		SyncDroppedEnabled:           status.SyncDroppedEnabled,
		ConnectionSettings:           watchProviderSettingValuesOf(status.ConnectionSettingValues),
	}
}

func watchProviderSettingValuesOf(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	return values
}

type guardedWatchProviderService interface {
	UpdateConnectionConditional(context.Context, int, string, string, watchsync.ConnectionVersion, watchsync.ConnectionUpdate) (watchsync.ConnectionStatus, error)
}

// watchConnectionTag is the strong validator of WatchProviderSettings. The
// connection row version covers the stored preferences; connection_settings
// also reflects the provider's declared keys and defaults, which a plugin
// upgrade can change without touching the row, so the resolved values are
// part of the scope.
func watchConnectionTag(userID int, profileID, provider string, status watchsync.ConnectionStatus) EntityTag {
	scope := "watch-provider-settings/" + strconv.Itoa(userID) + "/" + profileID + "/" + provider
	if len(status.ConnectionSettingValues) > 0 {
		// json.Marshal sorts map keys, so equal values encode identically.
		if encoded, err := json.Marshal(status.ConnectionSettingValues); err == nil {
			scope += "/connection-settings/" + string(encoded)
		}
	}
	return RenderETag(scope, status.Version.ID, status.Version.UpdatedAt.UnixMicro())
}

type WatchProviderRunsOutput struct {
	Body Collection[WatchProviderSyncRun]
}
type WatchProviderSyncOutput struct {
	Body struct {
		Run               WatchProviderSyncRun `json:"run"`
		RetryAfterSeconds int                  `json:"retry_after_seconds"`
	}
}

// Device codes and access tokens are deliberately excluded from this projection.
type WatchProviderDeviceAuth struct {
	ID              ID      `json:"id"`
	Provider        string  `json:"provider"`
	UserCode        string  `json:"user_code"`
	VerificationURL string  `json:"verification_url" format:"uri-reference"`
	IntervalSeconds int     `json:"interval_seconds"`
	ExpiresAt       Instant `json:"expires_at"`
}
type WatchProviderDeviceAuthOutput struct{ Body WatchProviderDeviceAuth }

func registerRequestLifecycle(reg *Registry, requests RequestLifecycleService, providers WatchProviderService) {
	op := func(method, path, id, summary string) Operation {
		o := Operation{Operation: humaOp(method, Prefix+path, id, requestsTag, summary), Class: ClassProfileScoped, ServiceBacked: true}
		o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests}
		if method != http.MethodGet {
			o.DemoRestricted = true
			o.RetrySafety = RetrySafetyNonRetryable
		}
		return o
	}
	selections, _ := requests.(selectionService)
	registerRequestSelections(reg, selections)
	Register(reg, withOrigins(op(http.MethodGet, "/requests/status", "getRequestStatus", "Get request capabilities for the current viewer."), grantedRequests), func(ctx context.Context, _ *CapabilityInput) (*RequestFeatureStatusOutput, error) {
		if requests == nil {
			return &RequestFeatureStatusOutput{Body: FeatureStatus{Capability: Capability{State: StateNotConfigured}}}, nil
		}
		viewer, p := lifecycleViewer(ctx)
		if p != nil {
			return nil, p
		}
		status, err := requests.GetFeatureStatus(ctx, viewer)
		if err != nil {
			return nil, requestProblem(err)
		}
		allowed := false
		if status.RequestsEnabled {
			allowed, err = requests.RequestCapabilityAllowed(ctx, viewer)
			if err != nil {
				return nil, requestProblem(err)
			}
		}
		return &RequestFeatureStatusOutput{Body: FeatureStatus{
			Capability:                 Capability{State: enabledCapabilityState(status.RequestsEnabled), Allowed: &allowed},
			RequestsEnabled:            status.RequestsEnabled,
			RatingRestrictionsEnforced: status.RatingRestrictionsEnforced,
			FollowSupported:            reg.memberPermitted(ctx, "getRequestStatus follow_supported"),
			SeasonRequestsSupported:    true,
			MissingSeasonsRequestable:  status.MissingSeasonsRequestable,
			DownloadProgressSupported:  true,
			DiscoverRowsSupported:      true,
			RemoveFailedSupported:      reg.memberPermitted(ctx, "getRequestStatus remove_failed_supported"),
			RequestOptionsSupported:    allowed && reg.memberPermitted(ctx, "getRequestStatus request_options_supported") && requestOptionsSupported(ctx, requests),
			RequestVersionsSupported:   allowed && reg.memberPermitted(ctx, "getRequestStatus request_versions_supported") && requestVersionsSupported(ctx, requests, viewer),
			RequestResultsSupported:    allowed && reg.memberPermitted(ctx, "getRequestStatus request_results_supported") && requestResultsSupported(ctx, requests, viewer),
			RequestSelectionsSupported: allowed && !scopedAPIKey(ctx) && selections != nil && reg.memberPermitted(ctx, "getRequestStatus request_selections_supported"),
			WatchlistTitlesSupported:   status.RequestsEnabled && !status.ProfileRequestsBlocked && reg.deps.WatchlistTitles != nil && reg.deps.WatchlistRequests != nil,
			WatchlistRequests:          status.WatchlistRequests && allowed && viewer.GrantedAppKeyID == "",
		}}, nil
	})
	Register(reg, withOrigins(op(http.MethodPost, "/requests/{id}/cancel", opCancelRequest, "Cancel an accessible request."), grantedOwnRequest), func(ctx context.Context, in *RequestCancelInput) (*MediaRequestOutput, error) {
		if requests == nil {
			return nil, unavailable("requests")
		}
		viewer, p := lifecycleViewer(ctx)
		if p != nil {
			return nil, p
		}
		result, err := requests.Cancel(ctx, viewer, string(in.ID), in.Body.Reason)
		if err != nil {
			return nil, requestProblem(err)
		}
		return &MediaRequestOutput{Body: mediaRequestOf(ctx, result, viewer)}, nil
	})
	remove := op(http.MethodDelete, "/requests/{id}", "removeFailedRequest", "Delete an accessible failed request that delivered nothing. Answers 409 when the request is no longer failed (an admin retried it, or the library completed it) or delivered a copy before failing.")
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, withOrigins(remove, grantedRefusedRequestFlow), func(ctx context.Context, in *RequestRemoveInput) (*struct{}, error) {
		if requests == nil {
			return nil, unavailable("requests")
		}
		viewer, p := lifecycleViewer(ctx)
		if p != nil {
			return nil, p
		}
		if err := requests.RemoveFailed(ctx, viewer, string(in.ID)); err != nil {
			return nil, requestProblem(err)
		}
		return nil, nil
	})
	scope := func(ctx context.Context) (int, string, error) {
		if providers == nil {
			return 0, "", unavailable("watch providers")
		}
		return claimsFrom(ctx).UserID, profileFrom(ctx), nil
	}
	Register(reg, withOrigins(op(http.MethodGet, "/watch-providers", "listWatchProviders", "List watch providers and their capabilities."), grantedRefusedExternalReads), func(ctx context.Context, _ *struct{}) (*WatchProviderCollectionOutput, error) {
		if _, _, err := scope(ctx); err != nil {
			return nil, err
		}
		out := &WatchProviderCollectionOutput{}
		out.Body.Items = []WatchProviderSummary{}
		for _, row := range providers.ListProviders() {
			schemas, err := adminPluginConfigSchemasOf(row.ConnectionConfigSchema)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Body.Items = append(out.Body.Items, WatchProviderSummary{Key: row.Key, DisplayName: row.DisplayName, Capabilities: watchProviderCapabilitiesOf(row.Capabilities), ConnectionConfigSchema: schemas, ConnectionSettings: watchProviderConnectionSettingsOf(row.ConnectionSettings)})
		}
		return out, nil
	})
	connection := func(ctx context.Context, u int, p, key string) (*WatchProviderConnectionOutput, error) {
		s, err := providers.GetConnectionStatus(ctx, u, p, key)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		body, err := watchProviderConnectionOf(s)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return &WatchProviderConnectionOutput{Body: body}, nil
	}
	Register(reg, withOrigins(op(http.MethodGet, "/watch-providers/{provider}/connection", opGetWatchProviderConnection, "Get the active profile's connection."), grantedRefusedExternalReads), func(ctx context.Context, in *WatchProviderInput) (*WatchProviderConnectionOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		return connection(ctx, u, p, in.Provider)
	})
	Register(reg, withOrigins(op(http.MethodGet, "/watch-providers/{provider}/connection/settings", opGetWatchProviderSettings, "Read persisted watch-provider preferences and their update validator."), grantedRefusedExternalReads), func(ctx context.Context, in *WatchProviderInput) (*WatchProviderSettingsOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		current, err := providers.GetConnectionStatus(ctx, u, p, in.Provider)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		if current.Version.ID == "" {
			return nil, watchProviderProblem(watchsync.ErrConnectionNotFound)
		}
		return &WatchProviderSettingsOutput{ETag: watchConnectionTag(u, p, in.Provider, current).String(), Body: watchProviderSettingsOf(current)}, nil
	})
	update := op(http.MethodPatch, "/watch-providers/{provider}/connection", opUpdateWatchProviderConnection, "Update watch-provider synchronization preferences.")
	update.Guarded = true
	Register(reg, withOrigins(update, grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderUpdateInput) (*WatchProviderSettingsOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		current, err := providers.GetConnectionStatus(ctx, u, p, in.Provider)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		if current.Version.ID == "" {
			return nil, watchProviderProblem(watchsync.ErrConnectionNotFound)
		}
		if problem := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, watchConnectionTag(u, p, in.Provider, current)); problem != nil {
			return nil, problem
		}
		writer, ok := providers.(guardedWatchProviderService)
		if !ok {
			return nil, unavailable("guarded watch-provider settings")
		}
		saved, err := writer.UpdateConnectionConditional(ctx, u, p, in.Provider, current.Version, in.Body)
		if errors.Is(err, watchsync.ErrStaleConnection) {
			latest, readErr := providers.GetConnectionStatus(ctx, u, p, in.Provider)
			if readErr != nil {
				return nil, watchProviderProblem(readErr)
			}
			if latest.Version.ID == "" {
				return nil, watchProviderProblem(watchsync.ErrConnectionNotFound)
			}
			return nil, StaleVersionProblem(watchConnectionTag(u, p, in.Provider, latest))
		}
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		return &WatchProviderSettingsOutput{ETag: watchConnectionTag(u, p, in.Provider, saved).String(), Body: watchProviderSettingsOf(saved)}, nil
	})

	del := op(http.MethodDelete, "/watch-providers/{provider}/connection", "deleteWatchProviderConnection", "Disconnect the active profile from a watch provider.")
	del.DefaultStatus = http.StatusNoContent
	Register(reg, withOrigins(del, grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderInput) (*struct{}, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		if err = providers.DeleteConnection(ctx, u, p, in.Provider); err != nil {
			return nil, watchProviderProblem(err)
		}
		return nil, nil
	})
	Register(reg, withOrigins(op(http.MethodPost, "/watch-providers/{provider}/auth/device-code", "startWatchProviderDeviceAuth", "Start device authorization with a watch provider."), grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderInput) (*WatchProviderDeviceAuthOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		s, err := providers.StartDeviceAuth(ctx, u, p, in.Provider)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		return &WatchProviderDeviceAuthOutput{Body: WatchProviderDeviceAuth{ID(s.ID), s.Provider, s.UserCode, s.VerificationURL, s.IntervalSeconds, NewInstant(s.ExpiresAt)}}, nil
	})
	poll := op(http.MethodPost, "/watch-providers/{provider}/auth/poll", "pollWatchProviderDeviceAuth", "Poll device authorization. Concurrent polls are not durably coalesced.")
	poll.Description = "Refusals, by problem type: 409 conflict (the person has not approved the code yet); 410 device_login_expired (the code expired, or was already used and the connection no longer exists); 403 not_permitted (the person declined it on the provider's site). Polling a session that already completed answers the connection again, so retrying after a lost answer is safe."
	poll.Errors = append(poll.Errors, http.StatusGone)
	Register(reg, withOrigins(poll, grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderPollInput) (*WatchProviderConnectionOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		if _, err = providers.PollDeviceAuth(ctx, u, p, in.Provider, in.Body.AuthSessionID); err != nil {
			if errors.Is(err, watchsync.ErrAuthSessionCompleted) {
				// A retry after a lost success answer: report the connection
				// that poll created rather than fail.
				out, connErr := connection(ctx, u, p, in.Provider)
				if connErr != nil {
					return nil, connErr
				}
				if out.Body.Connected {
					return out, nil
				}
			}
			return nil, watchProviderProblem(err)
		}
		return connection(ctx, u, p, in.Provider)
	})
	Register(reg, withOrigins(op(http.MethodPost, "/watch-providers/{provider}/auth/api-key", "connectWatchProviderAPIKey", "Connect a watch provider with a supplied API key."), grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderAPIKeyInput) (*WatchProviderConnectionOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		if _, err = providers.ConnectAPIKeyWithConfig(ctx, u, p, in.Provider, in.Body.APIKey, in.Body.ConnectionConfig); err != nil {
			return nil, watchProviderProblem(err)
		}
		return connection(ctx, u, p, in.Provider)
	})
	sync := op(http.MethodPost, "/watch-providers/{provider}/sync", "triggerWatchProviderSync", "Request a manual sync, subject to the provider cooldown.")
	sync.DefaultStatus = http.StatusAccepted
	Register(reg, withOrigins(sync, grantedRefusedLeaves), func(ctx context.Context, in *WatchProviderInput) (*WatchProviderSyncOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		result, err := providers.RequestManualSync(ctx, u, p, in.Provider)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		out := &WatchProviderSyncOutput{}
		out.Body.Run = watchProviderSyncRunOf(result.Run)
		out.Body.RetryAfterSeconds = result.RetryAfterSeconds
		return out, nil
	})
	Register(reg, withOrigins(op(http.MethodGet, "/watch-providers/{provider}/sync-runs", "listWatchProviderSyncRuns", "List a bounded window of the profile's recent sync runs."), grantedRefusedExternalReads), func(ctx context.Context, in *WatchProviderRunsInput) (*WatchProviderRunsOutput, error) {
		u, p, err := scope(ctx)
		if err != nil {
			return nil, err
		}
		runs, err := providers.ListSyncRuns(ctx, u, p, in.Provider, in.Limit)
		if err != nil {
			return nil, watchProviderProblem(err)
		}
		out := &WatchProviderRunsOutput{}
		out.Body.Items = make([]WatchProviderSyncRun, 0, len(runs))
		for _, run := range runs {
			out.Body.Items = append(out.Body.Items, watchProviderSyncRunOf(run))
		}
		return out, nil
	})
}

// lifecycleViewer is the request service's viewer for the current profile.
// Admin reach over other accounts' requests follows the acting profile
// (apimw.ActingAdmin), not the account role.
func lifecycleViewer(ctx context.Context) (mediarequests.Viewer, *Problem) {
	isAdmin, err := apimw.ActingAdmin(ctx)
	if err != nil {
		return mediarequests.Viewer{}, serviceProblem(err)
	}
	claims := claimsFrom(ctx)
	viewer := mediarequests.Viewer{UserID: claims.UserID, ProfileID: strings.TrimSpace(profileFrom(ctx)), IsAdmin: isAdmin}
	if claims.IsGrantedApp() {
		if claims.GrantedAppKeyID == "" {
			return mediarequests.Viewer{}, NewProblem(TypePermissionDenied, handlers.SessionNotAllowedDetail)
		}
		viewer.GrantedAppKeyID, viewer.GrantedAppName = claims.GrantedAppKeyID, claims.GrantedAppName
	}
	return viewer, nil
}
func watchProviderProblem(err error) *Problem {
	if errors.Is(err, watchsync.ErrSettingsCleanupUnavailable) {
		return NewProblem(TypeDependencyUnavailable, "Watchlist ordering could not be cleared; settings were not changed.").WithRetryAfter(5)
	}

	if _, ok := errors.AsType[watchsync.UnknownProviderError](err); ok {
		return NewProblem(TypeNotFound, "Watch provider not found.")
	}
	if invalid, ok := errors.AsType[watchsync.InvalidConnectionSettingError](err); ok {
		return NewProblem(TypeValidationFailed, fmt.Sprintf("Connection setting %q %s.", invalid.Key, invalid.Reason))
	}
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, watchsync.ErrConnectionNotFound) || errors.Is(err, watchsync.ErrAuthSessionMismatch) {
		return NewProblem(TypeNotFound, "Watch-provider connection or authorization session not found.")
	}
	// Each device-authorization outcome has its own type, so a client can
	// say what to do next in the viewer's language.
	if watchsync.IsDeviceAuthPending(err) {
		return NewProblem(TypeConflict, "Authorization isn't finished yet. Approve the code on the watch provider's site, then try again.")
	}
	if errors.Is(err, watchsync.ErrAuthSessionExpired) {
		return NewProblem(TypeDeviceLoginExpired, "The authorization code expired. Start connecting again.")
	}
	if errors.Is(err, watchsync.ErrAuthSessionCompleted) {
		return NewProblem(TypeDeviceLoginExpired, "This authorization code was already used. Start connecting again.")
	}
	if errors.Is(err, watchsync.ErrDeviceAuthDenied) {
		return NewProblem(TypeNotPermitted, "The authorization was declined on the watch provider's site.")
	}
	if _, ok := errors.AsType[watchsync.ProviderCapabilityError](err); ok {
		return NewProblem(TypeCapabilityUnsupported, "The watch provider does not support this operation.")
	}
	if cooldown, ok := errors.AsType[watchsync.SyncCooldownError](err); ok {
		p := NewProblem(TypeRateLimited, "Watch provider sync recently ran. Try again later.")
		return p.WithHeader("Retry-After", strconv.Itoa(max(1, cooldown.RetryAfterSeconds)))
	}
	if limited, ok := watchsync.AsRateLimited(err); ok {
		// The provider throttled this call (for example Trakt's slow_down answer
		// to a device-code poll); pass its wait on so the client backs off.
		p := NewProblem(TypeRateLimited, "The watch provider is rate limiting requests. Try again later.")
		return p.WithHeader("Retry-After", strconv.Itoa(max(1, int(math.Ceil(limited.RetryAfter.Seconds())))))
	}
	if watchsync.IsInvalidCredentialError(err) {
		return NewProblem(TypeValidationFailed, "The watch provider rejected the supplied credential.")
	}
	if invalid, ok := errors.AsType[watchsync.InvalidConnectionInputError](err); ok {
		return NewProblem(TypeValidationFailed, invalid.Message)
	}
	if watchsync.IsRetryableProviderError(err) {
		return NewProblem(TypeDependencyUnavailable, "The watch provider is temporarily unavailable.")
	}
	return NewProblem(TypeInternalError, "Watch-provider operation failed.")
}

// WatchProviderCapabilities is the v2 projection of a provider's sync
// capabilities. It is separate from watchsync.Capabilities so the frozen v1
// responses, which serialize that type, keep their original fields.
type WatchProviderCapabilities struct {
	ImportWatched   bool `json:"import_watched"`
	ImportProgress  bool `json:"import_progress"`
	ExportWatched   bool `json:"export_watched"`
	ExportUnwatched bool `json:"export_unwatched" doc:"Always false: mark unwatched keeps watch history, so Silo sends providers no history removals."`
	ImportFavorites bool `json:"import_favorites"`
	ExportFavorites bool `json:"export_favorites"`
	RemoveFavorites bool `json:"remove_favorites"`
	ImportWatchlist bool `json:"import_watchlist"`
	ExportWatchlist bool `json:"export_watchlist"`
	RemoveWatchlist bool `json:"remove_watchlist"`
	// ProvidesWatchlistOrder is true when the provider returns its watchlist in a
	// user-configurable order that Silo can mirror locally.
	ProvidesWatchlistOrder bool `json:"provides_watchlist_order"`
	ScrobblePlayback       bool `json:"scrobble_playback"`
	ImportRatings          bool `json:"import_ratings"`
	ExportRatings          bool `json:"export_ratings"`
	SyncDropped            bool `json:"sync_dropped" doc:"The provider can read, drop, and undrop dropped shows."`
}

func watchProviderCapabilitiesOf(c watchsync.Capabilities) WatchProviderCapabilities {
	return WatchProviderCapabilities{
		ImportWatched:          c.ImportWatched,
		ImportProgress:         c.ImportProgress,
		ExportWatched:          c.ExportWatched,
		ExportUnwatched:        c.ExportUnwatched,
		ImportFavorites:        c.ImportFavorites,
		ExportFavorites:        c.ExportFavorites,
		RemoveFavorites:        c.RemoveFavorites,
		ImportWatchlist:        c.ImportWatchlist,
		ExportWatchlist:        c.ExportWatchlist,
		RemoveWatchlist:        c.RemoveWatchlist,
		ProvidesWatchlistOrder: c.ProvidesWatchlistOrder,
		ScrobblePlayback:       c.ScrobblePlayback,
		ImportRatings:          c.ImportRatings,
		ExportRatings:          c.ExportRatings,
		SyncDropped:            c.SyncDropped,
	}
}

type WatchProviderConnection struct {
	Provider                     string                    `json:"provider"`
	DisplayName                  string                    `json:"display_name"`
	Capabilities                 WatchProviderCapabilities `json:"capabilities"`
	AuthMethod                   string                    `json:"auth_method"`
	Connected                    bool                      `json:"connected"`
	ProviderUsername             string                    `json:"provider_username,omitempty"`
	ImportWatchedEnabled         bool                      `json:"import_watched_enabled"`
	ImportProgressEnabled        bool                      `json:"import_progress_enabled"`
	ExportWatchedEnabled         bool                      `json:"export_watched_enabled"`
	ExportUnwatchedEnabled       bool                      `json:"export_unwatched_enabled" doc:"Has no effect: mark unwatched keeps watch history, so Silo sends providers no history removals."`
	ImportFavoritesEnabled       bool                      `json:"import_favorites_enabled"`
	ExportFavoritesEnabled       bool                      `json:"export_favorites_enabled"`
	SyncFavoriteRemovalsEnabled  bool                      `json:"sync_favorite_removals_enabled"`
	ImportWatchlistEnabled       bool                      `json:"import_watchlist_enabled"`
	ExportWatchlistEnabled       bool                      `json:"export_watchlist_enabled"`
	SyncWatchlistRemovalsEnabled bool                      `json:"sync_watchlist_removals_enabled"`
	SyncWatchlistOrderEnabled    bool                      `json:"sync_watchlist_order_enabled"`
	ScrobbleEnabled              bool                      `json:"scrobble_enabled"`
	ImportRatingsEnabled         bool                      `json:"import_ratings_enabled"`
	ExportRatingsEnabled         bool                      `json:"export_ratings_enabled"`
	SyncDroppedEnabled           bool                      `json:"sync_dropped_enabled"`
	CredentialsConfigured        bool                      `json:"credentials_configured"`
	ConnectionConfigSchema       []AdminPluginConfigSchema `json:"connection_config_schema,omitempty"`
	LastInboundSyncAt            *Instant                  `json:"last_inbound_sync_at,omitempty"`
	LastProgressSyncAt           *Instant                  `json:"last_progress_sync_at,omitempty"`
	LastOutboundSyncAt           *Instant                  `json:"last_outbound_sync_at,omitempty"`
	LastFavoritesSyncAt          *Instant                  `json:"last_favorites_sync_at,omitempty"`
	LastWatchlistSyncAt          *Instant                  `json:"last_watchlist_sync_at,omitempty"`
	LastScrobbleErrorAt          *Instant                  `json:"last_scrobble_error_at,omitempty"`
	LastError                    string                    `json:"last_error,omitempty"`
}

func watchProviderConnectionOf(s watchsync.ConnectionStatus) (WatchProviderConnection, error) {
	schemas, err := adminPluginConfigSchemasOf(s.ConnectionConfigSchema)
	if err != nil {
		return WatchProviderConnection{}, err
	}
	return WatchProviderConnection{
		Provider:                     s.Provider,
		DisplayName:                  s.DisplayName,
		Capabilities:                 watchProviderCapabilitiesOf(s.Capabilities),
		AuthMethod:                   s.AuthMethod,
		Connected:                    s.Connected,
		ProviderUsername:             s.ProviderUsername,
		ImportWatchedEnabled:         s.ImportWatchedEnabled,
		ImportProgressEnabled:        s.ImportProgressEnabled,
		ExportWatchedEnabled:         s.ExportWatchedEnabled,
		ExportUnwatchedEnabled:       s.ExportUnwatchedEnabled,
		ImportFavoritesEnabled:       s.ImportFavoritesEnabled,
		ExportFavoritesEnabled:       s.ExportFavoritesEnabled,
		SyncFavoriteRemovalsEnabled:  s.SyncFavoriteRemovalsEnabled,
		ImportWatchlistEnabled:       s.ImportWatchlistEnabled,
		ExportWatchlistEnabled:       s.ExportWatchlistEnabled,
		SyncWatchlistRemovalsEnabled: s.SyncWatchlistRemovalsEnabled,
		SyncWatchlistOrderEnabled:    s.SyncWatchlistOrderEnabled,
		ScrobbleEnabled:              s.ScrobbleEnabled,
		ImportRatingsEnabled:         s.ImportRatingsEnabled,
		ExportRatingsEnabled:         s.ExportRatingsEnabled,
		SyncDroppedEnabled:           s.SyncDroppedEnabled,
		CredentialsConfigured:        s.CredentialsConfigured,
		ConnectionConfigSchema:       schemas,
		LastInboundSyncAt:            instantPtr(s.LastInboundSyncAt),
		LastProgressSyncAt:           instantPtr(s.LastProgressSyncAt),
		LastOutboundSyncAt:           instantPtr(s.LastOutboundSyncAt),
		LastFavoritesSyncAt:          instantPtr(s.LastFavoritesSyncAt),
		LastWatchlistSyncAt:          instantPtr(s.LastWatchlistSyncAt),
		LastScrobbleErrorAt:          instantPtr(s.LastScrobbleErrorAt),
		LastError:                    s.LastError,
	}, nil
}

type WatchProviderSyncRun struct {
	ID                       ID       `json:"id"`
	ConnectionID             ID       `json:"connection_id"`
	Trigger                  string   `json:"trigger"`
	Status                   string   `json:"status"`
	Provider                 string   `json:"provider"`
	InboundWatchedFound      int      `json:"inbound_watched_found"`
	InboundWatchedImported   int      `json:"inbound_watched_imported"`
	InboundProgressFound     int      `json:"inbound_progress_found"`
	InboundProgressImported  int      `json:"inbound_progress_imported"`
	OutboundFound            int      `json:"outbound_found"`
	OutboundSent             int      `json:"outbound_sent"`
	InboundFavoritesFound    int      `json:"inbound_favorites_found"`
	InboundFavoritesImported int      `json:"inbound_favorites_imported"`
	OutboundFavoritesFound   int      `json:"outbound_favorites_found"`
	OutboundFavoritesSent    int      `json:"outbound_favorites_sent"`
	FavoriteRemovalsSent     int      `json:"favorite_removals_sent"`
	InboundWatchlistFound    int      `json:"inbound_watchlist_found"`
	InboundWatchlistImported int      `json:"inbound_watchlist_imported"`
	OutboundWatchlistFound   int      `json:"outbound_watchlist_found"`
	OutboundWatchlistSent    int      `json:"outbound_watchlist_sent"`
	WatchlistRemovalsSent    int      `json:"watchlist_removals_sent"`
	InboundRatingsFound      int      `json:"inbound_ratings_found"`
	InboundRatingsImported   int      `json:"inbound_ratings_imported"`
	OutboundRatingsFound     int      `json:"outbound_ratings_found" doc:"Movie and series ratings the profile holds."`
	OutboundRatingsSent      int      `json:"outbound_ratings_sent" doc:"Ratings set or cleared on the provider."`
	Warning                  string   `json:"warning,omitempty"`
	Error                    string   `json:"error,omitempty"`
	StartedAt                Instant  `json:"started_at"`
	CompletedAt              *Instant `json:"completed_at,omitempty"`
	CreatedAt                Instant  `json:"created_at"`
}

func watchProviderSyncRunOf(s watchsync.SyncRun) WatchProviderSyncRun {
	return WatchProviderSyncRun{
		ID:                       ID(s.ID),
		ConnectionID:             ID(s.ConnectionID),
		Trigger:                  s.Trigger,
		Status:                   s.Status,
		Provider:                 s.Provider,
		InboundWatchedFound:      s.InboundWatchedFound,
		InboundWatchedImported:   s.InboundWatchedImported,
		InboundProgressFound:     s.InboundProgressFound,
		InboundProgressImported:  s.InboundProgressImported,
		OutboundFound:            s.OutboundFound,
		OutboundSent:             s.OutboundSent,
		InboundFavoritesFound:    s.InboundFavoritesFound,
		InboundFavoritesImported: s.InboundFavoritesImported,
		OutboundFavoritesFound:   s.OutboundFavoritesFound,
		OutboundFavoritesSent:    s.OutboundFavoritesSent,
		FavoriteRemovalsSent:     s.FavoriteRemovalsSent,
		InboundWatchlistFound:    s.InboundWatchlistFound,
		InboundWatchlistImported: s.InboundWatchlistImported,
		OutboundWatchlistFound:   s.OutboundWatchlistFound,
		OutboundWatchlistSent:    s.OutboundWatchlistSent,
		WatchlistRemovalsSent:    s.WatchlistRemovalsSent,
		InboundRatingsFound:      s.InboundRatingsFound,
		InboundRatingsImported:   s.InboundRatingsImported,
		OutboundRatingsFound:     s.OutboundRatingsFound,
		OutboundRatingsSent:      s.OutboundRatingsSent,
		Warning:                  s.Warning,
		Error:                    s.Error,
		StartedAt:                NewInstant(s.StartedAt),
		CompletedAt:              instantPtr(s.CompletedAt),
		CreatedAt:                NewInstant(s.CreatedAt),
	}
}

// WatchProviderSummary shares configuration forms with plugin administration.
type WatchProviderSummary struct {
	Key                    string                           `json:"key"`
	DisplayName            string                           `json:"display_name"`
	Capabilities           WatchProviderCapabilities        `json:"capabilities"`
	ConnectionConfigSchema []AdminPluginConfigSchema        `json:"connection_config_schema,omitempty"`
	ConnectionSettings     []WatchProviderConnectionSetting `json:"connection_settings" doc:"Settings a profile can change on its connection at any time, shown with the connection's other sync options. Their values are read and written through the connection's settings. Empty when the provider declares none."`
}

// WatchProviderConnectionSetting is a setting a provider declares for each
// connection, such as whether Simkl logs rewatches.
type WatchProviderConnectionSetting struct {
	Key          string `json:"key" doc:"The setting's key in connection_settings."`
	Label        string `json:"label"`
	Description  string `json:"description,omitempty"`
	Type         string `json:"type" enum:"boolean" doc:"The value type. boolean is a switch whose value is true or false. A client skips a setting whose type it does not know; the server keeps its value."`
	DefaultValue any    `json:"default_value" doc:"The value of a connection that has not changed the setting."`
}

func watchProviderConnectionSettingsOf(settings []watchsync.ConnectionSetting) []WatchProviderConnectionSetting {
	out := make([]WatchProviderConnectionSetting, 0, len(settings))
	for _, setting := range settings {
		out = append(out, WatchProviderConnectionSetting{
			Key:          setting.Key,
			Label:        setting.Label,
			Description:  setting.Description,
			Type:         string(setting.Type),
			DefaultValue: setting.Default,
		})
	}
	return out
}
