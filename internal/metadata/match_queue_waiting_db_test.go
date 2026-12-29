package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// lateProvider does not know the title it is asked for until found is set.
type lateProvider struct {
	id       string
	searches int
	found    bool
	outage   error
}

func (p *lateProvider) Slug() string { return "tmdb" }
func (p *lateProvider) Name() string { return "The Movie Database" }
func (p *lateProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	p.searches++
	if p.outage != nil || !p.found {
		return nil, p.outage
	}
	return []metadata.SearchResult{{Name: query.Title, Year: query.Year, ProviderIDs: map[string]string{"tmdb": p.id}, Provider: "tmdb"}}, nil
}

func (p *lateProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if !p.found || req.ProviderIDs["tmdb"] != p.id {
		return &metadata.MetadataResult{}, p.outage
	}
	return &metadata.MetadataResult{HasMetadata: true, Title: "Waiting Title", Year: 2020, ProviderIDs: map[string]string{"tmdb": p.id}}, nil
}

// pathImageCacher stores nothing and answers with the key the image would have.
type pathImageCacher struct{ metadata.ImageCacher }

func (pathImageCacher) CacheImageBytes(_ context.Context, _ []byte, req metadata.CacheImageRequest) (*metadata.CacheImageResult, error) {
	return &metadata.CacheImageResult{BasePath: "local/test/" + req.ContentID + "/" + req.KeyDiscriminator, Ext: ".webp"}, nil
}

