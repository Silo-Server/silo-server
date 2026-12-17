package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// localReapplyOutcome says what checking an item's local metadata did.
type localReapplyOutcome int

const (
	// localReapplyNone: nothing was applied.
	localReapplyNone localReapplyOutcome = iota
	// localReapplyMerged: the local values were merged into the item.
	localReapplyMerged
	// localReapplyRefreshed: the local files declare a different identity, so
	// a manual refresh re-anchored the item.
	localReapplyRefreshed
	// localReapplyRecorded: nothing was applied, and a first-sight record was
	// stored under the item's lock.
	localReapplyRecorded
	// A shared or unreadable split must keep its last applied fingerprint and folder digest.
	localReapplyBlocked
)

// A later edit to an already selected file must remain pending when
// access fails. Restoring permissions alone won't change its fingerprint.
func ignoreDeniedInitialSplit(req *ProcessRequest, err error) bool {
	return req != nil && req.Mode == ModeInitialMatch && localSidecarDenied(err)
}

// Access can change after the locked fingerprint. Record only the
// readable alternative and retry even if the listing is unchanged.
func (selection splitSelection) recheckReadableVersions(ctx context.Context, record *localSidecarRecord, sources localSources, req MetadataRequest) (localReapplyOutcome, error) {
	if !selection.denied || record == nil {
		return localReapplyNone, nil
	}
	if len(req.AllGroupFilePaths) == 0 {
		return localReapplyBlocked, nil
	}
	record.FolderDigest = ""
	var err error
	record.Fingerprint, err = itemSidecarFingerprint(ctx, sources, req)
	return localReapplyNone, err
}

// A split write that yields to another writer, or finds its ownership
// changed, keeps the previous record so the next check tries again.
func localReapplyFailure(err error) (localReapplyOutcome, map[string]string, error) {
	if errors.Is(err, errSplitChanged) {
		return localReapplyBlocked, nil, nil
	}
	return localReapplyNone, nil, err
}

func (r *localSidecarRecord) previousIDs() map[string]string {
	if r == nil {
		return nil
	}
	return r.ProviderIDs
}

// applyLocalItem applies an item's changed local metadata. It reads the
// local files only and makes no remote provider call, unless the files now
// declare provider IDs they did not declare last time that
// conflict with the item's, or give an item matched only locally its first
// provider ID: such an edit is a deliberate correction, and a manual refresh
// re-anchors the identity exactly as it does for an admin. The files' IDs are
// compared with the item's identity as a refresh compares them
// (localItemIdentityOutcome). It returns the provider IDs the files declare.
// A scan supplies its pending record with the previously declared IDs.
func (s *MetadataService) applyLocalItem(
	ctx context.Context,
	folderID int,
	item *models.MediaItem,
	sources localSources,
	req MetadataRequest,
	imageReq ImageRequest,
	record *localSidecarRecord,
	splitMatch *ProcessRequest,
) (localReapplyOutcome, map[string]string, error) {
	split, skip, err := s.localSplitRead(ctx, item, folderID, req, splitMatch)
	if err != nil || skip {
		return localReapplyBlocked, nil, err
	}
	language := req.Language
	if language == "" {
		var err error
		if language, err = s.localItemLanguage(ctx, item, folderID); err != nil {
			return localReapplyNone, nil, err
		}
		req.Language, imageReq.Language = language, language
	}
	if split != nil {
		skipDenied := splitMatch == nil || splitMatch.Mode == ModeInitialMatch
		imageReq.RequireProviderlessNFO = true
		selection, err := s.filterSplitSources(ctx, item.ContentID, folderID, &req, &imageReq, skipDenied)
		if err != nil {
			return localReapplyNone, nil, err
		}
		outcome, err := selection.recheckReadableVersions(ctx, record, sources, req)
		if err != nil || len(req.AllGroupFilePaths) == 0 {
			return outcome, selection.rejected, err
		}
	}
	accumulator := &MetadataResult{}
	declared := map[string]string{}
	var images []RemoteImage
	var viewSource localSidecarSource
	for _, provider := range sources {
		if mp, ok := provider.(MetadataProvider); ok && !artworkOnlyOf(ctx) {
			result, err := mp.GetMetadata(ctx, req)
			if ignoreDeniedInitialSplit(splitMatch, err) {
				continue
			}
			if err != nil {
				return localReapplyNone, nil, fmt.Errorf("%s: %w", provider.Slug(), err)
			}
			addDeclaredProviderIDs(declared, localResultProviderIDs(ctx, provider, req, result))
			if result != nil && result.HasMetadata {
				_, isIdentityHinter := provider.(IdentityHintProvider)
				foldProviderResult(accumulator, result, language, provider.Slug(), isIdentityHinter, nil)
			}
		}
		if ip, ok := provider.(ImageProvider); ok && s.localArtworkUsable() {
			found, err := ip.GetImages(ctx, imageReq)
			if err != nil {
				return localReapplyNone, nil, fmt.Errorf("%s images: %w", provider.Slug(), err)
			}
			viewSource = provider
			for _, image := range found {
				if isLocalImageSourcePath(image.URL) {
					images = append(images, image)
				}
			}
		}
	}
	if viewSource != nil {
		// The write below reads this library's view when the title is held by
		// more than one library.
		ctx = withLocalItemArtworkView(ctx, folderID, viewSource, imageReq)
	}

	if splitMatch != nil {
		splitMatch.split = split
		splitMatch.Language = language
		return s.persistSplitMovie(ctx, *splitMatch, accumulator, images, declared)
	}
	if len(declared) > 0 {
		if split != nil {
			return localReapplyNone, declared, nil
		}
		outcome, err := s.localItemIdentityOutcome(ctx, folderID, item, declared, record.previousIDs())
		if err != nil || outcome != localReapplyMerged {
			return outcome, declared, err
		}
	}

	if err := s.enrichLocalPeople(ctx, item.ContentID, accumulator.People); err != nil {
		return localReapplyNone, nil, err
	}
	if _, err := s.mergeAndPersist(ctx, ProcessRequest{
		ContentID:    item.ContentID,
		FolderID:     formatFolderID(folderID),
		Language:     language,
		Mode:         ModeScheduledRefresh,
		localReapply: true,
		split:        split,
	}, accumulator, images, nil, nil, item.Type); err != nil {
		return localReapplyFailure(err)
	}
	slog.InfoContext(ctx, "metadata: re-applied changed local metadata", "component", "metadata",
		"content_id", item.ContentID, "folder_id", folderID)
	return localReapplyMerged, declared, nil
}

