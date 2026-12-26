package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// The issue lock keeps the target stable while a reporter writes. A merge
// can also keep the ID but add a restricted library or an excluded tag.
type reportTarget struct {
	snapshot *Snapshot
	viewer   *Viewer
}

func (t reportTarget) check(ctx context.Context, tx pgx.Tx, contentID, seriesID string) error {
	if t.snapshot == nil || t.viewer == nil || t.snapshot.ContentID != contentID || t.snapshot.SeriesContentID != seriesID {
		return ErrNotFound
	}
	id := t.snapshot.AccessContentID()
	v := t.viewer
	visible, err := catalog.FilterDetailContentIDs(ctx, tx, []string{id}, access.Scope{
		UserID: v.UserID, ProfileID: v.ProfileID, AllowedLibraryIDs: v.Access.AllowedLibraryIDs,
		DisabledLibraryIDs: v.Access.DisabledLibraryIDs, MaturityLimits: v.Access.MaturityLimits,
	})
	if err != nil {
		return err
	}
	if !visible[id] {
		return ErrNotFound
	}
	return nil
}

// resolveTarget reads what the catalog knows about a target. It answers
// ErrNotFound when the target is not in the catalog or is not of the kind
// named.
func resolveTarget(ctx context.Context, q rowQuerier, target Target) (Snapshot, error) {
	snap := Snapshot{Kind: target.Kind, ContentID: target.ContentID}
	var (
		title, tmdb, tvdb, imdb string
		year                    *int
		itemType                string
	)
	switch target.Kind {
	case KindMovie, KindSeries:
		err := q.QueryRow(ctx, `
			SELECT type, COALESCE(title, ''), year, COALESCE(tmdb_id, ''), COALESCE(tvdb_id, ''), COALESCE(imdb_id, '')
			FROM media_items WHERE content_id = $1`, target.ContentID).
			Scan(&itemType, &title, &year, &tmdb, &tvdb, &imdb)
		if errors.Is(err, pgx.ErrNoRows) {
			return Snapshot{}, ErrNotFound
		}
		if err != nil {
			return Snapshot{}, fmt.Errorf("issues: read target: %w", err)
		}
		if itemType != target.Kind {
			return Snapshot{}, ErrNotFound
		}
		snap.Title, snap.Year, snap.ProviderIDs = title, year, providerIDs(tmdb, tvdb, imdb)
		return snap, nil

	case KindSeason:
		var seriesID string
		var season int
		var etmdb, etvdb, eimdb string
		err := q.QueryRow(ctx, `
			SELECT s.series_id, s.season_number,
			       COALESCE(mi.title, ''), mi.year, COALESCE(mi.tmdb_id, ''), COALESCE(mi.tvdb_id, ''), COALESCE(mi.imdb_id, ''),
			       COALESCE(s.tmdb_id, ''), COALESCE(s.tvdb_id, ''), COALESCE(s.imdb_id, '')
			FROM seasons s JOIN media_items mi ON mi.content_id = s.series_id
			WHERE s.content_id = $1`, target.ContentID).
			Scan(&seriesID, &season, &title, &year, &tmdb, &tvdb, &imdb, &etmdb, &etvdb, &eimdb)
		if errors.Is(err, pgx.ErrNoRows) {
			return syntheticSeason(ctx, q, snap)
		}
		if err != nil {
			return Snapshot{}, fmt.Errorf("issues: read season: %w", err)
		}
		snap.SeriesContentID, snap.SeasonNumber = seriesID, &season
		snap.Title, snap.Year, snap.ProviderIDs = title, year, providerIDs(tmdb, tvdb, imdb)
		snap.EpisodeProviderIDs = providerIDs(etmdb, etvdb, eimdb)
		snap.Numbering = seasonNumbering(ctx, q, seriesID, season)
		return snap, nil

	case KindEpisode:
		var seriesID, epTitle string
		var season, episode int
		var airDate *time.Time
		var etmdb, etvdb, eimdb, numbering string
		err := q.QueryRow(ctx, `
			SELECT e.series_id, e.season_number, e.episode_number, COALESCE(e.title, ''), e.air_date,
			       COALESCE(mi.title, ''), mi.year, COALESCE(mi.tmdb_id, ''), COALESCE(mi.tvdb_id, ''), COALESCE(mi.imdb_id, ''),
			       COALESCE(e.tmdb_id, ''), COALESCE(e.tvdb_id, ''), COALESCE(e.imdb_id, ''),
			       `+catalog.EpisodeNumberingSQL(episodeFolderSQL)+`
			FROM episodes e JOIN media_items mi ON mi.content_id = e.series_id
			WHERE e.content_id = $1`, target.ContentID).
			Scan(&seriesID, &season, &episode, &epTitle, &airDate, &title, &year, &tmdb, &tvdb, &imdb,
				&etmdb, &etvdb, &eimdb, &numbering)
		if errors.Is(err, pgx.ErrNoRows) {
			return Snapshot{}, ErrNotFound
		}
		if err != nil {
			return Snapshot{}, fmt.Errorf("issues: read episode: %w", err)
		}
		snap.SeriesContentID, snap.SeasonNumber, snap.EpisodeNumber = seriesID, &season, &episode
		snap.Title, snap.Year, snap.ProviderIDs = title, year, providerIDs(tmdb, tvdb, imdb)
		snap.EpisodeTitle, snap.EpisodeAirDate = epTitle, airDate
		snap.EpisodeProviderIDs = providerIDs(etmdb, etvdb, eimdb)
		snap.Numbering = numbering
		return snap, nil
	}
	return Snapshot{}, ErrNotFound
}

