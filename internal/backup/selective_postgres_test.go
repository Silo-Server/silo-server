package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// testFence stands in for the admin job's fenced transaction: it commits fn
// in a transaction of its own, and refuses once failAfter commits have
// landed, as a fence does after stale recovery marked the job interrupted.
type testFence struct {
	pool      *pgxpool.Pool
	failAfter int
	commits   int
}

var errTestFenced = errors.New("the job is no longer this worker's")

func (f *testFence) run(ctx context.Context, fn func(pgx.Tx) (FencedUpdate, error)) error {
	if f.failAfter > 0 && f.commits >= f.failAfter {
		return errTestFenced
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	f.commits++
	return nil
}

// selectiveSeed is the state a selective restore test backs up, loses, and
// restores.
type selectiveSeed struct {
	libraryID    int
	libraryPath  string
	library2ID   int
	library2Path string
	// groups are the collection's group slugs in the first and second
	// library.
	groups       [2]string
	collectionID string
	collection   string
	items        []string
	artwork      string
	settingKey   string
	secretKey    string
}

func seedSelective(t *testing.T, pool *pgxpool.Pool, settings *serversettings.EncryptedSettingsRepo, store blobstore.Store) selectiveSeed {
	t.Helper()
	ctx := t.Context()
	suffix := randomHex(t, 4)
	seed := selectiveSeed{libraryPath: filepath.Join(t.TempDir(), "movies-"+suffix), library2Path: filepath.Join(t.TempDir(), "films-"+suffix),
		groups: [2]string{"one-" + suffix, "two-" + suffix}, collection: "Restore test " + suffix,
		items: []string{"bkrs-" + suffix + "-1", "bkrs-" + suffix + "-2"}, settingKey: "taskmanager.history_keep_per_task", secretKey: "watchsync.simkl.client_secret"}
	for _, dir := range []string{seed.libraryPath, seed.library2Path} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path = $1)`, dir)
		})
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	folders := catalog.NewFolderRepository(pool)
	inSearch := false
	folder, err := folders.Create(ctx, catalog.CreateFolderInput{Paths: []string{seed.libraryPath}, Type: "movies", Name: "Restore test " + suffix,
		BoxSetsEnabled: true, BoxSetMinMovies: 3, BoxSetsInSearch: &inSearch})
	if err != nil {
		t.Fatal(err)
	}
	seed.libraryID = folder.ID
	folder2, err := folders.Create(ctx, catalog.CreateFolderInput{Paths: []string{seed.library2Path}, Type: "movies", Name: "Restore test 2 " + suffix})
	if err != nil {
		t.Fatal(err)
	}
	seed.library2ID = folder2.ID
	poster := "library-posters/" + strconv.Itoa(folder.ID) + ".jpg"
	exec(`UPDATE media_folders SET poster_path = $2, episode_order_provider = 'tmdb' WHERE id = $1`, folder.ID, poster)
	seed.artwork = "local/movies/" + seed.items[0] + "/abcd1234/poster/original.r1.jpg"
	for _, id := range seed.items {
		exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', $1)`, id)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, seed.items)
		_, _ = pool.Exec(context.Background(), `DELETE FROM artwork_revision_gc_candidates WHERE original_path = $1`, seed.artwork)
	})
	exec(`UPDATE media_items SET poster_path = $2, poster_source_path = $3 WHERE content_id = $1`, seed.items[0], seed.artwork, "upload://sha256:"+strings.Repeat("ab", 32))
	collections := catalog.NewLibraryCollectionRepository(pool)
	cid := "rs" + suffix
	collectionPoster := "collection-images/" + cid + "/poster/original.abcd.jpg"
	if _, err := collections.Create(ctx, catalog.CreateLibraryCollectionInput{ID: cid, LibraryID: folder.ID, LibraryIDs: []int{folder.ID, folder2.ID},
		Slug: "restore-" + suffix, Title: seed.collection, PosterURL: collectionPoster}); err != nil {
		t.Fatal(err)
	}
	groups := catalog.NewLibraryCollectionGroupRepository(pool)
	for i, libraryID := range []int{folder.ID, folder2.ID} {
		group, err := groups.Create(ctx, catalog.CreateLibraryCollectionGroupInput{LibraryID: libraryID, Name: seed.groups[i], Slug: seed.groups[i]})
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE library_collection_libraries SET group_id = $3 WHERE collection_id = $1 AND library_id = $2`, cid, libraryID, group.ID)
	}
	seed.collectionID = cid
	for i, id := range seed.items {
		if err := collections.AddItem(ctx, cid, id, i); err != nil {
			t.Fatal(err)
		}
	}
	for key, data := range map[string]string{
		poster: "library poster", seed.artwork: "uploaded poster", "local/movies/" + seed.items[0] + "/abcd1234/poster/w500.r1.jpg": "uploaded w500",
		collectionPoster: "collection poster", "collection-images/" + cid + "/poster/w300.abcd.jpg": "collection w300",
	} {
		if err := store.Put(ctx, key, testImage(t, data)); err != nil {
			t.Fatal(err)
		}
	}
	setSetting(t, pool, settings, seed.settingKey, "17")
	setSetting(t, pool, settings, config.AccessUnratedContentSettingKey, config.AccessUnratedContentAllow)
	setSetting(t, pool, settings, seed.secretKey, "simkl-"+suffix)
	return seed
}

func previewItem(t *testing.T, p *RestorePreview, section, id string) PreviewItem {
	t.Helper()
	for _, s := range p.Sections {
		if s.ID != section {
			continue
		}
		for _, item := range s.Items {
			if item.ID == id {
				return item
			}
		}
	}
	t.Fatalf("preview has no %s item %q", section, id)
	return PreviewItem{}
}

func reportOutcomes(r *SelectiveReport) map[string]string {
	out := map[string]string{}
	for _, item := range r.Items {
		out[item.Section+":"+item.ID] = item.Outcome
	}
	return out
}

// selectiveFixture is a backup service over the test database with
// selective restore wired to stand-in write paths.
type selectiveFixture struct {
	pool     *pgxpool.Pool
	svc      *Service
	settings *serversettings.EncryptedSettingsRepo
	store    blobstore.Store
	serverID string
	// calls lists every library follow-up run, created the ones that
	// succeeded; failFollowUps makes them fail, as a crash right after an
	// item's commit would leave them undone.
	calls         []int
	created       []int
	failFollowUps bool
	// beforeSettings runs ahead of each settings write, before its lock.
	beforeSettings func()
}

func newSelectiveFixture(t *testing.T) *selectiveFixture {
	t.Helper()
	pool, dsn := backuptest.Database(t)
	return newSelectiveFixtureOn(t, pool, dsn)
}

// newSelectiveFixtureOn is newSelectiveFixture with every part on pool.
func newSelectiveFixtureOn(t *testing.T, pool *pgxpool.Pool, dsn string) *selectiveFixture {
	t.Helper()
	tools := testTools(t)
	masterKey := []byte("selective-restore-test-key-0123456789")
	cipher, err := secret.New(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	keyCheck, err := secret.KeyCheckValue(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	manifestKey, err := secret.BackupManifestKey(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &selectiveFixture{pool: pool, store: store, serverID: "selective-" + randomHex(t, 4),
		settings: serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)}
	f.svc = New(Options{
		Pool: pool, DatabaseURL: dsn, Settings: f.settings, Cipher: cipher, KeyCheck: keyCheck, ManifestKey: manifestKey,
		Stores: blobstore.Stores{Assets: store, Operational: store}, Destination: NewStoreDestination(store),
		Locker:    PostgresLocker{Pool: pool},
		ServerID:  func(context.Context) (string, error) { return f.serverID, nil },
		FindTools: func(context.Context) (Tools, error) { return tools, nil },
	})
	f.svc.SetRestoreTargets(RestoreTargets{
		CheckFolder:  func(_ context.Context, path string) error { _, err := os.Stat(path); return err },
		TrackArtwork: catalog.NewArtworkRevisionTracker(pool).TrackArtworkRevision,
		// The collector reservation an admin collection's restored images take.
		ReserveArtwork: catalog.ReserveArtworkInTx,
		ApplySettings: func(ctx context.Context, tx pgx.Tx, values map[string]string, check func(map[string]string) error) ([]string, func(context.Context), error) {
			if f.beforeSettings != nil {
				f.beforeSettings()
			}
			for key := range values {
				// As the admin settings batch: the Live TV settings have their own editor.
				if strings.HasPrefix(key, tv.SettingPrefix) {
					return nil, nil, fmt.Errorf("bad_request: %s is managed by /admin/tv/settings", key)
				}
			}
			err := f.settings.UpdateAtomicWithTx(ctx, tx, func(stored map[string]string, _ pgx.Tx) (map[string]string, error) {
				if check != nil {
					if err := check(stored); err != nil {
						return nil, err
					}
				}
				return values, nil
			})
			return nil, func(context.Context) {}, err
		},
		EnvironmentValue:       func(string) (string, bool) { return "", false },
		LibrarySectionsCreated: func(context.Context, int) error { return nil },
		LibraryCreated: func(_ context.Context, id int) error {
			f.calls = append(f.calls, id)
			if f.failFollowUps {
				return errors.New("interrupted before the follow-up ran")
			}
			f.created = append(f.created, id)
			return nil
		},
	})
	return f
}

// lose deletes both libraries (and with them the collection), clears the
// item's uploaded poster, and changes both settings.
func (f *selectiveFixture) lose(t *testing.T, seed selectiveSeed) {
	t.Helper()
	ctx := t.Context()
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{seed.libraryID, seed.library2ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_items SET poster_path = '', poster_source_path = '' WHERE content_id = $1`, seed.items[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, seed.settingKey, "3"); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, seed.secretKey, "changed"); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, config.AccessUnratedContentSettingKey, config.AccessUnratedContentHide); err != nil {
		t.Fatal(err)
	}
}

