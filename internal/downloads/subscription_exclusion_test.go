package downloads

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// monitorFileResolver gives each episode a 10-byte file: its row in files
// (the fixture's real media_files row linked to the episode, which managed
// rows require), or fileID when files has none.
type monitorFileResolver struct {
	FileResolver
	fileID   int
	files    map[string]int
	seriesID string
}

func (f *monitorFileResolver) ListByEpisodeIDs(_ context.Context, ids []string) (map[string][]*models.MediaFile, error) {
	out := make(map[string][]*models.MediaFile, len(ids))
	for _, id := range ids {
		out[id] = []*models.MediaFile{f.file(id)}
	}
	return out, nil
}

func (f *monitorFileResolver) GetByEpisodeID(_ context.Context, id string) ([]*models.MediaFile, error) {
	return []*models.MediaFile{f.file(id)}, nil
}

func (f *monitorFileResolver) file(episodeID string) *models.MediaFile {
	id, ok := f.files[episodeID]
	if !ok {
		id = f.fileID
	}
	return &models.MediaFile{ID: id, ContentID: f.seriesID, EpisodeID: episodeID, FileSize: 10}
}

type monitorFixture struct {
	managedFixture
	svc      *Service
	files    *monitorFileResolver
	subRepo  *SubscriptionRepository
	pager    *syncEpisodePager
	monitor  *Subscription
	seriesID string
	episodes []string
}

// seedMonitorFixture seeds a real-schema account whose device monitors a
// three-episode series (10 bytes per episode) with the given options.
func seedMonitorFixture(t *testing.T, maxStorageBytes int64, deleteWatched bool) monitorFixture {
	t.Helper()
	f := seedManagedFixture(t)
	ctx := context.Background()
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, `DELETE FROM user_watch_progress WHERE user_id = $1`, f.userID)
	})
	seriesID := f.contentID
	fx := monitorFixture{managedFixture: f, seriesID: seriesID, pager: &syncEpisodePager{}}
	files := &monitorFileResolver{fileID: f.fileID, files: map[string]int{}, seriesID: seriesID}
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("%s-ep-%d", seriesID, i)
		fx.episodes = append(fx.episodes, id)
		fx.pager.rows = append(fx.pager.rows, &models.Episode{ContentID: id, SeriesID: seriesID, SeasonNumber: 1, EpisodeNumber: i})
		files.files[id] = f.episodeFile(t, id)
	}
	fx.files = files
	user := fakeUserRepo{&models.User{ID: f.userID, DownloadAllowed: new(true)}}
	fx.svc = NewService(f.repo, nil, nil, files, createItemResolver{}, fx.pager, user, &syncAccess{}, nil, &config.DownloadConfig{Enabled: true})
	fx.subRepo = NewSubscriptionRepository(f.pool)
	fx.svc.SetSubscriptions(fx.subRepo)
	fx.svc.SetProgressStores(pgstore.NewPostgresProvider(f.pool))
	monitor, err := fx.subRepo.CreateOrGet(ctx, &Subscription{
		ID: "monitor-" + seriesID, UserID: f.userID, ProfileID: f.profileA, DeviceID: f.deviceA, SeriesID: seriesID,
		Mode: SubModeAll, DeleteWatched: deleteWatched, MaxStorageBytes: maxStorageBytes,
	})
	if err != nil {
		t.Fatalf("create monitor: %v", err)
	}
	fx.monitor = monitor
	return fx
}

