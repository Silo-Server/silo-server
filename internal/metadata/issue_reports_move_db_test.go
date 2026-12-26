package metadata

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	addToLibrary(t, pool, wrong, "", 1, true)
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

	// Someone who reports the same problem later joins an issue recorded under
	// the wrong title, which they may never have been able to open.
	if _, err := pool.Exec(ctx, `UPDATE media_items SET title = 'Corrected show' WHERE content_id = $1`, right); err != nil {
		t.Fatal(err)
	}
	if joined := reporters.report(t, 1, issues.KindEpisode, rightEpisode); joined.Issue.ID != episode.Issue.ID || joined.Issue.Title != "Corrected show" {
		t.Errorf("later report is on issue %s, titled %q; want %s, titled as the show is now", joined.Issue.ID, joined.Issue.Title, episode.Issue.ID)
	}

	// Corrected again, to a show that is in the library already, has only season
	// 1, and has the same problem reported by someone else.
	t.Run("merged into a show with the same open issue", func(t *testing.T) {
		target, tvdb, _ := insertRenumberTestSeries(t, pool, 810_000_000, "Right show")
		addToLibrary(t, pool, target, "", 1, true)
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

// A refresh folds a duplicate episode into the row of the same episode. Both
// have the same open issue, and the duplicate's still names a series that merged
// away before issues followed their title: neither reporter may lose their words.
func TestMergedDuplicateEpisodeKeepsIssueReportsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	reporters := newIssueReporters(t, pool)
	series, _, _ := insertRenumberTestSeries(t, pool, 610_000_000, "Show")
	addToLibrary(t, pool, series, "", 1, true)
	duplicate, kept := "duplicate-episode-"+uuid.NewString(), "kept-episode-"+uuid.NewString()
	insertIssueTestEpisode(t, pool, series, "duplicate-season-"+uuid.NewString(), duplicate, 1, 1)
	insertIssueTestEpisode(t, pool, series, "kept-season-"+uuid.NewString(), kept, 2, 1)
	mine, theirs := reporters.report(t, 0, issues.KindEpisode, duplicate), reporters.report(t, 1, issues.KindEpisode, kept)
	// This one meets no issue on the kept episode.
	alone, err := reporters.service.Create(ctx, reporters.viewers[0], issues.CreateInput{
		SubmissionID: uuid.NewString(), Target: issues.Target{Kind: issues.KindEpisode, ContentID: duplicate}, Category: issues.CategoryAudio,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_issues SET series_content_id = 'gone' WHERE target_content_id = $1`, duplicate); err != nil {
		t.Fatal(err)
	}

	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return applyEpisodeMerges(ctx, tx, series, []episodeMerge{{From: duplicate, Into: kept}})
	}); err != nil {
		t.Fatal(err)
	}
	joined := reporters.readable(t, 0, mine, kept)
	reporters.readable(t, 1, theirs, kept)
	reporters.readable(t, 0, alone, kept)
	if joined.Issue.ReportCount != 2 {
		t.Errorf("reports on the surviving issue = %d, want both", joined.Issue.ReportCount)
	}
}

// insertIssueTestMovies adds two copies of a movie that can merge.
func insertIssueTestMovies(t *testing.T, pool *pgxpool.Pool) (source, canonical string) {
	t.Helper()
	suffix := uuid.NewString()
	source, canonical = "issue-merge-source-"+suffix, "issue-merge-canonical-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, canonical})
	})
	for id, title := range map[string]string{source: "Wrong movie", canonical: "Movie"} {
		if err := catalog.NewItemRepository(pool).Upsert(t.Context(), &models.MediaItem{ContentID: id, Type: "movie", Title: title, Status: "matched"}); err != nil {
			t.Fatal(err)
		}
	}
	// Both can be opened during the missing-file grace period, but neither
	// has a live file or membership that would prevent duplicate recovery.
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_files (media_folder_id, content_id, file_path, file_size, missing_since)
		VALUES ($1, $2, $2 || '.mkv', 1, now()), ($1, $3, $3 || '.mkv', 1, now())`, insertTestFolder(t, pool, "movies"), source, canonical); err != nil {
		t.Fatal(err)
	}
	return source, canonical
}

// Two copies of a movie merge while each has an open issue for the same
// problem. Both reports end up on one issue. That issue must not file in a
// tracker a report that wasn't bound for it, and an issue a tracker may hold is
// never deleted: Silo would lose track of its copy.
func TestMergedMoviesKeepTrackedIssuesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	var trackers [2]string
	for i := range trackers {
		trackers[i] = "issue-merge-tracker-" + uuid.NewString()
		if _, err := pool.Exec(ctx, `INSERT INTO issue_tracker_connections (id, name, plugin_id, capability_id, enabled)
			VALUES ($1, $1, 'test', 'test', false)`, trackers[i]); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM issue_tracker_connections WHERE id = $1`, trackers[i])
		})
	}
	for _, tc := range []struct {
		name              string
		source, canonical string // tracker states; each issue has its own tracker
		attempted         bool   // a create for the source's issue is unanswered
		canonicalKept     bool
		state             string // the surviving issue's
		left, closing     int    // of the issue merged away: rows, and closes due in the tracker
	}{
		{name: "only the duplicate's is filed", source: issues.TrackerSent, canonical: issues.TrackerNone, state: issues.TrackerSent},
		{name: "both are filed", source: issues.TrackerSent, canonical: issues.TrackerSent, canonicalKept: true, state: issues.TrackerSent, left: 1, closing: 1},
		{name: "the canonical's is detached", source: issues.TrackerSent, canonical: issues.TrackerDetached, state: issues.TrackerSent, left: 1},
		{name: "one to file joins one never shared", source: issues.TrackerPending, canonical: issues.TrackerNone, canonicalKept: true, state: issues.TrackerNone},
		{name: "one to file joins a detached one", source: issues.TrackerPending, canonical: issues.TrackerDetached, canonicalKept: true, state: issues.TrackerDetached},
		{name: "both to file in different trackers", source: issues.TrackerPending, canonical: issues.TrackerPending, canonicalKept: true, state: issues.TrackerDetached},
		// The unanswered create may have landed, so its tracker is still asked.
		{name: "one of them has an unanswered create", source: issues.TrackerPending, attempted: true, canonical: issues.TrackerPending, canonicalKept: true, state: issues.TrackerDetached, left: 1, closing: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reporters := newIssueReporters(t, pool)
			source, canonical := insertIssueTestMovies(t, pool)
			mine, theirs := reporters.report(t, 0, issues.KindMovie, source), reporters.report(t, 1, issues.KindMovie, canonical)
			for i, issue := range []struct {
				id, state string
				attempted bool
			}{{mine.Issue.ID, tc.source, tc.attempted}, {theirs.Issue.ID, tc.canonical, false}} {
				if _, err := pool.Exec(ctx, `UPDATE media_issues SET tracker_state = $2, remote_status_seen = 'open',
					tracker_connection_id = CASE WHEN $2 = 'none' THEN NULL ELSE $3 END,
					external_id = CASE WHEN $2 IN ('sent', 'detached') THEN 'ext-' || id ELSE '' END,
					tracker_create_attempted = $4 WHERE id = $1`, issue.id, issue.state, trackers[i], issue.attempted); err != nil {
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
				got := reporters.readable(t, viewer, before, canonical).Issue
				if got.ID != survivor || got.Status != issues.StatusOpen || got.Tracker.State != tc.state {
					t.Errorf("report %d is on issue %s (%s, tracker %s), want it on %s (open, tracker %s)",
						viewer, got.ID, got.Status, got.Tracker.State, survivor, tc.state)
				}
				// The canonical's reporter may not have been able to open the other title.
				if got.Title != "Movie" {
					t.Errorf("report %d is titled %q, want the title it is on now", viewer, got.Title)
				}
			}
			var left, closing int
			if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status = 'dismissed'
				AND desired_status_gen > pushed_status_gen AND next_tracker_at IS NOT NULL AND tracker_connection_id IS NOT NULL)
				FROM media_issues WHERE id = $1`, merged).Scan(&left, &closing); err != nil {
				t.Fatal(err)
			}
			if left != tc.left || closing != tc.closing {
				t.Errorf("merged issue: rows = %d, tracker closes due = %d, want %d and %d", left, closing, tc.left, tc.closing)
			}
		})
	}
}

