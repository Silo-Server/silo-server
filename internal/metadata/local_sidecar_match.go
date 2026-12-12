package metadata

import (
	"context"
	"log/slog"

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

// matchSidecars is one initial match's view of its local sidecar files: the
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
}

// snapshotMatchSidecars takes the first stamp of an initial match: the
// fingerprints of the files its local provider is about to read, and the IDs
// they declare. It returns nil, which records nothing, when the match is not an
// initial match in a library with local providers, or when any read fails (the
// scan's first check then records the item, as it does today).
func (s *MetadataService) snapshotMatchSidecars(ctx context.Context, req ProcessRequest, contentType string, folderID int, libraryRoots []string) *matchSidecars {
	if req.Mode != ModeInitialMatch || req.Hints == nil || s.localSidecars == nil || folderID <= 0 {
		return nil
	}
	m, err := s.newMatchSidecars(ctx, req, contentType, folderID, libraryRoots)
	if err != nil {
		slog.DebugContext(ctx, "metadata: match recorded no local sidecar fingerprint", "component", "metadata",
			"folder_id", folderID, "content_id", req.ContentID, "error", err)
		return nil
	}
	if m == nil {
		// No local provider in the library: nothing to record.
		return nil
	}
	m.at(ctx, matchSidecarFirstStamp)
	return m
}

func (s *MetadataService) newMatchSidecars(ctx context.Context, req ProcessRequest, contentType string, folderID int, libraryRoots []string) (*matchSidecars, error) {
	hasProviders, err := s.libraryHasLocalSidecarProviders(ctx, folderID)
	if err != nil || !hasProviders {
		return nil, err
	}
	hints := req.Hints
	m := &matchSidecars{
		s:         s,
		folderID:  folderID,
		contentID: req.ContentID,
		isSeries:  contentType == matchContentTypeSeries,
		// The request the match's own local reads send (processInternal).
		itemReq: MetadataRequest{
			ContentType:               contentType,
			Language:                  req.Language,
			FilePath:                  hints.FilePath,
			RepresentativeFilePath:    hints.RepresentativeFilePath,
			ObservedRootPath:          hints.ObservedRootPath,
			AllGroupFilePaths:         hints.AllGroupFilePaths,
			PrimarySidecarSearchPaths: hints.PrimarySidecarSearchPaths,
		},
	}
	if m.itemSources, err = s.localSidecarProviders(ctx, folderID, providerChainContentLevel(contentType)); err != nil {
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
			hints.PrimarySidecarSearchPaths,
			append(append([]string(nil), hints.RepresentativeFilePath), hints.AllGroupFilePaths...),
			libraryRoots...,
		)
	}
	if m.first, err = m.stamp(ctx); err != nil {
		return nil, err
	}
	// The same call the scan's first check makes, after the fingerprint, so
	// the IDs are never newer than the files the stamp covers.
	if len(m.itemSources) > 0 {
		if m.declared, err = s.localDeclaredProviderIDs(ctx, m.itemSources, m.itemReq); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// stamp fingerprints the files the match's reads cover, by the walk the scan's
// check uses.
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
		return sidecarStamp{}, err
	}
	if stamp.episodes, err = localEpisodeFingerprints(ctx, m.episodeSources, m.childCtx, nil, inScope); err != nil {
		return sidecarStamp{}, err
	}
	return stamp, nil
}

// settle takes the second stamp, after the match's last provider read, and
// decides what to record. unreadable holds the levels whose local files the
// match could not read.
//
// The item stores the first stamp when the second agrees and every file was
// read; otherwise unsettledSidecarFingerprint, so the first check re-applies.
// A season or episode stores the first stamp only on the same terms, and
// otherwise nothing, because a child with no record under a recorded item is
// applied by the first check. A failed second stamp counts as a change.
func (m *matchSidecars) settle(ctx context.Context, unreadable localArtworkLevel) {
	if m == nil {
		return
	}
	m.at(ctx, matchSidecarBeforeSecondStamp)
	m.itemFingerprint = unsettledSidecarFingerprint
	second, err := m.stamp(ctx)
	if err != nil {
		slog.DebugContext(ctx, "metadata: local sidecars changed during the match; the next check re-applies", "component", "metadata",
			"folder_id", m.folderID, "content_id", m.contentID, "error", err)
		return
	}
	if unreadable&localArtworkItem == 0 && second.item == m.first.item {
		m.itemFingerprint = m.first.item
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
	return localSidecarRecord{
		FolderID:    m.folderID,
		TargetType:  RefreshTargetItem,
		ContentID:   contentID,
		ItemID:      contentID,
		Fingerprint: m.itemFingerprint,
		// Empty, so the first check always looks the item up.
		FolderDigest: "",
		ProviderIDs:  m.declared,
	}
}

// storeChildRecords records the local files of children the match created.
// A disabled level has no files to record. Mark its existing rows with the
// same empty fingerprint used for a disabled item, so enabling the level
// establishes a baseline. Never replace a record a scan stored meanwhile.
func (m *matchSidecars) storeChildRecords(ctx context.Context, series *models.MediaItem, created seriesChildWrites) {
	if m == nil || !m.itemRecorded {
		return
	}
	m.at(ctx, matchSidecarBeforeChildWrite)
	disabledLevel := len(m.seasonSources) == 0 || len(m.episodeSources) == 0
	if !disabledLevel && len(created.seasons) == 0 && len(created.episodes) == 0 {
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
	var records []localSidecarRecord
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
	if disabledLevel {
		m.addDisabledChildRecords(ctx, series.ContentID, add)
	}
	if len(records) == 0 {
		return
	}
	if err := m.s.localSidecars.Upsert(ctx, records); err != nil {
		slog.WarnContext(ctx, "metadata: storing a match's season and episode sidecar records failed", "component", "metadata",
			"folder_id", m.folderID, "content_id", series.ContentID, "error", err)
	}
}

// A disabled level can include rows from an earlier attempt or fallback
// synthesis. Only mark those with media in this library.
func (m *matchSidecars) addDisabledChildRecords(ctx context.Context, seriesID string, add func(target, id, fingerprint string)) {
	seasons, episodes, err := m.s.localSidecars.SeriesChildren(ctx, seriesID)
	if err != nil {
		slog.WarnContext(ctx, "metadata: listing children for a match's sidecar records failed", "component", "metadata",
			"folder_id", m.folderID, "content_id", seriesID, "error", err)
		return
	}
	if len(m.seasonSources) == 0 {
		for number, id := range seasons {
			if len(m.childCtx.seasonDirectoryPaths[number]) > 0 {
				add(RefreshTargetSeason, id, "")
			}
		}
	}
	if len(m.episodeSources) == 0 {
		for key, id := range episodes {
			if len(m.childCtx.episodeFilePaths[key.seasonNumber][key.episodeNumber]) > 0 {
				add(RefreshTargetEpisode, id, "")
			}
		}
	}
}

// at runs the test hook for a stage.
func (m *matchSidecars) at(ctx context.Context, stage matchSidecarStage) {
	if hook := m.s.hooks.matchSidecarStage; hook != nil {
		hook(ctx, stage)
	}
}
