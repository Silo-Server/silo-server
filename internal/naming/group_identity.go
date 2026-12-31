package naming

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const ContentGroupKeyVersion = 1

type GroupIdentity struct {
	GroupKeyVersion    int
	ContentGroupKey    string
	ObservedRootPath   string
	BaseTitle          string
	BaseYear           int
	BaseType           string
	Confidence         string
	TmdbID             string
	ImdbID             string
	TvdbID             string
	State              string
	EvidenceJSON       []byte
	RepresentativePath string
	// Overridden marks that an operator identity override was applied to this
	// file (see ApplyIdentityOverride).
	Overridden bool
}

// InferGroupIdentity derives a logical content-group identity from a media
// file path plus the scanner's root assignment.
func InferGroupIdentity(filePath string, libraryType string, assignment RootAssignment) GroupIdentity {
	cleanFilePath := filepath.Clean(filePath)
	group := GroupIdentity{
		GroupKeyVersion:    ContentGroupKeyVersion,
		ObservedRootPath:   deriveObservedRootPath(cleanFilePath, assignment.RootPath),
		BaseType:           assignment.InferredType,
		Confidence:         "low",
		State:              "resolved",
		RepresentativePath: cleanFilePath,
	}

	if group.BaseType == "" {
		ctx := ResolvePathContext(cleanFilePath, libraryType, assignment.LibraryRootPath)
		group.BaseType = "movie"
		if ctx != nil && ctx.Type != "" {
			group.BaseType = ctx.Type
		}
	}

	// Explicit structured provider IDs (e.g. {tmdb-694938}) anchor the group's
	// identity regardless of how folder and file titles relate, so title
	// conflicts must not mark the group ambiguous. Renamed releases inside a
	// tagged folder ("Override (2021) {tmdb-694938}" containing "R.I.A.
	// (2021).mkv") are the common case.
	idAnchorRoot := group.ObservedRootPath
	if idAnchorRoot == assignment.LibraryRootPath {
		idAnchorRoot = ""
	}
	ids := groupProviderIDs(cleanFilePath, idAnchorRoot)
	idAnchored := ids != (FolderIDHints{})

	if group.BaseType == "series" {
		populateSeriesGroupIdentity(cleanFilePath, libraryType, assignment, idAnchored, &group)
	} else {
		populateMovieGroupIdentity(cleanFilePath, assignment, idAnchored, &group)
	}

	group.TmdbID, group.ImdbID, group.TvdbID = ids.TmdbID, ids.ImdbID, ids.TvdbID

	// Structured provider IDs anchor the group KEY, not just the identity.
	// Title+year keys merge distinct titles that normalize identically
	// ("Passenger (2026)" vs "The Passenger (2026)" — the article is stripped),
	// silently stacking two tagged movies as fake versions of one item. An
	// explicit tag is the strongest identity evidence there is, so files tagged
	// with the same provider ID always share a group and files tagged apart
	// never merge, regardless of how their titles compare.
	if anchored := anchoredGroupKey(group.GroupKeyVersion, group.BaseType, group.TmdbID, group.ImdbID, group.TvdbID); anchored != "" {
		group.ContentGroupKey = anchored
	}

	if group.ContentGroupKey == "" {
		group.ContentGroupKey = isolatedGroupKey(group.BaseType, group.ObservedRootPath, cleanFilePath)
	}
	group.BaseTitle = fspath.Display(group.BaseTitle)

	return group
}

// startsWithReleaseGroup reports whether fileTitle starts with the tag of the
// group that released the folder, as scene file names do (classicalhd-air.2023,
// uni-slateharbour.2016). The word before the dash can also belong to the title:
// Man (2002)/Spider-Man.2002 is a different movie. So one of these has to hold:
//   - The folder name ends in that group, or in the name a lower-case tag
//     shortens (sav for SAVASTANOS). The file is then the folder's own release,
//     however short its title is (odeon-tsh for The Slate Harbour).
//   - The rest is the folder's title of several words, in lower case and maybe
//     joined together.
//
// A season pack that a mixed library reads as a movie keeps its warning.
func startsWithReleaseGroup(fileTitle, folderTitle, folderName string) bool {
	tag, rest, found := strings.Cut(fileTitle, "-")
	if !found || tag == "" || strings.Contains(tag, " ") || seasonDirectoryTokenRe.MatchString(folderName) {
		return false
	}
	group := folderReleaseGroup(folderName)
	if strings.EqualFold(group, tag) {
		return true
	}
	if strings.ToLower(fileTitle) != fileTitle {
		return false
	}
	return shortensGroup(tag, strings.ToLower(group)) ||
		(strings.Contains(strings.TrimSpace(folderTitle), " ") && joinedTitle(rest) == joinedTitle(folderTitle))
}

