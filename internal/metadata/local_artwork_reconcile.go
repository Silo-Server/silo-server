package metadata

import (
	"context"
	"crypto/md5" //nolint:gosec // orders targets by a hash; no security use
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"slices"
	"strings"
)

// A title held by several libraries keeps one poster, still and the like, which
// each library's writes decide from the views of all of them (see
// local_artwork_selection.go). A library whose writes did not run since the title
// joined it (a join without a match, a library that left, a deleted library, a
// write that failed before its observations were stored) leaves the art decided
// without its view. The scan check of a library that does mount its files closes
// that gap: after its fingerprint loop it reconciles, bounded and rotating,
// the targets the stored observations show to be out of date.

// localArtworkReconcileBatch bounds the targets one scan check reconciles.
const localArtworkReconcileBatch = 500

// reconcileCandidate is a target the predicate query returned and the key that
// orders it among the other types'.
type reconcileCandidate struct {
	targetType string
	reconcileTarget
	order string
}

// reconcileLocalArtwork reconciles the items, seasons and episodes with a file
// of the library in scope for which the stored observations are out of date: the
// library has no observation while two or more libraries hold the target, or an
// observation of a library that no longer holds it remains. It reconciles at most
// localArtworkReconcileBatch targets, ordered by a hash of the content ID and a
// seed chosen per call, so the order rotates and a target that keeps failing does
// not hold the first places. A target whose files cannot be reached, as on a
// node without the library's mount, is skipped and stays out of date. One
// target's failure is logged and does not stop the others.
func (s *MetadataService) reconcileLocalArtwork(ctx context.Context, folderID int, scopePath string, contents []localSidecarContent, contentIDs []string) error {
	if s == nil || s.localSidecars == nil || !s.localArtworkUsable() || len(contents) == 0 {
		return nil
	}
	if may, err := s.localSidecars.ReconcileMayFindTargets(ctx, folderID, contentIDs); err != nil || !may {
		return err
	}
	reachable := make(map[string]localSidecarContent, len(contents))
	for _, content := range contents {
		reachable[content.ContentID] = content
	}
	// A fresh seed orders each call's targets, so repeated calls rotate through
	// the targets that exceed one batch.
	seed := rand.Text()
	targets, err := s.reconcileCandidates(ctx, folderID, scopePath, seed)
	if err != nil {
		return err
	}
	children := make(map[string]*childReconcile)
	var childOrder []string
	for _, target := range targets {
		switch target.targetType {
		case RefreshTargetItem:
			content, ok := reachable[target.ContentID]
			if !ok || !localMediaReachable(content) {
				continue
			}
			s.logReconcile(ctx, folderID, target, s.reconcileLocalItem(ctx, folderID, content))
		default:
			content, ok := reachable[target.ItemID]
			if !ok || !localMediaReachable(content) {
				continue
			}
			group := children[target.ItemID]
			if group == nil {
				group = &childReconcile{content: content}
				children[target.ItemID] = group
				childOrder = append(childOrder, target.ItemID)
			}
			group.add(target)
		}
	}
	for _, seriesID := range childOrder {
		group := children[seriesID]
		err := s.reconcileLocalChildren(ctx, folderID, group)
		s.logReconcile(ctx, folderID, reconcileCandidate{targetType: "children", reconcileTarget: reconcileTarget{ContentID: seriesID, ItemID: seriesID}}, err)
	}
	return nil
}