func (fx monitorFixture) sync(t *testing.T) int {
	t.Helper()
	n, err := fx.svc.SyncSubscriptions(context.Background(), fx.userID, fx.profileA, fx.deviceA, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return n
}

func (fx monitorFixture) syncPage(t *testing.T) int {
	t.Helper()
	page, err := fx.svc.SyncSubscriptionPage(context.Background(), fx.userID, fx.profileA, fx.deviceA, fx.monitor.ID, nil, 100, catalog.AccessFilter{}, func(*Subscription) error { return nil })
	if err != nil {
		t.Fatalf("sync page: %v", err)
	}
	return page.Registered
}

func (fx monitorFixture) entry(t *testing.T, episodeID string) *Download {
	t.Helper()
	row, err := fx.repo.GetManagedEntry(context.Background(), fx.userID, fx.profileA, fx.deviceA, fx.seriesID, episodeID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("get managed entry %s: %v", episodeID, err)
	}
	return row
}

func (fx monitorFixture) deleteEpisode(t *testing.T, episodeID string) {
	t.Helper()
	row := fx.entry(t, episodeID)
	if row == nil {
		t.Fatalf("episode %s is not registered", episodeID)
		return
	}
	if err := fx.svc.Delete(context.Background(), fx.userID, fx.profileA, fx.deviceA, row.ID, catalog.AccessFilter{}); err != nil {
		t.Fatalf("delete %s: %v", episodeID, err)
	}
}

// An empty catalog leaves the monitor without a season until the first
// sync that sees files. Backfilling old seasons must not fill the device.
func TestLatestSeasonMonitorBeforeFirstEpisodeDB(t *testing.T) {
	fx := seedMonitorFixture(t, 0, false)
	ctx := t.Context()
	if _, err := fx.pool.Exec(ctx, `UPDATE download_subscriptions SET mode = 'latest_season', target_season = NULL WHERE id = $1`, fx.monitor.ID); err != nil {
		t.Fatal(err)
	}
	rows := fx.pager.rows
	fx.pager.rows = nil
	if n := fx.syncPage(t); n != 0 {
		t.Fatalf("empty monitor registered %d episodes", n)
	}
	rows[0].SeasonNumber, rows[1].SeasonNumber, rows[2].SeasonNumber = 0, 1, 8
	fx.pager.rows = rows
	if n := fx.syncPage(t); n != 1 || fx.entry(t, fx.episodes[2]) == nil {
		t.Fatalf("first sync registered %d episodes, want only season 8", n)
	}
	stored, err := fx.subRepo.GetByID(ctx, fx.monitor.ID, fx.userID, fx.profileA, fx.deviceA)
	if err != nil || stored.TargetSeason == nil || *stored.TargetSeason != 8 {
		t.Fatalf("monitor did not keep season 8: %+v, %v", stored, err)
	}
	rows[1].SeasonNumber = 9
	if n := fx.sync(t); n != 1 || fx.entry(t, fx.episodes[1]) == nil || fx.entry(t, fx.episodes[0]) != nil {
		t.Fatalf("next sync registered %d episodes, want only season 9", n)
	}

	// A sync that saves the season while an edit waits for the lock must not
	// lose it: with If-Match: *, the edit's guard passes on both reads.
	if _, err := fx.pool.Exec(ctx, `UPDATE download_subscriptions SET target_season = NULL WHERE id = $1`, fx.monitor.ID); err != nil {
		t.Fatal(err)
	}
	synced := false
	edited, err := fx.svc.UpdateSubscriptionMonitor(ctx, fx.userID, fx.profileA, fx.deviceA, fx.monitor.ID, SubscriptionPatch{DeleteWatched: new(true)}, catalog.AccessFilter{}, func(*Subscription) error {
		if !synced {
			synced = true
			fx.syncPage(t)
		}
		return nil
	})
	if err != nil || edited.TargetSeason == nil || *edited.TargetSeason != 9 {
		t.Fatalf("edit did not keep season 9: %+v, %v", edited, err)
	}
}

// TestMonitorSyncKeepsDeletedEpisodesDeletedPostgres is the guardrail for
// sync -> delete -> sync: a deleted episode must not be registered again.
func TestMonitorSyncKeepsDeletedEpisodesDeletedPostgres(t *testing.T) {
	t.Run("uncapped", func(t *testing.T) {
		fx := seedMonitorFixture(t, 0, false)
		if n := fx.sync(t); n != 3 {
			t.Fatalf("first sync registered %d, want 3", n)
		}
		fx.deleteEpisode(t, fx.episodes[0])
		n := fx.sync(t)
		t.Logf("uncapped: registered after delete = %d", n)
		if n != 0 || fx.entry(t, fx.episodes[0]) != nil {
			t.Fatalf("sync after delete registered %d (deleted episode back: %v), want 0", n, fx.entry(t, fx.episodes[0]) != nil)
		}
		// The native paged sync applies the same exclusion.
		if n := fx.syncPage(t); n != 0 {
			t.Fatalf("paged sync after delete registered %d, want 0", n)
		}
	})

	t.Run("capped", func(t *testing.T) {
		// 20 bytes admits two of the three 10-byte episodes.
		fx := seedMonitorFixture(t, 20, false)
		if n := fx.sync(t); n != 2 {
			t.Fatalf("first sync registered %d, want 2", n)
		}
		fx.deleteEpisode(t, fx.episodes[0])
		n := fx.sync(t)
		back := fx.entry(t, fx.episodes[0]) != nil
		t.Logf("capped: registered after delete = %d, deleted episode re-registered = %v", n, back)
		if back {
			t.Fatal("capped monitor spent its budget re-registering the deleted episode")
		}
		// The freed budget goes to the next episode the device has not had.
		if n != 1 || fx.entry(t, fx.episodes[2]) == nil {
			t.Fatalf("sync after delete registered %d, want 1 (episode 3)", n)
		}
	})
}
