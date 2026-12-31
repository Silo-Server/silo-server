package metadata_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
)

// remakeProvider knows two shows of one title, told apart only by their year.
type remakeProvider struct{ ids map[int]string }

func (p remakeProvider) Slug() string { return "tmdb" }
func (p remakeProvider) Name() string { return "The Movie Database" }
func (p remakeProvider) Search(_ context.Context, query metadata.SearchQuery) ([]metadata.SearchResult, error) {
	var results []metadata.SearchResult
	for _, year := range []int{1965, 2018} {
		if id := query.ProviderIDs["tmdb"]; id == "" || id == p.ids[year] {
			results = append(results, metadata.SearchResult{Name: "Lost in Harbour", Year: year, ProviderIDs: map[string]string{"tmdb": p.ids[year]}, Provider: "tmdb"})
		}
	}
	return results, nil
}

func (p remakeProvider) GetMetadata(_ context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	for year, id := range p.ids {
		if req.ProviderIDs["tmdb"] == id {
			return &metadata.MetadataResult{HasMetadata: true, Title: "Lost in Harbour", Year: year, ProviderIDs: map[string]string{"tmdb": id}}, nil
		}
	}
	return &metadata.MetadataResult{}, nil
}

// A show folder without a year is one show when only some of its files name the
// year, so its NFO counts and that year can tell remakes apart. Files that name
// two years may be two shows, so there the NFO doesn't speak for both and the
// first file's own year decides.
func TestMixedEpisodeYearsMatchDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	for _, tt := range []struct {
		name, first, second string
		nfoYear, want       int // years; 0: no NFO
	}{
		{name: "the NFO names the show", first: "lost.in.harbour.s01e01.mkv", second: "Lost.in.Harbour.2018.S02E01.mkv", nfoYear: 1965, want: 1965},
		{name: "a file names the year", first: "lost.in.harbour.s01e01.mkv", second: "Lost.in.Harbour.2018.S02E01.mkv", want: 2018},
		{name: "the files name two years", first: "Lost.in.Harbour.1965.S01E01.mkv", second: "Lost.in.Harbour.2018.S02E01.mkv", nfoYear: 2018, want: 1965},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			base := 700_000_000 + time.Now().UnixNano()%100_000_000
			provider := remakeProvider{ids: map[int]string{1965: fmt.Sprint(base), 2018: fmt.Sprint(base + 1)}}
			root := t.TempDir()
			show := filepath.Join(root, "Lost.in.Harbour")
			writeMovieFile(t, filepath.Join(show, "S01"), tt.first)
			writeMovieFile(t, filepath.Join(show, "S02"), tt.second)
			if tt.nfoYear != 0 {
				document := "<tvshow><title>Lost in Harbour</title><uniqueid type=\"tmdb\">" + provider.ids[tt.nfoYear] + "</uniqueid></tvshow>"
				if err := os.WriteFile(filepath.Join(show, "tvshow.nfo"), []byte(document), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			h := newSeriesRefreshHarness(t, dsn, nfo.NewProvider(), provider)
			h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
			h.service.SetStaticProviders("en", nfo.NewProvider(), provider)
			folderID, scan := mixedYearsLibrary(t, h, root)
			scan()
			var ids string // of each file's match, empty for a file without one
			if err := h.pool.QueryRow(ctx, `
				SELECT string_agg(DISTINCT COALESCE(p.provider_id, ''), ',') FROM media_files f
				LEFT JOIN media_item_provider_ids p ON p.content_id = f.content_id AND p.provider = 'tmdb'
				WHERE f.media_folder_id = $1`, folderID).Scan(&ids); err != nil {
				t.Fatal(err)
			}
			if want := provider.ids[tt.want]; ids != want {
				t.Errorf("matched TMDB %q, want %q (1965 is %s, 2018 is %s)", ids, want, provider.ids[1965], provider.ids[2018])
			}
		})
	}
}

// A scan leaves such a show waiting while nothing about it changed. Its folder
// has to count as one show there too, or its poster would look new every time.
func TestMixedEpisodeYearsWaitDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	root := t.TempDir()
	show := filepath.Join(root, "Lost.in.Harbour")
	writeMovieFile(t, filepath.Join(show, "S01"), "lost.in.harbour.s01e01.mkv")
	writeMovieFile(t, filepath.Join(show, "S02"), "Lost.in.Harbour.2018.S02E01.mkv")
	if err := os.WriteFile(filepath.Join(show, "poster.jpg"), []byte("poster"), 0o644); err != nil {
		t.Fatal(err)
	}
	provider := &lateProvider{} // It never finds the show.
	h := newSeriesRefreshHarness(t, dsn)
	h.service.SetLocalSidecarStore(metadata.NewLocalSidecarRepository(h.pool))
	h.service.SetStaticProviders("en", nfo.NewProvider(), provider)
	_, scan := mixedYearsLibrary(t, h, root)
	scan()
	if provider.searches == 0 {
		t.Fatal("the first scan did not search for the show")
	}
	provider.searches = 0
	scan()
	if provider.searches != 0 {
		t.Errorf("%d searches for a show that did not change, want none", provider.searches)
	}
}

// mixedYearsLibrary creates a TV library of root and returns its ID and a
// function that scans it with its matching.
func mixedYearsLibrary(t *testing.T, h *seriesRefreshHarness, root string) (int, func()) {
	t.Helper()
	ctx := t.Context()
	folder, err := h.folders.Create(ctx, catalog.CreateFolderInput{Name: "Mixed years " + filepath.Base(filepath.Dir(root)), Type: "series", Paths: []string{root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_files WHERE media_folder_id = $1)`, folder.ID)
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder.ID)
	})
	return folder.ID, func() {
		t.Helper()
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
	}
}
