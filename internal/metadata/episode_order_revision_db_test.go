package metadata

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A refresh that read the order at revision 1 must not apply it after a save
// moved the order to revision 2: the rows stay, and the save's own refresh
// applies the newer order.
func TestRenumberSkipsASupersededOrderDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, _, _ := insertRenumberTestSeries(t, pool, 660_000_000, "Superseded show")
	seedEpisodeRows(t, f, series, "a1", "a2")
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO series_episode_orders (series_id, provider, order_id, layout, revision) VALUES ($1, 'tvdb', 'dvd', 'seasons', 2)`, series); err != nil {
		t.Fatal(err)
	}
	read := episodeOrderSettings{EpisodeOrderSettings: EpisodeOrderSettings{Provider: "tvdb", Layout: episodeLayoutSeasons}, Revision: 1}
	ctx := withEpisodeStructure(t.Context(), episodeStructure{provider: "tvdb", order: read})
	swapped := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": "a2"}},
		{SeasonNumber: 1, EpisodeNumber: 2, ProviderIDs: map[string]string{"tvdb": "a1"}},
	}

	err := f.service.renumberSeriesEpisodes(ctx, series, []SeasonResult{{SeasonNumber: 1}}, swapped, "tvdb")

	if !errors.Is(err, errEpisodeOrderSuperseded) {
		t.Errorf("renumber = %v, want errEpisodeOrderSuperseded", err)
	}
	if got := tvdbAt(t, f, series, 1); got != "a1" {
		t.Errorf("S01E01 holds %q, want the stored a1", got)
	}
}

// savingDuringEpisodesProvider answers like its languageTextProvider and
// runs save the first time it is asked for episodes: an admin saving the
// series' order while a refresh is fetching.
type savingDuringEpisodesProvider struct {
	*languageTextProvider
	save func()
}

func (p *savingDuringEpisodesProvider) GetEpisodes(ctx context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	if p.save != nil {
		p.save()
		p.save = nil
	}
	return p.languageTextProvider.GetEpisodes(ctx, req)
}

// A refresh of a series in its default order that read the order before a
// save must not write its seasons or episodes by its numbers: the save's own
// refresh renumbers the rows, and this one's writes would land on the wrong
// episodes.
func TestRefreshSkipsWritesAfterAnOrderSaveDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	series, tvdbID, _ := insertRenumberTestSeries(t, pool, 680_000_000, "Saved meanwhile show")
	if err := f.providerIDs.ReplaceByContentID(t.Context(), series, map[string]string{"tvdb": tvdbID}); err != nil {
		t.Fatal(err)
	}
	seedEpisodeRows(t, f, series, "a"+tvdbID, "b"+tvdbID)
	tvdb := &savingDuringEpisodesProvider{languageTextProvider: &languageTextProvider{slug: "tvdb", types: []string{"series"},
		items:   map[string]*MetadataResult{"en": {Title: "Saved meanwhile show", ProviderIDs: map[string]string{"tvdb": tvdbID}}},
		seasons: map[string][]SeasonResult{"en": {{SeasonNumber: 1, Title: "Season One"}}},
		episodes: map[string][]EpisodeResult{"en": {
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Aired A", ProviderIDs: map[string]string{"tvdb": "a" + tvdbID}},
			{SeasonNumber: 1, EpisodeNumber: 2, Title: "Aired B", ProviderIDs: map[string]string{"tvdb": "b" + tvdbID}},
		}},
	}}
	tvdb.save = func() {
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO series_episode_orders (series_id, provider, order_id, layout) VALUES ($1, 'tvdb', 'dvd', 'seasons')`, series); err != nil {
			t.Error(err)
		}
	}

	if _, err := f.service.ProcessWithProviders(t.Context(), ProcessRequest{ContentID: series, Language: "en", Mode: ModeManualRefresh},
		[]Provider{tvdb}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	var seasonTitle string
	if err := pool.QueryRow(t.Context(), `SELECT title FROM seasons WHERE series_id = $1 AND season_number = 1`, series).
		Scan(&seasonTitle); err != nil {
		t.Fatal(err)
	}
	episode, err := f.episodes.GetBySeriesAndNumber(t.Context(), series, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if seasonTitle != "Season 1" || episode.Title != "Stored a"+tvdbID {
		t.Errorf("season title %q, S01E01 title %q; want the stored ones, since the order changed during the refresh", seasonTitle, episode.Title)
	}
}

// A save waits while a refresh holds the episode order writes lock, which
// that refresh takes before its revision check and keeps until its season and
// episode writes are done: a save landing between the two would meet writes
// made by the older order's numbers.
func TestOrderSaveWaitsForARefreshsWritesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	ctx := t.Context()
	series, _, _ := insertRenumberTestSeries(t, pool, 690_000_000, "Writing show")
	settings := EpisodeOrderSettings{Provider: "tvdb", OrderID: "dvd", Layout: episodeLayoutSeasons}
	save := func() error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '200ms'`); err != nil {
				return err
			}
			_, err := storeSeriesOrder(ctx, tx, series, settings, "DVD", nil, 0)
			return err
		})
	}

	release, err := f.service.lockEpisodeOrderWrites(ctx, series)
	if err != nil {
		t.Fatal(err)
	}
	var pgErr *pgconn.PgError
	if err := save(); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		release()
		t.Fatalf("save during the refresh's writes = %v, want a lock timeout", err)
	}
	release()
	if err := save(); err != nil {
		t.Fatalf("save after the refresh's writes = %v", err)
	}
}
