package intromarkers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
)

// The scheduled run records each season it finds nothing to do in, and skips
// the season while the record holds. The record names what the run read by
// row version (xmin), which every write to a row changes, so no writer has to
// know about it: a scan, a probe, a marker edit, or a new season analysis all
// bring the season back. A write that changes nothing detection reads costs
// one more check.
//
// Row versions are transaction IDs, so they mean nothing in another database
// cluster. A record therefore also names the transaction that wrote it and
// holds only while that is its own row version: a restore writes the row in a
// transaction of its own.

// seasonCheckRules is what a season check depends on besides the season's rows.
type seasonCheckRules struct {
	// scope names the marker kinds and passes the run covers.
	scope string
	// digest covers the build and the detection settings. The chapter rules
	// are code, so another build checks every season once. Empty when the
	// build cannot be told from another; the run then skips no season.
	digest string
	// analysisHashes key the season states the run reads. A run that cannot
	// compare season groups reads none.
	analysisHashes []string
}

// seasonCheck is a season the run found nothing to do in.
type seasonCheck struct {
	seasonID string
	// inputs is the season's digest from ListEligibleCandidatePage.
	inputs                     []byte
	introGroups, creditsGroups int
	// recheckAt is when a partial analysis in the season stops standing; nil
	// when none is partial.
	recheckAt *time.Time
}

// seasonStateKey names one stored analysis of a season group.
type seasonStateKey struct {
	group        seasonGroupID
	analysisHash string
}

// episodeCandidatePage is one page of seasons for the scheduled run, read in
// one snapshot.
type episodeCandidatePage struct {
	// candidates are the eligible files of the seasons that need a check.
	candidates []Candidate
	// inputs are those seasons' digests, by season ID.
	inputs map[string][]byte
	// states are those seasons' stored analyses and attempts.
	states map[seasonStateKey]SeasonState
	// skipped counts the files and season groups of the other seasons, as the
	// run that last checked them did.
	skipped RunSummary
}

// buildIdentity names the code of the running build, or is empty when two
// builds could share a name, as a local build of uncommitted changes can.
func buildIdentity(info buildinfo.Info) string {
	switch {
	case !info.Available:
		return ""
	case !info.Dirty:
		return info.Revision
	case info.BuiltAt == "":
		return ""
	default:
		return info.Revision + "+dirty:" + info.BuiltAt
	}
}

// seasonCheckRules returns the rules of a run over kinds. compares is whether
// the run can compare season groups; without Chromaprint it only reads
// chapters, so nothing in a group's stored analysis gives it work.
func (a *Analyzer) seasonCheckRules(kinds EpisodeMarkerKinds, creditsTail, compares bool) seasonCheckRules {
	var scope, hashes []string
	if kinds.Intro {
		scope = append(scope, kindIntro.String())
		hashes = append(hashes, a.config.AnalysisConfigHash())
	}
	if kinds.Credits {
		scope = append(scope, kindCredits.String())
		hashes = append(hashes, creditsSettledHashes(creditsTail)...)
	}
	rules := seasonCheckRules{analysisHashes: []string{}}
	switch {
	case !compares:
		scope = append(scope, "chapters-only")
	case creditsTail:
		scope = append(scope, "tail")
		fallthrough
	default:
		rules.analysisHashes = hashes
	}
	rules.scope = strings.Join(scope, "+")
	if a.build != "" {
		sum := sha256.Sum256([]byte(a.build + "\n" + strings.Join(hashes, "\n")))
		rules.digest = hex.EncodeToString(sum[:])
	}
	return rules
}

// recordQuietSeasons records the page's quietSeasons. A failure only costs the
// next run their check.
func (a *Analyzer) recordQuietSeasons(ctx context.Context, rules seasonCheckRules, checks []seasonCheck) {
	if rules.digest == "" || ctx.Err() != nil {
		return
	}
	if err := a.repo.RecordSeasonChecks(ctx, rules, checks); err != nil && ctx.Err() == nil {
		a.logger.WarnContext(ctx, "recording checked marker seasons failed", "error", err)
	}
}

// quietSeasons returns the page's seasons the run has nothing left to do in:
// those with no job in triage.open and no file whose chapter marker failed to
// write (failed). A write the chapter passes made changed a row the season's
// digest covers, so its record does not hold and the next run checks the
// season again.
func quietSeasons(page episodeCandidatePage, jobs []groupJob, triage groupTriage, failed map[string]struct{}) []seasonCheck {
	checks := make(map[string]*seasonCheck, len(page.inputs))
	for seasonID, inputs := range page.inputs {
		if _, ok := failed[seasonID]; !ok {
			checks[seasonID] = &seasonCheck{seasonID: seasonID, inputs: inputs}
		}
	}
	for _, job := range triage.open {
		delete(checks, job.group.SeasonID)
	}
	for _, job := range jobs {
		check := checks[job.group.SeasonID]
		if check == nil {
			continue
		}
		if job.kind == kindCredits {
			check.creditsGroups++
		} else {
			check.introGroups++
		}
		if at, ok := triage.recheckAt[job.group.SeasonID]; ok {
			check.recheckAt = &at
		}
	}
	quiet := make([]seasonCheck, 0, len(checks))
	for _, check := range checks {
		quiet = append(quiet, *check)
	}
	return quiet
}