// episodeFolderSQL is the media folder of an episode row e: one of its files'
// folders, else one of its series' libraries.
const episodeFolderSQL = `COALESCE(
	(SELECT mf.media_folder_id FROM media_files mf WHERE mf.episode_id = e.content_id ORDER BY mf.id LIMIT 1),
	(SELECT mil.media_folder_id FROM media_item_libraries mil WHERE mil.content_id = e.series_id ORDER BY mil.media_folder_id LIMIT 1))`

// seasonNumbering is the numbering of the season's first episode that has a
// provider id, or empty.
func seasonNumbering(ctx context.Context, q rowQuerier, seriesID string, season int) string {
	var numbering string
	err := q.QueryRow(ctx, `
		SELECT `+catalog.EpisodeNumberingSQL(episodeFolderSQL)+`
		FROM episodes e
		WHERE e.series_id = $1 AND e.season_number = $2
		  AND (BTRIM(COALESCE(e.tvdb_id, '')) <> '' OR BTRIM(COALESCE(e.tmdb_id, '')) <> '')
		ORDER BY e.episode_number
		LIMIT 1`, seriesID, season).Scan(&numbering)
	if err != nil {
		return ""
	}
	return numbering
}

// syntheticSeason resolves a season the catalog serves from its episodes
// alone, with no seasons row (catalog.ParseSyntheticSeasonID).
func syntheticSeason(ctx context.Context, q rowQuerier, snap Snapshot) (Snapshot, error) {
	seriesID, season, ok := catalog.ParseSyntheticSeasonID(snap.ContentID)
	if !ok {
		return Snapshot{}, ErrNotFound
	}
	var title, tmdb, tvdb, imdb string
	var year *int
	err := q.QueryRow(ctx, `
		SELECT COALESCE(mi.title, ''), mi.year, COALESCE(mi.tmdb_id, ''), COALESCE(mi.tvdb_id, ''), COALESCE(mi.imdb_id, '')
		FROM media_items mi
		WHERE mi.content_id = $1 AND mi.type = 'series'
		  AND EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = $1 AND e.season_number = $2)`, seriesID, season).
		Scan(&title, &year, &tmdb, &tvdb, &imdb)
	if errors.Is(err, pgx.ErrNoRows) {
		return Snapshot{}, ErrNotFound
	}
	if err != nil {
		return Snapshot{}, fmt.Errorf("issues: read season: %w", err)
	}
	// One season, one id: the catalog's own spelling, so S3 and S03 share an issue.
	snap.ContentID = canonicalContentID(KindSeason, snap.ContentID)
	snap.SeriesContentID, snap.SeasonNumber = seriesID, &season
	snap.Title, snap.Year, snap.ProviderIDs = title, year, providerIDs(tmdb, tvdb, imdb)
	snap.Numbering = seasonNumbering(ctx, q, seriesID, season)
	return snap, nil
}

