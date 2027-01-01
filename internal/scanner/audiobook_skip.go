package scanner

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// audiobookSkipBatchSize bounds how many physical audiobook candidates are
// prefetched per batch during an audiobook scan (each candidate's alias roots
// are loaded together), keeping memory and snapshot age independent of library
// size (mirroring ebookSkipBatchSize).
const audiobookSkipBatchSize = 500

// audiobookSkipFile is the lightweight scalar projection of a present
// media_files row (plus its linked media_items and book_info_files fields)
// needed to decide whether an audiobook folder can be skipped without
// reading full JSONB payloads.
type audiobookSkipFile struct {
	canonicalRootPath      string
	contentID              string
	filePath               string
	fileSize               int64
	fileModifiedAt         *time.Time
	presentationKind       string
	presentationPartTotal  int
	editionKey             string
	baseType               string
	codecVideo             string
	codecAudio             string
	hasVideoTracks         bool
	hasAudioTracks         bool
	hasNonImageVideoTracks bool
	hasChapters            bool
	audioDetailsCurrent    bool
	malformedJSONB         bool
	itemExists             bool
	itemTitle              string
	itemStatus             string
	infoFingerprint        string
}

func (f audiobookSkipFile) hasLegacyAttachedPictureVideo() bool {
	return models.AudioOnlyProbeFacts{
		BaseType:               f.baseType,
		CodecVideo:             f.codecVideo,
		CodecAudio:             f.codecAudio,
		HasVideoTracks:         f.hasVideoTracks,
		HasAudioTracks:         f.hasAudioTracks,
		HasNonImageVideoTracks: f.hasNonImageVideoTracks,
	}.HasLegacyAttachedPictureVideo()
}

func skipFileFromMediaFile(mf *models.MediaFile) audiobookSkipFile {
	facts := mf.AudioOnlyProbeFacts()
	return audiobookSkipFile{
		canonicalRootPath:      mf.CanonicalRootPath,
		contentID:              mf.ContentID,
		filePath:               mf.FilePath,
		fileSize:               mf.FileSize,
		fileModifiedAt:         mf.FileModifiedAt,
		presentationKind:       mf.PresentationKind,
		presentationPartTotal:  mf.PresentationPartTotal,
		editionKey:             mf.EditionKey,
		baseType:               facts.BaseType,
		codecVideo:             facts.CodecVideo,
		codecAudio:             facts.CodecAudio,
		hasVideoTracks:         facts.HasVideoTracks,
		hasAudioTracks:         facts.HasAudioTracks,
		hasNonImageVideoTracks: facts.HasNonImageVideoTracks,
		hasChapters:            len(mf.Chapters) > 0,
		audioDetailsCurrent:    mf.AudioDetails != nil && mf.AudioDetails.Version >= models.AudioFileDetailsVersion,
	}
}

// audiobookSkipState maps each observed_root_path in a successfully loaded
// batch to its present media_files skip rows.
type audiobookSkipState map[string][]audiobookSkipFile

// Matches Go's unicode.IsSpace set (with \x0b for vertical tab; PostgreSQL
// E'...' does not recognize \v and would treat it as literal 'v').
const pgUnicodeSpaces = `E' \t\n\r\f\x0b\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'`

const audiobookSkipStateSQL = `
	SELECT mf.observed_root_path,
	       COALESCE(mf.canonical_root_path, ''),
	       COALESCE(mf.content_id, ''),
	       mf.file_path,
	       COALESCE(mf.file_size, -1),
	       mf.file_modified_at,
	       COALESCE(mf.presentation_kind, ''),
	       COALESCE(mf.presentation_part_total, 0),
	       COALESCE(mf.edition_key, ''),
	       COALESCE(mf.base_type, ''),
	       COALESCE(mf.codec_video, ''),
	       COALESCE(mf.codec_audio, ''),
	       CASE WHEN jsonb_typeof(mf.video_tracks) = 'array' THEN jsonb_array_length(mf.video_tracks) > 0 ELSE FALSE END,
	       CASE WHEN jsonb_typeof(mf.audio_tracks) = 'array' THEN jsonb_array_length(mf.audio_tracks) > 0 ELSE FALSE END,
	       CASE WHEN jsonb_typeof(mf.video_tracks) = 'array' THEN EXISTS (
	           SELECT 1
	           FROM jsonb_array_elements(mf.video_tracks) AS video_track(track)
	           WHERE lower(btrim(COALESCE(track->>'codec', ''), ` + pgUnicodeSpaces + `))
	                 NOT IN ('mjpeg', 'jpeg', 'png', 'webp', 'gif', 'bmp')
	       ) ELSE FALSE END,
	       CASE WHEN jsonb_typeof(mf.chapters) = 'array' THEN jsonb_array_length(mf.chapters) > 0 ELSE FALSE END,
	       CASE
	           WHEN jsonb_typeof(mf.audio_details) = 'object'
	            AND jsonb_typeof(mf.audio_details->'version') = 'number'
	            AND (mf.audio_details->>'version') ~ '^-?[0-9]+$'
	           THEN (mf.audio_details->>'version')::numeric >= $3::numeric
	            AND (mf.audio_details->>'version')::numeric <= 9223372036854775807::numeric
	           ELSE FALSE
	       END,
	       (
	           CASE
	               WHEN mf.video_tracks IS NULL OR jsonb_typeof(mf.video_tracks) = 'null' THEN FALSE
	               WHEN jsonb_typeof(mf.video_tracks) <> 'array' THEN TRUE
	               ELSE EXISTS (
	                   SELECT 1
	                   FROM jsonb_array_elements(mf.video_tracks) AS elem(v)
	                   WHERE jsonb_typeof(elem.v) <> 'object'
	                      OR (elem.v ? 'codec' AND jsonb_typeof(elem.v->'codec') NOT IN ('string', 'null'))
	               )
	           END
	           OR CASE
	               WHEN mf.audio_tracks IS NULL OR jsonb_typeof(mf.audio_tracks) = 'null' THEN FALSE
	               WHEN jsonb_typeof(mf.audio_tracks) <> 'array' THEN TRUE
	               ELSE EXISTS (
	                   SELECT 1
	                   FROM jsonb_array_elements(mf.audio_tracks) AS elem(v)
	                   WHERE jsonb_typeof(elem.v) <> 'object'
	               )
	           END
	           OR CASE
	               WHEN mf.chapters IS NULL OR jsonb_typeof(mf.chapters) = 'null' THEN FALSE
	               WHEN jsonb_typeof(mf.chapters) <> 'array' THEN TRUE
	               ELSE EXISTS (
	                   SELECT 1
	                   FROM jsonb_array_elements(mf.chapters) AS elem(v)
	                   WHERE jsonb_typeof(elem.v) <> 'object'
	               )
	           END
	       ),
	       mi.content_id IS NOT NULL,
	       COALESCE(mi.title, ''),
	       COALESCE(mi.status, ''),
	       COALESCE(b.fingerprint, '')
	FROM media_files mf
	LEFT JOIN media_items mi ON mi.content_id = mf.content_id
	LEFT JOIN book_info_files b
	  ON b.media_folder_id = mf.media_folder_id
	 AND b.root_path = mf.observed_root_path
	WHERE mf.media_folder_id = $1
	  AND mf.observed_root_path = ANY($2)
	  AND mf.missing_since IS NULL`

