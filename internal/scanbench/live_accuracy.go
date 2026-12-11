package scanbench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/naming"
)

const statusMatched = "matched"

type manifestFile struct {
	Movies []manifestEntry `json:"movies"`
	Series []manifestEntry `json:"series"`
}

type manifestEntry struct {
	ID     json.Number `json:"id"`
	Folder string      `json:"folder"`
	// Paths relative to Folder. A series file names its first episode,
	// including files that span several consecutive episodes.
	Files map[string]episodePosition `json:"files"`
}

func manifestFolders(entries []manifestEntry, kind string) (map[string]manifestEntry, error) {
	folders := make(map[string]manifestEntry, len(entries))
	for _, entry := range entries {
		id, err := entry.ID.Int64()
		if err != nil || id <= 0 || strings.TrimSpace(entry.Folder) == "" {
			return nil, fmt.Errorf("expected a folder and positive TMDB id for each %s", kind)
		}
		if _, dup := folders[entry.Folder]; dup {
			return nil, fmt.Errorf("duplicate %s folder %q in manifest", kind, entry.Folder)
		}
		if entry.Files != nil && len(entry.Files) == 0 {
			return nil, fmt.Errorf("empty file list for %q in manifest", entry.Folder)
		}
		for path, pos := range entry.Files {
			if !filepath.IsLocal(path) || filepath.Clean(path) != path || (kind == kindSeries && (pos.Season < 0 || pos.Episode <= 0)) {
				return nil, fmt.Errorf("invalid %s file %q in manifest folder %q", kind, path, entry.Folder)
			}
		}
		folders[entry.Folder] = entry
	}
	return folders, nil
}

type liveFile struct {
	Library     string
	Path        string
	Kind        string
	ID          string
	Status      string
	Season      int
	Episode     int
	WrongSeries bool
	Failure     string
	Detail      json.RawMessage
}

// JSON keeps tabs and newlines in filenames intact with both psql and pgx.
const liveFilesSQL = `SELECT json_build_object(
  'library',f.media_folder_id::text,'path',f.file_path,'kind',f.base_type,
  'id',COALESCE(p.provider_id,m.tmdb_id::text),'status',m.status,
  'season',e.season_number,'episode',e.episode_number,
  'wrongSeries',e.series_id<>m.content_id,
  'failure',q.failure_kind,'detail',q.failure_detail
 )::text
 FROM media_files f
 LEFT JOIN episodes e ON e.content_id=f.episode_id
 LEFT JOIN media_items m ON m.content_id=COALESCE(f.content_id,e.series_id)
 LEFT JOIN media_item_provider_ids p ON p.content_id=m.content_id AND p.provider='tmdb'
 LEFT JOIN movie_match_queue q ON q.media_file_id=f.id
 WHERE f.missing_since IS NULL AND f.extra_id IS NULL AND f.base_type IN ('movie','series')
   AND f.media_folder_id IN (%s)`

