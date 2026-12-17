package downloads

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// retryUsers answers every account as allowed to download and transcode,
// except the ones listed in denied.
type retryUsers struct{ denied map[int]bool }

func (u retryUsers) GetByID(_ context.Context, id int) (*models.User, error) {
	allowed := !u.denied[id]
	return &models.User{ID: id, Role: "user", DownloadAllowed: &allowed, DownloadTranscodeAllowed: &allowed}, nil
}

// itemAccessFor hides every title from the accounts listed in deny.
type itemAccessFor struct{ deny map[int]bool }

func (a *itemAccessFor) EnsureAccessible(_ context.Context, _ string, filter catalog.AccessFilter) error {
	if a.deny[filter.UserID] {
		return catalog.ErrItemNotFound
	}
	return nil
}

func (a *itemAccessFor) EnsureAccessibleIDs(_ context.Context, ids []string, filter catalog.AccessFilter) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = !a.deny[filter.UserID]
	}
	return out, nil
}

// retryJob is one failed job of retryFixture and the download it failed.
type retryJob struct {
	id, download string
	blocked      string // what a retry check reports for the download
}

// retryFixture holds five failed jobs, each failed with one download: one a
// retry returns, and one each that the account's download permission, the
// profile's title access, a profile gone, and the concurrent limit keep
// failed. It also holds a queued job.
type retryFixture struct {
	pool      *pgxpool.Pool
	repo      *ArtifactRepository
	fileID    int
	svc       *Service
	accessFor RetryAccess
	published []*Download
	jobs      []retryJob // retried, denied, hidden, gone, full
	queued    string
}

func newRetryFixture(t *testing.T) *retryFixture {
	t.Helper()
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := context.Background()
	f := &retryFixture{pool: pool, repo: repo, fileID: fileID}
	users := map[string]int{}
	for _, name := range []string{"retried", "denied", "hidden", "gone", "full"} {
		row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-retry-"+name))
		if err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE download_artifacts SET status = 'failed', attempts = 3, error_message = 'ffmpeg exited', completed_at = now() WHERE id = $1`, row.ID)
		t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM download_artifacts WHERE id = $1`, row.ID) })
		userID, _ := seedPreparationRequester(t, pool, fileID, row.ID, StatusFailed)
		download := requesterDownloadID(t, pool, userID)
		f.exec(t, `UPDATE downloads SET error_message = 'ffmpeg exited', revision = 4 WHERE id = $1`, download)
		users[name] = userID
		f.jobs = append(f.jobs, retryJob{id: row.ID, download: download})
	}
	f.jobs[1].blocked, f.jobs[2].blocked, f.jobs[3].blocked, f.jobs[4].blocked = RetryNotAllowed, RetryNoAccess, RetryNoAccess, RetryLimitReached
	// One web download still queued holds the full account's only slot.
	if err := NewRepository(pool).Create(ctx, &Download{
		ID: fmt.Sprintf("retry-slot-%d", time.Now().UnixNano()), UserID: users["full"], MediaFileID: fileID,
		ContentID: fileContentID(t, pool, fileID), Kind: KindQueued, Status: StatusQueued, Format: FormatOriginal,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	queued, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "hash-retry-queued"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM download_artifacts WHERE id = $1`, queued.ID) })
	f.queued = queued.ID

	m := &ArtifactManager{repo: repo, downloads: NewRepository(pool), owner: "api-test"}
	m.notify = func(_ context.Context, d *Download) { f.published = append(f.published, d) }
	f.svc = NewService(NewRepository(pool), nil, NewQuantityLimiter(NewRepository(pool), 1, 0, 0), nil, nil, nil,
		retryUsers{denied: map[int]bool{users["denied"]: true}}, &itemAccessFor{deny: map[int]bool{users["hidden"]: true}}, nil,
		&config.DownloadConfig{Enabled: true, TranscodeEnabled: true})
	f.svc.SetArtifactManager(m)
	f.accessFor = func(_ context.Context, userID int, _, _ string) (catalog.AccessFilter, error) {
		if userID == users["gone"] {
			return catalog.AccessFilter{}, ErrRetryProfileUnavailable
		}
		return catalog.AccessFilter{UserID: userID}, nil
	}
	return f
}

func (f *retryFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// listed is the failed jobs and the queued one as the preparation list
// reads them.
func (f *retryFixture) listed() []Preparation {
	items := make([]Preparation, 0, len(f.jobs)+1)
	for _, job := range f.jobs {
		items = append(items, Preparation{ArtifactID: job.id, State: PreparationFailed,
			Requesters: []PreparationRequester{{DownloadID: job.download, Status: StatusFailed}}})
	}
	return append(items, Preparation{ArtifactID: f.queued, State: PreparationQueued})
}

func TestAnnotateRetrySaysWhyEachDownloadWouldStayFailedDB(t *testing.T) {
	f := newRetryFixture(t)
	ctx := context.Background()
	items := f.listed()
	if err := f.svc.AnnotateRetry(ctx, items, f.accessFor); err != nil {
		t.Fatal(err)
	}
	for i, job := range f.jobs {
		if got := items[i].Requesters[0].RetryBlocked; got != job.blocked {
			t.Errorf("%s: retry blocked = %q, want %q", job.id, got, job.blocked)
		}
		if items[i].Retryable != (job.blocked == "") {
			t.Errorf("%s: retryable = %v, want %v", job.id, items[i].Retryable, job.blocked == "")
		}
	}
	if items[len(items)-1].Retryable {
		t.Error("a queued job reads as retryable")
	}

	// A file that left the library blocks every download that needs it,
	// before anything about the account is checked.
	f.exec(t, `UPDATE media_files SET missing_since = now() WHERE id = $1`, f.fileID)
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE media_files SET missing_since = NULL WHERE id = $1`, f.fileID)
	})
	items = f.listed()[:2]
	if err := f.svc.AnnotateRetry(ctx, items, f.accessFor); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if got := item.Requesters[0].RetryBlocked; got != RetrySourceMissing || item.Retryable {
			t.Errorf("%s with its file missing: retry blocked = %q, retryable %v; want %q, not retryable", item.ArtifactID, got, item.Retryable, RetrySourceMissing)
		}
	}
}

