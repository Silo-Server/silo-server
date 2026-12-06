package issues

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func issuesDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// allowAll lets every viewer open every item; denied names items nobody may
// open.
type fakeAccess struct {
	mu     sync.Mutex
	denied map[string]bool
}

func (f *fakeAccess) EnsureAccessible(_ context.Context, contentID string, _ catalog.AccessFilter) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denied[contentID] {
		return catalog.ErrItemNotFound
	}
	return nil
}

func (f *fakeAccess) EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error) {
	ok := map[string]bool{}
	for _, id := range contentIDs {
		if f.EnsureAccessible(ctx, id, filter) == nil {
			ok[id] = true
		}
	}
	return ok, nil
}

func (f *fakeAccess) deny(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denied == nil {
		f.denied = map[string]bool{}
	}
	f.denied[id] = true
}

type fixture struct {
	pool    *pgxpool.Pool
	svc     *Service
	access  *fakeAccess
	movieID string
	fileIDs []int
}

func newFixture(t *testing.T, versions int) *fixture {
	t.Helper()
	pool := issuesDB(t)
	ctx := t.Context()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	movieID := "issue-movie-" + suffix
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, "issues-"+suffix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year, tmdb_id) VALUES ($1, 'movie', 'Arrival', 2016, '329865')`, movieID); err != nil {
		t.Fatal(err)
	}
	f := &fixture{pool: pool, access: &fakeAccess{}, movieID: movieID}
	for i := range versions {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, resolution, edition_raw)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, folderID, fmt.Sprintf("/m/%s/%d.mkv", suffix, i), movieID,
			[]string{"2160p", "1080p"}[i%2], []string{"Director's Cut", ""}[i%2]).Scan(&id); err != nil {
			t.Fatal(err)
		}
		f.fileIDs = append(f.fileIDs, id)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_issues WHERE target_content_id = $1`, movieID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, movieID)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	f.svc = NewService(NewStore(pool), f.access, nil)
	return f
}

func (f *fixture) viewer(t *testing.T, label string) Viewer {
	t.Helper()
	var id int
	username := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, username).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return Viewer{UserID: id, ProfileID: "p-" + username}
}

func (f *fixture) report(category string) CreateInput {
	return CreateInput{
		SubmissionID: fmt.Sprintf("sub-%d", time.Now().UnixNano()),
		Target:       Target{Kind: KindMovie, ContentID: f.movieID},
		Category:     category,
		Description:  "Audio drifts after the first scene.",
	}
}

// Reports of the same problem from servers racing each other must land on one
// issue: the partial unique index plus ON CONFLICT is what guarantees it.
func TestConcurrentReportsShareOneIssueDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	viewers := []Viewer{f.viewer(t, "a"), f.viewer(t, "b"), f.viewer(t, "c"), f.viewer(t, "d")}
	var wg sync.WaitGroup
	issueIDs := make([]string, len(viewers))
	errs := make([]error, len(viewers))
	for i, v := range viewers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
			issueIDs[i], errs[i] = view.Issue.ID, err
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if issueIDs[i] != issueIDs[0] {
			t.Fatalf("issues = %v, want one", issueIDs)
		}
	}
	detail, err := f.svc.AdminGet(ctx, issueIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Reports) != len(viewers) || detail.Issue.Version == nil || detail.Issue.Version.FileID != f.fileIDs[0] {
		t.Fatalf("detail = %d reports, version %+v; want %d reports on the sole version", len(detail.Reports), detail.Issue.Version, len(viewers))
	}
}

