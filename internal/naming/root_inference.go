package naming

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

var (
	inferTitleYearRe    = regexp.MustCompile(`^(.+?)\s*\((\d{4})\)`)
	inferReleaseTokenRe = regexp.MustCompile(`(?i)\b(?:remux|bluray|bdrip|brrip|web[ ._-]?dl|webrip|hdr|dv|2160p|1080p|720p|x264|x265|h\.?264|h\.?265|hevc|av1|aac|dts|truehd|atmos)\b`)
	// Matches a well-formed tag ([tvdb-81189]), an unsubstituted Sonarr token
	// ([tvdb-{TvdbId}]), or an empty token ({imdb-}). The id part is either a
	// {...} placeholder or zero-or-more word chars.
	inferProviderTagRe = regexp.MustCompile(`(?i)\s*[{\[](?:tmdb|tmdbid|imdb|imdbid|tvdb|tvdbid)[-=](?:\{[^}]*\}|[\w]*)[}\]]`)
)

type RootAssignment struct {
	FilePath           string
	RootPath           string
	LibraryRootPath    string
	InferredType       string
	Title              string
	Year               int
	HasFolderIDs       bool
	HasFileIDs         bool
	HasSeasonStructure bool
	HasMovieEvidence   bool
	HasEpisodePattern  bool

	// parse is nil unless root inference filled in the assignment.
	parse *pathParse
}

// pathParse is what root inference read from a file's path. The assignment
// carries it so that the later steps for the same file don't read it again.
type pathParse struct {
	filePath, libraryType string
	tokens                pathTokens
	context               *PathContext // nil for a file that root inference took for a movie
	movie                 *movieParse  // nil in a series library
}

// movieParse is the file's own folder read as a movie folder, and the file's
// name read under that title and year.
type movieParse struct {
	folder   string
	title    string
	year     int
	trusted  bool
	fileStem inferMovieStem
	// stemTitle and stemYear are the title and year fileStem was read under.
	stemTitle string
	stemYear  int
}

// folderTitleYear is parseInferFolderTitleYear(folder).
func (m *movieParse) folderTitleYear(folder string) (string, int, bool) {
	if m != nil && m.folder == folder {
		return m.title, m.year, m.trusted
	}
	return parseInferFolderTitleYear(folder)
}

// stem is parseInferMovieStem(name, title, year) for the name of the parsed file.
func (m *movieParse) stem(name, title string, year int) inferMovieStem {
	if m != nil && m.stemTitle == title && m.stemYear == year {
		return m.fileStem
	}
	return parseInferMovieStem(name, title, year)
}

// parseOf returns the parse the assignment carries if it answers for these
// arguments, with the library folder the assignment names.
func (a *RootAssignment) parseOf(filePath, libraryType string) *pathParse {
	if a.parse == nil || a.parse.filePath != filePath || a.parse.tokens.libraryRoot != a.LibraryRootPath ||
		a.parse.libraryType != normalizeLibraryType(libraryType) {
		return nil
	}
	return a.parse
}

// WithoutParse returns the assignment without what root inference read from the
// path, for a caller that keeps assignments.
func (a RootAssignment) WithoutParse() RootAssignment {
	a.parse = nil
	return a
}

// pathContext is ResolvePathContext for the assignment's library folder. The
// caller must not change the result.
func (a *RootAssignment) pathContext(filePath, libraryType string) *PathContext {
	if parse := a.parseOf(filePath, libraryType); parse != nil && parse.context != nil {
		return parse.context
	}
	return ResolvePathContext(filePath, libraryType, a.LibraryRootPath)
}

// VariantHints is ParseVariantHints for the assignment's library folder.
func (a *RootAssignment) VariantHints(filePath, libraryType string) *VariantHints {
	if parse := a.parseOf(filePath, libraryType); parse != nil {
		return parseVariantHints(filePath, libraryType, &parse.tokens, a.LibraryRootPath)
	}
	return ParseVariantHints(filePath, libraryType, a.LibraryRootPath)
}

