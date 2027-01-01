package downloads

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
)

func TestMergeDuplicateDeviceDownloadsDB(t *testing.T) {
	f := seedManagedFixture(t)
	dest := f.contentID + "-canonical"
	sourceID, targetID := f.contentID+"-source-download", dest+"-download"
	for _, tc := range []struct{ source, destination, wantID string }{
		{StatusReady, StatusReady, targetID},
		{StatusReady, StatusFailed, sourceID},
		{StatusCompleted, StatusReady, sourceID},
		{StatusRevoked, StatusCompleted, targetID},
		{StatusCompleted, StatusRevoked, sourceID},
		{StatusRevoked, StatusRevoked, targetID},
	} {
		t.Run(tc.source+" into "+tc.destination, func(t *testing.T) {
			f.checkMovieMerge(t, dest, tc.source, tc.destination, tc.wantID)
		})
	}
	// Both episodes are entries of one series.
	t.Run("episodes of one series", func(t *testing.T) {
		ctx := t.Context()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		for id, status := range map[string]string{"old-episode": StatusReady, "new-episode": StatusCompleted} {
			d := f.fenceDownload(f.contentID+"-"+id, f.fileID, f.contentID, true)
			d.Status = status
			if status == StatusCompleted {
				d.CompletedAt = &d.CreatedAt
			}
			if tag, err := tx.Exec(ctx, insertDownloadSQL, downloadInsertArgs(d)...); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("insert %s: %s, %v", id, tag, err)
			}
			if _, err := tx.Exec(ctx, `UPDATE downloads SET episode_id = $2 WHERE id = $1`, d.ID, id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := reattribute.MovePairs(ctx, tx, []reattribute.IDPair{{From: "old-episode", To: "new-episode"}}); err != nil {
			t.Fatal(err)
		}
		var kept string
		if err := tx.QueryRow(ctx, `SELECT string_agg(id, ',') FROM downloads WHERE user_id = $1 AND episode_id IN ('old-episode', 'new-episode')`,
			f.userID).Scan(&kept); err != nil || kept != f.contentID+"-new-episode" {
			t.Fatalf("want only the finished copy, got %q: %v", kept, err)
		}
	})
}

func (f managedFixture) checkMovieMerge(t *testing.T, dest, fromStatus, toStatus, wantID string) {
	ctx := t.Context()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var destFile int
	if err := tx.QueryRow(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, file_size)
		VALUES ($1, $2, $3, 1024) RETURNING id`, dest, f.folderID, dest+".mkv").Scan(&destFile); err != nil {
		t.Fatal(err)
	}
	other := f.fenceDownload(f.contentID+"-other", f.fileID, f.contentID, true)
	other.ProfileID, other.DeviceID = f.profileB, f.deviceB
	source := f.fenceDownload(f.contentID+"-source-download", f.fileID, f.contentID, true)
	target := f.fenceDownload(dest+"-download", destFile, dest, true)
	source.Status, target.Status = fromStatus, toStatus
	ephemeral := f.fenceDownload(f.contentID+"-ephemeral", f.fileID, f.contentID, false)
	var revoked []string
	for _, d := range []*Download{source, target, ephemeral, other} {
		if d.Status == StatusRevoked {
			revoked = append(revoked, d.ID)
			d.Status = StatusCompleted
		}
		if d.Status == StatusCompleted {
			d.CompletedAt = &d.CreatedAt
		}
		if tag, err := tx.Exec(ctx, insertDownloadSQL, downloadInsertArgs(d)...); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("insert %s: %s, %v", d.ID, tag, err)
		}
	}
	if len(revoked) != 0 {
		query := fmt.Sprintf(revokeManagedSQL, qualifiedColumns(downloadColumns, "d"), downloadColumns)
		if _, err := tx.Exec(ctx, query, revoked, f.userID, f.profileA, f.deviceA, nil, "removed", newStorageBatchID()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reattribute.Run(ctx, tx, reattribute.Options{FromContentID: f.contentID, ToContentID: dest, WholeItem: true}); err != nil {
		t.Fatal(err)
	}
	// A revoked entry stays beside the entry the title keeps.
	wantTotal := 3 + min(1, len(revoked))
	var kept, total int
	err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE content_id = $2 AND id = ANY($3)), count(*)
		FROM downloads WHERE user_id = $1`, f.userID, dest, []string{wantID, other.ID, ephemeral.ID}).Scan(&kept, &total)
	if err != nil || kept != 3 || total != wantTotal {
		t.Fatalf("want %s, other device and ephemeral downloads under %s, got %d of %d: %v", wantID, dest, kept, total, err)
	}
	// The refresh after a merge can rename the surviving title to the ID the
	// other one had. Each pending revocation must outlast that, reach the app
	// and accept its confirmation.
	if _, err := tx.Exec(ctx, `SELECT silo_rename_content_ids(ARRAY[$1], ARRAY[$2])`, dest, f.contentID); err != nil {
		t.Fatal(err)
	}
	for _, id := range revoked {
		if _, err := tx.Exec(ctx, deleteManagedSQL, id, f.userID, f.profileA, f.deviceA); err != nil {
			t.Fatal(err)
		}
		var confirmed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM download_storage_events
			WHERE download_id = $1 AND reason = 'device_removed')`, id).Scan(&confirmed); err != nil || !confirmed {
			t.Fatalf("revocation %s confirmed = %t, %v", id, confirmed, err)
		}
	}
}

// managedFixture is the seeded data a managed-entry authorization test needs:
// one user, two profiles on that same user_id, and a device per profile.
type managedFixture struct {
	pool      *pgxpool.Pool
	repo      *Repository
	userID    int
	profileA  string
	profileB  string
	deviceA   string
	deviceB   string
	contentID string
	fileID    int
	folderID  int
}

// episodeFile seeds a present file in the fixture's folder linked to the
// fixture's title as a series and to its episode episodeID, as a scanned and
// matched episode file is, and returns its id. A download of the episode
// names the file's (series, episode) links, which registration requires.
// episodeID must be unique to the fixture (prefix it with contentID).
func (f managedFixture) episodeFile(t *testing.T, episodeID string) int {
	t.Helper()
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', $1) ON CONFLICT (content_id) DO NOTHING`,
		f.contentID,
	); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, f.contentID) })
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO episodes (content_id, series_id, season_number, episode_number)
		 VALUES ($1, $2, 1, (SELECT count(*) + 1 FROM episodes WHERE series_id = $2))`,
		episodeID, f.contentID,
	); err != nil {
		t.Fatalf("seed episode %s: %v", episodeID, err)
	}
	var fileID int
	if err := f.pool.QueryRow(ctx,
		`INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, file_size)
		 VALUES ($1, $2, $3, $4, 1024) RETURNING id`,
		f.contentID, episodeID, f.folderID, "/tmp/downloads-test-"+episodeID+".mkv",
	).Scan(&fileID); err != nil {
		t.Fatalf("seed episode file %s: %v", episodeID, err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, fileID) })
	return fileID
}

func newDownloadsTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	// Skip when the managed downloads reshape migration has not been applied.
	var col *string
	err = pool.QueryRow(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'downloads' AND column_name = 'device_id'`).Scan(&col)
	if errors.Is(err, pgx.ErrNoRows) || col == nil {
		t.Skip("downloads managed reshape migration has not been applied")
	}
	if err != nil {
		t.Fatalf("check downloads reshape: %v", err)
	}
	return pool
}