// One reporter never sees another's words, and the response does not reveal
// that the issue already existed.
func TestReportersStayPrivateDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	a, b := f.viewer(t, "a"), f.viewer(t, "b")
	va, err := f.svc.Create(ctx, a, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	vb, err := f.svc.Create(ctx, b, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	if va.Issue.ID != vb.Issue.ID {
		t.Fatalf("issues differ")
	}
	if _, err := f.svc.Comment(ctx, b, vb.Report.ID, "Only on my TV.", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AdminReply(ctx, Admin{UserID: a.UserID}, va.Issue.ID, "", "Looking into it."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(ctx, a, vb.Report.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a reading b's report = %v, want not found", err)
	}
	got, err := f.svc.Get(ctx, a, va.Report.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, act := range got.Activity {
		if act.Body == "Only on my TV." {
			t.Fatalf("a sees b's comment")
		}
	}
	if len(got.Activity) != 1 || got.Activity[0].Body != "Looking into it." {
		t.Fatalf("a's activity = %+v, want the admin reply only", got.Activity)
	}
	// b's reopen reaches a, but must not read as a's own.
	if _, err := f.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, va.Issue.ID, StatusResolved, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Reopen(ctx, b, vb.Report.ID); err != nil {
		t.Fatal(err)
	}
	if got, err = f.svc.Get(ctx, a, va.Report.ID); err != nil {
		t.Fatal(err)
	}
	if last := got.Activity[len(got.Activity)-1]; last.StatusTo != StatusOpen || last.AuthorKind == AuthorReporter {
		t.Fatalf("a sees b's reopen as %+v, want it credited to the system", last)
	}
}

func TestReplayQuotaAndReuseDB(t *testing.T) {
	f := newFixture(t, 2)
	ctx := t.Context()
	v := f.viewer(t, "q")
	in := f.report(CategoryVideo)
	first, err := f.svc.Create(ctx, v, in)
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.svc.Create(ctx, v, in)
	if err != nil || again.Report.ID != first.Report.ID {
		t.Fatalf("replay = %v, %v; want report %s", again.Report.ID, err, first.Report.ID)
	}
	reused := in
	reused.Category = CategorySubtitles
	if _, err := f.svc.Create(ctx, v, reused); !errors.Is(err, ErrSubmissionReuse) {
		t.Fatalf("reused submission = %v, want ErrSubmissionReuse", err)
	}
	// The report's own words count too, not only the problem it joins.
	reworded := in
	reworded.Description = "Something else entirely."
	if _, err := f.svc.Create(ctx, v, reworded); !errors.Is(err, ErrSubmissionReuse) {
		t.Fatalf("reused submission with new words = %v, want ErrSubmissionReuse", err)
	}
	// So does the playback session it names, even one whose context wasn't kept.
	replayed := in
	replayed.PlaybackSessionID = "another-session"
	if _, err := f.svc.Create(ctx, v, replayed); !errors.Is(err, ErrSubmissionReuse) {
		t.Fatalf("reused submission from another playback session = %v, want ErrSubmissionReuse", err)
	}
	// Two versions: with no version named, the report covers all versions.
	if first.Issue.Version != nil {
		t.Fatalf("version = %+v, want all versions", first.Issue.Version)
	}
	// Fill the quota with distinct problems.
	if _, err := f.pool.Exec(ctx, `UPDATE media_issues SET status = 'resolved' WHERE id = $1`, first.Issue.ID); err != nil {
		t.Fatal(err)
	}
	for i := range MaxOpenReportsPerAccount {
		other := f.viewer(t, "o")
		movie := fmt.Sprintf("%s-q%d", f.movieID, i)
		if _, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Q')`, movie); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_issues WHERE target_content_id = $1`, movie)
			_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, movie)
		})
		_ = other
		r := f.report(CategoryVideo)
		r.Target.ContentID = movie
		if _, err := f.svc.Create(ctx, v, r); err != nil {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	if _, err := f.svc.Create(ctx, v, f.report(CategoryAudio)); !errors.Is(err, ErrQuota) {
		t.Fatalf("over quota = %v, want ErrQuota", err)
	}
	// The replay still answers once the quota is full.
	if again, err := f.svc.Create(ctx, v, in); err != nil || again.Report.ID != first.Report.ID {
		t.Fatalf("replay at quota = %v, %v", again.Report.ID, err)
	}
	// Reopening a closed report would be one open report too many.
	if _, err := f.svc.Reopen(ctx, v, first.Report.ID); !errors.Is(err, ErrQuota) {
		t.Fatalf("reopen at quota = %v, want ErrQuota", err)
	}
}

// Deleting a profile removes its reports, which changes the issues they
// were on: an ETag read before no longer applies.
func TestPurgedReportBumpsRevisionDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	a, b := f.viewer(t, "a"), f.viewer(t, "b")
	va, err := f.svc.Create(ctx, a, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, b, f.report(CategoryAudio)); err != nil {
		t.Fatal(err)
	}
	before, err := f.svc.AdminGet(ctx, va.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.PurgeProfile(ctx, b.UserID, b.ProfileID); err != nil {
		t.Fatal(err)
	}
	after, err := f.svc.AdminGet(ctx, va.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Issue.Revision <= before.Issue.Revision || len(after.Reports) != 1 {
		t.Fatalf("after the purge: revision %d -> %d, %d reports; want a newer revision and one report",
			before.Issue.Revision, after.Issue.Revision, len(after.Reports))
	}
}

func TestStatusRulesDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	a, b := f.viewer(t, "a"), f.viewer(t, "b")
	va, err := f.svc.Create(ctx, a, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, b, f.report(CategoryAudio)); err != nil {
		t.Fatal(err)
	}
	// With another reporter on it, "fixed for me" leaves a note for the
	// admins and the issue stays open.
	if got, err := f.svc.Resolve(ctx, a, va.Report.ID); err != nil || got.Issue.Status != StatusOpen {
		t.Fatalf("reporter resolve with another reporter = %v, %v; want still open", got.Issue.Status, err)
	}
	stale := func(int64) error { return ErrStale }
	if _, err := f.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, va.Issue.ID, StatusResolved, nil, stale); !errors.Is(err, ErrStale) {
		t.Fatalf("guarded update = %v, want ErrStale", err)
	}
	note := "Replaced the file."
	resolved, err := f.svc.AdminUpdate(ctx, Admin{UserID: a.UserID}, va.Issue.ID, StatusResolved, &note, nil)
	if err != nil || resolved.Status != StatusResolved || resolved.ResolutionNote != note {
		t.Fatalf("admin resolve = %+v, %v", resolved, err)
	}
	// A new report of the same problem opens a new issue, so reopening the
	// old one would collide.
	vc, err := f.svc.Create(ctx, b, f.report(CategoryAudio))
	if err != nil || vc.Issue.ID == va.Issue.ID {
		t.Fatalf("report after resolve = %v, %v; want a new issue", vc.Issue.ID, err)
	}
	if _, err := f.svc.Reopen(ctx, a, va.Report.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("colliding reopen = %v, want ErrConflict", err)
	}
	var pending int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM media_issue_activity WHERE issue_id = $1 AND notify_state = 'pending'`, va.Issue.ID).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("pending notifications = %d, want the admin resolve only", pending)
	}
}

// A replay is compared with the version the client named, not the one the
// server filled in: leaving it out matches a report that named none, and not
// one that named it.
func TestReplayComparesTheVersionSentDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	v := f.viewer(t, "ver")
	unnamed := f.report(CategoryVideo)
	first, err := f.svc.Create(ctx, v, unnamed)
	if err != nil {
		t.Fatal(err)
	}
	if first.Issue.Version == nil {
		t.Fatal("the only version wasn't filled in")
	}
	if again, err := f.svc.Create(ctx, v, unnamed); err != nil || again.Report.ID != first.Report.ID {
		t.Fatalf("replay with the version filled in = %v, %v; want report %s", again.Report.ID, err, first.Report.ID)
	}
	named := f.report(CategoryAudio)
	named.MediaFileID = &f.fileIDs[0]
	if _, err := f.svc.Create(ctx, v, named); err != nil {
		t.Fatal(err)
	}
	named.MediaFileID = nil
	if _, err := f.svc.Create(ctx, v, named); !errors.Is(err, ErrSubmissionReuse) {
		t.Fatalf("replay leaving out the version it named = %v, want ErrSubmissionReuse", err)
	}
}

func TestReceiptAndWithdrawDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	v := f.viewer(t, "r")
	view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	f.access.deny(f.movieID)
	got, err := f.svc.Get(ctx, v, view.Report.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Receipt || got.Issue.Title != "" || got.Report.Description != "" {
		t.Fatalf("view after losing access = %+v, want a receipt", got)
	}
	if list, err := f.svc.List(ctx, v, ViewerFilter{ContentID: f.movieID}); err != nil || len(list) != 0 {
		t.Fatalf("filtering by a hidden title = %d rows, %v; want none", len(list), err)
	}
	if _, err := f.svc.Comment(ctx, v, view.Report.ID, "still broken", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("comment after losing access = %v, want not found", err)
	}
	if err := f.svc.Withdraw(ctx, v, view.Report.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.AdminGet(ctx, view.Issue.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("issue after its only report was withdrawn = %v, want deleted", err)
	}
}

// Deleting an account locks its issues before the cascade reaches their
// reports, the order an admin writer takes (issue, then report), so the two
// wait for each other instead of deadlocking.
func TestAccountDeletionLocksIssuesFirstDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	// The account joined someone else's issue: clearing opened_by_user_id
	// would otherwise lock the issue before the reports anyway.
	if _, err := f.svc.Create(ctx, f.viewer(t, "first"), f.report(CategoryAudio)); err != nil {
		t.Fatal(err)
	}
	v := f.viewer(t, "gone")
	view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	admin, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Rollback(context.Background()) }()
	if _, err := admin.Exec(ctx, `SELECT 1 FROM media_issues WHERE id = $1 FOR UPDATE`, view.Issue.ID); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, v.UserID)
		deleted <- err
	}()
	// Wait until the deletion is blocked on a lock.
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting bool
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE query LIKE 'DELETE FROM users WHERE id = $1%' AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the account deletion never waited for the issue lock")
		case <-tick.C:
		}
	}
	// The report is still free: the deletion waits on the issue, not holding
	// the report the way an admin writer would need it next.
	if _, err := admin.Exec(ctx, `SELECT 1 FROM media_issue_reports WHERE id = $1 FOR UPDATE NOWAIT`, view.Report.ID); err != nil {
		t.Fatalf("report locked by the waiting account deletion: %v", err)
	}
	if err := admin.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatalf("account deletion: %v", err)
	}
}

// flakySink records who it told and fails one reporter's notice once. Like
// the notifier's per-recipient delivery key, telling someone again is a
// no-op.
type flakySink struct {
	failUser int
	failed   bool
	told     []int
	calls    []int
}

func (s *flakySink) CanOpen(context.Context, int, string, string) (bool, error) { return true, nil }

func (s *flakySink) NotifyReporter(_ context.Context, n ReporterNotice) error {
	s.calls = append(s.calls, n.UserID)
	if n.UserID == s.failUser && !s.failed {
		s.failed = true
		return errors.New("push service unavailable")
	}
	if !slices.Contains(s.told, n.UserID) {
		s.told = append(s.told, n.UserID)
	}
	return nil
}

// A reporter who can't be told doesn't hold back the ones after them, and
// the retry goes on from the failure, so everyone is told once.
func TestNoticeGoesOnWhereItStoppedDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	var issueID string
	var reporters []int
	for _, label := range []string{"a", "b", "c"} {
		v := f.viewer(t, label)
		view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
		if err != nil {
			t.Fatal(err)
		}
		issueID = view.Issue.ID
		reporters = append(reporters, v.UserID)
	}
	slices.Sort(reporters)
	admin := f.viewer(t, "admin")
	if _, err := f.svc.AdminReply(ctx, Admin{UserID: admin.UserID, ProfileID: admin.ProfileID}, issueID, "", "Looking into it."); err != nil {
		t.Fatal(err)
	}
	sink := &flakySink{failUser: reporters[1]}
	if _, err := f.svc.DeliverNotifications(ctx, sink, 10); err == nil {
		t.Fatal("first pass: want the failed send reported")
	}
	if want := []int{reporters[0], reporters[2]}; !slices.Equal(sink.told, want) {
		t.Fatalf("first pass told %v, want %v: the failure held back the reporters after it", sink.told, want)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_issue_activity SET notify_after = now() WHERE issue_id = $1 AND notify_state = 'pending'`, issueID); err != nil {
		t.Fatal(err)
	}
	sink.calls = nil
	if _, err := f.svc.DeliverNotifications(ctx, sink, 10); err != nil {
		t.Fatal(err)
	}
	if want := reporters[1:]; !slices.Equal(sink.calls, want) {
		t.Fatalf("retry sent to %v, want %v: it starts at the failure", sink.calls, want)
	}
	if want := []int{reporters[0], reporters[2], reporters[1]}; !slices.Equal(sink.told, want) {
		t.Fatalf("told %v, want %v, each once", sink.told, want)
	}
	var state string
	if err := f.pool.QueryRow(ctx, `SELECT notify_state FROM media_issue_activity WHERE issue_id = $1 AND kind = 'comment'`, issueID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "done" {
		t.Fatalf("notice state %s, want done", state)
	}
}

// A reporter's comments on one report are bounded, and while reporting is
// turned off the reporter side answers nothing.
func TestCommentLimitDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	v := f.viewer(t, "c")
	view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_issue_activity (id, issue_id, kind, audience, report_id, author_kind, body)
		SELECT 'c-' || $1 || '-' || n, $2, 'comment', 'report', $1, 'reporter', 'Still broken.'
		FROM generate_series(1, $3::integer) n`, view.Report.ID, view.Issue.ID, MaxCommentsPerReport); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Comment(ctx, v, view.Report.ID, "One more.", false); !errors.Is(err, ErrCommentLimit) {
		t.Fatalf("comment past the limit = %v, want ErrCommentLimit", err)
	}
	t.Cleanup(func() {
		on := true
		_, _ = f.svc.UpdateSettings(context.Background(), SettingsUpdate{Enabled: &on}, nil)
	})
	off := false
	if _, err := f.svc.UpdateSettings(ctx, SettingsUpdate{Enabled: &off}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Comment(ctx, v, view.Report.ID, "Hello?", false); !errors.Is(err, ErrDisabled) {
		t.Fatalf("comment with reporting off = %v, want ErrDisabled", err)
	}
	// Turning it off takes the reporter side away entirely, reads included.
	if _, err := f.svc.Get(ctx, v, view.Report.ID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("read with reporting off = %v, want ErrDisabled", err)
	}
	if _, err := f.svc.List(ctx, v, ViewerFilter{}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("list with reporting off = %v, want ErrDisabled", err)
	}
	if err := f.svc.Withdraw(ctx, v, view.Report.ID); !errors.Is(err, ErrDisabled) {
		t.Fatalf("withdraw with reporting off = %v, want ErrDisabled", err)
	}
}

// What an account's reporting leaves in a day is bounded, and a refused write
// leaves nothing behind.
func TestDailyReporterLimitDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	v := f.viewer(t, "d")
	view, err := f.svc.Create(ctx, v, f.report(CategoryAudio))
	if err != nil {
		t.Fatal(err)
	}
	// The issue it opened and these comments reach the limit exactly.
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_issue_activity (id, issue_id, kind, audience, report_id, author_kind, author_user_id, body)
		SELECT 'd-' || $1 || '-' || n, $2, 'comment', 'report', $1, 'reporter', $3, 'Still broken.'
		FROM generate_series(1, $4::integer) n`, view.Report.ID, view.Issue.ID, v.UserID, MaxDailyReporterWrites-1); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Comment(ctx, v, view.Report.ID, "One more.", false)
	limit, ok := errors.AsType[*DailyLimitError](err)
	if !ok || limit.RetryAfter <= 0 || limit.RetryAfter > 24*time.Hour {
		t.Fatalf("comment past the daily limit = %v, want ErrDailyLimit with the time until the oldest write ages out", err)
	}
	if _, err := f.svc.Create(ctx, v, f.report(CategorySubtitles)); !errors.Is(err, ErrDailyLimit) {
		t.Fatalf("new issue past the daily limit = %v, want ErrDailyLimit", err)
	}
	var comments, issues int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM media_issue_activity WHERE report_id = $1),
		(SELECT count(*) FROM media_issues WHERE opened_by_user_id = $2)`, view.Report.ID, v.UserID).Scan(&comments, &issues); err != nil {
		t.Fatal(err)
	}
	if comments != MaxDailyReporterWrites-1 || issues != 1 {
		t.Fatalf("after refusals: %d comments, %d issues; want %d and 1", comments, issues, MaxDailyReporterWrites-1)
	}
}

// A season the catalog serves from its episodes alone is reported under the
// catalog's id spelling, and a retry spelled as the client sent it answers
// the first report.
func TestSyntheticSeasonReportDB(t *testing.T) {
	f := newFixture(t, 1)
	ctx := t.Context()
	seriesID := "issue-series-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Severance')`, seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number) VALUES ($1, $2, 3, 1), ($3, $2, 100, 1)`,
		seriesID+"-e1", seriesID, seriesID+"-e100"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM media_issues WHERE series_content_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	v := f.viewer(t, "a")
	in := f.report(CategoryVideo)
	in.Target = Target{Kind: KindSeason, ContentID: seriesID + "-S3"}
	first, err := f.svc.Create(ctx, v, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.Issue.ContentID != seriesID+"-S03" {
		t.Fatalf("issue target = %q, want the catalog's spelling", first.Issue.ContentID)
	}
	again, err := f.svc.Create(ctx, v, in)
	if err != nil || again.Report.ID != first.Report.ID {
		t.Fatalf("retry = %q, %v; want the first report %q", again.Report.ID, err, first.Report.ID)
	}
	// It lists as openable while its episodes last, and as a receipt after.
	listed := func(id string) ReportView {
		list, err := f.svc.List(ctx, v, ViewerFilter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range list {
			if r.Report.ID == id {
				return r
			}
		}
		t.Fatalf("report %s not listed", id)
		return ReportView{}
	}
	if listed(first.Report.ID).Receipt {
		t.Fatal("synthetic season listed as a receipt while its episodes are in the catalog")
	}
	// A three-digit season keeps all its digits.
	hundredth := f.report(CategoryAudio)
	hundredth.Target = Target{Kind: KindSeason, ContentID: seriesID + "-S100"}
	view, err := f.svc.Create(ctx, v, hundredth)
	if err != nil {
		t.Fatal(err)
	}
	if listed(view.Report.ID).Receipt {
		t.Fatal("season 100 listed as a receipt while its episodes are in the catalog")
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM episodes WHERE series_id = $1`, seriesID); err != nil {
		t.Fatal(err)
	}
	if !listed(first.Report.ID).Receipt {
		t.Fatal("synthetic season with no episodes left listed as openable")
	}
}