func (f *selectiveFixture) restore(t *testing.T, backupID, digest string, selection map[string][]string, fence *testFence) (*SelectiveReport, error) {
	t.Helper()
	payload, _ := json.Marshal(RestoreRequest{BackupID: backupID, Digest: digest, Selection: selection})
	result, err := f.svc.ExecuteRestore(t.Context(), RestoreRun{Payload: payload, Fenced: fence.run})
	report, _ := result.(*SelectiveReport)
	return report, err
}

func checkPreviewAfterLoss(t *testing.T, preview *RestorePreview, seed selectiveSeed) {
	t.Helper()
	libraryRef := strconv.Itoa(seed.libraryID)
	if item := previewItem(t, preview, SectionLibraries, libraryRef); item.Status != ItemNotOnThisServer || !item.Selectable {
		t.Fatalf("lost library = %+v", item)
	}
	if item := previewItem(t, preview, SectionCollections, collectionItemID(seed.collectionID)); !item.Selectable || len(item.Requires) != 2 || item.Requires[0] != "libraries:"+libraryRef {
		t.Fatalf("collection of lost libraries = %+v, want selectable with its two libraries", item)
	}
	for _, s := range previewItem(t, preview, SectionSettings, "other").Settings {
		if s.Key == seed.secretKey && (!s.Masked || s.BackupValue != "" || s.Status != ItemDiffers) {
			t.Fatalf("encrypted setting in the preview = %+v, want masked and differing", s)
		}
	}
	// Showing unrated titles to rating-capped profiles again would widen
	// access: the stricter live value stays.
	library := previewItem(t, preview, SectionSettings, pageLibrary)
	for _, s := range library.Settings {
		if s.Key == config.AccessUnratedContentSettingKey && s.Status != SettingKeptStricter {
			t.Fatalf("unrated-content setting in the preview = %+v, want kept_stricter", s)
		}
	}
	if library.Selectable || library.Reason != ReasonKeptStricter {
		t.Fatalf("library settings page = %+v, want unselectable, kept_stricter", library)
	}
}

