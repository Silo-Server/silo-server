package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type HistoryImportHandler struct {
	service *historyimport.Service
	// importProviders lists the installed watch providers that can import
	// history, for the onboarding offer (SetImportProviders).
	importProviders func() []string
}

func NewHistoryImportHandler(service *historyimport.Service) *HistoryImportHandler {
	return &HistoryImportHandler{service: service}
}

func (h *HistoryImportHandler) Service() *historyimport.Service { return h.service }

// ListImportSources is the seam v1 GET /history-imports/sources and v2
// listHistoryImportSources share: the enabled sources a user may import from.
func (h *HistoryImportHandler) ListImportSources(ctx context.Context) ([]historyimport.Source, error) {
	return h.service.ListUserSources(ctx)
}

// AdmitPersonalProfile is the seam the personal import operations that act
// for the account (source listing, plex.tv and Emby Connect sign-in) call with
// the acting profile: a child profile is refused with the policy's 403.
func (h *HistoryImportHandler) AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error {
	if err := h.service.AdmitPersonalProfile(ctx, userID, profileID); err != nil {
		return historyImportAPIError(err)
	}
	return nil
}

// PersonalPolicy is the seam behind getHistoryImportPolicy: the server-wide
// personal import policy.
func (h *HistoryImportHandler) PersonalPolicy(ctx context.Context) (historyimport.PersonalPolicy, error) {
	return h.service.PersonalPolicy(ctx)
}

// LoginEmbyConnect is the seam behind POST /history-imports/emby-connect/login:
// it exchanges Emby Connect credentials for a connect session. A failure is
// the *APIError v1 answers with.
func (h *HistoryImportHandler) LoginEmbyConnect(ctx context.Context, userID int, input historyimport.LoginConnectInput) (*historyimport.ConnectSessionLoginResult, error) {
	session, err := h.service.LoginConnect(ctx, userID, input)
	if err != nil {
		slog.ErrorContext(ctx, "history import emby connect login failed", "component", "api", "user_id", userID, "error", err)
		return nil, historyImportAPIError(err)
	}
	return session, nil
}

// CreateImportRun is the seam behind POST /history-imports/runs: it validates
// the source, resolves credentials, and atomically enqueues durable intent.
func (h *HistoryImportHandler) CreateImportRun(ctx context.Context, userID int, input historyimport.CreateRunInput) (*historyimport.Run, error) {
	run, err := h.service.CreateRun(ctx, userID, input)
	if err != nil {
		return nil, historyImportAPIError(err)
	}
	return run, nil
}

// ListImportRunsPage is the keyset page v2 listHistoryImportRuns reads:
// runs strictly older than after in (created_at, id) order, and whether
// more follow.
func (h *HistoryImportHandler) ListImportRunsPage(ctx context.Context, userID int, after *historyimport.RunKey, limit int) ([]historyimport.Run, bool, error) {
	return h.service.ListRunsPage(ctx, userID, after, limit)
}

// GetImportRun is the seam behind GET /history-imports/runs/{id}.
func (h *HistoryImportHandler) GetImportRun(ctx context.Context, userID int, runID string) (*historyimport.Run, error) {
	run, err := h.service.GetRun(ctx, userID, runID)
	if err != nil {
		return nil, historyImportAPIError(err)
	}
	return run, nil
}

// historyImportPermissionCheckFailed reports that the profile rule couldn't be
// evaluated, as other profile-permission checks word it.
const historyImportPermissionCheckFailed = "Failed to check profile permissions"

// HistoryImportActor is who is acting on the account's history imports: the
// account, the profile the request acts as, and the check a PIN-locked
// primary profile must pass before it may manage other profiles.
type HistoryImportActor struct {
	UserID        int
	ProfileID     string
	VerifyProfile func(profile *userstore.Profile) error
}

// historyImportsForAnyProfile reports whether actor may import into, and see
// the runs of, every profile on the account: the household manager that
// canManageHouseholdAs names (the primary profile, PIN-verified when it has
// one, whatever the account's role). Every other profile acts only for itself.
func (h *HistoryImportHandler) historyImportsForAnyProfile(ctx context.Context, actor HistoryImportActor) (bool, error) {
	store, err := h.service.UserStore(ctx, actor.UserID)
	if err != nil {
		return false, err
	}
	verify := actor.VerifyProfile
	if verify == nil {
		verify = func(*userstore.Profile) error { return access.ErrProfileUnverified }
	}
	allowed, err := canManageHouseholdAs(ctx, store, actor.ProfileID, verify)
	if errors.Is(err, access.ErrProfileUnverified) {
		return false, nil
	}
	return allowed, err
}

