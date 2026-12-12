package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
)

func matchTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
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
	return pool
}

// Earlier Identify passes may already have assigned the league ID to the TV
// item. The group must follow the files before Identify looks up that ID again.
func TestMatchSharedSeriesInLibraryDB(t *testing.T) {
	for _, scenario := range []string{"specials", "regular", "chain edited", "fallback enabled", "enrichment refused", "destination unavailable"} {
		t.Run(scenario, func(t *testing.T) { checkSeriesMatch(t, scenario) })
	}
}

func checkSeriesMatch(t *testing.T, scenario string) {
	season := 2025
	if scenario == "specials" {
		season = 0
	}
	t.Helper()
	ctx := t.Context()
	pool := matchTestPool(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	folder, tv := matchSeriesLibraries(t, pool, suffix)
	folders := catalog.NewFolderRepository(pool)
	tvdb := "9" + suffix[len(suffix)-8:]
	source := "series-tvdb-" + tvdb
	file := filepath.Join(folder.Paths[0], "Races", fmt.Sprintf("Race S%02dE01-E02.mkv", season))
	destination := contentid.ForLocal(file)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM metadata_refresh_debt WHERE content_id=$1`, destination)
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
	// This file serves two episodes. Both have state before the split.
	user := insertTestUser(t, pool, "series-split-"+suffix, []int{tv.ID, folder.ID})
	first, second := source+"-a", source+"-b"
	exec(`INSERT INTO episodes (content_id,series_id,season_number,episode_number)
		VALUES ($1,$3,$4,1),($2,$3,$4,2)`, first, second, source, season)
	exec(`UPDATE media_files SET episode_id=$1,season_number=$3,episode_number=1,
		multi_episode_start=1,multi_episode_end=2 WHERE media_folder_id=$2`, first, folder.ID, season)
	exec(`INSERT INTO user_watch_progress (user_id,profile_id,media_item_id,position_seconds,duration_seconds)
		VALUES ($1,'00000000-0000-4000-8000-000000000001',$2,123,600)`, user, first)
	exec(`INSERT INTO user_watch_history (id,user_id,profile_id,media_item_id,completed)
		VALUES (gen_random_uuid()::text,$1,'00000000-0000-4000-8000-000000000001',$2,true)`, user, second)
	exec(`INSERT INTO media_files (content_id,media_folder_id,file_path,content_group_key,missing_since)
		VALUES ($1,$2,$3,'missing',now())`, source, folder.ID, file+".missing")
	exec(`INSERT INTO media_item_groups(media_folder_id,group_key_version,content_group_key,content_id)
		VALUES ($1,1,'missing',$2)`, folder.ID, source)
	exec(`INSERT INTO media_files (media_folder_id,file_path,content_group_key)
		VALUES ($1,$2,'races')`, folder.ID, file+".pending")
	svc := &fakeMatchMetadataService{splitChoice: &metadata.SeriesMatchTarget{Title: "Races", Provider: "meta"}, processResult: &metadata.ProcessResult{ContentID: source, Updated: true}}
	items := catalog.NewItemRepository(pool)
	h := NewAdminMatchHandler(items, &PoolFolderLookup{Pool: pool}, svc)
	h.Split = NewAdminSplitHandler(pool, items, svc, nil, nil, nil, folders)
	if _, err := h.ApplyAdminItemMatch(ctx, source, AdminMatchApplyRequest{LibraryID: &tv.ID, ProviderIDs: map[string]string{"tvdb": tvdb}}); err != nil || svc.lastProcess.ContentID != source {
		t.Fatalf("confirmation separated the series: %v", err)
	}
	req := AdminMatchApplyRequest{LibraryID: &folder.ID, ProviderIDs: ids}
	if scenario != "regular" && scenario != "specials" {
		checkMatchInterruption(t, scenario, h, svc, source, destination, tv.ID, req)
		return
	}
	checkMatchRetry(t, h, svc, source, destination, tv.ID, req)
	if chosen, err := items.IdentityChosen(ctx, destination); err != nil || !chosen {
		t.Fatalf("split lost the choice before retry: %v", err)
	}
	if svc.lastProcess.ContentID != destination {
		t.Fatalf("identified %s, want %s", svc.lastProcess.ContentID, destination)
	}
	var ok bool
	err := pool.QueryRow(ctx, `SELECT
        EXISTS (SELECT 1 FROM media_files f JOIN media_item_groups g USING (media_folder_id,content_group_key,content_id)
            JOIN media_item_roots r USING (media_folder_id,canonical_root_path,content_id)
            JOIN media_item_provider_ids p USING (content_id)
            WHERE f.media_folder_id=$1 AND f.content_id=$2 AND p.provider='meta' AND p.provider_id=$3)
        AND EXISTS (SELECT 1 FROM media_files f JOIN media_item_groups g USING (media_folder_id,content_group_key,content_id)
            WHERE f.media_folder_id=$4 AND f.content_id=$5)
        AND EXISTS (SELECT 1 FROM media_item_groups WHERE media_folder_id=$1 AND content_group_key='missing' AND content_id=$2)
        AND NOT EXISTS (SELECT 1 FROM media_item_libraries WHERE media_folder_id=$1 AND content_id=$5)`,
		folder.ID, destination, suffix, tv.ID, source).Scan(&ok)
	if err != nil || !ok {
		t.Errorf("split left wrong ownership: %v", err)
	}
	err = pool.QueryRow(ctx, `SELECT
		EXISTS (SELECT 1 FROM user_watch_progress p JOIN episodes e ON e.content_id=p.media_item_id
			JOIN media_files f ON f.episode_id=e.content_id
			WHERE p.user_id=$1 AND p.position_seconds=123 AND e.series_id=$2 AND e.season_number=$3 AND e.episode_number=1)
		AND EXISTS (SELECT 1 FROM user_watch_history h JOIN episodes e ON e.content_id=h.media_item_id
			WHERE h.user_id=$1 AND h.completed AND e.series_id=$2 AND e.season_number=$3 AND e.episode_number=2)`, user, destination, season).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("episode progress or history did not follow the moved file: %v", err)
	}
	if _, err := h.ApplyAdminItemMatch(ctx, source, req); err == nil {
		t.Fatal("stale apply changed the TV series")
	}
}

func matchSeriesLibraries(t *testing.T, pool *pgxpool.Pool, suffix string) (LibraryView, *models.MediaFolder) {
	t.Helper()
	ctx := t.Context()
	plugin := insertMetadataProvider(t, pool, "test.series."+suffix)
	// Like Sportarr, this provider only runs when selected explicitly.
	if _, err := pool.Exec(ctx, `UPDATE plugin_capabilities SET metadata='{"default_enabled":false}' WHERE plugin_installation_id=$1`, plugin); err != nil {
		t.Fatal(err)
	}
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
	return folder, tv
}

func TestExistingMatchOwnerDB(t *testing.T) {
	ctx := t.Context()
	tx, err := matchTestPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	from, to := "from-"+suffix, "to-"+suffix
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO media_items (content_id,type,title,status,tvdb_id)
		VALUES ($1,'series','TV','matched','11'),($2,'series','Sports','matched','22')`, from, to)
	exec(`INSERT INTO media_item_provider_ids(content_id,item_type,provider,provider_id)
		VALUES ($1,'series','league',$1),($2,'series','league',$2),($1,'series','extra',$1),($2,'series','extra',$2)`, from, to)
	exec(`INSERT INTO media_item_aliases (content_id,title,kind,provider) VALUES ($1,'TV alias','alternate','league')`, from)
	target := splitTarget{itemType: "series", contentID: to, matchPlugin: "league", providerIDs: map[string]string{"tvdb": "22", "league": from}}
	if err := checkMatchOwner(ctx, tx, target); err == nil {
		t.Error("accepted a destination with another league ID")
	}
	target.providerIDs["league"] = to
	target.relatedIDs = map[string]string{"extra": from}
	if err := moveMatchClaims(ctx, tx, from, target, 0); err != nil {
		t.Fatal(err)
	}
	var retained bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM media_item_aliases WHERE content_id=$1)`, from).Scan(&retained); err != nil || !retained {
		t.Errorf("removed alias of the league left on the source: %v", err)
	}
	exec(`DELETE FROM media_item_provider_ids WHERE content_id=$1 AND provider='extra'`, to)
	if err := moveMatchClaims(ctx, tx, from, target, 0); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM media_item_provider_ids WHERE content_id=$1 AND provider='extra')`, from).Scan(&retained); err != nil || !retained {
		t.Errorf("took a related ID from a different confirmed league: %v", err)
	}
	// Even when the source owns the selected league, the destination's
	// existing cross-reference must not be overwritten.
	exec(`DELETE FROM media_item_provider_ids WHERE content_id=$1 AND provider='league'`, to)
	exec(`INSERT INTO media_item_provider_ids(content_id,item_type,provider,provider_id)
		VALUES ($1,'series','extra',$1)`, to)
	target.providerIDs["league"] = from
	if err := moveMatchClaims(ctx, tx, from, target, 0); err != nil {
		t.Fatalf("different related ID on destination: %v", err)
	}
	for _, id := range []string{from, to} {
		var got string
		err := tx.QueryRow(ctx, `SELECT provider_id FROM media_item_provider_ids WHERE content_id=$1 AND provider='extra'`, id).Scan(&got)
		if err != nil || got != id {
			t.Errorf("related ID on %q = %q, want %q: %v", id, got, id, err)
		}
	}
}

