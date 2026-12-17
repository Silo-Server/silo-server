package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/contentid"
)

// pinnedUnmatchedBySplit reports whether an admin split deliberately left
// contentID unmatched. Split Versions writes an identity override for the
// files it moves; for an unmatched target that override forces no provider
// ID. Split Versions is the only writer of media_identity_overrides (the
// library Root Override feature uses media_root_overrides), so a providerless
// row there means an unmatched split; a new writer must keep that true.
//
// A locally matched movie still needs its pin. Otherwise a later refresh
// could match the source's title or folder tag.
// Identify can leave a local content ID when only a specialist provider
// knows the movie. Its choice releases the pin even in that case.
func (s *MetadataService) pinnedUnmatchedBySplit(ctx context.Context, contentID string) (pinned, wholeRoots bool, err error) {
	contentID = strings.TrimSpace(contentID)
	if s == nil || s.dbPool == nil || contentID == "" {
		return false, false, nil
	}
	return splitPin(ctx, s.dbPool, contentID)
}

// A locally matched split keeps its pin while every file is missing, as on an
// offline mount: a refresh would otherwise search by its title and could merge
// it back into the movie it was split from. Only present files supply local
// metadata, so such a split has no whole roots.
func splitPin(ctx context.Context, db rowQuerier, contentID string) (pinned, wholeRoots bool, err error) {
	err = db.QueryRow(ctx, `
		SELECT COALESCE(bool_and(o.id IS NOT NULL), false),
		       COALESCE(bool_and(mf.missing_since IS NULL AND o.scope = 'root' AND NOT EXISTS (
		           SELECT 1 FROM media_files sibling
		           WHERE sibling.media_folder_id = mf.media_folder_id
		             AND sibling.observed_root_path = mf.observed_root_path
		             AND sibling.missing_since IS NULL AND sibling.extra_id IS NULL
		             AND sibling.content_id IS DISTINCT FROM mi.content_id
		       )), false)
		FROM media_items mi
		JOIN media_files mf ON mf.content_id = mi.content_id
		LEFT JOIN media_identity_overrides o ON o.media_folder_id = mf.media_folder_id
		  AND o.forced_tmdb_id = '' AND o.forced_imdb_id = '' AND o.forced_tvdb_id = ''
		  AND ((o.scope = 'root' AND o.root_path = mf.observed_root_path)
		    OR (o.scope = 'file' AND o.file_path = mf.file_path))
		WHERE mi.content_id = $1
		  AND (mf.missing_since IS NULL OR (mi.status = 'matched' AND NOT EXISTS (
		      SELECT 1 FROM media_files present
		      WHERE present.content_id = mi.content_id AND present.missing_since IS NULL)))
		  AND (lower(trim(mi.status)) IN ('pending', 'unmatched', 'ambiguous')
		    OR ($2 AND mi.type = 'movie' AND mi.status = 'matched' AND mi.identity_chosen_at IS NULL
		        AND COALESCE(mi.tmdb_id,'') = '' AND COALESCE(mi.imdb_id,'') = '' AND COALESCE(mi.tvdb_id,'') = ''))
	`, contentID, contentid.IsLocal(contentID)).Scan(&pinned, &wholeRoots)
	if err != nil {
		return false, false, fmt.Errorf("checking split identity pin for %s: %w", contentID, err)
	}
	return pinned, wholeRoots, nil
}

var errSplitChanged = errors.New("split movie changed while reading local metadata")

type splitMovieRead struct {
	status       string
	folderID     int
	files, roots []string
}