// CreateImportRunAs enforces the profile rule on both APIs: a profile imports
// only into itself unless it may manage the household.
func (h *HistoryImportHandler) CreateImportRunAs(ctx context.Context, actor HistoryImportActor, input historyimport.CreateRunInput) (*historyimport.Run, error) {
	if input.ProfileID != actor.ProfileID || actor.ProfileID == "" {
		anyProfile, err := h.historyImportsForAnyProfile(ctx, actor)
		if err != nil {
			return nil, &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal,
				Message: historyImportPermissionCheckFailed, cause: err}
		}
		if !anyProfile {
			return nil, apiError(http.StatusForbidden, "forbidden",
				"Only the primary profile can import watch history into another profile")
		}
	}
	return h.CreateImportRun(ctx, actor.UserID, input)
}

// ListImportRunsPageAs is the profile-aware listing shared by both APIs: a
// profile that may not manage the household sees only runs that write into itself.
func (h *HistoryImportHandler) ListImportRunsPageAs(ctx context.Context, actor HistoryImportActor, after *historyimport.RunKey, limit int) ([]historyimport.Run, bool, error) {
	anyProfile, err := h.historyImportsForAnyProfile(ctx, actor)
	if err != nil {
		return nil, false, err
	}
	if anyProfile {
		return h.service.ListRunsPage(ctx, actor.UserID, after, limit)
	}
	if actor.ProfileID == "" {
		return nil, false, nil
	}
	return h.service.ListRunsPageForProfile(ctx, actor.UserID, actor.ProfileID, after, limit)
}

// GetImportRunAs enforces profile access on both APIs: another profile's run
// is reported as not found, as another account's run is.
func (h *HistoryImportHandler) GetImportRunAs(ctx context.Context, actor HistoryImportActor, runID string) (*historyimport.Run, error) {
	run, err := h.GetImportRun(ctx, actor.UserID, runID)
	if err != nil {
		return nil, err
	}
	if run.ProfileID == actor.ProfileID && actor.ProfileID != "" {
		return run, nil
	}
	anyProfile, err := h.historyImportsForAnyProfile(ctx, actor)
	if err != nil {
		return nil, &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal,
			Message: historyImportPermissionCheckFailed, cause: err}
	}
	if !anyProfile {
		return nil, historyImportAPIError(historyimport.ErrRunNotFound)
	}
	return run, nil
}

// CreatePlexPin is the seam behind POST /history-imports/plex/auth/pin.
func (h *HistoryImportHandler) CreatePlexPin(ctx context.Context, userID int) (*historyimport.PlexPinResponse, error) {
	pin, err := h.service.CreatePlexPin(ctx, userID)
	if err != nil {
		slog.ErrorContext(ctx, "history import plex pin creation failed", "component", "api", "user_id", userID, "error", err)
		return nil, historyImportAPIError(err)
	}
	return pin, nil
}

// CheckPlexPin is the seam behind POST /history-imports/plex/auth/check.
func (h *HistoryImportHandler) CheckPlexPin(ctx context.Context, userID int, sessionID string) (*historyimport.PlexCheckResponse, error) {
	result, err := h.service.CheckPlexPin(ctx, userID, sessionID)
	if err != nil {
		return nil, historyImportAPIError(err)
	}
	return result, nil
}