func TestRetryPreparationsChecksEachDownloadAsItsOwnerDB(t *testing.T) {
	f := newRetryFixture(t)
	ctx := context.Background()
	ids := []string{f.queued, "missing-job"}
	want := map[string]PreparationOutcome{f.queued: PreparationNotApplicable, "missing-job": PreparationNotFound}
	for _, job := range f.jobs {
		ids = append(ids, job.id)
		want[job.id] = PreparationNotApplicable
		if job.blocked == "" {
			want[job.id] = PreparationApplied
		}
	}
	results, err := f.svc.RetryPreparations(ctx, append(ids, f.jobs[0].id), f.accessFor)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(want) {
		t.Fatalf("results = %+v, want one per distinct id", results)
	}
	for _, r := range results {
		if r.Outcome != want[r.ArtifactID] {
			t.Errorf("%s: outcome = %s, want %s", r.ArtifactID, r.Outcome, want[r.ArtifactID])
		}
	}

	for _, job := range f.jobs {
		a, err := f.repo.GetByID(ctx, job.id)
		if err != nil {
			t.Fatal(err)
		}
		d, err := NewRepository(f.pool).GetByID(ctx, job.download)
		if err != nil {
			t.Fatal(err)
		}
		if job.blocked != "" {
			if a.Status != ArtifactFailed || d.Status != StatusFailed {
				t.Errorf("%s (%s): job %q, download %q; want both still failed", job.id, job.blocked, a.Status, d.Status)
			}
			continue
		}
		if a.Status != ArtifactQueued || a.Attempts != 0 || a.ErrorMessage != "" {
			t.Errorf("retried job: status %q, attempts %d, error %q; want queued again with attempts reset", a.Status, a.Attempts, a.ErrorMessage)
		}
		if d.Status != StatusPreparing || d.ErrorMessage != "" || d.Revision != 4 {
			t.Errorf("retried download: status %q, error %q, revision %d; want preparing, no error, revision 4", d.Status, d.ErrorMessage, d.Revision)
		}
	}
	if len(f.published) != 1 || f.published[0].ID != f.jobs[0].download {
		t.Errorf("published = %d downloads, want only the retried one", len(f.published))
	}
}