// checkRestored verifies the library under its new id with its poster, the
// collection remapped to it with its items and artwork under its own id
// (free again once it was deleted), the item artwork, and both settings.
func (f *selectiveFixture) checkRestored(t *testing.T, seed selectiveSeed, report *SelectiveReport, newLibrary, newLibrary2 int) {
	t.Helper()
	ctx := t.Context()
	if report.LibraryMap[strconv.Itoa(seed.library2ID)] != newLibrary2 {
		t.Fatalf("library map = %v, want %d -> %d", report.LibraryMap, seed.library2ID, newLibrary2)
	}
	if report.LibraryMap[strconv.Itoa(seed.libraryID)] != newLibrary || newLibrary == seed.libraryID {
		t.Fatalf("library map = %v, want %d -> %d", report.LibraryMap, seed.libraryID, newLibrary)
	}
	var poster, collection, collectionPoster, itemSource, episodeOrder string
	var boxSets, boxSetsInSearch bool
	var boxSetMin int
	if err := f.pool.QueryRow(ctx, `SELECT poster_path, box_sets_enabled, box_set_min_movies, box_sets_in_search, episode_order_provider FROM media_folders WHERE id = $1`,
		newLibrary).Scan(&poster, &boxSets, &boxSetMin, &boxSetsInSearch, &episodeOrder); err != nil {
		t.Fatal(err)
	}
	if !boxSets || boxSetMin != 3 || boxSetsInSearch {
		t.Fatalf("restored box set settings = %v, %d, %v; want true, 3, false", boxSets, boxSetMin, boxSetsInSearch)
	}
	if episodeOrder != "tmdb" {
		t.Fatalf("restored episode order = %q, want tmdb", episodeOrder)
	}
	if err := f.pool.QueryRow(ctx, `SELECT id, poster_url FROM library_collections WHERE library_id = $1 AND title = $2`, newLibrary, seed.collection).Scan(&collection, &collectionPoster); err != nil {
		t.Fatalf("restored collection: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `SELECT poster_source_path FROM media_items WHERE content_id = $1`, seed.items[0]).Scan(&itemSource); err != nil {
		t.Fatal(err)
	}
	var items int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM library_collection_items WHERE collection_id = $1`, collection).Scan(&items); err != nil {
		t.Fatal(err)
	}
	newPrefix := "collection-images/" + collection + "/poster/"
	switch {
	case poster != "library-posters/"+strconv.Itoa(newLibrary)+".jpg":
		t.Fatalf("restored library poster = %q", poster)
	case collection != seed.collectionID || collectionPoster != newPrefix+"original.abcd.jpg":
		t.Fatalf("restored collection %s poster %q", collection, collectionPoster)
	case items != 2:
		t.Fatalf("restored collection items = %d", items)
	case !strings.HasPrefix(itemSource, "upload://"):
		t.Fatalf("restored item artwork source = %q", itemSource)
	}
	// The restored artwork's objects are registered with the revision
	// collector under their exact manifest.
	if n := countRows(t, f.pool, `SELECT count(*) FROM artwork_revision_gc_candidates WHERE original_path = $1 AND $1 = ANY(published_keys)`, seed.artwork); n != 1 {
		t.Fatalf("restored artwork has %d revision registrations with its manifest, want 1", n)
	}
	// Each library membership is back in its own group, through its mapped
	// library.
	for i, libraryID := range []int{newLibrary, newLibrary2} {
		var slug string
		if err := f.pool.QueryRow(ctx, `SELECT COALESCE(g.slug, '') FROM library_collection_libraries l
			LEFT JOIN library_collection_groups g ON g.id = l.group_id WHERE l.collection_id = $1 AND l.library_id = $2`, collection, libraryID).Scan(&slug); err != nil || slug != seed.groups[i] {
			t.Fatalf("collection group in library %d = %q, %v; want %q", libraryID, slug, err, seed.groups[i])
		}
	}
	for _, key := range []string{poster, newPrefix + "w300.abcd.jpg"} {
		if _, err := f.store.Stat(ctx, key); err != nil {
			t.Fatalf("restored blob %s: %v", key, err)
		}
	}
	if got, err := f.settings.Get(ctx, seed.settingKey); err != nil || got != "17" {
		t.Fatalf("restored setting = %q, %v", got, err)
	}
	if got, err := f.settings.Get(ctx, seed.secretKey); err != nil || !strings.HasPrefix(got, "simkl-") {
		t.Fatalf("restored encrypted setting = %q, %v", got, err)
	}
	if _, kind, ok := ParseFolderName(report.BeforeRestoreBackupID); !ok || kind != KindBeforeRestore {
		t.Fatalf("before-restore backup id = %q", report.BeforeRestoreBackupID)
	}
}

// pendingFollowUps counts the restore follow-ups still owed for ids.
func (f *selectiveFixture) pendingFollowUps(t *testing.T, ids []int) int {
	t.Helper()
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM backup_restore_followups WHERE target_id = ANY($1)`, ids).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// checkMissingFilesRestored: item artwork the catalog still shows, whose
// file is gone from storage, previews as differing; restoring it writes the
// file back without touching the catalog, and the next preview finds it
// the same.
func (f *selectiveFixture) checkMissingFilesRestored(t *testing.T, seed selectiveSeed, backupID, artworkRef string) {
	t.Helper()
	ctx := t.Context()
	body, _, err := f.store.Get(ctx, seed.artwork)
	if err != nil {
		t.Fatal(err)
	}
	original, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Delete(ctx, []string{seed.artwork}); err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, backupID, false)
	if err != nil {
		t.Fatal(err)
	}
	if item := previewItem(t, preview, SectionCollections, artworkRef); item.Status != ItemDiffers || !item.Selectable || item.Reason != ReasonFilesMissingHere {
		t.Fatalf("artwork whose file is gone = %+v, want differing with %s", item, ReasonFilesMissingHere)
	}
	report, err := f.restore(t, backupID, preview.Digest, map[string][]string{SectionCollections: {artworkRef}}, &testFence{pool: f.pool})
	if err != nil || reportOutcomes(report)[SectionCollections+":"+artworkRef] != OutcomeRestored {
		t.Fatalf("restoring the missing file = %v (%+v)", err, report.Items)
	}
	body, _, err = f.store.Get(ctx, seed.artwork)
	if err != nil {
		t.Fatalf("the file was not written back: %v", err)
	}
	restored, _ := io.ReadAll(body)
	_ = body.Close()
	if !bytes.Equal(restored, original) {
		t.Fatal("the file written back differs from the backup's")
	}
	if preview, err = f.svc.Preview(ctx, backupID, false); err != nil {
		t.Fatal(err)
	}
	if item := previewItem(t, preview, SectionCollections, artworkRef); item.Status != ItemOnThisServer || item.Reason != ReasonSame {
		t.Fatalf("artwork after its file came back = %+v, want the same", item)
	}
}

