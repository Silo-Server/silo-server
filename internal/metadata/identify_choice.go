package metadata

import (
	"context"
	"errors"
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
	confirmsSource := func(anchor string, chosen map[string]string) bool {
		return anchor == source.ContentID || (len(current) > 0 && !identityChoiceCorrects(chosen, current))
	}
	anchor, anchored := contentid.ForSeries(providerIDsStruct(chosen))
	if anchored && confirmsSource(anchor, chosen) {
		return nil, nil
	}
	chain, err := s.resolveChainCached(ctx, folderID, matchContentTypeSeries)
	if err != nil {
		return nil, err
	}
	provider, err := s.separateSeriesProvider(ctx, folderID, folders, chain, ids)
	if err != nil || (!anchored && provider == "") {
		return nil, err
	}
	if !anchored && !contentid.IsProviderAnchored(source.ContentID) && stored[provider] == ids[provider] {
		return nil, nil
	}
	detail, chosen, err := verifySeriesChoice(ctx, chain, ids, s.resolveFolderLanguage(ctx, folderID))
	if err != nil {
		return nil, err
	}
	// A TMDB lookup can supply a stronger TVDB ID, or omit an unverified
	// search cross-reference. Use only the IDs established by the lookup.
	anchor, anchored = contentid.ForSeries(providerIDsStruct(chosen))
	if anchored && confirmsSource(anchor, chosen) {
		return nil, nil
	}
	if chosen[provider] == "" {
		provider = ""
	}
	if !anchored && provider == "" {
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

type seriesLookup struct {
	provider MetadataProvider
	key      string
}

// Look up a selected specialist ID before a TV cross-reference that
// cannot confirm it. Verification does not confer ownership of the ID.
func seriesLookups(chain []Provider, ids map[string]string) []seriesLookup {
	var specialist, direct, cross []seriesLookup
	keys := providerIDLookupKeys(canonicalIdentityProviderIDs(ids))
	for _, p := range chain {
		mp, ok := p.(MetadataProvider)
		_, local := p.(IdentityHintProvider)
		if !ok || local {
			continue
		}
		key := p.Slug()
		switch {
		case ids[key] == "":
			for _, other := range keys {
				cross = append(cross, seriesLookup{mp, other})
			}
		case slices.Contains(trustedSearchIDKeys, key):
			direct = append(direct, seriesLookup{mp, key})
		default:
			specialist = append(specialist, seriesLookup{mp, key})
		}
	}
	return slices.Concat(specialist, direct, cross)
}

func verifySeriesChoice(ctx context.Context, chain []Provider, ids map[string]string, language string) (*MetadataResult, map[string]string, error) {
	var failure error
	for _, lookup := range seriesLookups(chain, ids) {
		detail, verified, err := lookupSeriesChoice(ctx, lookup.provider, lookup.key, ids, language)
		if err != nil {
			failure = err
		} else if detail != nil {
			return detail, verified, nil
		}
	}
	if failure == nil {
		failure = errors.New("could not confirm the chosen series with its metadata provider")
	}
	return nil, nil, failure
}

// Query by one ID so a second, unconfirmed ID cannot pick the destination.
func lookupSeriesChoice(ctx context.Context, p MetadataProvider, key string, ids map[string]string, language string) (*MetadataResult, map[string]string, error) {
	result, err := p.GetMetadata(ctx, MetadataRequest{
		ContentType: matchContentTypeSeries, Language: language,
		ProviderIDs: map[string]string{key: ids[key]},
	})
	if err != nil || result == nil || !result.HasMetadata || strings.TrimSpace(result.Title) == "" {
		return nil, nil, err
	}
	if (result.ProviderIDs[key] != "" && result.ProviderIDs[key] != ids[key]) ||
		identityProviderIDsContradict(matchContentTypeSeries, ids, result.ProviderIDs) {
		return nil, nil, nil
	}
	verified := canonicalIdentityProviderIDs(result.ProviderIDs)
	verified[key] = ids[key]
	return result, verified, nil
}