// A movie is corrected to a title that left the library with an issue still
// open. The catalog has the old title until the refresh that follows, and the
// other reporter must not be shown it: they may never have been able to open it.
func TestRenameOntoReportedTitleKeepsItsNameDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	reporters := newIssueReporters(t, pool)
	wrong, right := insertIssueTestMovies(t, pool)
	mine, theirs := reporters.report(t, 0, issues.KindMovie, wrong), reporters.report(t, 1, issues.KindMovie, right)
	// Filed, so this issue is the one that is kept.
	if _, err := pool.Exec(ctx, `UPDATE media_issues SET tracker_state = 'sent', external_id = 'ext-' || id WHERE id = $1`, mine.Issue.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, right); err != nil {
		t.Fatal(err)
	}
	if err := identifyMoveService(pool).renameContentID(ctx, wrong, right, false); err != nil {
		t.Fatal(err)
	}
	for viewer, before := range []issues.ReportView{mine, theirs} {
		if got := reporters.readable(t, viewer, before, right).Issue; got.ID != mine.Issue.ID || got.Title != "Movie" {
			t.Errorf("report %d is on issue %s, titled %q; want %s, titled as the other reporter knew it", viewer, got.ID, got.Title, mine.Issue.ID)
		}
	}
}

// Two copies of a show merge while someone reports an episode that already has
// an issue. The episode keeps its ID, so the report still joins, and it must not
// put the series that is gone back on the issue: every reporter would lose it.
func TestReportDuringMergeKeepsSeriesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	reporters := newIssueReporters(t, pool)
	source, _, _ := insertRenumberTestSeries(t, pool, 620_000_000, "Copy")
	addToLibrary(t, pool, source, "", 1, true)
	canonical, _, _ := insertRenumberTestSeries(t, pool, 720_000_000, "Show")
	episode := "merged-episode-" + uuid.NewString()
	insertIssueTestEpisode(t, pool, source, "merged-season-"+uuid.NewString(), episode, 1, 1)
	first := reporters.report(t, 0, issues.KindEpisode, episode)

	merged := false
	hooked := smallPool(t, 2, queryHook(func(sql string, _ []any) {
		if merged || !strings.Contains(sql, "INSERT INTO media_issues (") {
			return
		}
		merged = true
		if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, source, canonical, true, conflictMerge{}); err != nil {
			t.Errorf("merge: %v", err)
		}
	}))
	during := *reporters
	during.service = issues.NewService(issues.NewStore(hooked), catalog.NewItemRepository(hooked), nil)
	second := during.report(t, 1, issues.KindEpisode, episode)
	if !merged {
		t.Fatal("the report did not reach its write")
	}
	reporters.readable(t, 0, first, episode)
	reporters.readable(t, 1, second, episode)
}

