package metadata

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

func chainBuiltinTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func insertTestInstallation(t *testing.T, pool *pgxpool.Pool, kind string, enabled bool) int {
	t.Helper()
	var id int
	pluginID := fmt.Sprintf("test.chain-%s-%d", kind, time.Now().UnixNano())
	err := pool.QueryRow(context.Background(),
		`INSERT INTO plugin_installations (plugin_id, version, install_path, enabled, update_policy, kind)
		 VALUES ($1, '0', '/nonexistent/test-chain-builtin', $2, 'manual', $3)
		 RETURNING id`, pluginID, enabled, kind).Scan(&id)
	if err != nil {
		t.Fatalf("seed %s installation: %v", kind, err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = $1`, id)
	})
	return id
}

func insertTestCapability(t *testing.T, pool *pgxpool.Pool, installationID int, capabilityID, metadataJSON string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata)
		 VALUES ($1, 'metadata_provider.v1', $2, $3::jsonb)`,
		installationID, capabilityID, metadataJSON)
	if err != nil {
		t.Fatalf("seed capability %s: %v", capabilityID, err)
	}
}

func insertTestFolder(t *testing.T, pool *pgxpool.Pool, folderType string) int {
	t.Helper()
	var id int
	err := pool.QueryRow(context.Background(),
		`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`,
		folderType, fmt.Sprintf("chain-builtin-test-%d", time.Now().UnixNano())).Scan(&id)
	if err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id)
	})
	return id
}

// The chain-less fallback must skip default_enabled=false capabilities: a
// chain-less library, and a library whose only chain row is the disabled
// seeded NFO entry, must not activate the provider. Default-enabled providers
// must also declare support for the requested content level.
func TestChainlessFallback_SkipsDefaultDisabledCapability(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()

	capID := fmt.Sprintf("test-fallback-%d", time.Now().UnixNano())
	RegisterBuiltinProvider(capID, func() Provider { return &builtinStubProvider{slug: capID} })

	installationID := insertTestInstallation(t, pool, "builtin", true)
	insertTestCapability(t, pool, installationID, capID,
		`{"display_name":"Test Fallback","default_priority":{"movie":1},"default_enabled":false}`)
	seriesCapID := capID + "-series"
	RegisterBuiltinProvider(seriesCapID, func() Provider { return &builtinStubProvider{slug: seriesCapID} })
	insertTestCapability(t, pool, installationID, seriesCapID,
		`{"display_name":"Test Series","default_priority":{"series":1},"default_enabled":true}`)
	chainRepo := NewChainRepository(pool)

	assertNotResolved := func(folderID int, scenario string) {
		t.Helper()
		providers, err := ResolveChainWithChecker(ctx, folderID, "movie", chainRepo, nil, nil)
		if err != nil {
			t.Fatalf("%s: resolve chain: %v", scenario, err)
		}
		for _, p := range providers {
			if p.Slug() == capID {
				t.Errorf("%s: default_enabled=false capability leaked into the fallback", scenario)
			}
			if p.Slug() == seriesCapID {
				t.Errorf("%s: series-only capability leaked into the movie fallback", scenario)
			}
		}
	}

	// Chain-less library.
	assertNotResolved(insertTestFolder(t, pool, "movies"), "chain-less library")

	// Library whose only row is the disabled seeded entry (all-disabled chain).
	folderID := insertTestFolder(t, pool, "movies")
	if err := chainRepo.SetChain(ctx, folderID, []ChainEntry{
		{PluginInstallationID: installationID, CapabilityID: capID, ContentLevel: "movie", Priority: 0, Enabled: false},
	}); err != nil {
		t.Fatalf("set chain: %v", err)
	}
	assertNotResolved(folderID, "all-disabled chain")
}

type stubMetadataResolver struct{}

func (stubMetadataResolver) MetadataProviderClient(context.Context, int, string) (pluginMetadataClient, error) {
	return nil, fmt.Errorf("stub resolver: no client")
}

// providersOffFixture is a default-enabled provider and a way to add items held
// by libraries that differ only in their provider list (#5461).
type providersOffFixture struct {
	pool         *pgxpool.Pool
	installation int
	capability   string
}

func newProvidersOffFixture(t *testing.T) providersOffFixture {
	t.Helper()
	f := providersOffFixture{pool: chainBuiltinTestPool(t), capability: fmt.Sprintf("test-off-%d", time.Now().UnixNano())}
	RegisterBuiltinProvider(f.capability, func() Provider { return &builtinStubProvider{slug: f.capability} })
	f.installation = insertTestInstallation(t, f.pool, "builtin", true)
	insertTestCapability(t, f.pool, f.installation, f.capability, `{"default_priority":{"movie":1,"series":1,"episode":1}}`)
	return f
}

