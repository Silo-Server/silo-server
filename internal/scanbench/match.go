package scanbench

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/naming"
)

//go:embed testdata/match_corpus.json
var defaultMatchCorpusJSON []byte

// MatchCorpus is a deterministic suite of filename-parsing and candidate-matching
// cases that runs completely offline against production naming and metadata logic.
type MatchCorpus struct {
	Name    string      `json:"name"`
	Version int         `json:"version"`
	Cases   []MatchCase `json:"cases"`
}

// CorpusSearchResult is the JSON-serializable representation of a provider
// search hit in a MatchCorpus.
type CorpusSearchResult struct {
	Name             string                `json:"name"`
	OriginalTitle    string                `json:"original_title,omitempty"`
	TitleAliases     []metadata.TitleAlias `json:"title_aliases,omitempty"`
	TitleLanguage    string                `json:"title_language,omitempty"`
	TitleIsFallback  bool                  `json:"title_is_fallback,omitempty"`
	OriginalLanguage string                `json:"original_language,omitempty"`
	Year             int                   `json:"year"`
	ProviderIDs      map[string]string     `json:"provider_ids,omitempty"`
	ImageURL         string                `json:"image_url,omitempty"`
	Overview         string                `json:"overview,omitempty"`
	Provider         string                `json:"provider"`
	Runtime          int                   `json:"runtime,omitempty"`
}

// corpusSearchResults converts a case's results in order.
func corpusSearchResults(results []CorpusSearchResult) []metadata.SearchResult {
	out := make([]metadata.SearchResult, len(results))
	for i, r := range results {
		out[i] = r.toMetadata()
	}
	return out
}

func (r CorpusSearchResult) toMetadata() metadata.SearchResult {
	return metadata.SearchResult{
		Name:             r.Name,
		OriginalTitle:    r.OriginalTitle,
		TitleAliases:     r.TitleAliases,
		TitleLanguage:    r.TitleLanguage,
		TitleIsFallback:  r.TitleIsFallback,
		OriginalLanguage: r.OriginalLanguage,
		Year:             r.Year,
		ProviderIDs:      r.ProviderIDs,
		ImageURL:         r.ImageURL,
		Overview:         r.Overview,
		Provider:         r.Provider,
	}
}

// MatchCase describes one file path, simulated/recorded provider search results,
// and the expected parsing and automatic-matching outcome.
type MatchCase struct {
	ID               string               `json:"id"`
	Category         string               `json:"category"`
	LibraryType      string               `json:"library_type"`
	LibraryRoot      string               `json:"library_root"`
	FilePath         string               `json:"file_path"`
	DurationSeconds  int64                `json:"duration_seconds,omitempty"`
	Language         string               `json:"language,omitempty"`
	ProviderPriority []string             `json:"provider_priority,omitempty"`
	SearchResults    []CorpusSearchResult `json:"search_results"`
	ExpectParse      *ParseExpectation    `json:"expect_parse,omitempty"`
	ExpectMatch      MatchExpectation     `json:"expect_match"`
}

// ParseExpectation checks the fields extracted by internal/naming before search.
type ParseExpectation struct {
	Type            string `json:"type,omitempty"`
	Title           string `json:"title,omitempty"`
	Year            *int   `json:"year,omitempty"`
	Season          *int   `json:"season,omitempty"`
	Episode         *int   `json:"episode,omitempty"`
	MultiEpisodeEnd *int   `json:"multi_episode_end,omitempty"`
	AirDate         string `json:"air_date,omitempty"`
	EditionKey      string `json:"edition_key,omitempty"`
	PartIndex       *int   `json:"part_index,omitempty"`
	TmdbID          string `json:"tmdb_id,omitempty"`
	TvdbID          string `json:"tvdb_id,omitempty"`
	ImdbID          string `json:"imdb_id,omitempty"`
}

// MatchExpectation states whether automatic selection should match a specific
// provider identity or decline.
type MatchExpectation struct {
	Outcome   string                  `json:"outcome"` // "matched" or "unmatched"
	Provider  string                  `json:"provider,omitempty"`
	ID        string                  `json:"id,omitempty"`
	Rejection metadata.MatchRejection `json:"rejection,omitempty"`
}