func inferFileRootAssignment(
	filePath string,
	libraryType string,
	libraryRoots ...string,
) RootAssignment {
	assignment := extractDisplayPathEvidence(filePath, libraryType, libraryRoots...)

	assignment.RootPath = promoteCandidateRoot(
		filePath,
		assignment.RootPath,
		assignment.Title,
		assignment.Year,
		assignment.LibraryRootPath,
	)

	if (assignment.Title == "" || assignment.Year == 0) && assignment.RootPath != fspath.Clean(filePath) && assignment.RootPath != assignment.LibraryRootPath {
		rootName := filepath.Base(assignment.RootPath)
		rootTitle, rootYear := parseTitleYearCandidate(rootName)
		if assignment.InferredType == "movie" {
			if stem := parseInferMovieStem(rootName, assignment.Title, assignment.Year); stem.Title != "" {
				rootTitle, rootYear = stem.Title, stem.Year
			}
		}
		if assignment.Title == "" {
			assignment.Title = rootTitle
		}
		if assignment.Year == 0 {
			assignment.Year = rootYear
		}
	}

	if ids := ParseFolderIDs(filepath.Base(assignment.RootPath)); ids != nil && assignment.RootPath != assignment.LibraryRootPath {
		assignment.HasFolderIDs = true
	}
	// Recorded for every file: the root's final type depends on its other files,
	// so callers apply the movie-only rule once that type is known.
	assignment.HasFileIDs = FileNameHasProviderTag(filePath)
	assignment.Title = fspath.Display(assignment.Title)

	return assignment
}

// extractDisplayPathEvidence parses names as display text (see
// fspath.Display), so the inferred type and title do not depend on whether a
// name was stored in UTF-8; the paths keep the input's encoding.
func extractDisplayPathEvidence(filePath string, libraryType string, libraryRoots ...string) RootAssignment {
	paths := newDisplayPaths(filePath, libraryRoots)
	if paths == nil {
		return extractPathEvidence(filePath, libraryType, libraryRoots...)
	}
	evidence := extractPathEvidence(paths.file, libraryType, paths.roots...)
	evidence.FilePath = paths.toEncoded(evidence.FilePath)
	evidence.LibraryRootPath = paths.toEncoded(evidence.LibraryRootPath)
	evidence.RootPath = paths.toEncoded(evidence.RootPath)
	evidence.parse = nil // It answers for the display text, not for the path.
	return evidence
}

func extractPathEvidence(filePath string, libraryType string, libraryRoots ...string) RootAssignment {
	cleanFilePath := fspath.Clean(filePath)
	libraryRoot := deepestContainingLibraryRoot(cleanFilePath, libraryRoots)
	libraryType = normalizeLibraryType(libraryType)
	if libraryType == seriesContentType {
		return seriesPathEvidence(cleanFilePath, libraryType, libraryRoot)
	}

	baseName := filepath.Base(cleanFilePath)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	parentDir := filepath.Dir(cleanFilePath)
	parentBase := filepath.Base(parentDir)
	dirParts := directorySegmentsWithinRoot(cleanFilePath, libraryRoot)
	episode, hasEpisodePattern := parseEpisodeToken(nameNoExt, dirParts, libraryRoot != "", false)
	hasSeasonStructure, _, _ := scanSeasonStructure(dirParts, nameNoExt, episode.seriesTitle, hasEpisodePattern, libraryRoot != "")
	parentTitle, parentYear, parentTrusted := parseInferFolderTitleYear(parentBase)
	movie := &movieParse{folder: parentBase, title: parentTitle, year: parentYear, trusted: parentTrusted}
	if parentDir == libraryRoot {
		parentTitle, parentYear, parentTrusted = "", 0, false
	}
	fileStem := parseInferMovieStem(nameNoExt, parentTitle, parentYear)
	movie.fileStem, movie.stemTitle, movie.stemYear = fileStem, parentTitle, parentYear
	hasMovieEvidence := parentDir != libraryRoot && detectParsedMovieFolderEvidence(parentBase, nameNoExt, hasSeasonStructure,
		&parsedMovieFolder{title: parentTitle, year: parentYear, trusted: parentTrusted, fileStem: fileStem})
	if libraryType == "" && (hasSeasonStructure || (hasEpisodePattern && !hasMovieEvidence)) {
		return seriesPathEvidence(cleanFilePath, libraryType, libraryRoot)
	}

	rootPath := deriveInferMovieRootPath(cleanFilePath, hasMovieEvidence || parentTrusted)
	title, year := parentTitle, parentYear
	if !parentTrusted {
		title, year = fileStem.Title, fileStem.Year
		if title == "" {
			title, year = parseInferTitleYear(filepath.Base(rootPath))
		}
	}
	if title == "" || year == 0 {
		fileTitle, fileYear := fileStem.Title, fileStem.Year
		if fileTitle == "" {
			fileTitle, fileYear = parseInferTitleYear(nameNoExt)
		}
		if title == "" {
			title = fileTitle
		}
		if year == 0 {
			year = fileYear
		}
	}

	return RootAssignment{
		FilePath:           cleanFilePath,
		LibraryRootPath:    libraryRoot,
		RootPath:           fspath.Clean(rootPath),
		InferredType:       rootTypeMovie,
		Title:              title,
		Year:               year,
		HasSeasonStructure: hasSeasonStructure,
		HasMovieEvidence:   hasMovieEvidence,
		HasEpisodePattern:  hasEpisodePattern,
		parse: &pathParse{filePath: cleanFilePath, libraryType: libraryType, movie: movie,
			tokens: pathTokens{libraryRoot: libraryRoot, directories: dirParts, episode: episode, hasEpisode: hasEpisodePattern}},
	}
}

