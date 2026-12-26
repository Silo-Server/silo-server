package scanner

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// detailBaseFileColumns is the core subset of fileColumns read when building a
// batched catalog ItemDetail (including NeedsCriticalProbeRepair,
// tonemap.RevisionForFile, ResolveEditionAliases, overlays.BuildSummary, and
// audiobook chapter overrides). It drops 25 scanner-only columns, including
// the identity_json and audio_details JSONB blobs, root-claim paths,
// chapter-thumb retry state, copy-safety scan columns, and *_markers_detected_at.
// A field the detail build starts reading must be added here; the DB test
// TestDetailFilesMatchFullReadDB fails when the two reads disagree.
var detailBaseFileColumns = `id, content_id, episode_id, extra_id,
	media_folder_id, base_type,
	file_path, file_size, file_modified_at, file_hash,
	codec_video, codec_audio, resolution, audio_channels, hdr, container,
	duration, precise_duration, bitrate,
	video_tracks, audio_tracks, subtitle_tracks, external_subtitles,
	edition_raw, edition_key,
	presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total,
	multi_episode_start, multi_episode_end,
	probe_source, probe_updated_at, probe_failed_at, created_at, ` + catalog.FileHiddenByFormatSQL("media_files")

// detailMarkerColumns holds the 29 marker columns (including marker_segments
// JSONB and season_number/episode_number for MarkerFileIdentity) omitted when
// DetailFileProjection.SkipMarkers is set.
const detailMarkerColumns = `season_number, episode_number,
	intro_start, intro_end, credits_start, credits_end,
	recap_start, recap_end, preview_start, preview_end,
	marker_segments, markers_source, markers_confidence,
	intro_markers_source, intro_markers_provider, intro_markers_confidence, intro_markers_algorithm,
	credits_markers_source, credits_markers_provider, credits_markers_confidence, credits_markers_algorithm,
	recap_markers_source, recap_markers_provider, recap_markers_confidence, recap_markers_algorithm,
	preview_markers_source, preview_markers_provider, preview_markers_confidence, preview_markers_algorithm`

// detailFilesByContentIDsSQL builds the narrowed media_files SELECT query for
// ListDetailFilesByContentIDs. When SkipChapters is set, the chapters JSONB is
// replaced with a flag saying whether the file has chapters at all, so
// NeedsCriticalProbeRepair still tells probed files from unprobed ones. A JSONB
// null decodes to nil chapters in the full read, so it counts as none here too.
func detailFilesByContentIDsSQL(proj catalog.DetailFileProjection) string {
	cols := detailBaseFileColumns
	if proj.SkipChapters {
		cols += `, (chapters IS NOT NULL AND jsonb_typeof(chapters) <> 'null')`
	} else {
		cols += `, chapters`
	}
	if !proj.SkipMarkers {
		cols += `, ` + detailMarkerColumns
		if !proj.SkipMarkerThumbnails {
			cols += `, marker_thumbnails`
		}
	}
	return `SELECT ` + cols + ` FROM media_files
		WHERE content_id = ANY($1) AND missing_since IS NULL
		ORDER BY content_id ASC, id ASC`
}

func (s *mediaFileRowScan) detailDests(f *models.MediaFile, proj catalog.DetailFileProjection, hasChapters *bool) []any {
	dest := make([]any, 0, 64)
	dest = append(dest,
		&f.ID, &s.contentID, &s.episodeID, &s.extraID,
		&f.MediaFolderID, &s.baseType,
		&f.FilePath, &f.FileSize, &f.FileModifiedAt, &s.fileHash,
		&s.codecVideo, &s.codecAudio, &s.resolution, &s.audioChannels, &s.hdr, &s.container,
		&s.duration, &s.preciseDuration, &s.bitrate,
		&s.videoTracksJSON, &s.audioTracksJSON, &s.subtitleTracksJSON, &s.externalSubtitlesJSON,
		&s.editionRaw, &s.editionKey,
		&s.presentationKind, &s.presentationGroupKey, &s.presentationPartIndex, &s.presentationPartTotal,
		&s.multiEpisodeStart, &s.multiEpisodeEnd,
		&s.probeSource, &f.ProbeUpdatedAt, &f.ProbeFailedAt, &f.CreatedAt, &f.HiddenByFormat,
	)
	if proj.SkipChapters {
		dest = append(dest, hasChapters)
	} else {
		dest = append(dest, &s.chaptersJSON)
	}
	if !proj.SkipMarkers {
		dest = append(dest,
			&s.seasonNumber, &s.episodeNumber,
			&f.IntroStart, &f.IntroEnd, &f.CreditsStart, &f.CreditsEnd,
			&f.RecapStart, &f.RecapEnd, &f.PreviewStart, &f.PreviewEnd,
			&f.MarkerSegments, &f.MarkersSource, &f.MarkersConfidence,
			&f.IntroMarkersSource, &f.IntroMarkersProvider, &f.IntroMarkersConfidence, &f.IntroMarkersAlgorithm,
			&f.CreditsMarkersSource, &f.CreditsMarkersProvider, &f.CreditsMarkersConfidence, &f.CreditsMarkersAlgorithm,
			&f.RecapMarkersSource, &f.RecapMarkersProvider, &f.RecapMarkersConfidence, &f.RecapMarkersAlgorithm,
			&f.PreviewMarkersSource, &f.PreviewMarkersProvider, &f.PreviewMarkersConfidence, &f.PreviewMarkersAlgorithm,
		)
		if !proj.SkipMarkerThumbnails {
			dest = append(dest, &f.MarkerThumbnails)
		}
	}
	return dest
}

func scanDetailMediaFileRow(row pgx.Row, proj catalog.DetailFileProjection) (*models.MediaFile, error) {
	var f models.MediaFile
	var s mediaFileRowScan
	var hasChapters bool
	if err := row.Scan(s.detailDests(&f, proj, &hasChapters)...); err != nil {
		return nil, fmt.Errorf("scanning detail media file row: %w", err)
	}
	if err := s.apply(&f); err != nil {
		return nil, err
	}
	if proj.SkipChapters && hasChapters {
		// Preserve non-nil Chapters so NeedsCriticalProbeRepair sees that
		// chapters were already probed without transferring the JSONB blob.
		f.Chapters = []models.MediaChapter{}
	}
	return &f, nil
}

// ListDetailFilesByContentIDs returns media files grouped by content ID using
// the narrowed projection described by proj, excluding missing files.
func (r *FileRepository) ListDetailFilesByContentIDs(
	ctx context.Context,
	contentIDs []string,
	proj catalog.DetailFileProjection,
) (map[string][]*models.MediaFile, error) {
	grouped := make(map[string][]*models.MediaFile, len(contentIDs))
	if len(contentIDs) == 0 {
		return grouped, nil
	}

	rows, err := r.pool.Query(ctx, detailFilesByContentIDsSQL(proj), contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying detail files by content_ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		file, err := scanDetailMediaFileRow(rows, proj)
		if err != nil {
			return nil, err
		}
		grouped[file.ContentID] = append(grouped[file.ContentID], file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating detail media file rows: %w", err)
	}
	return grouped, nil
}