func checkMatchRetry(t *testing.T, h *AdminMatchHandler, svc *fakeMatchMetadataService, source, destination string, tv int, req AdminMatchApplyRequest) {
	t.Helper()
	ctx := t.Context()
	svc.processResult = &metadata.ProcessResult{}
	setOffline := func(offline bool) {
		t.Helper()
		if _, err := h.Split.pool.Exec(ctx, `UPDATE media_files SET missing_since=CASE WHEN $1 THEN now() END WHERE media_folder_id=$2`, offline, tv); err != nil {
			t.Fatal(err)
		}
	}
	setOffline(true)
	_, err := h.ApplyAdminItemMatch(ctx, source, req)
	if problem, ok := errors.AsType[*APIError](err); !ok || problem.Status != http.StatusConflict {
		t.Errorf("other library offline: got %v, want conflict", err)
	}
	setOffline(false)
	configureRelatedProvider(t, h.Split.pool, tv, *req.LibraryID, source, req.ProviderIDs["meta"], svc)
	result, err := h.ApplyAdminItemMatch(ctx, source, req)
	if err != nil || result.ContentID != destination || svc.retryID != destination {
		t.Fatalf("apply = %+v, retry = %q, error = %v", result, svc.retryID, err)
	}
	checkConcurrentMatchWrites(t, h.Split.pool, *req.LibraryID, source, destination)
	// Neither the fake Identify nor its retry writes debt. Recovery must
	// already have been persisted by the transaction that moved the files.
	var recovery bool
	err = h.Split.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM metadata_refresh_debt
		WHERE target_type='item' AND content_id=$1 AND match_folder_id=$2 AND match_request_id IS NOT NULL
		AND last_error='' AND next_refresh_at BETWEEN now() AND now()+interval '10 minutes')`, destination, *req.LibraryID).Scan(&recovery)
	if err != nil || !recovery {
		t.Errorf("saved match lacks a recovery request: %v", err)
	}
}

type editingChainService struct {
	*fakeMatchMetadataService
	change func()
}

func (s editingChainService) PrepareSeriesMatch(ctx context.Context, item *models.MediaItem, folder int, folders []int, ids map[string]string) (*metadata.SeriesMatchTarget, error) {
	choice, err := s.fakeMatchMetadataService.PrepareSeriesMatch(ctx, item, folder, folders, ids)
	s.change()
	return choice, err
}

func checkMatchInterruption(t *testing.T, scenario string, h *AdminMatchHandler, svc *fakeMatchMetadataService, source, destination string, tv int, req AdminMatchApplyRequest) {
	t.Helper()
	ctx := t.Context()
	selected := *req.LibraryID
	if scenario == "chain edited" || scenario == "fallback enabled" {
		checkChainEdit(t, h, svc, source, tv, req, scenario)
		return
	}
	scope := access.MetadataCurationScope{LibraryIDs: []int{selected, tv}}
	ctx = access.WithMetadataCurationScope(ctx, scope)
	authorize := scope.Authorizer()
	ctx = access.WithMetadataCurationAuthorizer(ctx, func(ctx context.Context, libraries []int) error {
		if scenario == "destination unavailable" && svc.lastProcess.ContentID == destination {
			return access.ErrMetadataCurationScope
		}
		return authorize(ctx, libraries)
	})
	svc.processErr = access.ErrMetadataCurationScope
	svc.processResult = nil
	result, err := h.ApplyAdminItemMatch(ctx, source, req)
	var queued bool
	if qErr := h.Split.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM metadata_refresh_debt WHERE content_id=$1)`, destination).Scan(&queued); qErr != nil || queued || svc.retryID != "" {
		t.Fatalf("refused write must not queue an automatic retry: %v", qErr)
	}
	if scenario == "destination unavailable" {
		if problem, ok := errors.AsType[*APIError](err); !ok || problem.Status != http.StatusForbidden || result.ContentID != "" {
			t.Fatalf("unexpected response: %+v, %v", result, err)
		}
	} else if err != nil || result.ContentID != destination || !result.Updated {
		t.Fatalf("lost the committed destination: %+v, %v", result, err)
	}
}