// The series classifier already collects all three kinds of evidence. A
// declared series library needn't parse the episode again as a movie first.
func seriesPathEvidence(filePath, libraryType, libraryRoot string) RootAssignment {
	ctx, tokens := classifyPath(filePath, libraryType, libraryRoot)
	return RootAssignment{
		FilePath:           filePath,
		LibraryRootPath:    libraryRoot,
		RootPath:           fspath.Clean(ctx.RootPath),
		InferredType:       seriesContentType,
		Title:              ctx.Title,
		Year:               ctx.Year,
		HasSeasonStructure: ctx.HasSeasonStructure,
		HasMovieEvidence:   ctx.HasMovieFolderEvidence,
		HasEpisodePattern:  ctx.HasEpisodePattern,
		parse:              &pathParse{filePath: filePath, libraryType: libraryType, tokens: tokens, context: ctx},
	}
}

// IsMisplacedSeriesFile reports whether filePath is a TV episode that lives
// inside an explicit "Season NN/" (or "Specials"/"Extras") directory. Such a
// file is a series structure dropped into a movie-type library (e.g. a fan
// "supercuts" pack): a movie library would otherwise turn every episode into a
// bogus per-episode "Season NN" movie that never matches a movie provider.
//
// The check requires both a recognized episode token in the
// file name AND an explicit season/specials ancestor directory — so legitimate
// movies that merely carry an episode-like substring in their release name
// (e.g. "...S01E43..." inside a "Title (Year)/" folder) are never flagged.
// Directories at or above a configured library root (such as an /mnt/s3 mount)
// are not season directories.
func IsMisplacedSeriesFile(filePath string, libraryRoots ...string) bool {
	clean := fspath.Clean(filePath)
	baseName := filepath.Base(clean)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	libraryRoot := deepestContainingLibraryRoot(clean, libraryRoots)
	parts := directorySegmentsWithinRoot(clean, libraryRoot)
	if _, ok := parseEpisodeToken(nameNoExt, parts, libraryRoot != "", false); !ok {
		return false
	}
	for i, part := range parts {
		parent := ""
		if i > 0 {
			parent = parts[i-1]
		}
		topLevel := libraryRoot != "" && i == 0 && mayBeShowFolder(part, nameNoExt)
		if _, ok := seasonDirectoryNumber(part, parent, false, topLevel); ok {
			return true
		}
	}
	return false
}

func detectInferMovieFolderEvidence(parentBase string, nameNoExt string, hasSeasonStructure bool) bool {
	return detectParsedMovieFolderEvidence(parentBase, nameNoExt, hasSeasonStructure, nil)
}

// parsedMovieFolder carries a caller's parseInferFolderTitleYear(parentBase)
// result and the parseInferMovieStem of the file name under that folder, so
// detectParsedMovieFolderEvidence does not parse both again.
type parsedMovieFolder struct {
	title    string
	year     int
	trusted  bool
	fileStem inferMovieStem
}