// joinedTitle is title in lower case without anything between its letters and
// digits.
func joinedTitle(title string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, title)
}

// folderReleaseGroup returns the group after the last dash of a release folder's
// name, or nothing when that text isn't one word, as in Spider-Man (2002).
func folderReleaseGroup(folderName string) string {
	dash := strings.LastIndexByte(folderName, '-')
	if dash < 0 || strings.ContainsAny(folderName[dash+1:], " .()[]{}") {
		return ""
	}
	return folderName[dash+1:]
}

// shortensGroup reports whether tag keeps the first letter of group and some of
// the others in order: uni and universum, spy and spicy.
func shortensGroup(tag, group string) bool {
	if len(tag) < 2 || group == "" || tag[0] != group[0] {
		return false
	}
	for _, letter := range []byte(tag) {
		at := strings.IndexByte(group, letter)
		if at < 0 {
			return false
		}
		group = group[at+1:]
	}
	return true
}

// The evidence structs list their fields in the order PostgreSQL stores jsonb
// keys: shorter names first, then alphabetically. A rescan can then compare the
// evidence of an unchanged file with its stored row without parsing either.
type movieEvidence struct {
	Reasons         []string `json:"reasons"`
	StemYear        int      `json:"stem_year"`
	Confidence      string   `json:"confidence"`
	StemTitle       string   `json:"stem_title"`
	ParentYear      int      `json:"parent_year"`
	ParentTitle     string   `json:"parent_title"`
	ObservedRoot    string   `json:"observed_root"`
	ParentTrusted   bool     `json:"parent_trusted"`
	StemRemainder   string   `json:"stem_remainder"`
	HasEpisodeShape bool     `json:"has_episode_shape"`
}

type seriesEvidence struct {
	Year              int      `json:"year"`
	Title             string   `json:"title"`
	Reasons           []string `json:"reasons"`
	ObservedRoot      string   `json:"observed_root"`
	ObservedYear      int      `json:"observed_year"`
	ObservedTitle     string   `json:"observed_title"`
	ObservedTrusted   bool     `json:"observed_trusted"`
	HasSeasonStruct   bool     `json:"has_season_struct"`
	HasEpisodePattern bool     `json:"has_episode_pattern"`
}