// MatchCandidateSummary captures a scored candidate for miss diagnostics.
type MatchCandidateSummary struct {
	Title       string            `json:"title"`
	Year        int               `json:"year"`
	Score       float64           `json:"score"`
	DetailScore int               `json:"detail_score"`
	ProviderIDs map[string]string `json:"provider_ids,omitempty"`
	Reasons     []string          `json:"reasons,omitempty"`
}

// MatchMiss records one case whose parsed hints or match decision disagreed
// with its expectation.
type MatchMiss struct {
	ID          string                  `json:"id"`
	Category    string                  `json:"category"`
	Kind        string                  `json:"kind"` // parse_error, wrong_match, unmatched, false_positive, wrong_rejection
	Detail      string                  `json:"detail"`
	ParsedTitle string                  `json:"parsed_title,omitempty"`
	ParsedYear  int                     `json:"parsed_year,omitempty"`
	Rejection   string                  `json:"rejection,omitempty"`
	TopTwo      []MatchCandidateSummary `json:"top_two,omitempty"`
}

// CategoryAccuracy breaks accuracy down for one corpus category.
type CategoryAccuracy struct {
	Category       string  `json:"category"`
	Total          int     `json:"total"`
	ParsePassed    int     `json:"parse_passed"`
	PositiveCases  int     `json:"positive_cases"`
	Correct        int     `json:"correct"`
	Wrong          int     `json:"wrong"`
	Unmatched      int     `json:"unmatched"`
	NegativeCases  int     `json:"negative_cases"`
	TrueNegatives  int     `json:"true_negatives"`
	FalsePositives int     `json:"false_positives"`
	AccuracyPct    float64 `json:"accuracy_pct"`
}

// MatchReport summarizes accuracy and speed across a MatchCorpus.
type MatchReport struct {
	CorpusName         string             `json:"corpus_name"`
	CorpusVersion      int                `json:"corpus_version"`
	CorpusSHA256       string             `json:"corpus_sha256"`
	Iterations         int                `json:"iterations"`
	TotalCases         int                `json:"total_cases"`
	RuntimeUnavailable int                `json:"runtime_unavailable,omitempty"`
	ParsePassed        int                `json:"parse_passed"`
	ParseFailed        int                `json:"parse_failed"`
	PositiveCases      int                `json:"positive_cases"`
	Correct            int                `json:"correct"`
	Wrong              int                `json:"wrong"`
	Unmatched          int                `json:"unmatched"`
	NegativeCases      int                `json:"negative_cases"`
	TrueNegatives      int                `json:"true_negatives"`
	FalsePositives     int                `json:"false_positives"`
	Precision          float64            `json:"precision"`
	Recall             float64            `json:"recall"`
	F1                 float64            `json:"f1"`
	OverallPassPct     float64            `json:"overall_pass_pct"`
	ElapsedMS          float64            `json:"elapsed_ms"`
	NSPerCase          float64            `json:"ns_per_case"`
	CasesPerSec        float64            `json:"cases_per_sec"`
	ByRejection        map[string]int     `json:"by_rejection,omitempty"`
	ByCategory         []CategoryAccuracy `json:"by_category"`
	Misses             []MatchMiss        `json:"misses,omitempty"`
}

// LoadDefaultMatchCorpus parses the embedded curated corpus.
func LoadDefaultMatchCorpus() (*MatchCorpus, error) {
	return parseMatchCorpus(defaultMatchCorpusJSON, "embedded:match_corpus.json")
}

// LoadMatchCorpus loads a corpus JSON file from path (or the embedded default
// when path is empty).
func LoadMatchCorpus(path string) (*MatchCorpus, error) {
	if strings.TrimSpace(path) == "" {
		return LoadDefaultMatchCorpus()
	}
	data, err := os.ReadFile(path) //nolint:gosec // CLI corpus path supplied by operator.
	if err != nil {
		return nil, fmt.Errorf("read match corpus %s: %w", path, err)
	}
	return parseMatchCorpus(data, path)
}

func parseMatchCorpus(data []byte, source string) (*MatchCorpus, error) {
	var corpus MatchCorpus
	if err := json.Unmarshal(data, &corpus); err != nil {
		return nil, fmt.Errorf("parse match corpus %s: %w", source, err)
	}
	if len(corpus.Cases) == 0 {
		return nil, fmt.Errorf("match corpus %s has no cases", source)
	}
	return &corpus, nil
}