// checkConflictingBlob restores the item artwork while another object
// already sits at its key: the item fails, the object and the item are left
// as they were, and nothing else is affected.
func (f *selectiveFixture) checkConflictingBlob(t *testing.T, seed selectiveSeed, backupID, digest, artworkRef string) {
	t.Helper()
	ctx := t.Context()
	body, _, err := f.store.Get(ctx, seed.artwork)
	if err != nil {
		t.Fatal(err)
	}
	original, _ := io.ReadAll(body)
	_ = body.Close()
	if err := f.store.Put(ctx, seed.artwork, []byte("someone else's image")); err != nil {
		t.Fatal(err)
	}
	report, err := f.restore(t, backupID, digest, map[string][]string{SectionCollections: {artworkRef}}, &testFence{pool: f.pool})
	if err != nil {
		t.Fatal(err)
	}
	if got := reportOutcomes(report)[SectionCollections+":"+artworkRef]; got != OutcomeFailed {
		t.Fatalf("artwork over a conflicting object = %s (%+v), want failed", got, report.Items)
	}
	var source string
	if err := f.pool.QueryRow(ctx, `SELECT COALESCE(poster_source_path, '') FROM media_items WHERE content_id = $1`, seed.items[0]).Scan(&source); err != nil || source != "" {
		t.Fatalf("failed artwork item changed the item: source %q, %v", source, err)
	}
	body, _, err = f.store.Get(ctx, seed.artwork)
	if err != nil {
		t.Fatal(err)
	}
	kept, _ := io.ReadAll(body)
	_ = body.Close()
	if string(kept) != "someone else's image" {
		t.Fatalf("the existing object was overwritten: %q", kept)
	}
	if err := f.store.Put(ctx, seed.artwork, original); err != nil {
		t.Fatal(err)
	}
}

// TestSelectiveRestoreDB backs up two libraries with a poster, an admin
// collection spanning both with a different group in each and uploaded
// artwork, an uploaded item poster, and a plain and an encrypted setting,
// then loses them all and restores them:
//
//   - the preview finds each item on this server, then not on it after the
//     loss, and the collection requires both libraries;
//   - a restore whose source changed since the preview is refused before it
//     takes a backup or writes anything;
//   - an archive blob whose key holds other bytes here fails its item and
//     overwrites nothing;
//   - a restore stopped by its fence after the first library commits, whose
//     follow-up never finished, keeps that library and its owed follow-up;
//     re-running it finishes the follow-up, restores the rest, and reports
//     the library unchanged;
//   - the libraries come back under new ids with their poster, the
//     collection is remapped to them with its items, its group in each
//     library, and its artwork under the new collection id, the settings
//     and the encrypted value are restored, and a before-restore backup is
//     recorded;
//   - running the same restore again changes nothing and runs no follow-up.
//
// TestRestoreRechecksAccessSettingsUnderTheLockDB: an access setting an
// admin makes stricter after the restore planned its page, but before the
// settings write takes its lock, keeps the admin's value. The item starts
// again from its read and leaves the setting out.
func TestRestoreRechecksAccessSettingsUnderTheLockDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	const key = config.AuthRefreshTokenExpirySettingKey
	setSetting(t, f.pool, f.settings, key, "7d")
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, key, "30d"); err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	page := previewItem(t, preview, SectionSettings, pageSignIn)
	if !page.Selectable {
		t.Fatalf("sign-in page before the edit = %+v, want a stricter value to restore", page)
	}
	edited := false
	f.beforeSettings = func() {
		if !edited {
			edited = true
			if err := f.settings.Set(context.Background(), key, "1d"); err != nil {
				t.Error(err)
			}
		}
	}
	report, err := f.restore(t, source.ID, preview.Digest, map[string][]string{SectionSettings: {pageSignIn}}, &testFence{pool: f.pool})
	if err != nil {
		t.Fatal(err)
	}
	if item := reportItem(t, report, SectionSettings, pageSignIn); item.Outcome != OutcomeLeftOut || item.Reason != ReasonKeptStricter {
		t.Fatalf("sign-in page = %+v, want left out, kept_stricter", item)
	}
	if got, err := f.settings.Get(ctx, key); err != nil || got != "1d" {
		t.Fatalf("%s = %q, %v; want the admin's 1d", key, got, err)
	}
}

