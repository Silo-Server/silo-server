package requests

import (
	"encoding/json"
	"testing"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestPlannedPresenceDatabase(t *testing.T) {
	repo, pool := lifecycleTestRepository(t)
	ctx := t.Context()
	seed := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for _, table := range []string{"media_items", "media_item_libraries", "media_folders", "media_files", "media_item_provider_ids", "episodes", "episode_libraries"} {
		seed("CREATE TABLE " + table + " (LIKE public." + table + " INCLUDING ALL)")
	}
	seed(`INSERT INTO media_folders(id,type,name,enabled) VALUES (1,'movies','Main',true),(2,'movies','Other',false);
 INSERT INTO media_items(content_id,type,title,tmdb_id) VALUES ('movie','movie','Film','123');
 INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ('movie',1),('movie',2)`)
	svc := NewService(repo, nil, NewCatalogPresence(catalog.NewItemRepository(pool)))
	req := Request{MediaType: MediaTypeMovie, TMDBID: 123}
	check := func(attrs *v1.FulfillmentAttributes, want bool) {
		t.Helper()
		got, err := svc.plannedPresence(ctx, req, attrs)
		if err != nil || got != want {
			t.Fatalf("attributes %v: got %t, %v, want %t", attrs, got, err, want)
		}
	}
	check(nil, false)
	seed(`INSERT INTO media_files(id,media_folder_id,file_path,content_id,resolution,audio_tracks,missing_since) VALUES
 (1,1,'main','movie','1080p','[{"language":"fra"}]',NULL),
 (2,1,'lost','movie','2160p','[]',now()),
 (3,2,'hidden','movie','2160p','[]',NULL)`)
	check(nil, true)
	check(&v1.FulfillmentAttributes{Height: 2160}, false)
	check(&v1.FulfillmentAttributes{Height: 1080, AudioLanguage: "fr"}, true)
	checkMixedMovie(t, repo, svc, seed)
	seed(`INSERT INTO media_files(id,media_folder_id,file_path,content_id,resolution,audio_tracks) VALUES
 (4,1,'new','movie','2160p','[{"language":"eng"}]')`)
	check(&v1.FulfillmentAttributes{Height: 2160}, true)
	checkMixedDelivery(t, svc, 2)
	req.RequesterChoices.Intent = &VersionIntent{Selection: versionBoth}
	seed(`UPDATE media_files SET resolution='2160p' WHERE id=1`)
	check(nil, false)
	check(&v1.FulfillmentAttributes{Height: 2160}, true)
	present, err := svc.presentRequests(ctx, []*Request{&req})
	if err != nil || present[req.ID] {
		t.Fatalf("UHD alone satisfied both before approval: %v %v", present, err)
	}
	automatic := req
	automatic.RequesterChoices = RequesterChoices{}
	automatic.Targets = []Target{{Quality: ""}, {Quality: Quality2160p}}
	if ok, err := svc.plannedPresence(ctx, automatic, nil); err != nil || ok {
		t.Fatalf("UHD alone satisfied automatic standard sibling: %t %v", ok, err)
	}
	automatic.Targets = automatic.Targets[:1]
	if ok, err := svc.plannedPresence(ctx, automatic, nil); err != nil || !ok {
		t.Fatalf("unconstrained standalone delivery: %t %v", ok, err)
	}
	automatic.Targets[0].OperationKey = "before-upgrade"
	if ok, err := svc.plannedPresence(ctx, automatic, nil); err != nil || ok {
		t.Fatalf("UHD alone satisfied a planned Standard order: %t %v", ok, err)
	}
	seed(`UPDATE media_files SET resolution='1080p' WHERE id=1`)
	check(nil, true)
	req.RequesterChoices.Intent = nil
	check(&v1.FulfillmentAttributes{Height: 2160, AudioLanguage: "fr"}, false)
	check(&v1.FulfillmentAttributes{Edition: "Extended"}, false)

	seed(`INSERT INTO media_items(content_id,type,title,tmdb_id) VALUES ('series','series','Show','234');
 INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ('series',1);
 INSERT INTO episodes(content_id,series_id,season_number,episode_number,air_date) VALUES
 ('s1e1','series',1,1,'2020-01-01'),('s1e2','series',1,2,'2020-01-02'),
 ('s1e3','series',1,3,'2020-01-03'),('s1e4','series',1,4,'2999-01-04'),('special','series',0,1,'2020-01-01');
 INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES ('s1e1',1),('s1e3',1),('s1e4',1),('special',1);
 INSERT INTO media_files(id,media_folder_id,file_path,episode_id,resolution,multi_episode_start,multi_episode_end) VALUES
 (5,1,'spanning','s1e1','2160p',1,2),(6,1,'episode3','s1e3','1080p',NULL,NULL),
 (7,1,'early','s1e4','2160p',NULL,NULL),(8,1,'special','special','1080p',NULL,NULL)`)
	req = Request{MediaType: MediaTypeSeries, TMDBID: 234, Seasons: []int{1}}
	check(nil, true)
	uhd := &v1.FulfillmentAttributes{Height: 2160}
	check(uhd, false)
	checkMixedSeries(t, svc, seed)
	check(uhd, true)
	req.Seasons = []int{0, 1}
	check(uhd, false)
	check(nil, true)
	req.Seasons = nil
	check(uhd, true)

	// A one-click request before the premiere has no season numbers.
	// Neither a special nor an early file proves a regular episode aired.
	req.AutomaticSeasons = true
	seed(`UPDATE episodes SET air_date='2999-01-01' WHERE season_number=1`)
	check(&v1.FulfillmentAttributes{Height: 1080}, false)
	check(uhd, false)
	legacy := req
	legacy.ID, legacy.AutomaticSeasons = "old", false
	present, err = svc.presentRequests(ctx, []*Request{&req, &legacy})
	if err != nil || present[req.ID] || !present[legacy.ID] {
		t.Fatalf("pre-premiere presence: %v, %v", present, err)
	}
	seed(`UPDATE episodes SET air_date='2020-01-01' WHERE season_number=1 AND episode_number<4`)
	check(uhd, true)

	checkBatchPresence(t, repo, svc, uhd)
}

func checkBatchPresence(t *testing.T, repo *Repository, svc *Service, uhd *v1.FulfillmentAttributes) {
	t.Helper()
	ctx, pool := t.Context(), repo.pool
	// One title lookup per media type, then one file query per distinct
	// requirement. Two requests for the same series have different scopes.
	store := newFakeStore()
	svc.store = store
	fc := &fulfillContext{}
	candidates := []*Request{
		{ID: "first", MediaType: MediaTypeSeries, TMDBID: 234, Seasons: []int{1}},
		{ID: "special", MediaType: MediaTypeSeries, TMDBID: 234, Seasons: []int{0}},
		{ID: "film", MediaType: MediaTypeMovie, TMDBID: 123},
	}
	add := func(id, key string, a *v1.FulfillmentAttributes) {
		raw, err := json.Marshal(plannedJob{Job: &v1.FulfillmentJob{Attributes: a}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.CreateTarget(ctx, Target{RequestID: id, OperationKey: key, Dispatch: "accepted", Status: StatusQueued, Job: raw})
		if err != nil {
			t.Fatal(err)
		}
	}
	add("first", "first-4k", uhd)
	add("special", "special-4k", uhd)
	add("film", "english", uhd)
	add("film", "french", &v1.FulfillmentAttributes{Height: 2160, AudioLanguage: "fr"})
	before := pool.Stat().AcquireCount()
	ordinary, err := svc.preparePlannedPresence(ctx, fc, candidates)
	if err != nil || len(ordinary) != 0 {
		t.Fatalf("prepare planned presence: %v %v", ordinary, err)
	}
	for _, candidate := range candidates {
		for _, op := range store.targets[candidate.ID] {
			got, err := svc.cachedPlannedPresence(ctx, fc, *candidate, op, nil)
			want := op.OperationKey == "first-4k" || op.OperationKey == "english"
			if err != nil || got != want {
				t.Fatalf("operation %s: %v, %v", op.OperationKey, got, err)
			}
		}
	}
	if queries := pool.Stat().AcquireCount() - before; queries != 5 {
		t.Fatalf("catalog acquisitions %d, want 5", queries)
	}
}

func checkMixedSeries(t *testing.T, svc *Service, seed func(string)) {
	t.Helper()
	// The catalog has the entire season, but neither copy has all three
	// aired episodes at the requested resolution.
	seed(`UPDATE media_requests SET media_type='series',tmdb_id=234,seasons=ARRAY[1] WHERE id='legacy'`)
	checkMixedDelivery(t, svc, 0)
	seed(`UPDATE media_files SET resolution='2160p' WHERE id=6`)
	checkMixedDelivery(t, svc, 1)
}

func checkMixedMovie(t *testing.T, repo *Repository, svc *Service, seed func(string)) {
	t.Helper()
	ctx := t.Context()
	insertLifecycleRequest(t, repo, "legacy", 1, 123, StatusQueued)
	for _, q := range []Quality{Quality1080p, Quality2160p} {
		status := StatusCompleted
		if q == Quality2160p {
			status = StatusQueued
		}
		if _, err := repo.CreateTarget(ctx, Target{RequestID: "legacy", Quality: q, Status: status, ExternalID: "remote"}); err != nil {
			t.Fatal(err)
		}
	}
	checkMixedDelivery(t, svc, 1)
	seed(`UPDATE media_requests SET status='completed';UPDATE media_request_targets SET status='completed'`)
	checkMixedDelivery(t, svc, 1)
}

func checkMixedDelivery(t *testing.T, svc *Service, want int) {
	t.Helper()
	ctx, admin := t.Context(), Viewer{IsAdmin: true}
	queued, available := 1, 0
	if want == 2 {
		queued, available = 0, 1
	}
	counts, err := svc.CountAdminViews(ctx, admin, true)
	if err != nil || counts.Queued != queued || counts.Available != available {
		t.Fatalf("for %d copies, totals %+v err=%v", want, counts, err)
	}
	for view, n := range map[AdminView]int{AdminViewQueued: queued, AdminViewAvailable: available, AdminViewAll: 1} {
		rows, err := svc.ListAdmin(ctx, admin, ListFilter{View: view})
		if err != nil || len(rows) != n {
			t.Fatalf("%s: %d rows, %v", view, len(rows), err)
		}
		if n == 0 {
			continue
		}
		got := 0
		for _, target := range rows[0].Targets {
			if target.LibraryVerified == nil {
				t.Fatal("missing legacy copy evidence")
			}
			if *target.LibraryVerified {
				got++
			}
		}
		if got != want {
			t.Fatalf("%s: %d copies verified, want %d", view, got, want)
		}
	}
}