// EvaluateMatchCase runs production naming extraction, candidate normalization,
// and automatic match selection for one case.
func EvaluateMatchCase(mc MatchCase) (
	pathCtx *naming.PathContext,
	variants *naming.VariantHints,
	ids naming.FolderIDHints,
	winner *metadata.MatchCandidate,
	matched bool,
	rejection metadata.MatchRejection,
	scored []metadata.MatchCandidate,
) {
	roots := []string{}
	if strings.TrimSpace(mc.LibraryRoot) != "" {
		roots = append(roots, mc.LibraryRoot)
	}
	pathCtx = naming.ResolvePathContext(mc.FilePath, mc.LibraryType, roots...)
	variants = naming.ParseVariantHints(mc.FilePath, mc.LibraryType, roots...)
	observedRoot := pathCtx.RootPath
	if observedRoot == "" {
		observedRoot = filepath.Dir(mc.FilePath)
	}
	ids = naming.GroupProviderIDs(mc.FilePath, observedRoot, mc.LibraryRoot)
	if ids.TmdbID == "" && ids.TvdbID == "" && ids.ImdbID == "" {
		if parsed := naming.ParseFolderIDs(filepath.Base(observedRoot)); parsed != nil {
			ids = *parsed
		}
	}

	hints := &metadata.MatchHints{
		Title:  pathCtx.Title,
		Year:   pathCtx.Year,
		Type:   pathCtx.Type,
		TmdbID: ids.TmdbID,
		TvdbID: ids.TvdbID,
		ImdbID: ids.ImdbID,
	}
	candidates := metadata.NormalizeCandidatesForLanguage(corpusSearchResults(mc.SearchResults), pathCtx.Type, mc.Language)
	winner, matched, rejection, scored = metadata.EvaluateInitialMatch(hints, candidates, mc.ProviderPriority)
	literal := winner != nil && slices.Contains(winner.MatchReasons, "literal_title_tie_break")
	validator, supported := any(hints).(movieRuntimeEvaluator)
	if supported && mc.DurationSeconds > 0 && (rejection == metadata.MatchRejectionAmbiguous || literal) {
		var errs []error
		winner, errs = validator.EvaluateMovieRuntime(context.Background(), candidates, corpusRuntimeProviders(mc.SearchResults), mc.Language, mc.DurationSeconds)
		matched = winner != nil && len(errs) == 0
		rejection = metadata.MatchRejectionAmbiguous
		if matched {
			rejection = ""
		}
	}
	return pathCtx, variants, ids, winner, matched, rejection, scored
}

// The same harness also runs against revisions before the movie runtime
// validator was introduced. Report that limitation instead of simulating it.
type movieRuntimeEvaluator interface {
	EvaluateMovieRuntime(context.Context, []metadata.MatchCandidate, []metadata.Provider, string, int64) (*metadata.MatchCandidate, []error)
}

type corpusProvider struct {
	slug string
	byID map[string]*metadata.MetadataResult
}

func (p *corpusProvider) Slug() string       { return p.slug }
func (p *corpusProvider) Name() string       { return p.slug }
func (p *corpusProvider) ForTypes() []string { return []string{kindMovie} }

func (p *corpusProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	return p.byID[req.ProviderIDs[p.slug]], nil
}

func corpusRuntimeProviders(results []CorpusSearchResult) []metadata.Provider {
	byProvider := make(map[string]*corpusProvider)
	var providers []metadata.Provider
	for _, r := range results {
		id := r.ProviderIDs[r.Provider]
		if r.Provider == "" || id == "" {
			continue
		}
		p := byProvider[r.Provider]
		if p == nil {
			p = &corpusProvider{slug: r.Provider, byID: make(map[string]*metadata.MetadataResult)}
			providers = append(providers, p)
			byProvider[r.Provider] = p
		}
		p.byID[id] = &metadata.MetadataResult{HasMetadata: true, Title: r.Name, Year: r.Year, Runtime: r.Runtime, ProviderIDs: r.ProviderIDs}
	}
	return providers
}