// Identify can move the row while a scan reads the NFO. Lock the original
// row and check its ownership before the upsert can recreate or replace it.
func guardSplitMovie(ctx context.Context, tx pgx.Tx, id string, read *splitMovieRead) error {
	var found bool
	err := tx.QueryRow(ctx, `SELECT true FROM media_items
		WHERE content_id = $1 AND status = $2 AND type = 'movie' AND match_ignored_at IS NULL
		AND COALESCE(tmdb_id,'') = '' AND COALESCE(imdb_id,'') = '' AND COALESCE(tvdb_id,'') = ''
		FOR UPDATE`, id, read.status).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return errSplitChanged
	}
	if err != nil {
		return err
	}
	// The split can still own whole roots after losing the one that
	// supplied the metadata. Hold the files through commit so a scanner
	// cannot mark one missing after we validate its ownership. Split Versions
	// locks files before the movie, so never wait for files while holding it.
	var ownsPaths bool
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(array_agg(file_path::text) @> $3::text[]
		   AND array_agg(observed_root_path::text) @> COALESCE($4::text[], '{}'), false)
		FROM (
			SELECT file_path, observed_root_path
			FROM media_files
			WHERE content_id = $1 AND ($2 = 0 OR media_folder_id = $2) AND missing_since IS NULL
			ORDER BY id FOR SHARE NOWAIT
		) AS owned
	`, id, read.folderID, read.files, read.roots).Scan(&ownsPaths)
	if err != nil {
		return splitLockError(err)
	}
	if !ownsPaths {
		return errSplitChanged
	}
	// A scanner entering the root holds a key-share lock on the override.
	// Yield to a scanner already writing the root: it may need our file rows.
	// Recheck ownership in a fresh statement after taking the locks.
	if _, err := tx.Exec(ctx, `
		SELECT o.id FROM media_identity_overrides o
		JOIN media_files mf ON mf.media_folder_id = o.media_folder_id
		  AND mf.observed_root_path = o.root_path
		WHERE mf.content_id = $1 AND mf.missing_since IS NULL AND o.scope = 'root'
		ORDER BY o.id FOR UPDATE OF o NOWAIT
	`, id); err != nil {
		return splitLockError(err)
	}
	pinned, roots, err := splitPin(ctx, tx, id)
	if err != nil {
		return err
	}
	if !pinned || !roots {
		return errSplitChanged
	}
	return nil
}

func splitLockError(err error) error {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return errSplitChanged
	}
	return err
}

// processPinnedMovie applies local metadata to a whole-root movie split.
// A file split shares its folder with the original movie. Only a whole
// root can safely use that folder's NFO and artwork.
func (s *MetadataService) processPinnedMovie(ctx context.Context, req ProcessRequest) (*ProcessResult, error) {
	skipped := &ProcessResult{ContentID: req.ContentID, Pinned: true}
	folderID := parseProcessFolderID(req.FolderID)
	manual := req.Mode == ModeManualRefresh
	if !contentid.IsLocal(req.ContentID) || (!manual && folderID <= 0) {
		return skipped, nil
	}
	item, err := s.itemRepo.GetByID(ctx, req.ContentID)
	if err != nil {
		return nil, err
	}
	if item.Type != matchContentTypeMovie || (manual && !isConfirmedOwnershipStatus(item.Status)) || (!manual && !isProvisionalOwnershipStatus(item.Status)) {
		return skipped, nil
	}
	sources, err := s.localSidecarProviders(ctx, folderID, item.Type)
	if err != nil || len(sources) == 0 {
		return skipped, err
	}
	local, images, err := s.localItemRequests(ctx, item, folderID)
	if err != nil {
		return nil, err
	}
	if manual {
		local.Language, images.Language = req.Language, req.Language
	} else {
		req.Mode = ModeInitialMatch
		req.Hints = &MatchHints{
			FilePath:                  local.FilePath,
			RepresentativeFilePath:    local.RepresentativeFilePath,
			ObservedRootPath:          local.ObservedRootPath,
			AllGroupFilePaths:         local.AllGroupFilePaths,
			PrimarySidecarSearchPaths: local.PrimarySidecarSearchPaths,
		}
		req.sidecarMatch = s.snapshotMatchSidecars(ctx, req, item.Type, folderID, nil)
	}
	outcome, _, err := s.applyLocalItem(ctx, folderID, item, sources, local, images, nil, &req)
	if errors.Is(err, errSplitChanged) {
		return skipped, nil
	}
	if err != nil || outcome != localReapplyMerged {
		return skipped, err
	}
	return &ProcessResult{ContentID: req.ContentID, Updated: true}, nil
}

// A provider ID might name the very movie the admin split away.
// Only an ID-free document can establish a local match.
func (s *MetadataService) persistSplitMovie(ctx context.Context, req ProcessRequest, result *MetadataResult, images []RemoteImage, declared map[string]string) (localReapplyOutcome, map[string]string, error) {
	if len(declared) > 0 || !hasSplitMovieMetadata(result) {
		return localReapplyNone, nil, nil
	}
	req.sidecarMatch.settle(ctx, 0)
	if _, err := s.mergeAndPersist(ctx, req, result, images, nil, nil, matchContentTypeMovie); err != nil {
		return localReapplyNone, nil, err
	}
	return localReapplyMerged, nil, nil
}

// splitPinForFile reports whether an unmatched split's identity override
// covers filePath, and whether that override covers its whole observed root.
// Such a root keeps its provider tag in the folder name, and the source item
// can still hold its ownership claims, so both would resolve new files there
// back to the item it was split from. Only a root-wide pin means every file
// at the root belongs to the split target; a file-scope pin comes from a
// partial split whose root still holds the source's own files.
func (s *MetadataService) splitPinForFile(ctx context.Context, folderID int, observedRootPath, filePath string) (pinned, rootWide bool, err error) {
	if s == nil || s.dbPool == nil || folderID <= 0 {
		return false, false, nil
	}
	var fileScope bool
	if err := s.dbPool.QueryRow(ctx, `
		SELECT
			COALESCE(bool_or(o.scope = 'root'), false),
			COALESCE(bool_or(o.scope = 'file'), false)
		FROM media_identity_overrides o
		WHERE o.media_folder_id = $1
		  AND o.forced_tmdb_id = ''
		  AND o.forced_imdb_id = ''
		  AND o.forced_tvdb_id = ''
		  AND (
			(o.scope = 'root' AND o.root_path = $2 AND $2 <> '') OR
			(o.scope = 'file' AND o.file_path = $3 AND $3 <> '')
		  )
	`, folderID, observedRootPath, filePath).Scan(&rootWide, &fileScope); err != nil {
		return false, false, fmt.Errorf("checking split identity pin for %s: %w", observedRootPath, err)
	}
	return rootWide || fileScope, rootWide, nil
}

type splitSelection struct {
	rejected map[string]string
	denied   bool
}

// Metadata and artwork have independent search orders. Check each version's
// identity before either search so a higher-priority NFO cannot hide another
// movie's standalone poster.
func (s *MetadataService) filterSplitSources(ctx context.Context, id string, folderID int, req *MetadataRequest, images *ImageRequest, skipDenied bool) (splitSelection, error) {
	// With one file in a verified folder, both searches already use the
	// same source. The regular declared-ID check covers that case.
	if len(req.AllGroupFilePaths) == 1 && len(req.PrimarySidecarSearchPaths) == 1 {
		return splitSelection{}, nil
	}
	lister, ok := s.fileRepo.(metadataContentFileLister)
	if !ok {
		return splitSelection{}, errSplitChanged
	}
	versions, err := lister.GetByContentID(ctx, id)
	if err != nil {
		return splitSelection{}, err
	}
	scope := itemChainScopeFolders(ctx)
	if folderID > 0 {
		scope = []int{folderID}
	}
	var selection splitSelection
	rejected := map[string]string{}
	var files, roots []string
	for _, file := range versions {
		if file == nil || !slices.Contains(req.AllGroupFilePaths, file.FilePath) {
			continue
		}
		if !slices.Contains(scope, file.MediaFolderID) {
			continue
		}
		sources, err := s.localSidecarProviders(ctx, file.MediaFolderID, req.ContentType)
		if err != nil {
			return splitSelection{}, err
		}
		if len(sources) == 0 {
			continue
		}
		one := *req
		one.FilePath, one.RepresentativeFilePath = file.FilePath, file.FilePath
		one.AllGroupFilePaths = []string{file.FilePath}
		one.ObservedRootPath, one.PrimarySidecarSearchPaths = "", nil
		if slices.Contains(req.PrimarySidecarSearchPaths, file.ObservedRootPath) {
			one.ObservedRootPath = file.ObservedRootPath
			one.PrimarySidecarSearchPaths = []string{file.ObservedRootPath}
		}
		ids, hasDocument, err := localDocumentIdentity(ctx, sources, one)
		if skipDenied && localSidecarDenied(err) {
			selection.denied = true
			continue
		}
		if err != nil {
			return splitSelection{}, err
		}
		// In a folder unsafe for directory lookup, only a file-specific
		// document can vouch for a standalone poster.
		if len(ids) != 0 {
			addDeclaredProviderIDs(rejected, ids)
		} else if hasDocument || one.ObservedRootPath != "" {
			if len(files) == 0 {
				req.ObservedRootPath = one.ObservedRootPath
			}
			files = append(files, file.FilePath)
			roots = append(roots, one.PrimarySidecarSearchPaths...)
		}
	}
	req.AllGroupFilePaths = files
	if len(files) == 0 {
		selection.rejected = rejected
		return selection, nil
	}
	req.FilePath, req.RepresentativeFilePath = files[0], files[0]
	req.PrimarySidecarSearchPaths = compactUniqueFilePaths(roots)
	images.RepresentativeFilePath, images.AllGroupFilePaths = files[0], files
	images.PrimarySidecarSearchPaths = req.PrimarySidecarSearchPaths
	return selection, nil
}

// A split can reject the first document and read a later version.
// Select the same files for change detection, identity and artwork.
// If every candidate conflicts, keep the rejected IDs for the baseline.
func (s *MetadataService) selectSidecarFiles(ctx context.Context, folderID int, id string, req *MetadataRequest) (splitSelection, error) {
	if req.ContentType != matchContentTypeMovie || len(req.AllGroupFilePaths) <= 1 || !contentid.IsLocal(id) {
		return splitSelection{}, nil
	}
	pinned, whole, err := s.pinnedUnmatchedBySplit(ctx, id)
	if err != nil || !pinned || !whole {
		return splitSelection{}, err
	}
	return s.filterSplitSources(ctx, id, folderID, req, &ImageRequest{}, true)
}

func (s *MetadataService) localItemFingerprint(ctx context.Context, folderID int, id string, sources localSources, req MetadataRequest, folderDigest *string) (string, error) {
	selection, err := s.selectSidecarFiles(ctx, folderID, id, &req)
	if err != nil {
		return "", err
	}
	// Permission changes leave the directory listing unchanged. Apply
	// readable versions now, but check the denied ones again next scan.
	if selection.denied && folderDigest != nil {
		*folderDigest = ""
	}
	if selection.rejected != nil {
		return emptySidecarFingerprint, nil
	}
	return itemSidecarFingerprint(ctx, sources, req)
}

func (s *MetadataService) localDeclaredProviderIDs(ctx context.Context, folderID int, id string, providers localSources, req MetadataRequest) (map[string]string, error) {
	selection, err := s.selectSidecarFiles(ctx, folderID, id, &req)
	if err != nil || selection.rejected != nil {
		return selection.rejected, err
	}
	ids, _, err := localDocumentIdentity(ctx, providers, req)
	return ids, err
}