// Sidecar checks can reach an already matched split without Process.
// A later file split can add a shared folder whose fields are unsafe.
func (s *MetadataService) localSplitRead(ctx context.Context, item *models.MediaItem, folderID int, req MetadataRequest, splitMatch *ProcessRequest) (read *splitMovieRead, skip bool, err error) {
	if splitMatch == nil {
		if item.Type != matchContentTypeMovie || !contentid.IsLocal(item.ContentID) {
			return nil, false, nil
		}
		pinned, wholeRoots, err := s.pinnedUnmatchedBySplit(ctx, item.ContentID)
		if err != nil || !pinned || !wholeRoots {
			return nil, pinned, err
		}
	}
	return &splitMovieRead{
		status: item.Status, folderID: folderID,
		files: req.AllGroupFilePaths, roots: req.PrimarySidecarSearchPaths,
	}, false, nil
}

// A parsed movie document can contain only artwork or unsupported tags.
// Neither supplies movie fields to replace the stored metadata on reset.
func hasSplitMovieMetadata(m *MetadataResult) bool {
	return firstNonEmpty(m.Title, m.OriginalTitle, m.SortTitle, m.Overview, m.Tagline,
		m.ReleaseDate, m.OriginalLanguage, m.ContentRating) != "" ||
		m.Year > 0 || m.Runtime > 0 || m.Ratings != (Ratings{}) ||
		len(m.Genres)+len(m.Studios)+len(m.Networks)+len(m.Countries)+len(m.Keywords)+
			len(m.People)+len(m.Videos)+len(m.RatingSources) > 0
}

