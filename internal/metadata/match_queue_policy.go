package metadata

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	matchFailureSecretPattern = regexp.MustCompile(`(?i)("?(?:api[_-]?key|access[_-]?token|token|authorization|password)"?)\s*[:=]\s*"?([^"&,;\s}]+)"?`)
	matchFailureBearerPattern = regexp.MustCompile(`(?i)\bbearer\s+[^&,;\s]+`)
	matchFailureSecretKey     = regexp.MustCompile(`(?i)^(?:api[_-]?key|access[_-]?token|token|authorization|password)$`)
)

const (
	movieMatcherRevision       = 14
	seriesMatcherRevision      = 14
	movieQueueRetryDelay       = 15 * time.Second
	seriesRootQueueQuietWindow = 10 * time.Second
	seriesRootQueueRetryDelay  = 30 * time.Second

	// A claim contains at most one job per available worker. Keep the lease long
	// enough that a second server does not reclaim a healthy provider call; a
	// crashed process can strand only that worker-sized in-flight window.
	// Workers explicitly release unfinished leases on healthy cancellation.
	matchQueueClaimLease = 2 * time.Hour

	// How long a claim may take to finish once its scan is canceled.
	matchQueueClaimGrace = 5 * time.Second

	// Transient provider failures use capped exponential backoff. Deterministic
	// outcomes use the fixed one-hour/24-hour/park schedule.
	matchQueueRetryMaxDelay      = 24 * time.Hour
	matchQueueBackoffMaxExponent = 16
)

// MatchQueueStateCounts is the pending/parked aggregate for one library.
type MatchQueueStateCounts struct {
	Pending int
	Parked  int
}

// matchQueueBackoffExpr returns the SQL expression both match queues use to
// schedule the next transient retry. attempt_count is incremented at claim.
func matchQueueBackoffExpr(basePlaceholder, maxPlaceholder string) string {
	return fmt.Sprintf(
		"NOW() + LEAST(%s::interval * power(2::float8, LEAST(attempt_count, %d)), %s::interval)",
		basePlaceholder, matchQueueBackoffMaxExponent, maxPlaceholder,
	)
}

// movieMatchQueueFileIdentitySQL includes the scanned group key: a rescan that
// changes a file's parsed identity must wake a row backed off on the old one.
// A replacement at the same path may now have a useful duration. A movie
// split into parts cannot use that evidence. Mirror movieFileDuration.
var movieMatchQueueFileIdentitySQL = `mf.file_path || '|' || mf.content_group_key ||
	CASE WHEN mf.duration > 0 AND mf.presentation_kind IS DISTINCT FROM 'multipart_movie'
		THEN '|duration:' || mf.duration::text ELSE '' END || ` + matchQueueGroupOverrideSQL("mf")

// matchQueueGroupOverrideHashSQL hashes the forced values of the operator
// override aliased group_override. The matcher reads those values, so saving,
// changing, or removing an override must wake a match that was parked or
// backed off without it. The note is left out because it cannot change a
// match.
const matchQueueGroupOverrideHashSQL = `'|override:' || md5(jsonb_build_array(
	group_override.forced_type, group_override.forced_title, group_override.forced_year,
	group_override.forced_tmdb_id, group_override.forced_imdb_id, group_override.forced_tvdb_id)::text)`

// matchQueueGroupOverrideSQL returns a SQL expression for the override on a
// media_files row's content group. It is empty for a group with no override,
// which keeps every other row's fingerprint as it was.
func matchQueueGroupOverrideSQL(fileAlias string) string {
	return fmt.Sprintf(`COALESCE((
		SELECT %[2]s
		FROM media_group_overrides group_override
		WHERE group_override.media_folder_id = %[1]s.media_folder_id
		  AND group_override.group_key_version = %[1]s.group_key_version
		  AND group_override.content_group_key = %[1]s.content_group_key
	), '')`, fileAlias, matchQueueGroupOverrideHashSQL)
}

// matchQueuePluginConfigSQL sums up the settings of a plugin installation.
const matchQueuePluginConfigSQL = `COALESCE((
				SELECT string_agg(config.config_key || ':' || config.updated_at::text, ',' ORDER BY config.config_key)
				FROM plugin_runtime_configs config
				WHERE config.plugin_installation_id = installation.id
			), '')`

