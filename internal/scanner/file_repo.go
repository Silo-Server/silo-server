package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
	"github.com/Silo-Server/silo-server/internal/scanbatch"
)

// Sentinel errors for file repository operations.
var (
	ErrFileNotFound        = errors.New("media file not found")
	errScanIdentityChanged = errors.New("file identity changed during scan")
	// ErrFileChanged means a media file's bytes changed since a reader saw
	// them (FileRevision), so a result made from them is not written.
	ErrFileChanged       = errors.New("media file changed since it was read")
	ErrStaleMarkerUpdate = errors.New("marker inputs changed since they were read")
	// ErrStaleCopySafetyScan reports that a multi-PPS verdict was computed from
	// a generation of the file the row no longer holds — it was rewritten (or
	// removed) while the scan ran. The verdict is not wrong, it just describes
	// bytes nobody is serving any more, so it must not overwrite the row and
	// must not be pushed at live sessions.
	ErrStaleCopySafetyScan = errors.New("copy-safety verdict superseded by a newer generation of the file")
	// ErrFileMoved reports a stale link write after a scan moved the file
	// or converted it from a primary file to an extra.
	ErrFileMoved = errors.New("media file moved since it was read")
)

// FileRepository provides CRUD operations for the media_files table.
type FileRepository struct {
	pool *pgxpool.Pool
}

type fileQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type RawMatchBacklogMode string

const (
	RawMatchBacklogGeneric   RawMatchBacklogMode = "generic"
	RawMatchBacklogNonSeries RawMatchBacklogMode = "non_series"
	RawMatchBacklogMixed     RawMatchBacklogMode = "mixed"
)

// Pool returns the underlying connection pool (used by tests).
func (r *FileRepository) Pool() *pgxpool.Pool { return r.pool }

// NewFileRepository creates a new FileRepository backed by the given pool.
func NewFileRepository(pool *pgxpool.Pool) *FileRepository {
	return &FileRepository{pool: pool}
}

// fileColumns is the list of columns returned by all SELECT queries.
const fileColumns = `id, content_id, episode_id, extra_id, season_number, episode_number,
	media_folder_id, canonical_root_path, observed_root_path, content_group_key, group_key_version,
	base_title, base_year, base_type, identity_confidence, identity_json,
	file_path, file_size, file_modified_at, file_hash,
	codec_video, codec_audio, resolution, audio_channels, hdr, container,
	duration, precise_duration, audio_details, bitrate, video_tracks, audio_tracks, subtitle_tracks, external_subtitles, chapters, marker_thumbnails,
	chapter_thumbnail_retry_after, chapter_thumbnail_failure_count, chapter_thumbnail_last_error,
	intro_start, intro_end, credits_start, credits_end, recap_start, recap_end, preview_start, preview_end, marker_segments, markers_source, markers_confidence,
	intro_markers_source, intro_markers_provider, intro_markers_confidence, intro_markers_algorithm, intro_markers_detected_at,
	credits_markers_source, credits_markers_provider, credits_markers_confidence, credits_markers_algorithm, credits_markers_detected_at,
	recap_markers_source, recap_markers_provider, recap_markers_confidence, recap_markers_algorithm, recap_markers_detected_at,
	preview_markers_source, preview_markers_provider, preview_markers_confidence, preview_markers_algorithm, preview_markers_detected_at,
	edition_raw, edition_key, edition_confidence, edition_source,
	presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total,
	multi_episode_start, multi_episode_end,
	multiple_pps, multiple_pps_scan_size, multiple_pps_scan_mtime,
	probe_source, probe_updated_at, probe_failed_at, match_attempted_at, missing_since,
	first_seen_scan_run_id, created_at, updated_at`

const overlayFileColumns = `content_id, episode_id, media_folder_id, file_path,
	codec_video, codec_audio, resolution, audio_channels, hdr, container,
	video_tracks, audio_tracks, subtitle_tracks, external_subtitles, edition_key`

// mfOverlayFileColumns is overlayFileColumns qualified with the "mf" alias.
const mfOverlayFileColumns = `mf.content_id, mf.episode_id, mf.media_folder_id, mf.file_path,
	mf.codec_video, mf.codec_audio, mf.resolution, mf.audio_channels, mf.hdr, mf.container,
	mf.video_tracks, mf.audio_tracks, mf.subtitle_tracks, mf.external_subtitles, mf.edition_key`

// mfEpisodeListFileColumns adds what a season's episode list shows for each
// version beyond its overlay badges: the file ID, the size, the probe
// timestamps MediaFile.ProbeRejected reads, and the episode range that folds
// a multi-episode file's later episodes into its row.
const mfEpisodeListFileColumns = mfOverlayFileColumns + `,
	mf.id, mf.file_size, mf.probe_updated_at, mf.probe_failed_at,
	COALESCE(mf.multi_episode_start, 0), COALESCE(mf.multi_episode_end, 0)`

// mfFileColumns qualifies every column with the "mf" alias for use in JOIN queries
// where unqualified "id" would be ambiguous.
const mfFileColumns = `mf.id, mf.content_id, mf.episode_id, mf.extra_id, mf.season_number, mf.episode_number,
	mf.media_folder_id, mf.canonical_root_path, mf.observed_root_path, mf.content_group_key, mf.group_key_version,
	mf.base_title, mf.base_year, mf.base_type, mf.identity_confidence, mf.identity_json,
	mf.file_path, mf.file_size, mf.file_modified_at, mf.file_hash,
	mf.codec_video, mf.codec_audio, mf.resolution, mf.audio_channels, mf.hdr, mf.container,
	mf.duration, mf.precise_duration, mf.audio_details, mf.bitrate, mf.video_tracks, mf.audio_tracks, mf.subtitle_tracks, mf.external_subtitles, mf.chapters, mf.marker_thumbnails,
	mf.chapter_thumbnail_retry_after, mf.chapter_thumbnail_failure_count, mf.chapter_thumbnail_last_error,
	mf.intro_start, mf.intro_end, mf.credits_start, mf.credits_end, mf.recap_start, mf.recap_end, mf.preview_start, mf.preview_end, mf.marker_segments, mf.markers_source, mf.markers_confidence,
	mf.intro_markers_source, mf.intro_markers_provider, mf.intro_markers_confidence, mf.intro_markers_algorithm, mf.intro_markers_detected_at,
	mf.credits_markers_source, mf.credits_markers_provider, mf.credits_markers_confidence, mf.credits_markers_algorithm, mf.credits_markers_detected_at,
	mf.recap_markers_source, mf.recap_markers_provider, mf.recap_markers_confidence, mf.recap_markers_algorithm, mf.recap_markers_detected_at,
	mf.preview_markers_source, mf.preview_markers_provider, mf.preview_markers_confidence, mf.preview_markers_algorithm, mf.preview_markers_detected_at,
	mf.edition_raw, mf.edition_key, mf.edition_confidence, mf.edition_source,
	mf.presentation_kind, mf.presentation_group_key, mf.presentation_part_index, mf.presentation_part_total,
	mf.multi_episode_start, mf.multi_episode_end,
	mf.multiple_pps, mf.multiple_pps_scan_size, mf.multiple_pps_scan_mtime,
	mf.probe_source, mf.probe_updated_at, mf.probe_failed_at, mf.match_attempted_at, mf.missing_since,
	mf.first_seen_scan_run_id, mf.created_at, mf.updated_at`

func derefVal[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// mediaFileRowScan holds nullable scalar and raw JSONB scan buffers for one
// full media_files row before decoding into models.MediaFile.
type mediaFileRowScan struct {
	contentID, episodeID, extraID                        *string
	seasonNumber, episodeNumber                          *int
	canonicalRootPath, observedRootPath, contentGroupKey *string
	groupKeyVersion, baseYear                            *int
	baseTitle, baseType, identityConfidence              *string
	identityJSON                                         []byte
	fileHash                                             *string
	codecVideo, codecAudio, resolution, container        *string
	audioChannels, duration, bitrate                     *int
	preciseDuration                                      *float64
	audioDetailsJSON                                     []byte
	hdr                                                  *bool
	videoTracksJSON, audioTracksJSON, subtitleTracksJSON []byte
	externalSubtitlesJSON, chaptersJSON                  []byte
	chapterThumbnailFailureCount                         *int
	chapterThumbnailLastError                            *string
	editionRaw, editionKey, editionSource                *string
	presentationKind, presentationGroupKey               *string
	presentationPartIndex, presentationPartTotal         *int
	multiEpisodeStart, multiEpisodeEnd                   *int
	probeSource, firstSeenScanRunID                      *string
}

// dests returns scan destinations matching the column order of fileColumns.
func (s *mediaFileRowScan) dests(f *models.MediaFile) []any {
	return []any{
		&f.ID, &s.contentID, &s.episodeID, &s.extraID, &s.seasonNumber, &s.episodeNumber,
		&f.MediaFolderID, &s.canonicalRootPath, &s.observedRootPath, &s.contentGroupKey, &s.groupKeyVersion,
		&s.baseTitle, &s.baseYear, &s.baseType, &s.identityConfidence, &s.identityJSON,
		&f.FilePath, &f.FileSize, &f.FileModifiedAt, &s.fileHash,
		&s.codecVideo, &s.codecAudio, &s.resolution, &s.audioChannels, &s.hdr, &s.container,
		&s.duration, &s.preciseDuration, &s.audioDetailsJSON, &s.bitrate, &s.videoTracksJSON, &s.audioTracksJSON, &s.subtitleTracksJSON, &s.externalSubtitlesJSON, &s.chaptersJSON, &f.MarkerThumbnails,
		&f.ChapterThumbnailRetryAfter, &s.chapterThumbnailFailureCount, &s.chapterThumbnailLastError,
		&f.IntroStart, &f.IntroEnd, &f.CreditsStart, &f.CreditsEnd, &f.RecapStart, &f.RecapEnd, &f.PreviewStart, &f.PreviewEnd, &f.MarkerSegments, &f.MarkersSource, &f.MarkersConfidence,
		&f.IntroMarkersSource, &f.IntroMarkersProvider, &f.IntroMarkersConfidence, &f.IntroMarkersAlgorithm, &f.IntroMarkersDetectedAt,
		&f.CreditsMarkersSource, &f.CreditsMarkersProvider, &f.CreditsMarkersConfidence, &f.CreditsMarkersAlgorithm, &f.CreditsMarkersDetectedAt,
		&f.RecapMarkersSource, &f.RecapMarkersProvider, &f.RecapMarkersConfidence, &f.RecapMarkersAlgorithm, &f.RecapMarkersDetectedAt,
		&f.PreviewMarkersSource, &f.PreviewMarkersProvider, &f.PreviewMarkersConfidence, &f.PreviewMarkersAlgorithm, &f.PreviewMarkersDetectedAt,
		&s.editionRaw, &s.editionKey, &f.EditionConfidence, &s.editionSource,
		&s.presentationKind, &s.presentationGroupKey, &s.presentationPartIndex, &s.presentationPartTotal,
		&s.multiEpisodeStart, &s.multiEpisodeEnd,
		&f.MultiplePPS, &f.MultiplePPSScanSize, &f.MultiplePPSScanMtime,
		&s.probeSource, &f.ProbeUpdatedAt, &f.ProbeFailedAt, &f.MatchAttemptedAt, &f.MissingSince,
		&s.firstSeenScanRunID, &f.CreatedAt, &f.UpdatedAt,
	}
}

func (s *mediaFileRowScan) apply(f *models.MediaFile) error {
	f.ContentID = derefVal(s.contentID)
	f.EpisodeID = derefVal(s.episodeID)
	f.ExtraID = derefVal(s.extraID)
	f.SeasonNumber = derefVal(s.seasonNumber)
	f.EpisodeNumber = derefVal(s.episodeNumber)
	f.CanonicalRootPath = derefVal(s.canonicalRootPath)
	f.ObservedRootPath = derefVal(s.observedRootPath)
	f.ContentGroupKey = derefVal(s.contentGroupKey)
	f.GroupKeyVersion = derefVal(s.groupKeyVersion)
	f.BaseTitle = derefVal(s.baseTitle)
	f.BaseYear = derefVal(s.baseYear)
	f.BaseType = derefVal(s.baseType)
	f.IdentityConfidence = derefVal(s.identityConfidence)
	if len(s.identityJSON) > 0 {
		f.IdentityJSON = append([]byte(nil), s.identityJSON...)
	}
	f.FileHash = derefVal(s.fileHash)
	f.CodecVideo = derefVal(s.codecVideo)
	f.CodecAudio = derefVal(s.codecAudio)
	f.Resolution = derefVal(s.resolution)
	f.AudioChannels = derefVal(s.audioChannels)
	f.HDR = derefVal(s.hdr)
	f.Container = derefVal(s.container)
	f.Duration = derefVal(s.duration)
	f.PreciseDuration = derefVal(s.preciseDuration)
	f.Bitrate = derefVal(s.bitrate)
	f.ChapterThumbnailFailureCount = derefVal(s.chapterThumbnailFailureCount)
	f.ChapterThumbnailLastError = derefVal(s.chapterThumbnailLastError)
	f.ProbeSource = derefVal(s.probeSource)
	f.EditionRaw = derefVal(s.editionRaw)
	f.EditionKey = derefVal(s.editionKey)
	f.EditionSource = derefVal(s.editionSource)
	f.PresentationKind = derefVal(s.presentationKind)
	f.PresentationGroupKey = derefVal(s.presentationGroupKey)
	f.FirstSeenScanRunID = derefVal(s.firstSeenScanRunID)
	f.PresentationPartIndex = derefVal(s.presentationPartIndex)
	f.PresentationPartTotal = derefVal(s.presentationPartTotal)
	f.MultiEpisodeStart = derefVal(s.multiEpisodeStart)
	f.MultiEpisodeEnd = derefVal(s.multiEpisodeEnd)

	if len(s.videoTracksJSON) > 0 {
		if err := json.Unmarshal(s.videoTracksJSON, &f.VideoTracks); err != nil {
			return fmt.Errorf("unmarshaling video_tracks: %w", err)
		}
	}
	if f.VideoTracks == nil {
		f.VideoTracks = []models.VideoTrack{}
	}

	if len(s.audioTracksJSON) > 0 {
		if err := json.Unmarshal(s.audioTracksJSON, &f.AudioTracks); err != nil {
			return fmt.Errorf("unmarshaling audio_tracks: %w", err)
		}
	}
	if f.AudioTracks == nil {
		f.AudioTracks = []models.AudioTrack{}
	}

	// Unmarshal reuses slice elements. Start fresh so omitted subtitle
	// fields cannot inherit a previous file's flags or stream index.
	f.SubtitleTracks, f.ExternalSubtitles = nil, nil
	if len(s.subtitleTracksJSON) > 0 {
		if err := json.Unmarshal(s.subtitleTracksJSON, &f.SubtitleTracks); err != nil {
			return fmt.Errorf("unmarshaling subtitle_tracks: %w", err)
		}
	}
	if f.SubtitleTracks == nil {
		f.SubtitleTracks = []models.SubtitleTrack{}
	}

	if len(s.externalSubtitlesJSON) > 0 {
		if err := json.Unmarshal(s.externalSubtitlesJSON, &f.ExternalSubtitles); err != nil {
			return fmt.Errorf("unmarshaling external_subtitles: %w", err)
		}
	}
	if f.ExternalSubtitles == nil {
		f.ExternalSubtitles = []models.ExternalSubtitle{}
	}

	if len(s.chaptersJSON) > 0 {
		if err := json.Unmarshal(s.chaptersJSON, &f.Chapters); err != nil {
			return fmt.Errorf("unmarshaling chapters: %w", err)
		}
	}

	if len(s.audioDetailsJSON) > 0 {
		f.AudioDetails = &models.AudioFileDetails{}
		if err := json.Unmarshal(s.audioDetailsJSON, f.AudioDetails); err != nil {
			return fmt.Errorf("unmarshaling audio_details: %w", err)
		}
	}

	return nil
}

// scanMediaFileRow decodes one full media_files row into a *models.MediaFile.
// wrapScanErr transforms row.Scan errors (e.g. mapping pgx.ErrNoRows and adding
// caller-specific context) while JSONB unmarshal errors from apply return as-is.
func scanMediaFileRow(row pgx.Row, wrapScanErr func(error) error) (*models.MediaFile, error) {
	var f models.MediaFile
	var s mediaFileRowScan
	if err := row.Scan(s.dests(&f)...); err != nil {
		return nil, wrapScanErr(err)
	}
	if err := s.apply(&f); err != nil {
		return nil, err
	}
	return &f, nil
}

// scanMediaFile scans a single row into a *models.MediaFile.
func scanMediaFile(row pgx.Row) (*models.MediaFile, error) {
	return scanMediaFileRow(row, func(err error) error {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFileNotFound
		}
		return fmt.Errorf("scanning media file: %w", err)
	})
}

// scanMediaFiles scans multiple rows into a []*models.MediaFile slice.
func scanMediaFiles(rows pgx.Rows) ([]*models.MediaFile, error) {
	var files []*models.MediaFile
	for rows.Next() {
		f, err := scanMediaFileRow(rows, func(err error) error {
			return fmt.Errorf("scanning media file row: %w", err)
		})
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media file rows: %w", err)
	}
	return files, nil
}

func scanOverlayMediaFiles(rows pgx.Rows) ([]*models.MediaFile, error) {
	return scanOverlayMediaFilesWith(rows, nil)
}

// scanEpisodeListMediaFiles scans rows selected with mfEpisodeListFileColumns.
func scanEpisodeListMediaFiles(rows pgx.Rows) ([]*models.MediaFile, error) {
	return scanOverlayMediaFilesWith(rows, func(f *models.MediaFile) []any {
		return []any{&f.ID, &f.FileSize, &f.ProbeUpdatedAt, &f.ProbeFailedAt, &f.MultiEpisodeStart, &f.MultiEpisodeEnd}
	})
}