// noticeSink records the reports whose reporters were told of an entry.
type noticeSink map[string][]issues.ReporterNotice

func (noticeSink) CanOpen(context.Context, int, string, string) (bool, error) { return true, nil }

func (s noticeSink) NotifyReporter(_ context.Context, n issues.ReporterNotice) error {
	s[n.Activity.ID] = append(s[n.Activity.ID], n)
	return nil
}

// Two movies merge just as the notice of an administrator's reply looks up who
// to tell. The notice must not count as sent with nobody told, or the reporter
// never hears of the reply.
func TestMergeKeepsQueuedReplyNoticeDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	reporters := newIssueReporters(t, pool)
	source, canonical := insertIssueTestMovies(t, pool)
	mine := reporters.report(t, 0, issues.KindMovie, source)
	reporters.report(t, 1, issues.KindMovie, canonical)
	reply, err := reporters.service.AdminReply(ctx, issues.Admin{UserID: reporters.viewers[1].UserID}, mine.Issue.ID, mine.Report.ID, "Looking into it.")
	if err != nil {
		t.Fatal(err)
	}

	merged := false
	hooked := smallPool(t, 2, queryHook(func(sql string, args []any) {
		if merged || !strings.Contains(sql, "SELECT DISTINCT ON (user_id, profile_id)") || (args[0] != reply.ID && args[0] != mine.Issue.ID) {
			return
		}
		merged = true
		if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, source, canonical, true, conflictMerge{}); err != nil {
			t.Errorf("merge: %v", err)
		}
	}))
	told := noticeSink{}
	if _, err := issues.NewService(issues.NewStore(hooked), catalog.NewItemRepository(hooked), nil).DeliverNotifications(ctx, told, 100); err != nil {
		t.Fatal(err)
	}
	if !merged {
		t.Fatal("the reply's notice was not picked up")
	}
	if got := told[reply.ID]; len(got) != 1 || got[0].ReportID != mine.Report.ID || got[0].Issue.ContentID != canonical || got[0].Activity.IssueID != got[0].Issue.ID {
		t.Error("the reporter must get one notice for the reply on the surviving movie")
	}
}