// RunMatchSuite evaluates every case in corpus (measuring speed across
// iterations >= 1) and returns accuracy and timing metrics.
func RunMatchSuite(corpus *MatchCorpus, iterations int) (*MatchReport, error) {
	if corpus == nil || len(corpus.Cases) == 0 {
		return nil, errors.New("match corpus is empty")
	}
	if iterations < 1 {
		iterations = 1
	}

	// Hash the parsed cases before timing. JSON sorts provider ID map keys
	// while preserving case order, provider priority and search result order.
	digest := sha256.New()
	if err := json.NewEncoder(digest).Encode(corpus.Cases); err != nil {
		return nil, fmt.Errorf("encode match corpus for comparison: %w", err)
	}
	report := &MatchReport{
		CorpusSHA256:  hex.EncodeToString(digest.Sum(nil)),
		CorpusName:    corpus.Name,
		CorpusVersion: corpus.Version,
		Iterations:    iterations,
		TotalCases:    len(corpus.Cases),
		ByRejection:   make(map[string]int),
	}

	catMap := make(map[string]*CategoryAccuracy)
	catOrder := make([]string, 0)
	categoryFor := func(name string) *CategoryAccuracy {
		if name == "" {
			name = "uncategorized"
		}
		if existing, ok := catMap[name]; ok {
			return existing
		}
		entry := &CategoryAccuracy{Category: name}
		catMap[name] = entry
		catOrder = append(catOrder, name)
		return entry
	}

	passed := 0
	_, supportsRuntime := any(&metadata.MatchHints{}).(movieRuntimeEvaluator)
	for _, mc := range corpus.Cases {
		if !supportsRuntime && mc.DurationSeconds > 0 {
			report.RuntimeUnavailable++
		}
		if scoreMatchCase(mc, report, categoryFor(mc.Category)) {
			passed++
		}
	}
	report.OverallPassPct = 100 * float64(passed) / float64(report.TotalCases)

	start := time.Now()
	for range iterations {
		for _, mc := range corpus.Cases {
			_, _, _, _, _, _, _ = EvaluateMatchCase(mc)
		}
	}
	finalizeMatchReport(report, catMap, catOrder, time.Since(start), iterations, len(corpus.Cases))
	return report, nil
}

func scoreMatchCase(mc MatchCase, report *MatchReport, cat *CategoryAccuracy) bool {
	cat.Total++
	pathCtx, variants, ids, winner, matched, rejection, scored := EvaluateMatchCase(mc)
	parseErrs := checkParseExpectation(mc.ExpectParse, pathCtx, variants, ids)
	parsePassed := len(parseErrs) == 0
	if parsePassed {
		report.ParsePassed++
		cat.ParsePassed++
	} else {
		report.ParseFailed++
		report.Misses = append(report.Misses, MatchMiss{
			ID:          mc.ID,
			Category:    mc.Category,
			Kind:        "parse_error",
			Detail:      strings.Join(parseErrs, "; "),
			ParsedTitle: pathCtx.Title,
			ParsedYear:  pathCtx.Year,
		})
	}

	rejLabel := resolveRejectionLabel(matched, rejection, len(mc.SearchResults))
	if !matched {
		report.ByRejection[rejLabel]++
	}

	if strings.EqualFold(mc.ExpectMatch.Outcome, "unmatched") {
		return scoreNegativeCase(mc, pathCtx, winner, matched, rejLabel, scored, report, cat) && parsePassed
	}
	return scorePositiveCase(mc, pathCtx, winner, matched, rejLabel, scored, report, cat) && parsePassed
}

func resolveRejectionLabel(matched bool, rejection metadata.MatchRejection, numResults int) string {
	if matched {
		return ""
	}
	if rejection != "" {
		return string(rejection)
	}
	if numResults == 0 {
		return "no_candidates"
	}
	return "unmatched"
}

func scoreNegativeCase(
	mc MatchCase,
	pathCtx *naming.PathContext,
	winner *metadata.MatchCandidate,
	matched bool,
	rejLabel string,
	scored []metadata.MatchCandidate,
	report *MatchReport,
	cat *CategoryAccuracy,
) bool {
	report.NegativeCases++
	cat.NegativeCases++
	if matched {
		report.FalsePositives++
		cat.FalsePositives++
		report.Misses = append(report.Misses, MatchMiss{
			ID:          mc.ID,
			Category:    mc.Category,
			Kind:        "false_positive",
			Detail:      fmt.Sprintf("unexpectedly matched %q (%d) ids=%v", winner.Title, winner.Year, winner.ProviderIDs),
			ParsedTitle: pathCtx.Title,
			ParsedYear:  pathCtx.Year,
			TopTwo:      topTwoSummaries(scored),
		})
		return false
	}
	if mc.ExpectMatch.Rejection != "" && string(mc.ExpectMatch.Rejection) != rejLabel {
		report.Misses = append(report.Misses, MatchMiss{
			ID:          mc.ID,
			Category:    mc.Category,
			Kind:        "wrong_rejection",
			Detail:      fmt.Sprintf("rejected with %q, want %q", rejLabel, mc.ExpectMatch.Rejection),
			ParsedTitle: pathCtx.Title,
			ParsedYear:  pathCtx.Year,
			Rejection:   rejLabel,
			TopTwo:      topTwoSummaries(scored),
		})
		return false
	}
	report.TrueNegatives++
	cat.TrueNegatives++
	return true
}

