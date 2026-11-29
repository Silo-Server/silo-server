package metadata

import (
	"errors"
	"testing"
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
