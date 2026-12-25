package metadata

import (
	"context"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/models"
)

// issueReporters files reports as two profiles that may open every title.
type issueReporters struct {
	pool    *pgxpool.Pool
	service *issues.Service
	viewers [2]issues.Viewer
}

func newIssueReporters(t *testing.T, pool *pgxpool.Pool) *issueReporters {
	t.Helper()
	r := &issueReporters{pool: pool, service: issues.NewService(issues.NewStore(pool), catalog.NewItemRepository(pool), nil)}
	for i := range r.viewers {
		if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
			"issue-move-"+uuid.NewString()).Scan(&r.viewers[i].UserID); err != nil {
			t.Fatal(err)
		}
		r.viewers[i].ProfileID = uuid.NewString()
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, r.viewers[i].UserID) })
	}
	return r
}

func (r *issueReporters) report(t *testing.T, viewer int, kind, contentID string) issues.ReportView {
	t.Helper()
	view, err := r.service.Create(t.Context(), r.viewers[viewer], issues.CreateInput{
		SubmissionID: uuid.NewString(), Target: issues.Target{Kind: kind, ContentID: contentID},
		Category: issues.CategoryMetadata, Description: "Wrong title.",
	})
	if err != nil {
		t.Fatalf("report on %s %s: %v", kind, contentID, err)
	}
	t.Cleanup(func() {
		_, _ = r.pool.Exec(context.Background(), `DELETE FROM media_issues WHERE id = $1`, view.Issue.ID)
	})
	return view
}

// readable fails unless the reporter still sees their words on wantTarget,
// and answers the report as they see it now.
func (r *issueReporters) readable(t *testing.T, viewer int, before issues.ReportView, wantTarget string) issues.ReportView {
	t.Helper()
	got, err := r.service.Get(t.Context(), r.viewers[viewer], before.Report.ID)
	if err != nil {
		t.Fatalf("read the report on %s: %v", before.Issue.ContentID, err)
	}
	if got.Receipt || got.Report.Description != before.Report.Description || got.Issue.ContentID != wantTarget {
		t.Errorf("report on %s now: receipt=%v, words %q, target %q; want them on %q",
			before.Issue.ContentID, got.Receipt, got.Report.Description, got.Issue.ContentID, wantTarget)
	}
	return got
}

func composedChildren(t *testing.T, series string, season, episode int) (seasonID, episodeID string) {
	t.Helper()
	seasonID, okSeason := contentid.ForSeason(series, season)
	episodeID, okEpisode := contentid.ForEpisode(series, season, episode)
	if !okSeason || !okEpisode {
		t.Fatalf("%s does not anchor children", series)
	}
	return seasonID, episodeID
}

func insertIssueTestEpisode(t *testing.T, pool *pgxpool.Pool, series, seasonID, episodeID string, season, episode int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, $3)`,
		seasonID, series, season); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		VALUES ($1, $2, $3, $4, $5, 'Episode')`, episodeID, series, seasonID, season, episode); err != nil {
		t.Fatal(err)
	}
}

