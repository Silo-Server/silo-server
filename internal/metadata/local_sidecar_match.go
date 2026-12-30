package metadata

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// What a match records. A scan's first check of an item with no record stores
// the files it finds as a baseline without applying them (local_sidecar.go), so
// an edit made between a match's reads and that check would become the
// baseline and never apply. A match that moves an item to matched therefore
// records the files it read, and the next check compares against them.
//
// Two mechanisms make the record safe against any scan order:
//
//   - The item's record is written in the transaction that moves the item to
//     matched, so no scan lists the item without it.
//   - The files are fingerprinted before the match reads them and again after
//     its last read, and the first stamp is trusted only when the two agree (a
//     double read, as in a seqlock). Otherwise the item stores
//     unsettledSidecarFingerprint, which no file set hashes to, so the first
//     check re-applies.

// unsettledSidecarFingerprint is stored for an item whose files changed, or
// could not all be read, during the match. It is non-empty, because a stored ""
// means "this level had no local provider" and a check records a baseline over
// it without applying, and it is not a SHA-256 hex string, so it never equals a
// computed fingerprint.
const unsettledSidecarFingerprint = "unsettled"

// matchedBeforeDigest is the folder digest of the record a match leaves for a
// film that was already matched. The next check then applies files nobody has
// edited, so it keeps what such a match keeps: the film's identity, whatever ID
// the files declare, and text that can come from another library or an admin
// (textFromElsewhere). It is not a hex digest, so it never equals a folder's.
const matchedBeforeDigest = "matched-before"

// sidecarRecheckMark precedes the mark recheckJoinedMovie adds to a movie's
// stored fingerprint. No computed fingerprint contains it.
const sidecarRecheckMark = "+"

// sidecarReapplyMark is that mark when the version's match also wrote to the
// movie, so the check applies the files even if they are the same ones. Nothing
// follows it when no version joined and only a scheduled refresh matched the
// movie, which leaves its files to that check too (matchSidecars.fillsEmpty).
const sidecarReapplyMark = sidecarRecheckMark + "reapply:"

// marked reports whether a match left the record for the next check to use.
func (r localSidecarRecord) marked() bool {
	return r.FolderDigest == matchedBeforeDigest || strings.Contains(r.Fingerprint, sidecarRecheckMark)
}

// appliedFingerprint is the stored fingerprint without a mark.
func (r localSidecarRecord) appliedFingerprint() string {
	fingerprint, _, _ := strings.Cut(r.Fingerprint, sidecarRecheckMark)
	return fingerprint
}

// matchSidecarStage names a point of a match's sidecar record, for a test hook.
type matchSidecarStage int

const (
	// matchSidecarFirstStamp is right after the first stamp, before the match
	// reads any file.
	matchSidecarFirstStamp matchSidecarStage = iota
	// matchSidecarBeforeSecondStamp is after the match's last provider read.
	matchSidecarBeforeSecondStamp
	// matchSidecarItemCommitted is after the item's transaction committed.
	matchSidecarItemCommitted
	// matchSidecarBeforeChildWrite is before the seasons' and episodes' records
	// are stored.
	matchSidecarBeforeChildWrite
)

// seriesChildWrites are the seasons and episodes a write created from a
// provider result and wrote, by number.
type seriesChildWrites struct {
	seasons  map[int]string
	episodes map[episodeResultKey]string
}

func (w *seriesChildWrites) addSeason(number int, contentID string) {
	if w.seasons == nil {
		w.seasons = make(map[int]string)
	}
	w.seasons[number] = contentID
}

func (w *seriesChildWrites) addEpisode(seasonNumber, episodeNumber int, contentID string) {
	if w.episodes == nil {
		w.episodes = make(map[episodeResultKey]string)
	}
	w.episodes[episodeResultKey{seasonNumber, episodeNumber}] = contentID
}

// sidecarStamp is the fingerprints of the files a match's reads cover.
type sidecarStamp struct {
	item     string
	seasons  map[int]string
	episodes map[episodeResultKey]string
}

