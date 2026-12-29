package handlers

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

// splitSeriesMatch separates the selected library only for a different
// identity. Confirming a match across libraries keeps one shared series.
func (h *AdminSplitHandler) splitSeriesMatch(ctx context.Context, source *models.MediaItem, folderID int, ids map[string]string) (string, error) {
	folders, err := (&PoolFolderLookup{Pool: h.pool}).GetFolderIDsForItem(ctx, source.ContentID)
	if err != nil {
		return "", err
	}
	if !slices.Contains(folders, folderID) {
		return "", errInvalidMatchLibrary
	}
	if len(folders) < 2 {
		return "", nil
	}

	choice, err := h.metadata.PrepareSeriesMatch(ctx, source, folderID, folders, ids)
	if errors.Is(err, metadata.ErrAmbiguousSeriesMatch) {
		return "", apiError(http.StatusConflict, "conflict", "The selected provider cannot separate this library from the shared series")
	}
	if err != nil || choice == nil {
		return "", err
	}
	files, err := h.loadItemFiles(ctx, source.ContentID)
	if err != nil {
		return "", err
	}
	selected := slices.DeleteFunc(files, func(f splitFile) bool { return f.MediaFolderID != folderID })
	if len(selected) == 0 {
		return "", errInvalidMatchLibrary
	}
	if choice.VerifiedIDs != nil {
		// Identify must use the same IDs that selected the destination.
		clear(ids)
		maps.Copy(ids, choice.VerifiedIDs)
	}
	target := splitTarget{
		contentID:   choice.ContentID,
		itemType:    source.Type,
		providerIDs: ids,
		created:     !choice.Existing,
		matchPlugin: choice.Provider,
		relatedIDs:  maps.Clone(choice.RelatedIDs),
		title:       choice.Title,
		year:        choice.Year,
	}
	if target.contentID == "" {
		target.contentID = contentid.ForLocal(selected[0].FilePath)
	}
	if target.contentID == source.ContentID {
		return "", errInvalidMatchLibrary
	}
	// A title-only override denotes an intentionally unmatched split.
	_, anchored := contentid.ForSeries(contentid.ProviderIDs{Tvdb: ids["tvdb"], Tmdb: ids["tmdb"], Imdb: ids["imdb"]})
	req := AdminSplitRequest{FileIDs: splitFileIDs(selected), PersistOverride: &anchored}
	// Reuse the split's path check when the first file anchors a new local ID.
	req.Target.Unmatched = choice.ContentID == ""
	result, err := h.moveSplit(ctx, source, target, req, reattribute.HistoryModeEvidence, folderID)
	return result.TargetContentID, err
}

func splitFileIDs(files []splitFile) []int {
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	return ids
}

