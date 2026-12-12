package metadata

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ErrAmbiguousSeriesMatch means a choice neither confirms the shared item
// nor identifies a provider claim the selected library can take.
var ErrAmbiguousSeriesMatch = errors.New("cannot separate this provider choice from the shared series")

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
		return nil, checkSharedConfirmation(ids, stored, current)
	}
	chain, err := s.resolveChainCached(ctx, folderID, matchContentTypeSeries)
	if err != nil {
		return nil, err
	}
	provider, err := s.separateSeriesProvider(ctx, folderID, folders, chain, ids)
	if err != nil {
		return nil, err
	}
	if !anchored && provider != "" && !contentid.IsProviderAnchored(source.ContentID) && stored[provider] == ids[provider] {
		return nil, checkSharedConfirmation(ids, stored, current)
	}
	detail, chosen, err := verifySeriesChoice(ctx, chain, ids, s.resolveFolderLanguage(ctx, folderID))
	if err != nil {
		return nil, err
	}
	// A TMDB lookup can supply a stronger TVDB ID, or omit an unverified
	// search cross-reference. Use only the IDs established by the lookup.
	anchor, anchored = contentid.ForSeries(providerIDsStruct(chosen))
	if anchored && confirmsSource(anchor, chosen) {
		return nil, checkSharedConfirmation(ids, stored, current)
	}
	if chosen[provider] == "" {
		provider = ""
	}
	if !anchored && provider == "" {
		// A shared provider can confirm its own existing local match.
		// Without that confirmation, falling through would edit both libraries.
		for key, id := range chosen {
			if id != "" && stored[key] == id && !contentid.IsProviderAnchored(source.ContentID) {
				return nil, checkSharedConfirmation(ids, stored, current)
			}
		}
		return nil, ErrAmbiguousSeriesMatch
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

// One agreeing ID cannot authorize overwriting a different claim on
// the shared source. Compare the whole choice before shared Identify.
func checkSharedConfirmation(ids, stored, current map[string]string) error {
	for key, id := range ids {
		old := stored[key]
		if current[key] != "" {
			old = current[key]
		}
		if old != "" && old != id {
			return ErrAmbiguousSeriesMatch
		}
	}
	return nil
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

// SeriesProviderExclusiveTx rechecks separateSeriesProvider after the
// provider lookup. Folder locks fence chain inserts through their foreign
// key. NOWAIT lets a concurrent settings edit win without a deadlock.
// It removes claims still used by another library from the transfer set.
func SeriesProviderExclusiveTx(ctx context.Context, tx pgx.Tx, source string, selected int, provider string, related map[string]string) (bool, error) {
	if _, err := tx.Exec(ctx, `
		SELECT f.id FROM media_folders f JOIN media_item_libraries l ON l.media_folder_id=f.id
		WHERE l.content_id=$1 ORDER BY f.id FOR UPDATE OF f NOWAIT`, source); err != nil {
		return false, err
	}
	// A series level supersedes the legacy flat chain. As in
	// ResolveChainWithChecker, zero enabled entries selects the defaults.
	rows, err := tx.Query(ctx, `
		WITH settings AS MATERIALIZED (
			SELECT c.media_folder_id,c.capability_id,c.content_level,c.enabled,p.enabled AS installed
			FROM media_item_libraries l JOIN library_provider_chains c USING (media_folder_id)
			JOIN plugin_installations p ON p.id=c.plugin_installation_id
			WHERE l.content_id=$1 AND c.content_level IN ('series','')
			FOR SHARE OF c,p NOWAIT
		)
		SELECT l.media_folder_id, count(*) FILTER (WHERE s.enabled)=0,
		       array_agg(s.capability_id) FILTER (WHERE s.enabled AND s.installed)
		FROM media_item_libraries l LEFT JOIN settings s ON l.media_folder_id=s.media_folder_id
		  AND (s.content_level='series' OR NOT EXISTS (
			SELECT 1 FROM settings x WHERE x.media_folder_id=l.media_folder_id AND x.content_level='series'
		  ))
		WHERE l.content_id=$1 GROUP BY l.media_folder_id`, source)
	if err != nil {
		return false, err
	}
	type chain struct {
		Folder   int
		Fallback bool
		Keys     []string
	}
	chains, err := pgx.CollectRows(rows, pgx.RowToStructByPos[chain])
	if err != nil {
		return false, err
	}
	var defaults []string
	if slices.ContainsFunc(chains, func(c chain) bool { return c.Fallback }) {
		defaults, err = defaultSeriesProvidersTx(ctx, tx)
		if err != nil {
			return false, err
		}
	}
	found := false
	for _, c := range chains {
		if c.Fallback {
			c.Keys = defaults
		}
		if c.Folder == selected {
			found = slices.Contains(c.Keys, provider)
			for _, anchor := range trustedSearchIDKeys {
				if slices.Contains(c.Keys, anchor) {
					return false, nil
				}
			}
		} else {
			for _, key := range c.Keys {
				if key == provider {
					return false, nil
				}
				// This library still uses the related ID on the source.
				delete(related, key)
			}
		}
	}
	return found, nil
}

func defaultSeriesProvidersTx(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT pc.capability_id,pc.metadata FROM plugin_capabilities pc
		JOIN plugin_installations p ON p.id=pc.plugin_installation_id
		WHERE pc.capability_type='metadata_provider.v1' AND p.enabled
		FOR SHARE OF pc,p NOWAIT`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, err
		}
		if providerEligibleForFallback(raw, matchContentTypeSeries) {
			keys = append(keys, key)
		}
	}
	return keys, rows.Err()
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

// RequestMatchRefresh retries a committed match immediately, even for a
// parked episode lookup. Keep the library and the caller's authority on
// the retry. Using Process directly avoids turning a curator's failure into
// an automatic refresh without that authority.
func (s *MetadataService) RequestMatchRefresh(ctx context.Context, contentID string, folderID int) {
	if !s.claimOnDemandMetadataRefresh(RefreshTargetItem, contentID) {
		return
	}
	go func() {
		defer s.releaseOnDemandMetadataRefresh(RefreshTargetItem, contentID)
		retry, cancel := context.WithTimeout(context.WithoutCancel(ctx), metadataOnDemandRefreshTimeout)
		defer cancel()
		_, err := s.Process(retry, ProcessRequest{
			ContentID: contentID, FolderID: formatFolderID(folderID), Mode: ModeScheduledRefresh,
		})
		if err != nil {
			slog.WarnContext(retry, "metadata: saved match refresh failed", "content_id", contentID, "error", err)
		}
	}()
}