// matchQueueFallbackChainSQL sums up the providers of a library whose chain has
// none enabled for the title's level, which are all that are installed (see
// ResolveChain). A library without rows for that level uses its flat chain, whose
// level is empty (see GetChain).
const matchQueueFallbackChainSQL = `COALESCE((
			SELECT '|fallback:' || string_agg(
				installation.id::text || ':' || installation.enabled::text || ':' || installation.version || ':' || ` + matchQueuePluginConfigSQL + `,
				'|' ORDER BY installation.id
			)
			FROM plugin_installations installation
			WHERE EXISTS (
				SELECT 1 FROM plugin_capabilities capability
				WHERE capability.plugin_installation_id = installation.id AND capability.capability_type = 'metadata_provider.v1'
			)
		), '')`

// matchQueueInputFingerprintSQL returns a deterministic SQL expression for
// inputs that can change a result without changing the queue key. Arguments
// are internal SQL expressions selected by repository code, never user input;
// typeExpression is the content level the title is matched at.
//
// The english-titles mark wakes the rows rejected before matching fell back to
// English titles. It is limited to the libraries that fallback applies to, so
// an English library's rows keep their backoff. The next revision bump wakes
// every row anyway and can drop it.
func matchQueueInputFingerprintSQL(pathExpression, typeExpression, folderIDExpression, languageExpression string, matcherRevision int) string {
	return fmt.Sprintf(`md5(%s || '|' || COALESCE(%s, '') || '|' || COALESCE(%s, '') ||
		CASE WHEN COALESCE(%[3]s, '') NOT IN ('', 'en') THEN '|english-titles' ELSE '' END || '|%[4]d|' || COALESCE((
		SELECT string_agg(
			chain.priority::text || ':' || installation.id::text || ':' || installation.plugin_id || ':' ||
			chain.capability_id || ':' || chain.content_level || ':' ||
			chain.enabled::text || ':' || installation.enabled::text || ':' || installation.version || ':' ||
			%[6]s,
			'|' ORDER BY chain.priority, installation.id, chain.capability_id, chain.content_level
		) || CASE WHEN COALESCE(
			bool_or(chain.enabled) FILTER (WHERE chain.content_level = %[2]s),
			bool_or(chain.enabled) FILTER (WHERE chain.content_level = '')
		) THEN '' ELSE %[7]s END
		FROM library_provider_chains chain
		JOIN plugin_installations installation ON installation.id = chain.plugin_installation_id
		WHERE chain.media_folder_id = %[5]s
		  AND chain.capability_type = 'metadata_provider.v1'
	), %[7]s))`, pathExpression, typeExpression, languageExpression, matcherRevision, folderIDExpression,
		matchQueuePluginConfigSQL, matchQueueFallbackChainSQL)
}

// seriesMatchQueueInputFingerprintSQL includes the active file-path set because
// episode validation derives both coordinates and episode-title evidence from
// those paths. Adding, removing, or renaming an episode wakes a parked match,
// as does a rescan that changes an episode's scanned group identity or a
// change to the operator override on one of the root's groups.
//
// The override term reads the folder's overrides and checks each against the
// root, rather than probing for an override once per episode file: most
// folders have none, and a root rarely spans more than one group.
func seriesMatchQueueInputFingerprintSQL(rootExpression, folderIDExpression, languageExpression string) string {
	shapeExpression := fmt.Sprintf(`(COALESCE(%[1]s, '') || '|shape:' || COALESCE((
		SELECT md5(string_agg(
			md5(shape_file.file_path || '|' || shape_file.content_group_key), '' ORDER BY shape_file.file_path
		))
		FROM media_files shape_file
		WHERE shape_file.media_folder_id = %[2]s
		  AND shape_file.observed_root_path = %[1]s
		  AND shape_file.missing_since IS NULL
		  AND shape_file.extra_id IS NULL
	), '') || COALESCE((
		SELECT string_agg(%[3]s, '' ORDER BY group_override.group_key_version, group_override.content_group_key)
		FROM media_group_overrides group_override
		WHERE group_override.media_folder_id = %[2]s
		  AND EXISTS (
			SELECT 1
			FROM media_files override_file
			WHERE override_file.media_folder_id = group_override.media_folder_id
			  AND override_file.group_key_version = group_override.group_key_version
			  AND override_file.content_group_key = group_override.content_group_key
			  AND override_file.observed_root_path = %[1]s
			  AND override_file.missing_since IS NULL
			  AND override_file.extra_id IS NULL
		  )
	), ''))`, rootExpression, folderIDExpression, matchQueueGroupOverrideHashSQL)
	return matchQueueInputFingerprintSQL(shapeExpression, "'series'", folderIDExpression, languageExpression, seriesMatcherRevision)
}

