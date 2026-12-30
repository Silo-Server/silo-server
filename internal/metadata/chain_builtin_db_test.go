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

// The chain-less fallback must skip default_enabled=false capabilities.
// Default-enabled providers must also declare support for the requested
// content level.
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

	providers, err := ResolveChainWithChecker(ctx, insertTestFolder(t, pool, "movies"), "movie", chainRepo, nil, nil)
	if err != nil {
		t.Fatalf("resolve chain: %v", err)
	}
	for _, p := range providers {
		if p.Slug() == capID {
			t.Error("default_enabled=false capability leaked into the fallback")
		}
		if p.Slug() == seriesCapID {
			t.Error("series-only capability leaked into the movie fallback")
		}
	}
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
	insertTestCapability(t, f.pool, f.installation, f.capability, `{"default_priority":{"movie":1,"series":1,"episode":1,"ebook":1}}`)
	return f
}

// library adds a library whose list holds the provider, on or off, at each level.
func (f providersOffFixture) library(t *testing.T, enabled bool, levels ...string) int {
	t.Helper()
	id := insertTestFolder(t, f.pool, "movies")
	var entries []ChainEntry
	for _, level := range levels {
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
		{"every entry off", f.library(t, false, "series", "episode", "ebook"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain, err := ResolveChain(ctx, tc.library, "series", NewChainRepository(f.pool), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(providerSlugs(chain), f.capability); got != tc.defaults || (!tc.defaults && len(chain) != 0) {
				t.Errorf("chain = %v, want defaults %t", providerSlugs(chain), tc.defaults)
			}

			// Without providers a book sweep retries this library's books ahead of
			// other libraries', so books keep the defaults.
			books, err := ResolveChain(ctx, tc.library, "ebook", NewChainRepository(f.pool), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(providerSlugs(books), f.capability) {
				t.Errorf("ebook chain = %v, want the defaults", providerSlugs(books))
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
	// Another level's list decides nothing for a movie: it neither rescues the
	// library whose movie level is off nor silences the one without a movie list.
	off, on, unset := f.library(t, false, "movie"), f.library(t, true, "movie"), f.library(t, false, "series")
	if _, err := f.pool.Exec(ctx, `INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, content_level, priority, enabled)
		VALUES ($1, $2, $3, 'series', 0, TRUE)`, off, f.installation, f.capability); err != nil {
		t.Fatal(err)
	}

	// Above every other row, so a claim of this size takes only these.
	const priority = 1_000_000
	due := func(target, id string, priority int) string {
		t.Helper()
		if err := debts.RequestDue(ctx, target, id, priority, RefreshDebtReasonCoreMetadataIncomplete, time.Now().Add(-time.Minute), 0); err != nil {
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

	queue := func(priority int, libraries ...int) string {
		return due(RefreshTargetItem, f.item(t, "movie", libraries...), priority)
	}

	offItem := queue(priority+1, off)
	// A saved match is refreshed by its own library alone.
	matched := queue(priority+1, off, on)
	if _, err := f.pool.Exec(ctx, `UPDATE metadata_refresh_debt SET match_folder_id = $2, match_request_id = gen_random_uuid() WHERE content_id = $1`, matched, off); err != nil {
		t.Fatal(err)
	}
	// An enabled entry of a disabled plugin asks nobody.
	disabled := f
	disabled.installation = insertTestInstallation(t, f.pool, "plugin", false)
	pluginOff := queue(priority+1, disabled.library(t, true, "movie"))
	want := []string{queue(priority, on), queue(priority, unset), queue(priority, off, on)}
	want = append(want, due(RefreshTargetItem, f.item(t, "ebook", off), priority))
	// A viewer's trailer request is settled either way, to end their cooldown.
	trailer := queue(priority, off)
	if _, err := f.pool.Exec(ctx, `UPDATE metadata_refresh_debt SET reason_mask = $2 WHERE content_id = $1`, trailer, RefreshDebtReasonTrailersRequested); err != nil {
		t.Fatal(err)
	}
	// Episode providers alone can complete a season, and those of any library
	// with the series can complete an episode whose own library asks nobody.
	own := f.library(t, false, "series", "season", "episode")
	series := f.item(t, "series", own, f.library(t, false, "season"))
	season, episode := series+"-s1", series+"-e1"
	if _, err := f.pool.Exec(ctx, `
		WITH s AS (INSERT INTO seasons (content_id, series_id, season_number) VALUES ($2, $1, 1)),
		     e AS (INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES ($3, $1, $2, 1, 1, ''))
		SELECT 1`, series, season, episode); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, episode, own); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM metadata_refresh_debt WHERE content_id = ANY($1)`, []string{season, episode})
	})
	want = append(want, trailer, due(RefreshTargetSeason, season, priority), due(RefreshTargetEpisode, episode, priority))
	slices.Sort(want)
	metrics, err := debts.GetMetrics(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(metrics.DueSamples) != 1 || !slices.Contains(want, metrics.DueSamples[0].ContentID) {
		t.Errorf("due sample = %+v, want one the task would claim", metrics.DueSamples)
	}
	if got := claim(len(want)); !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v without %v", got, want, []string{offItem, matched, pluginOff})
	}

	if err := NewChainRepository(f.pool).SetChain(ctx, off, []ChainEntry{
		{PluginInstallationID: f.installation, CapabilityID: f.capability, ContentLevel: "movie", Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	want = []string{offItem, matched}
	slices.Sort(want)
	if got := claim(len(want)); !slices.Equal(got, want) {
		t.Fatalf("claimed %v after switching the provider on, want %v", got, want)
	}
}

// enabledCheckFunc answers a chain read's installation check.
type enabledCheckFunc func()

func (f enabledCheckFunc) IsInstallationEnabled(context.Context, int) (bool, error) {
	f()
	return true, nil
}

// A chain read that began before an admin switched every provider off must not
// put the old chain back: a Complete Refresh would clear a match it can't
// replace.
func TestChainReadDuringInvalidationIsNotCached(t *testing.T) {
	f := newProvidersOffFixture(t)
	library := f.library(t, true, "movie")
	h := newTestHarness()
	h.service.chainRepo = NewChainRepository(f.pool)
	h.service.chainCache = map[string]chainCacheEntry{}
	h.service.chainCacheTTL = time.Hour
	h.service.enabledChecker = enabledCheckFunc(func() {
		if _, err := f.pool.Exec(t.Context(), `UPDATE library_provider_chains SET enabled = false WHERE media_folder_id = $1`, library); err != nil {
			t.Error(err)
		}
		h.service.InvalidateChainCache()
	})
	for _, want := range []int{1, 0} {
		chain, err := h.service.resolveChainCached(t.Context(), library, "movie")
		if err != nil {
			t.Fatal(err)
		}
		if len(chain) != want {
			t.Fatalf("chain has %d providers, want %d", len(chain), want)
		}
	}
}

// Refreshing an item by hand with every provider off finds nothing, which is
// not a failure to count or retry. A provider that ran and found nothing is, at
// any level the refresh asks, or each page view would ask it again.
func TestRefreshWithEveryProviderOffRecordsNoFailure(t *testing.T) {
	f := newProvidersOffFixture(t)
	for _, tc := range []struct {
		name, kind string
		library    int
		recorded   bool
	}{
		{"movie off", "movie", f.library(t, false, "movie"), false},
		{"movie on", "movie", f.library(t, true, "movie"), true},
		{"series off, episodes on", "series", f.library(t, false, "series", "season"), true},
	} {
		h := newTestHarness()
		h.service.chainRepo = NewChainRepository(f.pool)
		h.service.chainCache = map[string]chainCacheEntry{}
		debts := newFakeRefreshDebtRepo()
		h.service.refreshDebtRepo = debts
		h.itemRepo.items["item"] = &models.MediaItem{ContentID: "item", Type: tc.kind, Title: "Item", Status: "matched"}
		err := h.service.RefreshTargetForLibrary(t.Context(), RefreshTargetItem, "item", tc.library)
		if !errors.Is(err, ErrMetadataNotFound) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, ErrMetadataNotFound)
		}
		if recorded := len(debts.debts) > 0; recorded != tc.recorded {
			t.Errorf("%s: failure recorded = %t", tc.name, recorded)
		}
	}
}