// A scan must not repeat the search for a title that waits in its match queue,
// but has to try it at once when its own files changed, when a provider was
// down, when an admin corrected it, when the queue is off, and once a week.
// An attempt that finds nothing searches twice, the second time by title alone.
// Each event makes every server recount and every client fetch again, so a scan
// that changed nothing must publish none.
// It takes about three seconds: each step runs a real retry on PostgreSQL.
func TestScanSkipsWaitingTitlesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read files whatever their mode")
	}
	for _, tc := range []struct{ kind, file, table, nfo string }{
		{"movies", "Waiting Title (2020).mkv", "movie_match_queue", "movie"},
		{"series", "Season 01/Waiting Title (2020) - S01E01.mkv", "series_root_match_queue", "tvshow"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			provider := &lateProvider{id: fmt.Sprint(700_000_000 + time.Now().UnixNano()%100_000_000)}
			local := nfo.NewProvider()
			h := newSeriesRefreshHarness(t, dsn)
			h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
			h.service.SetStaticProviders("en", local, provider)
			// Local artwork is only looked for when it can be cached.
			h.service.SetAutoCacheImages(true)
			jobs := metadata.NewImageCacheJobRepository(h.pool)
			copier := metadata.NewImageCacheProcessorWithTargets(jobs, pathImageCacher{}, nil, metadata.ImageCacheProcessorTargets{Items: h.items})
			copier.SetLibraryRootResolver(h.folders)
			h.service.SetImageCacheJobEnqueuer(jobs)
			h.service.SetLocalArtworkCopier(copier)

			root := t.TempDir()
			title := filepath.Join(root, "Waiting Title (2020)")
			writeMovieFile(t, filepath.Dir(filepath.Join(title, tc.file)), filepath.Base(tc.file))
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Waiting " + provider.id, Type: tc.kind, Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folder.ID)
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})

			var published []string
			bus := cache.NewObservedEventBus(&cache.NoopEventBus{})
			bus.ObservePublishes(func(_ string, event cache.Event) { published = append(published, event.Type) })
			hub := notifications.NewHub("test", nil)
			h.worker.SetRealtimeHub(hub)
			copier.SetLocalArtworkCopied(func(ctx context.Context, contentID string) {
				h.worker.AnnounceLocalArtwork(ctx, contentID, func() {})
			})
			ingest := libraryingest.NewExecutor(h.scan, h.worker, h.folders, nil, bus, hub)
			events, unsubscribe := hub.EventsHub().Subscribe()
			defer unsubscribe()

			// scan runs a scan of the library with its matching, and checks how
			// often that asked the provider, what became of the title, and what
			// servers, then clients and plugins were told.
			scan := func(when string, wantSearches int, wantStatus string, wantEvents ...string) {
				t.Helper()
				provider.searches, published = 0, nil
				if _, err := ingest.IngestFolder(ctx, folder); err != nil {
					t.Fatal(err)
				}
				// New artwork is announced once its copy is stored.
				for timeout := time.After(10 * time.Second); len(events) > 0 || len(published) < len(wantEvents); {
					select {
					case event := <-events:
						published = append(published, event.Event)
						continue
					case <-timeout:
					}
					break
				}
				if !slices.Equal(published, wantEvents) {
					t.Errorf("%s: published %v, want %v", when, published, wantEvents)
				}
				var status string
				if err := h.pool.QueryRow(ctx, `
					SELECT mi.status FROM media_items mi JOIN media_files mf ON mf.content_id = mi.content_id
					WHERE mf.media_folder_id = $1 ORDER BY mf.id`, folder.ID).Scan(&status); err != nil {
					t.Fatal(err)
				}
				if provider.searches != wantSearches || status != wantStatus {
					t.Errorf("%s: %d searches, %s; want %d, %s", when, provider.searches, status, wantSearches, wantStatus)
				}
			}
			exec := func(sql string) {
				t.Helper()
				if tag, err := h.pool.Exec(ctx, sql, folder.ID); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("%s: %d rows, %v", sql, tag.RowsAffected(), err)
				}
			}
			setQueue := func(set string) {
				t.Helper()
				exec(`UPDATE ` + tc.table + ` SET ` + set + ` WHERE media_folder_id = $1`)
			}

			libraryChanged := []string{cache.EventScanComplete, "catalog.library.changed", "library.changed"}
			scan("first scan", 2, "unmatched", append(libraryChanged, "library.item_added")...)
			scan("nothing changed", 0, "unmatched")

			// A cancelled scan tells nobody what it stored, so the next one does.
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err := ingest.IngestFolder(cancelled, folder); err == nil {
				t.Fatal("the cancelled scan succeeded")
			}
			scan("after a cancelled scan", 0, "unmatched", libraryChanged...)
			scan("announced", 0, "unmatched")

			if err := os.WriteFile(filepath.Join(title, "poster.jpg"), []byte("poster"), 0o644); err != nil {
				t.Fatal(err)
			}
			scan("new poster", 2, "unmatched", "catalog.item.changed", "metadata.updated")
			scan("same poster", 0, "unmatched")

			setQueue(`state = 'parked', deterministic_attempt_count = 3, parked_at = NOW() - interval '6 days'`)
			scan("parked for six days", 0, "unmatched")
			setQueue(`parked_at = NOW() - interval '8 days'`)
			scan("parked for eight days", 2, "unmatched")
			scan("parked again", 0, "unmatched")

			// A failed rerun must not leave the title to be searched by every scan.
			setQueue(`input_fingerprint = 'before a plugin update'`)
			if tc.kind == "series" {
				scan("provider updated", 1, "unmatched")
				setQueue(`available_at = NOW()`) // A changed show first waits for more episodes.
			}
			scan("provider updated, title due", 2, "unmatched")
			scan("after the update", 0, "unmatched")

			lock := `UPDATE media_items SET locked_fields = $2 WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`
			if _, err := h.pool.Exec(ctx, lock, folder.ID, []int{1}); err != nil {
				t.Fatal(err)
			}
			scan("title corrected by an admin", 1, "unmatched")
			if _, err := h.pool.Exec(ctx, lock, folder.ID, []int{}); err != nil {
				t.Fatal(err)
			}

			nfoFile := filepath.Join(title, tc.nfo+".nfo")
			if err := os.WriteFile(nfoFile, fmt.Appendf(nil, "<%[1]s><title>Other Title</title><imdbid>tt0000001</imdbid></%[1]s>", tc.nfo), 0); err != nil {
				t.Fatal(err)
			}
			scan("NFO that cannot be read", 0, "unmatched")
			if _, err := h.pool.Exec(ctx, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				SELECT mi.content_id, mi.type, 'imdb', $2 FROM media_items mi
				WHERE mi.content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folder.ID, "tt"+provider.id+" "); err != nil {
				t.Fatal(err)
			}
			// A match by an ID that finds nothing also asks for the other type. The
			// space is one that old versions stored, which a match ignores.
			scan("ID entered by an admin", 2, "unmatched")
			scan("same ID", 0, "unmatched")
			if err := os.Chmod(nfoFile, 0o644); err != nil {
				t.Fatal(err)
			}
			scan("NFO of another title", 2, "unmatched")
			scan("same NFO", 0, "unmatched")
			if err := os.Remove(nfoFile); err != nil {
				t.Fatal(err)
			}
			exec(`DELETE FROM media_item_provider_ids WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`)
			scan("ID and NFO removed", 2, "unmatched")

			provider.outage = errors.New("provider returned 503 Service Unavailable")
			setQueue(`parked_at = NOW() - interval '8 days'`)
			scan("provider down", 1, "unmatched")
			setQueue(`available_at = NOW() + interval '1 minute'`)
			scan("next attempt a minute away", 0, "unmatched")
			setQueue(`available_at = NOW() + interval '1 hour'`)
			scan("provider still down", 1, "unmatched")
			provider.outage = nil
			setQueue(`available_at = NOW() + interval '1 hour'`)
			scan("provider back", 2, "unmatched")
			scan("answered", 0, "unmatched")

			if tc.kind == "series" {
				// The show's own files settle whether it changed, not an episode's.
				for file, mode := range map[string]os.FileMode{"Season 01/Waiting Title (2020) - S01E01.nfo": 0, "fanart.jpg": 0o644} {
					if err := os.WriteFile(filepath.Join(title, file), []byte("<episodedetails/>"), mode); err != nil {
						t.Fatal(err)
					}
				}
				scan("new fanart, unreadable episode NFO", 2, "unmatched", "catalog.item.changed", "metadata.updated")
				scan("same files", 0, "unmatched")

				// A queue that is switched off will never come back to the show.
				queue := metadata.NewSeriesRootMatchQueueRepository(h.pool)
				h.worker.SetSeriesRootClaimer(queue, false)
				scan("queue switched off", 1, "unmatched")
				h.worker.SetSeriesRootClaimer(queue, true)
			}

			document := fmt.Sprintf("<%[1]s><title>Title of the NFO</title><year>2020</year><tmdbid>%[2]s</tmdbid></%[1]s>", tc.nfo, provider.id)
			if err := os.WriteFile(nfoFile, []byte(document), 0o644); err != nil {
				t.Fatal(err)
			}
			provider.found = true
			scan("new NFO", 1, "matched", cache.EventScanComplete, "catalog.item.changed", "metadata.updated", "catalog.library.changed", "library.changed")
			// The title is the NFO's, as if the NFO had been there from the start.
			var name string
			if err := h.pool.QueryRow(ctx, `
				SELECT mi.title FROM media_items mi JOIN media_files mf ON mf.content_id = mi.content_id
				WHERE mf.media_folder_id = $1`, folder.ID).Scan(&name); err != nil || name != "Title of the NFO" {
				t.Errorf("title is %q, %v; want the NFO's", name, err)
			}

			// Matching gives a title to a file that another server's scan stored.
			provider.found = false
			second := filepath.Join(root, "Second Title (2021)", strings.ReplaceAll(tc.file, "Waiting Title (2020)", "Second Title (2021)"))
			writeMovieFile(t, filepath.Dir(second), filepath.Base(second))
			if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
			setQueue(`available_at = NOW()`) // A show first waits for more episodes.
			scan("file stored earlier", 2, "matched", libraryChanged...)
			scan("nothing changed again", 0, "matched")
		})
	}
}