// marshalEvidence leaves <, > and & as they are, as PostgreSQL does.
func marshalEvidence(evidence any) []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(evidence); err != nil {
		return nil
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

func populateMovieGroupIdentity(filePath string, assignment RootAssignment, idAnchored bool, group *GroupIdentity) {
	parentDir := filepath.Dir(filePath)
	parentTitle, parentYear, parentTrusted := parseInferFolderTitleYear(filepath.Base(group.ObservedRootPath))
	if group.ObservedRootPath == assignment.LibraryRootPath || filepath.Clean(group.ObservedRootPath) == filepath.Clean(filePath) {
		parentTitle, parentYear, parentTrusted = "", 0, false
	}
	parentTitle = StripComparisonSafeEditionSuffix(parentTitle)
	baseNoExt := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	stem := parseInferMovieStem(baseNoExt, parentTitle, parentYear)

	baseTitle := ""
	baseYear := 0
	confidence := "low"
	state := "resolved"
	reasons := []string{}

	if parentTrusted && parentTitle != "" {
		baseTitle = parentTitle
		baseYear = parentYear
		confidence = "high"
	}

	if stem.Title != "" {
		switch relation := classifyTitleRelation(parentTitle, stem.Title); {
		case parentTrusted && relation == titleRelationEquivalent:
			if stem.Year != 0 && baseYear == 0 {
				baseYear = stem.Year
			}
		case parentTrusted && relation == titleRelationSoft:
			reasons = append(reasons, "variant_suffix")
		case parentTrusted && relation == titleRelationHard:
			if idAnchored {
				reasons = append(reasons, "unrelated_title_resolved_by_provider_ids")
			} else if stem.Year == 0 {
				reasons = append(reasons, "undated_title_resolved_by_folder")
			} else if stem.Year == parentYear && startsWithReleaseGroup(stem.Title, parentTitle, filepath.Base(group.ObservedRootPath)) {
				reasons = append(reasons, "release_group_before_title")
			} else {
				state = "ambiguous"
				reasons = append(reasons, "unrelated_title")
			}
		default:
			if baseTitle == "" {
				baseTitle = StripComparisonSafeEditionSuffix(stem.Title)
				baseYear = stem.Year
				confidence = stem.Confidence
			}
		}
	}

	if baseTitle == "" {
		baseTitle = StripComparisonSafeEditionSuffix(assignment.Title)
		baseYear = assignment.Year
		if baseTitle != "" {
			confidence = "medium"
		}
	}
	if baseTitle == "" && parentTitle != "" {
		baseTitle = parentTitle
		baseYear = parentYear
	}

	if assignment.HasEpisodePattern && !assignment.HasSeasonStructure && !parentTrusted && !idAnchored {
		state = "ambiguous"
		reasons = append(reasons, "episode_pattern")
	}

	group.BaseTitle = baseTitle
	group.BaseYear = baseYear
	group.Confidence = normalizeIdentityConfidence(confidence)
	group.State = state
	group.ContentGroupKey = makeContentGroupKey("movie", baseTitle, baseYear, parentDir, filePath)
	group.EvidenceJSON = marshalEvidence(movieEvidence{
		Confidence:      group.Confidence,
		HasEpisodeShape: assignment.HasEpisodePattern,
		ObservedRoot:    group.ObservedRootPath,
		ParentTitle:     parentTitle,
		ParentTrusted:   parentTrusted,
		ParentYear:      parentYear,
		Reasons:         reasons,
		StemRemainder:   stem.Remainder,
		StemTitle:       stem.Title,
		StemYear:        stem.Year,
	})
}

func populateSeriesGroupIdentity(filePath string, libraryType string, assignment RootAssignment, idAnchored bool, group *GroupIdentity) {
	ctx := ResolvePathContext(filePath, libraryType, assignment.LibraryRootPath)
	title := assignment.Title
	year := assignment.Year
	state := "resolved"
	reasons := []string{}
	if ctx != nil {
		if ctx.Title != "" {
			title = ctx.Title
		}
		if ctx.Year != 0 {
			year = ctx.Year
		}
	}
	if title == "" && group.ObservedRootPath != assignment.LibraryRootPath {
		folderTitle, folderYear, _ := parseInferFolderTitleYear(filepath.Base(group.ObservedRootPath))
		title = folderTitle
		year = folderYear
	}
	observedTitle, observedYear, observedTrusted := parseInferFolderTitleYear(filepath.Base(group.ObservedRootPath))
	if filepath.Clean(group.ObservedRootPath) == filepath.Clean(filePath) || group.ObservedRootPath == assignment.LibraryRootPath {
		observedTitle, observedYear, observedTrusted = "", 0, false
	}
	if observedTrusted && observedTitle != "" && title != "" {
		switch classifyTitleRelation(observedTitle, title) {
		case titleRelationSoft:
			reasons = append(reasons, "series_alias")
		case titleRelationHard:
			if idAnchored {
				reasons = append(reasons, "series_title_conflict_resolved_by_provider_ids")
			} else {
				state = "ambiguous"
				reasons = append(reasons, "series_title_conflict")
			}
		}
		if year == 0 {
			year = observedYear
		}
	}
	if assignment.Title != "" && title != "" {
		switch classifyTitleRelation(assignment.Title, title) {
		case titleRelationSoft:
			reasons = append(reasons, "series_assignment_soft_conflict")
		case titleRelationHard:
			if idAnchored {
				reasons = append(reasons, "series_assignment_conflict_resolved_by_provider_ids")
			} else {
				state = "ambiguous"
				reasons = append(reasons, "series_assignment_conflict")
			}
		}
	}

	confidence := "low"
	if title != "" {
		confidence = "medium"
	}
	if ctx != nil && ctx.RootPath != "" && ctx.HasSeasonStructure {
		confidence = "high"
	}
	if assignment.HasEpisodePattern && (assignment.HasSeasonStructure || (ctx != nil && ctx.HasSeasonStructure)) && state != "ambiguous" {
		confidence = "high"
	}
	if title == "" && assignment.HasEpisodePattern && !idAnchored {
		state = "ambiguous"
		reasons = append(reasons, "series_identity_missing")
	}

	group.BaseTitle = title
	group.BaseYear = year
	group.Confidence = normalizeIdentityConfidence(confidence)
	group.State = state
	group.ContentGroupKey = makeContentGroupKey("series", title, year, group.ObservedRootPath, filePath)
	group.EvidenceJSON = marshalEvidence(seriesEvidence{
		HasEpisodePattern: assignment.HasEpisodePattern,
		HasSeasonStruct:   assignment.HasSeasonStructure,
		ObservedRoot:      group.ObservedRootPath,
		ObservedTitle:     observedTitle,
		ObservedTrusted:   observedTrusted,
		ObservedYear:      observedYear,
		Reasons:           reasons,
		Title:             title,
		Year:              year,
	})
}

// GroupProviderIDs returns the provider IDs a scan stores on the content group
// of the file at filePath under observedRootPath, so a later reader can tell
// whether a rescan would store different ones.
func GroupProviderIDs(filePath, observedRootPath, libraryRootPath string) FolderIDHints {
	anchorRoot := filepath.Clean(observedRootPath)
	if observedRootPath == "" || anchorRoot == filepath.Clean(libraryRootPath) {
		anchorRoot = ""
	}
	return groupProviderIDs(filepath.Clean(filePath), anchorRoot)
}

// groupProviderIDs supplies the same IDs for identity conflicts and matching.
// The anchor folder's IDs win, and the file name fills only providers the
// folder leaves out.
func groupProviderIDs(filePath, anchorRoot string) FolderIDHints {
	var ids FolderIDHints
	if folder := ParseFolderIDs(filepath.Base(anchorRoot)); folder != nil {
		ids = *folder
	}
	if file := ParseFolderIDs(strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))); file != nil {
		ids.fill(*file)
	}
	return ids
}