// library adds a library whose list holds the provider, on or off, at each level.
func (f providersOffFixture) library(t *testing.T, enabled bool, levels ...string) int {
	t.Helper()
	entries := make(map[string]bool, len(levels))
	for _, level := range levels {
		entries[level] = enabled
	}
	return f.libraryWith(t, entries)
}

func (f providersOffFixture) libraryWith(t *testing.T, levels map[string]bool) int {
	t.Helper()
	id := insertTestFolder(t, f.pool, "movies")
	var entries []ChainEntry
	for level, enabled := range levels {
		entries = append(entries, ChainEntry{PluginInstallationID: f.installation, CapabilityID: f.capability, ContentLevel: level, Enabled: enabled})
	}
	if err := NewChainRepository(f.pool).SetChain(t.Context(), id, entries); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f providersOffFixture) item(t *testing.T, kind string, libraries ...int) string {
	t.Helper()
	id := fmt.Sprintf("providers-off-%d", time.Now().UnixNano())
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO media_items (content_id, type, title, status) VALUES ($1, $2, $1, 'matched')`, id, kind); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE content_id = $1`, id)
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id)
	})
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, id, libraries); err != nil {
		t.Fatal(err)
	}
	return id
}

// Switching off every provider of a library asks nobody. Only a library with no
// list uses the default providers. The chain, a season request and an admin's
// series match each work the rule out on their own and must agree.
func TestEveryProviderOffResolvesToNone(t *testing.T) {
	f := newProvidersOffFixture(t)
	ctx := t.Context()
	selected := f.library(t, true, "series")
	for _, tc := range []struct {
		name     string
		library  int
		defaults bool
	}{
		{"no list", f.library(t, false), true},
		{"every entry off", f.library(t, false, "series", "episode"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, err := ResolveChain(ctx, tc.library, "series", NewChainRepository(f.pool), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(providerSlugs(chain), f.capability); got != tc.defaults || (!tc.defaults && len(chain) != 0) {
				t.Errorf("chain = %v, want defaults %t", providerSlugs(chain), tc.defaults)
			}

			order, err := catalog.ReadSeasonRequestOrder(ctx, f.pool, f.item(t, "series", tc.library))
			if err != nil {
				t.Fatal(err)
			}
			if order.UsesFallback != tc.defaults {
				t.Errorf("season request uses defaults = %t, want %t", order.UsesFallback, tc.defaults)
			}

			tx, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			// The provider belongs to the selected library alone unless the other
			// library uses it as a default.
			exclusive, err := SeriesProviderExclusiveTx(ctx, tx, f.item(t, "series", selected, tc.library), selected, f.capability, nil)
			if err != nil {
				t.Fatal(err)
			}
			if exclusive == tc.defaults {
				t.Errorf("provider exclusive to the selected library = %t, want %t", exclusive, !tc.defaults)
			}
		})
	}
}

// A refresh with nobody to ask is not claimed, and is due again as soon as a
// provider is switched on.
func TestClaimDueSkipsItemsWithEveryProviderOff(t *testing.T) {
	f := newProvidersOffFixture(t)
	ctx := t.Context()
	debts := NewRefreshDebtRepository(f.pool)
	off, on, unset := f.library(t, false, "movie"), f.library(t, true, "movie"), f.library(t, false)

	// Above every other row, so a claim of this size takes only these.
	const priority = 1_000_000
	queue := func(priority int, libraries ...int) string {
		id := f.item(t, "movie", libraries...)
		if err := debts.RequestDue(ctx, RefreshTargetItem, id, priority, RefreshDebtReasonCoreMetadataIncomplete, time.Now().Add(-time.Minute), 0); err != nil {
			t.Fatal(err)
		}
		return id
	}
	claim := func(limit int) []string {
		claimed, err := debts.ClaimDue(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(claimed))
		for i, debt := range claimed {
			ids[i] = debt.ContentID
		}
		slices.Sort(ids)
		return ids
	}

	offItem := queue(priority+1, off)
	// Another level's entries say nothing about this one: movie entries switched
	// off leave a series on the defaults, and a series provider can't answer for
	// a movie.
	movieOff := queue(priority+1, f.libraryWith(t, map[string]bool{"movie": false, "series": true}))
	seriesUnset := f.item(t, "series", off)
	// A saved match is refreshed by its own library alone.
	matched := queue(priority+1, off, on)
	if _, err := f.pool.Exec(ctx, `UPDATE metadata_refresh_debt SET match_folder_id = $2, match_request_id = gen_random_uuid() WHERE content_id = $1`, matched, off); err != nil {
		t.Fatal(err)
	}
	if err := debts.RequestDue(ctx, RefreshTargetItem, seriesUnset, priority, RefreshDebtReasonCoreMetadataIncomplete, time.Now().Add(-time.Minute), 0); err != nil {
		t.Fatal(err)
	}
	// An enabled entry of a disabled plugin asks nobody.
	pluginOff := f
	pluginOff.installation = insertTestInstallation(t, f.pool, "plugin", false)
	pluginDisabled := queue(priority+1, pluginOff.library(t, true, "movie"))
	request := func(target, id string, reason int64) string {
		t.Helper()
		if err := debts.RequestDue(ctx, target, id, priority, reason, time.Now().Add(-time.Minute), 0); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// A series refresh asks the season and episode providers too.
	seasonsOnly := request(RefreshTargetItem, f.item(t, "series", f.libraryWith(t, map[string]bool{"series": false, "season": true, "episode": false})),
		RefreshDebtReasonCoreMetadataIncomplete)
	// An episode whose own library asks nobody still has the series' other one.
	shared := f.item(t, "series", f.library(t, false, "series", "season", "episode"), f.library(t, true, "episode"))
	episode := shared + "-e1"
	if _, err := f.pool.Exec(ctx, `
		WITH s AS (INSERT INTO seasons (content_id, series_id, season_number, title) VALUES ($1 || '-s1', $1, 1, '') RETURNING content_id),
		     e AS (INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title)
		           SELECT $2, $1, content_id, 1, 1, '' FROM s RETURNING content_id)
		INSERT INTO episode_libraries (episode_id, media_folder_id)
		SELECT e.content_id, (SELECT min(media_folder_id) FROM media_item_libraries WHERE content_id = $1) FROM e`, shared, episode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE content_id = $1`, episode)
	})
	request(RefreshTargetEpisode, episode, RefreshDebtReasonEpisodeIncomplete)
	// A viewer's trailer request is settled either way, to free their slot.
	trailers := request(RefreshTargetItem, f.item(t, "movie", off), RefreshDebtReasonTrailersRequested)
	want := []string{queue(priority, on), queue(priority, unset), queue(priority, off, on), seriesUnset, seasonsOnly, episode, trailers}
	slices.Sort(want)
	metrics, err := debts.GetMetrics(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics.DueSamples) != 1 || !slices.Contains(want, metrics.DueSamples[0].ContentID) {
		t.Errorf("due sample = %+v, want one the task would claim", metrics.DueSamples)
	}
	if got := claim(len(want)); !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v without %v", got, want, []string{offItem, movieOff, matched, pluginDisabled})
	}

	if err := NewChainRepository(f.pool).SetChain(ctx, off, []ChainEntry{
		{PluginInstallationID: f.installation, CapabilityID: f.capability, ContentLevel: "movie", Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	want = []string{matched, offItem}
	slices.Sort(want)
	if got := claim(2); !slices.Equal(got, want) {
		t.Fatalf("claimed %v after switching the provider on, want %v", got, want)
	}
}

// Refreshing an item by hand with every provider off finds nothing, which is
// not a failure to count or retry. A provider that ran and found nothing is,
// also one that a series refresh only asks for seasons.
func TestRefreshWithEveryProviderOffRecordsNoFailure(t *testing.T) {
	f := newProvidersOffFixture(t)
	for _, tc := range []struct {
		kind    string
		levels  map[string]bool
		records bool
	}{
		{"movie", map[string]bool{"movie": false}, false},
		{"movie", map[string]bool{"movie": true}, true},
		{"series", map[string]bool{"series": false, "season": false, "episode": false}, false},
		{"series", map[string]bool{"series": false, "season": true, "episode": false}, true},
	} {
		h := newTestHarness()
		h.service.chainRepo = NewChainRepository(f.pool)
		h.service.chainCache = map[string]chainCacheEntry{}
		debts := newFakeRefreshDebtRepo()
		h.service.refreshDebtRepo = debts
		h.itemRepo.items["title"] = &models.MediaItem{ContentID: "title", Type: tc.kind, Title: "Title", Status: "matched"}
		err := h.service.RefreshTargetForLibrary(t.Context(), RefreshTargetItem, "title", f.libraryWith(t, tc.levels))
		if !errors.Is(err, ErrMetadataNotFound) {
			t.Fatalf("%s %v: err = %v, want %v", tc.kind, tc.levels, err, ErrMetadataNotFound)
		}
		if recorded := len(debts.debts) > 0; recorded != tc.records {
			t.Errorf("%s %v: failure recorded = %t, want %t", tc.kind, tc.levels, recorded, tc.records)
		}
	}
}