func scoreLiveAccuracy(ctx context.Context, db liveSQL, manifestPath string, libraryIDs []string) (*LiveAccuracyReport, error) {
	data, err := os.ReadFile(manifestPath) //nolint:gosec // CLI manifest path supplied by operator.
	if err != nil {
		return nil, err
	}
	var mf manifestFile
	if err := json.Unmarshal(data, &mf); err != nil {
		return nil, err
	}
	if len(mf.Movies)+len(mf.Series) == 0 || len(libraryIDs) == 0 {
		return nil, errors.New("live accuracy requires a nonempty title manifest and scanned libraries")
	}
	movies, err := manifestFolders(mf.Movies, kindMovie)
	if err != nil {
		return nil, err
	}
	series, err := manifestFolders(mf.Series, kindSeries)
	if err != nil {
		return nil, err
	}
	// Both the psql and pgx transports take a complete SQL statement.
	// Format only validated numeric IDs and filter before serializing files.
	ids := make([]string, len(libraryIDs))
	for i, id := range libraryIDs {
		n, err := strconv.ParseUint(id, 10, 63)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
			return nil, fmt.Errorf("invalid library ID %q", id)
		}
		ids[i] = strconv.FormatUint(n, 10)
	}
	lines, err := db.queryLines(ctx, fmt.Sprintf(liveFilesSQL, strings.Join(ids, ",")))
	if err != nil {
		return nil, err
	}
	got := map[string]map[string][]liveFile{kindMovie: {}, kindSeries: {}}
	for _, line := range lines {
		var file liveFile
		if err := json.Unmarshal([]byte(line), &file); err != nil {
			return nil, err
		}
		if !slices.Contains(libraryIDs, file.Library) {
			continue
		}
		folders := movies
		if file.Kind == kindSeries {
			folders = series
		}
		folder := extractFolderKey(file.Path, file.Kind, folders)
		got[file.Kind][folder] = append(got[file.Kind][folder], file)
	}
	return &LiveAccuracyReport{
		ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(data)),
		Movies:         scoreLiveFolders(movies, got[kindMovie]),
		Series:         scoreLiveFolders(series, got[kindSeries]),
	}, nil
}

func scoreLiveFolders(want map[string]manifestEntry, got map[string][]liveFile) *LiveAccuracyKind {
	if len(want) == 0 && len(got) == 0 {
		return nil
	}
	acc := &LiveAccuracyKind{Total: len(want)}
	for _, folder := range slices.Sorted(maps.Keys(want)) {
		files := got[folder]
		delete(got, folder)
		if len(files) == 0 {
			acc.MissingFolders++
		}
		if want[folder].Files == nil {
			acc.FolderOnly++
		}
		acc.scoreFolder(want[folder], files)
	}
	for _, files := range got {
		for _, f := range files {
			acc.unexpected(f)
		}
	}
	if acc.Total > 0 {
		acc.CorrectPct = round2(100 * float64(acc.Correct) / float64(acc.Total))
	}
	return acc
}

func (a *LiveAccuracyKind) unexpected(f liveFile) {
	a.UnexpectedFiles++
	if f.Status == statusMatched {
		a.UnexpectedMatches++
	}
}

func (a *LiveAccuracyKind) scoreFolder(want manifestEntry, files []liveFile) {
	// Wrong beats incomplete, which beats correct. Sort for reproducible
	// examples even if PostgreSQL returns the rows in a different order.
	slices.SortFunc(files, func(i, j liveFile) int { return strings.Compare(i.Path, j.Path) })
	missing := maps.Clone(want.Files)
	incomplete, wrong := len(files) == 0, false
	for _, file := range files {
		slashPath := strings.ReplaceAll(file.Path, "\\", "/")
		prefix := "/" + want.Folder + "/"
		start := strings.LastIndex(slashPath, prefix)
		rel := filepath.Base(slashPath)
		if start >= 0 {
			rel = slashPath[start+len(prefix):]
		}
		expected, listed := missing[rel]
		if want.Files != nil && (start < 0 || !listed) {
			a.unexpected(file)
			wrong = wrong || file.Status == statusMatched
			continue
		}
		delete(missing, rel)
		if file.Status != statusMatched || file.ID == "" {
			incomplete = true
			a.recordFailure(file, want.ID.String())
			continue
		}
		badLink := file.Kind == kindSeries && (file.WrongSeries || listed && (expected.Season != file.Season || expected.Episode != file.Episode))
		if badLink {
			a.WrongEpisodes++
		}
		if file.ID != want.ID.String() || badLink {
			wrong = true
			a.addWrongExample(file, want, rel, expected, badLink)
		}
	}
	a.MissingFiles += len(missing)
	switch {
	case wrong:
		a.Wrong++
	case incomplete || len(missing) > 0:
		a.Unmatched++
	default:
		a.Correct++
	}
}