func detectParsedMovieFolderEvidence(parentBase string, nameNoExt string, hasSeasonStructure bool, parsed *parsedMovieFolder) bool {
	if hasSeasonStructure {
		return false
	}
	// A TMDB or IMDb tag is movie evidence by itself. A TVDB-only tag isn't:
	// Sonarr adds the show's TVDB ID to series folders, and TVDB lists series
	// and movies alike (#1642). In such a folder an episode token in the file
	// name decides, even in a release name that repeats the show's title and
	// year ("Show.2024.S01E03.1080p"), unless the folder's own title is shaped
	// like an episode code ("s01e03 (2020)"), which only a movie would carry.
	// Otherwise the folder falls through to the title check below.
	if hints := ParseFolderIDs(parentBase); hints != nil {
		if hints.TmdbID != "" || hints.ImdbID != "" {
			return true
		}
		if hasExplicitEpisodeToken(nameNoExt) && !hasExplicitEpisodeToken(stripInferProviderTags(parentBase)) {
			return false
		}
	}
	if parsed == nil {
		parsed = &parsedMovieFolder{}
		parsed.title, parsed.year, parsed.trusted = parseInferFolderTitleYear(parentBase)
		if parsed.title != "" && (parsed.trusted || parsed.year != 0) {
			parsed.fileStem = parseInferMovieStem(nameNoExt, parsed.title, parsed.year)
		}
	}
	parentTitle, parentYear, trusted := parsed.title, parsed.year, parsed.trusted
	if parentTitle == "" || (!trusted && parentYear == 0) {
		return false
	}
	fileStem := parsed.fileStem
	if fileStem.Title == "" {
		return false
	}
	if !inferTitlesCoherent(parentTitle, fileStem.Title) {
		return false
	}
	if parentYear != 0 && fileStem.Year != 0 && parentYear != fileStem.Year {
		return true
	}
	return true
}

func deriveInferMovieRootPath(filePath string, hasMovieEvidence bool) string {
	parentDir := filepath.Dir(filePath)
	if hasMovieEvidence {
		return parentDir
	}
	baseName := filepath.Base(filePath)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	return filepath.Join(parentDir, nameNoExt)
}

func promoteCandidateRoot(filePath, currentRoot, title string, year int, libraryRoot string) string {
	cleanRoot := fspath.Clean(currentRoot)

	for {
		parent := filepath.Dir(cleanRoot)
		if parent == "." || parent == "/" || parent == cleanRoot || parent == "" || parent == libraryRoot {
			break
		}

		parentBase := filepath.Base(parent)
		currentBase := filepath.Base(cleanRoot)
		parentIDs := ParseFolderIDs(parentBase) != nil
		childTitle, childYear := parseInferTitleYear(currentBase)
		parentTitle, parentYear := parseInferTitleYear(parentBase)

		sameNamedWrapper := sameInferRootIdentity(parentTitle, parentYear, childTitle, childYear)
		matchesParsedTitle := sameInferRootIdentity(parentTitle, parentYear, title, year)
		legacySyntheticChild := normalizeInferComparable(currentBase) == normalizeInferComparable(strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)))

		switch {
		case sameNamedWrapper:
			cleanRoot = parent
			continue
		case parentIDs && (matchesParsedTitle || legacySyntheticChild):
			cleanRoot = parent
			continue
		default:
			return cleanRoot
		}
	}

	return cleanRoot
}

func sameInferRootIdentity(aTitle string, aYear int, bTitle string, bYear int) bool {
	if normalizeInferComparable(aTitle) == "" || normalizeInferComparable(bTitle) == "" {
		return false
	}
	if !inferTitlesCoherent(aTitle, bTitle) {
		return false
	}
	if aYear != 0 && bYear != 0 && aYear != bYear {
		return false
	}
	return true
}

func parseInferTitleYear(name string) (string, int) {
	surface := stripInferProviderTags(name)
	surface = collapseRegexpSpace(surface)
	surface = strings.TrimSpace(surface)
	if surface == "" {
		return "", 0
	}
	if title, year, trusted := parseInferFolderTitleYear(surface); trusted {
		return title, year
	}
	if loc, ok := matchTitleYear(surface, false); ok {
		return strings.TrimSpace(surface[:loc.titleEnd]), loc.year(surface)
	}
	if stem := parseInferMovieStem(surface, "", 0); stem.Title != "" {
		return stem.Title, stem.Year
	}
	return normalizeNameSeparators(surface), 0
}

func stripInferProviderTags(name string) string {
	if !strings.ContainsAny(name, "{[") || !containsFoldASCII(name, "db") {
		return strings.TrimSpace(name)
	}
	return strings.TrimSpace(inferProviderTagRe.ReplaceAllString(name, " "))
}