func checkChainEdit(t *testing.T, h *AdminMatchHandler, svc *fakeMatchMetadataService, source string, tv int, req AdminMatchApplyRequest, scenario string) {
	t.Helper()
	ctx := t.Context()
	pool := h.Split.pool
	h.Split.metadata = editingChainService{svc, func() {
		repo := metadata.NewChainRepository(pool)
		entries, err := repo.GetChain(ctx, *req.LibraryID, "series")
		if err != nil {
			t.Fatal(err)
		}
		if scenario == "fallback enabled" {
			_, err = pool.Exec(ctx, `UPDATE plugin_capabilities SET metadata='{"default_enabled":true}' WHERE plugin_installation_id=$1`, entries[0].PluginInstallationID)
		} else {
			err = repo.SetChain(ctx, tv, entries)
		}
		if err != nil {
			t.Fatal(err)
		}
	}}
	_, err := h.ApplyAdminItemMatch(ctx, source, req)
	if problem, ok := errors.AsType[*APIError](err); !ok || problem.Status != http.StatusConflict {
		t.Errorf("changed chain should prevent transfer: %v", err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `SELECT content_id FROM media_item_provider_ids WHERE provider='meta' AND provider_id=$1`, req.ProviderIDs["meta"]).Scan(&owner); err != nil || owner != source {
		t.Errorf("provider moved to %q: %v", owner, err)
	}
}

func configureRelatedProvider(t *testing.T, pool *pgxpool.Pool, tv, selected int, source, id string, svc *fakeMatchMetadataService) {
	t.Helper()
	ctx := t.Context()
	var plugin int
	if err := pool.QueryRow(ctx, `SELECT plugin_installation_id FROM library_provider_chains WHERE media_folder_id=$1 AND capability_id='meta'`, selected).Scan(&plugin); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_capabilities(plugin_installation_id, capability_id, capability_type, metadata)
		VALUES ($1,'external','metadata_provider.v1','{}')`, plugin); err != nil {
		t.Fatal(err)
	}
	if err := metadata.NewChainRepository(pool).SetChain(ctx, tv, []metadata.ChainEntry{{PluginInstallationID: plugin, CapabilityID: "external", ContentLevel: "series", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_provider_ids(content_id,item_type,provider,provider_id) VALUES ($1,'series','external',$2)`, source, id); err != nil {
		t.Fatal(err)
	}
	svc.splitChoice.RelatedIDs = map[string]string{"external": id}
}