// localItemIdentityOutcome decides what the IDs an item's changed local
// files declare (declared; previousIDs last time) allow, by the rules a
// refresh applies to local files (localIdentityConflict), where IDs recorded
// as dead count on neither side. It returns localReapplyMerged when the files
// may apply, localReapplyRefreshed after running the refresh that re-anchors
// a corrected identity, and localReapplyNone when the files describe another
// title.
func (s *MetadataService) localItemIdentityOutcome(ctx context.Context, folderID int, item *models.MediaItem, declared, previousIDs map[string]string) (localReapplyOutcome, error) {
	durable, err := s.loadDurableProviderIDs(ctx, item.ContentID)
	if err != nil {
		return localReapplyNone, err
	}
	stale, err := s.loadRecordedStaleProviderIDs(ctx, item.ContentID)
	if err != nil {
		return localReapplyNone, err
	}
	anchors := canonicalIdentityProviderIDs(storedItemIdentity(item, durable, stale))
	stored := maps.Clone(anchors)
	suppressProviderIDValues(stored, stale)
	// The re-anchoring refresh is a manual one, which an admin's Identify
	// choice outranks: then the item keeps its identity and nothing local
	// applies.
	if kept, err := s.localIdentityConflict(ctx, ModeManualRefresh, item.ContentID, []localIdentityHint{{ids: declared}}, stored, durable, stale); err != nil || kept {
		return localReapplyNone, err
	}
	live := maps.Clone(declared)
	suppressProviderIDValues(live, stale)
	added := newlyDeclaredIDs(canonicalIdentityProviderIDs(previousIDs), live)
	// A new ID corrects the identity when it contradicts a stored one, live
	// or recorded as dead (a dead anchor's replacement), or when the item has
	// no live ID to keep (matched only locally, or anchored only by dead IDs).
	if len(added) > 0 && (localIDsContradict(added, anchors) || len(stored) == 0 || contentid.IsLocal(item.ContentID)) {
		slog.InfoContext(ctx, "metadata: local files declare a new identity; refreshing to re-anchor the item", "component", "metadata",
			"content_id", item.ContentID, "folder_id", folderID, "previous_ids", previousIDs, "declared_ids", live, "stored_ids", stored)
		if err := s.RefreshTargetForLibrary(ctx, RefreshTargetItem, item.ContentID, folderID); err != nil {
			return localReapplyNone, err
		}
		return localReapplyRefreshed, nil
	}
	if localIDsContradict(live, stored) {
		// The files' identity did not change, so this is not a correction:
		// their text and artwork describe another title, for example IDs that
		// went stale. A manual refresh or Identify resolves it.
		slog.WarnContext(ctx, "metadata: local files name a different identity than the item; not applying them", "component", "metadata",
			"content_id", item.ContentID, "folder_id", folderID, "declared_ids", live, "stored_ids", stored)
		return localReapplyNone, nil
	}
	return localReapplyMerged, nil
}

// newlyDeclaredIDs returns the IDs in declared that previous did not hold
// with the same value: added or changed ones. A removed ID is not among them,
// so deleting one never re-anchors an item.
func newlyDeclaredIDs(previous, declared map[string]string) map[string]string {
	added := map[string]string{}
	for key, value := range declared {
		if previous[key] != value {
			added[key] = value
		}
	}
	return added
}

// enrichLocalPeople fills in what the item's stored credits know about the
// people the local files list (provider IDs, photo, character), so applying
// the files again keeps the enrichment a remote refresh added. It fails when
// the stored credits cannot be loaded: name-only credits would then replace
// enriched ones.
func (s *MetadataService) enrichLocalPeople(ctx context.Context, contentID string, people []models.ItemPerson) error {
	if len(people) == 0 {
		return nil
	}
	reader, ok := s.itemRepo.(interface {
		GetPeople(ctx context.Context, contentID string) ([]models.ItemPerson, error)
	})
	if !ok {
		return nil
	}
	stored, err := reader.GetPeople(ctx, contentID)
	if err != nil {
		return fmt.Errorf("loading stored credits of %s: %w", contentID, err)
	}
	byTmdbID := indexPeopleBy(stored, func(p models.ItemPerson) string { return p.TmdbID })
	byTvdbID := indexPeopleBy(stored, func(p models.ItemPerson) string { return p.TvdbID })
	byImdbID := indexPeopleBy(stored, func(p models.ItemPerson) string { return p.ImdbID })
	byPlexGUID := indexPeopleBy(stored, func(p models.ItemPerson) string { return p.PlexGUID })
	byNameKind := indexPeopleBy(stored, func(p models.ItemPerson) string {
		return strings.ToLower(p.Name) + "|" + strconv.Itoa(int(p.Kind))
	})
	for i := range people {
		if idx, ok := findPersonMatch(people[i], byTmdbID, byTvdbID, byImdbID, byPlexGUID, byNameKind); ok {
			mergePersonFields(&people[i], stored[idx])
		}
	}
	return nil
}