// Two films are corrected to the same match, but the first leaves the catalog
// before the second correction. Its issue still has the first film's old name.
// Each case runs both Identify requests and reads the persisted reports.
func TestJoinedReportsAfterSecondCorrectionDB(t *testing.T) {
	for _, mode := range []string{"both reports", "first withdrawn", "retry after rename", "withdrawn with old edit"} {
		t.Run(mode, func(t *testing.T) {
			testSecondCorrection(t, mode)
		})
	}
}

func testSecondCorrection(t *testing.T, mode string) {
	t.Helper()
	withdrawn := mode == "first withdrawn" || mode == "withdrawn with old edit"
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	reporters := newIssueReporters(t, pool)
	suffix := strconv.FormatUint(uint64(uuid.New().ID()), 10)
	id := "73" + suffix
	target := "movie-tmdb-" + id
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, target)
	})
	var reports [2]issues.ReportView
	for viewer, title := range []string{"First film", "Second film"} {
		tmdb := strconv.Itoa(71+viewer) + suffix
		from := "movie-tmdb-" + tmdb
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, from) })
		if err := f.items.Upsert(ctx, &models.MediaItem{ContentID: from, Type: "movie", Title: title, Status: "matched", TmdbID: tmdb, DefaultMetadataLanguage: "en"}); err != nil {
			t.Fatal(err)
		}
		if err := f.providerIDs.ReplaceByContentID(ctx, from, map[string]string{"tmdb": tmdb}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, from, insertTestFolder(t, pool, "movies")); err != nil {
			t.Fatal(err)
		}
		reports[viewer] = reporters.report(t, viewer, issues.KindMovie, from)
		if viewer == 1 && mode == "retry after rename" {
			// A failure between the two commits leaves the ID renamed but
			// the catalog still naming the old film.
			if err := f.service.renameContentID(ctx, from, target, false); err != nil {
				t.Fatal(err)
			}
			from = target
		}
		provider := &remoteStubProvider{slug: "tmdb", metadata: &MetadataResult{
			HasMetadata: true, Title: "Correct film", Year: 2021, ProviderIDs: map[string]string{"tmdb": id},
		}}
		result, err := f.service.ProcessWithProviders(ctx, ProcessRequest{
			ContentID: from, ProviderIDs: map[string]string{"tmdb": id}, Language: "en", Mode: ModeIdentify,
		}, []Provider{provider})
		if err != nil || result == nil || result.ContentID != target {
			t.Fatalf("identify %s = %+v, %v, want %s", from, result, err, target)
		}
		if viewer == 0 {
			if withdrawn {
				// A filed tracker copy keeps the issue after its last report goes.
				if mode == "withdrawn with old edit" {
					if _, err := pool.Exec(ctx, `UPDATE media_issues SET provider_ids = jsonb_build_object('tmdb', $2::text), title_snapshot = 'Old edit' WHERE id = $1`, reports[0].Issue.ID, id); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := pool.Exec(ctx, `UPDATE media_issues SET tracker_state = 'sent', external_id = 'ext-' || id WHERE id = $1`, reports[0].Issue.ID); err != nil {
					t.Fatal(err)
				}
				if err := reporters.service.Withdraw(ctx, reporters.viewers[0], reports[0].Report.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, target); err != nil {
				t.Fatal(err)
			}
		}
	}
	if withdrawn {
		got := reporters.readable(t, 1, reports[1], target).Issue
		if got.ReportCount != 1 || got.Title != "Correct film" {
			t.Errorf("sole remaining report on %q, want the corrected film", got.Title)
		}
		return
	}
	for viewer := range reports {
		got := reporters.readable(t, viewer, reports[viewer], target).Issue
		if got.ReportCount != 2 || got.Title != "Correct film" || got.Year == nil || *got.Year != 2021 || got.ProviderIDs["tmdb"] != id {
			t.Errorf("report %d after the second correction has %d reports and snapshot %+v, want both on the corrected film", viewer, got.ReportCount, got.Snapshot)
		}
	}
}

