package scanqueue

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/librarykind"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type catalogChanges struct {
	cache.NoopEventBus
	folders []string
}

func (c *catalogChanges) Publish(ctx context.Context, channel string, event cache.Event) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if channel == cache.ChannelCatalog && event.Type == cache.EventScanComplete {
		c.folders = append(c.folders, event.Payload)
	}
	return nil
}

type sweepMatcher struct{ libraryingest.Matcher }

func (sweepMatcher) ProcessAllByFolderAndPathPrefix(context.Context, int, string, time.Time) (int, error) {
	return 0, nil
}
func (sweepMatcher) RetryUnmatchedItemsByFolderAndPathPrefix(context.Context, int, string) (int, int, error) {
	return 0, 0, nil
}

func TestFailedTrashSweepReportsRemovalsDB(t *testing.T) {
	for _, kind := range []string{"ebooks", "audiobooks"} {
		t.Run(kind, func(t *testing.T) { checkFailedTrashSweep(t, kind, ModeLibrary) })
	}
	t.Run(ModeFile, func(t *testing.T) { checkFailedTrashSweep(t, "ebooks", ModeFile) })
}

func checkFailedTrashSweep(t *testing.T, kind, mode string) {
	ctx, pool, repo, id := openDirectRunTestRepository(t)
	folder := &models.MediaFolder{ID: id, Enabled: true, Paths: []string{t.TempDir()}}
	folder.Type, folder.BookFormats = librarykind.Current(kind, nil)
	if _, err := pool.Exec(ctx, `UPDATE media_folders SET type = $2, book_formats = $3 WHERE id = $1`, id, folder.Type, folder.BookFormats); err != nil {
		t.Fatal(err)
	}
	// A membership with no remaining files is the only change in this scan.
	book := fmt.Sprintf("removed-book-%d", id)
	if _, err := pool.Exec(ctx, `WITH book AS (
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, $3, 'Lost book', 'local', '{}') RETURNING content_id
	)
	INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT content_id, $2 FROM book`, book, id, strings.TrimSuffix(kind, "s")); err != nil {
		t.Fatal(err)
	}

	path := ""
	attempts := []int{1, 0}
	if mode == ModeFile {
		// Keep the root online so the empty-mount guard allows reconciliation.
		if err := os.WriteFile(filepath.Join(folder.Paths[0], "present.epub"), []byte("book"), 0o600); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(folder.Paths[0], "gone.epub")
		// A prior attempt marked the file missing but did not remove the membership.
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, file_modified_at, missing_since)
			VALUES ($1, $2, $3, 10, NOW(), NOW())`, book, id, path); err != nil {
			t.Fatal(err)
		}
		// The item's deletion also removes the file, so a retry has nothing to sweep.
		attempts = []int{1}
	}

	// Only the scanner's connections see a view that refuses DELETE RETURNING. Reconciliation can
	// commit, but the following statement cannot delete missing files.
	cfg := pool.Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `CREATE TEMP VIEW media_files AS SELECT * FROM public.media_files;
 CREATE RULE block_trash AS ON DELETE TO media_files DO INSTEAD NOTHING`)
		return err
	}
	scanPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer scanPool.Close()
	changes := &catalogChanges{}
	scan := scanner.NewScanner(scanner.NewFileRepository(scanPool), "ffprobe", nil, 1, true, 0)
	ingest := libraryingest.NewExecutor(scan, sweepMatcher{}, nil, nil, changes, nil)
	svc := NewService(repo, overlapTestFolders{folder: folder}, ingest, nil, ctx, 1, 1)
	for _, want := range attempts {
		run, _, err := repo.Create(ctx, CreateInput{LibraryID: id, Mode: mode, Path: path, Trigger: "scheduled"})
		if err != nil {
			t.Fatal(err)
		}
		run, err = repo.Start(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		svc.process(run)
		got, err := repo.GetByID(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "audiobooks" {
			if got.Status != StatusCompleted {
				t.Fatalf("expected warning only, got %s: %s", got.Status, got.ErrorMessage)
			}
		} else if got.Status != StatusFailed || !strings.Contains(got.ErrorMessage, "emptying trash") {
			t.Fatalf("status %s, error %s", got.Status, got.ErrorMessage)
		}
		var result events.ScanRunResult
		if err := json.Unmarshal(got.ResultPayload, &result); err != nil {
			t.Fatal(err)
		}
		if result.MembershipsRemoved != want || result.ItemsDeleted != want || result.FilesDeleted != 0 {
			t.Errorf("result %s, want %d removed memberships and items, no trashed files", got.ResultPayload, want)
		}
		if len(changes.folders) != 1 || changes.folders[0] != strconv.Itoa(id) {
			t.Errorf("catalog changes %v, want exactly one refresh for library %d", changes.folders, id)
		}
	}
}