func boundedMatchFailureMessage(message string) string {
	message = matchFailureBearerPattern.ReplaceAllString(strings.TrimSpace(message), "Bearer [redacted]")
	message = matchFailureSecretPattern.ReplaceAllString(message, "$1=[redacted]")
	runes := []rune(message)
	if len(runes) > 1000 {
		message = string(runes[:1000])
	}
	return message
}

func truncateMatchFailureField(value string, limit int) string {
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

func normalizeMatchFailureKind(kind MatchOutcome) MatchOutcome {
	normalized := MatchOutcome(strings.ToLower(strings.TrimSpace(string(kind))))
	switch normalized {
	case MatchOutcomeNoCandidates,
		MatchOutcomeCandidateRejected,
		MatchOutcomeTrustedIDConflict,
		MatchOutcomeTrustedIDTypeMismatch,
		MatchOutcomeMetadataEmpty,
		MatchOutcomeProviderTransient,
		MatchOutcomeProviderPermanent:
		return normalized
	default:
		return MatchOutcomeProviderTransient
	}
}

// boundedMatchDecision makes the persistence boundary explicit. Provider IDs,
// titles, and reasons must not be able to grow queue rows without limit.
func boundedMatchDecision(decision *MatchDecision) *MatchDecision {
	if decision == nil {
		return nil
	}
	bounded := &MatchDecision{
		Outcome:        MatchOutcome(truncateMatchFailureField(string(decision.Outcome), 64)),
		CandidateCount: decision.CandidateCount,
		Threshold:      decision.Threshold,
	}
	// A caller can reclassify a rejected decision after it is built; the
	// rejection rule only describes a candidate_rejected outcome.
	if decision.Outcome == MatchOutcomeCandidateRejected {
		bounded.Rejection = MatchRejection(truncateMatchFailureField(string(decision.Rejection), 64))
		bounded.RequiredScore = decision.RequiredScore
	}
	for _, candidate := range decision.TopCandidates {
		if len(bounded.TopCandidates) == 3 {
			break
		}
		copyCandidate := MatchDecisionCandidate{
			Title:        truncateMatchFailureField(candidate.Title, 256),
			MatchedTitle: truncateMatchFailureField(candidate.MatchedTitle, 256),
			Year:         candidate.Year,
			Score:        candidate.Score,
		}
		if len(candidate.ProviderIDs) > 0 {
			copyCandidate.ProviderIDs = make(map[string]string, min(len(candidate.ProviderIDs), 8))
			keys := make([]string, 0, len(candidate.ProviderIDs))
			for key := range candidate.ProviderIDs {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if len(copyCandidate.ProviderIDs) == 8 {
					break
				}
				if matchFailureSecretKey.MatchString(strings.TrimSpace(key)) {
					continue
				}
				value := candidate.ProviderIDs[key]
				copyCandidate.ProviderIDs[truncateMatchFailureField(key, 64)] = truncateMatchFailureField(value, 256)
			}
		}
		for _, source := range candidate.Sources {
			if len(copyCandidate.Sources) == 8 {
				break
			}
			copyCandidate.Sources = append(copyCandidate.Sources, truncateMatchFailureField(source, 64))
		}
		for _, reason := range candidate.Reasons {
			if len(copyCandidate.Reasons) == 8 {
				break
			}
			copyCandidate.Reasons = append(copyCandidate.Reasons, truncateMatchFailureField(reason, 128))
		}
		bounded.TopCandidates = append(bounded.TopCandidates, copyCandidate)
	}
	return bounded
}
