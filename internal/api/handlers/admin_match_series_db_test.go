package handlers

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// Earlier Identify passes may already have assigned the league ID to the TV
// item. The group must follow the files before Identify looks up that ID again.
func TestMatchSharedSeriesInLibraryDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	plugin := insertMetadataProvider(t, pool, "test.series."+suffix)
	folders := catalog.NewFolderRepository(pool)
	queue := &flakyScanQueue{calls: 1}
	libraries := &LibraryHandler{folderRepo: folders, ChainRepo: metadata.NewChainRepository(pool), ScanQueue: queue}
	root := t.TempDir()
	sports := LibraryCreateRequest{Name: "Racing " + suffix, Type: "series", Paths: []string{root}, Providers: map[string][]ProviderChainEntryInput{
		"series": {{PluginInstallationID: plugin, CapabilityID: "meta", Enabled: true}},
	}}
	// Failing to save a chain leaves the path available and queues no scan.
	sports.Providers["series"][0].PluginInstallationID = -1
	if _, err := libraries.CreateLibrary(ctx, sports); err == nil || len(queue.queued) != 0 {
		t.Fatal("invalid chain published a library")
	}
	sports.Providers["series"][0].PluginInstallationID = plugin
	folder, err := libraries.CreateLibrary(ctx, sports)
	if err != nil {
		t.Fatal(err)
	}
	tv, err := folders.Create(ctx, catalog.CreateFolderInput{Type: "series", Name: "TV " + suffix, Paths: []string{t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	tvdb := "9" + suffix[len(suffix)-8:]
	source := "series-tvdb-" + tvdb
	file := filepath.Join(root, "Races", "Race S2025E01.mkv")
	destination := contentid.ForLocal(file)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id IN ($1,$2)`, tv.ID, folder.ID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN ($1,$2)`, source, destination)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN ($1,$2)`, tv.ID, folder.ID)
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items(content_id,type,title,status,tvdb_id) VALUES ($1,'series','Documentary','matched',$2)`, source, tvdb)
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2),($1,$3)`, source, tv.ID, folder.ID)
	exec(`INSERT INTO media_files(content_id,media_folder_id,file_path,content_group_key,canonical_root_path)
        VALUES($1,$2,$3,'tv',$3),($1,$4,$5,'races',$5)`, source, tv.ID, tv.Paths[0], folder.ID, file)
	exec(`INSERT INTO media_item_groups(media_folder_id,group_key_version,content_group_key,content_id)
        VALUES ($1,1,'tv',$3),($2,1,'races',$3)`, tv.ID, folder.ID, source)
	exec(`INSERT INTO media_item_roots(media_folder_id,canonical_root_path,content_id) VALUES ($1,$2,$3)`, folder.ID, file, source)
	exec(`INSERT INTO media_item_provider_ids(content_id,provider,provider_id,item_type) VALUES($1,'meta',$2,'series')`, source, suffix)
	ids := map[string]string{"meta": suffix}
	svc := &fakeMatchMetadataService{splitChoice: &metadata.SeriesMatchTarget{Title: "Races", Provider: "meta"}, processResult: &metadata.ProcessResult{ContentID: source, Updated: true}}
	items := catalog.NewItemRepository(pool)
	h := NewAdminMatchHandler(items, &PoolFolderLookup{Pool: pool}, svc)
	h.Split = NewAdminSplitHandler(pool, items, svc, nil, nil, nil, folders)
	if _, err := h.ApplyAdminItemMatch(ctx, source, AdminMatchApplyRequest{LibraryID: &tv.ID, ProviderIDs: map[string]string{"tvdb": tvdb}}); err != nil || svc.lastProcess.ContentID != source {
		t.Fatalf("confirmation separated the series: %v", err)
	}
	// A failed enrichment after commit must direct the editor and retry
	// to the new series. The source no longer belongs to this library.
	svc.processResult = &metadata.ProcessResult{}
	req := AdminMatchApplyRequest{LibraryID: &folder.ID, ProviderIDs: ids}
	result, err := h.ApplyAdminItemMatch(ctx, source, req)
	if err != nil || result.ContentID != destination || svc.retryID != destination {
		t.Fatalf("apply = %+v, retry = %q, error = %v", result, svc.retryID, err)
	}
	if chosen, err := items.IdentityChosen(ctx, destination); err != nil || !chosen {
		t.Fatalf("split lost the choice before retry: %v", err)
	}
	if svc.lastProcess.ContentID != destination {
		t.Fatalf("identified %s, want %s", svc.lastProcess.ContentID, destination)
	}
	var ok bool
	err = pool.QueryRow(ctx, `SELECT
        EXISTS (SELECT 1 FROM media_files f JOIN media_item_groups g USING (media_folder_id,content_group_key,content_id)
            JOIN media_item_roots r USING (media_folder_id,canonical_root_path,content_id)
            JOIN media_item_provider_ids p USING (content_id)
            WHERE f.media_folder_id=$1 AND f.content_id=$2 AND p.provider='meta' AND p.provider_id=$3)
        AND EXISTS (SELECT 1 FROM media_files f JOIN media_item_groups g USING (media_folder_id,content_group_key,content_id)
            WHERE f.media_folder_id=$4 AND f.content_id=$5)
        AND NOT EXISTS (SELECT 1 FROM media_item_libraries WHERE media_folder_id=$1 AND content_id=$5)`,
		folder.ID, destination, suffix, tv.ID, source).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("split left wrong ownership: %v", err)
	}
	if _, err := h.ApplyAdminItemMatch(ctx, source, req); err == nil {
		t.Fatal("stale apply changed the TV series")
	}
}
