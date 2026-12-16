package metadata_test

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

func TestSplitMovieRetryEditDB(t *testing.T) {
	h, folder, _, file, initial := provisionalSplitMovie(t)
	dir := filepath.Dir(file)
	path := strings.TrimSuffix(file, filepath.Ext(file)) + ".nfo"
	writeFixtureFile(t, path, "<movie><title>Quiet Orbit</title></movie>")
	h.ingest(t, folder)
	sibling := writeMovieFile(t, dir, "Other.mkv")
	owner := contentid.ForLocal(sibling)
	if _, err := h.pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status)
 VALUES ($1, 'movie', 'Other', 'unmatched')`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
 VALUES ($1, $2, $3, $4, 1)`, owner, folder.ID, sibling, dir); err != nil {
		t.Fatal(err)
	}
	writeNewerFile(t, path, "<movie><title>Quiet Orbit Revised</title></movie>")
	listing := scanner.ReadSidecarListing([]string{folder.Paths[0], dir})
	check := func(want string) {
		t.Helper()
		if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], listing); err != nil {
			t.Fatal(err)
		}
		item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Title != want {
			t.Fatalf("title = %q, want %q", item.Title, want)
		}
	}
	check("Quiet Orbit")
	if _, err := h.pool.Exec(t.Context(), "UPDATE media_files SET missing_since = now() WHERE file_path = $1", sibling); err != nil {
		t.Fatal(err)
	}
	check("Quiet Orbit Revised")

	// Restoring read access changes neither the file nor the listing.
	denied := &unreadableSplitNFO{Provider: nfo.NewProvider(), file: file, cause: fs.ErrPermission}
	metadata.SetChainForTest(h.service, folder.ID, denied)
	writeNewerFile(t, path, "<movie><title>Quiet Orbit Final</title></movie>")
	listing = scanner.ReadSidecarListing([]string{folder.Paths[0], dir})
	check("Quiet Orbit Revised")
	metadata.SetChainForTest(h.service, folder.ID, nfo.NewProvider())
	check("Quiet Orbit Final")
}

type unreadableSplitNFO struct {
	*nfo.Provider
	file         string
	cause        error
	allowLookups int
}

func (p *unreadableSplitNFO) ItemSidecarPaths(ctx context.Context, req metadata.MetadataRequest) metadata.LocalSidecars {
	if p.allowLookups > 0 {
		p.allowLookups--
	}
	return p.Provider.ItemSidecarPaths(ctx, req)
}

func (p *unreadableSplitNFO) GetMetadata(ctx context.Context, req metadata.MetadataRequest) (*metadata.MetadataResult, error) {
	if p.allowLookups == 0 && req.FilePath == p.file {
		return nil, errors.Join(metadata.ErrLocalMetadataUnavailable, p.cause)
	}
	return p.Provider.GetMetadata(ctx, req)
}

func TestSplitMovieDeniedNFODB(t *testing.T) {
	h, folder, remote, file, initial := provisionalSplitMovie(t)
	local := &unreadableSplitNFO{Provider: nfo.NewProvider(), file: file, cause: fs.ErrPermission}
	metadata.SetChainForTest(h.service, folder.ID, local, remote)
	req := metadata.ProcessRequest{ContentID: initial.contentID, FolderID: strconv.Itoa(folder.ID), Mode: metadata.ModeScheduledRefresh}
	result, err := h.service.Process(t.Context(), req)
	if err != nil || !result.Pinned || result.Updated {
		t.Fatalf("denied only NFO: %+v, %v", result, err)
	}
	local.cause = fs.ErrNotExist
	if _, err := h.service.Process(t.Context(), req); !errors.Is(err, metadata.ErrLocalMetadataUnavailable) {
		t.Fatalf("temporary read failure: %v", err)
	}
	local.cause = fs.ErrPermission
	other := h.addSplitVersion(t, folder, initial.contentID, "Other")
	writeFixtureFile(t, filepath.Join(other, "Other.nfo"), "<movie><title>Quiet Orbit</title></movie>")
	result, err = h.service.Process(t.Context(), req)
	if err != nil || !result.Updated {
		t.Fatalf("readable alternative: %+v, %v", result, err)
	}
	writeNewerFile(t, filepath.Join(other, "Other.nfo"), "<movie><title>Quiet Orbit Revised</title></movie>")
	if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], scanner.ReadSidecarListing([]string{folder.Paths[0], filepath.Dir(file), other})); err != nil {
		t.Fatal(err)
	}
	item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
	if err != nil || item.Title != "Quiet Orbit Revised" {
		t.Fatalf("readable edit: %+v, %v", item, err)
	}
	req.Mode = metadata.ModeManualRefresh
	if _, err := h.service.Process(t.Context(), req); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("manual refresh: %v", err)
	}

	// A permission repair alone doesn't change the folder listing.
	writeNewerFile(t, filepath.Join(other, "Other.nfo"), "<movie><tmdbid>123</tmdbid></movie>")
	writeFixtureFile(t, strings.TrimSuffix(file, filepath.Ext(file))+".nfo", "<movie><title>Quiet Orbit Final</title></movie>")
	listing := scanner.ReadSidecarListing([]string{folder.Paths[0], filepath.Dir(file), other})
	check := func(want string) {
		t.Helper()
		if _, err := h.service.CheckLocalSidecars(t.Context(), folder.ID, folder.Paths[0], listing); err != nil {
			t.Fatal(err)
		}
		item, err := catalog.NewItemRepository(h.pool).GetByID(t.Context(), initial.contentID)
		if err != nil || item.Title != want {
			t.Fatalf("after permission change: got %+v, want %q, err %v", item, want, err)
		}
	}
	check("Quiet Orbit Revised")
	metadata.SetChainForTest(h.service, folder.ID, nfo.NewProvider(), remote)
	check("Quiet Orbit Final")

	// Lose access after the locked fingerprint, before choosing which
	// versions to apply. Restore it without changing either file.
	h.service.SetAutoCacheImages(false)
	for _, tc := range []struct{ alternative, during, after string }{
		{"", "Quiet Orbit Final", "First edit"},
		{"Fallback", "Fallback", "Second edit"},
	} {
		if tc.alternative != "" {
			writeNewerFile(t, filepath.Join(other, "Other.nfo"), "<movie><title>"+tc.alternative+"</title></movie>")
		}
		writeNewerFile(t, strings.TrimSuffix(file, ".mkv")+".nfo", "<movie><title>"+tc.after+"</title></movie>")
		listing = scanner.ReadSidecarListing([]string{folder.Paths[0], filepath.Dir(file), other})
		metadata.SetChainForTest(h.service, folder.ID, &unreadableSplitNFO{
			Provider: nfo.NewProvider(), file: file, cause: fs.ErrPermission,
			allowLookups: 2, // The initial fingerprint and the one under the item lock.
		}, remote)
		check(tc.during)
		metadata.SetChainForTest(h.service, folder.ID, nfo.NewProvider(), remote)
		check(tc.after)
	}
}