// TestRestoreComparesLockedSettingsWithTheStoredValueDB: a setting the
// environment stores for the whole cluster is compared with its stored value,
// which another server may have written, and one it overrides for this process
// with the override. Neither is ever restored.
func TestRestoreComparesLockedSettingsWithTheStoredValueDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	const stored, process = "signup.enabled", "scanner.workers"
	setSetting(t, f.pool, f.settings, stored, "false")
	setSetting(t, f.pool, f.settings, process, "2")
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.targets.EnvironmentValue = func(key string) (string, bool) {
		return map[string]string{process: "7"}[key], key == stored || key == process
	}
	check := func(key, status, current string) {
		t.Helper()
		preview, err := f.svc.Preview(ctx, source.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, section := range preview.Sections {
			for _, item := range section.Items {
				for _, s := range item.Settings {
					if s.Key == key {
						if s.Status != status || s.CurrentValue != current {
							t.Fatalf("%s = %+v, want %s with current value %q", key, s, status, current)
						}
						return
					}
				}
			}
		}
		t.Fatalf("%s is not in the preview", key)
	}
	check(stored, ItemOnThisServer, "false")
	check(process, SettingManagedByEnvironment, "7")
	if err := f.settings.Set(ctx, stored, "true"); err != nil {
		t.Fatal(err)
	}
	check(stored, SettingManagedByEnvironment, "true")
}