func scorePositiveCase(
	mc MatchCase,
	pathCtx *naming.PathContext,
	winner *metadata.MatchCandidate,
	matched bool,
	rejLabel string,
	scored []metadata.MatchCandidate,
	report *MatchReport,
	cat *CategoryAccuracy,
) bool {
	report.PositiveCases++
	cat.PositiveCases++
	if !matched {
		report.Unmatched++
		cat.Unmatched++
		report.Misses = append(report.Misses, MatchMiss{
			ID:          mc.ID,
			Category:    mc.Category,
			Kind:        "unmatched",
			Detail:      fmt.Sprintf("expected %s:%s, left unmatched (%s)", mc.ExpectMatch.Provider, mc.ExpectMatch.ID, rejLabel),
			ParsedTitle: pathCtx.Title,
			ParsedYear:  pathCtx.Year,
			Rejection:   rejLabel,
			TopTwo:      topTwoSummaries(scored),
		})
		return false
	}
	gotID := ""
	if winner != nil {
		gotID = winner.ProviderIDs[strings.ToLower(mc.ExpectMatch.Provider)]
	}
	if gotID == mc.ExpectMatch.ID && gotID != "" {
		report.Correct++
		cat.Correct++
		return true
	}
	report.Wrong++
	cat.Wrong++
	report.Misses = append(report.Misses, MatchMiss{
		ID:          mc.ID,
		Category:    mc.Category,
		Kind:        "wrong_match",
		Detail:      fmt.Sprintf("got %s:%q (ids=%v, title=%q), want %s:%s", mc.ExpectMatch.Provider, gotID, winner.ProviderIDs, winner.Title, mc.ExpectMatch.Provider, mc.ExpectMatch.ID),
		ParsedTitle: pathCtx.Title,
		ParsedYear:  pathCtx.Year,
		TopTwo:      topTwoSummaries(scored),
	})
	return false
}

func finalizeMatchReport(
	report *MatchReport,
	catMap map[string]*CategoryAccuracy,
	catOrder []string,
	elapsed time.Duration,
	iterations, caseCount int,
) {
	totalEvals := float64(iterations * caseCount)
	report.ElapsedMS = float64(elapsed.Nanoseconds()) / 1e6
	report.NSPerCase = float64(elapsed.Nanoseconds()) / totalEvals
	if elapsed > 0 {
		report.CasesPerSec = totalEvals / elapsed.Seconds()
	}

	predictedPositive := report.Correct + report.Wrong + report.FalsePositives
	if predictedPositive > 0 {
		report.Precision = float64(report.Correct) / float64(predictedPositive)
	}
	if report.PositiveCases > 0 {
		report.Recall = float64(report.Correct) / float64(report.PositiveCases)
	}
	if report.Precision+report.Recall > 0 {
		report.F1 = 2 * report.Precision * report.Recall / (report.Precision + report.Recall)
	}
	slices.Sort(catOrder)
	report.ByCategory = make([]CategoryAccuracy, 0, len(catOrder))
	for _, name := range catOrder {
		entry := catMap[name]
		if entry.Total > 0 {
			entry.AccuracyPct = 100 * float64(entry.Correct+entry.TrueNegatives) / float64(entry.Total)
		}
		report.ByCategory = append(report.ByCategory, *entry)
	}
}

