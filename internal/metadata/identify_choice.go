package metadata

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// SeriesMatchTarget describes a verified choice that needs a separate series.
// A provider without a canonical anchor uses an existing owner or a local ID.
type SeriesMatchTarget struct {
	ContentID string
	Provider  string
	Title     string
	Year      int
	Existing  bool
	// RelatedIDs holds only additional IDs confirmed by this provider
	// that still belong to the source from a previous Identify.
	RelatedIDs  map[string]string
	VerifiedIDs map[string]string
}

// PrepareSeriesMatch resolves a correction before the split commits any files
// or history. A nil target leaves the shared series on the normal Identify path.
func (s *MetadataService) PrepareSeriesMatch(ctx context.Context, source *models.MediaItem, folderID int, folders []int, ids map[string]string) (*SeriesMatchTarget, error) {
	stored, err := s.loadDurableProviderIDs(ctx, source.ContentID)
	if err != nil {
		return nil, err
	}
	chosen := canonicalIdentityProviderIDs(ids)
	current := canonicalIdentityProviderIDs(itemIdentityProviderIDs(source, stored))
	confirmsSource := func(anchor string) bool {
		return anchor == source.ContentID || (len(current) > 0 && !identityChoiceCorrects(chosen, current))
	}
	anchor, anchored := contentid.ForSeries(providerIDsStruct(chosen))
	if anchored {
		if confirmsSource(anchor) {
			return nil, nil
		}
		if len(current) == 0 && len(stored) == 0 && !contentid.IsProviderAnchored(source.ContentID) {
			return nil, nil
		}
	}
	chain, err := s.resolveChainCached(ctx, folderID, matchContentTypeSeries)
	if err != nil {
		return nil, err
	}
	provider, err := s.separateSeriesProvider(ctx, folderID, folders, chain, ids)
	if err != nil || (!anchored && provider == "") {
		return nil, err
	}
	if !anchored && !contentid.IsProviderAnchored(source.ContentID) && (len(stored) == 0 || stored[provider] == ids[provider]) {
		return nil, nil
	}
	if provider != "" {
		chosen[provider] = ids[provider]
	}
	detail, err := verifySeriesChoice(ctx, chain, chosen, s.resolveFolderLanguage(ctx, folderID))
	if err != nil {
		return nil, err
	}
	// A TMDB search, for example, may reveal the stronger TVDB ID only
	// on detail. Use that identity for both owners and the locked split.
	maps.Copy(chosen, canonicalIdentityProviderIDs(detail.ProviderIDs))
	anchor, anchored = contentid.ForSeries(providerIDsStruct(chosen))
	if anchored && confirmsSource(anchor) {
		return nil, nil
	}
	target := &SeriesMatchTarget{
		ContentID: anchor, Provider: provider, VerifiedIDs: chosen,
		Title: detail.Title, Year: detail.Year,
	}
	if target.Provider != "" {
		for _, key := range providerIDLookupKeys(detail.ProviderIDs) {
			if key == target.Provider || slices.Contains(trustedSearchIDKeys, key) || stored[key] != detail.ProviderIDs[key] {
				continue
			}
			if target.RelatedIDs == nil {
				target.RelatedIDs = make(map[string]string)
			}
			target.RelatedIDs[key] = stored[key]
		}
	}
	owner, err := s.findExistingByProviderIDs(ctx, chosen, source.Type, source.ContentID)
	if err != nil {
		return nil, err
	}
	if owner != nil {
		target.ContentID = owner.ContentID
		target.Existing = true
	}
	return target, nil
}

// An earlier Identify can have put the specialist ID on the TV series.
// Only separate that identity if this library uses the provider in place
// of the TV providers and the other libraries do not use it.
func (s *MetadataService) separateSeriesProvider(ctx context.Context, folderID int, folders []int, chain []Provider, ids map[string]string) (string, error) {
	provider := ""
	for _, p := range chain {
		key := p.Slug()
		if slices.Contains(trustedSearchIDKeys, key) {
			return "", nil
		}
		if ids[key] != "" && provider == "" {
			provider = key
		}
	}
	if provider == "" {
		return "", nil
	}
	for _, id := range folders {
		if id == folderID {
			continue
		}
		others, err := s.resolveChainCached(ctx, id, matchContentTypeSeries)
		if err != nil {
			return "", err
		}
		for _, p := range others {
			if p.Slug() == provider {
				return "", nil
			}
		}
	}
	return provider, nil
}

// A search result may have disappeared since the dialog opened. Use the
// provider's detail lookup, since a plugin can support search by title only.
func verifySeriesChoice(ctx context.Context, chain []Provider, ids map[string]string, language string) (*MetadataResult, error) {
	var failure error
	for _, p := range chain {
		mp, ok := p.(MetadataProvider)
		if !ok || ids[p.Slug()] == "" {
			continue
		}
		result, err := mp.GetMetadata(ctx, MetadataRequest{ContentType: matchContentTypeSeries, ProviderIDs: maps.Clone(ids), Language: language})
		if err != nil {
			failure = err
			continue
		}
		if result != nil && result.HasMetadata && strings.TrimSpace(result.Title) != "" &&
			(result.ProviderIDs[p.Slug()] == "" || result.ProviderIDs[p.Slug()] == ids[p.Slug()]) &&
			!identityProviderIDsContradict(matchContentTypeSeries, ids, result.ProviderIDs) {
			return result, nil
		}
	}
	if failure != nil {
		return nil, failure
	}
	return nil, errors.New("could not confirm the chosen series with its metadata provider")
}