// reconcileCandidates returns the targets of every type to reconcile, ordered by
// the hash of content ID and seed and cut to the batch.
func (s *MetadataService) reconcileCandidates(ctx context.Context, folderID int, scopePath, seed string) ([]reconcileCandidate, error) {
	var itemTypes []string
	for _, itemType := range []string{matchContentTypeMovie, matchContentTypeSeries} {
		sources, err := s.localSidecarProviders(ctx, folderID, providerChainContentLevel(itemType))
		if err != nil {
			return nil, err
		}
		if len(sources) > 0 {
			itemTypes = append(itemTypes, itemType)
		}
	}
	var all []reconcileCandidate
	for _, targetType := range []string{RefreshTargetItem, RefreshTargetSeason, RefreshTargetEpisode} {
		query := reconcileQuery{FolderID: folderID, ScopePath: scopePath, TargetType: targetType, Seed: seed, Limit: localArtworkReconcileBatch}
		switch targetType {
		case RefreshTargetItem:
			if len(itemTypes) == 0 {
				continue
			}
			query.ItemTypes = itemTypes
		default:
			sources, err := s.localSidecarProviders(ctx, folderID, targetType)
			if err != nil {
				return nil, err
			}
			if len(sources) == 0 {
				continue
			}
		}
		found, err := s.localSidecars.ReconcileTargets(ctx, query)
		if err != nil {
			return nil, err
		}
		for _, target := range found {
			all = append(all, reconcileCandidate{targetType: targetType, reconcileTarget: target, order: reconcileOrder(target.ContentID, seed)})
		}
	}
	slices.SortFunc(all, func(a, b reconcileCandidate) int {
		return strings.Compare(a.order+a.ContentID, b.order+b.ContentID)
	})
	if len(all) > localArtworkReconcileBatch {
		all = all[:localArtworkReconcileBatch]
	}
	return all, nil
}

// reconcileOrder is the key that orders a target in a call with the seed: the
// hex MD5 of the content ID followed by the seed, which the predicate query
// computes in SQL as md5(content_id || seed).
func reconcileOrder(contentID, seed string) string {
	sum := md5.Sum([]byte(contentID + seed)) //nolint:gosec // orders targets; no security use
	return hex.EncodeToString(sum[:])
}

func (s *MetadataService) logReconcile(ctx context.Context, folderID int, target reconcileCandidate, err error) {
	switch {
	case err == nil:
		slog.DebugContext(ctx, "metadata: reconciled local artwork", "component", "metadata",
			"folder_id", folderID, "target_type", target.targetType, "content_id", target.ContentID)
	case localSidecarOnlyBusy(err):
		slog.DebugContext(ctx, "metadata: local artwork reconcile skipped a title another check is applying", "component", "metadata",
			"folder_id", folderID, "target_type", target.targetType, "content_id", target.ContentID)
	default:
		slog.WarnContext(ctx, "metadata: local artwork reconcile failed", "component", "metadata",
			"folder_id", folderID, "target_type", target.targetType, "content_id", target.ContentID, "error", err)
	}
}

// reconcileLocalItem writes the art the libraries now offer an item, through the
// same selector, lock and commit as a re-apply, with no text, identity, people,
// video or refresh bookkeeping written (the local re-apply write keeps them,
// and an artwork-only call carries none of the provider's values).
func (s *MetadataService) reconcileLocalItem(ctx context.Context, folderID int, content localSidecarContent) error {
	item, err := s.itemRepo.GetByID(ctx, content.ContentID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(item.Status), "matched") {
		return nil
	}
	sources, err := s.localSidecarProviders(ctx, folderID, providerChainContentLevel(item.Type))
	if err != nil || len(sources) == 0 {
		return err
	}
	req, imageReq, err := s.localItemRequests(ctx, item, folderID)
	if err != nil {
		return err
	}
	// Files that name another title than the item describe that title's art:
	// the library offers the item nothing, and a row with no slot records that
	// it read them, so the next check does not pick the item again. The
	// selector leaves such a library out (conflictingArtworkLibraries).
	declared, err := s.localDeclaredProviderIDs(ctx, sources, req)
	if err != nil {
		return err
	}
	conflicts, err := s.seriesLocalIdentityConflicts(ctx, declared, item)
	if err != nil {
		return err
	}
	if conflicts {
		return s.markConflictingLibrary(ctx, folderID, item.ContentID, map[string][]string{RefreshTargetItem: {item.ContentID}})
	}
	// The reconcile is best effort: a title another write holds is skipped
	// and stays a target for the next check, so it waits for no lock.
	unlock, locked, err := s.localSidecars.TryLockItem(ctx, item.ContentID)
	if err != nil {
		return err
	}
	if !locked {
		return errLocalSidecarBusy
	}
	defer unlock()
	ctx = withHeldArtworkFence(withArtworkOnly(ctx), item.ContentID)
	_, _, err = s.reapplyLocalItem(ctx, folderID, item, sources, req, imageReq, nil)
	return err
}