// canonicalContentID spells a synthetic season's id as the catalog does
// (<series>-S03) and leaves every other id as it is.
func canonicalContentID(kind, contentID string) string {
	if kind != KindSeason {
		return contentID
	}
	if seriesID, season, ok := catalog.ParseSyntheticSeasonID(contentID); ok {
		return fmt.Sprintf("%s-S%02d", seriesID, season)
	}
	return contentID
}

func providerIDs(tmdb, tvdb, imdb string) map[string]string {
	ids := map[string]string{}
	for key, value := range map[string]string{"tmdb": tmdb, "tvdb": tvdb, "imdb": imdb} {
		if v := strings.TrimSpace(value); v != "" {
			ids[key] = v
		}
	}
	return ids
}

// servedFilesQuery selects the ids of the present files that serve target
// now: the movie's own file, an episode's file or a multi-episode file
// spanning it (catalog.ServedEpisodeFilesSQL), or for a season or series any
// episode file under it. Its placeholders start at $1.
func servedFilesQuery(target Target) (string, []any) {
	switch target.Kind {
	case KindMovie:
		return `SELECT id FROM media_files WHERE content_id = $1 AND episode_id IS NULL AND missing_since IS NULL`,
			[]any{target.ContentID}
	case KindEpisode:
		return `SELECT id FROM (` + catalog.ServedEpisodeFilesSQL + `) served`, []any{[]string{target.ContentID}}
	case KindSeason:
		if seriesID, season, ok := catalog.ParseSyntheticSeasonID(target.ContentID); ok {
			return `SELECT f.id FROM media_files f JOIN episodes e ON e.content_id = f.episode_id
				WHERE e.series_id = $1 AND e.season_number = $2 AND f.missing_since IS NULL`, []any{seriesID, season}
		}
		return `SELECT f.id FROM media_files f JOIN episodes e ON e.content_id = f.episode_id
			WHERE e.season_id = $1 AND f.missing_since IS NULL`, []any{target.ContentID}
	default:
		return `SELECT f.id FROM media_files f JOIN episodes e ON e.content_id = f.episode_id
			WHERE e.series_id = $1 AND f.missing_since IS NULL`, []any{target.ContentID}
	}
}

const versionColumns = `mf.id, COALESCE(mf.file_path, ''), COALESCE(mf.edition_key, ''), COALESCE(mf.edition_raw, ''), COALESCE(mf.resolution, ''),
	COALESCE(mf.hdr, false), COALESCE(mf.codec_video, ''), COALESCE(mf.codec_audio, ''), COALESCE(mf.container, ''),
	COALESCE(mf.file_size, 0), COALESCE(mf.presentation_part_index, 0), COALESCE(mf.presentation_part_total, 0),
	mf.video_tracks->0, mf.media_folder_id, COALESCE((SELECT lf.name FROM media_folders lf WHERE lf.id = mf.media_folder_id), ''),
	` + libraryRootSQL

