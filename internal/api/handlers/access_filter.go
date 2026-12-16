package handlers

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

func requestAccessFilter(r *http.Request) catalog.AccessFilter {
	return AccessFilterFromContext(r.Context(), deviceMetadataFromRequest(r).DeviceID)
}

// AccessFilterFromContext is the viewer's catalog access filter from the
// claims, profile and viewer scope the gates stored in ctx; deviceID is the
// caller's device when known. v1 reads it from the request (requestAccessFilter);
// v2 handlers, which never read headers, call this directly.
func AccessFilterFromContext(ctx context.Context, deviceID string) catalog.AccessFilter {
	if scope, ok := access.GetScope(ctx); ok {
		return accessFilterFromScope(scope, apimw.GetUserID(ctx), apimw.GetProfileID(ctx), deviceID)
	}
	return catalog.AccessFilter{
		UserID:    apimw.GetUserID(ctx),
		ProfileID: apimw.GetProfileID(ctx),
		DeviceID:  deviceID,
	}
}

// accessFilterFromScope maps a resolved viewer scope to its catalog filter.
// Handlers that resolve a scope themselves, rather than reading the one the
// gates stored in ctx, use it so a new scope field reaches every filter.
func accessFilterFromScope(scope access.Scope, userID int, profileID, deviceID string) catalog.AccessFilter {
	return catalog.AccessFilter{
		AllowedLibraryIDs:  scope.AllowedLibraryIDs,
		DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits:     scope.MaturityLimits,
		MaxPlaybackQuality: scope.MaxPlaybackQuality,
		UserID:             userID,
		ProfileID:          profileID,
		DeviceID:           deviceID,
	}
}

// AccessFilterForScope is the catalog access filter of a profile whose scope
// the caller resolved itself (an administrator acting on another account's
// profile), with the profile's metadata language from that scope rather than
// from the request context.
func AccessFilterForScope(scope access.Scope, userID int, profileID, deviceID string) catalog.AccessFilter {
	filter := accessFilterFromScope(scope, userID, profileID, deviceID)
	filter.ProfilePreferredLanguage = scope.PreferredMetadataLanguage
	filter.MetadataLanguageOverrides = scope.MetadataLanguageOverrides
	return filter
}

// withProfileMetadataLanguage fills the profile's metadata language
// preferences into a filter built without them (accessFilterFromScope leaves
// them out), so localization resolves the viewer's language.
func withProfileMetadataLanguage(ctx context.Context, filter catalog.AccessFilter) catalog.AccessFilter {
	if filter.ProfilePreferredLanguage != "" || len(filter.MetadataLanguageOverrides) > 0 {
		return filter
	}
	if scope, ok := access.GetScope(ctx); ok {
		filter.ProfilePreferredLanguage = scope.PreferredMetadataLanguage
		filter.MetadataLanguageOverrides = scope.MetadataLanguageOverrides
	}
	return filter
}