// The selection must still cover this library and leave a playable source.
// The split transaction has locked the selected files and both parents.
func checkMatchSelection(ctx context.Context, tx pgx.Tx, sourceID string, folderID int, files []splitFile) error {
	for _, f := range files {
		if f.MediaFolderID != folderID {
			return errInvalidMatchLibrary
		}
	}
	var current, other bool
	var total int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE media_folder_id=$2),
		       count(*) FILTER (WHERE media_folder_id=$2 AND missing_since IS NULL)>0,
		       count(*) FILTER (WHERE media_folder_id<>$2 AND missing_since IS NULL)>0
		FROM media_files WHERE content_id=$1`, sourceID, folderID).Scan(&total, &current, &other); err != nil {
		return err
	}
	if total != len(files) || !current || !other {
		return apiError(http.StatusConflict, "conflict", "The match requires available files in both the selected library and another library")
	}
	return nil
}

func checkMatchProvider(ctx context.Context, tx pgx.Tx, sourceID string, folderID int, target *splitTarget) error {
	conflict := apiError(http.StatusConflict, "conflict", "Library provider settings changed or are busy. Retry the match.")
	exclusive, err := metadata.SeriesProviderExclusiveTx(ctx, tx, sourceID, folderID, target.matchPlugin, target.relatedIDs)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return conflict
	}
	if err != nil {
		return err
	}
	if !exclusive {
		return conflict
	}
	return nil
}

// Re-read a pre-existing destination after locking it. A concurrent
// correction may have changed the owner since the provider lookup.
func checkMatchOwner(ctx context.Context, tx pgx.Tx, target splitTarget) error {
	var stored map[string]string
	err := tx.QueryRow(ctx, `
		SELECT jsonb_build_object('tvdb',COALESCE(i.tvdb_id,''),'tmdb',COALESCE(i.tmdb_id,''),'imdb',COALESCE(i.imdb_id,''))
		       || COALESCE((SELECT jsonb_object_agg(provider,provider_id) FROM media_item_provider_ids WHERE content_id=i.content_id),'{}'::jsonb)
		FROM media_items i WHERE i.content_id=$1`, target.contentID).Scan(&stored)
	if err != nil {
		return err
	}
	if id := stored[target.matchPlugin]; id != "" && id != target.providerIDs[target.matchPlugin] {
		return apiError(http.StatusConflict, "conflict", "The destination series already has a different ID for the selected provider")
	}
	if !catalog.IdentityProviderIDsContradict(target.itemType, target.providerIDs, stored) {
		for key, id := range target.providerIDs {
			if stored[key] == id && (key == target.matchPlugin || slices.Contains(contentid.AnchorPrecedence(target.itemType), key)) {
				return nil
			}
		}
	}
	return errors.New("series provider owner changed during match")
}

// A file still awaiting its first match has no competing owner. Its group
// must follow the corrected files so the matcher finds the new series.
func moveMatchClaims(ctx context.Context, tx pgx.Tx, sourceID string, target splitTarget, folderID int) error {
	if _, err := tx.Exec(ctx, `
		UPDATE media_item_groups g SET content_id=$1,last_seen_at=now()
		WHERE g.media_folder_id=$2 AND g.content_id=$3
		  AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_folder_id=g.media_folder_id
		    AND f.group_key_version=g.group_key_version AND f.content_group_key=g.content_group_key
		    AND f.content_id=$1)
		  AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.media_folder_id=g.media_folder_id
		    AND f.group_key_version=g.group_key_version AND f.content_group_key=g.content_group_key
		    AND f.content_id <> $1 AND f.missing_since IS NULL)`, target.contentID, folderID, sourceID); err != nil {
		return err
	}
	if err := catalog.MarkIdentityChosenTx(ctx, tx, target.contentID); err != nil {
		return err
	}
	if target.matchPlugin == "" {
		return nil
	}
	// Move only this exact provider identity. Other IDs, edits and aliases
	// remain with the original show. A concurrent third owner aborts the move.
	key := target.matchPlugin
	tag, err := tx.Exec(ctx, `UPDATE media_item_provider_ids SET content_id=$1,updated_at=now()
		WHERE content_id=$2 AND provider=$3 AND provider_id=$4`, target.contentID, sourceID, key, target.providerIDs[key])
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// The source did not own this exact claim. Its aliases and related
		// IDs may belong to a different series, even if one cross-ID agrees.
		return ensureMatchProvider(ctx, tx, target)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_item_aliases WHERE content_id=$1 AND provider=$2`, sourceID, key); err != nil {
		return err
	}
	for provider, id := range target.relatedIDs {
		if _, err := tx.Exec(ctx, `UPDATE media_item_provider_ids SET content_id=$1,updated_at=now()
			WHERE content_id=$2 AND provider=$3 AND provider_id=$4
			  AND NOT EXISTS (SELECT 1 FROM media_item_provider_ids WHERE content_id=$1 AND provider=$3)`, target.contentID, sourceID, provider, id); err != nil {
			return err
		}
	}
	return nil
}

// ensureMatchProvider accepts the destination's own ID or claims a free
// one. A concurrent third owner must never lose its claim.
func ensureMatchProvider(ctx context.Context, tx pgx.Tx, target splitTarget) error {
	key := target.matchPlugin
	tag, err := tx.Exec(ctx, `
		INSERT INTO media_item_provider_ids(content_id,item_type,provider,provider_id)
		VALUES ($1,'series',$2,$3)
		ON CONFLICT (item_type,provider,provider_id) DO UPDATE SET updated_at=now()
		WHERE media_item_provider_ids.content_id=$1`, target.contentID, key, target.providerIDs[key])
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return apiError(http.StatusConflict, "conflict", "The selected provider ID now belongs to another series")
	}
	return nil
}