// matchSidecars is one match's view of its local sidecar files: the
// stamp taken before its reads and what it decided to record after them. A nil
// *matchSidecars records nothing: settle and storeChildRecords accept it.
type matchSidecars struct {
	s         *MetadataService
	folderID  int
	contentID string
	isSeries  bool

	itemSources, seasonSources, episodeSources localSources
	itemReq                                    MetadataRequest
	childCtx                                   seriesChildLocalContext

	first    sidecarStamp
	declared map[string]string

	// Set by settle.
	itemFingerprint string
	seasons         map[int]string
	episodes        map[episodeResultKey]string

	// itemRecorded is set once the item's transaction committed with its
	// record.
	itemRecorded bool
	// fillsEmpty is set for a scheduled refresh, which can leave the title from
	// the file name in place. The next check applies the files it read.
	fillsEmpty bool
}

// snapshotMatchSidecars takes the first stamp of a match: the fingerprints of
// the files its local provider is about to read for query, and the IDs they
// declare. It returns nil, which records nothing, in a library without local
// providers, or when any read fails (the scan's first check then records the
// item, as it does today). seen is the same view, and is also returned when a
// read failed: it still tells whether the item's own files changed
// (itemChanged).
func (s *MetadataService) snapshotMatchSidecars(ctx context.Context, contentID string, query SearchQuery, folderID int, libraryRoots []string) (record, seen *matchSidecars) {
	if s.localSidecars == nil || folderID <= 0 {
		return nil, nil
	}
	m, err := s.newMatchSidecars(ctx, contentID, query, folderID, libraryRoots)
	if err != nil {
		slog.DebugContext(ctx, "metadata: match recorded no local sidecar fingerprint", "component", "metadata",
			"folder_id", folderID, "content_id", contentID, "error", err)
		return nil, m
	}
	if m == nil {
		// No local provider in the library: nothing to record.
		return nil, nil
	}
	m.at(ctx, matchSidecarFirstStamp)
	return m, m
}

func (s *MetadataService) newMatchSidecars(ctx context.Context, contentID string, query SearchQuery, folderID int, libraryRoots []string) (*matchSidecars, error) {
	hasProviders, err := s.libraryHasLocalSidecarProviders(ctx, folderID)
	if err != nil || !hasProviders {
		return nil, err
	}
	m := &matchSidecars{
		s:         s,
		folderID:  folderID,
		contentID: contentID,
		isSeries:  query.ContentType == matchContentTypeSeries,
		// The request the match's own local reads send (processInternal).
		itemReq: MetadataRequest{
			ContentType:               query.ContentType,
			Language:                  query.Language,
			FilePath:                  query.FilePath,
			RepresentativeFilePath:    query.RepresentativeFilePath,
			ObservedRootPath:          query.ObservedRootPath,
			AllGroupFilePaths:         query.AllGroupFilePaths,
			PrimarySidecarSearchPaths: query.PrimarySidecarSearchPaths,
		},
	}
	if m.itemSources, err = s.localSidecarProviders(ctx, folderID, providerChainContentLevel(query.ContentType)); err != nil {
		return nil, err
	}
	if m.isSeries {
		if m.seasonSources, err = s.localSidecarProviders(ctx, folderID, "season"); err != nil {
			return nil, err
		}
		if m.episodeSources, err = s.localSidecarProviders(ctx, folderID, "episode"); err != nil {
			return nil, err
		}
		m.childCtx = buildSeriesChildLocalContext(
			query.PrimarySidecarSearchPaths,
			append(append([]string(nil), query.RepresentativeFilePath), query.AllGroupFilePaths...),
			libraryRoots...,
		)
	}
	if m.first, err = m.stamp(ctx); err != nil {
		return m, err
	}
	// The same call the scan's first check makes, after the fingerprint, so
	// the IDs are never newer than the files the stamp covers.
	if len(m.itemSources) > 0 {
		if m.declared, err = s.localDeclaredProviderIDs(ctx, m.itemSources, m.itemReq); err != nil {
			return m, err
		}
	}
	return m, nil
}

// stamp fingerprints the files the match's reads cover, by the walk the scan's
// check uses. When only a child's file cannot be read, it still returns the
// item's fingerprint with the error.
func (m *matchSidecars) stamp(ctx context.Context) (sidecarStamp, error) {
	var stamp sidecarStamp
	var err error
	if len(m.itemSources) > 0 {
		if stamp.item, err = itemSidecarFingerprint(ctx, m.itemSources, m.itemReq); err != nil {
			return sidecarStamp{}, err
		}
	}
	if !m.isSeries {
		return stamp, nil
	}
	inScope := func(string) bool { return true }
	if stamp.seasons, err = localSeasonFingerprints(ctx, m.seasonSources, m.childCtx, nil, inScope); err != nil {
		return stamp, err
	}
	if stamp.episodes, err = localEpisodeFingerprints(ctx, m.episodeSources, m.childCtx, nil, inScope); err != nil {
		return stamp, err
	}
	return stamp, nil
}

