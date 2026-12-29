package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

// scriptedProvider answers searches with search, and calls onMetadata before it
// looks up details.
type scriptedProvider struct {
	*lateProvider
	slug       string
	search     func(metadata.SearchQuery) ([]metadata.SearchResult, error)
	onMetadata func()
}

func (p *scriptedProvider) Slug() string { return p.slug }
func (p *scriptedProvider) Search(ctx context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	if p.search == nil {
		return p.lateProvider.Search(ctx, query)
	}
	return p.search(query)
}

func (p *scriptedProvider) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if p.onMetadata != nil {
		p.onMetadata()
	}
	return p.lateProvider.GetMetadata(ctx, req)
}

// Scans leave a title alone once its queue tried it, so that try has to find
// whatever a search can find. A title it misses stays unmatched for a week.
func TestQueuedMatchFindsTitleDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	if os.Geteuid() == 0 {
		t.Skip("root can read files whatever their mode")
	}
	for _, name := range []string{"other provider down", "HTTP 404 for the file", "wrong result for the file", "show NFO written during the match"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			known := &lateProvider{id: fmt.Sprint(700_000_000 + time.Now().UnixNano()%100_000_000), found: true}
			byTitle := func(forFile []metadata.SearchResult) *scriptedProvider {
				return &scriptedProvider{lateProvider: known, slug: "tmdb", search: func(query metadata.SearchQuery) ([]metadata.SearchResult, error) {
					if query.ProviderIDs["_filepath"] != "" {
						return forFile, nil
					}
					return known.Search(ctx, query)
				}}
			}
			root := t.TempDir()
			title := filepath.Join(root, "Waiting Title (2020)")
			writeMovieFile(t, filepath.Join(title, "Season 01"), "Waiting Title (2020) - S01E01.mkv")
			var providers []metadata.Provider
			switch name {
			case "other provider down":
				down := &scriptedProvider{lateProvider: known, slug: "tvdb", search: func(metadata.SearchQuery) ([]metadata.SearchResult, error) {
					return nil, errors.New("provider returned 503 Service Unavailable")
				}}
				providers = []metadata.Provider{down, byTitle(nil)}
			case "HTTP 404 for the file":
				providers = []metadata.Provider{&scriptedProvider{lateProvider: known, slug: "tmdb", search: func(query metadata.SearchQuery) ([]metadata.SearchResult, error) {
					if query.ProviderIDs["_filepath"] != "" {
						return nil, errors.New("provider returned HTTP 404")
					}
					return known.Search(ctx, query)
				}}}
			case "wrong result for the file":
				providers = []metadata.Provider{byTitle([]metadata.SearchResult{{Name: "Unrelated", Year: 1950, ProviderIDs: map[string]string{"tmdb": "1"}, Provider: "tmdb"}})}
			case "show NFO written during the match":
				// The unreadable episode NFO must not hide the change.
				if err := os.WriteFile(filepath.Join(title, "Season 01", "Waiting Title (2020) - S01E01.nfo"), nil, 0); err != nil {
					t.Fatal(err)
				}
				known.found = false
				providers = []metadata.Provider{nfo.NewProvider(), &scriptedProvider{lateProvider: known, slug: "tmdb", onMetadata: func() {
					known.found = true
					document := "<tvshow><title>Waiting Title</title><year>2020</year><tmdbid>" + known.id + "</tmdbid></tvshow>"
					if err := os.WriteFile(filepath.Join(title, "tvshow.nfo"), []byte(document), 0o644); err != nil {
						t.Error(err)
					}
				}}}
			}
			h := newSeriesRefreshHarness(t, dsn, providers...)
			h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
			h.service.SetStaticProviders("en", providers...)
			folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Queued " + known.id, Type: "series", Paths: []string{root}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folder.ID)
				_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID)
			})
			started := time.Now()
			if _, err := h.scan.ScanFolder(ctx, folder); err != nil {
				t.Fatal(err)
			}
			if err := h.worker.FlushTVQuietWindow(ctx, folder.ID, root); err != nil {
				t.Fatal(err)
			}
			if _, err := h.worker.ProcessAllByFolderAndPathPrefix(ctx, folder.ID, root, started); err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.worker.RetryUnmatchedItemsByFolderAndPathPrefix(ctx, folder.ID, root); err != nil {
				t.Fatal(err)
			}
			var status string
			if err := h.pool.QueryRow(ctx, `
				SELECT mi.status FROM media_items mi JOIN media_files mf ON mf.content_id = mi.content_id
				WHERE mf.media_folder_id = $1`, folder.ID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != "matched" {
				t.Errorf("the title is %s after its first scan, want matched", status)
			}
		})
	}
}