// reapplyLocalSeriesChildren applies the changed local metadata of a series'
// seasons and episodes, read from the local files only. Values the files
// supply replace the stored ones; the series' artwork lock still keeps their
// artwork.
func (s *MetadataService) reapplyLocalSeriesChildren(
	ctx context.Context,
	folderID int,
	series *models.MediaItem,
	childCtx seriesChildLocalContext,
	seasonSources localSources,
	episodeSources localSources,
	changedSeasons []int,
	changedEpisodes []episodeResultKey,
) error {
	language, err := s.localItemLanguage(ctx, series, folderID)
	if err != nil {
		return err
	}
	showFiles := showFilePaths(childCtx.episodeFilePaths)
	// The children's art is selected when a library shares them; the walks this
	// call runs are the views the write reads.
	ctx = withChildArtworkViews(ctx, folderID)
	views := childArtworkViewsOf(ctx)
	seasonResults := make(map[int]*SeasonResult)
	if len(changedSeasons) > 0 {
		seasonDirs := make(map[int][]string, len(changedSeasons))
		for _, number := range changedSeasons {
			seasonDirs[number] = childCtx.seasonDirectoryPaths[number]
		}
		for _, provider := range seasonSources {
			ep, ok := provider.(EpisodeProvider)
			if !ok {
				continue
			}
			seasonsReq := SeasonsRequest{
				ContentType:          matchContentTypeSeries,
				Language:             language,
				SeriesRootPaths:      childCtx.seriesRootPaths,
				SeasonDirectoryPaths: seasonDirs,
				ShowFilePaths:        showFiles,
			}
			views.addSeasons(ctx, provider, seasonsReq)
			seasons, err := ep.GetSeasons(ctx, seasonsReq)
			if err != nil {
				return fmt.Errorf("%s seasons: %w", provider.Slug(), err)
			}
			if !s.localArtworkUsable() {
				dropLocalSeasonArtwork(seasons)
			}
			for _, season := range seasons {
				if _, ok := seasonDirs[season.SeasonNumber]; ok {
					accumulateSeasonResults(seasonResults, []SeasonResult{season}, "")
				}
			}
		}
	}

	episodeResults := make(map[episodeResultKey]*EpisodeResult)
	bySeason := make(map[int]map[int][]string)
	for _, key := range changedEpisodes {
		if bySeason[key.seasonNumber] == nil {
			bySeason[key.seasonNumber] = make(map[int][]string)
		}
		bySeason[key.seasonNumber][key.episodeNumber] = childCtx.episodeFilePaths[key.seasonNumber][key.episodeNumber]
	}
	for seasonNumber, episodeFiles := range bySeason {
		for _, provider := range episodeSources {
			ep, ok := provider.(EpisodeProvider)
			if !ok {
				continue
			}
			episodesReq := EpisodesRequest{
				SeasonNumber:     seasonNumber,
				Language:         language,
				SeriesRootPaths:  childCtx.seriesRootPaths,
				EpisodeFilePaths: episodeFiles,
				ShowFilePaths:    showFiles,
			}
			views.addEpisodes(ctx, provider, episodesReq)
			episodes, err := ep.GetEpisodes(ctx, episodesReq)
			if err != nil {
				return fmt.Errorf("%s episodes: %w", provider.Slug(), err)
			}
			if !s.localArtworkUsable() {
				dropLocalEpisodeArtwork(episodes)
			}
			markLocalEpisodeTitles(episodes)
			for _, episode := range episodes {
				if _, ok := episodeFiles[episode.EpisodeNumber]; ok && episode.SeasonNumber == seasonNumber {
					accumulateEpisodeResults(episodeResults, []EpisodeResult{episode}, "")
				}
			}
		}
	}

	seasons := flattenSeasonResults(seasonResults)
	episodes := flattenEpisodeResults(episodeResults)
	if artworkOnlyOf(ctx) {
		// A reconcile writes the art the libraries now offer and nothing else:
		// every child it was asked about is written, with no text to merge.
		seasons = artworkOnlySeasons(changedSeasons, seasonResults)
		episodes = artworkOnlyEpisodes(changedEpisodes, episodeResults)
	} else if seasons, episodes, err = s.withUnansweredChildren(ctx, series.ContentID, seasons, episodes, changedSeasons, changedEpisodes); err != nil {
		return err
	}
	if len(seasons) == 0 && len(episodes) == 0 {
		// The files that changed supply nothing now, and removing a sidecar
		// leaves the stored values in place, unless two libraries share the
		// child (withUnansweredChildren).
		return nil
	}
	providerIDs := canonicalIdentityProviderIDs(storedIdentityProviderIDs(series))
	_, written, err := s.persistSeasonAndEpisodeRows(ctx, series, providerIDs, language, language, seasons, episodes, MergeReplaceUnlocked)
	if written && hasProviderChildRows(seasons, episodes) {
		// Only rows a provider answered for change what the series-wide passes
		// read: an artwork-only write sets a slot and nothing they look at.
		s.syncSeriesEpisodeStateOrDefer(ctx, series.ContentID)
	}
	if err != nil {
		// The children were not all written: the caller must not advance their
		// fingerprints, so the next check applies them again.
		return fmt.Errorf("writing seasons and episodes: %w", err)
	}
	slog.InfoContext(ctx, "metadata: re-applied changed local season and episode metadata", "component", "metadata",
		"series_id", series.ContentID, "seasons", len(seasons), "episodes", len(episodes))
	return nil
}

// hasProviderChildRows reports whether any result is a row a provider answered
// for, as opposed to an artwork-only one.
func hasProviderChildRows(seasons []SeasonResult, episodes []EpisodeResult) bool {
	return slices.ContainsFunc(seasons, func(r SeasonResult) bool { return !r.artworkOnly }) ||
		slices.ContainsFunc(episodes, func(r EpisodeResult) bool { return !r.artworkOnly })
}
