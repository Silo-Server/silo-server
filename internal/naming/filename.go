package naming

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// maxEpisodeNumberDigits bounds an episode number written without an S01E02
// code. Absolute-numbered shows reach four digits (One Piece S23E1162), so
// five leaves room to spare; a longer bare run may be a checksum or an ID.
const maxEpisodeNumberDigits = 5

// maxLabeledEpisodeNumberDigits bounds the episode number of an S01E02 code.
// The code leaves no doubt that the digits are an episode number, so it may be
// built from a date: YouTube archivers write S2016E031399 (month, day, index)
// or S01E20160313. Nine digits always fit the catalog's 32-bit columns.
const maxLabeledEpisodeNumberDigits = 9

const seriesContentType = "series"

var (
	// folderTagRe matches strict provider-ID tags in square, curly, or round
	// brackets, including Plex-style bare IMDb tags such as (tt0473100).
	folderTagRe = regexp.MustCompile(`(?i)\s*(?:\((?:(?:tmdb|tmdbid|tvdb|tvdbid)[-=]\d+|(?:imdb|imdbid)[-=]tt\d{7,10}|tt\d{7,10})\)|\[(?:(?:tmdb|tmdbid|tvdb|tvdbid)[-=]\d+|(?:imdb|imdbid)[-=]tt\d{7,10}|tt\d{7,10})\]|\{(?:(?:tmdb|tmdbid|tvdb|tvdbid)[-=]\d+|(?:imdb|imdbid)[-=]tt\d{7,10}|tt\d{7,10})\})`)

	// airDateRe matches daily/by-date episode names using Jellyfin-style
	// separators: yyyy-MM-dd, yyyy.MM.dd, yyyy_MM_dd, or yyyy MM dd.
	airDateRe = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d{2})[-._ ]([01]\d)[-._ ]([0-3]\d)(?:[^0-9]|$)`)

	// dashedNumberEndRe matches a number that ends a name by itself or after a
	// spaced dash: Show - 05.
	dashedNumberEndRe = regexp.MustCompile(`(?:^|\s-\s)(\d{1,5})\s*$`)

	// specialsDirRe matches common specials/extras folders.
	specialsDirRe = regexp.MustCompile(`(?i)^(?:specials?|extras?)$`)

	// seasonReleaseDirRe recognizes release-pack directories such as
	// "Show.Name.S01.2160p.WEB-DL-GROUP". These are season containers, not
	// show roots; treating them as roots fragments one show into one metadata
	// item per release directory and searches providers with the release name.
	seasonReleaseDirRe = regexp.MustCompile(`(?i)(?:^|[ ._-])s\d{1,4}(?:[ ._-]|$)`)
)

// ResolvePathContext classifies a media path using both naming heuristics and
// the declared library type. libraryType accepts values like "movies",
// "movie", "series", "tv", "show", or "mixed". Names are parsed as display
// text (see fspath.Display); paths in the result keep the input's encoding.
func ResolvePathContext(filePath string, libraryType string, libraryRoots ...string) *PathContext {
	paths := newDisplayPaths(filePath, libraryRoots)
	if paths == nil {
		return resolvePathContext(filePath, libraryType, libraryRoots...)
	}
	ctx := resolvePathContext(paths.file, libraryType, paths.roots...)
	ctx.RootPath = paths.toEncoded(ctx.RootPath)
	ctx.LibraryRootPath = paths.toEncoded(ctx.LibraryRootPath)
	return ctx
}

//nolint:gocyclo // the existing ResolvePathContext classifier, moved unchanged behind the display-text wrapper
func resolvePathContext(filePath string, libraryType string, libraryRoots ...string) *PathContext {
	normalized := filepath.ToSlash(filePath)
	if normalized == "" {
		return &PathContext{}
	}

	baseName := path.Base(normalized)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	libraryRoot := deepestContainingLibraryRoot(normalized, libraryRoots)
	directories := directorySegmentsWithinRoot(normalized, libraryRoot)
	parentDir := path.Dir(normalized)
	parentBase := path.Base(parentDir)
	normalizedLibraryType := normalizeLibraryType(libraryType)

	ctx := &PathContext{LibraryRootPath: libraryRoot}

	allowNumericSeason := normalizedLibraryType == seriesContentType && (libraryRoot == "" || len(directories) > 1)
	episode, hasEpisode := parseEpisodeToken(nameNoExt, directories, libraryRoot != "", allowNumericSeason, normalizedLibraryType == seriesContentType)
	ctx.HasEpisodePattern = hasEpisode

	allowNumericSeasonDirs := ctx.HasEpisodePattern || normalizedLibraryType == "series"
	hasStructure, seasonNum, numbered := scanSeasonStructure(directories, nameNoExt, episode.seriesTitle, allowNumericSeasonDirs, libraryRoot != "")
	ctx.HasSeasonStructure = hasStructure
	ctx.HasMovieFolderEvidence = filepath.Clean(parentDir) != libraryRoot && detectInferMovieFolderEvidence(parentBase, nameNoExt, ctx.HasSeasonStructure)

	switch normalizedLibraryType {
	case "movie":
		ctx.Type = "movie"
	case "series":
		ctx.Type = "series"
	default:
		switch {
		case ctx.HasSeasonStructure:
			ctx.Type = "series"
		case ctx.HasMovieFolderEvidence:
			ctx.Type = "movie"
		case ctx.HasEpisodePattern:
			ctx.Type = "series"
		default:
			ctx.Type = "movie"
		}
	}

	if ctx.Type == "series" {
		rootSeason, rootSeasonKnown := 0, false
		var titleEnd int
		ctx.AirDate, titleEnd = parseAirDate(nameNoExt)
		ctx.HasAirDatePattern = ctx.AirDate != ""

		if root, ok := deriveSeriesRoot(normalized, episode.seriesTitle, ctx.HasEpisodePattern, normalizedLibraryType == "series", libraryRoot); ok {
			ctx.RootPath = root.RootPath
			if filepath.Clean(ctx.RootPath) != libraryRoot {
				ctx.Title, ctx.Year, rootSeason, rootSeasonKnown = parseSeriesFolderIdentity(root.FolderName)
				// A file name that repeats the whole folder name (La Série 2/La Série 2
				// S01E03) shows the season label is part of the show title.
				if rootSeasonKnown && episode.seriesTitle != "" && normalizeComparableTitle(episode.seriesTitle) == normalizeComparableTitle(root.FolderName) {
					ctx.Title, ctx.Year = parseTitleYearCandidate(root.FolderName)
					rootSeason, rootSeasonKnown = 0, false
				}
				// With a season folder inside, a year after a season word dates the
				// show (Hunting Season 2012/Season 01); it is not a season number. A
				// season by year can hold Specials/ too, so there the file has to name
				// the show with its season word.
				if rootSeasonKnown && isReleaseYear(rootSeason) {
					title, year := parseTitleYearCandidate(root.FolderName)
					undated, _, _ := splitBareReleaseYear(title)
					if seasonNum > 0 || (numbered && undated != "" && normalizeInferComparable(episode.seriesTitle) == normalizeInferComparable(undated)) {
						ctx.Title, ctx.Year = title, year
						rootSeason, rootSeasonKnown = 0, false
					}
				}
			}
		} else if parentDir != "." && parentDir != "/" && parentDir != "" {
			ctx.RootPath = parentDir
			ctx.Title, ctx.Year = parseTitleYearCandidate(parentBase)
		}

		if ctx.HasEpisodePattern {
			ctx.SeasonNum = episode.season
			ctx.SeasonKnown = episode.seasonKnown
			ctx.EpisodeNum = episode.episode
			ctx.SeasonFromTitle = episode.titleSeason
			if (!ctx.SeasonKnown || ctx.SeasonFromTitle) && rootSeasonKnown && path.Dir(normalized) == ctx.RootPath {
				ctx.SeasonNum, ctx.SeasonKnown, ctx.SeasonFromTitle = rootSeason, true, false
			}
			folderYear := ctx.Year // the file name can fill in a missing one
			applyFilenameSeriesIdentity(normalized, episode.seriesTitle, libraryRoot, ctx)
			if !ctx.SeasonKnown {
				ctx.EpisodeShowTitle = showNameWithoutYear(episodeShowName(nameNoExt, episode), folderYear)
				if ctx.RootPath != normalized && filepath.Clean(ctx.RootPath) != libraryRoot {
					ctx.ShowFolderTitle = showNameWithoutYear(path.Base(ctx.RootPath), folderYear)
				}
			}
		} else if numbered {
			ctx.SeasonNum = seasonNum
			ctx.SeasonKnown = true
		}
		if ctx.HasAirDatePattern && !ctx.HasEpisodePattern {
			applyFilenameSeriesIdentity(normalized, cleanEpisodeSeriesTitle(nameNoExt[:titleEnd]), libraryRoot, ctx)
		}

		if ctx.RootPath == libraryRoot && ParseFolderIDs(nameNoExt) != nil {
			ctx.RootPath = normalized
		}
		return ctx
	}

	if root, ok := deriveMovieRoot(normalized, libraryRoot); ok {
		ctx.RootPath = root.RootPath
	}
	ctx.Title, ctx.Year = extractMovieTitleYear(normalized, libraryRoot)

	return ctx
}

// ParseFilename extracts metadata hints from a media file path.
// folderType accepts either item-style values ("movie"/"series") or
// library-style values ("movies"/"mixed"/"tv").
func ParseFilename(filePath string, folderType string, libraryRoots ...string) *FilenameHints {
	ctx := ResolvePathContext(filePath, folderType, libraryRoots...)
	if ctx == nil {
		return &FilenameHints{}
	}

	return &FilenameHints{
		Title:       ctx.Title,
		Year:        ctx.Year,
		Type:        ctx.Type,
		SeasonNum:   ctx.SeasonNum,
		SeasonKnown: ctx.SeasonKnown,
		EpisodeNum:  ctx.EpisodeNum,
		AirDate:     ctx.AirDate,
	}
}

// episodeShowName is the show title before token, without the episode number a
// name such as Show - 05 - Episode 5 gives a second time.
func episodeShowName(name string, token episodeToken) string {
	if prefix, ok := strings.CutSuffix(strings.TrimRight(name[:token.start], " "), "-"); ok {
		if match := dashedNumberEndRe.FindStringSubmatchIndex(prefix); match != nil && parseEpisodeNumber(prefix[match[2]:match[3]]) == token.episode {
			return cleanEpisodeSeriesTitle(prefix[:match[0]])
		}
	}
	return token.seriesTitle
}

// showNameWithoutYear drops year, the show folder's, from the end of a show
// name. Another year, or anything after the year, can tell a different work
// apart.
func showNameWithoutYear(name string, year int) string {
	if title, nameYear, rest := parseTitleYearSuffix(name); nameYear != 0 && nameYear == year && strings.Trim(rest, " ._-") == "" {
		return title
	}
	return cleanEpisodeSeriesTitle(stripFolderTags(name))
}

// applyFilenameSeriesIdentity lets named episodes identify loose series files.
// A real season structure or an explicitly identified show folder remains
// authoritative; a shared downloads directory cannot identify every show in it.
func applyFilenameSeriesIdentity(filePath, filenameTitle, libraryRoot string, ctx *PathContext) {
	atLibraryRoot := libraryRoot != "" && filepath.Clean(ctx.RootPath) == libraryRoot
	// A dated show folder already supplies both identity fields. A filename
	// can only fill a missing year or identify a loose file.
	if !atLibraryRoot && ctx.Year != 0 {
		return
	}
	title, year := parseTitleYearCandidate(filenameTitle)
	filenameOnly := path.Dir(filePath) == "." || path.Dir(filePath) == "/"
	// A release filename can add a bare year to an otherwise matching folder
	// title. Require that corroboration before treating a title's number as a year.
	if stem := parseInferMovieStem(filenameTitle, ctx.Title, ctx.Year); !atLibraryRoot && stem.Year != 0 && inferTitlesCoherent(stem.Title, ctx.Title) {
		title, year = stem.Title, stem.Year
	}
	// A coherent dated filename can fill a missing folder year without
	// changing the folder's identity or its explicit provider authority.
	if !atLibraryRoot && ctx.Year == 0 && year != 0 && seriesTitlesShareYear(ctx.Title, title) {
		ctx.Year = year
	}
	if title == "" || (!atLibraryRoot && (ctx.HasSeasonStructure || ParseFolderIDs(path.Base(ctx.RootPath)) != nil || ctx.Year != 0)) {
		return
	}
	if !atLibraryRoot && inferTitlesCoherent(ctx.Title, title) {
		if ctx.Year == 0 {
			ctx.Year = year
		}
		return
	}
	folderName := path.Base(ctx.RootPath)
	// Season packs and per-episode release directories still own their files.
	// Their release details should not become provider search titles.
	folderEpisode, hasFolderEpisode := parseEpisodeToken(folderName, nil, false, false)
	location := seasonReleaseDirRe.FindStringIndex(folderName)
	if !atLibraryRoot && ((hasFolderEpisode && inferTitlesCoherent(folderEpisode.seriesTitle, title)) ||
		(location != nil && inferTitlesCoherent(strings.Trim(folderName[:location[0]], " ._-"), title))) {
		ctx.Title, ctx.Year = title, year
		return
	}
	if !atLibraryRoot && !filenameOnly {
		return
	}
	ctx.Title, ctx.Year = title, year
	// Root-based queue jobs relink all files sharing an observed root. A flat
	// folder needs a file root so matching one series cannot claim its neighbors.
	ctx.RootPath = filePath
}

// SeriesRoot describes a recognized show root folder for episodic content.
type SeriesRoot struct {
	RootPath   string
	FolderName string
}

// DetectSeriesRoot derives the show root from a file path when the layout
// clearly looks like episodic TV content in the given library context.
func DetectSeriesRoot(filePath string, libraryType string, libraryRoots ...string) (*SeriesRoot, bool) {
	ctx := ResolvePathContext(filePath, libraryType, libraryRoots...)
	if ctx == nil || ctx.Type != "series" || ctx.RootPath == "" {
		return nil, false
	}

	return &SeriesRoot{
		RootPath:   ctx.RootPath,
		FolderName: path.Base(ctx.RootPath),
	}, true
}

// stripFolderTags removes bracketed provider-ID tags (e.g. [tmdbid-27205],
// {tvdb-81189}) from a folder or file name so they don't leak into titles.
func stripFolderTags(name string) string {
	if !mayHaveProviderTag(name) {
		return strings.TrimSpace(name)
	}
	return strings.TrimSpace(folderTagRe.ReplaceAllString(name, ""))
}

// DetectCanonicalRoot returns the canonical content root for a media file
// path using the given library context.
func DetectCanonicalRoot(filePath string, libraryType string, libraryRoots ...string) (*CanonicalRoot, bool) {
	ctx := ResolvePathContext(filePath, libraryType, libraryRoots...)
	if ctx == nil || ctx.RootPath == "" || ctx.Type == "" {
		return nil, false
	}

	return &CanonicalRoot{
		RootPath: ctx.RootPath,
		Type:     ctx.Type,
	}, true
}

func normalizeLibraryType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "movie", "movies":
		return "movie"
	case "series", "tv", "show", "tvshows":
		return "series"
	default:
		return ""
	}
}

// parseAirDate returns a valid date and the end of the preceding title.
func parseAirDate(name string) (string, int) {
	i := airDateOffset(name)
	if i < 0 {
		return "", -1
	}
	candidate := name[i : i+10]
	if candidate[4] != '-' || candidate[7] != '-' {
		candidate = candidate[:4] + "-" + candidate[5:7] + "-" + candidate[8:]
	}
	if _, err := time.Parse(time.DateOnly, candidate); err != nil {
		return "", -1
	}
	// The date pattern consumes the preceding non-digit rune, if any.
	_, width := utf8.DecodeLastRuneInString(name[:i])
	return candidate, i - width
}

// scanSeasonStructure walks parts from the file upward. configuredRoot
// reports that parts start directly in a configured library folder; fileStem
// is the file name without extension and fileTitle the series title parsed
// from it, if any. numbered is false for a bare season folder such as
// "Season": that folder counts as season structure but
// has no number. A bare folder only counts as the file's immediate parent, the
// same place deriveSeriesRoot accepts it, and a numbered season folder above
// it takes precedence.
func scanSeasonStructure(parts []string, fileStem, fileTitle string, allowNumeric, configuredRoot bool) (found bool, number int, numbered bool) {
	bare := false
	for i := len(parts) - 1; i >= 0; i-- {
		parent := ""
		if i > 0 {
			parent = parts[i-1]
		}
		numericSeason := allowNumeric && (i != 0 || !configuredRoot)
		topLevel := configuredRoot && i == 0 && mayBeShowFolder(parts[i], fileStem)
		if number, ok := seasonDirectoryNumber(parts[i], parent, numericSeason, topLevel); ok {
			return true, number, true
		}
		if i == len(parts)-1 && numericSeason && i > 0 && isBareSeasonFolder(parts[i], fileTitle) {
			bare = true
		}
	}
	return bare, 0, false
}

func hasExplicitFolderIDs(name string) bool {
	return ParseStructuredFolderIDs(name) != nil
}

func parseTitleYearCandidate(name string) (string, int) {
	title, year, _ := parseTitleYearSuffix(name)
	return title, year
}

func parseTitleYearSuffix(name string) (string, int, string) {
	candidate := normalizeNameSeparators(strings.TrimSpace(stripFolderTags(name)))
	if loc, ok := matchTitleYear(candidate, true); ok {
		return strings.TrimSpace(candidate[:loc.titleEnd]), loc.year(candidate), candidate[loc.end:]
	}
	// Series names can end in a number (Space 1999). A bare number in a
	// folder title is not enough evidence to remove it as a release year.
	return candidate, 0, ""
}

func normalizeComparableTitle(name string) string {
	candidate := stripFolderTags(fspath.Display(name))
	candidate = dotUnderscoreDashToSpace.Replace(candidate)
	candidate = collapseWhitespace(strings.TrimSpace(candidate))
	title, _ := parseTitleYearCandidate(candidate)
	if title == "" {
		title = candidate
	}
	return strings.ToLower(collapseWhitespace(strings.TrimSpace(title)))
}

func collapseWhitespace(value string) string {
	if singleSpacedASCII(value) {
		return value
	}
	return strings.Join(strings.Fields(value), " ")
}

// deriveSeriesRoot finds the show folder above filePath. fileTitle is the
// series title parsed from the file name, if any.
func deriveSeriesRoot(filePath, fileTitle string, hasEpisodePattern bool, forceParent bool, libraryRoot string) (*SeriesRoot, bool) {
	parentDir := path.Dir(filePath)
	fileStem := strings.TrimSuffix(path.Base(filePath), path.Ext(filePath))
	bareSeason := ""
	for current := parentDir; current != "." && current != "/" && current != ""; current = path.Dir(current) {
		if libraryRoot != "" && filepath.Clean(current) == libraryRoot {
			break
		}
		segment := path.Base(current)
		parent := path.Dir(current)
		inLibraryFolder := libraryRoot != "" && filepath.Clean(parent) == libraryRoot
		allowNumeric := (hasEpisodePattern || forceParent) && !inLibraryFolder
		topLevel := inLibraryFolder && mayBeShowFolder(segment, fileStem)
		// A library folder's provider IDs do not make every titled release
		// folder in it a season; a matching title still does.
		number, isSeason := seasonDirectoryNumberUnder(segment, path.Base(parent), allowNumeric, topLevel, !inLibraryFolder)
		// A bare "Season" folder only marks the season level when it holds the
		// file directly. Higher up it is more likely a category folder or a
		// show that happens to be named Season. A file whose own title is the
		// folder name marks that folder as the show. Keep walking in case it sits
		// inside a numbered season folder, which then decides the show root.
		if !isSeason && allowNumeric && current == parentDir && isBareSeasonFolder(segment, fileTitle) {
			bareSeason = current
			continue
		}
		if isSeason {
			rootPath := parent
			// Specials or Extras inside a season folder belong to the same show
			// as the episodes beside them.
			if number == 0 && isSpecialsDir(strings.TrimSpace(segment)) &&
				(libraryRoot == "" || filepath.Clean(path.Dir(rootPath)) != libraryRoot) &&
				specialsInSeasonFolder(path.Base(rootPath), path.Base(path.Dir(rootPath)), fileTitle,
					current == parentDir && (hasEpisodePattern || forceParent)) {
				rootPath = path.Dir(rootPath)
			}
			if rootPath == "." || rootPath == "/" || rootPath == "" {
				return nil, false
			}
			return &SeriesRoot{
				RootPath:   rootPath,
				FolderName: path.Base(rootPath),
			}, true
		}
	}

	if bareSeason != "" {
		if rootPath := path.Dir(bareSeason); rootPath != "." && rootPath != "/" && rootPath != "" {
			return &SeriesRoot{
				RootPath:   rootPath,
				FolderName: path.Base(rootPath),
			}, true
		}
		return nil, false
	}

	if hasEpisodePattern || forceParent {
		if parentDir == "." || parentDir == "/" || parentDir == "" {
			return nil, false
		}
		return &SeriesRoot{
			RootPath:   parentDir,
			FolderName: path.Base(parentDir),
		}, true
	}

	return nil, false
}

// specialsInSeasonFolder reports whether segment, the folder that holds a
// Specials/ or Extras/ folder, is a season folder. Only a plain season name
// counts: a bare number, another Specials/Extras label, provider IDs, a season
// word followed by more title ("Series 7 Documentary"), or the title the file
// itself carries is the show's own name (24, Extras), not a season. A bare
// number counts when the file's title names the folder above it instead. A bare
// "Season" folder counts only when bareAllowed: the Specials/Extras folder
// holds the file directly and the file carries an episode code (or the
// library is a series library).
func specialsInSeasonFolder(segment, parent, fileTitle string, bareAllowed bool) bool {
	if isSpecialsDir(strings.TrimSpace(segment)) || ParseFolderIDs(segment) != nil {
		return false
	}
	// A file whose own title is the folder name marks that folder as the show.
	if fileTitle != "" && normalizeComparableTitle(fileTitle) == normalizeComparableTitle(segment) {
		return false
	}
	if _, ok := seasonDirectoryNumber(segment, parent, false, true); ok {
		return true
	}
	// A bare number is a season when the file's own title names the show
	// folder above it (Show/02/Specials/Show S00E01.mkv).
	if fileTitle != "" && isShortDigits(strings.TrimSpace(segment)) {
		parentTitle, _ := parseTitleYearCandidate(parent)
		if normalizeComparableTitle(fileTitle) == normalizeComparableTitle(parentTitle) {
			return true
		}
	}
	return bareAllowed && isBareSeasonFolder(segment, fileTitle)
}

func deriveMovieRoot(filePath, libraryRoot string) (*CanonicalRoot, bool) {
	baseName := path.Base(filePath)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	parentDir := path.Dir(filePath)
	if parentDir == "." || parentDir == "/" || parentDir == "" {
		return nil, false
	}

	if filepath.Clean(parentDir) == libraryRoot {
		return &CanonicalRoot{RootPath: path.Join(parentDir, nameNoExt), Type: "movie"}, true
	}

	parentBase := path.Base(parentDir)
	_, parentYear := parseTitleYearCandidate(parentBase)
	if parentYear > 0 || hasExplicitFolderIDs(parentBase) || comparableTitlesOverlap(normalizeComparableTitle(nameNoExt), normalizeComparableTitle(parentBase)) {
		return &CanonicalRoot{
			RootPath: parentDir,
			Type:     "movie",
		}, true
	}

	return &CanonicalRoot{
		RootPath: path.Join(parentDir, nameNoExt),
		Type:     "movie",
	}, true
}

func extractMovieTitleYear(filePath, libraryRoot string) (string, int) {
	baseName := path.Base(filePath)
	nameNoExt := strings.TrimSuffix(baseName, filepath.Ext(baseName))
	parentBase := path.Base(path.Dir(filePath))

	parentTitle, parentYear, trusted := parseInferFolderTitleYear(stripFolderTags(parentBase))
	if filepath.Clean(path.Dir(filePath)) == libraryRoot {
		parentTitle, parentYear, trusted = "", 0, false
	}
	if parentTitle != "" && (trusted || hasExplicitFolderIDs(parentBase)) {
		return parentTitle, parentYear
	}
	if stem := parseInferMovieStem(nameNoExt, parentTitle, parentYear); stem.Title != "" {
		return stem.Title, stem.Year
	}
	return parseTitleYearCandidate(nameNoExt)
}

func comparableTitlesOverlap(left string, right string) bool {
	if left == "" || right == "" {
		return false
	}
	return strings.HasPrefix(left, right) || strings.HasPrefix(right, left)
}

// deepestContainingLibraryRoot uses configured paths as the boundary between
// library organization and media identity. Names alone cannot distinguish a
// show folder from a flat library containing several unrelated shows.
func deepestContainingLibraryRoot(filePath string, libraryRoots []string) string {
	deepest := ""
	filePath = filepath.Clean(filePath)
	for _, root := range libraryRoots {
		if root == "" {
			continue
		}
		root = filepath.Clean(root)
		if len(root) > len(deepest) && cleanPathWithin(root, filePath) {
			deepest = root
		}
	}
	return deepest
}

// cleanPathWithin reports whether path is root or below it. Both must be
// clean. A scan asks this for every file and library root, so the usual case,
// two absolute Unix paths, skips filepath.Rel, which cleans both again.
func cleanPathWithin(root, path string) bool {
	if strings.HasPrefix(root, "/") && strings.HasPrefix(path, "/") {
		rest, ok := strings.CutPrefix(path, root)
		return ok && (rest == "" || root == "/" || rest[0] == '/')
	}
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func directorySegmentsWithinRoot(filePath, libraryRoot string) []string {
	parent := filepath.Dir(filePath)
	if libraryRoot != "" {
		if relative, err := filepath.Rel(libraryRoot, parent); err == nil {
			if relative == "." {
				return nil
			}
			return strings.Split(filepath.ToSlash(relative), "/")
		}
	}
	return strings.Split(filepath.ToSlash(parent), "/")
}