// itemChanged reports whether the item's files are no longer the ones the match
// was about to read, or cannot be read.
func (m *matchSidecars) itemChanged(ctx context.Context) bool {
	if m == nil || len(m.itemSources) == 0 {
		return false
	}
	now, err := itemSidecarFingerprint(ctx, m.itemSources, m.itemReq)
	return err != nil || now != m.first.item
}

// settle takes the second stamp, after the match's last provider read, and
// decides what to record. unreadable holds the levels whose local files the
// match could not read.
//
// An enabled item stores the first stamp when the second agrees and every
// file was read. Otherwise it stores unsettledSidecarFingerprint for retry.
// A disabled item keeps the empty fingerprint even if a child check fails.
// A season or episode stores the first stamp only on the same terms, and
// otherwise nothing, because a child with no record under a recorded item is
// applied by the first check. A failed second stamp counts as a change.
func (m *matchSidecars) settle(ctx context.Context, unreadable localArtworkLevel) {
	if m == nil {
		return
	}
	m.at(ctx, matchSidecarBeforeSecondStamp)
	// A failure reading children cannot invalidate a disabled item's
	// empty fingerprint. Its first check still needs to record a baseline.
	if len(m.itemSources) > 0 {
		m.itemFingerprint = unsettledSidecarFingerprint
	}
	second, err := m.stamp(ctx)
	if err != nil {
		slog.DebugContext(ctx, "metadata: local sidecars changed during the match; the next check re-applies", "component", "metadata",
			"folder_id", m.folderID, "content_id", m.contentID, "error", err)
		return
	}
	if unreadable&localArtworkItem == 0 && second.item == m.first.item {
		m.itemFingerprint = m.first.item
	}
	if m.fillsEmpty && m.itemFingerprint == m.first.item && m.itemFingerprint != "" && m.itemFingerprint != emptySidecarFingerprint {
		m.itemFingerprint += sidecarReapplyMark
	}
	if unreadable&localArtworkSeason == 0 {
		m.seasons = agreeingFingerprints(m.first.seasons, second.seasons)
	}
	if unreadable&localArtworkEpisode == 0 {
		m.episodes = agreeingFingerprints(m.first.episodes, second.episodes)
	}
	if m.itemFingerprint == unsettledSidecarFingerprint ||
		len(m.seasons) < len(m.first.seasons) || len(m.episodes) < len(m.first.episodes) {
		slog.DebugContext(ctx, "metadata: local sidecars changed during the match; the next check re-applies", "component", "metadata",
			"folder_id", m.folderID, "content_id", m.contentID)
	}
}

// agreeingFingerprints keeps the entries of first that second holds unchanged.
func agreeingFingerprints[K comparable](first, second map[K]string) map[K]string {
	agreed := make(map[K]string, len(first))
	for key, fingerprint := range first {
		if again, ok := second[key]; ok && again == fingerprint {
			agreed[key] = fingerprint
		}
	}
	return agreed
}

// itemRecord is the record the item's transaction stores for the item written
// as contentID.
func (m *matchSidecars) itemRecord(contentID string) localSidecarRecord {
	var disabled string
	if m.isSeries {
		disabled = disabledChildPrefix(m.seasonSources, m.episodeSources)
	}
	return localSidecarRecord{
		FolderID:    m.folderID,
		TargetType:  RefreshTargetItem,
		ContentID:   contentID,
		ItemID:      contentID,
		Fingerprint: m.itemFingerprint,
		// Commit the disabled levels with the item. Even if the match
		// stops before recording children, the first scan knows which
		// levels to baseline. No folder hash until that scan runs.
		FolderDigest: disabled,
		ProviderIDs:  m.declared,
	}
}