func TestAdminGetFilesAndFoldersDB(t *testing.T) {
	f := newFixture(t, 2)
	v := f.viewer(t, "files")
	assertAdminMovieFiles(t, f, v)
	assertAdminSeriesAndSeasonFolders(t, f, v)
}

func assertAdminMovieFiles(t *testing.T, f *fixture, v Viewer) {
	t.Helper()
	ctx := t.Context()

	// 1. All-versions report on a multi-version movie returns every present file.
	allRep, err := f.svc.Create(ctx, v, f.report(CategoryVersion))
	if err != nil {
		t.Fatal(err)
	}
	allDetail, err := f.svc.AdminGet(ctx, allRep.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(allDetail.Files) != 2 {
		t.Fatalf("all-versions files = %d, want 2", len(allDetail.Files))
	}
	for i, file := range allDetail.Files {
		if !file.Present || file.FilePath == "" || file.LibraryName == "" {
			t.Fatalf("file[%d] = %+v, want present with path and library name", i, file)
		}
	}

	// 2. Specific-version report returns that file, and falls back to its snapshotted path after deletion.
	specific := f.report(CategoryVideo)
	fid := f.fileIDs[0]
	specific.MediaFileID = &fid
	specRep, err := f.svc.Create(ctx, v, specific)
	if err != nil {
		t.Fatal(err)
	}
	specDetail, err := f.svc.AdminGet(ctx, specRep.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(specDetail.Files) != 1 || specDetail.Files[0].FileID != fid || !specDetail.Files[0].Present {
		t.Fatalf("specific files before delete = %+v", specDetail.Files)
	}
	origPath := specDetail.Files[0].FilePath
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, fid); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := f.svc.AdminGet(ctx, specRep.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterDelete.Files) != 1 || afterDelete.Files[0].FilePath != origPath || afterDelete.Files[0].Present {
		t.Fatalf("specific files after delete = %+v, want snapshotted path %q with Present=false", afterDelete.Files, origPath)
	}
}

func assertAdminSeriesAndSeasonFolders(t *testing.T, f *fixture, v Viewer) {
	t.Helper()
	ctx := t.Context()

	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	seriesID := "issue-series-folders-" + suffix
	var folderID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('series', $1) RETURNING id`, "tv-"+suffix).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', 'Severance')`, seriesID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, file_season_number, file_episode_number)
		VALUES ($1, $2, 1, 1, 1, 1), ($3, $2, 1, 2, 1, 2), ($4, $2, 0, 1, 2, 1), ($5, $2, 2, 1, 2, 2)`,
		seriesID+"-e1", seriesID, seriesID+"-e2", seriesID+"-s0e1", seriesID+"-s2e1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO media_files (media_folder_id, file_path, content_id, episode_id, observed_root_path, multi_episode_start, multi_episode_end)
		VALUES ($1, '/tv/Severance /Season 01/S01E01.mkv', $2, $3, '/tv/Severance ', NULL, NULL),
		       ($1, '/tv/Severance /Season 01/S01E02.mkv', $2, $4, '/tv/Severance ', NULL, NULL),
		       ($1, 'C:/S02E01-E02.mkv', $2, $5, '/tv/Severance ', 1, 2)`,
		folderID, seriesID, seriesID+"-e1", seriesID+"-e2", seriesID+"-s0e1"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = f.pool.Exec(bg, `DELETE FROM media_issues WHERE target_content_id = $1 OR series_content_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_files WHERE content_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM episodes WHERE series_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
		_, _ = f.pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	checkFolders := func(cat string, target Target, want string) {
		t.Helper()
		in := f.report(cat)
		in.Target = target
		rep, err := f.svc.Create(ctx, v, in)
		if err != nil {
			t.Fatal(err)
		}
		detail, err := f.svc.AdminGet(ctx, rep.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(detail.FolderPaths) != 1 || detail.FolderPaths[0] != want {
			t.Fatalf("%s FolderPaths = %q, want [%q]", target.Kind, detail.FolderPaths, want)
		}
	}
	checkFolders(CategoryMetadata, Target{Kind: KindSeries, ContentID: seriesID}, "/tv/Severance ")
	checkFolders(CategorySubtitles, Target{Kind: KindSeason, ContentID: seriesID + "-S01"}, "/tv/Severance /Season 01")
	// Season 2 is served only by a multi-episode file anchored in Specials at a Windows drive root.
	checkFolders(CategoryAudio, Target{Kind: KindSeason, ContentID: seriesID + "-S02"}, "C:/")
}