// fill takes from other the IDs of the providers ids leaves out.
func (ids *FolderIDHints) fill(other FolderIDHints) {
	if ids.TmdbID == "" {
		ids.TmdbID = other.TmdbID
	}
	if ids.ImdbID == "" {
		ids.ImdbID = other.ImdbID
	}
	if ids.TvdbID == "" {
		ids.TvdbID = other.TvdbID
	}
}

func deriveObservedRootPath(filePath, candidateRoot string) string {
	cleanFilePath := filepath.Clean(filePath)
	cleanRoot := filepath.Clean(candidateRoot)
	if cleanRoot != "" {
		if rel, err := filepath.Rel(cleanRoot, cleanFilePath); err == nil {
			if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return cleanRoot
			}
		}
	}
	return filepath.Dir(cleanFilePath)
}

func normalizeIdentityConfidence(value string) string {
	switch value {
	case "high", "medium":
		return value
	default:
		return "low"
	}
}

func makeContentGroupKey(contentType, title string, year int, observedRootPath, filePath string) string {
	comparable := normalizeGroupComparable(title)
	if comparable == "" {
		return isolatedGroupKey(contentType, observedRootPath, filePath)
	}
	return fmt.Sprintf("v%d|%s|%s|%04d", ContentGroupKeyVersion, contentType, comparable, year)
}

func isolatedGroupKey(contentType, observedRootPath, filePath string) string {
	seed := filepath.Clean(observedRootPath)
	if seed == "" {
		seed = filepath.Clean(filePath)
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(seed))
	return fmt.Sprintf("v%d|%s|isolated|%x", ContentGroupKeyVersion, contentType, hash.Sum64())
}

func normalizeGroupComparable(title string) string {
	tokens := normalizeInferTokens(StripComparisonSafeEditionSuffix(title))
	if len(tokens) == 0 {
		return ""
	}
	if len(tokens) >= 4 && looksLikeInitialism(tokens[0], tokens[1:]) {
		tokens = tokens[1:]
	}
	return strings.Join(tokens, " ")
}

func looksLikeInitialism(token string, rest []string) bool {
	if len(token) < 2 || len(rest) < 2 {
		return false
	}
	var initials strings.Builder
	for _, part := range rest {
		if part == "" {
			continue
		}
		initials.WriteByte(part[0])
	}
	return token == initials.String()
}

type titleRelation string

const (
	titleRelationEquivalent titleRelation = "equivalent"
	titleRelationSoft       titleRelation = "soft"
	titleRelationHard       titleRelation = "hard"
)

func classifyTitleRelation(left, right string) titleRelation {
	if left == right {
		return titleRelationEquivalent
	}
	a, b := normalizeGroupComparable(left), normalizeGroupComparable(right)
	if a == "" || b == "" || a == b {
		return titleRelationEquivalent
	}

	leftTokens, rightTokens := strings.Fields(a), strings.Fields(b)
	if variantSuffixOnly(leftTokens, rightTokens) || variantSuffixOnly(rightTokens, leftTokens) {
		return titleRelationSoft
	}
	return titleRelationHard
}

func variantSuffixOnly(shorter, longer []string) bool {
	if len(shorter) == 0 || len(longer) <= len(shorter) {
		return false
	}
	for i := range shorter {
		if shorter[i] != longer[i] {
			return false
		}
	}
	for _, token := range longer[len(shorter):] {
		if inferEditionTokenKey(token) != "" {
			continue
		}
		switch token {
		case "version", "rated", "r", "super", "sized", "aka":
			continue
		default:
			return false
		}
	}
	return true
}