// markConflictingLibrary records that a library whose files name another title
// read the targets of itemID, by type (MarkArtworkObserved). It takes the
// title's lock, as every write of the title's observations does, and like the
// rest of the reconcile it tries once: a title another write holds stays a
// target for the next check.
func (s *MetadataService) markConflictingLibrary(ctx context.Context, folderID int, itemID string, targets map[string][]string) error {
	unlock, locked, err := s.localSidecars.TryLockItem(ctx, itemID)
	if err != nil {
		return err
	}
	if !locked {
		return errLocalSidecarBusy
	}
	defer unlock()
	for _, targetType := range []string{RefreshTargetItem, RefreshTargetSeason, RefreshTargetEpisode} {
		if err := s.localSidecars.MarkArtworkObserved(ctx, folderID, itemID, targetType, targets[targetType]); err != nil {
			return err
		}
	}
	return nil
}

// childReconcile holds the seasons and episodes of one series to reconcile.
type childReconcile struct {
	content  localSidecarContent
	seasons  []string
	episodes []string
}

func (g *childReconcile) add(target reconcileCandidate) {
	if target.targetType == RefreshTargetSeason {
		g.seasons = append(g.seasons, target.ContentID)
	} else {
		g.episodes = append(g.episodes, target.ContentID)
	}
}

// reconcileLocalChildren writes the art the libraries now offer the seasons and
// episodes of one series, through the child re-apply with no text written.
func (s *MetadataService) reconcileLocalChildren(ctx context.Context, folderID int, group *childReconcile) error {
	seriesID := group.content.ContentID
	series, err := s.itemRepo.GetByID(ctx, seriesID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(series.Status), "matched") {
		return nil
	}
	seasonSources, err := s.localSidecarProviders(ctx, folderID, "season")
	if err != nil {
		return err
	}
	episodeSources, err := s.localSidecarProviders(ctx, folderID, "episode")
	if err != nil {
		return err
	}
	if len(seasonSources) == 0 && len(episodeSources) == 0 {
		return nil
	}
	// The identity check the scan's child check makes: the IDs the series' files
	// declare, as recorded at its last check.
	records, err := s.localSidecars.Get(ctx, folderID, RefreshTargetItem, []string{seriesID})
	if err != nil {
		return err
	}
	conflicts := false
	if record, ok := records[seriesID]; ok {
		if conflicts, err = s.seriesLocalIdentityConflicts(ctx, record.ProviderIDs, series); err != nil {
			return err
		}
	}
	if conflicts {
		// As for an item: the library's children describe another show.
		return s.markConflictingLibrary(ctx, folderID, seriesID, map[string][]string{
			RefreshTargetSeason: group.seasons, RefreshTargetEpisode: group.episodes,
		})
	}
	childCtx, err := s.loadSeriesChildLocalContext(ctx, seriesID, folderID)
	if err != nil {
		return err
	}
	seasonIDs, episodeIDs, err := s.localSidecars.SeriesChildren(ctx, seriesID)
	if err != nil {
		return err
	}
	var seasons []int
	for number, id := range seasonIDs {
		if slices.Contains(group.seasons, id) {
			seasons = append(seasons, number)
		}
	}
	var episodes []episodeResultKey
	for key, id := range episodeIDs {
		if slices.Contains(group.episodes, id) {
			episodes = append(episodes, key)
		}
	}
	if len(seasons) == 0 && len(episodes) == 0 {
		return nil
	}
	slices.Sort(seasons)
	slices.SortFunc(episodes, func(a, b episodeResultKey) int {
		if a.seasonNumber != b.seasonNumber {
			return a.seasonNumber - b.seasonNumber
		}
		return a.episodeNumber - b.episodeNumber
	})
	// Best effort, as for an item.
	unlock, locked, err := s.localSidecars.TryLockItem(ctx, seriesID)
	if err != nil {
		return err
	}
	if !locked {
		return errLocalSidecarBusy
	}
	defer unlock()
	ctx = withHeldArtworkFence(withArtworkOnly(ctx), seriesID)
	if err := s.reapplyLocalSeriesChildren(ctx, folderID, series, childCtx, seasonSources, episodeSources, seasons, episodes); err != nil {
		return fmt.Errorf("reconciling the art of %s's seasons and episodes: %w", seriesID, err)
	}
	return nil
}