// Correcting a show's match gives it, its seasons and its episodes new content
// IDs. The people who reported a problem with it must still be able to read
// their reports, not a blank receipt for a title that seems to be gone.
func TestCorrectedMatchKeepsIssueReportsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	svc := identifyMoveService(pool)
	reporters := newIssueReporters(t, pool)
	wrong, _, nonce := insertRenumberTestSeries(t, pool, 510_000_000, "Wrong show")
	rightTVDB := strconv.FormatInt(710_000_000+nonce, 10)
	right := "series-tvdb-" + rightTVDB
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, right) })

	// Season 1 has composed IDs, and season 2 has IDs from before the show was
	// matched.
	wrongSeason, wrongEpisode := composedChildren(t, wrong, 1, 1)
	insertIssueTestEpisode(t, pool, wrong, wrongSeason, wrongEpisode, 1, 1)
	oldSeason, oldEpisode := "old-season-"+uuid.NewString(), "old-episode-"+uuid.NewString()
	insertIssueTestEpisode(t, pool, wrong, oldSeason, oldEpisode, 2, 1)
	// Season 2 was reported before it had a row, on the ID it is served under
	// then, and again on its own ID. Both issues are open.
	if _, err := pool.Exec(ctx, `UPDATE episodes SET season_id = NULL WHERE content_id = $1`, oldEpisode); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM seasons WHERE content_id = $1`, oldSeason); err != nil {
		t.Fatal(err)
	}
	rowlessSeason := reporters.report(t, 1, issues.KindSeason, wrong+"-S02")
	if _, err := pool.Exec(ctx, `INSERT INTO seasons (content_id, series_id, season_number) VALUES ($1, $2, 2)`, oldSeason, wrong); err != nil {
		t.Fatal(err)
	}
	rightSeason, rightEpisode := composedChildren(t, right, 1, 1)

	series := reporters.report(t, 0, issues.KindSeries, wrong)
	season := reporters.report(t, 0, issues.KindSeason, wrongSeason)
	episode := reporters.report(t, 0, issues.KindEpisode, wrongEpisode)
	laterSeason := reporters.report(t, 0, issues.KindSeason, oldSeason)
	laterEpisode := reporters.report(t, 0, issues.KindEpisode, oldEpisode)
	if _, err := reporters.service.AdminReply(ctx, issues.Admin{UserID: reporters.viewers[1].UserID}, series.Issue.ID, "", "Looking into it."); err != nil {
		t.Fatal(err)
	}

	t.Run("renamed", func(t *testing.T) {
		if got, renamed, err := svc.reanchorContentID(ctx, wrong, contentid.ProviderIDs{Tvdb: rightTVDB}, "series", false); err != nil || got != right || !renamed {
			t.Fatalf("re-anchor = %q, renamed %v, %v; want a rename to %q", got, renamed, err, right)
		}
		reporters.readable(t, 0, series, right)
		reporters.readable(t, 0, season, rightSeason)
		reporters.readable(t, 0, episode, rightEpisode)
		reporters.readable(t, 0, laterSeason, oldSeason)
		reporters.readable(t, 1, rowlessSeason, oldSeason)
		reporters.readable(t, 0, laterEpisode, oldEpisode)
	})

	// Corrected again, to a show that is in the library already, has only season
	// 1, and has the same problem reported by someone else.
	t.Run("merged into a show with the same open issue", func(t *testing.T) {
		target, tvdb, _ := insertRenumberTestSeries(t, pool, 810_000_000, "Right show")
		targetSeason, targetEpisode := "target-season-"+uuid.NewString(), "target-episode-"+uuid.NewString()
		insertIssueTestEpisode(t, pool, target, targetSeason, targetEpisode, 1, 1)
		theirs := reporters.report(t, 1, issues.KindSeries, target)
		// An issue on the season still names a series that merged away before
		// issues followed their title.
		stale := reporters.report(t, 1, issues.KindSeason, targetSeason)
		if _, err := pool.Exec(ctx, `UPDATE media_issues SET series_content_id = 'gone' WHERE id = $1`, stale.Issue.ID); err != nil {
			t.Fatal(err)
		}

		if got, renamed, err := svc.reanchorContentID(ctx, right, contentid.ProviderIDs{Tvdb: tvdb}, "series", false); err != nil || got != target || renamed {
			t.Fatalf("re-anchor = %q, renamed %v, %v; want a merge into %q", got, renamed, err, target)
		}
		mine := reporters.readable(t, 0, series, target)
		joined := reporters.readable(t, 1, theirs, target)
		if mine.Issue.ID != joined.Issue.ID || joined.Issue.ReportCount != 2 {
			t.Errorf("issues %s and %s with %d reports, want both reports on one", mine.Issue.ID, joined.Issue.ID, joined.Issue.ReportCount)
		}
		if len(mine.Activity) != 1 || mine.Activity[0].Body != "Looking into it." {
			t.Errorf("timeline after the merge = %+v, want the administrator's reply", mine.Activity)
		}
		reporters.readable(t, 0, season, targetSeason)
		reporters.readable(t, 1, stale, targetSeason)
		reporters.readable(t, 0, episode, targetEpisode)

		// Season 2's files are found under the show by the next scan.
		scannedSeason, scannedEpisode := composedChildren(t, target, 2, 1)
		insertIssueTestEpisode(t, pool, target, scannedSeason, scannedEpisode, 2, 1)
		reporters.readable(t, 0, laterSeason, target+"-S02")
		reporters.readable(t, 0, laterEpisode, scannedEpisode)
	})
}

// Two copies of a movie merge while each has an open issue for the same
// problem. Both reports end up on one issue, the one with a live copy in the
// outside tracker, and an issue the tracker may hold is never deleted: Silo
// would lose track of its copy.
func TestMergedMoviesKeepTrackedIssuesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name           string
		canonicalState string
		canonicalKept  bool
		left, closing  int // of the issue merged away: rows, and closes due in the tracker
	}{
		{name: "only the duplicate's is in the tracker", canonicalState: issues.TrackerNone},
		{name: "both are in the tracker", canonicalState: issues.TrackerSent, canonicalKept: true, left: 1, closing: 1},
		{name: "the canonical's is detached", canonicalState: issues.TrackerDetached, left: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reporters := newIssueReporters(t, pool)
			suffix := uuid.NewString()
			source, canonical := "issue-merge-source-"+suffix, "issue-merge-canonical-"+suffix
			items := catalog.NewItemRepository(pool)
			for _, id := range []string{source, canonical} {
				if err := items.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "movie", Title: "Movie", Status: "matched"}); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, canonical})
			})
			mine, theirs := reporters.report(t, 0, issues.KindMovie, source), reporters.report(t, 1, issues.KindMovie, canonical)
			for issueID, state := range map[string]string{mine.Issue.ID: issues.TrackerSent, theirs.Issue.ID: tc.canonicalState} {
				if _, err := pool.Exec(ctx, `UPDATE media_issues SET tracker_state = $2, remote_status_seen = 'open',
					external_id = CASE WHEN $2 = 'none' THEN '' ELSE 'ext-' || id END WHERE id = $1`, issueID, state); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, source, canonical, true, conflictMerge{}); err != nil {
				t.Fatal(err)
			}
			survivor, merged := mine.Issue.ID, theirs.Issue.ID
			if tc.canonicalKept {
				survivor, merged = merged, survivor
			}
			for viewer, before := range []issues.ReportView{mine, theirs} {
				if got := reporters.readable(t, viewer, before, canonical); got.Issue.ID != survivor || got.Issue.Status != issues.StatusOpen {
					t.Errorf("report %d is on issue %s (%s), want it on %s, open", viewer, got.Issue.ID, got.Issue.Status, survivor)
				}
			}
			var left, closing int
			if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'dismissed'
				AND desired_status_gen > pushed_status_gen AND next_tracker_at IS NOT NULL)
				FROM media_issues WHERE id = $1`, merged).Scan(&left, &closing); err != nil {
				t.Fatal(err)
			}
			if left != tc.left || closing != tc.closing {
				t.Errorf("merged issue: rows = %d, tracker closes due = %d, want %d and %d", left, closing, tc.left, tc.closing)
			}
		})
	}
}
