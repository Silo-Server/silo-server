package watchtogether

import (
	"context"
	"errors"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type catalogWatchDetailLookup interface {
	GetWatchDetail(ctx context.Context, contentID string, filter catalog.AccessFilter) (*catalog.WatchDetail, error)
}

type CatalogSelectionResolver struct {
	details catalogWatchDetailLookup
}

func NewCatalogSelectionResolver(details catalogWatchDetailLookup) *CatalogSelectionResolver {
	return &CatalogSelectionResolver{details: details}
}

func (r *CatalogSelectionResolver) ResolveSelection(
	ctx context.Context,
	userID int,
	profileID string,
	input SelectItemInput,
) (*ResolvedSelection, error) {
	if r == nil || r.details == nil {
		return nil, ErrInvalidSelection
	}

	// The library picks how the title is presented, not whether it may play.
	// One the host cannot open, or that does not hold the title, selects as if
	// none were sent, and the room then records no library.
	if input.LibraryID != nil {
		if _, none := viewerFilter(ctx, userID, profileID).LibraryScope([]int{*input.LibraryID}); none {
			input.LibraryID = nil
		}
	}
	detail, err := r.watchDetail(ctx, userID, profileID, input)
	if input.LibraryID != nil && errors.Is(err, catalog.ErrItemNotFound) {
		input.LibraryID = nil
		detail, err = r.watchDetail(ctx, userID, profileID, input)
	}
	if err != nil {
		return nil, err
	}
	if detail == nil || (detail.Type != suggestionMovieType && detail.Type != suggestionEpisodeType) || len(detail.Versions) == 0 {
		return nil, ErrInvalidSelection
	}

	resolved := &ResolvedSelection{
		ContentID: detail.ContentID,
		LibraryID: input.LibraryID,
	}
	if input.FileID != nil {
		for _, version := range detail.Versions {
			if version.FileID == *input.FileID {
				resolved.FileID = input.FileID
				return resolved, nil
			}
		}
		return nil, ErrInvalidSelection
	}

	resolved.FileID = new(preferredRoomVersion(detail).FileID)
	return resolved, nil
}

// A room has one source timeline. Follow the catalog's viewer-agnostic
// canonical edition order (detail.PlaybackVariants[0]) and pick the
// highest-quality readable version of its first presentation part without a
// room-specific ceiling. Each viewer's playback planner applies device
// capabilities and server policy to that source, including 4K transcoding and
// tone mapping when available.
func preferredRoomVersion(detail *catalog.WatchDetail) catalog.FileVersion {
	if best, ok := preferredVariantRoomVersion(detail.PlaybackVariants); ok {
		return best
	}
	// Fallback when a caller supplies flat versions without PlaybackVariants
	// (such as minimal test fixtures): pick the best edition by name preference
	// on its first presentation part, then the highest quality file in it.
	best := detail.Versions[0]
	for _, candidate := range detail.Versions[1:] {
		if roomFallbackBetter(candidate, best) {
			best = candidate
		}
	}
	return best
}

func preferredVariantRoomVersion(variants []catalog.PlaybackVariant) (catalog.FileVersion, bool) {
	pick := func(openingPartOnly bool) (catalog.FileVersion, bool) {
		for _, variant := range variants {
			if len(variant.Parts) == 0 {
				continue
			}
			if openingPartOnly && variant.Parts[0].PartIndex > 1 {
				continue
			}
			var best *catalog.FileVersion
			for i := range variant.Parts[0].Versions {
				candidate := &variant.Parts[0].Versions[i]
				if candidate.Unreadable {
					continue
				}
				if best == nil || roomVersionBetter(*candidate, *best) {
					best = candidate
				}
			}
			if best != nil {
				return *best, true
			}
		}
		return catalog.FileVersion{}, false
	}
	if best, ok := pick(true); ok {
		return best, true
	}
	return pick(false)
}

func roomFallbackBetter(a, b catalog.FileVersion) bool {
	if a.Unreadable != b.Unreadable {
		return !a.Unreadable
	}
	aLater := a.PresentationPartIndex > 1
	bLater := b.PresentationPartIndex > 1
	if aLater != bLater {
		return !aLater
	}
	aPref := catalog.EditionPreferenceRank(a.EditionKey, a.EditionRaw)
	bPref := catalog.EditionPreferenceRank(b.EditionKey, b.EditionRaw)
	if aPref != bPref {
		return aPref < bPref
	}
	return roomVersionBetter(a, b)
}

// viewerFilter is what the profile may see in a room, with no library named.
func viewerFilter(ctx context.Context, userID int, profileID string) catalog.AccessFilter {
	filter := catalog.AccessFilter{
		UserID:           userID,
		ProfileID:        profileID,
		SelectedFileID:   0,
		OmitWatchArtwork: true,
	}
	if scope, ok := access.GetScope(ctx); ok {
		filter.AllowedLibraryIDs = scope.AllowedLibraryIDs
		filter.DisabledLibraryIDs = scope.DisabledLibraryIDs
		filter.MaturityLimits = scope.MaturityLimits
		filter.MaxPlaybackQuality = scope.MaxPlaybackQuality
	}
	return filter
}

// watchDetail reads the title strictly in input's library: a title the library
// does not hold is catalog.ErrItemNotFound.
func (r *CatalogSelectionResolver) watchDetail(ctx context.Context, userID int, profileID string, input SelectItemInput) (*catalog.WatchDetail, error) {
	filter := viewerFilter(ctx, userID, profileID)
	if input.LibraryID != nil && *input.LibraryID > 0 {
		filter.PresentationLibraryID = input.LibraryID
	}
	if input.FileID != nil && *input.FileID > 0 {
		filter.SelectedFileID = *input.FileID
	}

	return r.details.GetWatchDetail(ctx, strings.TrimSpace(input.ContentID), filter)
}

func roomVersionBetter(a, b catalog.FileVersion) bool {
	if quality := access.CompareQuality(a.Resolution, b.Resolution); quality != 0 {
		return quality > 0
	}
	if a.HDR != b.HDR {
		return a.HDR
	}
	if a.FileSize != b.FileSize {
		return a.FileSize > b.FileSize
	}
	return a.FileID < b.FileID
}

func (r *CatalogSelectionResolver) ResolveSourceFallback(ctx context.Context, userID int, profileID string, input SelectItemInput, reason string) (*ResolvedSelection, error) {
	if r == nil || r.details == nil || input.FileID == nil {
		return nil, ErrInvalidSelection
	}
	detail, err := r.watchDetail(ctx, userID, profileID, input)
	if err != nil {
		return nil, err
	}
	if detail == nil {
		return nil, ErrInvalidSelection
	}
	var current *catalog.FileVersion
	for i := range detail.Versions {
		if detail.Versions[i].FileID == *input.FileID {
			current = &detail.Versions[i]
			break
		}
	}
	if current == nil {
		return nil, ErrInvalidSelection
	}
	var best *catalog.FileVersion
	for i := range detail.Versions {
		candidate := &detail.Versions[i]
		// Strictly descend the catalog order so different viewers cannot
		// bounce the room between previously refused versions.
		if candidate.Unreadable || !roomVersionBetter(*current, *candidate) || candidate.EditionKey != current.EditionKey ||
			candidate.PresentationKind != current.PresentationKind || candidate.PresentationGroupKey != current.PresentationGroupKey ||
			candidate.PresentationPartIndex != current.PresentationPartIndex {
			continue
		}
		if reason == fallbackReasonLowerResolution && access.CompareQuality(candidate.Resolution, current.Resolution) >= 0 {
			continue
		}
		if reason == playback.TerminalHDRTranscodeUnsupportedV3 && candidate.HDR {
			continue
		}
		if best == nil || roomVersionBetter(*candidate, *best) {
			best = candidate
		}
	}
	if best == nil {
		return nil, ErrSourceFallbackUnavailable
	}
	return &ResolvedSelection{ContentID: detail.ContentID, FileID: new(best.FileID), LibraryID: input.LibraryID}, nil
}
