package naming

import (
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

var (
	// Plex writes {edition-Name}. Square brackets and parentheses are accepted
	// too, as they are for provider ID tags. Those two may hold inner pairs one
	// level deep, as in (edition-Fan Edit (v2)), so an unclosed tag cannot take
	// the bracket of the next one.
	editionTagRe          = regexp.MustCompile(`(?i)\{edition-([^}]+)\}|\[edition-((?:[^\[\]]|\[[^\[\]]*\])+)\]|\(edition-((?:[^()]|\([^()]*\))+)\)`)
	presentationPartRe    = regexp.MustCompile(`(?i)(?:^|[.\-_\s])(cd|disc|part|pt)(?:\s*|[._-]?)(\d{1,2})(?:$|[.\-_\s])`)
	variantReleaseGroupRe = regexp.MustCompile(`(?i)(?:^|[.\s_-])(?:remux|web[ ._-]?dl|webrip|bluray|bdrip|brrip|hdr|dv|2160p|1080p|720p|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|eac3|dts|truehd|atmos).*-([a-z0-9][a-z0-9-]{1,31})$`)
	editionApostrophes    = strings.NewReplacer("’", "'", "‘", "'", "ʼ", "'")
	// A movie's disc, part, or disc-image folder that holds its video belongs
	// to the movie folder above it and names no edition of its own.
	movieStructuralDirRe  = regexp.MustCompile(`(?i)^(?:(?:cd|disc|disk|dvd|part|pt)[ ._-]*\d{1,2}|bdmv|stream|video_ts)$`)
	variantQualityTokenRe = regexp.MustCompile(`(?i)\b(?:hdr|dv|sdr|3d|remux|web[ ._-]?dl|webrip|bluray|bdrip|brrip|2160p|1080p|720p|480p|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|eac3|dts|truehd|atmos|proper|repack|multi|dual|vff|german|internal|criterion|custom|hybrid)\b`)
)

type editionRule struct {
	key                  string
	display              string
	re                   *regexp.Regexp
	tokens               []string
	comparisonSafeSuffix bool
}

var editionRules = []editionRule{
	{key: "extended_director_cut_fan_edit", display: "Extended Directors Cut Fan Edit", re: regexp.MustCompile(`(?i)\bextended\s+directors?\s+cut\s+fan\s+edit\b`), tokens: []string{"extended", "director_cut", "fan_edit"}},
	{key: "extended_director_cut", display: "Extended Directors Cut", re: regexp.MustCompile(`(?i)\bextended\s+directors?\s+cut\b`), tokens: []string{"extended", "director_cut"}},
	{key: "director_cut", display: "Director's Cut", re: regexp.MustCompile(`(?i)\bdirector'?s?\s+cut\b`), tokens: []string{"director_cut"}},
	{key: "editor_cut", display: "Editor's Cut", re: regexp.MustCompile(`(?i)\beditor'?s?\s+cut\b`), tokens: []string{"editor_cut"}},
	{key: "final_cut", display: "Final Cut", re: regexp.MustCompile(`(?i)\bfinal\s+cut\b`), tokens: []string{"final_cut"}},
	{key: "assembly_cut", display: "Assembly Cut", re: regexp.MustCompile(`(?i)\bassembly\s+cut\b`), tokens: []string{"assembly_cut"}},
	{key: "extended", display: "Extended", re: regexp.MustCompile(`(?i)\bextended(?:\s+(?:edition|cut))?\b`), tokens: []string{"extended"}},
	{key: "theatrical", display: "Theatrical", re: regexp.MustCompile(`(?i)\btheatrical(?:\s+release)?\b`), tokens: []string{"theatrical"}},
	{key: "unrated", display: "Unrated", re: regexp.MustCompile(`(?i)\bunrated\b`), tokens: []string{"unrated"}},
	{key: "uncut", display: "Uncut", re: regexp.MustCompile(`(?i)\buncut\b`), tokens: []string{"uncut"}},
	{key: "uncensored", display: "Uncensored", re: regexp.MustCompile(`(?i)\buncensored\b`), tokens: []string{"uncensored"}},
	{key: "imax_enhanced", display: "IMAX Enhanced", re: regexp.MustCompile(`(?i)\bimax\s+enhanced\b`), tokens: []string{"imax_enhanced"}},
	{key: "imax", display: "IMAX", re: regexp.MustCompile(`(?i)\bimax\b`), tokens: []string{"imax"}},
	{key: "open_matte", display: "Open Matte", re: regexp.MustCompile(`(?i)\bopen\s+matte\b`), tokens: []string{"open_matte"}},
	{key: "despecialized", display: "Despecialized", re: regexp.MustCompile(`(?i)\bdespeciali[sz]ed\b`), tokens: []string{"despecialized"}},
	{key: "fan_edit", display: "Fan Edit", re: regexp.MustCompile(`(?i)\bfan\s+edit\b`), tokens: []string{"fan_edit"}},
	{key: "special_edition", display: "Special Edition", re: regexp.MustCompile(`(?i)\bspecial\s+edition\b`), tokens: []string{"special_edition"}},
	{key: "collectors_edition", display: "Collector's Edition", re: regexp.MustCompile(`(?i)\bcollector'?s\s+edition\b`), tokens: []string{"collectors_edition"}},
	{key: "ultimate_edition", display: "Ultimate Edition", re: regexp.MustCompile(`(?i)\bultimate\s+edition\b`), tokens: []string{"ultimate_edition"}},
	{key: "remastered", display: "Remastered", re: regexp.MustCompile(`(?i)\bremastered\b`), tokens: []string{"remastered"}},
	{key: "restored", display: "Restored", re: regexp.MustCompile(`(?i)\brestored\b`), tokens: []string{"restored"}},
	{key: "workprint", display: "Workprint", re: regexp.MustCompile(`(?i)\bworkprint\b`), tokens: []string{"workprint"}},
	{key: "hybrid", display: "Hybrid", re: regexp.MustCompile(`(?i)\bhybrid\b`), tokens: []string{"hybrid"}},
	{key: "black_and_white", display: "Black and White", re: regexp.MustCompile(`(?i)\bblack\s+(?:and\s+)?white\b`), tokens: []string{"black_and_white"}},
	{key: "black_chrome", display: "Black Chrome", re: regexp.MustCompile(`(?i)\bblack\s+chrome\b`), tokens: []string{"black_chrome"}},
	{key: "noir", display: "Noir", re: regexp.MustCompile(`(?i)\bnoir\b`), tokens: []string{"noir"}},
	{key: "justice_is_gray", display: "Justice Is Gray", re: regexp.MustCompile(`(?i)\bjustice\s+is\s+gr(?:a|e)y\b`), tokens: []string{"justice_is_gray"}, comparisonSafeSuffix: true},
	{key: "anniversary_edition", display: "Anniversary Edition", re: regexp.MustCompile(`(?i)\b\d{1,3}(?:st|nd|rd|th)\s+anniversary\s+edition\b`), tokens: []string{"anniversary_edition"}},
}

var editionTokenOrder = []string{
	"theatrical",
	"unrated",
	"uncut",
	"uncensored",
	"extended",
	"director_cut",
	"editor_cut",
	"final_cut",
	"assembly_cut",
	"special_edition",
	"collectors_edition",
	"ultimate_edition",
	"anniversary_edition",
	"remastered",
	"restored",
	"open_matte",
	"imax",
	"imax_enhanced",
	"fan_edit",
	"despecialized",
	"workprint",
	"black_and_white",
	"black_chrome",
	"noir",
	"justice_is_gray",
	"hybrid",
}

// EditionDisplayLabel converts a canonical edition key into a user-facing label.
func EditionDisplayLabel(key string) string {
	normalized := strings.TrimSpace(strings.ToLower(key))
	if normalized == "" {
		return ""
	}
	for _, rule := range editionRules {
		if rule.key == normalized {
			return rule.display
		}
	}

	parts := strings.Fields(underscoreDashToSpace.Replace(normalized))
	for i, part := range parts {
		switch part {
		case "imax":
			parts[i] = "IMAX"
		default:
			parts[i] = strings.ToUpper(part[:1]) + part[1:]
		}
	}
	return strings.Join(parts, " ")
}

// ParseVariantHints parses names as display text (see fspath.Display), so an
// edition or part label gets the same key whether or not its name was stored
// in UTF-8. The hints hold no paths.
func ParseVariantHints(filePath string, libraryType string, libraryRoots ...string) *VariantHints {
	paths := newDisplayPaths(filePath, libraryRoots)
	if paths == nil {
		return parseVariantHints(filePath, libraryType, nil, libraryRoots...)
	}
	return parseVariantHints(paths.file, libraryType, nil, paths.roots...)
}

// parseVariantHints takes the tokens of the same path and arguments when the
// caller has them, and nil otherwise.
func parseVariantHints(filePath string, libraryType string, tokens *pathTokens, libraryRoots ...string) *VariantHints {
	cleanPath := filepath.ToSlash(fspath.Clean(filePath))
	if cleanPath == "" {
		return &VariantHints{}
	}

	hints := &VariantHints{}
	baseName := path.Base(cleanPath)
	baseNoExt := strings.TrimSuffix(baseName, path.Ext(baseName))

	if raw, key := parseEditionTag(baseNoExt); key != "" {
		hints.setEdition(raw, key, "plex_tag_file", 1.0)
	}

	// Only editions and episode ranges need the directory layout.
	checkEdition := hints.EditionKey == "" && mayHavePathEdition(cleanPath)
	checkRange := mayHaveEpisodeRange(baseNoExt)
	kind := normalizeLibraryType(libraryType)
	if checkEdition || checkRange {
		seriesLibrary := kind == seriesContentType
		if tokens == nil {
			libraryRoot := deepestContainingLibraryRoot(cleanPath, libraryRoots)
			tokens = &pathTokens{libraryRoot: libraryRoot, directories: directorySegmentsWithinRoot(cleanPath, libraryRoot)}
			if checkRange {
				allowNumericSeason := seriesLibrary && (libraryRoot == "" || len(tokens.directories) > 1)
				tokens.episode, tokens.hasEpisode = parseEpisodeToken(baseNoExt, tokens.directories, libraryRoot != "", allowNumericSeason, seriesLibrary)
			}
		}
		if checkEdition {
			parseVariantEdition(hints, cleanPath, baseNoExt, tokens.directories, seriesLibrary, tokens.libraryRoot != "")
		}
		if checkRange {
			if token := tokens.episode; tokens.hasEpisode && token.episodeEnd > token.episode {
				hints.PresentationKind = "multi_episode"
				hints.PresentationGroupKey = normalizePresentationGroup(baseNoExt, baseNoExt[token.start:token.end])
				hints.MultiEpisodeStart = token.episode
				hints.MultiEpisodeEnd = token.episodeEnd
				return hints
			}
		}
	}

	if !mayHavePresentationPart(baseNoExt) {
		return hints
	}
	if match := presentationPartRe.FindStringSubmatch(baseNoExt); match != nil {
		partIndex, _ := strconv.Atoi(match[2])
		// A declared movie or series library already fixes the context type.
		if kind == "" {
			kind = ResolvePathContext(cleanPath, libraryType, libraryRoots...).Type
		}
		hints.PresentationKind = "multipart_movie"
		if kind == seriesContentType {
			hints.PresentationKind = "split_episode"
		}
		hints.PresentationPartIndex = partIndex
		hints.PresentationGroupKey = normalizePresentationGroup(baseNoExt, strings.TrimSpace(match[0]))
	}

	return hints
}

func (hints *VariantHints) setEdition(raw, key, source string, confidence float64) {
	hints.EditionRaw = raw
	hints.EditionKey = key
	hints.EditionSource = source
	hints.EditionConfidence = &confidence
}

// Check the file and all possible edition folders at once. Removing a
// provider tag can join an edition word, as in "Remas{tmdb-1}tered".
// The literal check also admits non-ASCII letters that fold to ASCII.
func mayHavePathEdition(name string) bool {
	if mayHaveEditionTag(name) || editionLiterals.mayMatch(name) {
		return true
	}
	for i := 1; i < len(name); i++ {
		if strings.IndexByte("]})", name[i-1]) >= 0 && isASCIILetter(name[i]) {
			return true
		}
	}
	return false
}

func parseVariantEdition(hints *VariantHints, cleanPath, baseNoExt string, directories []string, seriesLibrary, rootRelative bool) {
	// Scope folder edition checks to directories below the containing library
	// root. When no containing root is known, check only the immediate parent
	// directory so ancestor mount paths cannot stamp editions onto items.
	var editionDirs []string
	if rootRelative {
		editionDirs = directories
	} else if parent := path.Dir(cleanPath); parent != "." && parent != "/" {
		editionDirs = []string{path.Base(parent)}
	}
	for i := len(editionDirs) - 1; i >= 0; i-- {
		if raw, key := parseEditionTag(editionDirs[i]); key != "" {
			hints.setEdition(raw, key, "plex_tag_folder", 1.0)
			return
		}
	}

	itemFolder, seasonFolder := editionItemFolder(baseNoExt, editionDirs, seriesLibrary, rootRelative)
	folderTitle, folderYear, _ := parseInferFolderTitleYear(itemFolder)
	if raw, key := parseEditionHeuristic(baseNoExt, folderTitle, folderYear); key != "" {
		hints.setEdition(raw, key, "heuristic_file", 0.7)
		return
	}
	// The movie stem only drops text from the name, so a comparison-safe
	// suffix needs its word in the name itself.
	if comparisonSafeLiterals.mayMatch(baseNoExt) {
		stem := parseInferMovieStem(baseNoExt, folderTitle, folderYear)
		if _, raw, key, ok := comparisonSafeEditionSuffix(stem.Title); ok {
			hints.setEdition(raw, key, "heuristic_file", 0.7)
			return
		}
	}
	// Limit folder heuristics to the item's own folders (a season folder, then
	// the movie or show folder) so grouping folders inside a library (such as
	// "Film Noir") do not label unrelated items.
	for _, folder := range []string{seasonFolder, itemFolder} {
		if folder == "" {
			continue
		}
		if raw, key := parseEditionHeuristic(folder, "", 0); key != "" {
			hints.setEdition(raw, key, "heuristic_folder", 0.7)
			return
		}
	}
}

// A range needs an earlier episode number and another number after one
// of the markers accepted by nextEpisodeInRange. Let parseEpisodeToken
// distinguish these from dates, season numbers and release details.
func mayHaveEpisodeRange(name string) bool {
	for i := 1; i < len(name); i++ {
		if isASCIIDigit(name[i]) && strings.IndexByte("sSeExX-", name[i-1]) >= 0 && hasASCIIDigit(name[:i-1]) {
			return true
		}
	}
	return false
}

// parseEditionTag returns the first {edition-...}, [edition-...], or
// (edition-...) tag in name that names an edition, skipping empty ones such
// as {edition- }.
func parseEditionTag(name string) (string, string) {
	if !mayHaveEditionTag(name) {
		return "", ""
	}
	for _, match := range editionTagRe.FindAllStringSubmatch(name, -1) {
		// Only the group for the matched bracket style is set.
		raw := strings.TrimSpace(match[1] + match[2] + match[3])
		key := normalizeEditionKey(raw)
		if key == "" {
			continue
		}
		// The edition rules already read well-known names in square brackets
		// and parentheses. Keep their keys, which saved preferences refer to.
		if match[1] == "" {
			if known, knownKey := parseEditionHeuristic(raw, "", 0); normalizeEditionKey(known) == normalizeEditionKey(collapseWhitespace(raw)) {
				key = knownKey
			}
		}
		return raw, key
	}
	return "", ""
}

// editionItemFolder returns the folder that names the item a file belongs to,
// the closest folder that is not a movie's disc or disc-image folder, and, in
// a series library, the season folder below the show folder. Folders above
// the item folder group items and name no edition.
func editionItemFolder(baseNoExt string, dirs []string, seriesLibrary, rootRelative bool) (item, season string) {
	for len(dirs) > 0 && movieStructuralDirRe.MatchString(strings.TrimSpace(dirs[len(dirs)-1])) {
		dirs = dirs[:len(dirs)-1]
	}
	if len(dirs) == 0 {
		return "", ""
	}
	if seriesLibrary {
		if _, ok, showDirectory := folderSeason(baseNoExt, dirs, rootRelative, true); ok {
			return showDirectory, dirs[len(dirs)-1]
		}
	}
	return dirs[len(dirs)-1], ""
}

func editionHeuristicSurface(surface string, folderTitle string, folderYear int) string {
	surface = stripVariantReleaseGroup(surface)
	if mayHaveEditionTag(surface) {
		surface = editionTagRe.ReplaceAllString(surface, " ")
	}
	if stem := parseInferMovieStem(surface, folderTitle, folderYear); stem.Title != "" && stem.Year != 0 {
		surface = stem.Remainder
	} else if loc, ok := matchTitleYear(surface, false); ok {
		surface = strings.TrimSpace(surface[loc.end:])
	} else {
		surface = trimFolderTitle(surface, folderTitle)
	}
	surface = variantQualityTokenRe.ReplaceAllString(surface, " ")
	return collapseWhitespace(dotUnderscoreDashToSpace.Replace(surface))
}

// trimFolderTitle drops the folder's title from the start of a yearless file
// name, so a title word ("Uncut Gems" in "Uncut Gems (2019) Remastered") is
// not read as the file's edition.
func trimFolderTitle(surface, folderTitle string) string {
	want := normalizeInferComparable(folderTitle)
	if want == "" {
		return surface
	}
	words := strings.Fields(dotUnderscoreDashToSpace.Replace(surface))
	for i := len(words); i > 0; i-- {
		if normalizeInferComparable(strings.Join(words[:i], " ")) == want {
			return strings.Join(words[i:], " ")
		}
	}
	return surface
}

func parseEditionHeuristic(surface string, folderTitle string, folderYear int) (string, string) {
	// editionHeuristicSurface only removes text, or replaces it with spaces,
	// after stripping provider tags, so it cannot form an edition word the
	// tag-free name lacks.
	surface = stripFolderTags(surface)
	if !editionLiterals.mayMatch(surface) {
		return "", ""
	}
	candidate := editionHeuristicSurface(surface, folderTitle, folderYear)
	if candidate == "" {
		return "", ""
	}
	lower := strings.ToLower(candidate)
	switch lower {
	case "holiday special", "christmas edition":
		return "", ""
	}
	var matches [][]int
	tokenSet := make(map[string]struct{})
	asciiCandidate := isASCIIText(candidate)
	for i, rule := range editionRules {
		if asciiCandidate && !strings.Contains(lower, editionRuleNeedles[i]) {
			continue
		}
		indices := rule.re.FindAllStringIndex(candidate, -1)
		if len(indices) == 0 {
			continue
		}
		matches = append(matches, indices...)
		for _, token := range rule.tokens {
			tokenSet[token] = struct{}{}
		}
	}
	if len(matches) == 0 {
		return "", ""
	}

	// Keep the longest label at a shared start. Overlapping rules still
	// contribute their tokens to the canonical key.
	slices.SortFunc(matches, func(a, b []int) int {
		if a[0] == b[0] {
			return b[1] - a[1]
		}
		return a[0] - b[0]
	})

	rawParts := make([]string, 0, len(matches))
	lastEnd := -1
	for _, match := range matches {
		if match[0] < lastEnd {
			continue
		}
		rawParts = append(rawParts, candidate[match[0]:match[1]])
		lastEnd = match[1]
	}

	orderedTokens := make([]string, 0, len(tokenSet))
	for _, token := range editionTokenOrder {
		if _, ok := tokenSet[token]; ok {
			orderedTokens = append(orderedTokens, token)
		}
	}
	if len(orderedTokens) == 0 {
		return "", ""
	}
	return collapseWhitespace(strings.Join(rawParts, " ")), strings.Join(orderedTokens, "_")
}

func comparisonSafeEditionSuffix(surface string) (prefix string, raw string, key string, ok bool) {
	if !comparisonSafeLiterals.mayMatch(surface) {
		return "", "", "", false
	}
	cleaned := collapseWhitespace(dotUnderscoreToSpace.Replace(strings.TrimSpace(surface)))
	if cleaned == "" {
		return "", "", "", false
	}

	bestPrefix := ""
	bestRaw := ""
	bestKey := ""
	bestStart := -1
	for _, rule := range editionRules {
		if !rule.comparisonSafeSuffix {
			continue
		}
		indices := rule.re.FindAllStringIndex(cleaned, -1)
		for _, idx := range indices {
			if idx[1] != len(cleaned) {
				continue
			}
			candidatePrefix := collapseWhitespace(strings.TrimSpace(cleaned[:idx[0]]))
			if candidatePrefix == "" {
				continue
			}
			if idx[0] > bestStart {
				bestStart = idx[0]
				bestPrefix = candidatePrefix
				bestRaw = collapseWhitespace(cleaned[idx[0]:idx[1]])
				bestKey = rule.key
			}
		}
	}
	if bestStart < 0 {
		return "", "", "", false
	}
	return bestPrefix, bestRaw, bestKey, true
}

func StripComparisonSafeEditionSuffix(surface string) string {
	if prefix, _, _, ok := comparisonSafeEditionSuffix(surface); ok {
		return prefix
	}
	return surface
}

func normalizeEditionKey(raw string) string {
	cleaned := strings.TrimSpace(strings.ToLower(raw))
	cleaned = editionKeyPunctuation.Replace(cleaned)
	cleaned = replaceSeparatorRuns(cleaned)
	cleaned = collapseRegexpSpace(cleaned)
	cleaned = strings.TrimSpace(cleaned)
	return strings.ReplaceAll(cleaned, " ", "_")
}

// EditionAliasFamily classifies a stored edition key without changing the
// scanner's interpretation of a file name. Matching is on the whole label.
func EditionAliasFamily(key string) string {
	switch normalizeEditionKey(editionApostrophes.Replace(key)) {
	case "theatrical", "theatrical_cut", "theatrical_edition", "theatrical_version", "theatrical_release":
		return "theatrical"
	case "extended", "extended_cut", "extended_edition", "extended_version":
		return "extended"
	case "unrated", "unrated_cut", "unrated_edition", "unrated_version":
		return "unrated"
	case "uncut", "uncut_edition", "uncut_version":
		return "uncut"
	case "uncensored", "uncensored_edition", "uncensored_version":
		return "uncensored"
	case "director_cut", "directors_cut":
		return "director_cut"
	case "editor_cut", "editors_cut":
		return "editor_cut"
	case "extended_director_cut", "extended_directors_cut":
		return "extended_director_cut"
	default:
		return ""
	}
}

func stripVariantReleaseGroup(surface string) string {
	if !strings.Contains(surface, "-") {
		return surface
	}
	match := variantReleaseGroupRe.FindStringSubmatchIndex(surface)
	if len(match) < 4 {
		return surface
	}
	return strings.TrimSpace(surface[:match[2]-1])
}

func inferEditionTokenKey(token string) string {
	switch strings.ToLower(strings.TrimSpace(token)) {
	case "theatrical", "release":
		return "theatrical"
	case "unrated":
		return "unrated"
	case "uncut":
		return "uncut"
	case "uncensored":
		return "uncensored"
	case "extended", "cut", "edition":
		return "extended"
	case "director", "directors":
		return "director_cut"
	case "editor", "editors":
		return "editor_cut"
	case "final":
		return "final_cut"
	case "assembly":
		return "assembly_cut"
	case "imax":
		return "imax"
	case "open", "matte":
		return "open_matte"
	case "special":
		return "special_edition"
	case "collector", "collectors":
		return "collectors_edition"
	case "ultimate":
		return "ultimate_edition"
	case "anniversary":
		return "anniversary_edition"
	case "fan":
		return "fan_edit"
	case "despecialized", "despecialised":
		return "despecialized"
	case "remastered":
		return "remastered"
	case "restored":
		return "restored"
	case "workprint":
		return "workprint"
	case "hybrid":
		return "hybrid"
	case "black", "white":
		return "black_and_white"
	case "chrome":
		return "black_chrome"
	case "noir":
		return "noir"
	default:
		return ""
	}
}

func normalizePresentationGroup(baseNoExt string, matched string) string {
	group := strings.Replace(baseNoExt, matched, " ", 1)
	group = dotUnderscoreDashToSpace.Replace(group)
	group = collapseRegexpSpace(group)
	return strings.TrimSpace(group)
}

var editionLiterals = indexLiterals(editionRuleNeedles)

var comparisonSafeLiterals = func() *literalIndex {
	var needles []string
	for i, rule := range editionRules {
		if rule.comparisonSafeSuffix {
			needles = append(needles, editionRuleNeedles[i])
		}
	}
	return indexLiterals(needles)
}()

// editionRuleNeedles holds, for each editionRules entry, a lowercase literal
// every match contains. A plain search for it proves absence only for ASCII
// text; literalIndex also allows for the non-ASCII runes that fold to ASCII.
var editionRuleNeedles = func() []string {
	needles := make([]string, len(editionRules))
	for i, rule := range editionRules {
		needles[i] = requiredLiteral(rule.re)
	}
	return needles
}()