// libraryRootSQL is the library folder holding mf: the longest of its own
// library's configured paths that is the file's path or a parent of it at a
// "/" boundary, so "/media/4k" never claims "/media/4k-dv/…".
const libraryRootSQL = `COALESCE((SELECT p.path FROM media_folder_paths p
		WHERE p.media_folder_id = mf.media_folder_id
		  AND (mf.file_path = p.path OR starts_with(mf.file_path, rtrim(p.path, '/') || '/'))
		ORDER BY length(p.path) DESC LIMIT 1), '')`

// versions lists the target's present files the viewer may play (library
// access and quality ceiling, as the catalog applies them), oldest first, at
// most limit; only fileID when it is set.
func (s *Store) versions(ctx context.Context, access catalog.AccessFilter, target Target, fileID *int, limit int) ([]*VersionSnapshot, error) {
	served, args := servedFilesQuery(target)
	where := []string{"mf.id IN (" + served + ")"}
	if fileID != nil {
		args = append(args, *fileID)
		where = append(where, fmt.Sprintf("mf.id = $%d", len(args)))
	}
	conditions, args := catalog.MediaFileAccessSQL("mf", access, args)
	where = append(where, conditions...)
	args = append(args, limit)
	rows, err := s.pool.Query(ctx, `SELECT `+versionColumns+` FROM media_files mf WHERE `+strings.Join(where, " AND ")+`
		ORDER BY mf.id LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("issues: read versions: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*VersionSnapshot, error) {
		var v VersionSnapshot
		var primary []byte
		err := row.Scan(&v.FileID, &v.FilePath, &v.EditionKey, &v.EditionRaw, &v.Resolution, &v.HDR, &v.VideoCodec, &v.AudioCodec,
			&v.Container, &v.FileSize, &v.PartIndex, &v.PartTotal, &primary, &v.LibraryID, &v.LibraryName, &v.LibraryRoot)
		if err == nil {
			v.applyPrimaryTrack(primary)
		}
		return &v, err
	})
}

// applyPrimaryTrack fills the facts only the primary video track holds: its
// size and dynamic range. A track that can't be read leaves them unknown.
func (v *VersionSnapshot) applyPrimaryTrack(raw []byte) {
	if len(raw) == 0 {
		return
	}
	var track models.VideoTrack
	if json.Unmarshal(raw, &track) != nil {
		return
	}
	v.Width, v.Height = track.Width, track.Height
	v.DynamicRange = tonemap.DynamicRangeForVideoTrack(track)
}

// withLibrary returns v with its library and library folder filled from its
// file when the snapshot predates them, or v itself. A file that is gone
// leaves them empty.
func (s *Store) withLibrary(ctx context.Context, v *VersionSnapshot) (*VersionSnapshot, error) {
	if v == nil || v.FileID == 0 || (v.LibraryRoot != "" && v.LibraryName != "") {
		return v, nil
	}
	out := *v
	var id int
	var name, root string
	err := s.pool.QueryRow(ctx, `SELECT mf.media_folder_id, COALESCE((SELECT lf.name FROM media_folders lf WHERE lf.id = mf.media_folder_id), ''),
		`+libraryRootSQL+` FROM media_files mf WHERE mf.id = $1`, v.FileID).Scan(&id, &name, &root)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return nil, fmt.Errorf("issues: read the version's library: %w", err)
	}
	if out.LibraryID == 0 {
		out.LibraryID = id
	}
	if out.LibraryName == "" {
		out.LibraryName = name
	}
	if out.LibraryRoot == "" {
		out.LibraryRoot = root
	}
	return &out, nil
}

const (
	maxAdminIssueFiles   = 50
	maxAdminIssueFolders = 20
)

// issueFiles resolves the on-disk media files or folder paths behind an issue,
// for administrators (unfiltered by viewer access).
func (s *Store) issueFiles(ctx context.Context, it Issue) ([]IssueFile, []string, error) {
	if it.MediaFileID != nil {
		files, err := s.singleIssueFile(ctx, *it.MediaFileID, it.Version)
		return files, nil, err
	}

	switch it.Kind {
	case KindMovie, KindEpisode:
		files, err := s.targetIssueFiles(ctx, Target{Kind: it.Kind, ContentID: it.ContentID})
		return files, nil, err
	case KindSeries, KindSeason:
		folders, err := s.targetIssueFolders(ctx, Target{Kind: it.Kind, ContentID: it.ContentID})
		return nil, folders, err
	}
	return nil, nil, nil
}

func (s *Store) singleIssueFile(ctx context.Context, fileID int, snapshot *VersionSnapshot) ([]IssueFile, error) {
	var f IssueFile
	var primary []byte
	err := s.pool.QueryRow(ctx, `SELECT `+versionColumns+`, mf.missing_since IS NULL
		FROM media_files mf
		WHERE mf.id = $1`, fileID).
		Scan(&f.FileID, &f.FilePath, &f.EditionKey, &f.EditionRaw, &f.Resolution, &f.HDR, &f.VideoCodec, &f.AudioCodec,
			&f.Container, &f.FileSize, &f.PartIndex, &f.PartTotal, &primary, &f.LibraryID, &f.LibraryName, &f.LibraryRoot, &f.Present)
	if errors.Is(err, pgx.ErrNoRows) {
		if snapshot != nil && strings.TrimSpace(snapshot.FilePath) != "" {
			return []IssueFile{{VersionSnapshot: *snapshot, Present: false}}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("issues: read issue file: %w", err)
	}
	f.applyPrimaryTrack(primary)
	if strings.TrimSpace(f.FilePath) == "" {
		return nil, nil
	}
	return []IssueFile{f}, nil
}

func (s *Store) targetIssueFiles(ctx context.Context, target Target) ([]IssueFile, error) {
	served, args := servedFilesQuery(target)
	rows, err := s.pool.Query(ctx, `SELECT `+versionColumns+`
		FROM media_files mf
		WHERE mf.id IN (`+served+`)
		ORDER BY mf.id LIMIT `+strconv.Itoa(maxAdminIssueFiles), args...)
	if err != nil {
		return nil, fmt.Errorf("issues: read issue files: %w", err)
	}
	files, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (IssueFile, error) {
		var f IssueFile
		var primary []byte
		f.Present = true
		err := row.Scan(&f.FileID, &f.FilePath, &f.EditionKey, &f.EditionRaw, &f.Resolution, &f.HDR, &f.VideoCodec, &f.AudioCodec,
			&f.Container, &f.FileSize, &f.PartIndex, &f.PartTotal, &primary, &f.LibraryID, &f.LibraryName, &f.LibraryRoot)
		if err == nil {
			f.applyPrimaryTrack(primary)
		}
		return f, err
	})
	if err != nil {
		return nil, fmt.Errorf("issues: scan issue files: %w", err)
	}
	out := files[:0]
	for _, f := range files {
		if strings.TrimSpace(f.FilePath) != "" {
			out = append(out, f)
		}
	}
	return out, nil
}

// parentDirSQL extracts the parent directory of mf.file_path for POSIX and
// Windows paths without trimming significant path whitespace, or "" when the
// path has no directory component.
const parentDirSQL = `CASE
	WHEN BTRIM(COALESCE(mf.file_path, '')) = '' THEN ''
	WHEN strpos(mf.file_path, '/') > 0 THEN
		CASE
			WHEN strpos(rtrim(mf.file_path, '/'), '/') = 0 THEN ''
			WHEN regexp_replace(rtrim(mf.file_path, '/'), '/[^/]+$', '') = '' THEN '/'
			WHEN regexp_replace(rtrim(mf.file_path, '/'), '/[^/]+$', '') ~ '^[A-Za-z]:$'
				THEN regexp_replace(rtrim(mf.file_path, '/'), '/[^/]+$', '') || '/'
			ELSE regexp_replace(rtrim(mf.file_path, '/'), '/[^/]+$', '')
		END
	WHEN strpos(mf.file_path, '\') > 0 THEN
		CASE
			WHEN strpos(rtrim(mf.file_path, '\'), '\') = 0 THEN ''
			WHEN regexp_replace(rtrim(mf.file_path, '\'), '\\[^\\]+$', '') = '' THEN '\'
			WHEN regexp_replace(rtrim(mf.file_path, '\'), '\\[^\\]+$', '') ~ '^[A-Za-z]:$'
				THEN regexp_replace(rtrim(mf.file_path, '\'), '\\[^\\]+$', '') || '\'
			ELSE regexp_replace(rtrim(mf.file_path, '\'), '\\[^\\]+$', '')
		END
	ELSE ''
END`

func (s *Store) seasonEpisodeIDs(ctx context.Context, contentID string) ([]string, error) {
	query := `SELECT content_id FROM episodes WHERE season_id = $1`
	args := []any{contentID}
	if seriesID, season, ok := catalog.ParseSyntheticSeasonID(contentID); ok {
		query = `SELECT content_id FROM episodes WHERE series_id = $1 AND season_number = $2`
		args = []any{seriesID, season}
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("issues: read season episodes: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Store) targetIssueFolders(ctx context.Context, target Target) ([]string, error) {
	var (
		served string
		args   []any
	)
	if target.Kind == KindSeason {
		epIDs, err := s.seasonEpisodeIDs(ctx, target.ContentID)
		if err != nil {
			return nil, err
		}
		if len(epIDs) == 0 {
			return nil, nil
		}
		served = `SELECT id FROM (` + catalog.ServedEpisodeFilesSQL + `) served`
		args = []any{epIDs}
	} else {
		served, args = servedFilesQuery(target)
	}
	dirExpr := parentDirSQL
	if target.Kind == KindSeries {
		dirExpr = `CASE
			WHEN BTRIM(COALESCE(mf.observed_root_path, '')) <> '' THEN mf.observed_root_path
			WHEN BTRIM(COALESCE(mf.canonical_root_path, '')) <> '' THEN mf.canonical_root_path
			ELSE ` + parentDirSQL + `
		END`
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT dir FROM (
			SELECT `+dirExpr+` AS dir
			FROM media_files mf
			WHERE mf.id IN (`+served+`)
		) dirs
		WHERE dir <> ''
		ORDER BY dir
		LIMIT `+strconv.Itoa(maxAdminIssueFolders), args...)
	if err != nil {
		return nil, fmt.Errorf("issues: read issue folders: %w", err)
	}
	folders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("issues: scan issue folders: %w", err)
	}
	return folders, nil
}

// targetVersion returns fileID's version when it serves the target and the
// viewer may play it, or ErrNotFound.
func (s *Store) targetVersion(ctx context.Context, access catalog.AccessFilter, target Target, fileID int) (*VersionSnapshot, error) {
	found, err := s.versions(ctx, access, target, &fileID, 1)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, ErrNotFound
	}
	return found[0], nil
}

// soleVersion returns the target's only version the viewer may play, or nil
// when there are none or several. Only movies and episodes have versions.
func (s *Store) soleVersion(ctx context.Context, access catalog.AccessFilter, target Target) (*VersionSnapshot, error) {
	if target.Kind != KindMovie && target.Kind != KindEpisode {
		return nil, nil
	}
	found, err := s.versions(ctx, access, target, nil, 2)
	if err != nil || len(found) != 1 {
		return nil, err
	}
	return found[0], nil
}

// targetExists reports whether a season or episode target is still in the
// catalog: either can leave the library while its series stays. A movie or
// series is the item access is checked on, so it needs no second look.
func (s *Store) targetExists(ctx context.Context, snap Snapshot) (bool, error) {
	var query string
	args := []any{snap.ContentID}
	switch snap.Kind {
	case KindSeason:
		// A synthetic season lasts while its episodes do.
		seriesID, season, synthetic := catalog.ParseSyntheticSeasonID(snap.ContentID)
		query = `SELECT EXISTS (SELECT 1 FROM seasons WHERE content_id = $1)
			OR ($2 AND EXISTS (SELECT 1 FROM episodes WHERE series_id = $3 AND season_number = $4))`
		args = append(args, synthetic, seriesID, season)
	case KindEpisode:
		query = `SELECT EXISTS (SELECT 1 FROM episodes WHERE content_id = $1)`
	default:
		return true, nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, query, args...).Scan(&exists); err != nil {
		return false, fmt.Errorf("issues: check target: %w", err)
	}
	return exists, nil
}

// snapshotKey identifies a target across kinds.
func snapshotKey(snap Snapshot) string { return snap.Kind + "/" + snap.ContentID }

// targetsExist is targetExists for many targets in one query, keyed by
// snapshotKey.
func (s *Store) targetsExist(ctx context.Context, snaps []Snapshot) (map[string]bool, error) {
	exists := make(map[string]bool, len(snaps))
	var seasons, episodes, synthSeries []string
	var synthSeasons []int
	for _, snap := range snaps {
		switch snap.Kind {
		case KindSeason:
			seasons = append(seasons, snap.ContentID)
			if seriesID, season, ok := catalog.ParseSyntheticSeasonID(snap.ContentID); ok {
				synthSeries, synthSeasons = append(synthSeries, seriesID), append(synthSeasons, season)
			}
		case KindEpisode:
			episodes = append(episodes, snap.ContentID)
		default:
			exists[snapshotKey(snap)] = true
		}
	}
	if len(seasons) == 0 && len(episodes) == 0 {
		return exists, nil
	}
	// A synthetic season lasts while its episodes do. Its key is rebuilt here
	// in the catalog's spelling (as stored), not in SQL: lpad would cut a
	// three-digit season short.
	type found struct {
		key    string
		series string
		season int
	}
	rows, err := s.pool.Query(ctx, `
		SELECT 'season/' || content_id, '', 0 FROM seasons WHERE content_id = ANY($1::text[])
		UNION ALL
		SELECT '', x.series_id, x.season
		FROM unnest($3::text[], $4::integer[]) AS x(series_id, season)
		WHERE EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = x.series_id AND e.season_number = x.season)
		UNION ALL
		SELECT 'episode/' || content_id, '', 0 FROM episodes WHERE content_id = ANY($2::text[])`,
		seasons, episodes, synthSeries, synthSeasons)
	if err != nil {
		return nil, fmt.Errorf("issues: check targets: %w", err)
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (found, error) {
		var f found
		return f, row.Scan(&f.key, &f.series, &f.season)
	})
	if err != nil {
		return nil, fmt.Errorf("issues: check targets: %w", err)
	}
	for _, f := range all {
		if f.key == "" {
			f.key = fmt.Sprintf("%s/%s-S%02d", KindSeason, f.series, f.season) // as canonicalContentID spells it
		}
		exists[f.key] = true
	}
	return exists, nil
}

// accessContentID is the catalog item whose access decides who may see a
// content id of any kind: a movie or series itself, or a season's (synthetic
// ones included) or episode's series. Empty when the catalog has no such item.
func (s *Store) accessContentID(ctx context.Context, contentID string) (string, error) {
	var id string
	seriesID, season, synthetic := catalog.ParseSyntheticSeasonID(contentID)
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(
		(SELECT content_id FROM media_items WHERE content_id = $1 AND type IN ('movie', 'series')),
		(SELECT series_id FROM seasons WHERE content_id = $1),
		(SELECT series_id FROM episodes WHERE content_id = $1),
		(SELECT series_id FROM episodes WHERE $2 AND series_id = $3 AND season_number = $4 LIMIT 1), '')`,
		contentID, synthetic, seriesID, season).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("issues: resolve content: %w", err)
	}
	return id, nil
}