// TestRestoreNeverSendsLiveSecretsToARestoredAddressDB: restoring a mail
// server address the backup has no password for clears the password here
// and turns email off, rather than sending this server's password to the
// backup's server; a backup this server cannot verify restores no setting
// that connects to an outside service at all.
func TestRestoreNeverSendsLiveSecretsToARestoredAddressDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	const host, password, enabled = "email.smtp_host", "email.smtp_password", "email.enabled"
	dbExec(t, f.pool, `DELETE FROM server_settings WHERE key = $1`, password)
	setSetting(t, f.pool, f.settings, host, "smtp.backup.example")
	setSetting(t, f.pool, f.settings, enabled, "true")
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, host, "mail.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := f.settings.Set(ctx, password, "the live password"); err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	page := previewItem(t, preview, SectionSettings, pageEmail)
	cleared := map[string]bool{}
	for _, s := range page.Settings {
		cleared[s.Key] = s.Status == SettingCleared
	}
	if !page.Selectable || !cleared[password] || !cleared[enabled] {
		t.Fatalf("email page = %+v, want the password cleared and email turned off", page)
	}
	report, err := f.restore(t, source.ID, preview.Digest, map[string][]string{SectionSettings: {pageEmail}}, &testFence{pool: f.pool})
	if err != nil {
		t.Fatal(err)
	}
	outcomes := []ReportSetting{{enabled, SettingCleared}, {host, SettingRestored}, {password, SettingCleared}}
	if item := reportItem(t, report, SectionSettings, pageEmail); item.Outcome != OutcomeRestored || !slices.Equal(item.Settings, outcomes) {
		t.Fatalf("email page = %+v, want restored with settings %+v", item, outcomes)
	}
	for key, want := range map[string]string{host: "smtp.backup.example", password: "", enabled: "false"} {
		if got, _ := f.settings.Get(ctx, key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}

	// The same backup under another key: nothing that reaches a service.
	f.unverify(t, source.ID)
	if err := f.settings.Set(ctx, host, "mail.example.com"); err != nil {
		t.Fatal(err)
	}
	unverified, err := f.svc.Preview(ctx, source.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if page := previewItem(t, unverified, SectionSettings, pageEmail); page.Selectable || page.Reason != ReasonUnverifiedBackup {
		t.Fatalf("email page of an unverified backup = %+v, want unselectable, unverified_backup", page)
	}
}

// unverify rewrites the backup's manifest with another key's check value,
// so this server cannot verify it.
func (f *selectiveFixture) unverify(t *testing.T, backupID string) {
	t.Helper()
	ctx := t.Context()
	manifestKey := objectKey(f.serverID, backupID, ManifestName)
	body, _, err := f.store.Get(ctx, manifestKey)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(body)
	_ = body.Close()
	m, err := ParseManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	m.KeyCheck = "9999-8888-7777-6666"
	if data, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Put(ctx, manifestKey, data); err != nil {
		t.Fatal(err)
	}
}

// TestSelectiveRestoreLeavesTheLiveTVAccessModeDB: a selective restore of
// Other settings restores the page and leaves the Live TV access mode as
// this server has it, whichever way the backup's differs: the mode travels
// with the allowances, which only a full restore carries.
func TestSelectiveRestoreLeavesTheLiveTVAccessModeDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	const other = "autoscan.events_retention_days"
	for _, c := range []struct{ backup, live string }{
		{string(tv.AccessRestricted), string(tv.AccessEveryone)},
		{string(tv.AccessEveryone), string(tv.AccessRestricted)},
	} {
		if err := f.settings.SetMany(ctx, map[string]string{tv.SettingAccessMode: c.backup, tv.SettingEnabled: "false", tv.SettingLiveEnabled: "false", tv.SettingTimeshiftWindowSeconds: "600"}); err != nil {
			t.Fatal(err)
		}
		if err := f.settings.Set(ctx, other, "45"); err != nil {
			t.Fatal(err)
		}
		source, err := backupUnderLock(t, f.svc, KindManual)
		if err != nil {
			t.Fatal(err)
		}
		live := map[string]string{tv.SettingAccessMode: c.live, tv.SettingEnabled: "true", tv.SettingLiveEnabled: "true", tv.SettingTimeshiftWindowSeconds: "300"}
		if err := f.settings.SetMany(ctx, live); err != nil {
			t.Fatal(err)
		}
		if err := f.settings.Set(ctx, other, "60"); err != nil {
			t.Fatal(err)
		}
		preview, err := f.svc.Preview(ctx, source.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		report, err := f.restore(t, source.ID, preview.Digest, map[string][]string{SectionSettings: {pageOther}}, &testFence{pool: f.pool})
		if err != nil {
			t.Fatalf("backup %s over %s: selective restore of Other settings: %v", c.backup, c.live, err)
		}
		if got := reportOutcomes(report)[SectionSettings+":"+pageOther]; got != OutcomeRestored {
			t.Fatalf("backup %s over %s: Other settings = %q, want restored", c.backup, c.live, got)
		}
		if got, err := f.settings.Get(ctx, other); err != nil || got != "45" {
			t.Errorf("backup %s over %s: %s = %q (%v), want the backup's 45", c.backup, c.live, other, got, err)
		}
		for key, want := range live {
			if got, err := f.settings.Get(ctx, key); err != nil || got != want {
				t.Errorf("backup %s over %s: %s = %q (%v), want %q", c.backup, c.live, key, got, err, want)
			}
		}
	}
}

func TestSelectiveRestoreDB(t *testing.T) {
	f := newSelectiveFixture(t)
	ctx := t.Context()
	seed := seedSelective(t, f.pool, f.settings, f.store)
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	libraryRef, library2Ref := strconv.Itoa(seed.libraryID), strconv.Itoa(seed.library2ID)
	collectionRef, artworkRef := collectionItemID(seed.collectionID), "artwork:"+seed.items[0]+":poster"
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ section, id string }{{SectionLibraries, libraryRef}, {SectionCollections, collectionRef}, {SectionCollections, artworkRef}} {
		if item := previewItem(t, preview, c.section, c.id); item.Status != ItemOnThisServer || item.Selectable {
			t.Fatalf("%s %s before the loss = %+v, want on this server", c.section, c.id, item)
		}
	}
	f.checkMissingFilesRestored(t, seed, source.ID, artworkRef)
	f.lose(t, seed)
	if preview, err = f.svc.Preview(ctx, source.ID, false); err != nil {
		t.Fatal(err)
	}
	checkPreviewAfterLoss(t, preview, seed)

	selection := map[string][]string{SectionLibraries: {libraryRef, library2Ref}, SectionSettings: {"other"}, SectionCollections: {collectionRef, artworkRef}}
	before, _ := f.svc.folders(ctx, target{Destination: f.svc.opts.Destination}, f.serverID)
	if refused, err := f.restore(t, source.ID, strings.Repeat("0", 64), selection, &testFence{pool: f.pool}); !errors.Is(err, ErrDigestMismatch) || refused.ErrorCode != RestoreErrorSetChanged {
		t.Fatalf("restore with another digest = %v (%+v), want ErrDigestMismatch", err, refused)
	}
	if after, _ := f.svc.folders(ctx, target{Destination: f.svc.opts.Destination}, f.serverID); len(after) != len(before) {
		t.Fatal("a refused restore took a backup")
	}
	f.checkConflictingBlob(t, seed, source.ID, preview.Digest, artworkRef)

	// The fence stops the restore after the before-restore record and the
	// first library's commit, as stale recovery would; that library's
	// follow-up failed, as if the server died right after the commit.
	f.failFollowUps = true
	report, err := f.restore(t, source.ID, preview.Digest, selection, &testFence{pool: f.pool, failAfter: 2})
	if !errors.Is(err, errTestFenced) || len(f.calls) != 1 || len(f.created) != 0 || report.BeforeRestoreBackupID == "" {
		t.Fatalf("fenced restore = %v, follow-ups %v done %v, before-restore %q", err, f.calls, f.created, report.BeforeRestoreBackupID)
	}
	newLibrary := f.calls[0]
	// The library's set-up and its sections, which wait for the end of the
	// restore.
	if n := f.pendingFollowUps(t, []int{newLibrary}); n != 2 {
		t.Fatalf("owed follow-ups after the interruption = %d, want 2", n)
	}
	f.failFollowUps = false
	if report, err = f.restore(t, source.ID, preview.Digest, selection, &testFence{pool: f.pool}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		SectionLibraries + ":" + libraryRef: OutcomeUnchanged, SectionLibraries + ":" + library2Ref: OutcomeRestored,
		SectionSettings + ":other": OutcomeRestored, SectionCollections + ":" + collectionRef: OutcomeRestored,
		SectionCollections + ":" + artworkRef: OutcomeRestored,
	}
	outcomes := reportOutcomes(report)
	for k, v := range want {
		if outcomes[k] != v {
			t.Fatalf("re-run outcomes = %v (items %+v), want %v", outcomes, report.Items, want)
		}
	}
	if len(f.created) != 2 || f.created[0] != newLibrary || f.pendingFollowUps(t, f.created) != 0 {
		t.Fatalf("follow-ups done %v (pending %d), want the interrupted library's first", f.created, f.pendingFollowUps(t, f.created))
	}
	f.checkRestored(t, seed, report, newLibrary, f.created[1])

	calls := len(f.calls)
	again, err := f.restore(t, source.ID, preview.Digest, selection, &testFence{pool: f.pool})
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range reportOutcomes(again) {
		if v != OutcomeUnchanged {
			t.Fatalf("restoring again: %s %s (%+v)", k, v, again.Items)
		}
	}
	if len(f.calls) != calls {
		t.Fatalf("restoring again ran follow-ups %v", f.calls[calls:])
	}
}

