package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
)

// The v1 HTTP surface of the settings values API. Each handler parses the
// request, runs the shared core in settings_values_seam.go, and renders the
// core's decision with the same status, code and message v1 always wrote.

type effectiveContextRequest struct {
	ContextID string          `json:"context_id"`
	LibraryID json.RawMessage `json:"library_id,omitempty"`
	SeriesID  string          `json:"series_id,omitempty"`
}

type effectiveContextResponse struct {
	ContextID string                          `json:"context_id"`
	Settings  []effectiveSettingValueResponse `json:"settings"`
}

// effectiveViewer is whose access scope an effective read answers under and
// who is reading. A session read takes the scope from the context: the routes
// are mounted inside RequireViewerAccess, so the resolved access scope is
// already there. An administrator reading another account's profile passes
// that profile's own scope, resolved by the caller, because the context holds
// the administrator's.
type effectiveViewer struct {
	// scope is nil when no access scope applies: no policy constraint, and
	// language suggestions drawn from the whole catalog.
	scope *access.Scope
	// admin marks an administrator reading on the profile's behalf. The read
	// registers no device, and a device-aware key resolved without a device
	// skips the profile_device layer instead of being refused: the
	// administrator asked for the profile with no device, and the operation
	// documents that.
	admin bool
}

// sessionViewer is the signed-in caller reading its own settings.
func sessionViewer(ctx context.Context) effectiveViewer {
	if scope, ok := access.GetScope(ctx); ok {
		return effectiveViewer{scope: &scope}
	}
	return effectiveViewer{}
}

// constraintsFor gathers the policy inputs that narrow this viewer's settings.
//
// Scope.MaxPlaybackQuality holds a literal member of the contract's quality
// enum ("1080p", "2160p"), so it feeds the ceiling on
// playback.preferred_quality directly — no translation table. An empty value
// means the policy does not cap this viewer, expressed by omitting the key so
// the resolver leaves the preference alone.
//
// catalog.metadata_language deliberately gets no constraint: the manifest notes
// record that the allowlist draft was circular, because the policy input it
// would bind to is populated from the very preference it would narrow.
func (h *SettingValuesHandler) constraintsFor(scope *access.Scope) settingsresolve.Constraints {
	if scope == nil {
		return nil
	}
	quality := strings.TrimSpace(scope.MaxPlaybackQuality)
	if quality == "" {
		return nil
	}
	limit, err := json.Marshal(quality)
	if err != nil {
		return nil
	}
	return settingsresolve.Constraints{policyInputMaxPlaybackQuality: limit}
}

func (h *SettingValuesHandler) effectiveResponses(
	ctx context.Context,
	scope *access.Scope,
	resolved []settingsresolve.Effective,
) []effectiveSettingValueResponse {
	observed := h.observedLanguageSuggestions(ctx, scope, resolved)
	return h.effectiveResponsesWithObserved(resolved, observed)
}

func (h *SettingValuesHandler) observedLanguageSuggestions(
	ctx context.Context,
	scope *access.Scope,
	resolved []settingsresolve.Effective,
) map[string][]string {
	result := make(map[string][]string)
	if h.languageSource == nil {
		return result
	}
	found := false
	for _, eff := range resolved {
		if eff.Key == settingskeys.CatalogMetadataLanguage {
			found = true
			break
		}
	}
	if !found {
		return result
	}

	filters := catalog.BrowseFilters{}
	if scope != nil {
		filters.LibraryIDs = scope.AllowedLibraryIDs
		filters.DisabledLibraryIDs = scope.DisabledLibraryIDs
		filters.MaturityLimits = scope.MaturityLimits
	}
	values, err := h.languageSource.ListOriginalLanguages(ctx, filters)
	if err != nil {
		slog.WarnContext(ctx, "settings: listing metadata language suggestions",
			"component", "settings", "error", err)
		return result
	}
	result[settingskeys.CatalogMetadataLanguage] = values
	return result
}