// loadAudiobookSkipState prefetches lightweight scalar skip-check rows for one
// batch of observed_root_path values inside folderID. On error it returns
// (nil, err) so callers never mistake a failed read for missing folders.
func (r *FileRepository) loadAudiobookSkipState(ctx context.Context, folderID int, roots []string) (audiobookSkipState, error) {
	rows, err := r.pool.Query(ctx, audiobookSkipStateSQL, folderID, roots, models.AudioFileDetailsVersion)
	if err != nil {
		return nil, fmt.Errorf("preload audiobook skip state: %w", err)
	}
	defer rows.Close()

	state := make(audiobookSkipState, len(roots))
	for rows.Next() {
		var root string
		var file audiobookSkipFile
		if err := rows.Scan(
			&root,
			&file.canonicalRootPath,
			&file.contentID,
			&file.filePath,
			&file.fileSize,
			&file.fileModifiedAt,
			&file.presentationKind,
			&file.presentationPartTotal,
			&file.editionKey,
			&file.baseType,
			&file.codecVideo,
			&file.codecAudio,
			&file.hasVideoTracks,
			&file.hasAudioTracks,
			&file.hasNonImageVideoTracks,
			&file.hasChapters,
			&file.audioDetailsCurrent,
			&file.malformedJSONB,
			&file.itemExists,
			&file.itemTitle,
			&file.itemStatus,
			&file.infoFingerprint,
		); err != nil {
			return nil, fmt.Errorf("read audiobook skip state: %w", err)
		}
		state[root] = append(state[root], file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read audiobook skip state: %w", err)
	}
	return state, nil
}

// audiobookSkipFilesMatch reports whether existing rows for one book folder
// match the audio files on disk one-for-one on path, size, and mtime, share a
// single canonical root and content ID, have intact presentation/edition
// metadata, carry current audio details and non-legacy tracks, and (for
// multipart books) have chapters on every part.
//
// Comparison uses sameFileModifiedAt for mtime to absorb sub-second precision
// differences between filesystem reads.
//
// Every part of a multi-file book carries the chapter the scanner synthesized
// for it. Earlier builds let playback's probe repair erase those, so a part
// without chapters is reprocessed to restore them. A part probed before
// per-file audio details were stored, or before the probe's current
// models.AudioFileDetailsVersion, is reprocessed once to record them.
//
// A previous scan may have retired an ignored part without rebuilding the
// remaining files' presentation. Matching sizes and mtimes do not make that
// incomplete multipart book safe to skip. A single-file book carries no
// presentation or edition; earlier builds' filename variant pass could leave
// both behind, so rebuild such a book once.
func audiobookSkipFilesMatch(existing []audiobookSkipFile, physical string, onDisk []audiobookDiskFile) (string, bool) {
	if len(existing) == 0 || len(existing) != len(onDisk) {
		return "", false
	}
	contentID := existing[0].contentID
	if contentID == "" {
		return "", false
	}
	byPath := make(map[string]audiobookSkipFile, len(existing))
	for _, mf := range existing {
		if mf.canonicalRootPath != physical || mf.contentID != contentID {
			return "", false
		}
		if mf.malformedJSONB || mf.hasLegacyAttachedPictureVideo() || !mf.audioDetailsCurrent {
			return "", false
		}
		if len(existing) == 1 {
			if mf.presentationKind != "" || mf.editionKey != "" {
				return "", false
			}
		} else if !mf.hasChapters || mf.presentationKind != audiobookMultipartKind || mf.presentationPartTotal != len(existing) {
			return "", false
		}
		byPath[mf.filePath] = mf
	}
	for _, d := range onDisk {
		mf, ok := byPath[d.Path]
		if !ok {
			return "", false
		}
		if mf.fileSize != d.Size {
			return "", false
		}
		if mf.fileModifiedAt == nil || !sameFileModifiedAt(mf.fileModifiedAt, d.ModTime) {
			return "", false
		}
	}
	return contentID, true
}