// checkSeasons fills page with the digests of the seasons in seasonIDs that
// need a check and the counts of those whose record under rules still holds,
// and returns the former. Seasons without an eligible file are in neither.
//
// Each season's rows are read by index in a lateral subquery of its own. As
// joined aggregates the planner expects one season to be eligible and computes
// the states of all of them again for each.
func (page *episodeCandidatePage) checkSeasons(ctx context.Context, tx pgx.Tx, seasonIDs []string, rules seasonCheckRules) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT current.season_id,
		       current.file_count,
		       current.inputs,
		       COALESCE(checks.written_by = checks.xmin
		                AND checks.rules = $5
		                AND checks.inputs = current.inputs
		                AND (checks.recheck_at IS NULL OR checks.recheck_at > now()), false),
		       COALESCE(checks.intro_groups, 0),
		       COALESCE(checks.credits_groups, 0)
		FROM (
			SELECT wanted.season_id,
			       files.file_count,
			       sha256(convert_to(files.versions || E'\n' || COALESCE(states.versions, ''), 'UTF8')) AS inputs
			FROM unnest($1::text[]) AS wanted(season_id)
			CROSS JOIN LATERAL (
				SELECT COUNT(*)::int AS file_count,
				       string_agg(mf.id::text || ':' || mf.xmin::text, ',' ORDER BY mf.id) AS versions`+
		baseCandidateFrom+baseCandidateWhere+`
				  AND e.season_id = wanted.season_id
			) files
			CROSS JOIN LATERAL (
				SELECT string_agg(state.media_folder_id::text || ':' || state.config_hash || ':' || state.xmin::text || ':' || state.analysis_group_key, E'\n'
				                  ORDER BY state.media_folder_id, state.config_hash COLLATE "C", state.analysis_group_key COLLATE "C") AS versions
				FROM intro_season_analysis_state state
				WHERE state.season_id = wanted.season_id
				  AND state.algorithm_version = $2
				  AND state.config_hash = ANY($3::text[])
			) states
			WHERE files.file_count > 0
		) current
		LEFT JOIN marker_season_checks checks
		       ON checks.season_id = current.season_id
		      AND checks.scope = $4`,
		seasonIDs, AlgorithmVersion, rules.analysisHashes, rules.scope, rules.digest)
	if err != nil {
		return nil, fmt.Errorf("checking intro marker seasons: %w", err)
	}
	defer rows.Close()
	page.inputs = map[string][]byte{}
	var due []string
	// Files and counts come from the same snapshot. Cap the reservation in
	// case one season is unusually large; it still loads in full.
	const maxReservedFiles = 4096
	reserve := 0
	for rows.Next() {
		var (
			seasonID                          string
			files, introGroups, creditsGroups int
			inputs                            []byte
			holds                             bool
		)
		if err := rows.Scan(&seasonID, &files, &inputs, &holds, &introGroups, &creditsGroups); err != nil {
			return nil, fmt.Errorf("scanning intro marker season check: %w", err)
		}
		if holds {
			page.skipped.FilesConsidered += files
			page.skipped.SeasonGroupsConsidered += introGroups
			page.skipped.CreditsSeasonGroupsConsidered += creditsGroups
			if len(rules.analysisHashes) > 0 {
				page.skipped.GroupsSkipped += introGroups
				page.skipped.CreditsGroupsSkipped += creditsGroups
			}
			continue
		}
		reserve += min(files, maxReservedFiles-reserve)
		due = append(due, seasonID)
		page.inputs[seasonID] = inputs
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating intro marker season checks: %w", err)
	}
	if reserve > 0 {
		page.candidates = make([]Candidate, 0, reserve)
	}
	return due, nil
}

// RecordSeasonChecks records seasons the run found nothing to do in under
// rules.
//
// It must not deadlock with the deletion of a series, which locks its seasons
// in no known order and then deletes their records. So it first locks each
// season as the foreign key would, and leaves out one it would have to wait
// for, or that is gone; the next run checks that season again. Records are
// then written in season order, so two servers recording the same seasons do
// not deadlock either.
func (r *Repository) RecordSeasonChecks(ctx context.Context, rules seasonCheckRules, checks []seasonCheck) error {
	if len(checks) == 0 {
		return nil
	}
	seasonIDs := make([]string, len(checks))
	inputs := make([][]byte, len(checks))
	introGroups, creditsGroups := make([]int, len(checks)), make([]int, len(checks))
	recheckAt := make([]*time.Time, len(checks))
	for i, check := range checks {
		seasonIDs[i], inputs[i], recheckAt[i] = check.seasonID, check.inputs, check.recheckAt
		introGroups[i], creditsGroups[i] = check.introGroups, check.creditsGroups
	}
	_, err := r.pool.Exec(ctx, `
		WITH held AS MATERIALIZED (
			SELECT content_id
			FROM seasons
			WHERE content_id = ANY($3::text[])
			FOR KEY SHARE SKIP LOCKED
		)
		INSERT INTO marker_season_checks (season_id, scope, rules, inputs, written_by, intro_groups, credits_groups, recheck_at)
		SELECT checked.season_id, $1, $2, checked.inputs, pg_current_xact_id()::xid, checked.intro_groups, checked.credits_groups, checked.recheck_at
		FROM unnest($3::text[], $4::bytea[], $5::int[], $6::int[], $7::timestamptz[])
		     AS checked(season_id, inputs, intro_groups, credits_groups, recheck_at)
		JOIN held ON held.content_id = checked.season_id
		ORDER BY held.content_id
		ON CONFLICT (season_id, scope) DO UPDATE SET
		    rules = EXCLUDED.rules,
		    inputs = EXCLUDED.inputs,
		    written_by = EXCLUDED.written_by,
		    intro_groups = EXCLUDED.intro_groups,
		    credits_groups = EXCLUDED.credits_groups,
		    recheck_at = EXCLUDED.recheck_at`,
		rules.scope, rules.digest, seasonIDs, inputs, introGroups, creditsGroups, recheckAt)
	if err != nil {
		return fmt.Errorf("recording intro marker season checks: %w", err)
	}
	return nil
}