// A restore brings the backup's access-group mappings and groups back while
// the sign-in providers and links are the live server's, so every mapping is
// turned off for review, and the carried links forget the memberships (and
// their answer fences) they recorded.
func TestCarryPausesGroupMappingsDB(t *testing.T) {
	live, liveURL := backuptest.Database(t)
	restored, restoredURL := backuptest.Database(t)
	ctx := t.Context()
	var account, installation int
	if err := live.QueryRow(ctx, `INSERT INTO users (role, username, created_at) VALUES ('user', 'tiered', '2026-01-02 03:04:05.678901+00') RETURNING id`).Scan(&account); err != nil {
		t.Fatal(err)
	}
	if err := live.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		VALUES ('group-map-test', '0', '/nonexistent/group-map-test', true, 'manual', 'plugin') RETURNING id`).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	dbExec(t, restored, `INSERT INTO users (id, role, username, created_at) VALUES ($1, 'user', 'tiered', '2026-01-02 03:04:05.678901+00')`, account)
	dbExec(t, restored, `INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled, update_policy, kind)
		OVERRIDING SYSTEM VALUE VALUES ($1, 'group-map-test', '0', '/nonexistent/group-map-test', true, 'manual', 'plugin')`, installation)
	dbExec(t, restored, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id)
		VALUES ($1, 'on', (SELECT id FROM access_groups WHERE is_default))`, installation)
	dbExec(t, live, `INSERT INTO plugin_auth_identities (plugin_installation_id, external_subject, user_id,
			group_membership, group_membership_source, group_membership_seen_at, group_membership_seq)
		VALUES ($1, 'subject', $2, '[{"id":"gold"}]', 'src', NOW(), 5000)`, installation, account)

	carried, err := (PGLoader{}).CarryCredentials(ctx, restoredURL, liveURL, AppKeysKept)
	if err != nil {
		t.Fatal(err)
	}
	var state string
	if err := restored.QueryRow(ctx, `SELECT state FROM plugin_auth_group_mappings WHERE plugin_installation_id = $1`, installation).Scan(&state); err != nil || state != "off" {
		t.Fatalf("mapping state = %q, %v; want off", state, err)
	}
	if !slices.ContainsFunc(carried.Limited, func(s string) bool { return strings.Contains(s, "access groups from sign-in provider") }) {
		t.Fatalf("restore report %v does not name the paused mapping", carried.Limited)
	}
	var cleared bool
	if err := restored.QueryRow(ctx, `SELECT group_membership IS NULL AND group_membership_seq = 0
		FROM plugin_auth_identities WHERE external_subject = 'subject'`).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("carried membership cleared = %v, %v", cleared, err)
	}
}

// countingStore counts the requests a comparison makes. identity names its
// backend, and list, when set, replaces its listing.
type countingStore struct {
	*blobstoretest.Memory
	identity     string
	list         func(ctx context.Context, page []blobstore.ObjectInfo, next string) ([]blobstore.ObjectInfo, string, error)
	stats, lists atomic.Int64
}

func (s *countingStore) Identity() string { return s.identity }

func (s *countingStore) Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	s.stats.Add(1)
	return s.Memory.Stat(ctx, key)
}

func (s *countingStore) List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	s.lists.Add(1)
	page, next, err := s.Memory.List(ctx, prefix, cursor, limit)
	if err != nil || s.list == nil {
		return page, next, err
	}
	return s.list(ctx, page, next)
}

type countingQueryer struct {
	queryer
	queries int
}

func (q *countingQueryer) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.queries++
	return q.queryer.Query(ctx, sql, args...) //nolint:rowserrcheck // the caller checks the rows
}

func (q *countingQueryer) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.queries++
	return q.queryer.QueryRow(ctx, sql, args...)
}