func checkParseExpectation(want *ParseExpectation, got *naming.PathContext, variants *naming.VariantHints, ids naming.FolderIDHints) []string {
	if want == nil {
		return nil
	}
	var errs []string
	checkStr := func(field, gotVal, wantVal string, fold bool) {
		if wantVal == "" {
			return
		}
		eq := gotVal == wantVal
		if fold {
			eq = strings.EqualFold(gotVal, wantVal)
		}
		if !eq {
			errs = append(errs, fmt.Sprintf("%s=%q want %q", field, gotVal, wantVal))
		}
	}
	checkInt := func(field string, gotVal int, wantVal *int) {
		if wantVal != nil && gotVal != *wantVal {
			errs = append(errs, fmt.Sprintf("%s=%d want %d", field, gotVal, *wantVal))
		}
	}

	checkStr("type", got.Type, want.Type, false)
	checkStr("title", got.Title, want.Title, true)
	checkInt("year", got.Year, want.Year)
	checkInt("season", got.SeasonNum, want.Season)
	checkInt("episode", got.EpisodeNum, want.Episode)
	checkStr("air_date", got.AirDate, want.AirDate, false)

	var gotMultiEnd, gotPart int
	var gotEdition string
	if variants != nil {
		gotMultiEnd = variants.MultiEpisodeEnd
		gotEdition = variants.EditionKey
		gotPart = variants.PresentationPartIndex
	}
	checkInt("multi_episode_end", gotMultiEnd, want.MultiEpisodeEnd)
	checkStr("edition_key", gotEdition, want.EditionKey, false)
	checkInt("part_index", gotPart, want.PartIndex)
	checkStr("tmdb_id", ids.TmdbID, want.TmdbID, false)
	checkStr("tvdb_id", ids.TvdbID, want.TvdbID, false)
	checkStr("imdb_id", ids.ImdbID, want.ImdbID, false)
	return errs
}

func topTwoSummaries(scored []metadata.MatchCandidate) []MatchCandidateSummary {
	limit := min(2, len(scored))
	out := make([]MatchCandidateSummary, 0, limit)
	for i := range limit {
		c := scored[i]
		out = append(out, MatchCandidateSummary{
			Title:       c.Title,
			Year:        c.Year,
			Score:       c.MatchScore,
			DetailScore: c.DetailScore,
			ProviderIDs: c.ProviderIDs,
			Reasons:     c.MatchReasons,
		})
	}
	return out
}

// FormatMatchSummary renders a concise terminal table for a MatchReport.
func FormatMatchSummary(r *MatchReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Match Corpus: %s (v%d, %d cases, %d timing iters)\n", r.CorpusName, r.CorpusVersion, r.TotalCases, r.Iterations)
	fmt.Fprintf(&b, "  Parse:    %d/%d passed (%d failed)\n", r.ParsePassed, r.TotalCases, r.ParseFailed)
	fmt.Fprintf(&b, "  Positive: %d/%d correct, %d wrong, %d unmatched (Precision %.2f%%, Recall %.2f%%, F1 %.2f%%)\n",
		r.Correct, r.PositiveCases, r.Wrong, r.Unmatched, r.Precision*100, r.Recall*100, r.F1*100)
	fmt.Fprintf(&b, "  Negative: %d/%d true negatives, %d false positives\n", r.TrueNegatives, r.NegativeCases, r.FalsePositives)
	fmt.Fprintf(&b, "  Overall:  %.2f%% pass | Speed: %.1f us/case (%.0f cases/s)\n", r.OverallPassPct, r.NSPerCase/1000.0, r.CasesPerSec)
	if r.RuntimeUnavailable > 0 {
		fmt.Fprintf(&b, "  Runtime validation unavailable in this build. %d cases with durations used initial selection only.\n", r.RuntimeUnavailable)
	}
	if len(r.ByRejection) > 0 {
		keys := make([]string, 0, len(r.ByRejection))
		for k := range r.ByRejection {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, r.ByRejection[k]))
		}
		fmt.Fprintf(&b, "  Rejections: %s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintf(&b, "\n  %-22s %5s %7s %7s %7s %7s %8s\n", "Category", "Total", "Parse", "Right", "Wrong", "Unmatch", "Match%")
	for _, c := range r.ByCategory {
		fmt.Fprintf(&b, "  %-22s %5d %4d/%-2d %7d %7d %7d %7.1f%%\n",
			c.Category, c.Total, c.ParsePassed, c.Total, c.Correct+c.TrueNegatives, c.Wrong+c.FalsePositives, c.Unmatched, c.AccuracyPct)
	}
	if len(r.Misses) > 0 {
		fmt.Fprintf(&b, "\n  Misses (%d):\n", len(r.Misses))
		for _, m := range r.Misses {
			fmt.Fprintf(&b, "    - [%s] %s (%s): %s\n", m.Kind, m.ID, m.Category, m.Detail)
		}
	}
	return b.String()
}
