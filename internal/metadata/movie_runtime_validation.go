package metadata

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A multipart file's duration covers only one part of the movie.
func movieFileDuration(file *models.MediaFile) int64 {
	if file == nil || file.PresentationKind == "multipart_movie" {
		return 0
	}
	return int64(file.Duration)
}

const (
	// Movie runtime tie-breaking checks only a small ambiguous tie group so
	// worst-case provider fan-out stays tightly bounded.
	maxMovieRuntimeValidationCandidates = 4
	movieRuntimeValidationTimeout       = 10 * time.Second
	minMovieRuntimeValidationSeconds    = 5 * 60
)

type movieRuntimeCandidateValidation struct {
	fits     bool
	ruledOut bool
	errs     []error
}

// EvaluateMovieRuntime evaluates a recorded duration without mutating the
// original search hints. An offline replay supplies the same provider
// responses that the service gets during a scan.
func (hints MatchHints) EvaluateMovieRuntime(ctx context.Context, candidates []MatchCandidate, providers []Provider, language string, durationSeconds int64) (*MatchCandidate, []error) {
	hints.DurationSeconds = durationSeconds
	return ValidateMovieMatchByRuntime(ctx, &hints, candidates, providers, language)
}

// ValidateMovieMatchByRuntime uses the probed duration of the local video file
// to settle an otherwise ambiguous exact-title movie tie. It is strictly
// positive-only and conservative: every contender in the top tie group is
// fetched from each eligible provider. A candidate wins only when its runtimes
// match the local file and every provider rules out each rival by runtime, year,
// or 404. Missing or conflicting evidence and transient errors leave the tie
// unresolved.
func ValidateMovieMatchByRuntime(
	ctx context.Context,
	hints *MatchHints,
	candidates []MatchCandidate,
	providers []Provider,
	language string,
) (*MatchCandidate, []error) {
	if hints == nil || hints.Year == 0 || !isMovieTypeAlias(strings.ToLower(strings.TrimSpace(hints.Type))) ||
		hints.DurationSeconds < minMovieRuntimeValidationSeconds || trustedHintIDsPresent(hints) {
		return nil, nil
	}

	contenders := movieRuntimeValidationContenders(hints, candidates)
	if len(contenders) < 2 {
		return nil, nil
	}

	validationCtx, cancel := context.WithTimeout(ctx, movieRuntimeValidationTimeout)
	defer cancel()

	fileMinutes := float64(hints.DurationSeconds) / 60.0
	validations := make([]movieRuntimeCandidateValidation, len(contenders))
	var wg sync.WaitGroup
	for i, contender := range contenders {
		wg.Go(func() {
			validations[i] = validateMovieRuntimeCandidate(
				validationCtx,
				hints,
				contender,
				providers,
				language,
				fileMinutes,
			)
		})
	}
	wg.Wait()

	var errs []error
	for _, v := range validations {
		errs = append(errs, v.errs...)
	}
	if len(errs) > 0 {
		return nil, errs
	}

	winnerIdx := -1
	for i, v := range validations {
		if v.fits {
			if winnerIdx != -1 {
				return nil, errs
			}
			winnerIdx = i
			continue
		}
		if !v.ruledOut {
			return nil, errs
		}
	}
	if winnerIdx == -1 {
		return nil, errs
	}

	winner := contenders[winnerIdx]
	winner.MatchReasons = append(slices.Clone(winner.MatchReasons), "movie_runtime_corroboration")
	return &winner, errs
}

func movieRuntimeValidationContenders(hints *MatchHints, candidates []MatchCandidate) []MatchCandidate {
	scored := rankMatchCandidates(hints, candidates)
	if len(scored) < 2 {
		return nil
	}
	if anyCandidateHasProviderIDs(scored) {
		eligible := make([]scoredMatchCandidate, 0, len(scored))
		for _, s := range scored {
			if providerIDRichness(s.candidate.ProviderIDs) > 0 {
				eligible = append(eligible, s)
			}
		}
		scored = eligible
	}
	if len(scored) < 2 || scored[0].score < automaticMatchAcceptanceFloor {
		return nil
	}

	topGroup := topTieGroup(scored)
	if len(topGroup) < 2 || len(topGroup) > maxMovieRuntimeValidationCandidates {
		return nil
	}

	out := make([]MatchCandidate, 0, len(topGroup))
	for _, item := range topGroup {
		c := item.candidate
		if !candidateTypeMatchesHint(hints.Type, c.ContentType) ||
			providerIDRichness(c.ProviderIDs) == 0 ||
			candidateCorroboratingSourceCount(c) == 0 ||
			len(c.ConflictingProviderIDKeys) > 0 {
			return nil
		}
		if c.Year == 0 || absYearDelta(c.Year, hints.Year) > 1 {
			return nil
		}
		if similarity, _ := bestCandidateTitleSimilarity(hints.Title, c, hints.Year); similarity != 1 {
			return nil
		}
		out = append(out, c)
	}
	return out
}

