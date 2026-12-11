package metadata

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// Movie runtime tie-breaking checks only a small ambiguous tie group so
	// worst-case provider fan-out stays tightly bounded.
	maxMovieRuntimeValidationCandidates = 4
	movieRuntimeValidationTimeout       = 10 * time.Second
	minMovieRuntimeValidationSeconds    = 5 * 60
)

type movieRuntimeCandidateValidation struct {
	candidate MatchCandidate
	evaluated bool
	fits      bool
	ruledOut  bool
	err       error
}

// ValidateMovieMatchByRuntime uses the probed duration of the local video file
// to settle an otherwise ambiguous exact-title movie tie. It is strictly
// positive-only and conservative: every contender in the top tie group is
// fetched, and a candidate wins only when its runtime matches the local file
// and every rival is clearly ruled out by an incompatible runtime, year
// contradiction, or 404. Missing runtimes, transient errors, or two rivals
// with compatible runtimes leave the item ambiguous.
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
	for i := range contenders {
		validations[i].candidate = contenders[i]
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			validations[index] = validateMovieRuntimeCandidate(
				validationCtx,
				hints,
				validations[index].candidate,
				providers,
				language,
				fileMinutes,
			)
		}(i)
	}
	wg.Wait()

	var errs []error
	for _, v := range validations {
		if v.err != nil {
			errs = append(errs, v.err)
		}
		if !v.evaluated || v.err != nil {
			return nil, errs
		}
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

	winner := validations[winnerIdx].candidate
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
	out := movieRuntimeCandidateValidation{candidate: candidate}
	asked := 0
	all404 := true
	for _, p := range providers {
		mp, ok := p.(MetadataProvider)
		if !ok || nonCorroboratingSources[p.Slug()] || !candidateHasSource(candidate, p.Slug()) {
			continue
		}
		asked++
		result, err := mp.GetMetadata(ctx, MetadataRequest{
			ProviderIDs: candidate.ProviderIDs,
			ContentType: candidate.ContentType,
			Language:    language,
		})
		if isProvider404(err) {
			continue
		}
		if err != nil {
			out.err = fmt.Errorf("movie runtime validation via %s: %w", p.Slug(), err)
			return out
		}
		all404 = false
		if result == nil || !result.HasMetadata {
			continue
		}
		if result.Year != 0 && absYearDelta(result.Year, hints.Year) > 2 {
			out.evaluated = true
			out.ruledOut = true
			return out
		}
		if result.Runtime <= 0 {
			continue
		}
		metaMinutes := float64(result.Runtime)
		out.evaluated = true
		switch {
		case movieRuntimeFitsFile(fileMinutes, metaMinutes):
			out.fits = true
		case movieRuntimeRulesOutCandidate(fileMinutes, metaMinutes):
			out.ruledOut = true
		}
		return out
	}
	if asked > 0 {
		out.evaluated = true
		out.ruledOut = all404
	}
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
	fileMinutes := float64(durationSeconds) / 60.0
	diff := math.Abs(fileMinutes - float64(metaRuntimeMinutes))
	return diff >= math.Max(25.0, 0.35*fileMinutes)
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