// TestPreviewComparesManyImagesDB: a query and a storage request for each
// uploaded image keep the preview of a server with thousands of them in a
// remote bucket from ever answering. It reads the rows together and looks the
// files up in the bucket's listing, and finds the same files missing as
// checking each one does, also when the listing fails, hangs, or leaves objects
// out.
func TestPreviewComparesManyImagesDB(t *testing.T) {
	pool, _ := testDB(t)
	ctx := t.Context()
	const images = 1200
	suffix := randomHex(t, 4)
	source := "upload://sha256:" + strings.Repeat("ab", 32)
	rs := &RestoreSet{blobs: map[string]string{}}
	objects := map[string][]byte{}
	var ids, paths []string
	for i := range images {
		id := fmt.Sprintf("many-%s-%04d", suffix, i)
		dir := "local/movies/" + id + "/abcd1234/"
		original, variant := dir+"poster/original.r1.jpg", dir+"poster/w500.r1.jpg"
		ids, paths = append(ids, id), append(paths, original)
		rs.blobs[original], rs.blobs[variant] = "", ""
		rs.Collections.ItemArtwork = append(rs.Collections.ItemArtwork,
			ItemArtworkEntry{TargetType: "movie", ContentID: id, Title: id, ImageType: "poster", Path: original, Source: source})
		objects[original], objects[variant] = nil, nil
		// Artwork read from the library shares the prefix and spreads the
		// images over many listing pages.
		for n := range 12 {
			objects[fmt.Sprintf("%sbackdrop/w%d.r2.jpg", dir, n)] = nil
		}
	}
	dbExec(t, pool, `INSERT INTO media_items (content_id, type, title, poster_path, poster_source_path)
		SELECT id, 'movie', id, path, $3 FROM unnest($1::text[], $2::text[]) AS u(id, path)`, ids, paths, source)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, ids)
	})
	const replaced, unknown, lostOriginal, lostVariant = 7, 8, 9, images - 1
	dbExec(t, pool, `UPDATE media_items SET poster_source_path = '' WHERE content_id = $1`, ids[replaced])
	dbExec(t, pool, `DELETE FROM media_items WHERE content_id = $1`, ids[unknown])
	delete(objects, paths[lostOriginal])
	delete(objects, strings.Replace(paths[lostVariant], "original", "w500", 1))

	bucket, local := blobstore.BackendS3+"|https://s3.example|artwork|", blobstore.BackendLocal+"|/artwork"
	var hung atomic.Int64
	for name, tc := range map[string]struct {
		store *countingStore
		// maxRequests bounds the storage requests; zero leaves them unbounded.
		maxRequests int64
		allGone     bool
		// listTimeout replaces missingHereListTimeout when set.
		listTimeout time.Duration
	}{
		"bucket":       {store: &countingStore{Memory: &blobstoretest.Memory{Objects: objects}, identity: bucket}, maxRequests: 100},
		"empty bucket": {store: &countingStore{Memory: blobstoretest.New(), identity: bucket}, maxRequests: images, allGone: true},
		"listing refused": {store: &countingStore{Memory: &blobstoretest.Memory{Objects: objects}, identity: bucket,
			list: func(context.Context, []blobstore.ObjectInfo, string) ([]blobstore.ObjectInfo, string, error) {
				return nil, "", errors.New("access denied")
			}}},
		"listing hangs": {store: &countingStore{Memory: &blobstoretest.Memory{Objects: objects}, identity: bucket,
			list: func(ctx context.Context, page []blobstore.ObjectInfo, next string) ([]blobstore.ObjectInfo, string, error) {
				if hung.Add(1) <= 4 {
					return page, next, nil
				}
				<-ctx.Done()
				return nil, "", ctx.Err()
			}}, listTimeout: 100 * time.Millisecond},
		"listing cut short": {store: &countingStore{Memory: &blobstoretest.Memory{Objects: objects}, identity: bucket,
			list: func(_ context.Context, page []blobstore.ObjectInfo, _ string) ([]blobstore.ObjectInfo, string, error) {
				return page[:min(len(page), 100)], "", nil
			}}},
		"local storage": {store: &countingStore{Memory: &blobstoretest.Memory{Objects: objects}, identity: local}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.listTimeout > 0 {
				limit := missingHereListTimeout
				missingHereListTimeout = tc.listTimeout
				t.Cleanup(func() { missingHereListTimeout = limit })
			}
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			q := &countingQueryer{queryer: pool}
			p := (&Service{stores: blobStores{storeAssets: tc.store}}).newPlanner(rs, q)
			items, err := p.planCollectionsSection(ctx, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != images {
				t.Fatalf("preview has %d images, want %d", len(items), images)
			}
			for i, item := range items {
				status, reason := ItemOnThisServer, ReasonSame
				switch {
				case i == replaced:
					status, reason = ItemDiffers, ""
				case i == unknown:
					status, reason = ItemNotOnThisServer, ReasonItemNotOnThisServer
				case tc.allGone || i == lostOriginal || i == lostVariant:
					status, reason = ItemDiffers, ReasonFilesMissingHere
				}
				if item.ID != rs.Collections.ItemArtwork[i].itemID() || item.Status != status || item.Reason != reason || item.Selectable != (status == ItemDiffers) {
					t.Fatalf("image %d = %+v, want %s %q", i, item, status, reason)
				}
			}
			requests := tc.store.stats.Load() + tc.store.lists.Load()
			if tc.maxRequests > 0 && requests > tc.maxRequests {
				t.Errorf("comparing %d images took %d storage requests, want at most %d", images, requests, tc.maxRequests)
			}
			if lists := tc.store.lists.Load(); tc.store.identity == local && lists > 0 {
				t.Errorf("local storage was listed %d times, want each file checked", lists)
			}
			if q.queries > 10 {
				t.Errorf("comparing %d images took %d queries, want at most 10", images, q.queries)
			}
		})
	}
}