// A provider change on another node does not invalidate this node's
// chain cache. Check the saved chain only for levels off at match start.
func (m *matchSidecars) currentLocalSources(ctx context.Context, level string) (localSources, error) {
	s := m.s
	if s.chainRepo == nil || len(s.staticProviders) > 0 {
		return s.localSidecarProviders(ctx, m.folderID, level)
	}
	chain, err := ResolveChainWithChecker(ctx, m.folderID, level, s.chainRepo, s.pluginResolver, s.enabledChecker)
	if err != nil {
		return nil, err
	}
	return localSourcesInChain(chain), nil
}

// An activation scan can see the series before the match writes its
// children. Read back the rows only for newly enabled levels, after
// fallback synthesis has filled gaps in the providers' results.
func (m *matchSidecars) newlyEnabledChildren(ctx context.Context, seriesID string) ([]localSidecarChild, error) {
	var seasons, episodes localSources
	var err error
	if len(m.seasonSources) == 0 && len(m.childCtx.seasonDirectoryPaths) > 0 {
		seasons, err = m.currentLocalSources(ctx, "season")
		if err != nil {
			return nil, err
		}
	}
	if len(m.episodeSources) == 0 && len(m.childCtx.episodeFilePaths) > 0 {
		episodes, err = m.currentLocalSources(ctx, "episode")
		if err != nil {
			return nil, err
		}
	}
	if len(seasons) == 0 && len(episodes) == 0 {
		return nil, nil
	}
	seasonIDs, episodeIDs, err := m.s.localSidecars.SeriesChildren(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	return localSidecarChildren(ctx, m.folderID, seriesID, seasons, episodes, m.childCtx, seasonIDs, episodeIDs, func(string) bool { return true })
}

// storeChildRecords records the local files of children the match created.
// Never replace a record a scan stored meanwhile.
func (m *matchSidecars) storeChildRecords(ctx context.Context, series *models.MediaItem, created seriesChildWrites) {
	if m == nil || !m.itemRecorded {
		return
	}
	m.at(ctx, matchSidecarBeforeChildWrite)
	disabled := disabledChildPrefix(m.seasonSources, m.episodeSources)
	if disabled == "" && len(created.seasons) == 0 && len(created.episodes) == 0 {
		return
	}
	// A series whose files name another title applies none of its seasons or
	// episodes, so none is recorded (the check does the same).
	if conflicts, err := m.s.seriesLocalIdentityConflicts(ctx, m.declared, series); err != nil || conflicts {
		if err != nil {
			slog.WarnContext(ctx, "metadata: storing a match's season and episode sidecar records failed", "component", "metadata",
				"folder_id", m.folderID, "content_id", series.ContentID, "error", err)
		}
		return
	}
	children, err := m.newlyEnabledChildren(ctx, series.ContentID)
	var records []localSidecarRecord
	for _, child := range children {
		child.record.Baseline = true
		records = append(records, child.record)
	}
	add := func(target, id, fingerprint string) {
		records = append(records, localSidecarRecord{
			FolderID: m.folderID, TargetType: target, ContentID: id,
			ItemID: series.ContentID, Fingerprint: fingerprint, Baseline: true,
		})
	}
	for number, id := range created.seasons {
		if fingerprint, ok := m.seasons[number]; ok {
			add(RefreshTargetSeason, id, fingerprint)
		}
	}
	for key, id := range created.episodes {
		if fingerprint, ok := m.episodes[key]; ok {
			add(RefreshTargetEpisode, id, fingerprint)
		}
	}
	if len(records) > 0 {
		err = errors.Join(err, m.s.localSidecars.Upsert(ctx, records))
	}
	if err == nil {
		return
	}
	// A scan may have settled the folder digest before the rows appeared.
	// Retry activation even when no file changes. Leave a newer item alone.
	if disabled != "" {
		err = errors.Join(err, m.s.localSidecars.AdvanceFolderDigest(ctx, m.folderID, series.ContentID, m.itemFingerprint, disabled))
	}
	slog.WarnContext(ctx, "metadata: storing a match's season and episode sidecar records failed", "component", "metadata",
		"folder_id", m.folderID, "content_id", series.ContentID, "error", err)
}

// at runs the test hook for a stage.
func (m *matchSidecars) at(ctx context.Context, stage matchSidecarStage) {
	if hook := m.s.hooks.matchSidecarStage; hook != nil {
		hook(ctx, stage)
	}
}