// historyImportAPIError maps a history import failure onto the v1 decision
// (status, code, message). Upstream statuses carry the historyimport
// upstream-error code so the v2 listener can tell a rejected source
// credential from a Silo authentication failure.
func historyImportAPIError(err error) *APIError {
	if message, refused := historyimport.ServerAddressMessage(err); refused {
		return &APIError{Status: http.StatusBadRequest, Code: policyErrorBadRequest, Message: message, cause: err}
	}
	if message, refused := historyimport.PersonalPolicyMessage(err); refused {
		return &APIError{Status: http.StatusForbidden, Code: "forbidden", Message: message, cause: err}
	}
	switch {
	case errors.Is(err, historyimport.ErrProfileRequired):
		return &APIError{Status: http.StatusBadRequest, Code: policyErrorBadRequest, Message: historyimport.ErrProfileRequired.Error(), cause: err}
	case errors.Is(err, historyimport.ErrPersonalAdmissionUncertain):
		return &APIError{Status: http.StatusServiceUnavailable, Code: "dependency_unavailable", Message: historyimport.ErrPersonalAdmissionUncertain.Error(), cause: err}
	case errors.Is(err, historyimport.ErrPersonalCredentialsUnavailable), errors.Is(err, historyimport.ErrPersonalPolicyUnavailable):
		return &APIError{Status: http.StatusServiceUnavailable, Code: "dependency_unavailable", Message: "Personal imports are unavailable. No import was accepted.", cause: err}
	case errors.Is(err, historyimport.ErrPersonalSessionChanged), errors.Is(err, historyimport.ErrRunConfigurationChanged), errors.Is(err, historyimport.ErrSourceDisabled):
		return &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: "The import source or login session changed. Review the configuration and authenticate again.", cause: err}

	case errors.Is(err, historyimport.ErrSourceNotFound),
		errors.Is(err, historyimport.ErrRunNotFound),
		errors.Is(err, historyimport.ErrProfileNotFound),
		errors.Is(err, historyimport.ErrConnectSessionNotFound),
		errors.Is(err, historyimport.ErrPlexSessionNotFound),
		errors.Is(err, historyimport.ErrMappingNotFound):
		return &APIError{Status: http.StatusNotFound, Code: policyErrorNotFound, Message: err.Error(), cause: err}
	case errors.Is(err, historyimport.ErrInvalidInput):
		return &APIError{Status: http.StatusBadRequest, Code: policyErrorBadRequest, Message: err.Error(), cause: err}
	case errors.Is(err, historyimport.ErrUnexpectedSourceResponse):
		return &APIError{Status: http.StatusServiceUnavailable, Code: "dependency_unavailable", Message: historyimport.UnexpectedSourceResponseMessage, cause: err}
	case errors.Is(err, historyimport.ErrConnectSessionExpired),
		errors.Is(err, historyimport.ErrConnectSessionUsed),
		errors.Is(err, historyimport.ErrPlexSessionExpired),
		errors.Is(err, historyimport.ErrPlexSessionUsed),
		errors.Is(err, historyimport.ErrNoAdminToken):
		return &APIError{Status: http.StatusBadRequest, Code: policyErrorBadRequest, Message: err.Error(), cause: err}
	case errors.Is(err, historyimport.ErrActiveRunExists),
		errors.Is(err, historyimport.ErrPersonalRunActive),
		errors.Is(err, historyimport.ErrMappingDuplicate):
		return &APIError{Status: http.StatusConflict, Code: policyErrorConflict, Message: err.Error(), cause: err}
	default:
		if status := historyimport.UpstreamHTTPStatus(err); status > 0 {
			return HistoryImportUpstreamAPIError(status)
		}
		slog.Error("history import: unhandled error", "error", err)
		return &APIError{Status: http.StatusInternalServerError, Code: policyErrorInternal, Message: "History import request failed", cause: err}
	}
}

// ErrHistoryImportUpstream is the cause of an *APIError that reports the
// source server's answer rather than Silo's: errors.Is distinguishes it from
// a Silo authentication problem on the same status.
var errHistoryImportUpstream = errors.New("history import: upstream server error")

// IsHistoryImportUpstreamError reports whether err wraps a source server
// failure.
func IsHistoryImportUpstreamError(err error) bool { return errors.Is(err, errHistoryImportUpstream) }

// HistoryImportUpstreamAPIError is the *APIError a source server answering
// with status produces; tests of the v2 mapping build it without a client.
func HistoryImportUpstreamAPIError(status int) *APIError {
	httpStatus, code, message := historyImportUpstreamError(status)
	return &APIError{Status: httpStatus, Code: code, Message: message, cause: errHistoryImportUpstream}
}

func historyImportUpstreamError(status int) (int, string, string) {
	switch {
	case status == http.StatusUnauthorized:
		return http.StatusUnauthorized, "unauthorized", "Couldn't connect to that server. Check the URL, username, and password and try again."
	case status >= 400 && status < 500:
		return http.StatusBadRequest, "bad_request", "Couldn't start the import with those server settings."
	default:
		return http.StatusBadGateway, "bad_gateway", "The source server couldn't complete the import right now. Please try again."
	}
}