// scanOverlayMediaFilesWith scans the overlay columns followed by the
// destinations extra returns for each file, if any.
func scanOverlayMediaFilesWith(rows pgx.Rows, extra func(*models.MediaFile) []any) ([]*models.MediaFile, error) {
	var files []*models.MediaFile
	for rows.Next() {
		var f models.MediaFile
		var contentID, episodeID, filePath, codecVideo, codecAudio, resolution, container, editionKey *string
		var audioChannels *int
		var hdr *bool
		var videoTracksJSON, audioTracksJSON, subtitleTracksJSON, externalSubtitlesJSON []byte

		dest := []any{
			&contentID,
			&episodeID,
			&f.MediaFolderID,
			&filePath,
			&codecVideo,
			&codecAudio,
			&resolution,
			&audioChannels,
			&hdr,
			&container,
			&videoTracksJSON,
			&audioTracksJSON,
			&subtitleTracksJSON,
			&externalSubtitlesJSON,
			&editionKey,
		}
		if extra != nil {
			dest = append(dest, extra(&f)...)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scanning overlay media file: %w", err)
		}

		f.ContentID = stringPtrValue(contentID)
		f.EpisodeID = stringPtrValue(episodeID)
		f.FilePath = stringPtrValue(filePath)
		f.CodecVideo = stringPtrValue(codecVideo)
		f.CodecAudio = stringPtrValue(codecAudio)
		f.Resolution = stringPtrValue(resolution)
		f.Container = stringPtrValue(container)
		f.EditionKey = stringPtrValue(editionKey)
		if audioChannels != nil {
			f.AudioChannels = *audioChannels
		}
		if hdr != nil {
			f.HDR = *hdr
		}

		if len(videoTracksJSON) > 0 {
			if err := json.Unmarshal(videoTracksJSON, &f.VideoTracks); err != nil {
				return nil, fmt.Errorf("unmarshaling overlay video_tracks: %w", err)
			}
		}
		if len(audioTracksJSON) > 0 {
			if err := json.Unmarshal(audioTracksJSON, &f.AudioTracks); err != nil {
				return nil, fmt.Errorf("unmarshaling overlay audio_tracks: %w", err)
			}
		}
		if len(subtitleTracksJSON) > 0 {
			if err := json.Unmarshal(subtitleTracksJSON, &f.SubtitleTracks); err != nil {
				return nil, fmt.Errorf("unmarshaling overlay subtitle_tracks: %w", err)
			}
		}
		if len(externalSubtitlesJSON) > 0 {
			if err := json.Unmarshal(externalSubtitlesJSON, &f.ExternalSubtitles); err != nil {
				return nil, fmt.Errorf("unmarshaling overlay external_subtitles: %w", err)
			}
		}

		files = append(files, &f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating overlay media file rows: %w", err)
	}
	return files, nil
}

func stringPtrValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// serializeJSONB stores nil slices as SQL NULL and empty slices as [].
func serializeJSONB(v any) ([]byte, error) {
	var data []byte
	var err error
	switch v.(type) {
	case []models.SubtitleTrack, []models.ExternalSubtitle:
		// Missing subtitle fields decode to their zero values. Keep the
		// model tags intact for playback fixtures and preserve explicit
		// false values on video tracks, where absence means unchecked.
		data, err = jsonv2.Marshal(v, json.DefaultOptionsV1(), jsonv2.OmitZeroStructFields(true))
	default:
		data, err = json.Marshal(v)
	}
	if err != nil {
		return nil, err
	}
	// Treat "null" as nil to store NULL in the JSONB column.
	if string(data) == "null" {
		return nil, nil
	}
	return data, nil
}

// Upsert inserts or updates a media file by file_path (ON CONFLICT DO UPDATE).
// Returns the resulting row.
func (r *FileRepository) Upsert(ctx context.Context, mf models.MediaFile) (*models.MediaFile, error) {
	return r.upsertWithQueryer(ctx, r.pool, mf)
}

// UpsertTx inserts or updates a media file inside the caller's transaction.
// Audiobook folder scans use this to commit the item and all of its parts as
// one unit instead of leaving half-indexed books when one file write fails.
func (r *FileRepository) UpsertTx(ctx context.Context, tx pgx.Tx, mf models.MediaFile) (*models.MediaFile, error) {
	if tx == nil {
		return nil, fmt.Errorf("media file upsert: nil transaction")
	}
	return r.upsertWithQueryer(ctx, tx, mf)
}

// UpsertBatchTx queues media-file upserts on one transaction and sends them as
// a single PostgreSQL batch. This keeps multipart audiobook reconciliation
// atomic while reducing one client/server round trip per part.
func (r *FileRepository) UpsertBatchTx(ctx context.Context, tx pgx.Tx, files []models.MediaFile) error {
	if tx == nil {
		return fmt.Errorf("media file batch upsert: nil transaction")
	}
	if len(files) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for i := range files {
		args, err := fileUpsertArgs(ctx, files[i])
		if err != nil {
			return err
		}
		batch.Queue(fileUpsertSQL, args...)
	}
	results := tx.SendBatch(ctx, batch)
	defer results.Close()
	for range files {
		if _, err := results.Exec(); err != nil {
			return fmt.Errorf("media file batch upsert: %w", err)
		}
	}
	return nil
}

// LockByPathsTx locks the media_files rows at paths, in id order, within the
// caller's transaction. A paths entry with no row locks nothing.
func (r *FileRepository) LockByPathsTx(ctx context.Context, tx pgx.Tx, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM media_files
		WHERE file_path = ANY($1)
		ORDER BY id
		FOR NO KEY UPDATE
	`, paths); err != nil {
		return fmt.Errorf("locking media files: %w", err)
	}
	return nil
}

func (r *FileRepository) upsertWithQueryer(ctx context.Context, queryer fileQueryer, mf models.MediaFile) (*models.MediaFile, error) {
	args, err := fileUpsertArgs(ctx, mf)
	if err != nil {
		return nil, err
	}
	return scanMediaFile(queryer.QueryRow(ctx, fileUpsertSQL+" RETURNING "+fileColumns, args...))
}

func fileUpsertArgs(ctx context.Context, mf models.MediaFile) ([]any, error) {
	subtitleTracksJSON, err := serializeJSONB(mf.SubtitleTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling subtitle_tracks: %w", err)
	}

	externalSubtitlesJSON, err := serializeJSONB(mf.ExternalSubtitles)
	if err != nil {
		return nil, fmt.Errorf("marshaling external_subtitles: %w", err)
	}
	videoTracksJSON, err := serializeJSONB(mf.VideoTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling video_tracks: %w", err)
	}
	audioTracksJSON, err := serializeJSONB(mf.AudioTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling audio_tracks: %w", err)
	}
	chaptersJSON, err := serializeJSONB(mf.Chapters)
	if err != nil {
		return nil, fmt.Errorf("marshaling chapters: %w", err)
	}
	audioDetailsJSON, err := serializeJSONB(mf.AudioDetails)
	if err != nil {
		return nil, fmt.Errorf("marshaling audio_details: %w", err)
	}

	groupKeyVersion, identityConfidence, identityJSON := identityColumnDefaults(mf)

	return []any{
		nilIfEmpty(mf.ContentID),
		nilIfEmpty(mf.EpisodeID),
		nilIfEmpty(mf.ExtraID),
		nilIfZero(mf.SeasonNumber),
		nilIfZero(mf.EpisodeNumber),
		mf.MediaFolderID,
		mf.CanonicalRootPath,
		mf.ObservedRootPath,
		mf.ContentGroupKey,
		groupKeyVersion,
		mf.BaseTitle,
		mf.BaseYear,
		mf.BaseType,
		identityConfidence,
		identityJSON,
		mf.FilePath,
		mf.FileSize,
		mf.FileModifiedAt,
		nilIfEmpty(mf.FileHash),
		nilIfEmpty(mf.CodecVideo),
		nilIfEmpty(mf.CodecAudio),
		nilIfEmpty(mf.Resolution),
		nilIfZero(mf.AudioChannels),
		mf.HDR,
		nilIfEmpty(mf.Container),
		nilIfZero(mf.Duration),
		nilIfZero(mf.Bitrate),
		videoTracksJSON,
		audioTracksJSON,
		subtitleTracksJSON,
		externalSubtitlesJSON,
		chaptersJSON,
		mf.IntroStart,
		mf.IntroEnd,
		mf.CreditsStart,
		mf.CreditsEnd,
		mf.MarkersSource,
		mf.MarkersConfidence,
		mf.EditionRaw,
		mf.EditionKey,
		mf.EditionConfidence,
		mf.EditionSource,
		mf.PresentationKind,
		mf.PresentationGroupKey,
		nilIfZero(mf.PresentationPartIndex),
		nilIfZero(mf.PresentationPartTotal),
		nilIfZero(mf.MultiEpisodeStart),
		nilIfZero(mf.MultiEpisodeEnd),
		nilIfEmpty(mf.ProbeSource),
		mf.ProbeUpdatedAt,
		mf.MissingSince,
		nilIfEmpty(scanbatch.RunID(ctx)),
		mf.ProbeFailedAt,
		nilIfZeroFloat(mf.PreciseDuration),
		audioDetailsJSON,
		// Only new rows inherit the refresh. A rescan cannot take over
		// the job ID already recorded when the file was unlinked.
		nilIfEmpty(scanbatch.RefreshJobID(ctx)),
	}, nil
}

const fileUpsertInsert = `INSERT INTO media_files (
		content_id, episode_id, extra_id, season_number, episode_number,
		media_folder_id, canonical_root_path, observed_root_path, content_group_key, group_key_version,
		base_title, base_year, base_type, identity_confidence, identity_json,
		file_path, file_size, file_modified_at, file_hash,
		codec_video, codec_audio, resolution, audio_channels, hdr, container,
		duration, bitrate, video_tracks, audio_tracks, subtitle_tracks, external_subtitles, chapters,
		intro_start, intro_end, credits_start, credits_end, markers_source, markers_confidence,
		edition_raw, edition_key, edition_confidence, edition_source,
		presentation_kind, presentation_group_key, presentation_part_index, presentation_part_total,
		multi_episode_start, multi_episode_end,
		probe_source, probe_updated_at, missing_since, first_seen_scan_run_id, probe_failed_at,
		precise_duration, audio_details, refresh_unlink_job_id
	)`

const fileUpsertValues = ` VALUES (
		$1, $2, $3, $4, $5,
		$6, $7, $8, $9, $10,
		$11, $12, $13, $14, $15,
		$16, $17, $18, $19,
		$20, $21, $22, $23, $24, $25,
		$26, $27, $28, $29, $30, $31, $32,
		$33, $34, $35, $36, $37, $38,
		$39, $40, $41, $42,
		$43, $44, $45, $46,
		$47, $48,
		$49, $50, $51, $52, $53,
		$54, $55, $56
	)`

const fileUpsertConflict = `
	ON CONFLICT (file_path) DO UPDATE SET
		content_id = CASE
			WHEN EXCLUDED.extra_id IS NOT NULL THEN NULL
			ELSE COALESCE(EXCLUDED.content_id, media_files.content_id)
		END,
		episode_id = CASE
			WHEN EXCLUDED.extra_id IS NOT NULL THEN NULL
			ELSE COALESCE(EXCLUDED.episode_id, media_files.episode_id)
		END,
		extra_id = EXCLUDED.extra_id,
		season_number = CASE
			WHEN EXCLUDED.extra_id IS NOT NULL THEN NULL
			ELSE COALESCE(EXCLUDED.season_number, media_files.season_number)
		END,
		episode_number = CASE
			WHEN EXCLUDED.extra_id IS NOT NULL THEN NULL
			ELSE COALESCE(EXCLUDED.episode_number, media_files.episode_number)
		END,
		media_folder_id = EXCLUDED.media_folder_id,
		canonical_root_path = EXCLUDED.canonical_root_path,
		observed_root_path = EXCLUDED.observed_root_path,
		content_group_key = EXCLUDED.content_group_key,
		group_key_version = EXCLUDED.group_key_version,
		base_title = EXCLUDED.base_title,
		base_year = EXCLUDED.base_year,
		base_type = EXCLUDED.base_type,
		identity_confidence = EXCLUDED.identity_confidence,
		identity_json = EXCLUDED.identity_json,
		file_size = EXCLUDED.file_size,
		file_modified_at = EXCLUDED.file_modified_at,
		file_hash = EXCLUDED.file_hash,
		codec_video = EXCLUDED.codec_video,
		codec_audio = EXCLUDED.codec_audio,
		resolution = EXCLUDED.resolution,
		audio_channels = EXCLUDED.audio_channels,
		hdr = EXCLUDED.hdr,
		container = EXCLUDED.container,
		duration = EXCLUDED.duration,
		precise_duration = EXCLUDED.precise_duration,
		audio_details = EXCLUDED.audio_details,
		bitrate = EXCLUDED.bitrate,
		video_tracks = EXCLUDED.video_tracks,
		audio_tracks = EXCLUDED.audio_tracks,
		subtitle_tracks = EXCLUDED.subtitle_tracks,
		external_subtitles = EXCLUDED.external_subtitles,
		chapters = EXCLUDED.chapters,
		edition_raw = EXCLUDED.edition_raw,
		edition_key = EXCLUDED.edition_key,
		edition_confidence = EXCLUDED.edition_confidence,
		edition_source = EXCLUDED.edition_source,
		presentation_kind = EXCLUDED.presentation_kind,
		presentation_group_key = EXCLUDED.presentation_group_key,
		presentation_part_index = EXCLUDED.presentation_part_index,
		presentation_part_total = EXCLUDED.presentation_part_total,
		multi_episode_start = EXCLUDED.multi_episode_start,
		multi_episode_end = EXCLUDED.multi_episode_end,
		probe_source = EXCLUDED.probe_source,
		probe_updated_at = EXCLUDED.probe_updated_at,
		-- A successful probe clears the rejection and a new rejection
		-- replaces it. A write that carries neither (the probe was skipped,
		-- timed out, or could not read the file) keeps the stored rejection
		-- while the bytes it describes are unchanged; changed bytes drop it.
		-- media_files.* here are the row's values before this update.
		probe_failed_at = CASE
			WHEN EXCLUDED.probe_updated_at IS NOT NULL THEN NULL
			WHEN EXCLUDED.probe_failed_at IS NOT NULL THEN EXCLUDED.probe_failed_at
			WHEN media_files.file_size IS NOT DISTINCT FROM EXCLUDED.file_size
				AND date_trunc('microseconds', media_files.file_modified_at)
					IS NOT DISTINCT FROM date_trunc('microseconds', EXCLUDED.file_modified_at)
				THEN media_files.probe_failed_at
			ELSE NULL
		END,
		-- The chapter thumbnail hold describes the bytes it failed on, so
		-- changed bytes start it over, as for a probe rejection (#5559).
		chapter_thumbnail_retry_after = CASE
			WHEN media_files.file_size IS NOT DISTINCT FROM EXCLUDED.file_size
				AND date_trunc('microseconds', media_files.file_modified_at)
					IS NOT DISTINCT FROM date_trunc('microseconds', EXCLUDED.file_modified_at)
				THEN media_files.chapter_thumbnail_retry_after
			ELSE NULL
		END,
		chapter_thumbnail_failure_count = CASE
			WHEN media_files.file_size IS NOT DISTINCT FROM EXCLUDED.file_size
				AND date_trunc('microseconds', media_files.file_modified_at)
					IS NOT DISTINCT FROM date_trunc('microseconds', EXCLUDED.file_modified_at)
				THEN media_files.chapter_thumbnail_failure_count
			ELSE 0
		END,
		chapter_thumbnail_last_error = CASE
			WHEN media_files.file_size IS NOT DISTINCT FROM EXCLUDED.file_size
				AND date_trunc('microseconds', media_files.file_modified_at)
					IS NOT DISTINCT FROM date_trunc('microseconds', EXCLUDED.file_modified_at)
				THEN media_files.chapter_thumbnail_last_error
			ELSE NULL
		END,
		match_suppressed_at = NULL,
		missing_since = NULL,
		-- A file written onto a retitle's stand-in is a real file now.
		stand_in_for_file_id = NULL,
		updated_at = NOW()`

const fileUpsertSQL = fileUpsertInsert + fileUpsertValues + fileUpsertConflict

// scanFileUpsertSQL shares the normal conflict handling and returns only the
// file fields the scanner uses for queue entries and markers.
func scanFileUpsertSQL(count, fields int) string {
	const returned = " RETURNING id, file_path, observed_root_path"
	// Each row ends with the identity seen before checking for outstanding
	// repairs. Match it by path as well as ID, even in a batch of renames.
	const previousFields = 5
	const pathArg = 16
	query := []byte(fileUpsertInsert + " VALUES ")
	guard := []byte(` WHERE ((media_files.file_path, media_files.media_folder_id, media_files.id, media_files.group_key_version, media_files.content_group_key, media_files.identity_json) IN (`)
	// Nested libraries can share a path. Preserve the existing handoff only
	// for a newly discovered path with no outstanding work in the other library.
	handoff := []byte(` OR (media_files.media_folder_id <> EXCLUDED.media_folder_id
		AND NOT (media_files.identity_json ?| ARRAY['pending_move', 'pending_provider_check', 'pending_departure'])
		AND (media_files.file_path, 0) IN (`)
	for row := range count {
		if row > 0 {
			query = append(query, ',')
			guard = append(guard, ',')
			handoff = append(handoff, ',')
		}
		query = append(query, '(')
		end := (row + 1) * fields
		guard = fmt.Appendf(guard, "($%d,$%d,$%d,$%d,$%d,$%d::jsonb)", row*fields+pathArg, end-4, end-3, end-2, end-1, end)
		handoff = fmt.Appendf(handoff, "($%d,$%d)", row*fields+pathArg, end-3)
		for field := range fields - previousFields {
			if field > 0 {
				query = append(query, ',')
			}
			query = append(query, '$')
			query = strconv.AppendInt(query, int64(row*fields+field+1), 10)
		}
		query = append(query, ')')
	}
	return string(query) + fileUpsertConflict + string(guard) + "))" + string(handoff) + "))" + returned
}

func (r *FileRepository) upsertScannedFiles(ctx context.Context, query string, args []any) (map[string]*models.MediaFile, error) {
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]*models.MediaFile)
	for rows.Next() {
		var file models.MediaFile
		if err := rows.Scan(&file.ID, &file.FilePath, &file.ObservedRootPath); err != nil {
			return nil, err
		}
		files[file.FilePath] = &file
	}
	return files, rows.Err()
}

// identityColumnDefaults normalizes the identity/grouping zero values the way
// every media_files write must persist them. Upsert and UpdateIdentity both go
// through it so the full and metadata-only scan paths converge on identical
// stored values.
func identityColumnDefaults(mf models.MediaFile) (groupKeyVersion int, identityConfidence string, identityJSON []byte) {
	groupKeyVersion = mf.GroupKeyVersion
	if groupKeyVersion == 0 {
		groupKeyVersion = 1
	}
	identityConfidence = mf.IdentityConfidence
	if identityConfidence == "" {
		identityConfidence = "low"
	}
	identityJSON = mf.IdentityJSON
	if len(identityJSON) == 0 {
		identityJSON = []byte("{}")
	}
	return groupKeyVersion, identityConfidence, identityJSON
}

// UpdateIdentity rewrites only the derived root/group/identity and
// edition/presentation columns of an existing media_files row, returning the
// row id. Probe data, file bytes/mtime/hash, subtitles, chapters, markers, and
// content/episode/extra linkage are left untouched. It backs the scanner's
// metadata-only update path: an identity or content-group-key reclassification
// must persist the new grouping without re-running (or disturbing) ffprobe.
// Column handling mirrors Upsert's ON CONFLICT assignments for the same
// columns so the two paths converge on identical values; like any scan write,
// it clears match suppression so the fresh identity re-enters the match
// backlog. Only the id is returned — this runs once per file during
// library-wide grouping migrations, and returning the full row would drag the
// track/chapter JSONB payloads along for millions of rows. Returns
// ErrFileNotFound when the row no longer exists.
func (r *FileRepository) UpdateIdentity(ctx context.Context, previous *scanStateFile, mf models.MediaFile) (int, error) {
	return r.updateIdentity(ctx, previous, mf, nil)
}

// UpdateIdentityAndExternalSubtitles applies sidecar and identity changes
// without replacing the media file's stored probe or hash.
func (r *FileRepository) UpdateIdentityAndExternalSubtitles(ctx context.Context, previous *scanStateFile, mf models.MediaFile) (int, error) {
	externalSubtitlesJSON, err := serializeJSONB(mf.ExternalSubtitles)
	if err != nil {
		return 0, fmt.Errorf("marshaling external_subtitles: %w", err)
	}
	return r.updateIdentity(ctx, previous, mf, externalSubtitlesJSON)
}

// A concurrent scan changed the presence or revision of the same row.
// Another conflict on retry leaves the file for a later scan.
type scanRevisionChangedError struct{ current *scanStateFile }

func (*scanRevisionChangedError) Error() string { return "media file changed during metadata update" }
func (*scanRevisionChangedError) Unwrap() error { return errScanIdentityChanged }

func (r *FileRepository) updateIdentity(ctx context.Context, previous *scanStateFile, mf models.MediaFile, externalSubtitlesJSON []byte) (int, error) {
	query := `UPDATE media_files SET ` + identityAssignments + `,
		match_suppressed_at = NULL,
		updated_at = NOW()
	WHERE file_path = $1 AND id = $25 AND group_key_version = $26
		AND content_group_key = $27 AND identity_json = $28::jsonb
		AND media_folder_id = $29 AND missing_since IS NULL AND ` + fileRevisionMatches(30, 31) + `
	RETURNING id`

	// Another scan may have changed groups and left a repair we never saw.
	// Only a deleted row can fall through to a fresh import.
	args := append(identityArgs(mf.FilePath, mf, externalSubtitlesJSON),
		previous.ID, previous.GroupKeyVersion, previous.ContentGroupKey, previous.IdentityJSON, previous.ownerFolderID(mf.MediaFolderID),
		previous.FileSize, previous.FileModifiedAt)
	var id int
	err := r.pool.QueryRow(ctx, query, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		current, readErr := r.GetByPath(ctx, mf.FilePath)
		if readErr != nil {
			return 0, readErr
		}
		if current.ID != previous.ID || current.MediaFolderID != previous.ownerFolderID(mf.MediaFolderID) ||
			current.GroupKeyVersion != previous.GroupKeyVersion || current.ContentGroupKey != previous.ContentGroupKey ||
			!bytes.Equal(current.IdentityJSON, previous.IdentityJSON) {
			return 0, errScanIdentityChanged
		}
		state := scanStateFromMediaFile(current)
		state.transferFrom = previous.transferFrom
		return 0, &scanRevisionChangedError{state}
	}
	if err != nil {
		return 0, fmt.Errorf("updating media file identity: %w", err)
	}
	return id, nil
}

// identityAssignments sets the path-derived identity columns, and the
// sidecar list when one is given, from arguments $2 to $24 of identityArgs.
// A path that names no season or episode keeps the stored numbers, which a
// match may have filled in.
const identityAssignments = identityGroupColumns + `
		season_number = COALESCE($12, season_number),
		episode_number = COALESCE($13, episode_number),
		` + identityVariantColumns

// identityGroupColumns and identityVariantColumns are the assignments of
// identityAssignments around the season and episode numbers.
const identityGroupColumns = `media_folder_id = $2,
		canonical_root_path = $3,
		observed_root_path = $4,
		content_group_key = $5,
		group_key_version = $6,
		base_title = $7,
		base_year = $8,
		base_type = $9,
		identity_confidence = $10,
		identity_json = $11,`

const identityVariantColumns = `edition_raw = $14,
		edition_key = $15,
		edition_confidence = $16,
		edition_source = $17,
		presentation_kind = $18,
		presentation_group_key = $19,
		presentation_part_index = $20,
		presentation_part_total = $21,
		multi_episode_start = $22,
		multi_episode_end = $23,
		external_subtitles = COALESCE($24, external_subtitles)`

// identityArgs returns the arguments for identityAssignments, with key, the
// row the caller's WHERE clause selects, as $1.
func identityArgs(key any, mf models.MediaFile, externalSubtitlesJSON []byte) []any {
	groupKeyVersion, identityConfidence, identityJSON := identityColumnDefaults(mf)
	return []any{
		key,
		mf.MediaFolderID,
		mf.CanonicalRootPath,
		mf.ObservedRootPath,
		mf.ContentGroupKey,
		groupKeyVersion,
		mf.BaseTitle,
		mf.BaseYear,
		mf.BaseType,
		identityConfidence,
		identityJSON,
		nilIfZero(mf.SeasonNumber),
		nilIfZero(mf.EpisodeNumber),
		mf.EditionRaw,
		mf.EditionKey,
		mf.EditionConfidence,
		mf.EditionSource,
		mf.PresentationKind,
		mf.PresentationGroupKey,
		nilIfZero(mf.PresentationPartIndex),
		nilIfZero(mf.PresentationPartTotal),
		nilIfZero(mf.MultiEpisodeStart),
		nilIfZero(mf.MultiEpisodeEnd),
		externalSubtitlesJSON,
	}
}

// FileRevision is a media file's bytes as a reader saw them: its size and
// modification time. A write guarded by it lands only while the row still
// describes those bytes.
type FileRevision struct {
	Size       int64
	ModifiedAt *time.Time
}

// FileRevisionOf is f's revision.
func FileRevisionOf(f *models.MediaFile) FileRevision {
	return FileRevision{Size: f.FileSize, ModifiedAt: f.FileModifiedAt}
}

// fileRevisionMatches is the WHERE condition that media_files still
// describes the revision in $sizeArg and $mtimeArg, as the scanner's upsert
// compares bytes.
func fileRevisionMatches(sizeArg, mtimeArg int) string {
	return fmt.Sprintf(`file_size IS NOT DISTINCT FROM $%d
		  AND date_trunc('microseconds', file_modified_at) IS NOT DISTINCT FROM date_trunc('microseconds', $%d::timestamptz)`, sizeArg, mtimeArg)
}

type ChapterThumbnailFailureState struct {
	Apply        bool
	RetryAfter   *time.Time
	FailureCount int
	LastError    string
}

// UpdateChapterThumbnailState writes the chapters and failure state an
// extraction made from revision. A rescan that changed the file since
// replaced its chapters and cleared its hold, so a stale result would put
// them back; it returns ErrFileChanged instead (#5629 review).
func (r *FileRepository) UpdateChapterThumbnailState(
	ctx context.Context,
	fileID int,
	revision FileRevision,
	chapters []models.MediaChapter,
	fileFailure *ChapterThumbnailFailureState,
) (*models.MediaFile, error) {
	chaptersJSON, err := serializeJSONB(chapters)
	if err != nil {
		return nil, fmt.Errorf("marshaling chapters: %w", err)
	}

	var retryAfter *time.Time
	var failureCount *int
	var lastError *string
	applyFailure := false
	if fileFailure != nil {
		applyFailure = fileFailure.Apply
		retryAfter = fileFailure.RetryAfter
		failureCount = &fileFailure.FailureCount
		if fileFailure.LastError != "" {
			lastError = &fileFailure.LastError
		}
	}

	// Commit through the session holding the chapter lock. If that session
	// dies during extraction, its former owner cannot save after takeover.
	writer := r.chapterStateWriter(ctx, fileID)
	row := writer.QueryRow(ctx, `
		UPDATE media_files
		SET chapters = $2,
		    chapter_thumbnail_retry_after = CASE WHEN $3 THEN $4 ELSE chapter_thumbnail_retry_after END,
		    chapter_thumbnail_failure_count = CASE
		        WHEN $3 THEN COALESCE($5, chapter_thumbnail_failure_count)
		        ELSE chapter_thumbnail_failure_count
		    END,
		    chapter_thumbnail_last_error = CASE WHEN $3 THEN $6 ELSE chapter_thumbnail_last_error END,
		    updated_at = NOW()
		WHERE id = $1
		  AND `+fileRevisionMatches(7, 8)+`
		RETURNING `+fileColumns,
		fileID,
		chaptersJSON,
		applyFailure,
		retryAfter,
		failureCount,
		lastError,
		revision.Size,
		revision.ModifiedAt,
	)

	file, err := scanMediaFile(row)
	if errors.Is(err, ErrFileNotFound) || errors.Is(err, pgx.ErrNoRows) {
		return nil, fileMissingOrChanged(ctx, writer, fileID)
	}
	return file, err
}

// fileMissingOrChanged tells a write that matched no row whether fileID is
// gone (ErrFileNotFound) or its bytes changed (ErrFileChanged).
func fileMissingOrChanged(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, fileID int) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files WHERE id = $1)`, fileID).Scan(&exists); err != nil {
		return fmt.Errorf("checking media file %d: %w", fileID, err)
	}
	if exists {
		return ErrFileChanged
	}
	return ErrFileNotFound
}

// SetChapterThumbnailFailure records a failure an extraction of revision
// met. When the file changed since, nothing is recorded and it returns nil:
// the changed bytes start their hold over (#5629 review).
func (r *FileRepository) SetChapterThumbnailFailure(
	ctx context.Context,
	fileID int,
	revision FileRevision,
	retryAfter time.Time,
	failureCount int,
	lastError string,
) error {
	var lastErrorPtr *string
	if lastError != "" {
		lastErrorPtr = &lastError
	}
	writer := r.chapterStateWriter(ctx, fileID)
	tag, err := writer.Exec(ctx, `
		UPDATE media_files
		SET chapter_thumbnail_retry_after = $2,
		    chapter_thumbnail_failure_count = $3,
		    chapter_thumbnail_last_error = $4,
		    updated_at = NOW()
		WHERE id = $1
		  AND `+fileRevisionMatches(5, 6),
		fileID,
		retryAfter,
		failureCount,
		lastErrorPtr,
		revision.Size,
		revision.ModifiedAt,
	)
	if err != nil {
		return fmt.Errorf("updating chapter thumbnail failure state: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if err := fileMissingOrChanged(ctx, writer, fileID); !errors.Is(err, ErrFileChanged) {
			return err
		}
		return nil
	}
	return nil
}

// MarkProbeFailed records that ffprobe rejected a file whose row is otherwise
// left untouched. Only rows with no successful probe are marked, so a probe
// that succeeded concurrently, or valid metadata from an earlier probe, is never
// overridden, and a row already marked is not rewritten. The next successful
// probe clears the mark through Upsert or SaveProbeRepair.
//
// probedSize and probedMtime describe the bytes ffprobe rejected, and the row
// is marked only while it still carries them. A scan that replaced the file
// and wrote the new revision without a probe result before this update landed
// would otherwise have the old rejection blamed on the replacement. The mtime
// comparison is normalized to microseconds, as in UpdateMultiplePPS.
func (r *FileRepository) MarkProbeFailed(ctx context.Context, fileID int, probedSize int64, probedMtime *time.Time) error {
	var normalizedMtime *time.Time
	if probedMtime != nil {
		normalized := models.NormalizeFileModifiedAt(*probedMtime)
		normalizedMtime = &normalized
	}
	if _, err := r.pool.Exec(ctx, `
		UPDATE media_files
		SET probe_failed_at = NOW(),
		    updated_at = NOW()
		WHERE id = $1
		  AND probe_updated_at IS NULL
		  AND probe_failed_at IS NULL
		  AND file_size = $2
		  AND date_trunc('microseconds', file_modified_at) IS NOT DISTINCT FROM $3::timestamptz`,
		fileID,
		probedSize,
		normalizedMtime,
	); err != nil {
		return fmt.Errorf("recording probe failure: %w", err)
	}
	return nil
}

// SaveProbeRepair locks the media_files row for fileID, passes the latest
// committed row to build, and writes the probe fields of the row build returns
// in the same transaction, unless build reports that no write is needed.
//
// Only probe columns are written, so what a scan, match, or library move wrote
// while the file was probed stays. Unlike Upsert it leaves missing_since,
// match_suppressed_at and stand_in_for_file_id alone. Of the probe columns,
// only what build carries over from the locked row survives: chapter
// thumbnails and a duration lowered by ShortenDuration are replaced by the
// probe's values.
func (r *FileRepository) SaveProbeRepair(
	ctx context.Context,
	fileID int,
	build func(latest *models.MediaFile) (*models.MediaFile, bool),
) (*models.MediaFile, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning probe repair transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	latest, err := scanMediaFile(tx.QueryRow(
		ctx,
		`SELECT `+fileColumns+` FROM media_files WHERE id = $1 FOR NO KEY UPDATE`,
		fileID,
	))
	if err != nil {
		return nil, err
	}

	updated, apply := build(latest)
	if !apply || updated == nil {
		return latest, nil
	}

	saved, err := r.updateProbeRepairTx(ctx, tx, *updated)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing probe repair: %w", err)
	}
	return saved, nil
}

func (r *FileRepository) updateProbeRepairTx(ctx context.Context, tx pgx.Tx, mf models.MediaFile) (*models.MediaFile, error) {
	videoTracksJSON, err := serializeJSONB(mf.VideoTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling video_tracks: %w", err)
	}
	audioTracksJSON, err := serializeJSONB(mf.AudioTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling audio_tracks: %w", err)
	}
	subtitleTracksJSON, err := serializeJSONB(mf.SubtitleTracks)
	if err != nil {
		return nil, fmt.Errorf("marshaling subtitle_tracks: %w", err)
	}
	chaptersJSON, err := serializeJSONB(mf.Chapters)
	if err != nil {
		return nil, fmt.Errorf("marshaling chapters: %w", err)
	}
	audioDetailsJSON, err := serializeJSONB(mf.AudioDetails)
	if err != nil {
		return nil, fmt.Errorf("marshaling audio_details: %w", err)
	}

	return scanMediaFile(tx.QueryRow(ctx, `
		UPDATE media_files
		SET codec_video = $2,
		    codec_audio = $3,
		    resolution = $4,
		    audio_channels = $5,
		    hdr = $6,
		    container = $7,
		    duration = $8,
		    precise_duration = $9,
		    audio_details = $10,
		    bitrate = $11,
		    video_tracks = $12,
		    audio_tracks = $13,
		    subtitle_tracks = $14,
		    chapters = $15,
		    probe_source = $16,
		    probe_updated_at = $17,
		    probe_failed_at = NULL,
		    updated_at = NOW()
		WHERE id = $1
		RETURNING `+fileColumns,
		mf.ID,
		nilIfEmpty(mf.CodecVideo),
		nilIfEmpty(mf.CodecAudio),
		nilIfEmpty(mf.Resolution),
		nilIfZero(mf.AudioChannels),
		mf.HDR,
		nilIfEmpty(mf.Container),
		nilIfZero(mf.Duration),
		nilIfZeroFloat(mf.PreciseDuration),
		audioDetailsJSON,
		nilIfZero(mf.Bitrate),
		videoTracksJSON,
		audioTracksJSON,
		subtitleTracksJSON,
		chaptersJSON,
		nilIfEmpty(mf.ProbeSource),
		mf.ProbeUpdatedAt,
	))
}

// ShortenDuration lowers a file's stored duration from from, the duration the
// transcode was planned with, to seconds, where it found the media ends, and
// reports whether it did. A row whose duration is no longer from, or that was
// probed at or after probedBefore (when the measuring run started reading the
// file), keeps it: the file may have been replaced since, even by one with
// the same duration. A row with no probe time keeps it too. It never
// lengthens one and leaves probe_updated_at alone: the probe itself did not
// change, and live recipes key their source revision on it. A later probe of
// a changed file stores its own duration again. A file with more than one
// audio track keeps its duration: the transcode read one of them, and another
// can run longer.
func (r *FileRepository) ShortenDuration(ctx context.Context, fileID, from, seconds int, probedBefore time.Time) (bool, error) {
	if seconds <= 0 {
		return false, nil
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_files
		SET duration = $2,
		    updated_at = NOW()
		WHERE id = $1
		  AND duration = $3
		  AND duration > $2
		  AND probe_updated_at < $4
		  AND COALESCE(jsonb_array_length(audio_tracks), 0) <= 1`,
		fileID,
		seconds,
		from,
		probedBefore,
	)
	if err != nil {
		return false, fmt.Errorf("shortening media file duration: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UpdateMultiplePPS records the H.264 multi-PPS copy-safety verdict together
// with the size and mtime it was computed from, so a later read can tell
// whether the file has been rewritten since. A nil scanMtime records a verdict
// for a row that has no file mtime; reading it back validates on size alone.
//
// It deliberately does not go through Upsert: that path also clears
// match_suppressed_at and missing_since, which a copy-safety scan has no
// business touching.
//
// The write is conditional on the row still holding the generation that was
// scanned. A scan reads the opening seconds of a file over storage that can be
// slow, so an old-generation scan finishing late would otherwise stamp its
// verdict — and its stale size and mtime — over the replacement generation's,
// re-validating a verdict for bytes that are gone and condemning (or clearing
// the condemnation of) a file nobody scanned. A superseded write reports
// ErrStaleCopySafetyScan rather than succeeding silently, because the caller
// must also refrain from notifying live sessions on the strength of it.
//
// Both sides of the mtime predicate are normalized to microseconds, exactly as
// MediaFile.PersistedVideoCopyVerdict normalizes them when it reads the verdict
// back: Postgres stores timestamptz at microsecond resolution while a
// filesystem mtime carries nanoseconds, so comparing the raw values would make
// every write for a row whose mtime came from a stat call fail.
func (r *FileRepository) UpdateMultiplePPS(ctx context.Context, fileID int, multiplePPS bool, scanSize int64, scanMtime *time.Time) error {
	var normalizedMtime *time.Time
	if scanMtime != nil {
		normalized := models.NormalizeFileModifiedAt(*scanMtime)
		normalizedMtime = &normalized
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_files
		SET multiple_pps = $2,
		    multiple_pps_scan_size = $3,
		    multiple_pps_scan_mtime = $4,
		    updated_at = NOW()
		WHERE id = $1
		  AND file_size = $3
		  AND date_trunc('microseconds', file_modified_at) IS NOT DISTINCT FROM $4::timestamptz`,
		fileID,
		multiplePPS,
		scanSize,
		normalizedMtime,
	)
	if err != nil {
		return fmt.Errorf("updating multiple pps verdict: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// The row is gone, or it no longer carries the size and mtime that were
		// scanned. Both mean the same thing to every caller: this verdict does
		// not describe the file as it stands.
		return ErrStaleCopySafetyScan
	}
	return nil
}

// segmentState tracks the mutable per-segment fields used by UpsertMarkers.
// Each segment kind (intro, credits, recap, preview) has an independent state
// that the apply step mutates if the priority check allows the write.
type segmentState struct {
	ranges     []models.MarkerSegment
	start      *float64
	end        *float64
	source     *string
	provider   *string
	confidence *float64
	algorithm  *string
	detectedAt *time.Time
}

func applySegmentRanges(
	state *segmentState, mutation *markerMutationState, source string, provider *string,
	confidence *float64, algorithm string, patchStart, patchEnd *float64,
	ranges []models.MarkerSegment, segmentName string, mutationAt time.Time,
) (bool, error) {
	if len(ranges) == 0 {
		if patchStart == nil && patchEnd == nil {
			return false, nil
		}
		start, end := state.start, state.end
		if patchStart != nil {
			start = patchStart
		}
		if patchEnd != nil {
			end = patchEnd
		}
		if start == nil || end == nil {
			return false, nil
		}
		ranges = []models.MarkerSegment{{Kind: segmentName, StartSeconds: *start, EndSeconds: *end}}
	} else {
		ranges = slices.Clone(ranges)
	}
	for _, segment := range ranges {
		if !segment.Valid() || segment.Kind != segmentName {
			return false, fmt.Errorf("invalid %s marker range %.3f-%.3f", segmentName, segment.StartSeconds, segment.EndSeconds)
		}
		if mutation.duration > 0 && segment.EndSeconds > mutation.duration+1 {
			return false, fmt.Errorf("%s marker end %.3f exceeds duration %.3f", segmentName, segment.EndSeconds, mutation.duration)
		}
	}
	// placedCredits has already dropped misplaced credits, so the credits
	// singular names the end credits.
	models.SortMarkerSegments(ranges)
	singular := models.SingularMarkerSegment(segmentName, ranges)
	incoming := markers.SegmentPayload{Start: &singular.StartSeconds, End: &singular.EndSeconds, Ranges: ranges,
		Source: source, Provider: provider, Confidence: confidence, Algorithm: algorithm}
	if !markers.CanWriteMarkerUpdate(existingSegmentPayload(*state, mutation.existingSource), incoming, mutation.file.Chapters) {
		return false, nil
	}
	next := segmentState{start: incoming.Start, end: incoming.End, ranges: ranges, source: &source,
		provider: provider, confidence: confidence, algorithm: &algorithm, detectedAt: &mutationAt}
	current := *state
	if len(current.ranges) == 0 && current.start != nil && current.end != nil {
		current.ranges = []models.MarkerSegment{{Kind: segmentName, StartSeconds: *current.start, EndSeconds: *current.end}}
	}
	if segmentEqual(current, next) {
		return false, nil
	}
	*state = next
	return true, nil
}

// applyAbsentSegment writes a provider's absent answer as a tombstone, its
// provenance without bounds, when source precedence lets it replace state.
func applyAbsentSegment(
	state *segmentState, mutation *markerMutationState, source string, provider *string,
	confidence *float64, algorithm string, mutationAt time.Time,
) bool {
	incoming := markers.SegmentPayload{Source: source, Provider: provider, Confidence: confidence, Algorithm: algorithm}
	if !markers.CanWriteMarkerUpdate(existingSegmentPayload(*state, mutation.existingSource), incoming, mutation.file.Chapters) {
		return false
	}
	next := segmentState{source: &source, provider: provider, confidence: confidence, algorithm: &algorithm, detectedAt: &mutationAt}
	if segmentEqual(*state, next) {
		return false
	}
	*state = next
	return true
}

// existingSegmentPayload returns state for precedence checks. A segment written
// before per-segment provenance carries only the file's shared source.
func existingSegmentPayload(state segmentState, legacySharedSource *string) markers.SegmentPayload {
	effectiveSource := state.source
	if effectiveSource == nil && state.start != nil && state.end != nil {
		effectiveSource = legacySharedSource
	}
	existing := markers.SegmentPayload{Start: state.start, End: state.end, Ranges: state.ranges, Provider: state.provider, Confidence: state.confidence}
	if effectiveSource != nil {
		existing.Source = *effectiveSource
	}
	if state.algorithm != nil {
		existing.Algorithm = *state.algorithm
	}
	return existing
}

// resolveSegmentProvenance returns the source/provider/confidence/algorithm to
// write for a segment: the per-segment override when present, otherwise the
// update's shared Markers* values. The algorithm always falls back to
// external:<source> so writes carry an algorithm tag.
func resolveSegmentProvenance(update MarkerUpdate, override *SegmentProvenance) (source string, provider *string, confidence *float64, algorithm string) {
	source = update.MarkersSource
	provider = update.MarkersProvider
	confidence = update.MarkersConfidence
	algorithm = update.MarkersAlgorithm
	if override != nil {
		if override.Source != "" {
			source = override.Source
		}
		provider = override.Provider
		confidence = override.Confidence
		if override.Algorithm != "" {
			algorithm = override.Algorithm
		}
	}
	if algorithm == "" {
		algorithm = "external:" + source
	}
	return source, provider, confidence, algorithm
}

// segmentEqual reports whether two segment states are semantically equivalent.
// detected_at is intentionally ignored so writing the same marker value does
// not refresh provenance timestamps or create audit noise.
func segmentEqual(a, b segmentState) bool {
	return slices.Equal(a.ranges, b.ranges) && ptrFloatEqual(a.start, b.start) &&
		ptrFloatEqual(a.end, b.end) &&
		ptrStringEqual(a.source, b.source) &&
		ptrStringEqual(a.provider, b.provider) &&
		ptrFloatEqual(a.confidence, b.confidence) &&
		ptrStringEqual(a.algorithm, b.algorithm)
}

// UpsertMarkers updates only marker fields while enforcing source priority.
func (r *FileRepository) UpsertMarkers(ctx context.Context, fileID int, update MarkerUpdate) (bool, error) {
	if update.MarkersSource == "" && len(update.RefreshedProviders) == 0 {
		return false, fmt.Errorf("marker source is required")
	}
	return r.UpsertAndClearMarkers(ctx, fileID, update, nil)
}

// WithdrawScannerMarker clears a file's intro or credits segment while it
// still holds the scanner result algorithm wrote, and reports whether it
// cleared it. Local analysis uses it to take back a result its current rules
// no longer produce. A marker another source or detector has written since
// stays. For intros, a probe can change which chapter should be restored
// without changing the file identity or the observed audio marker.
func (r *FileRepository) WithdrawScannerMarker(ctx context.Context, fileID int, segment, algorithm string, expected *models.MediaFile) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin marker withdrawal transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	state, err := loadMarkerMutationState(ctx, tx, fileID, segment == models.MarkerSegmentIntro && expected != nil)
	if err != nil {
		return false, err
	}
	if expected != nil && models.MarkerFileIdentity(expected) != models.MarkerFileIdentity(&state.file) {
		return false, ErrStaleMarkerUpdate
	}
	flags, err := markerClearFlags([]string{segment})
	if err != nil {
		return false, err
	}
	var target *segmentState
	switch {
	case flags.intro:
		target = &state.intro
		if expected != nil && !target.matchesIntro(expected) {
			return false, nil
		}
		if expected != nil && !sameIntroChapters(state.file.Chapters, expected.Chapters) {
			return false, ErrStaleMarkerUpdate
		}
	case flags.credits:
		target = &state.credits
	default:
		return false, fmt.Errorf("marker segment %q cannot be withdrawn", segment)
	}
	// A segment written before per-segment provenance carries only the
	// file's shared source.
	source := target.source
	if source == nil || strings.TrimSpace(*source) == "" {
		source = state.existingSource
	}
	if source == nil || strings.TrimSpace(*source) != models.MarkerSourceScanner ||
		target.algorithm == nil || *target.algorithm != algorithm || !clearSegmentState(target) {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit marker withdrawal transaction: %w", err)
		}
		return false, nil
	}
	wrote, err := writeMarkerMutationState(ctx, tx, fileID, state)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit marker withdrawal transaction: %w", err)
	}
	return wrote, nil
}

func (s segmentState) newerIntroCorrection(expected *models.MediaFile) bool {
	if expected == nil || s.algorithm == nil {
		return false
	}
	return (*s.algorithm == markers.ChromaprintRecapAlgorithm || markers.IsDisplacedIntro(*s.algorithm)) &&
		!s.matchesIntro(expected)
}

func (s segmentState) matchesIntro(file *models.MediaFile) bool {
	if !ptrFloatEqual(s.start, file.IntroStart) || !ptrFloatEqual(s.end, file.IntroEnd) ||
		!ptrFloatEqual(s.confidence, file.IntroMarkersConfidence) || !ptrStringEqual(s.algorithm, file.IntroMarkersAlgorithm) {
		return false
	}
	if s.detectedAt == nil || file.IntroMarkersDetectedAt == nil {
		return s.detectedAt == file.IntroMarkersDetectedAt
	}
	return s.detectedAt.Equal(*file.IntroMarkersDetectedAt)
}

// A probe can revise the chapters without changing the file identity.
// Compare the ordered inputs to intro detection, ignoring thumbnail updates.
func sameIntroChapters(a, b []models.MediaChapter) bool {
	return slices.EqualFunc(a, b, func(x, y models.MediaChapter) bool {
		return x.Title == y.Title && x.StartSeconds == y.StartSeconds && x.EndSeconds == y.EndSeconds
	})
}

// UpsertAndClearMarkers applies manual marker sets and clears in one row-locking
// transaction so mixed PUT bodies cannot partially persist.
func (r *FileRepository) UpsertAndClearMarkers(ctx context.Context, fileID int, update MarkerUpdate, clearSegments []string) (bool, error) {
	return r.upsertAndClearMarkers(ctx, fileID, &update, clearSegments)
}

func (r *FileRepository) ListMarkerEditAudit(ctx context.Context, fileIDs []int, limit int) ([]MarkerEditAuditRow, error) {
	if len(fileIDs) == 0 {
		return []MarkerEditAuditRow{}, nil
	}
	return r.listMarkerEditAudit(ctx, "WHERE a.media_file_id = ANY ($1)", []any{fileIDs}, limit)
}

func (r *FileRepository) ListAllMarkerEditAudit(ctx context.Context, limit int) ([]MarkerEditAuditRow, error) {
	return r.listMarkerEditAudit(ctx, "", nil, limit)
}

func (r *FileRepository) listMarkerEditAudit(ctx context.Context, whereClause string, args []any, limit int) ([]MarkerEditAuditRow, error) {
	limit = normalizeMarkerAuditLimit(limit)
	args = append(args, limit)
	limitPlaceholder := len(args)
	rows, err := r.pool.Query(ctx, fmt.Sprintf(`
		SELECT a.id,
		       a.media_file_id,
		       NULLIF(CASE WHEN mf.episode_id <> '' THEN mf.episode_id ELSE mf.content_id END, '') AS item_id,
		       NULLIF(COALESCE(CASE WHEN mf.episode_id <> '' THEN 'episode' ELSE mi.type END, mf.base_type), '') AS item_type,
		       NULLIF(COALESCE(e.title, mi.title, mf.base_title), '') AS media_title,
		       NULLIF(mf.file_path, '') AS file_path,
		       a.segment_kind,
		       a.action,
		       a.before_marker,
		       a.after_marker,
		       a.user_id,
		       u.username,
		       a.impersonator_user_id,
		       iu.username,
		       a.api_key_id,
		       a.request_id,
		       host(a.client_ip),
		       a.user_agent,
		       a.created_at
		FROM marker_edit_audit a
		LEFT JOIN media_files mf ON mf.id = a.media_file_id
		LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		LEFT JOIN episodes e ON e.content_id = mf.episode_id
		LEFT JOIN users u ON u.id = a.user_id
		LEFT JOIN users iu ON iu.id = a.impersonator_user_id
		%s
		ORDER BY a.created_at DESC, a.id DESC
		LIMIT $%d`, whereClause, limitPlaceholder), args...)
	if err != nil {
		return nil, fmt.Errorf("list marker edit audit: %w", err)
	}
	defer rows.Close()

	out := make([]MarkerEditAuditRow, 0, limit)
	for rows.Next() {
		var row MarkerEditAuditRow
		var beforeJSON []byte
		var afterJSON []byte
		if err := rows.Scan(
			&row.ID,
			&row.MediaFileID,
			&row.ItemID,
			&row.ItemType,
			&row.MediaTitle,
			&row.FilePath,
			&row.SegmentKind,
			&row.Action,
			&beforeJSON,
			&afterJSON,
			&row.UserID,
			&row.Username,
			&row.ImpersonatorUserID,
			&row.ImpersonatorUsername,
			&row.APIKeyID,
			&row.RequestID,
			&row.ClientIP,
			&row.UserAgent,
			&row.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan marker edit audit row: %w", err)
		}
		before, err := unmarshalMarkerAuditSegment(beforeJSON)
		if err != nil {
			return nil, err
		}
		after, err := unmarshalMarkerAuditSegment(afterJSON)
		if err != nil {
			return nil, err
		}
		row.Before = before
		row.After = after
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate marker edit audit rows: %w", err)
	}
	return out, nil
}

func normalizeMarkerAuditLimit(limit int) int {
	if limit <= 0 {
		return 25
	}
	if limit > 100 {
		return 100
	}
	return limit
}

type markerSegmentFlags struct {
	intro   bool
	credits bool
	recap   bool
	preview bool
}

func (f markerSegmentFlags) any() bool {
	return f.intro || f.credits || f.recap || f.preview
}

type markerMutationState struct {
	file               models.MediaFile
	duration           float64
	existingSource     *string
	existingConfidence *float64
	intro              segmentState
	credits            segmentState
	recap              segmentState
	preview            segmentState
}

func (s *markerMutationState) matchesScannerIntro(expected *models.MediaFile) bool {
	return expected != nil && existingSegmentPayload(s.intro, s.existingSource).Source == models.MarkerSourceScanner &&
		s.intro.matchesIntro(expected) && sameIntroChapters(s.file.Chapters, expected.Chapters)
}

func loadMarkerWriteState(ctx context.Context, tx pgx.Tx, fileID int, update *MarkerUpdate) (markerMutationState, error) {
	if update == nil || update.IntroCopySource == nil {
		return loadMarkerMutationState(ctx, tx, fileID, update != nil && update.ReplaceScannerIntro)
	}
	// A season comparison can correct the source after a chapter pass
	// selected it. Lock both versions in file ID order through the copy.
	expected := update.IntroCopySource
	if expected.ID == fileID || update.ExpectedFile == nil || expected.EpisodeID == "" ||
		expected.EpisodeID != update.ExpectedFile.EpisodeID {
		return markerMutationState{}, ErrStaleMarkerUpdate
	}
	source, err := loadMarkerMutationState(ctx, tx, min(expected.ID, fileID), true)
	if err != nil {
		return markerMutationState{}, err
	}
	target, err := loadMarkerMutationState(ctx, tx, max(expected.ID, fileID), true)
	if err != nil {
		return markerMutationState{}, err
	}
	if expected.ID > fileID {
		source, target = target, source
	}
	if models.MarkerFileIdentity(&source.file) != models.MarkerFileIdentity(expected) ||
		!source.matchesScannerIntro(expected) || !ptrFloatEqual(source.intro.start, update.IntroStart) ||
		!ptrFloatEqual(source.intro.end, update.IntroEnd) || !sameIntroChapters(target.file.Chapters, update.ExpectedFile.Chapters) {
		return markerMutationState{}, ErrStaleMarkerUpdate
	}
	return target, nil
}

func (r *FileRepository) upsertAndClearMarkers(ctx context.Context, fileID int, update *MarkerUpdate, clearSegments []string) (bool, error) {
	hasUpdate := update != nil && update.HasAnySegment()
	if hasUpdate && update.MarkersSource == "" && len(update.RefreshedProviders) == 0 {
		return false, fmt.Errorf("marker source is required")
	}
	clearFlags, err := markerClearFlags(clearSegments)
	if err != nil {
		return false, err
	}
	if !hasUpdate && !clearFlags.any() {
		return false, nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin marker mutation transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	state, err := loadMarkerWriteState(ctx, tx, fileID, update)
	if err != nil {
		return false, err
	}
	if update != nil && update.ExpectedFile != nil && models.MarkerFileIdentity(update.ExpectedFile) != models.MarkerFileIdentity(&state.file) {
		return false, ErrStaleMarkerUpdate
	}
	before := state
	if update != nil && update.ReplaceScannerIntro {
		// Only the observed scanner result can be replaced. The row stays
		// locked through validation and the write.
		if update.MarkersSource != models.MarkerSourceScanner || update.IntroStart == nil || update.IntroEnd == nil ||
			!state.matchesScannerIntro(update.ExpectedFile) {
			return false, ErrStaleMarkerUpdate
		}
		// Switching detectors can override chapter precedence. A revision
		// of the same detector still gets the normal duplicate check.
		if !ptrStringEqual(state.intro.algorithm, &update.MarkersAlgorithm) {
			state.intro = segmentState{}
		}
	}
	mutationAt := time.Now().UTC()
	if update != nil && !update.DetectedAt.IsZero() {
		mutationAt = update.DetectedAt.UTC()
	}
	var applyUpdate *MarkerUpdate
	if hasUpdate {
		applyUpdate = update
	}
	changed, err := applyMarkerMutation(applyUpdate, clearFlags, &state, mutationAt)
	if err != nil {
		return false, err
	}
	if !changed.any() {
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit marker no-op transaction: %w", err)
		}
		return false, nil
	}

	wrote, err := writeMarkerMutationState(ctx, tx, fileID, state)
	if err != nil {
		return false, err
	}
	if wrote {
		if audit, ok := MarkerAuditContextFromContext(ctx); ok {
			if err := insertMarkerEditAuditRows(ctx, tx, fileID, before, state, changed, audit, mutationAt); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit marker mutation transaction: %w", err)
	}
	return wrote, nil
}

func markerClearFlags(segments []string) (markerSegmentFlags, error) {
	var flags markerSegmentFlags
	for _, seg := range segments {
		switch seg {
		case "intro":
			flags.intro = true
		case "credits":
			flags.credits = true
		case "recap":
			flags.recap = true
		case "preview":
			flags.preview = true
		default:
			return markerSegmentFlags{}, fmt.Errorf("invalid marker segment %q", seg)
		}
	}
	return flags, nil
}

func loadMarkerMutationState(ctx context.Context, tx pgx.Tx, fileID int, checkChapters bool) (markerMutationState, error) {
	var state markerMutationState
	var ranges []models.MarkerSegment
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(duration, 0),
		        markers_source,
		        markers_confidence,
		        intro_start,
		        intro_end,
		        intro_markers_source,
		        intro_markers_provider,
		        intro_markers_confidence,
		        intro_markers_algorithm,
		        intro_markers_detected_at,
		        credits_start,
		        credits_end,
		        credits_markers_source,
		        credits_markers_provider,
		        credits_markers_confidence,
		        credits_markers_algorithm,
		        credits_markers_detected_at,
		        recap_start,
		        recap_end,
		        recap_markers_source,
		        recap_markers_provider,
		        recap_markers_confidence,
		        recap_markers_algorithm,
		        recap_markers_detected_at,
		        preview_start,
		        preview_end,
		        preview_markers_source,
		        preview_markers_provider,
		        preview_markers_confidence,
		        preview_markers_algorithm,
		        preview_markers_detected_at,
                marker_segments, id, COALESCE(file_hash, ''), COALESCE(file_size, 0), file_modified_at,
                COALESCE(content_id, ''), COALESCE(episode_id, ''), COALESCE(extra_id, ''),
                COALESCE(season_number, 0), COALESCE(episode_number, 0),
                CASE WHEN $2::boolean OR intro_markers_algorithm LIKE 'chapter:%'
                       OR COALESCE(intro_markers_source, markers_source) IN ('online', 'plugin')
                     THEN chapters END
         FROM media_files WHERE id = $1 FOR UPDATE`,
		fileID, checkChapters,
	).Scan(
		&state.duration,
		&state.existingSource,
		&state.existingConfidence,
		&state.intro.start, &state.intro.end, &state.intro.source, &state.intro.provider, &state.intro.confidence, &state.intro.algorithm, &state.intro.detectedAt,
		&state.credits.start, &state.credits.end, &state.credits.source, &state.credits.provider, &state.credits.confidence, &state.credits.algorithm, &state.credits.detectedAt,
		&state.recap.start, &state.recap.end, &state.recap.source, &state.recap.provider, &state.recap.confidence, &state.recap.algorithm, &state.recap.detectedAt,
		&state.preview.start, &state.preview.end, &state.preview.source, &state.preview.provider, &state.preview.confidence, &state.preview.algorithm, &state.preview.detectedAt,
		&ranges, &state.file.ID, &state.file.FileHash, &state.file.FileSize, &state.file.FileModifiedAt,
		&state.file.ContentID, &state.file.EpisodeID, &state.file.ExtraID, &state.file.SeasonNumber, &state.file.EpisodeNumber,
		&state.file.Chapters,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return markerMutationState{}, ErrFileNotFound
		}
		return markerMutationState{}, fmt.Errorf("load existing marker source: %w", err)
	}
	state.file.Duration = int(state.duration)
	state.setRanges(ranges)
	return state, nil
}

// setRanges groups the file's marker occurrences by kind.
func (s *markerMutationState) setRanges(ranges []models.MarkerSegment) {
	for _, segment := range models.EffectiveMarkerSegments(&models.MediaFile{
		MarkerSegments: ranges, IntroStart: s.intro.start, IntroEnd: s.intro.end,
		CreditsStart: s.credits.start, CreditsEnd: s.credits.end,
		RecapStart: s.recap.start, RecapEnd: s.recap.end,
		PreviewStart: s.preview.start, PreviewEnd: s.preview.end,
	}) {
		switch segment.Kind {
		case "intro":
			s.intro.ranges = append(s.intro.ranges, segment)
		case "credits":
			s.credits.ranges = append(s.credits.ranges, segment)
		case "recap":
			s.recap.ranges = append(s.recap.ranges, segment)
		case "preview":
			s.preview.ranges = append(s.preview.ranges, segment)
		}
	}
}

// markerStateOfFile is the state loadMarkerMutationState reads for a file that
// is already loaded.
func markerStateOfFile(file *models.MediaFile) markerMutationState {
	state := markerMutationState{
		file: *file, duration: float64(file.Duration),
		existingSource: file.MarkersSource, existingConfidence: file.MarkersConfidence,
		intro: segmentState{start: file.IntroStart, end: file.IntroEnd, source: file.IntroMarkersSource, provider: file.IntroMarkersProvider,
			confidence: file.IntroMarkersConfidence, algorithm: file.IntroMarkersAlgorithm, detectedAt: file.IntroMarkersDetectedAt},
		credits: segmentState{start: file.CreditsStart, end: file.CreditsEnd, source: file.CreditsMarkersSource, provider: file.CreditsMarkersProvider,
			confidence: file.CreditsMarkersConfidence, algorithm: file.CreditsMarkersAlgorithm, detectedAt: file.CreditsMarkersDetectedAt},
		recap: segmentState{start: file.RecapStart, end: file.RecapEnd, source: file.RecapMarkersSource, provider: file.RecapMarkersProvider,
			confidence: file.RecapMarkersConfidence, algorithm: file.RecapMarkersAlgorithm, detectedAt: file.RecapMarkersDetectedAt},
		preview: segmentState{start: file.PreviewStart, end: file.PreviewEnd, source: file.PreviewMarkersSource, provider: file.PreviewMarkersProvider,
			confidence: file.PreviewMarkersConfidence, algorithm: file.PreviewMarkersAlgorithm, detectedAt: file.PreviewMarkersDetectedAt},
	}
	state.setRanges(file.MarkerSegments)
	return state
}

// MarkersCurrent reports whether UpsertMarkers would leave the markers of
// file, as loaded, unchanged. It decides with the write's own rules and
// writes nothing.
func MarkersCurrent(file *models.MediaFile, update MarkerUpdate) bool {
	if file == nil || update.IntroCopySource != nil || update.ReplaceScannerIntro {
		return false
	}
	if !update.HasAnySegment() {
		return true
	}
	state := markerStateOfFile(file)
	changed, err := applyMarkerMutation(&update, markerSegmentFlags{}, &state, time.Now())
	return err == nil && !changed.any()
}

func applyMarkerUpdateToMutationState(update *MarkerUpdate, state *markerMutationState, mutationAt time.Time) (markerSegmentFlags, error) {
	var applied markerSegmentFlags
	ranges := make(map[string][]models.MarkerSegment, 4)
	for _, segment := range update.Segments {
		if !segment.Valid() {
			return applied, fmt.Errorf("invalid marker segment %q", segment.Kind)
		}
		ranges[segment.Kind] = append(ranges[segment.Kind], segment)
	}
	for _, patch := range []struct {
		kind       string
		state      *segmentState
		start, end *float64
		provenance *SegmentProvenance
		changed    *bool
	}{
		{"intro", &state.intro, update.IntroStart, update.IntroEnd, update.IntroProvenance, &applied.intro},
		{"credits", &state.credits, update.CreditsStart, update.CreditsEnd, update.CreditsProvenance, &applied.credits},
		{"recap", &state.recap, update.RecapStart, update.RecapEnd, update.RecapProvenance, &applied.recap},
		{"preview", &state.preview, update.PreviewStart, update.PreviewEnd, update.PreviewProvenance, &applied.preview},
	} {
		if patch.provenance != nil && patch.provenance.Absent {
			source, provider, confidence, algorithm := resolveSegmentProvenance(*update, patch.provenance)
			*patch.changed = applyAbsentSegment(patch.state, state, source, provider, confidence, algorithm, mutationAt)
			continue
		}
		start, end, kindRanges := patch.start, patch.end, ranges[patch.kind]
		if patch.kind == models.MarkerSegmentCredits {
			// The intro has already been patched, so this checks against the
			// intro the file is left with.
			start, end, kindRanges = placedCredits(state, update.MarkersSource == models.MarkerSourceManual, start, end, kindRanges)
		}
		source, provider, confidence, algorithm := resolveSegmentProvenance(*update, patch.provenance)
		// A concurrent episode scan may have corrected the intro since
		// this comparison read it.
		if patch.kind == models.MarkerSegmentIntro && source == models.MarkerSourceScanner &&
			patch.state.newerIntroCorrection(update.ExpectedFile) {
			continue
		}
		changed, err := applySegmentRanges(patch.state, state, source, provider, confidence, algorithm,
			start, end, kindRanges, patch.kind, mutationAt)
		if err != nil {
			return markerSegmentFlags{}, err
		}
		*patch.changed = changed
		existingSource := patch.state.source
		if existingSource == nil {
			existingSource = state.existingSource
		}
		if start == nil && end == nil && len(kindRanges) == 0 && patch.state.provider != nil &&
			(existingSource == nil || *existingSource != models.MarkerSourceManual) &&
			slices.Contains(update.RefreshedProviders, *patch.state.provider) {
			*patch.changed = clearSegmentState(patch.state)
		}
	}
	return applied, nil
}

// applyMarkerMutation applies the manual clears in clearFlags, then update
// (nil for a clear-only request), to state, and reports which kinds changed.
// Clears go first so the credits in update are checked against the intro the
// request leaves the file with.
func applyMarkerMutation(update *MarkerUpdate, clearFlags markerSegmentFlags, state *markerMutationState, mutationAt time.Time) (markerSegmentFlags, error) {
	changed := markerSegmentFlags{}
	if clearFlags.intro {
		changed.intro = clearManualSegmentState(&state.intro, mutationAt)
	}
	if clearFlags.credits {
		changed.credits = clearManualSegmentState(&state.credits, mutationAt)
	}
	if clearFlags.recap {
		changed.recap = clearManualSegmentState(&state.recap, mutationAt)
	}
	if clearFlags.preview {
		changed.preview = clearManualSegmentState(&state.preview, mutationAt)
	}
	if update != nil {
		applied, err := applyMarkerUpdateToMutationState(update, state, mutationAt)
		if err != nil {
			return markerSegmentFlags{}, err
		}
		changed.intro = changed.intro || applied.intro
		changed.credits = changed.credits || applied.credits
		changed.recap = changed.recap || applied.recap
		changed.preview = changed.preview || applied.preview
	}
	return changed, nil
}

// placedCredits drops the credits in an update that fail the placement every
// marker source shares (markers.CheckCreditsPlacement), from its ranges and
// from its singular bounds. Dropping them before the write lets a refresh that
// returns only misplaced credits clear the provider's stored ones like any
// other withdrawn range. Manual credits are held to the manual bounds
// (markers.ManualCreditsLimitsForFile), which the API already checked.
func placedCredits(state *markerMutationState, manual bool, start, end *float64, ranges []models.MarkerSegment) (*float64, *float64, []models.MarkerSegment) {
	limits := markers.CreditsLimitsForFile(&state.file)
	if manual {
		limits = markers.ManualCreditsLimitsForFile(&state.file, state.duration)
	}
	kept := limits.KeepPlaced(ranges, state.duration, state.intro.end)
	if start != nil || end != nil {
		s, e := state.credits.start, state.credits.end
		if start != nil {
			s = start
		}
		if end != nil {
			e = end
		}
		if s != nil && e != nil && limits.CheckCreditsPlacement(*s, *e, state.duration, state.intro.end) != nil {
			start, end = nil, nil
		}
	}
	return start, end, kept
}

func writeMarkerMutationState(
	ctx context.Context,
	tx pgx.Tx,
	fileID int,
	state markerMutationState,
) (bool, error) {
	nextSource, nextConfidence := recomputeSharedMarkerAttribution(
		state.existingSource,
		state.existingConfidence,
		state.intro,
		state.credits,
		state.recap,
		state.preview,
	)
	tag, err := tx.Exec(ctx, `
		UPDATE media_files
		SET intro_start = $2::double precision,
			intro_end = $3::double precision,
			credits_start = $4::double precision,
			credits_end = $5::double precision,
			recap_start = $6::double precision,
			recap_end = $7::double precision,
			preview_start = $8::double precision,
			preview_end = $9::double precision,
			markers_source = $10::text,
			markers_confidence = $11::double precision,
			intro_markers_source = $12::text,
			intro_markers_provider = $13::text,
			intro_markers_confidence = $14::double precision,
			intro_markers_algorithm = $15::text,
			intro_markers_detected_at = $16::timestamptz,
			credits_markers_source = $17::text,
			credits_markers_provider = $18::text,
			credits_markers_confidence = $19::double precision,
			credits_markers_algorithm = $20::text,
			credits_markers_detected_at = $21::timestamptz,
			recap_markers_source = $22::text,
			recap_markers_provider = $23::text,
			recap_markers_confidence = $24::double precision,
			recap_markers_algorithm = $25::text,
			recap_markers_detected_at = $26::timestamptz,
			preview_markers_source = $27::text,
			preview_markers_provider = $28::text,
			preview_markers_confidence = $29::double precision,
			preview_markers_algorithm = $30::text,
			preview_markers_detected_at = $31::timestamptz,
			marker_segments = $32::jsonb,
			updated_at = NOW()
		WHERE id = $1
	`,
		fileID,
		state.intro.start, state.intro.end,
		state.credits.start, state.credits.end,
		state.recap.start, state.recap.end,
		state.preview.start, state.preview.end,
		nextSource, nextConfidence,
		state.intro.source, state.intro.provider, state.intro.confidence, state.intro.algorithm, state.intro.detectedAt,
		state.credits.source, state.credits.provider, state.credits.confidence, state.credits.algorithm, state.credits.detectedAt,
		state.recap.source, state.recap.provider, state.recap.confidence, state.recap.algorithm, state.recap.detectedAt,
		state.preview.source, state.preview.provider, state.preview.confidence, state.preview.algorithm, state.preview.detectedAt,
		mutationMarkerSegments(state),
	)
	if err != nil {
		return false, fmt.Errorf("updating media markers: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, ErrFileNotFound
	}
	return true, nil
}

func mutationMarkerSegments(state markerMutationState) []models.MarkerSegment {
	segments := make([]models.MarkerSegment, 0)
	for _, segment := range []segmentState{state.intro, state.credits, state.recap, state.preview} {
		segments = append(segments, segment.ranges...)
	}
	sort.SliceStable(segments, func(i, j int) bool { return segments[i].StartSeconds < segments[j].StartSeconds })
	return segments
}

func clearSegmentState(state *segmentState) bool {
	if segmentEqual(*state, segmentState{}) {
		return false
	}
	state.ranges = nil
	state.start = nil
	state.end = nil
	state.source = nil
	state.provider = nil
	state.confidence = nil
	state.algorithm = nil
	state.detectedAt = nil
	return true
}

func clearManualSegmentState(state *segmentState, mutationAt time.Time) bool {
	source, algorithm, confidence := models.MarkerSourceManual, markers.ManualAlgorithm, 1.0
	next := segmentState{source: &source, algorithm: &algorithm, confidence: &confidence, detectedAt: &mutationAt}
	if segmentEqual(*state, next) {
		return false
	}
	*state = next
	return true
}

func insertMarkerEditAuditRows(
	ctx context.Context,
	tx pgx.Tx,
	fileID int,
	before markerMutationState,
	after markerMutationState,
	changed markerSegmentFlags,
	audit MarkerAuditContext,
	mutationAt time.Time,
) error {
	type changedSegment struct {
		kind   string
		before segmentState
		after  segmentState
	}
	segments := make([]changedSegment, 0, 4)
	if changed.intro {
		segments = append(segments, changedSegment{"intro", before.intro, after.intro})
	}
	if changed.credits {
		segments = append(segments, changedSegment{"credits", before.credits, after.credits})
	}
	if changed.recap {
		segments = append(segments, changedSegment{"recap", before.recap, after.recap})
	}
	if changed.preview {
		segments = append(segments, changedSegment{"preview", before.preview, after.preview})
	}

	for _, segment := range segments {
		beforeJSON, err := marshalMarkerAuditSegment(markerAuditSegmentForState(segment.before))
		if err != nil {
			return err
		}
		afterJSON, err := marshalMarkerAuditSegment(markerAuditSegmentForState(segment.after))
		if err != nil {
			return err
		}
		action := "set"
		if len(afterJSON) == 0 {
			action = "clear"
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO marker_edit_audit (
				media_file_id,
				segment_kind,
				action,
				before_marker,
				after_marker,
				user_id,
				impersonator_user_id,
				api_key_id,
				request_id,
				client_ip,
				user_agent,
				created_at
			)
			VALUES ($1, $2, $3, $4::jsonb, $5::jsonb, $6, $7, $8, $9, $10::inet, $11, $12)`,
			fileID,
			segment.kind,
			action,
			nullableJSON(beforeJSON),
			nullableJSON(afterJSON),
			audit.UserID,
			audit.ImpersonatorUserID,
			audit.APIKeyID,
			nullableString(audit.RequestID),
			nullableString(audit.ClientIP),
			nullableString(audit.UserAgent),
			mutationAt,
		)
		if err != nil {
			return fmt.Errorf("insert marker edit audit row: %w", err)
		}
	}
	return nil
}

func markerAuditSegmentForState(state segmentState) *MarkerAuditSegment {
	if state.start == nil || state.end == nil {
		return nil
	}
	return &MarkerAuditSegment{
		Start:      cloneFloat(state.start),
		End:        cloneFloat(state.end),
		Source:     cloneString(state.source),
		Provider:   cloneString(state.provider),
		Confidence: cloneFloat(state.confidence),
		Algorithm:  cloneString(state.algorithm),
		DetectedAt: cloneTime(state.detectedAt),
	}
}

func marshalMarkerAuditSegment(segment *MarkerAuditSegment) ([]byte, error) {
	if segment == nil {
		return nil, nil
	}
	data, err := json.Marshal(segment)
	if err != nil {
		return nil, fmt.Errorf("marshal marker audit segment: %w", err)
	}
	return data, nil
}

func nullableJSON(data []byte) any {
	if len(data) == 0 {
		return nil
	}
	return data
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func recomputeSharedMarkerAttribution(
	legacySource *string,
	legacyConfidence *float64,
	states ...segmentState,
) (*string, *float64) {
	var (
		bestSource     *string
		bestConfidence *float64
		bestPriority   int
		found          bool
	)
	for _, state := range states {
		if state.start == nil || state.end == nil {
			continue
		}
		source := state.source
		confidence := state.confidence
		if source == nil {
			source = legacySource
			if confidence == nil {
				confidence = legacyConfidence
			}
		}
		if source == nil || *source == "" {
			continue
		}
		priority := models.MarkerSourcePriority(*source)
		if !found || priority > bestPriority || (priority == bestPriority && confidenceGreater(confidence, bestConfidence)) {
			sourceCopy := *source
			bestSource = &sourceCopy
			bestConfidence = cloneFloat(confidence)
			bestPriority = priority
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	return bestSource, bestConfidence
}

func confidenceGreater(a, b *float64) bool {
	if a == nil {
		return false
	}
	if b == nil {
		return true
	}
	return *a > *b
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func cloneString(v *string) *string {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func cloneTime(v *time.Time) *time.Time {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func unmarshalMarkerAuditSegment(data []byte) (*MarkerAuditSegment, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var segment MarkerAuditSegment
	if err := json.Unmarshal(data, &segment); err != nil {
		return nil, fmt.Errorf("unmarshal marker audit segment: %w", err)
	}
	return &segment, nil
}

func ptrFloatEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func ptrStringEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// GetByID retrieves a media file by its primary key.
func (r *FileRepository) GetByID(ctx context.Context, id int) (*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files WHERE id = $1`
	return scanMediaFile(r.pool.QueryRow(ctx, query, id))
}

// PlayableContentID returns the catalog item a media file plays as: its
// episode, otherwise its content item, otherwise its local extra. It returns
// ErrFileNotFound when no file has the id, and "" for an unlinked file.
func (r *FileRepository) PlayableContentID(ctx context.Context, id int) (string, error) {
	var contentID string
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(episode_id, ''), NULLIF(content_id, ''), NULLIF(extra_id, ''), '')
		FROM media_files
		WHERE id = $1
	`, id).Scan(&contentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrFileNotFound
	}
	if err != nil {
		return "", fmt.Errorf("querying playable content id for media file %d: %w", id, err)
	}
	return contentID, nil
}

// GetByIDs retrieves media files by primary key.
func (r *FileRepository) GetByIDs(ctx context.Context, ids []int) ([]*models.MediaFile, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT `+fileColumns+`
		FROM media_files
		WHERE id = ANY($1::bigint[])
	`, ids)
	if err != nil {
		return nil, fmt.Errorf("querying media files by ids: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// GetByPath retrieves a media file by its file path.
func (r *FileRepository) GetByPath(ctx context.Context, path string) (*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files WHERE file_path = $1`
	return scanMediaFile(r.pool.QueryRow(ctx, query, path))
}

// IsActiveFile reports whether media file id is still active in the catalog
// at exactly path. Scanner paths are authoritative here, as for IsActivePath.
// The core checks a transcode node's source grant with it: a node may open a
// granted source only while this holds.
func (r *FileRepository) IsActiveFile(ctx context.Context, id int, path string) (bool, error) {
	var active bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM media_files
			WHERE id = $1
			  AND file_path = $2
			  AND missing_since IS NULL
		)
	`, id, path).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("checking active media file %d: %w", id, err)
	}
	return active, nil
}

// ActiveFileIDs checks a batch of (id, path) pairs in one query and returns
// the set of IDs that are currently active (not missing) at their exact paths.
func (r *FileRepository) ActiveFileIDs(ctx context.Context, ids []int, paths []string) (map[int]bool, error) {
	out := make(map[int]bool, len(ids))
	if len(ids) == 0 || len(ids) != len(paths) {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mf.id
		FROM unnest($1::int[], $2::text[]) AS want(id, path)
		JOIN media_files mf
		  ON mf.id = want.id
		 AND mf.file_path = want.path
		 AND mf.missing_since IS NULL
	`, ids, paths)
	if err != nil {
		return nil, fmt.Errorf("checking active media files batch: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning active media file id: %w", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating active media file ids: %w", err)
	}
	return out, nil
}

// ClaimUnmatched atomically selects a batch of unmatched files and stamps the
// claim time so concurrent matcher loops do not process the same rows.
func (r *FileRepository) ClaimUnmatched(ctx context.Context, limit int) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	rows, err := r.pool.Query(ctx, `
		WITH locked AS (
			SELECT
				mf.id,
				mf.media_folder_id,
				mf.group_key_version,
				mf.content_group_key,
				mf.match_attempted_at,
				CASE
					WHEN lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows')
						AND mf.content_group_key <> ''
					THEN true
					ELSE false
				END AS is_series_group
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		),
		representatives AS (
			SELECT DISTINCT ON (
				locked.media_folder_id,
				CASE WHEN locked.is_series_group THEN locked.group_key_version ELSE 0 END,
				CASE WHEN locked.is_series_group THEN locked.content_group_key ELSE locked.id::text END
			)
				locked.id,
				locked.media_folder_id,
				locked.group_key_version,
				locked.content_group_key,
				locked.is_series_group
			FROM locked
			ORDER BY
				locked.media_folder_id,
				CASE WHEN locked.is_series_group THEN locked.group_key_version ELSE 0 END,
				CASE WHEN locked.is_series_group THEN locked.content_group_key ELSE locked.id::text END,
				locked.match_attempted_at ASC NULLS FIRST,
				locked.id ASC
			LIMIT $2
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND EXISTS (
				SELECT 1
				FROM representatives rep
				WHERE (rep.is_series_group
					AND mf.media_folder_id = rep.media_folder_id
					AND mf.group_key_version = rep.group_key_version
					AND mf.content_group_key = rep.content_group_key)
				   OR (NOT rep.is_series_group AND mf.id = rep.id)
			  )
			RETURNING mf.id
		)
		SELECT `+mfFileColumns+`
		FROM media_files mf
		JOIN representatives rep ON rep.id = mf.id
		ORDER BY mf.id ASC
	`, claimRepresentativeWindow(limit), limit)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched files: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// ClaimUnmatchedNonSeries atomically selects unmatched files for non-TV
// libraries only. This is used when series libraries are routed through the
// native group-backed queue.
func (r *FileRepository) ClaimUnmatchedNonSeries(ctx context.Context, limit int) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	rows, err := r.pool.Query(ctx, `
		WITH locked AS (
			SELECT mf.id
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows')
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE EXISTS (
				SELECT 1
				FROM locked
				WHERE locked.id = mf.id
			)
			RETURNING mf.id
		)
		SELECT `+mfFileColumns+`
		FROM media_files mf
		JOIN locked ON locked.id = mf.id
		ORDER BY mf.id ASC
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched non-series files: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// unmatchedMixedCond selects the files ClaimUnmatchedMixed takes, from
// media_files mf joined to media_folders folders.
const unmatchedMixedCond = `(mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
			  AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')`

// HasUnmatchedMixed reports whether ClaimUnmatchedMixed could claim a file.
func (r *FileRepository) HasUnmatchedMixed(ctx context.Context) (bool, error) {
	var found bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE `+unmatchedMixedCond+`
		)`).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("checking for unmatched mixed files: %w", err)
	}
	return found, nil
}

// ClaimUnmatchedMixed atomically selects unmatched files for mixed libraries
// only, excluding movie and TV libraries that are routed through dedicated
// durable queues.
func (r *FileRepository) ClaimUnmatchedMixed(ctx context.Context, limit int) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	rows, err := r.pool.Query(ctx, `
		WITH locked AS (
			SELECT mf.id
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE `+unmatchedMixedCond+`
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE EXISTS (
				SELECT 1
				FROM locked
				WHERE locked.id = mf.id
			)
			RETURNING mf.id
		)
		SELECT `+mfFileColumns+`
		FROM media_files mf
		JOIN locked ON locked.id = mf.id
		ORDER BY mf.id ASC
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched mixed files: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// IsMatchSuppressed reports whether a raw unmatched file has been cancelled
// from background matching.
func (r *FileRepository) IsMatchSuppressed(ctx context.Context, fileID int) (bool, error) {
	var suppressed bool
	err := r.pool.QueryRow(ctx, `
		SELECT match_suppressed_at IS NOT NULL
		FROM media_files
		WHERE id = $1
	`, fileID).Scan(&suppressed)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("checking match suppression: %w", err)
	}
	return suppressed, nil
}

// CountUnmatchedMatchBacklogByFolder counts raw unmatched files that the
// background matcher can still claim for a library.
func (r *FileRepository) CountUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode RawMatchBacklogMode) (int, error) {
	var total int
	err := r.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.media_folder_id = $1
		  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
		  AND mf.missing_since IS NULL
		  AND mf.match_suppressed_at IS NULL
		  AND folders.enabled = true
		  AND (
			$2 = 'generic'
			OR ($2 = 'non_series' AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows'))
			OR (
				$2 = 'mixed'
				AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
				AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			)
		  )
	`, folderID, string(normalizeRawMatchBacklogMode(mode))).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("counting unmatched match backlog: %w", err)
	}
	return total, nil
}

// CountUnmatchedMatchBacklogByFolders counts raw matcher work for multiple
// libraries in one query. Libraries without eligible files are omitted.
func (r *FileRepository) CountUnmatchedMatchBacklogByFolders(ctx context.Context, folderIDs []int, mode RawMatchBacklogMode) (map[int]int, error) {
	counts := make(map[int]int, len(folderIDs))
	if len(folderIDs) == 0 {
		return counts, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mf.media_folder_id, COUNT(*)
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.media_folder_id = ANY($1)
		  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
		  AND mf.missing_since IS NULL
		  AND mf.match_suppressed_at IS NULL
		  AND folders.enabled = true
		  AND (
			$2 = 'generic'
			OR ($2 = 'non_series' AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows'))
			OR (
				$2 = 'mixed'
				AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
				AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			)
		  )
		GROUP BY mf.media_folder_id
	`, folderIDs, string(normalizeRawMatchBacklogMode(mode)))
	if err != nil {
		return nil, fmt.Errorf("counting unmatched match backlog by folders: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var folderID, count int
		if err := rows.Scan(&folderID, &count); err != nil {
			return nil, fmt.Errorf("scanning unmatched match backlog counts: %w", err)
		}
		counts[folderID] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating unmatched match backlog counts: %w", err)
	}
	return counts, nil
}

// ListUnmatchedMatchBacklogByFolder lists raw unmatched files that are still
// eligible for the background matcher.
func (r *FileRepository) ListUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode RawMatchBacklogMode, limit int, offset int) ([]*models.MediaFile, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	normalizedMode := normalizeRawMatchBacklogMode(mode)
	total, err := r.CountUnmatchedMatchBacklogByFolder(ctx, folderID, normalizedMode)
	if err != nil {
		return nil, 0, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT `+mfFileColumns+`
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.media_folder_id = $1
		  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
		  AND mf.missing_since IS NULL
		  AND mf.match_suppressed_at IS NULL
		  AND folders.enabled = true
		  AND (
			$2 = 'generic'
			OR ($2 = 'non_series' AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows'))
			OR (
				$2 = 'mixed'
				AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
				AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			)
		  )
		ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
		LIMIT $3 OFFSET $4
	`, folderID, string(normalizedMode), limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing unmatched match backlog: %w", err)
	}
	defer rows.Close()

	files, err := scanMediaFiles(rows)
	if err != nil {
		return nil, 0, err
	}
	return files, total, nil
}

// SuppressUnmatchedMatchBacklogByFolder prevents raw unmatched files in a
// library from being claimed by the background matcher until they are retried
// or seen by a new scan.
func (r *FileRepository) SuppressUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode RawMatchBacklogMode) (int, error) {
	normalizedMode := string(normalizeRawMatchBacklogMode(mode))
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_files mf
		SET match_suppressed_at = NOW(), updated_at = NOW()
		FROM media_folders folders
		WHERE folders.id = mf.media_folder_id
		  AND mf.media_folder_id = $1
		  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
		  AND mf.missing_since IS NULL
		  AND mf.match_suppressed_at IS NULL
		  AND folders.enabled = true
		  AND (
			$2 = 'generic'
			OR ($2 = 'non_series' AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows'))
			OR (
				$2 = 'mixed'
				AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
				AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			)
		  )
	`, folderID, normalizedMode)
	if err != nil {
		return 0, fmt.Errorf("suppressing unmatched match backlog: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// RetryUnmatchedMatchBacklogByFolder re-enables raw unmatched files in a
// library and moves them to the front of the background matcher order.
func (r *FileRepository) RetryUnmatchedMatchBacklogByFolder(ctx context.Context, folderID int, mode RawMatchBacklogMode) (int, error) {
	normalizedMode := string(normalizeRawMatchBacklogMode(mode))
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_files mf
		SET match_suppressed_at = NULL,
		    match_attempted_at = NULL,
		    updated_at = NOW()
		FROM media_folders folders
		WHERE folders.id = mf.media_folder_id
		  AND mf.media_folder_id = $1
		  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
		  AND mf.missing_since IS NULL
		  AND folders.enabled = true
		  AND (
			$2 = 'generic'
			OR ($2 = 'non_series' AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows'))
			OR (
				$2 = 'mixed'
				AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
				AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			)
		  )
	`, folderID, normalizedMode)
	if err != nil {
		return 0, fmt.Errorf("retrying unmatched match backlog: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func normalizeRawMatchBacklogMode(mode RawMatchBacklogMode) RawMatchBacklogMode {
	switch mode {
	case RawMatchBacklogNonSeries, RawMatchBacklogMixed:
		return mode
	default:
		return RawMatchBacklogGeneric
	}
}

// ClaimUnmatchedByFolderAndPathPrefix atomically claims unmatched files in a
// subtree. When attemptBefore is non-zero, rows already claimed during the same
// ingest run are excluded so a hard-failing file is attempted at most once.
func (r *FileRepository) ClaimUnmatchedByFolderAndPathPrefix(
	ctx context.Context,
	folderID int,
	pathPrefix string,
	limit int,
	attemptBefore time.Time,
) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	var (
		builder strings.Builder
		args    = []any{folderID, pathPrefix, pathPrefixLike(pathPrefix), claimRepresentativeWindow(limit), limit}
	)
	builder.WriteString(`
		WITH locked AS (
			SELECT
				mf.id,
				mf.media_folder_id,
				mf.group_key_version,
				mf.content_group_key,
				mf.match_attempted_at,
				CASE
					WHEN lower(trim(folders.type)) IN ('series', 'tv', 'show', 'tvshows')
						AND mf.content_group_key <> ''
					THEN true
					ELSE false
				END AS is_series_group
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE mf.media_folder_id = $1
			  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
	`)
	if !attemptBefore.IsZero() {
		args = append(args, attemptBefore)
		builder.WriteString(`
			  AND (mf.match_attempted_at IS NULL OR mf.match_attempted_at < $6)
		`)
	}
	builder.WriteString(`
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		),
		representatives AS (
			SELECT DISTINCT ON (
				locked.media_folder_id,
				CASE WHEN locked.is_series_group THEN locked.group_key_version ELSE 0 END,
				CASE WHEN locked.is_series_group THEN locked.content_group_key ELSE locked.id::text END
			)
				locked.id,
				locked.media_folder_id,
				locked.group_key_version,
				locked.content_group_key,
				locked.is_series_group
			FROM locked
			ORDER BY
				locked.media_folder_id,
				CASE WHEN locked.is_series_group THEN locked.group_key_version ELSE 0 END,
				CASE WHEN locked.is_series_group THEN locked.content_group_key ELSE locked.id::text END,
				locked.match_attempted_at ASC NULLS FIRST,
				locked.id ASC
			LIMIT $5
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE mf.media_folder_id = $1
			  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND EXISTS (
				SELECT 1
				FROM representatives rep
				WHERE (rep.is_series_group
					AND mf.media_folder_id = rep.media_folder_id
					AND mf.group_key_version = rep.group_key_version
					AND mf.content_group_key = rep.content_group_key)
				   OR (NOT rep.is_series_group AND mf.id = rep.id)
			  )
			RETURNING mf.id
		)
		SELECT `)
	builder.WriteString(mfFileColumns)
	builder.WriteString(`
		FROM media_files mf
		JOIN representatives rep ON rep.id = mf.id
		ORDER BY mf.id ASC`)

	rows, err := r.pool.Query(ctx, builder.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched files by path prefix: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// ClaimUnmatchedNonSeriesByFolderAndPathPrefix atomically claims unmatched
// files in a subtree for non-TV libraries only.
func (r *FileRepository) ClaimUnmatchedNonSeriesByFolderAndPathPrefix(
	ctx context.Context,
	folderID int,
	pathPrefix string,
	limit int,
	attemptBefore time.Time,
) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	var (
		builder strings.Builder
		args    = []any{folderID, pathPrefix, pathPrefixLike(pathPrefix), limit}
	)
	builder.WriteString(`
		WITH locked AS (
			SELECT mf.id
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE mf.media_folder_id = $1
			  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows')
			  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
	`)
	if !attemptBefore.IsZero() {
		args = append(args, attemptBefore)
		builder.WriteString(`
			  AND (mf.match_attempted_at IS NULL OR mf.match_attempted_at < $5)
		`)
	}
	builder.WriteString(`
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE EXISTS (
				SELECT 1
				FROM locked
				WHERE locked.id = mf.id
			)
			RETURNING mf.id
		)
		SELECT `)
	builder.WriteString(mfFileColumns)
	builder.WriteString(`
		FROM media_files mf
		JOIN locked ON locked.id = mf.id
		ORDER BY mf.id ASC`)

	rows, err := r.pool.Query(ctx, builder.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched non-series files by path prefix: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// ClaimUnmatchedMixedByFolderAndPathPrefix atomically claims unmatched files
// in a subtree for mixed libraries only.
func (r *FileRepository) ClaimUnmatchedMixedByFolderAndPathPrefix(
	ctx context.Context,
	folderID int,
	pathPrefix string,
	limit int,
	attemptBefore time.Time,
) ([]*models.MediaFile, error) {
	if limit <= 0 {
		limit = 500
	}

	var (
		builder strings.Builder
		args    = []any{folderID, pathPrefix, pathPrefixLike(pathPrefix), limit}
	)
	builder.WriteString(`
		WITH locked AS (
			SELECT mf.id
			FROM media_files mf
			JOIN media_folders folders ON folders.id = mf.media_folder_id
			WHERE mf.media_folder_id = $1
			  AND (mf.content_id IS NULL OR mf.content_id = '') AND mf.extra_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.match_suppressed_at IS NULL
			  AND folders.enabled = true
			  AND lower(trim(folders.type)) NOT IN ('series', 'tv', 'show', 'tvshows', 'movie', 'movies')
			  AND lower(trim(COALESCE(mf.base_type, ''))) NOT IN ('series', 'movie')
			  AND (mf.file_path = $2 OR mf.file_path LIKE $3 ESCAPE '\')
	`)
	if !attemptBefore.IsZero() {
		args = append(args, attemptBefore)
		builder.WriteString(`
			  AND (mf.match_attempted_at IS NULL OR mf.match_attempted_at < $5)
		`)
	}
	builder.WriteString(`
			ORDER BY mf.match_attempted_at ASC NULLS FIRST, mf.id ASC
			LIMIT $4
			FOR UPDATE SKIP LOCKED
		),
		touched AS (
			UPDATE media_files mf
			SET match_attempted_at = NOW()
			WHERE EXISTS (
				SELECT 1
				FROM locked
				WHERE locked.id = mf.id
			)
			RETURNING mf.id
		)
		SELECT `)
	builder.WriteString(mfFileColumns)
	builder.WriteString(`
		FROM media_files mf
		JOIN locked ON locked.id = mf.id
		ORDER BY mf.id ASC`)

	rows, err := r.pool.Query(ctx, builder.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("claiming unmatched mixed files by path prefix: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

func claimRepresentativeWindow(limit int) int {
	if limit <= 0 {
		return 512
	}
	window := limit * 32
	if window < 512 {
		return 512
	}
	return window
}

// MarkMissing hides a file confirmed absent in this library, even if a pending
// move still protects its row from cleanup. A transfer, relink or deletion
// that won the race returns ErrFileNotFound.
func (r *FileRepository) MarkMissing(ctx context.Context, folderID, id int, filePath string, since time.Time) error {
	return r.markMissing(ctx, folderID, id, filePath, since, nil, false)
}

// MarkMissingWrittenBefore leaves a file alone if a later scan has seen it
// since this inventory began. As with a transfer, it returns ErrFileNotFound.
func (r *FileRepository) MarkMissingWrittenBefore(ctx context.Context, folderID, id int, filePath string, since, before time.Time) error {
	return r.markMissing(ctx, folderID, id, filePath, since, &before, false)
}

// A transfer can keep the path and take its timestamp before the scan,
// yet commit after the walk reads the old owner. Check ownership at write time.
func (r *FileRepository) markMissing(ctx context.Context, folderID, id int, filePath string, since time.Time, before *time.Time, protectMoves bool) error {
	tag, err := r.pool.Exec(ctx,
		`UPDATE media_files SET missing_since = $1, updated_at = GREATEST(updated_at, NOW())
		 WHERE id = $2 AND file_path = $3 AND media_folder_id = $4
		   AND ($5::timestamptz IS NULL OR updated_at < $5)
		   AND NOT ($6 AND identity_json ? 'pending_move')`,
		since, id, filePath, folderID, before, protectMoves,
	)
	if err != nil {
		return fmt.Errorf("marking file missing: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrFileNotFound
	}
	return nil
}

// DeleteMissingByFolder deletes media files in the given folder that have been
// marked missing for longer than the grace period. Missing files are already
// hidden from clients; the grace only delays deleting the row so a file that
// reappears within the window restores without re-probing or re-matching.
// A zero grace deletes all missing-marked rows immediately.
//
// Reconciliation needs missing rows to revisit held or protected orphans.
// A video retained for playback history no longer needs its expired files.
//
// Rows whose file_path lies at or under one of protectedRoots are never
// deleted, no matter how long they have been missing: an unreachable library
// root (dead drive, lost mount) is temporarily offline, not removed, so its
// catalog state must survive until the root is reachable again. A scoped sweep also leaves
// pending moves for a full inventory or a retry at the destination. A row that
// still records an unfinished departure is kept until Scanner.finishDepartures
// completes it.
// Returns the number of rows deleted.
func (r *FileRepository) DeleteMissingByFolder(ctx context.Context, folderID int, gracePeriod time.Duration, protectedRoots []string) (int, error) {
	return deleteMissingFiles(ctx, r.pool, folderID, gracePeriod, protectedRoots, time.Time{}, nil)
}

func (r *FileRepository) deleteMissingByFolder(ctx context.Context, folderID int, gracePeriod time.Duration, protectedRoots []string, inventoryAt time.Time) (int, error) {
	return deleteMissingFiles(ctx, r.pool, folderID, gracePeriod, protectedRoots, inventoryAt, nil)
}

// deleteMissingFiles deletes the folder's trashed rows. A book scope replaces
// protectedRoots with its own and limits the sweep to the paths it covers.
func deleteMissingFiles(ctx context.Context, db fileQueryer, folderID int, gracePeriod time.Duration, protectedRoots []string, inventoryAt time.Time, scope *catalog.BookCleanupScope) (int, error) {
	cutoff := time.Now().UTC().Add(-gracePeriod)
	query := `WITH deleted AS (
		DELETE FROM media_files mf
		WHERE mf.media_folder_id = $1
		  AND mf.missing_since IS NOT NULL
		  AND mf.missing_since < $2
		  AND NOT (mf.identity_json ? 'pending_departure')
		  AND NOT EXISTS (
			SELECT 1 FROM media_items mi
			WHERE mi.content_id = mf.content_id
			  AND NOT EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = mi.content_id)
			  AND NOT ` + catalog.HasVideoPlaybackSQL + `
		  )`
	args := []any{folderID, cutoff}
	// Only a complete walk can abandon a pending move. A partial scan
	// can sweep the whole library without ever seeing the destination.
	if inventoryAt.IsZero() || len(protectedRoots) != 0 {
		query += " AND NOT (mf.identity_json ? 'pending_move')"
	} else {
		query += " AND (NOT (mf.identity_json ? 'pending_move') OR mf.updated_at < $3)"
		args = append(args, inventoryAt)
	}
	if scope != nil {
		eligible, eligibleArgs := scope.EligibleFilesSQL(len(args) + 1)
		query += eligible
		args = append(args, eligibleArgs...)
	} else if clauses, clauseArgs := rootCoverageClauses(protectedRoots, len(args)+1); len(clauses) > 0 {
		query += " AND NOT (" + strings.Join(clauses, " OR ") + ")"
		args = append(args, clauseArgs...)
	}
	query += `
		RETURNING mf.id, mf.extra_id
	)` + catalog.ClearEmptiedExtraStillsCTE + `
	SELECT count(*) FROM deleted`
	var deleted int
	if err := db.QueryRow(ctx, query, args...).Scan(&deleted); err != nil {
		return 0, fmt.Errorf("deleting missing files for folder %d: %w", folderID, err)
	}
	return deleted, nil
}

// listRootsWithCatalogedFilesSQL backs ListRootsWithCatalogedFiles. The
// descendants are matched by bytewise range, in an EXISTS of their own, so
// each probe is an index range scan on (media_folder_id, file_path). A LIKE
// pattern taken from the unnested row, or an OR with the exact match, cannot
// become an index condition, and a root with no rows would then read every
// file of the folder.
const listRootsWithCatalogedFilesSQL = `
	SELECT r.root
	FROM unnest($2::text[], $3::text[], $4::text[]) WITH ORDINALITY AS r(root, lower_bound, upper_bound, ord)
	WHERE EXISTS (
		SELECT 1 FROM media_files mf
		WHERE mf.media_folder_id = $1
		  AND mf.file_path ~>=~ r.lower_bound AND mf.file_path ~<~ r.upper_bound
	) OR EXISTS (
		SELECT 1 FROM media_files mf
		WHERE mf.media_folder_id = $1 AND mf.file_path = r.root
	)
	ORDER BY r.ord
`

// ListRootsWithCatalogedFiles returns the subset of roots (in input order)
// that still have any media_files rows at or under them in the folder,
// whether those rows are present or already marked missing.
//
// This is the proactive counterpart to ListRootsWithOnlyMissingFiles. That
// query requires a root to have NO live rows left, which means it can only
// recognise a lost mount after a scan has already marked its files missing —
// i.e. after the damage is done. For deciding whether to mark in the first
// place, the question is simply "does the catalog believe anything lives
// here", because an empty-but-reachable directory that still owns cataloged
// files is the signature of a dropped mount exposing its bare mountpoint.
//
// A genuinely emptied root also matches, which is intended: emptying a root
// is confirmed through the operator's one-time cleanup allowance rather than
// inferred from a single scan.
func (r *FileRepository) ListRootsWithCatalogedFiles(ctx context.Context, folderID int, roots []string) ([]string, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	lowers := make([]string, len(roots))
	uppers := make([]string, len(roots))
	for i, root := range roots {
		lowers[i], uppers[i] = pathscope.DescendantRange(root)
	}
	rows, err := r.pool.Query(ctx, listRootsWithCatalogedFilesSQL, folderID, roots, lowers, uppers)
	if err != nil {
		return nil, fmt.Errorf("querying roots with cataloged files: %w", err)
	}
	defer rows.Close()

	occupied := make([]string, 0)
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return nil, fmt.Errorf("scanning root with cataloged files: %w", err)
		}
		occupied = append(occupied, root)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating roots with cataloged files: %w", err)
	}
	return occupied, nil
}

// ListRootsWithOnlyMissingFiles returns the subset of roots (in input order)
// that still have media_files rows at or under them in the folder but none
// that are present (missing_since IS NULL). A reachable root in this state is
// "suspect empty": it is the on-disk signature of a mount that dropped out
// while leaving an empty, stat-able mountpoint directory, which a
// reachability probe cannot distinguish from an intentionally emptied root.
func (r *FileRepository) ListRootsWithOnlyMissingFiles(ctx context.Context, folderID int, roots []string) ([]string, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	patterns := make([]string, len(roots))
	for i, root := range roots {
		patterns[i] = pathscope.PrefixLike(root)
	}
	rows, err := r.pool.Query(ctx, `
		SELECT r.root
		FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS r(root, pattern, ord)
		WHERE EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.media_folder_id = $1
			  AND (mf.file_path = r.root OR mf.file_path LIKE r.pattern ESCAPE '\')
		)
		AND NOT EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.media_folder_id = $1
			  AND (mf.file_path = r.root OR mf.file_path LIKE r.pattern ESCAPE '\')
			  AND mf.missing_since IS NULL
		)
		ORDER BY r.ord
	`, folderID, roots, patterns)
	if err != nil {
		return nil, fmt.Errorf("querying roots with only missing files: %w", err)
	}
	defer rows.Close()

	suspect := make([]string, 0)
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return nil, fmt.Errorf("scanning suspect-empty root: %w", err)
		}
		suspect = append(suspect, root)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating suspect-empty roots: %w", err)
	}
	return suspect, nil
}

// Confirming an empty root allows cleanup there. It cannot confirm that a
// move was abandoned when the walk could not see every destination.
// Count newly missing files from the same rows the database actually deleted.
func (r *FileRepository) deleteEmptyRootFiles(ctx context.Context, folderID int, ids []int, inventoryAt time.Time, protectMoves bool) (deleted, missing int, contentIDs []string, err error) {
	if len(ids) == 0 {
		return 0, 0, nil, nil
	}
	err = r.pool.QueryRow(ctx, `WITH deleted AS (
		DELETE FROM media_files WHERE media_folder_id = $1 AND id = ANY($2) AND updated_at < $3
		  AND NOT ($4 AND identity_json ? 'pending_move')
		  AND NOT (identity_json ? 'pending_departure')
		RETURNING id, extra_id, missing_since, content_id
	)`+catalog.ClearEmptiedExtraStillsCTE+`
	SELECT count(*), count(*) FILTER (WHERE missing_since IS NULL),
	       array_agg(DISTINCT content_id) FILTER (WHERE content_id IS NOT NULL AND missing_since IS NOT NULL)
	FROM deleted`,
		folderID, ids, inventoryAt, protectMoves,
	).Scan(&deleted, &missing, &contentIDs)
	return deleted, missing, contentIDs, err
}

// outsideRootsFilter matches the folder's files that no configured root covers,
// while loadedPaths are still the library's paths (loadedPathsCurrentSQL). roots
// is never empty: an empty list would put every file outside it.
func outsideRootsFilter(roots, loadedPaths []string) (string, []any, error) {
	if len(roots) == 0 {
		return "", nil, errors.New("no configured roots")
	}
	clauses, rootArgs := rootCoverageClauses(roots, 3)
	args := append([]any{loadedPathsArg(loadedPaths)}, rootArgs...)
	return " AND " + loadedPathsCurrentSQL + " AND NOT (" + strings.Join(clauses, " OR ") + ")", args, nil
}

// listIDsOutsideRoots returns file row ids for a folder whose paths are no
// longer covered by any configured root, or none once an edit has replaced
// loadedPaths, the library paths the scan loaded.
func (r *FileRepository) listIDsOutsideRoots(ctx context.Context, folderID int, roots, loadedPaths []string) ([]int, error) {
	filter, args, err := outsideRootsFilter(roots, loadedPaths)
	if err != nil {
		return nil, fmt.Errorf("listing file ids outside roots: %w", err)
	}
	rows, err := r.pool.Query(ctx, `SELECT id FROM media_files WHERE media_folder_id = $1`+filter, append([]any{folderID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("querying file ids outside roots: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("collecting file ids outside roots: %w", err)
	}
	return ids, nil
}

// deleteOutsideRoots transfers or deletes the rows listIDsOutsideRoots returned.
// It repeats the listing's conditions, because by now an edit may
// have added the path that holds a row, or a scan may have moved the row to a
// file inside roots.
func (r *FileRepository) deleteOutsideRoots(ctx context.Context, folderID int, ids []int, roots, loadedPaths []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	filter, args, err := outsideRootsFilter(roots, loadedPaths)
	if err != nil {
		return 0, fmt.Errorf("deleting files outside roots: %w", err)
	}
	filter += ` AND NOT (identity_json ? 'pending_departure')`
	deleted, err := catalog.RemoveLibraryFiles(ctx, r.pool, folderID, ids, filter, args...)
	if err != nil {
		return 0, fmt.Errorf("deleting files outside roots: %w", err)
	}
	return deleted, nil
}

// GetByFolderAndPathPrefix returns all files for a folder that live under a
// subtree path.
func (r *FileRepository) GetByFolderAndPathPrefix(ctx context.Context, folderID int, pathPrefix string) ([]*models.MediaFile, error) {
	query, args := folderPathPrefixQuery(fileColumns, folderID, pathPrefix)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying files by folder and path prefix: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// folderPathPrefixQuery selects columns for the files of a folder at or under
// pathPrefix. The range bounds let the (media_folder_id, file_path
// text_pattern_ops) index narrow the subtree even under a generic plan, which
// a parameterized LIKE cannot do.
//
// Rows come back in bytewise path order, the order a walk is sorted in. The
// database's own collation compares paths by language rules, which makes sorting
// a large library many times slower. The index could supply this order, but it
// would then read the table a row at a time all over the disk, so the sort uses
// COLLATE "C", which that index doesn't serve.
func folderPathPrefixQuery(columns string, folderID int, pathPrefix string) (string, []any) {
	clauses, args := pathscope.RangeCoverageClauses("file_path", []string{pathPrefix}, 2)
	query := `SELECT ` + columns + ` FROM media_files
		WHERE media_folder_id = $1 AND (` + strings.Join(clauses, " OR ") + `)
		ORDER BY file_path COLLATE "C"`
	return query, append([]any{folderID}, args...)
}

// ListByGroupKey returns all present media files in a logical content group.
func (r *FileRepository) ListByGroupKey(ctx context.Context, folderID int, groupKeyVersion int, contentGroupKey string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE media_folder_id = $1
		  AND group_key_version = $2
		  AND content_group_key = $3
		  AND missing_since IS NULL
		ORDER BY file_path ASC`
	rows, err := r.pool.Query(ctx, query, folderID, groupKeyVersion, contentGroupKey)
	if err != nil {
		return nil, fmt.Errorf("querying files by content group: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// mixedFilmSQL holds for a media_files row (mf) of a mixed library that is no
// episode by its name. It can be a film, or a stray video of the show whose
// folder it lies in. A group override can make it part of a series without
// changing its base_type.
const mixedFilmSQL = `(lower(trim(mf.base_type)) = 'movie'
	AND EXISTS (
		SELECT 1 FROM media_folders folder
		WHERE folder.id = mf.media_folder_id AND lower(trim(folder.type)) = 'mixed'
	)
	AND NOT EXISTS (` + groupOverrideSQL + ` AND o.forced_type = 'series'))`

const groupOverrideSQL = `
		SELECT 1 FROM media_group_overrides o
		WHERE o.media_folder_id = mf.media_folder_id
		  AND o.group_key_version = mf.group_key_version
		  AND o.content_group_key = mf.content_group_key`

// ownFilmSQL narrows mixedFilmSQL to the films that work on the show in the same
// folder leaves out: those already matched as a film without looking like an
// episode, and those that
// naming.InferGroupIdentity recorded with another title or year than the
// folder's, with a name that is just a title and year, or with a TMDB or IMDb ID
// that is not the folder's. A folder without a year, such as Downloads, says less
// about its files: there a dated name is a film's unless it begins with the
// folder's title, as a show's own videos do.
const ownFilmSQL = `(` + mixedFilmSQL + ` AND ((mf.identity_json->>'has_episode_shape' IS DISTINCT FROM 'true' AND COALESCE((
		SELECT film.type = 'movie' AND lower(trim(film.status)) = 'matched' FROM media_items film
		WHERE film.content_id = mf.content_id), false)) OR ` + namedFilmSQL + `))`

// A title's words, each followed by a space: "mr robot " for "Mr. Robot" and
// "Mr.Robot", and "office " for "The Office".
const (
	stemWordsSQL   = `regexp_replace(regexp_replace(lower(mf.identity_json->>'stem_title') || ' ', '[[:punct:][:space:]]+', ' ', 'g'), '^ ?((the|an?) )?', '')`
	parentWordsSQL = `regexp_replace(regexp_replace(lower(mf.identity_json->>'parent_title') || ' ', '[[:punct:][:space:]]+', ' ', 'g'), '^ ?((the|an?) )?', '')`
)

const namedFilmSQL = `COALESCE(
		mf.identity_json->'reasons' ?| ARRAY['unrelated_title', 'unrelated_title_resolved_by_provider_ids']
		OR (mf.identity_json->>'stem_year' <> '0' AND (
			mf.identity_json->>'parent_year' NOT IN ('0', mf.identity_json->>'stem_year')
			OR mf.identity_json->>'stem_remainder' = ''
			OR (mf.identity_json->>'parent_year' = '0' AND mf.identity_json->>'stem_title' <> ''
				AND NOT starts_with(` + stemWordsSQL + `, ` + parentWordsSQL + `))))
		OR (mf.content_group_key ~ '\|movie\|anchor\|(tmdb|imdb)-'
			AND mf.observed_root_path !~* ('(tt|tmdb(id)?[-= ]*)' || substring(mf.content_group_key FROM '[0-9]+$') || '([^0-9]|$)')), false)`

// OnlyLinkMakesFilm reports whether nothing but its link to a film keeps a file
// of a mixed library from following the show whose folder it lies in. Without
// episodes in that folder there is no such show.
func (r *FileRepository) OnlyLinkMakesFilm(ctx context.Context, folderID int, path string) (bool, error) {
	var only bool
	err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files mf
		WHERE mf.media_folder_id = $1 AND mf.file_path = $2 AND `+mixedFilmSQL+` AND NOT `+namedFilmSQL+`
		  AND EXISTS (SELECT 1 FROM media_files episode
			WHERE episode.media_folder_id = mf.media_folder_id AND episode.observed_root_path = mf.observed_root_path
			  AND episode.base_type = 'series'))`, folderID, path).Scan(&only)
	if err != nil {
		return false, fmt.Errorf("checking what makes a file a film: %w", err)
	}
	return only, nil
}

// ReleaseEpisodesOfFilm unlinks the episodes that an older server put on a film
// because they lie in its folder, and returns that folder's root, or "" when
// there are none. Files an admin gave to the film stay.
func (r *FileRepository) ReleaseEpisodesOfFilm(ctx context.Context, folderID int, filmPath, filmID string) (string, error) {
	var root string
	err := r.pool.QueryRow(ctx, `
		WITH released AS (
			UPDATE media_files mf
			SET content_id = NULL, updated_at = NOW()
			FROM media_files film
			WHERE film.media_folder_id = $1 AND film.file_path = $2
			  AND mf.media_folder_id = $1 AND mf.observed_root_path = film.observed_root_path
			  AND mf.content_id = $3 AND mf.base_type = 'series'
			  AND mf.missing_since IS NULL AND mf.extra_id IS NULL
			  AND NOT EXISTS (`+groupOverrideSQL+` AND o.forced_type = 'movie')
			  AND NOT EXISTS (
				SELECT 1 FROM media_identity_overrides o
				WHERE o.media_folder_id = mf.media_folder_id AND o.scope = 'file' AND o.file_path = mf.file_path)
			RETURNING mf.observed_root_path
		)
		SELECT COALESCE(max(observed_root_path), '') FROM released`, folderID, filmPath, filmID).Scan(&root)
	if err != nil {
		return "", fmt.Errorf("unlinking the episodes on a film: %w", err)
	}
	return root, nil
}

// IsStrayVideo reports whether a file reads as a film of a mixed library but has
// nothing that makes it one of its own, so that it can belong to the show whose
// folder it lies in.
func (r *FileRepository) IsStrayVideo(ctx context.Context, fileID int) (bool, error) {
	var stray bool
	err := r.pool.QueryRow(ctx, `SELECT `+mixedFilmSQL+` AND NOT `+ownFilmSQL+` FROM media_files mf WHERE mf.id = $1`, fileID).Scan(&stray)
	if err != nil {
		return false, fmt.Errorf("checking for a stray video: %w", err)
	}
	return stray, nil
}

// ShowOfStrayVideo reports whether a stray video lies in a folder with episodes
// and has no name of its own there: it looks like an episode, or lacks the year
// that a film named like the folder has. Then it is the show's, whatever film a
// provider knows by the folder's title. showID is empty until the show is linked.
func (r *FileRepository) ShowOfStrayVideo(ctx context.Context, fileID int) (showID string, stray bool, err error) {
	err = r.pool.QueryRow(ctx, `
		SELECT COALESCE((array_agg(show.content_id ORDER BY (lower(trim(show.status)) = 'matched') DESC, episode.id)
			FILTER (WHERE show.content_id IS NOT NULL))[1], ''), COUNT(episode.id) > 0
		FROM media_files mf
		JOIN media_files episode ON episode.media_folder_id = mf.media_folder_id AND episode.observed_root_path = mf.observed_root_path
			AND episode.base_type = 'series' AND episode.missing_since IS NULL AND episode.extra_id IS NULL
		LEFT JOIN media_items show ON show.content_id = episode.content_id AND show.type = 'series'
		WHERE mf.id = $1 AND `+mixedFilmSQL+` AND NOT `+ownFilmSQL+`
		  AND (mf.identity_json->>'has_episode_shape' = 'true'
			OR (mf.identity_json->>'stem_year' = '0' AND mf.identity_json->>'parent_trusted' = 'true'))`, fileID).Scan(&showID, &stray)
	if err != nil {
		return "", false, fmt.Errorf("finding the show of a stray video: %w", err)
	}
	return showID, stray, nil
}

// ListSeriesFilesByObservedRootPath is ListByObservedRootPath without the
// films that share the show's folder.
func (r *FileRepository) ListSeriesFilesByObservedRootPath(ctx context.Context, folderID int, observedRootPath string) ([]*models.MediaFile, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+mfFileColumns+` FROM media_files mf
		WHERE mf.media_folder_id = $1
		  AND mf.observed_root_path = $2
		  AND mf.missing_since IS NULL
		  AND NOT `+ownFilmSQL+`
		ORDER BY mf.file_path ASC`, folderID, observedRootPath)
	if err != nil {
		return nil, fmt.Errorf("querying series files by observed root path: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// ListSeriesFilesByPathPrefix is GetByFolderAndPathPrefix without the films and
// stray videos of a mixed library that no show holds, and without the files an
// admin made films.
func (r *FileRepository) ListSeriesFilesByPathPrefix(ctx context.Context, folderID int, pathPrefix string) ([]*models.MediaFile, error) {
	clauses, args := pathscope.RangeCoverageClauses("mf.file_path", []string{pathPrefix}, 2)
	rows, err := r.pool.Query(ctx, `SELECT `+mfFileColumns+` FROM media_files mf
		WHERE mf.media_folder_id = $1 AND (`+strings.Join(clauses, " OR ")+`)
		  AND NOT (`+mixedFilmSQL+` AND NOT EXISTS (
			SELECT 1 FROM media_items show WHERE show.content_id = mf.content_id AND show.type = 'series'))
		  AND NOT EXISTS (`+groupOverrideSQL+` AND o.forced_type = 'movie')
		ORDER BY mf.file_path ASC`, append([]any{folderID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("querying series files by path prefix: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// ListByObservedRootPath returns all present media files sharing one observed
// root path inside a media folder.
func (r *FileRepository) ListByObservedRootPath(ctx context.Context, folderID int, observedRootPath string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE media_folder_id = $1
		  AND observed_root_path = $2
		  AND missing_since IS NULL
		ORDER BY file_path ASC`
	rows, err := r.pool.Query(ctx, query, folderID, observedRootPath)
	if err != nil {
		return nil, fmt.Errorf("querying files by observed root path: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// GetByContentID returns all media files linked to the given content ID,
// excluding files that are missing. This preserves the long-standing id order
// used by the general catalog and playback paths.
func (r *FileRepository) GetByContentID(ctx context.Context, contentID string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE content_id = $1 AND missing_since IS NULL
		ORDER BY id ASC`
	rows, err := r.pool.Query(ctx, query, contentID)
	if err != nil {
		return nil, fmt.Errorf("querying files by content_id: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// GetByContentIDPresentation is the audiobook presentation ordering variant.
// Multipart books use the scanner-assigned part index. Rows that predate the
// column have no index and SQL cannot apply naturalPathLess to them, so those
// legacy rows are re-sorted in Go after the query; part10.m4b must follow
// part2.m4b for them too. Keeping this separate avoids changing ordering
// assumptions in movie and series playback.
func (r *FileRepository) GetByContentIDPresentation(ctx context.Context, contentID string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE content_id = $1 AND missing_since IS NULL
		ORDER BY COALESCE(presentation_part_index, 2147483647), file_path ASC, id ASC`
	rows, err := r.pool.Query(ctx, query, contentID)
	if err != nil {
		return nil, fmt.Errorf("querying presentation files by content_id: %w", err)
	}
	defer rows.Close()
	files, err := scanMediaFiles(rows)
	if err != nil {
		return nil, err
	}
	sortPresentationFiles(files)
	return files, nil
}

// ListByContentIDsPresentation is GetByContentIDPresentation for several
// content IDs in one query, grouped by content ID.
func (r *FileRepository) ListByContentIDsPresentation(ctx context.Context, contentIDs []string) (map[string][]*models.MediaFile, error) {
	grouped := make(map[string][]*models.MediaFile, len(contentIDs))
	if len(contentIDs) == 0 {
		return grouped, nil
	}
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE content_id = ANY($1) AND missing_since IS NULL
		ORDER BY content_id, COALESCE(presentation_part_index, 2147483647), file_path ASC, id ASC`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying presentation files by content_ids: %w", err)
	}
	defer rows.Close()
	files, err := scanMediaFiles(rows)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		grouped[file.ContentID] = append(grouped[file.ContentID], file)
	}
	for _, group := range grouped {
		sortPresentationFiles(group)
	}
	return grouped, nil
}

// sortPresentationFiles orders multipart rows for one content ID: indexed rows
// by part index, then legacy rows without one by natural file path. The SQL
// ordering already places the null-index group last, so this only fixes the
// intra-group lexical order (part10 before part2) that SQL cannot express.
func sortPresentationFiles(files []*models.MediaFile) {
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		if a == nil || b == nil {
			return b == nil && a != nil
		}
		aIndexed := a.PresentationPartIndex > 0
		bIndexed := b.PresentationPartIndex > 0
		switch {
		case aIndexed && bIndexed:
			return a.PresentationPartIndex < b.PresentationPartIndex
		case aIndexed != bIndexed:
			return aIndexed
		}
		if a.FilePath != b.FilePath {
			return naturalPathLess(a.FilePath, b.FilePath)
		}
		return a.ID < b.ID
	})
}

// FirstDurationsByContentIDs returns the probed duration (seconds) of the
// first live file backing each content id, using the same "first file with
// duration > 0, ordered by id" rule as the v1 API's contentDurationSeconds.
// Ids with no live probed file are absent from the map. Resolution is
// intentionally not access-scoped; callers have already filtered the items.
func (r *FileRepository) FirstDurationsByContentIDs(ctx context.Context, contentIDs []string) (map[string]int, error) {
	result := make(map[string]int)
	if len(contentIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT ON (content_id) content_id, duration
		FROM media_files
		WHERE content_id = ANY($1)
		  AND episode_id IS NULL
		  AND missing_since IS NULL
		  AND duration > 0
		ORDER BY content_id, id ASC`, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying first durations by content ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var contentID string
		var duration int
		if err := rows.Scan(&contentID, &duration); err != nil {
			return nil, fmt.Errorf("scanning first duration by content id: %w", err)
		}
		result[contentID] = duration
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating first durations by content ids: %w", err)
	}
	return result, nil
}

// GetByExtraID returns the live files backing a local extra
// (media_extras.content_id). Extras files carry no content_id/episode_id, so
// this is their only ownership lookup.
func (r *FileRepository) GetByExtraID(ctx context.Context, extraID string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE extra_id = $1 AND missing_since IS NULL
		ORDER BY id ASC`
	rows, err := r.pool.Query(ctx, query, extraID)
	if err != nil {
		return nil, fmt.Errorf("querying files by extra_id: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// An unmatched movie can display an extra once its queue row retains that
// path for a possible rebind. A pending skeleton must wait for matching.
const extraParentID = `COALESCE(e.series_id, CASE WHEN NOT EXISTS (
	SELECT 1 FROM movie_match_queue q JOIN media_items mi ON mi.content_id = mf.content_id
	WHERE q.media_file_id = mf.id AND q.state IN ('pending', 'parked')
	  AND (lower(trim(mi.status)) = 'pending'
	       OR (lower(trim(mi.status)) IN ('unmatched', 'ambiguous')
	           AND NOT COALESCE($4 = ANY(q.deferred_extra_paths), false)))
) THEN NULLIF(mf.content_id, '') END)`

// The movie queue stops claiming a job beneath a root the matcher skipped as
// a misplaced series, so that job neither keeps an owner open nor carries an
// extra.
const notUnderSkippedSeries = `NOT EXISTS (SELECT 1 FROM skipped_media_roots sr
	WHERE sr.media_folder_id = mf.media_folder_id AND sr.reason = '` + models.SkippedRootSeriesInMovieLibrary + `'
	  AND strpos(mf.file_path, sr.root_path || '/') = 1)`

// A missing owner may still resolve. Distinct known owners cannot agree.
type extraParent struct {
	id        string
	ambiguous bool
}

const extraParentSelection = `CASE WHEN count(owner) = count(*) AND min(owner) = max(owner) THEN min(owner) ELSE '' END,
		       COALESCE(min(owner) <> max(owner), false)`

// Prefer an exact filename stem to dotted variants such as Movie.1080p.mkv.
// Within the winning group every primary must agree, including pending files.
func findExtraParentForStem(ctx context.Context, db fileQueryer, folderID int, dir, stem, extraPath string, excludePaths []string) (*extraParent, error) {
	base := filepath.Join(dir, stem)
	var parent extraParent
	err := db.QueryRow(ctx, `
		WITH candidates AS (
			SELECT `+extraParentID+` AS owner,
			       substr(mf.file_path, length($3::text) + 2) AS suffix
			FROM media_files mf LEFT JOIN episodes e ON e.content_id = mf.episode_id
			WHERE mf.media_folder_id = $1 AND mf.file_path LIKE $2 ESCAPE '\'
			  AND mf.extra_id IS NULL AND mf.file_path <> ALL($5::text[])
			  AND (mf.missing_since IS NULL OR mf.content_id IS NOT NULL OR mf.episode_id IS NOT NULL)
		)
		SELECT `+extraParentSelection+`
		FROM candidates WHERE strpos(suffix, '/') = 0
		GROUP BY strpos(suffix, '.') = 0
		ORDER BY (strpos(suffix, '.') = 0) DESC LIMIT 1`, folderID, pathscope.EscapeLike(base)+".%", base, extraPath, stemExclusions(excludePaths, base)).Scan(&parent.id, &parent.ambiguous)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("finding parent by stem: %w", err)
	}
	return &parent, nil
}

// Rows marked missing still count: dropping them could leave a sibling as the sole
// owner and bind the extra to the wrong item. A movie library queues each
// movie file as it writes it, so there an unlinked file counts only while a
// match job that can still run holds it: the matcher leaves a skipped file,
// such as a stray episode, unlinked for good. Other libraries queue later or
// not at all, and the stem lookup always counts unlinked files, so a new
// movie's own trailer waits for its match. Rows at excludePaths are ignored:
// they are extras still carrying a primary link from before they were
// classified.
func findExtraParentForDir(ctx context.Context, db fileQueryer, folderID int, dir, extraPath string, excludePaths []string) (extraParent, error) {
	if excludePaths == nil {
		excludePaths = []string{}
	}
	// Three distinct rows suffice for two known owners plus a possible NULL.
	var parent extraParent
	err := db.QueryRow(ctx, `
		WITH candidates AS (
			SELECT DISTINCT `+extraParentID+` AS owner
			FROM media_files mf
			LEFT JOIN episodes e ON e.content_id = mf.episode_id
			WHERE mf.media_folder_id = $1
			  AND mf.file_path LIKE $2 ESCAPE '\'
			  AND mf.file_path <> ALL($3::text[])
			  AND mf.extra_id IS NULL
			  AND (mf.content_id IS NOT NULL OR mf.episode_id IS NOT NULL OR (mf.missing_since IS NULL AND (
				NOT EXISTS (SELECT 1 FROM media_folders f WHERE f.id = $1 AND lower(trim(f.type)) IN ('movie', 'movies'))
				OR EXISTS (SELECT 1 FROM movie_match_queue q
					WHERE q.media_file_id = mf.id AND q.state IN ('pending', 'parked') AND `+notUnderSkippedSeries+`))))
			LIMIT 3
		)
		SELECT `+extraParentSelection+`
		FROM candidates`, folderID, pathPrefixLike(dir), excludePaths, extraPath).Scan(&parent.id, &parent.ambiguous)
	if err != nil {
		return extraParent{}, fmt.Errorf("finding parent by dir: %w", err)
	}
	return parent, nil
}

// findShowOfFolder returns the show whose folder dir is, or "" when dir holds no
// show, files of several, or episodes that have no show yet. In a mixed library films can lie in there too, but
// the extras are the show's.
func findShowOfFolder(ctx context.Context, db fileQueryer, folderID int, dir string, excludePaths []string) (string, error) {
	clauses, args := pathscope.RangeCoverageClauses("mf.file_path", []string{dir}, 3)
	var showID string
	err := db.QueryRow(ctx, `
		SELECT CASE WHEN min(show.content_id) = max(show.content_id)
		              AND bool_or(show.content_id IS NOT NULL AND mf.observed_root_path = $3)
		              AND NOT bool_or(mf.content_id IS NULL AND mf.base_type = 'series' AND mf.missing_since IS NULL)
		            THEN min(show.content_id) ELSE '' END
		FROM media_files mf
		LEFT JOIN media_items show ON show.content_id = mf.content_id AND show.type = 'series'
		WHERE mf.media_folder_id = $1 AND `+clauses[0]+`
		  AND mf.extra_id IS NULL AND mf.file_path <> ALL(COALESCE($2::text[], '{}'))`,
		append([]any{folderID, excludePaths}, args...)...).Scan(&showID)
	if err != nil {
		return "", fmt.Errorf("finding the show of a folder: %w", err)
	}
	return showID, nil
}

// ListByContentIDs returns media files grouped by content ID for the given
// content IDs, excluding files that are marked missing.
func (r *FileRepository) ListByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaFile, error) {
	grouped := make(map[string][]*models.MediaFile, len(contentIDs))
	if len(contentIDs) == 0 {
		return grouped, nil
	}

	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE content_id = ANY($1) AND missing_since IS NULL
		ORDER BY content_id ASC, id ASC`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying files by content_ids: %w", err)
	}
	defer rows.Close()

	files, err := scanMediaFiles(rows)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		grouped[file.ContentID] = append(grouped[file.ContentID], file)
	}
	return grouped, nil
}

// ListOverlayFilesByContentIDs returns a lightweight media-file projection for
// building overlay summaries, grouped by content ID.
func (r *FileRepository) ListOverlayFilesByContentIDs(ctx context.Context, contentIDs []string) (map[string][]*models.MediaFile, error) {
	grouped := make(map[string][]*models.MediaFile, len(contentIDs))
	if len(contentIDs) == 0 {
		return grouped, nil
	}

	query := `SELECT ` + overlayFileColumns + ` FROM media_files
		WHERE content_id = ANY($1) AND missing_since IS NULL
		ORDER BY content_id ASC, id ASC`
	rows, err := r.pool.Query(ctx, query, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying overlay files by content_ids: %w", err)
	}
	defer rows.Close()

	files, err := scanOverlayMediaFiles(rows)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.ContentID == "" {
			continue
		}
		grouped[file.ContentID] = append(grouped[file.ContentID], file)
	}
	return grouped, nil
}

// servedEpisodeRows reads the served episode ID that prefixes each row of a
// query joined to catalog.ServedEpisodeFilesSQL, in row order. A later episode
// of a multi-episode file differs from the file's own episode_id.
type servedEpisodeRows struct {
	pgx.Rows
	episodeIDs []string
}

func (r *servedEpisodeRows) Scan(dest ...any) error {
	var episodeID string
	if err := r.Rows.Scan(append([]any{&episodeID}, dest...)...); err != nil {
		return err
	}
	r.episodeIDs = append(r.episodeIDs, episodeID)
	return nil
}

// ListByEpisodeIDs returns media files grouped by episode ID for the given
// episode IDs, excluding files that are marked missing. A multi-episode file
// is listed under every requested episode it spans.
func (r *FileRepository) ListByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error) {
	return r.listServedEpisodeFiles(ctx, episodeIDs, mfFileColumns, scanMediaFiles, "files")
}

// ListOverlayFilesByEpisodeIDs returns a lightweight media-file projection for
// building overlay summaries, grouped by episode ID.
func (r *FileRepository) ListOverlayFilesByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error) {
	return r.listServedEpisodeFiles(ctx, episodeIDs, mfOverlayFileColumns, scanOverlayMediaFiles, "overlay files")
}

// ListEpisodeListFilesByEpisodeIDs returns the media-file projection a
// season's episode list renders (mfEpisodeListFileColumns), grouped by
// episode ID.
func (r *FileRepository) ListEpisodeListFilesByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string][]*models.MediaFile, error) {
	return r.listServedEpisodeFiles(ctx, episodeIDs, mfEpisodeListFileColumns, scanEpisodeListMediaFiles, "episode list files")
}

// listServedEpisodeFiles selects columns for the files served under the given
// episodes and groups them by episode ID, in episode then file ID order. Files
// marked missing are left out, and a multi-episode file is listed under every
// requested episode it spans.
func (r *FileRepository) listServedEpisodeFiles(
	ctx context.Context,
	episodeIDs []string,
	columns string,
	scan func(pgx.Rows) ([]*models.MediaFile, error),
	what string,
) (map[string][]*models.MediaFile, error) {
	grouped := make(map[string][]*models.MediaFile, len(episodeIDs))
	if len(episodeIDs) == 0 {
		return grouped, nil
	}

	query := `SELECT served.episode_id, ` + columns + `
		FROM (` + catalog.ServedEpisodeFilesSQL + `) served(episode_id, file_id)
		JOIN media_files mf ON mf.id = served.file_id
		ORDER BY served.episode_id ASC, mf.id ASC`
	// Each connection keeps one generic plan. Planning takes about 1 ms,
	// several times what a short season takes to read. PostgreSQL would plan
	// again for every list shorter than ten, because the generic plan is
	// priced for ten episodes; longer lists already run on it. Both branches
	// look up each requested episode by index whatever the list's length.
	var served *servedEpisodeRows
	var files []*models.MediaFile
	var scanErr error
	err := readtx.Query(ctx, r.pool, query, []any{episodeIDs}, func(rows pgx.Rows) error {
		served = &servedEpisodeRows{Rows: rows}
		files, scanErr = scan(served)
		return scanErr
	}, readtx.GenericPlan)
	if scanErr != nil {
		return nil, scanErr
	}
	if err != nil {
		return nil, fmt.Errorf("querying %s by episode_ids: %w", what, err)
	}
	for i, file := range files {
		grouped[served.episodeIDs[i]] = append(grouped[served.episodeIDs[i]], file)
	}
	return grouped, nil
}

// UpdateContentID links a primary file to its matched item. If the scanner
// moved the file or converted it to an extra after the matcher read it,
// the stale write returns ErrFileMoved. A missing row returns ErrFileNotFound.
func (r *FileRepository) UpdateContentID(ctx context.Context, fileID int, filePath, contentID string) error {
	tag, err := r.pool.Exec(ctx,
		"UPDATE media_files SET content_id = $1, updated_at = NOW() WHERE id = $2 AND file_path = $3 AND extra_id IS NULL",
		contentID, fileID, filePath)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return r.unwrittenFileError(ctx, fileID)
	}
	return nil
}

// UnlinkContentID undoes a link the caller made with UpdateContentID: it
// clears content_id only while the row still carries contentID, wherever the
// row is now, since a scan may have moved it with its links meanwhile
// (RelinkMovedFile). A row that another writer linked elsewhere, or that
// lost the link already, is left alone; unlinked then reports false.
func (r *FileRepository) UnlinkContentID(ctx context.Context, fileID int, contentID string) (unlinked bool, err error) {
	tag, err := r.pool.Exec(ctx,
		"UPDATE media_files SET content_id = NULL, updated_at = NOW() WHERE id = $1 AND content_id = $2",
		fileID, contentID)
	if err != nil {
		return false, fmt.Errorf("unlinking media file %d from %s: %w", fileID, contentID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// unwrittenFileError explains a path-fenced write that matched no row:
// ErrFileNotFound when the row is gone, ErrFileMoved for a stale match.
func (r *FileRepository) unwrittenFileError(ctx context.Context, fileID int) error {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files WHERE id = $1)`, fileID).Scan(&exists); err != nil {
		return fmt.Errorf("checking media file %d: %w", fileID, err)
	}
	if !exists {
		return ErrFileNotFound
	}
	return ErrFileMoved
}

// UpdateContentIDByObservedRootPath assigns one series to all present files
// under the same observed root path in a media folder. A film a mixed library
// keeps in the show's folder shares that root and keeps its own item, as do
// files an admin split pinned with a file-scope identity override. It returns
// the number of files relinked and the distinct content IDs they were linked
// to before, so the caller can reconcile memberships those items may have lost.
func (r *FileRepository) UpdateContentIDByObservedRootPath(ctx context.Context, folderID int, observedRootPath, contentID string) (int, []string, error) {
	// The self-join reads each row as it was before the update.
	var updated int
	var replaced []string
	if err := r.pool.QueryRow(ctx, `
		WITH relinked AS (
			UPDATE media_files mf
			SET content_id = $1, updated_at = NOW()
			FROM media_files previous
			WHERE previous.id = mf.id
			  AND mf.media_folder_id = $2
			  AND mf.observed_root_path = $3
			  AND mf.missing_since IS NULL
			  AND mf.extra_id IS NULL
			  AND NOT `+ownFilmSQL+`
			  AND (mf.content_id IS NULL OR mf.content_id <> $1)
			  AND NOT EXISTS (
				SELECT 1
				FROM media_identity_overrides o
				WHERE o.media_folder_id = mf.media_folder_id
				  AND o.scope = 'file'
				  AND o.file_path = mf.file_path
			  )
			RETURNING previous.content_id
		)
		SELECT COUNT(*)::int,
		       COALESCE(array_agg(DISTINCT content_id) FILTER (WHERE content_id IS NOT NULL AND content_id <> ''), ARRAY[]::text[])
		FROM relinked
	`, contentID, folderID, observedRootPath).Scan(&updated, &replaced); err != nil {
		return 0, nil, fmt.Errorf("updating content_id by observed root path: %w", err)
	}
	return updated, replaced, nil
}

// ClearContentLinksByPathPrefix removes content and episode link fields for
// present files beneath a specific root path in one media folder.
func (r *FileRepository) ClearContentLinksByPathPrefix(ctx context.Context, folderID int, pathPrefix string) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin clearing media file content links transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	cleared, err := clearContentLinksByPathPrefix(ctx, tx, folderID, pathPrefix, "", "")
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit clearing media file content links transaction: %w", err)
	}
	return cleared, nil
}

// ClearSeriesForRefresh verifies the queued owner before clearing claims or
// links. Lock files in the same order as Match Item. The snapshot also keeps
// a newly scanned file out of the later UPDATE if it was not checked here.
// A film or stray video with an item of its own below a mixed library's show
// neither counts against the owner nor loses its link.
func (r *FileRepository) ClearSeriesForRefresh(ctx context.Context, folderID int, pathPrefix, root, seriesID, jobID string) error {
	// A concurrent membership restore can invalidate the snapshot. Check
	// ownership again in the same transaction as each unlink attempt.
	return catalog.RetryOnDeadlock(ctx, func() error {
		return r.clearSeriesForRefreshOnce(ctx, folderID, pathPrefix, root, seriesID, jobID)
	})
}

func (r *FileRepository) clearSeriesForRefreshOnce(ctx context.Context, folderID int, pathPrefix, root, seriesID, jobID string) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var owned, resumable bool
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(bool_and(content_id IS NOT DISTINCT FROM $4), false),
		       count(content_id) < count(*) AND $5::text <> ''
		       AND bool_and(refresh_unlink_job_id IS NOT DISTINCT FROM $5
		                    AND (content_id IS NULL OR content_id=$4))
		       AND EXISTS (
		           SELECT FROM media_item_libraries WHERE media_folder_id=$1 AND content_id=$4
		       )
		FROM (
			SELECT content_id, refresh_unlink_job_id FROM media_files mf
			WHERE media_folder_id=$1 AND missing_since IS NULL AND extra_id IS NULL
			  AND (file_path=$2 OR file_path LIKE $3)
			  AND NOT (content_id IS DISTINCT FROM $4 AND `+mixedFilmSQL+`)
			ORDER BY id FOR UPDATE
		) AS files`, folderID, pathPrefix, pathPrefixLike(pathPrefix), seriesID, jobID).Scan(&owned, &resumable)
	if err != nil {
		return fmt.Errorf("checking series refresh ownership: %w", err)
	}
	// A scan can stop after relinking only some files. While any remain
	// unlinked, only the job that cleared them can resume the scan.
	if resumable && seriesID != "" {
		return nil
	}
	if !owned || seriesID == "" {
		return errors.New("series refresh scope changed since the request was queued")
	}
	if err := catalog.ClearSeriesClaimsTx(ctx, tx, folderID, pathPrefix, root, seriesID); err != nil {
		return err
	}
	if _, err := clearContentLinksByPathPrefix(ctx, tx, folderID, pathPrefix, jobID, seriesID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// clearContentLinksByPathPrefix clears the links below pathPrefix. With a
// seriesID, a mixed library's films and stray videos linked elsewhere keep theirs.
func clearContentLinksByPathPrefix(ctx context.Context, tx pgx.Tx, folderID int, pathPrefix, jobID, seriesID string) (int, error) {
	var cleared int
	var oldEpisodeIDs []string
	var affectedSeriesIDs []string
	err := tx.QueryRow(ctx, `
		WITH previous AS (
			SELECT id, media_folder_id, episode_id AS old_episode_id
			FROM media_files mf
			WHERE media_folder_id = $1
			  AND missing_since IS NULL
			  AND (file_path = $2 OR file_path LIKE $3 ESCAPE '\')
			  AND NOT ($5::text <> '' AND content_id IS DISTINCT FROM $5 AND `+mixedFilmSQL+`)
			  AND (
				content_id IS NOT NULL OR
				episode_id IS NOT NULL OR
				season_number IS NOT NULL OR
				episode_number IS NOT NULL OR
				($4::text <> '' AND extra_id IS NULL)
			  )
		),
		cleared AS (
			UPDATE media_files
			SET content_id = NULL,
				refresh_unlink_job_id = NULLIF($4, ''),
				episode_id = NULL,
				season_number = NULL,
				episode_number = NULL,
				updated_at = NOW()
			WHERE id IN (SELECT id FROM previous)
			RETURNING id
		)
		SELECT COUNT(*)::int,
		       COALESCE(
			       array_agg(DISTINCT p.old_episode_id) FILTER (WHERE p.old_episode_id IS NOT NULL),
			       ARRAY[]::text[]
		       ),
		       COALESCE(
			       array_agg(DISTINCT e.series_id) FILTER (WHERE e.series_id IS NOT NULL),
			       ARRAY[]::text[]
		       )
		FROM cleared c
		JOIN previous p ON p.id = c.id
		LEFT JOIN episodes e ON e.content_id = p.old_episode_id
	`, folderID, pathPrefix, pathPrefixLike(pathPrefix), jobID, seriesID).Scan(&cleared, &oldEpisodeIDs, &affectedSeriesIDs)
	if err != nil {
		return 0, fmt.Errorf("clearing media file content links by path prefix: %w", err)
	}
	if len(oldEpisodeIDs) > 0 {
		if _, err := tx.Exec(ctx, `
			DELETE FROM episode_libraries el
			WHERE el.media_folder_id = $1
			  AND el.episode_id IN `+catalog.SpanReachSQL("$2::text[]")+`
			  AND `+catalog.NoServingEpisodeFileSQL+`
		`, folderID, oldEpisodeIDs); err != nil {
			return 0, fmt.Errorf("deleting stale episode library links by path prefix: %w", err)
		}
		if err := catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, affectedSeriesIDs); err != nil {
			return 0, err
		}
	}
	return cleared, nil
}

// UpdateEpisodeLink sets the episode linkage fields on a media file. Like
// UpdateContentID it applies only while the row still has filePath, the path
// the caller read it at, and returns ErrFileMoved otherwise: the episode was
// chosen from that path's numbers within the series the file was linked to.
func (r *FileRepository) UpdateEpisodeLink(ctx context.Context, fileID int, filePath, episodeID string, seasonNum, episodeNum int) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin episode link transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var folderID int
	var oldEpisodeID *string
	var currentPath string
	if err := tx.QueryRow(ctx, `
		SELECT media_folder_id, episode_id, file_path
		FROM media_files
		WHERE id = $1
		FOR UPDATE
	`, fileID).Scan(&folderID, &oldEpisodeID, &currentPath); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("loading existing episode link: %w", err)
	}
	if currentPath != filePath {
		return ErrFileMoved
	}

	// The INSERT is the top-level statement: a data-modifying CTE can only be
	// referenced by later query parts if it has a RETURNING clause, so a
	// trailing "SELECT COUNT(*) FROM inserted" is invalid PostgreSQL and made
	// this statement error on every call.
	if _, err := tx.Exec(ctx, `
		WITH updated AS (
			UPDATE media_files
			SET episode_id = $1,
				season_number = $2,
				episode_number = $3,
				updated_at = NOW()
			WHERE id = $4
			RETURNING episode_id, media_folder_id, created_at, missing_since, first_seen_scan_run_id
		)
		INSERT INTO episode_libraries (
			episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id
		)
		SELECT episode_id, media_folder_id, created_at, first_seen_scan_run_id
		FROM updated
		WHERE episode_id IS NOT NULL
		  AND missing_since IS NULL
		ON CONFLICT (episode_id, media_folder_id) DO NOTHING
	`, episodeID, seasonNum, episodeNum, fileID); err != nil {
		return fmt.Errorf("updating episode link: %w", err)
	}

	affectedEpisodeIDs := []string{episodeID}
	if oldEpisodeID != nil && *oldEpisodeID != episodeID {
		affectedEpisodeIDs = append(affectedEpisodeIDs, *oldEpisodeID)
		if _, err := tx.Exec(ctx, `
			DELETE FROM episode_libraries el
			WHERE el.media_folder_id = $1
			  AND el.episode_id IN `+catalog.SpanReachSQL("ARRAY[$2]::text[]")+`
			  AND `+catalog.NoServingEpisodeFileSQL+`
		`, folderID, *oldEpisodeID); err != nil {
			return fmt.Errorf("deleting old episode library link: %w", err)
		}
	}

	var affectedSeriesIDs []string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(array_agg(DISTINCT series_id), ARRAY[]::text[])
		FROM episodes
		WHERE content_id = ANY($1::text[])
	`, affectedEpisodeIDs).Scan(&affectedSeriesIDs); err != nil {
		return fmt.Errorf("collecting affected episode series: %w", err)
	}
	spannedSeriesIDs, err := catalog.InsertSpannedEpisodeMemberships(ctx, tx, "mf.id = $1", fileID)
	if err != nil {
		return err
	}
	affectedSeriesIDs = append(affectedSeriesIDs, spannedSeriesIDs...)
	if err := catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, affectedSeriesIDs); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit episode link transaction: %w", err)
	}
	return nil
}

// BulkLinkEpisodesBySeries links all already-numbered files for a series to
// matching episode rows in one statement. Files that still lack persisted
// season/episode hints remain unlinked for the slower fallback path.
func (r *FileRepository) BulkLinkEpisodesBySeries(ctx context.Context, seriesContentID string) (int, error) {
	var linked int
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Lock the candidates in id order first, the order curated rebind,
		// rename and split lock a series' files; the UPDATE alone locks them
		// in plan order and can deadlock with those.
		var addedLinks bool
		if err := tx.QueryRow(ctx, `
		WITH locked AS (
			SELECT id FROM media_files
			WHERE content_id = $1
			  AND episode_id IS NULL
			  AND missing_since IS NULL
			  AND season_number IS NOT NULL
			  AND episode_number IS NOT NULL
			ORDER BY id
			FOR UPDATE
		),
		updated AS (
			UPDATE media_files mf
			SET episode_id = e.content_id,
				updated_at = NOW()
			FROM episodes e
			WHERE mf.id IN (SELECT id FROM locked)
			  AND mf.content_id = $1
			  AND mf.episode_id IS NULL
			  AND mf.missing_since IS NULL
			  AND mf.season_number IS NOT NULL
			  AND mf.episode_number IS NOT NULL
			  AND e.series_id = $1
			  AND `+catalog.EpisodeNamedByFileSQL("e", "mf", "$1")+`
			RETURNING mf.id, mf.episode_id, mf.media_folder_id, mf.created_at, mf.first_seen_scan_run_id
		),
		inserted AS (
			INSERT INTO episode_libraries (
				episode_id, media_folder_id, first_seen_at, first_seen_scan_run_id
			)
			SELECT episode_id,
			       media_folder_id,
			       MIN(created_at),
			       (array_agg(first_seen_scan_run_id ORDER BY created_at ASC, id ASC))[1]
			FROM updated
			GROUP BY episode_id, media_folder_id
			ON CONFLICT (episode_id, media_folder_id) DO NOTHING
			RETURNING episode_id
		)
		SELECT (SELECT COUNT(*) FROM updated), EXISTS (SELECT 1 FROM inserted)
	`, seriesContentID).Scan(&linked, &addedLinks); err != nil {
			return err
		}
		spannedSeriesIDs, err := catalog.InsertSpannedEpisodeMemberships(ctx, tx, "mf.content_id = $1", seriesContentID)
		if err != nil {
			return err
		}
		if !addedLinks && len(spannedSeriesIDs) == 0 {
			return nil
		}
		// Genuinely new links move the series' membership denorms ("Latest
		// Episodes", issue #202; "Latest Episode Air Date", issue #2741).
		// Recompute them in a later statement: one that waited on a
		// concurrent air-date correction's series lock would still apply
		// this statement's older episode dates.
		return catalog.RecomputeSeriesEpisodeMembershipDenorms(ctx, tx, []string{seriesContentID})
	})
	if err != nil {
		return 0, fmt.Errorf("bulk-linking series files to episodes: %w", err)
	}
	return linked, nil
}

// findContentIDByRootPath finds an existing linked content item for files under
// the same recognized root path within a media folder. If preferredType is
// set, matches of that type sort first.
func findContentIDByRootPath(ctx context.Context, queryer fileQueryer, folderID int, rootPath, preferredType string) (string, error) {
	query := `SELECT mf.content_id
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1
		  AND mf.content_id IS NOT NULL
		  AND mf.missing_since IS NULL
		  AND (
			mf.canonical_root_path = $2 OR
			(strpos(mf.file_path, $2 || '/') = 1 AND (mf.canonical_root_path IS NULL OR mf.canonical_root_path = ''))
		  )
		ORDER BY `

	args := []any{folderID, rootPath}
	if preferredType != "" {
		query += `CASE WHEN mi.type = $3 THEN 0 ELSE 1 END, `
		args = append(args, preferredType)
	}
	query += `CASE WHEN lower(trim(mi.status)) = 'matched' THEN 0 ELSE 1 END,
		mf.id ASC
		LIMIT 1`

	var contentID string
	err := queryer.QueryRow(ctx, query, args...).Scan(&contentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("querying content_id by root path: %w", err)
	}
	return contentID, nil
}

// FindContentIDByObservedRootPath finds an existing linked content item of
// itemType for files under the same observed root path within a media folder.
// A show's folder in a mixed library can also hold a film, so an item of
// another type is no substitute.
func (r *FileRepository) FindContentIDByObservedRootPath(ctx context.Context, folderID int, observedRootPath, itemType string) (string, error) {
	return r.findContentIDByObservedRootPath(ctx, folderID, observedRootPath, itemType, 0)
}

// FindOtherContentIDByObservedRootPath is FindContentIDByObservedRootPath
// over every file but excludeFileID, the lookup matching makes for a file
// that is not linked yet.
func (r *FileRepository) FindOtherContentIDByObservedRootPath(ctx context.Context, folderID int, observedRootPath, itemType string, excludeFileID int) (string, error) {
	return r.findContentIDByObservedRootPath(ctx, folderID, observedRootPath, itemType, excludeFileID)
}

func (r *FileRepository) findContentIDByObservedRootPath(ctx context.Context, folderID int, observedRootPath, itemType string, excludeFileID int) (string, error) {
	var contentID string
	err := r.pool.QueryRow(ctx, `SELECT mf.content_id
		FROM media_files mf
		JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.media_folder_id = $1
		  AND mf.observed_root_path = $2
		  AND mf.content_id IS NOT NULL
		  AND mf.missing_since IS NULL
		  AND mf.id <> $3
		  AND mi.type = $4
		ORDER BY CASE WHEN lower(trim(mi.status)) = 'matched' THEN 0 ELSE 1 END,
		mf.id ASC LIMIT 1`, folderID, observedRootPath, excludeFileID, itemType).Scan(&contentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("querying content_id by observed root path: %w", err)
	}
	return contentID, nil
}

// ListBySeriesUnlinked returns media files that have a content_id set but no
// episode_id. These files belong to a series but haven't been linked to a
// specific episode yet.
func (r *FileRepository) ListBySeriesUnlinked(ctx context.Context, seriesContentID string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE content_id = $1 AND episode_id IS NULL AND missing_since IS NULL
		ORDER BY file_path ASC`
	rows, err := r.pool.Query(ctx, query, seriesContentID)
	if err != nil {
		return nil, fmt.Errorf("querying unlinked series files: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// GetByEpisodeID returns all media files serving the given episode ID: linked
// to it, or a multi-episode file spanning it.
func (r *FileRepository) GetByEpisodeID(ctx context.Context, episodeID string) ([]*models.MediaFile, error) {
	query := `SELECT ` + fileColumns + ` FROM media_files
		WHERE id IN (SELECT served.file_id FROM (` + catalog.ServedEpisodeFilesSQL + `) served(episode_id, file_id))
		ORDER BY id ASC`
	rows, err := r.pool.Query(ctx, query, []string{episodeID})
	if err != nil {
		return nil, fmt.Errorf("querying files by episode_id: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// FirstDurationsByEpisodeIDs returns the probed duration (seconds) of the
// first live file backing each episode id, using the same "first file with
// duration > 0, ordered by id" rule as the v1 API's contentDurationSeconds.
// Ids with no live probed file are absent from the map. Resolution is
// intentionally not access-scoped; callers have already filtered the items.
func (r *FileRepository) FirstDurationsByEpisodeIDs(ctx context.Context, episodeIDs []string) (map[string]int, error) {
	result := make(map[string]int)
	if len(episodeIDs) == 0 {
		return result, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT ON (episode_id) episode_id, duration
		FROM media_files
		WHERE episode_id = ANY($1)
		  AND missing_since IS NULL
		  AND duration > 0
		ORDER BY episode_id, id ASC`, episodeIDs)
	if err != nil {
		return nil, fmt.Errorf("querying first durations by episode ids: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var episodeID string
		var duration int
		if err := rows.Scan(&episodeID, &duration); err != nil {
			return nil, fmt.Errorf("scanning first duration by episode id: %w", err)
		}
		result[episodeID] = duration
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating first durations by episode ids: %w", err)
	}
	return result, nil
}

// ListMissingChapterThumbnails returns present media files in enabled,
// opted-in libraries that either have no chapter probe data yet or still have
// chapters missing thumbnail assets. A thumbnail whose path does not end in
// currentSuffix was made at another width and counts as missing.
func (r *FileRepository) ListMissingChapterThumbnails(ctx context.Context, limit int, currentSuffix string) ([]*models.MediaFile, error) {
	query := `SELECT ` + mfFileColumns + ` FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.missing_since IS NULL
		  AND folders.enabled = true
		  AND folders.chapter_thumbnails_enabled = true
		  AND (
			mf.chapter_thumbnail_retry_after IS NULL
			OR mf.chapter_thumbnail_retry_after <= NOW()
		  )
		  AND (
			mf.chapters IS NULL
            -- Count only markers models.EffectiveMarkerThumbnails can preview;
            -- others never write state and would be listed every sweep.
            OR (EXISTS (
                    SELECT 1 FROM (
                        SELECT segment->>'kind' AS kind, (segment->>'start_seconds')::float8 AS start_seconds, (segment->>'end_seconds')::float8 AS end_seconds
                        FROM jsonb_array_elements(mf.marker_segments) AS segment
                        UNION ALL VALUES ('intro', mf.intro_start, mf.intro_end), ('credits', mf.credits_start, mf.credits_end),
                            ('recap', mf.recap_start, mf.recap_end), ('preview', mf.preview_start, mf.preview_end)
                    ) AS marker
                    WHERE marker.kind IN ('intro', 'credits', 'recap', 'preview')
                      AND mf.duration > 0 AND marker.start_seconds >= 0 AND marker.start_seconds < mf.duration + 1
                      AND marker.end_seconds > marker.start_seconds AND marker.end_seconds <= mf.duration + 1
                )
                AND (jsonb_array_length(mf.marker_thumbnails) = 0 OR EXISTS (
                    SELECT 1 FROM jsonb_array_elements(mf.marker_thumbnails) AS marker
                    WHERE right(COALESCE(marker->>'thumbnail_path', ''), length($2)) <> $2
                    AND (COALESCE(marker->>'thumbnail_retry_after', '') = '' OR (marker->>'thumbnail_retry_after')::timestamptz <= NOW())
                )))
            OR (
				jsonb_typeof(mf.chapters) = 'array'
				AND jsonb_array_length(mf.chapters) > 0
				AND EXISTS (
					SELECT 1
					FROM jsonb_array_elements(mf.chapters) AS chapter
					WHERE (
						COALESCE(chapter->>'thumbnail_path', '') = ''
						OR right(chapter->>'thumbnail_path', length($2)) <> $2
					  )
					  AND (
						COALESCE(chapter->>'thumbnail_retry_after', '') = ''
						OR (chapter->>'thumbnail_retry_after')::timestamptz <= NOW()
					  )
				)
			)
		  )
		ORDER BY mf.probe_updated_at ASC NULLS FIRST, mf.id ASC
		LIMIT $1`
	rows, err := r.pool.Query(ctx, query, limit, currentSuffix)
	if err != nil {
		return nil, fmt.Errorf("querying files missing chapter thumbnails: %w", err)
	}
	defer rows.Close()

	return scanMediaFiles(rows)
}

// chapterHDRFileSQL matches files whose chapter frames need HDR tone
// mapping, as tonemap.NeedsToneMap decides: flagged HDR or a Dolby Vision
// video track.
const chapterHDRFileSQL = `(mf.hdr OR EXISTS (
	SELECT 1 FROM jsonb_array_elements(
		CASE WHEN jsonb_typeof(mf.video_tracks) = 'array' THEN mf.video_tracks ELSE '[]'::jsonb END
	) AS track
	WHERE btrim(COALESCE(track->>'dolby_vision', '')) <> ''))`

// ListChapterThumbnailsAtOtherWidths pages chapters without the current image
// width by file ID. A zero retry time means complete; otherwise the final page
// returns the earliest time any stale image can become retryable. Missing
// images stay pending until an in-flight first extraction reaches this width.
// skipHDR leaves out files that need tone mapping, which chapter extraction
// skips while the HDR policy is disabled.
func (r *FileRepository) ListChapterThumbnailsAtOtherWidths(ctx context.Context, limit int, currentSuffix string, afterID int, skipHDR bool) ([]*models.MediaFile, time.Time, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+mfFileColumns+` FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		WHERE mf.id > $3
		  AND mf.missing_since IS NULL
		  AND folders.enabled = true
		  AND folders.chapter_thumbnails_enabled = true
		  AND (mf.chapter_thumbnail_retry_after IS NULL OR mf.chapter_thumbnail_retry_after <= NOW())
		  AND NOT ($4::boolean AND `+chapterHDRFileSQL+`)
		  AND EXISTS (
			SELECT 1 FROM jsonb_array_elements(
				(CASE WHEN jsonb_typeof(mf.chapters) = 'array' THEN mf.chapters ELSE '[]'::jsonb END) || mf.marker_thumbnails
			) AS chapter
			WHERE right(COALESCE(chapter->>'thumbnail_path', ''), length($2)) <> $2
			  AND (COALESCE(chapter->>'thumbnail_retry_after', '') = ''
			       OR (chapter->>'thumbnail_retry_after')::timestamptz <= NOW())
		  )
		ORDER BY mf.id
		LIMIT $1`, limit, currentSuffix, afterID, skipHDR)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("querying chapter thumbnails at other widths: %w", err)
	}
	files, err := scanMediaFiles(rows)
	rows.Close()
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(files) > 0 {
		// The page already proves work is eligible now. Do not expand the
		// catalog again to compute cooldowns while these requests are pending.
		return files, time.Now(), nil
	}
	// File and chapter cooldowns both apply, so each stale image becomes
	// eligible at their later deadline. The earliest such deadline schedules
	// the next scan without repeatedly expanding JSON during the cooldown.
	var nextRetry *time.Time
	err = r.pool.QueryRow(ctx, `SELECT min(GREATEST(
		COALESCE(mf.chapter_thumbnail_retry_after, NOW()),
		COALESCE(NULLIF(chapter->>'thumbnail_retry_after', '')::timestamptz, NOW())
	))
		FROM media_files mf
		JOIN media_folders folders ON folders.id = mf.media_folder_id
		CROSS JOIN LATERAL jsonb_array_elements(
			(CASE WHEN jsonb_typeof(mf.chapters) = 'array' THEN mf.chapters ELSE '[]'::jsonb END) || mf.marker_thumbnails
		) AS chapter
		WHERE mf.missing_since IS NULL
		  AND folders.enabled = true
		  AND folders.chapter_thumbnails_enabled = true
		  AND NOT ($2::boolean AND `+chapterHDRFileSQL+`)
		  AND right(COALESCE(chapter->>'thumbnail_path', ''), length($1)) <> $1`, currentSuffix, skipHDR).Scan(&nextRetry)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("checking remaining chapter thumbnail widths: %w", err)
	}
	if nextRetry == nil {
		return files, time.Time{}, nil
	}
	return files, *nextRetry, nil
}

// ChapterThumbnailLibraryKey fingerprints only the eligible library IDs. Once
// a width backfill completes, polling this small table avoids expanding every
// media file's chapter JSON while still noticing library enable and opt-in edits.
func (r *FileRepository) ChapterThumbnailLibraryKey(ctx context.Context) (string, error) {
	var key string
	err := r.pool.QueryRow(ctx, `SELECT md5(COALESCE(string_agg(id::text, ',' ORDER BY id), ''))
		FROM media_folders WHERE enabled AND chapter_thumbnails_enabled`).Scan(&key)
	if err != nil {
		return "", fmt.Errorf("checking chapter thumbnail library eligibility: %w", err)
	}
	return key, nil
}

// nilIfEmpty returns nil if the string is empty, otherwise a pointer to it.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// nilIfZero returns nil if the int is zero, otherwise a pointer to it.
func nilIfZero(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

// nilIfZeroFloat returns nil for a zero or non-positive value, otherwise a
// pointer to it.
func nilIfZeroFloat(n float64) *float64 {
	if n <= 0 {
		return nil
	}
	return &n
}

func pathPrefixLike(pathPrefix string) string {
	return pathscope.PrefixLike(pathPrefix)
}

// rootCoverageClauses builds one SQL predicate per root matching file_path
// rows that live at or under that root; see pathscope.CoverageClauses.
func rootCoverageClauses(roots []string, firstArg int) ([]string, []any) {
	return pathscope.CoverageClauses("file_path", roots, firstArg)
}
