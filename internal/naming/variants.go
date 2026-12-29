package naming

import (
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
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
		return parseVariantHints(filePath, libraryType, libraryRoots...)
	}
	return parseVariantHints(paths.file, libraryType, paths.roots...)
}

func parseVariantHints(filePath string, libraryType string, libraryRoots ...string) *VariantHints {
	cleanPath := filepath.ToSlash(filepath.Clean(filePath))
	if cleanPath == "" {
		return &VariantHints{}
	}

	hints := &VariantHints{}
	baseName := path.Base(cleanPath)
	baseNoExt := strings.TrimSuffix(baseName, path.Ext(baseName))

	seriesLibrary := normalizeLibraryType(libraryType) == seriesContentType
	libraryRoot := deepestContainingLibraryRoot(cleanPath, libraryRoots)
	directories := directorySegmentsWithinRoot(cleanPath, libraryRoot)

	// Scope folder edition checks to directories below the containing library
	// root. When no containing root is known, check only the immediate parent
	// directory so ancestor mount paths cannot stamp editions onto items.
	var editionDirs []string
	if libraryRoot != "" {
		editionDirs = directories
	} else if parent := path.Dir(cleanPath); parent != "." && parent != "/" {
		editionDirs = []string{path.Base(parent)}
	}
	itemFolder, seasonFolder := editionItemFolder(baseNoExt, editionDirs, seriesLibrary, libraryRoot != "")

	if raw, key := parseEditionTag(baseNoExt); key != "" {
		hints.EditionRaw = raw
		hints.EditionKey = key
		hints.EditionSource = "plex_tag_file"
		hints.EditionConfidence = floatPtr(1.0)
	}
	if hints.EditionKey == "" {
		for i := len(editionDirs) - 1; i >= 0; i-- {
			if raw, key := parseEditionTag(editionDirs[i]); key != "" {
				hints.EditionRaw = raw
				hints.EditionKey = key
				hints.EditionSource = "plex_tag_folder"
				hints.EditionConfidence = floatPtr(1.0)
				break
			}
		}
	}
	var folderTitle string
	var folderYear int
	if hints.EditionKey == "" {
		folderTitle, folderYear, _ = parseInferFolderTitleYear(itemFolder)
		if raw, key := parseEditionHeuristic(baseNoExt, folderTitle, folderYear); key != "" {
			hints.EditionRaw = raw
			hints.EditionKey = key
			hints.EditionSource = "heuristic_file"
			hints.EditionConfidence = floatPtr(0.7)
		}
	}
	// The movie stem only drops text from the name, so a comparison-safe
	// suffix needs its word in the name itself.
	if hints.EditionKey == "" && mayHaveComparisonSafeSuffix(baseNoExt) {
		if stem := parseInferMovieStem(baseNoExt, folderTitle, folderYear); stem.Title != "" {
			if _, raw, key, ok := comparisonSafeEditionSuffix(stem.Title); ok {
				hints.EditionRaw = raw
				hints.EditionKey = key
				hints.EditionSource = "heuristic_file"
				hints.EditionConfidence = floatPtr(0.7)
			}
		}
	}
	// Limit folder heuristics to the item's own folders (a season folder, then
	// the movie or show folder) so grouping folders inside a library (such as
	// "Film Noir") do not label unrelated items.
	for _, folder := range []string{seasonFolder, itemFolder} {
		if hints.EditionKey != "" || folder == "" {
			continue
		}
		if raw, key := parseEditionHeuristic(folder, "", 0); key != "" {
			hints.EditionRaw = raw
			hints.EditionKey = key
			hints.EditionSource = "heuristic_folder"
			hints.EditionConfidence = floatPtr(0.7)
		}
	}

	allowNumericSeason := seriesLibrary && (libraryRoot == "" || len(directories) > 1)
	if token, ok := parseEpisodeToken(baseNoExt, directories, libraryRoot != "", allowNumericSeason, seriesLibrary); ok && token.episodeEnd > token.episode {
		hints.PresentationKind = "multi_episode"
		hints.PresentationGroupKey = normalizePresentationGroup(baseNoExt, baseNoExt[token.start:token.end])
		hints.MultiEpisodeStart = token.episode
		hints.MultiEpisodeEnd = token.episodeEnd
		return hints
	}

	if !mayHavePresentationPart(baseNoExt) {
		return hints
	}
	if match := presentationPartRe.FindStringSubmatch(" " + baseNoExt + " "); match != nil {
		partIndex, _ := strconv.Atoi(match[2])
		ctx := ResolvePathContext(cleanPath, libraryType, libraryRoots...)
		hints.PresentationKind = "multipart_movie"
		if ctx != nil && ctx.Type == "series" {
			hints.PresentationKind = "split_episode"
		}
		hints.PresentationPartIndex = partIndex
		hints.PresentationGroupKey = normalizePresentationGroup(baseNoExt, strings.TrimSpace(match[0]))
	}

	return hints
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

func editionHeuristicSurface(baseNoExt string, folderTitle string, folderYear int) string {
	surface := stripFolderTags(baseNoExt)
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
	if tagFree := stripFolderTags(surface); isASCIIText(tagFree) && !mayNameEdition(tagFree) {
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
	type match struct {
		start int
		end   int
		raw   string
		rule  editionRule
	}
	var matches []match
	tokenSet := make(map[string]struct{})
	asciiCandidate := isASCIIText(candidate)
	for i, rule := range editionRules {
		if asciiCandidate && !strings.Contains(lower, editionRuleNeedles[i]) {
			continue
		}
		indices := rule.re.FindAllStringIndex(candidate, -1)
		for _, idx := range indices {
			raw := collapseWhitespace(candidate[idx[0]:idx[1]])
			if raw == "" {
				continue
			}
			matches = append(matches, match{
				start: idx[0],
				end:   idx[1],
				raw:   raw,
				rule:  rule,
			})
			for _, token := range rule.tokens {
				tokenSet[token] = struct{}{}
			}
		}
	}
	if len(matches) == 0 {
		return "", ""
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].start == matches[j].start {
			return (matches[i].end - matches[i].start) > (matches[j].end - matches[j].start)
		}
		return matches[i].start < matches[j].start
	})

	rawParts := make([]string, 0, len(matches))
	lastEnd := -1
	for _, match := range matches {
		if match.start < lastEnd {
			continue
		}
		rawParts = append(rawParts, match.raw)
		lastEnd = match.end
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
	if !mayHaveComparisonSafeSuffix(surface) {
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

func floatPtr(value float64) *float64 {
	return &value
}

// mayNameEdition reports whether ASCII text contains any edition rule's needle.
func mayNameEdition(text string) bool {
	return containsAnyFoldASCII(text, editionNeedles)
}

// mayHaveComparisonSafeSuffix reports whether text can hold a
// comparison-safe edition suffix: non-ASCII text, or ASCII text containing
// the needle of a rule that allows one.
func mayHaveComparisonSafeSuffix(text string) bool {
	return !isASCIIText(text) || containsAnyFoldASCII(text, comparisonSafeNeedles)
}

var comparisonSafeNeedles = func() []string {
	var needles []string
	for i, rule := range editionRules {
		if needle := editionRuleNeedles[i]; rule.comparisonSafeSuffix && !slices.Contains(needles, needle) {
			needles = append(needles, needle)
		}
	}
	return needles
}()

// editionRuleNeedles holds, for each editionRules entry, a lowercase literal
// every match contains. It proves absence only for ASCII text (see
// fastmatch.go).
var editionRuleNeedles = func() []string {
	needles := make([]string, len(editionRules))
	for i, rule := range editionRules {
		needles[i] = requiredLiteral(rule.re)
	}
	return needles
}()

// editionNeedles lists each distinct editionRules needle once.
var editionNeedles = func() []string {
	needles := make([]string, 0, len(editionRules))
	for i := range editionRules {
		if needle := editionRuleNeedles[i]; !slices.Contains(needles, needle) {
			needles = append(needles, needle)
		}
	}
	return needles
}()