func validateMovieRuntimeCandidate(
	ctx context.Context,
	hints *MatchHints,
	candidate MatchCandidate,
	providers []Provider,
	language string,
	fileMinutes float64,
) movieRuntimeCandidateValidation {
	var out movieRuntimeCandidateValidation
	checked := false
	fits, ruledOut := true, true
	for _, p := range providers {
		mp, ok := p.(MetadataProvider)
		if !ok || nonCorroboratingSources[p.Slug()] || !candidateHasSource(candidate, p.Slug()) {
			continue
		}
		if err := ctx.Err(); err != nil {
			out.errs = append(out.errs, err)
			return out
		}
		checked = true
		result, err := mp.GetMetadata(ctx, MetadataRequest{
			ProviderIDs: candidate.ProviderIDs,
			ContentType: candidate.ContentType,
			Language:    language,
		})
		if isProvider404(err) {
			fits = false
			continue
		}
		if err != nil {
			out.errs = append(out.errs, fmt.Errorf("movie runtime validation via %s: %w", p.Slug(), err))
			continue
		}
		if result == nil || !result.HasMetadata {
			fits, ruledOut = false, false
			continue
		}
		if result.Year != 0 && absYearDelta(result.Year, hints.Year) > 2 {
			fits = false
			continue
		}
		metaMinutes := float64(result.Runtime)
		fits = fits && movieRuntimeFitsFile(fileMinutes, metaMinutes)
		ruledOut = ruledOut && movieRuntimeRulesOutCandidate(fileMinutes, metaMinutes)
	}
	out.fits = checked && fits
	out.ruledOut = checked && ruledOut
	return out
}

func movieRuntimeFitsFile(fileMinutes, metaMinutes float64) bool {
	if fileMinutes <= 0 || metaMinutes <= 0 {
		return false
	}
	return math.Abs(fileMinutes-metaMinutes) <= math.Max(10.0, 0.12*fileMinutes)
}

func movieRuntimeRulesOutCandidate(fileMinutes, metaMinutes float64) bool {
	if fileMinutes <= 0 || metaMinutes <= 0 {
		return false
	}
	return math.Abs(fileMinutes-metaMinutes) >= math.Max(20.0, 0.25*fileMinutes)
}

// movieAliasRuntimeIncompatible reports whether a movie file's duration
// contradicts an alias-only candidate's runtime enough to reject the weak
// alias match. Extended cuts (+30-35%) remain allowed.
func movieAliasRuntimeIncompatible(durationSeconds int64, metaRuntimeMinutes int) bool {
	if durationSeconds < minMovieRuntimeValidationSeconds || metaRuntimeMinutes <= 0 {
		return false
	}
	fileSeconds := float64(durationSeconds)
	diff := math.Abs(fileSeconds - 60*float64(metaRuntimeMinutes))
	return diff >= 25*60 && 100*diff > 35*fileSeconds
}

// movieFeatureShortMismatch reports an unmistakable feature-film vs short-film
// duration contradiction for untrusted title-only movie matches.
func movieFeatureShortMismatch(durationSeconds int64, metaRuntimeMinutes int) bool {
	if durationSeconds < minMovieRuntimeValidationSeconds || metaRuntimeMinutes <= 0 {
		return false
	}
	fileMinutes := float64(durationSeconds) / 60.0
	metaMinutes := float64(metaRuntimeMinutes)
	if fileMinutes >= 55 && metaMinutes <= 35 && fileMinutes-metaMinutes >= 40 {
		return true
	}
	if fileMinutes <= 35 && metaMinutes >= 75 && metaMinutes-fileMinutes >= 45 {
		return true
	}
	return false
}