// A read must not mix one film's report with another film's replies. If the
// source disappears during the read the viewer can only see a receipt.
func TestReportTimelineDuringMoveDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	reporters := newIssueReporters(t, pool)
	from, to := insertIssueTestMovies(t, pool)
	report := reporters.report(t, 0, issues.KindMovie, from)
	moved := false
	hooked := smallPool(t, 2, queryHook(func(sql string, _ []any) {
		if moved || !strings.Contains(sql, "FROM media_issue_activity a") {
			return
		}
		moved = true
		if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, from, to, true, conflictMerge{}); err != nil {
			t.Errorf("move: %v", err)
			return
		}
		if _, err := reporters.service.AdminReply(ctx, issues.Admin{UserID: reporters.viewers[1].UserID}, report.Issue.ID, "", "On the new film."); err != nil {
			t.Errorf("reply: %v", err)
		}
	}))
	reader := issues.NewService(issues.NewStore(hooked), catalog.NewItemRepository(hooked), nil)
	got, err := reader.Get(ctx, reporters.viewers[0], report.Report.ID)
	if err != nil || !moved {
		t.Fatalf("read during move: moved=%v, err=%v", moved, err)
	}
	if !got.Receipt || len(got.Activity) != 0 {
		t.Error("the read that started on the removed film must return only a receipt")
	}
	if current := reporters.readable(t, 0, report, to); len(current.Activity) != 1 {
		t.Errorf("after the move got %d replies, want one", len(current.Activity))
	}
}

// The issue ID survives the move, but a reporter's write must still refer to
// the title that was checked. A retry checks the new title.
func TestReportWriteDuringMoveDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	for _, action := range []string{"comment", "resolve", "restricted survivor"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			reporters := newIssueReporters(t, pool)
			from, to := insertIssueTestMovies(t, pool)
			target := from
			if action == "restricted survivor" {
				target = to
				if _, err := pool.Exec(ctx, `UPDATE media_items SET custom_tags = ARRAY['hidden'] WHERE content_id = $1`, from); err != nil {
					t.Fatal(err)
				}
				reporters.report(t, 1, issues.KindMovie, from)
			}
			report := reporters.report(t, 0, issues.KindMovie, target)
			viewer := reporters.viewers[0]
			viewer.Access.MaturityLimits = viewer.Access.WithExcludedTags([]string{"hidden"})
			moved := false
			hooked := smallPool(t, 2, queryHook(func(sql string, _ []any) {
				if moved || !strings.Contains(sql, "pg_advisory_xact_lock") {
					return
				}
				moved = true
				if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, from, to, true, conflictMerge{}); err != nil {
					t.Errorf("move: %v", err)
				}
			}))
			writer := issues.NewService(issues.NewStore(hooked), catalog.NewItemRepository(hooked), nil)
			var err error
			if action == "comment" {
				_, err = writer.Comment(ctx, viewer, report.Report.ID, "Old movie.", false)
			} else {
				_, err = writer.Resolve(ctx, viewer, report.Report.ID)
			}
			if !moved || !errors.Is(err, issues.ErrNotFound) {
				t.Errorf("write during move: moved=%v, err=%v, want the old target refused", moved, err)
			}
			if got := reporters.readable(t, 0, report, to); got.Issue.Status != issues.StatusOpen || len(got.Activity) != 0 {
				t.Error("a write on the old movie changed the new one")
			}
		})
	}
}