func checkConcurrentMatchWrites(t *testing.T, pool *pgxpool.Pool, folder int, source, destination string) {
	t.Helper()
	ctx := t.Context()
	var retained bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media_item_provider_ids WHERE provider='external' AND content_id=$1)`, source).Scan(&retained); err != nil || !retained {
		t.Errorf("remaining library lost its provider ID: %v", err)
	}
	// The matcher read the previous owner just before the split committed.
	var pending models.MediaFile
	if err := pool.QueryRow(ctx, `SELECT id,file_path FROM media_files
		WHERE media_folder_id=$1 AND content_group_key='races' AND content_id IS NULL`, folder).Scan(&pending.ID, &pending.FilePath); err != nil {
		t.Fatal(err)
	}
	if err := catalog.NewGroupClaimRepository(pool).ClaimAndRelinkFiles(ctx, folder, 1, "races", source, &pending); err == nil {
		t.Error("matcher accepted a stale group owner")
	}
	// These calls settle work started before the correction.
	debts := metadata.NewRefreshDebtRepository(pool)
	if err := debts.MarkSuccess(ctx, destination, 100, metadata.RefreshDebtReasonProviderArtwork, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := debts.MarkFailure(ctx, destination, 100, metadata.RefreshDebtReasonRefreshFailure, time.Now().Add(time.Hour), 1, "old failure"); err != nil {
		t.Fatal(err)
	}
	if err := debts.DeleteDebt(ctx, destination); err != nil {
		t.Fatal(err)
	}
}