func seedManagedFixture(t *testing.T) managedFixture {
	t.Helper()
	ctx := context.Background()
	pool := newDownloadsTestPool(t)
	suffix := time.Now().UnixNano()

	var folderID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`,
		fmt.Sprintf("Downloads Test %d", suffix),
	).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}

	contentID := fmt.Sprintf("dl-content-%d", suffix)
	var fileID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_files (content_id, media_folder_id, file_path, file_size)
		 VALUES ($1, $2, $3, 1024) RETURNING id`,
		contentID, folderID, fmt.Sprintf("/tmp/downloads-test-%d.mp4", suffix),
	).Scan(&fileID); err != nil {
		t.Fatalf("seed media file: %v", err)
	}

	var userID int
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, role, download_allowed) VALUES ($1, 'user', true) RETURNING id`,
		fmt.Sprintf("dluser-%d", suffix),
	).Scan(&userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	profileA := fmt.Sprintf("dlp-a-%d", suffix)
	profileB := fmt.Sprintf("dlp-b-%d", suffix)
	for _, p := range []struct{ id, name string }{{profileA, "A"}, {profileB, "B"}} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $3)`,
			p.id, userID, p.name,
		); err != nil {
			t.Fatalf("seed profile %s: %v", p.id, err)
		}
	}

	repo := NewRepository(pool)
	deviceA := fmt.Sprintf("dev-a-%d", suffix)
	deviceB := fmt.Sprintf("dev-b-%d", suffix)
	if err := repo.EnsureDevice(ctx, userID, profileA, deviceA, "Phone A", "android"); err != nil {
		t.Fatalf("ensure device A: %v", err)
	}
	if err := repo.EnsureDevice(ctx, userID, profileB, deviceB, "Phone B", "android"); err != nil {
		t.Fatalf("ensure device B: %v", err)
	}

	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM downloads WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_devices WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, fileID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	return managedFixture{
		pool: pool, repo: repo, userID: userID,
		profileA: profileA, profileB: profileB, deviceA: deviceA, deviceB: deviceB,
		contentID: contentID, fileID: fileID, folderID: folderID,
	}
}