// The ID a scan would give the moved episode already belongs to a different
// one. When the old show returns, its episode must not inherit the report.
func TestAmbiguousEpisodeReportStaysAReceiptDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	r := newIssueReporters(t, pool)
	source, _, _ := insertRenumberTestSeries(t, pool, 630_000_000, "Source")
	target, tvdb, _ := insertRenumberTestSeries(t, pool, 730_000_000, "Target")
	addToLibrary(t, pool, source, "", 1, true)
	addToLibrary(t, pool, target, "", 1, true)
	season, episode := composedChildren(t, source, 1, 1)
	takenSeason, taken := composedChildren(t, target, 1, 1)
	insertIssueTestEpisode(t, pool, source, season, episode, 1, 1)
	insertIssueTestEpisode(t, pool, target, takenSeason, taken, 1, 2)
	report := r.report(t, 0, issues.KindEpisode, episode)
	if _, _, err := identifyMoveService(pool).reanchorContentID(ctx, source, contentid.ProviderIDs{Tvdb: tvdb}, "series", false); err != nil {
		t.Fatal(err)
	}
	if err := catalog.NewItemRepository(pool).Upsert(ctx, &models.MediaItem{ContentID: source, Type: "series", Title: "Original show", Status: "matched"}); err != nil {
		t.Fatal(err)
	}
	addToLibrary(t, pool, source, "", 1, true)
	insertIssueTestEpisode(t, pool, source, season, episode, 1, 1)
	if got, err := r.service.Get(ctx, r.viewers[0], report.Report.ID); err != nil || !got.Receipt {
		t.Fatalf("after the old episode returns: receipt=%v, error=%v", got.Receipt, err)
	}
	if fresh := r.report(t, 1, issues.KindEpisode, episode); fresh.Issue.ID == report.Issue.ID {
		t.Error("a report on the original show joined a report moved away from it")
	}
}

// A correction replaces the episode details too. A reported legacy episode
// without a file needs to keep its row just as one with watch progress does.
func TestCorrectedEpisodeReportsDB(t *testing.T) {
	ctx := t.Context()
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	r := newIssueReporters(t, pool)
	from, tvdb, nonce := insertRenumberTestSeries(t, pool, 640_000_000, "Old show")
	addToLibrary(t, pool, from, "", 1, true)
	if err := f.providerIDs.ReplaceByContentID(ctx, from, map[string]string{"tvdb": tvdb}); err != nil {
		t.Fatal(err)
	}
	episode := "legacy-episode-" + uuid.NewString()
	insertIssueTestEpisode(t, pool, from, "legacy-season-"+uuid.NewString(), episode, 1, 1)
	if _, err := pool.Exec(ctx, `UPDATE episodes SET title='Old pilot', tmdb_id='789' WHERE content_id=$1`, episode); err != nil {
		t.Fatal(err)
	}
	emptySeason := "old-season-" + uuid.NewString()
	insertIssueTestEpisode(t, pool, from, emptySeason, "old-episode-"+uuid.NewString(), 2, 1)
	seasonReport := r.report(t, 0, issues.KindSeason, emptySeason)
	report := r.report(t, 0, issues.KindEpisode, episode)
	r.report(t, 1, issues.KindEpisode, episode)
	to := f.identify(t, from, strconv.FormatInt(740_000_000+nonce, 10))
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, to) })
	r.readable(t, 0, seasonReport, emptySeason)
	got := r.readable(t, 0, report, episode).Issue
	if got.SeriesContentID != to || got.EpisodeTitle == "Old pilot" || got.EpisodeProviderIDs["tmdb"] == "789" {
		t.Errorf("after the correction the episode still describes the old show: %+v", got.Snapshot)
	}
	f.identify(t, to, strconv.FormatInt(740_000_000+nonce, 10))
	if again := r.readable(t, 0, report, episode).Issue; again.Revision != got.Revision {
		t.Error("confirming the same match changed the issue's revision")
	}
}

// Dispatch skips the delivery if its title disappears after the access
// check. The notice must be retried against the current issue.
type movingNoticeSink struct {
	noticeSink
	move func()
}

func (s *movingNoticeSink) NotifyReporter(ctx context.Context, n issues.ReporterNotice) error {
	if s.move != nil {
		s.move()
		s.move = nil
		return nil
	}
	return s.noticeSink.NotifyReporter(ctx, n)
}

func TestReplyNoticeRetriedWhenTitleMovesAtDispatchDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	r := newIssueReporters(t, pool)
	from, to := insertIssueTestMovies(t, pool)
	report := r.report(t, 0, issues.KindMovie, from)
	reply, err := r.service.AdminReply(ctx, issues.Admin{UserID: r.viewers[1].UserID}, report.Issue.ID, report.Report.ID, "Checking.")
	if err != nil {
		t.Fatal(err)
	}
	sink := &movingNoticeSink{noticeSink: noticeSink{}, move: func() {
		if _, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, from, to, true, conflictMerge{}); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := r.service.DeliverNotifications(ctx, sink, 100); err != nil {
		t.Fatal(err)
	}
	if got := sink.noticeSink[reply.ID]; len(got) != 1 || got[0].Issue.ContentID != to {
		t.Error("no reply notice for the current title")
	}
}