func (a *LiveAccuracyKind) addWrongExample(file liveFile, want manifestEntry, rel string, expected episodePosition, badLink bool) {
	if len(a.WrongExamples) >= 15 {
		return
	}
	msg := fmt.Sprintf("%s/%s -> tmdb:%s (want %s)", want.Folder, rel, file.ID, want.ID.String())
	if file.WrongSeries {
		msg += ", episode belongs to a different series"
	} else if badLink {
		msg += fmt.Sprintf(", S%dE%d (want S%dE%d)", file.Season, file.Episode, expected.Season, expected.Episode)
	}
	a.WrongExamples = append(a.WrongExamples, msg)
}

func (a *LiveAccuracyKind) recordFailure(file liveFile, wantID string) {
	if file.Failure == "" {
		return
	}
	reason, tieFirst := parseMovieQueueFailure(string(file.Detail), file.Failure, wantID)
	if a.UnmatchedReasons == nil {
		a.UnmatchedReasons = make(map[string]int)
	}
	if tieFirst {
		a.TieExpectedFirst++
	}
	a.UnmatchedReasons[reason]++
}

func (a *LiveAccuracyKind) scopeMismatch() bool {
	return a != nil && (a.MissingFolders > 0 || a.MissingFiles > 0 || a.UnexpectedFiles > 0)
}

func writeCoverage(b *strings.Builder, a *LiveAccuracyKind) {
	if a.scopeMismatch() {
		fmt.Fprintf(b, "    Manifest mismatch: %d missing folders, %d missing files, %d unexpected files (%d matched)\n",
			a.MissingFolders, a.MissingFiles, a.UnexpectedFiles, a.UnexpectedMatches)
	}
	if a.FolderOnly > 0 {
		fmt.Fprintf(b, "    %d folders lack file expectations. Only their observed title IDs are scored.\n", a.FolderOnly)
	}
	if a.WrongEpisodes > 0 {
		fmt.Fprintf(b, "    %d incorrect episode links\n", a.WrongEpisodes)
	}
}

var liveSeasonDirRe = regexp.MustCompile(`(?i)^(Season \d+|Specials)$`)

func extractFolderKey(path, kind string, folders map[string]manifestEntry) string {
	parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	// Discs, releases and seasons can sit between a title and its files.
	// Prefer a manifest path over a guess from the immediate parent.
	for i := len(clean) - 2; i >= 0; i-- {
		if entry, ok := folders[clean[i]]; ok {
			if _, listed := entry.Files[strings.Join(clean[i+1:], "/")]; listed || entry.Files == nil {
				return clean[i]
			}
		}
	}
	if kind == kindMovie {
		if len(clean) >= 2 {
			return clean[len(clean)-2]
		}
		return ""
	}
	if ctx := naming.ResolvePathContext(path, kindSeries); ctx != nil && ctx.RootPath != "" {
		return filepath.Base(ctx.RootPath)
	}
	for i, p := range clean {
		if liveSeasonDirRe.MatchString(p) && i > 0 {
			return clean[i-1]
		}
	}
	if len(clean) >= 2 {
		return clean[len(clean)-2]
	}
	if len(clean) > 0 {
		return clean[len(clean)-1]
	}
	return ""
}

func parseMovieQueueFailure(detail, fallbackKind, wantID string) (reason string, tieExpectedFirst bool) {
	reason = fallbackKind
	var parsed struct {
		Decision struct {
			Rejection     string `json:"rejection"`
			TopCandidates []struct {
				ProviderIDs map[string]string `json:"provider_ids"`
			} `json:"top_candidates"`
		} `json:"decision"`
	}
	if json.Unmarshal([]byte(detail), &parsed) != nil {
		return reason, false
	}
	if parsed.Decision.Rejection != "" {
		reason = parsed.Decision.Rejection
	}
	if reason == "ambiguous" && wantID != "" && len(parsed.Decision.TopCandidates) > 0 {
		tieExpectedFirst = parsed.Decision.TopCandidates[0].ProviderIDs[providerTMDB] == wantID
	}
	return reason, tieExpectedFirst
}
