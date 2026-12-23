package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type fakeAdminEpisodeOrders struct {
	saved    metadata.EpisodeOrderSettings
	revision *int64
	err      error
}

func (f *fakeAdminEpisodeOrders) EpisodeOrderState(context.Context, string, bool) (metadata.EpisodeOrderState, error) {
	return metadata.EpisodeOrderState{
		Override: true, Revision: 2, LibraryProvider: "tvdb", OrderName: "DVD Order",
		Settings: metadata.EpisodeOrderSettings{Provider: "tvdb", OrderID: "dvd", Layout: "seasons"},
		Providers: []metadata.EpisodeOrderProviderOrders{
			{Provider: "tvdb", Supported: true, Orders: []metadata.EpisodeOrder{
				{ID: "official", Name: "Aired Order", Kind: "aired", SeasonCount: 10, IsDefault: true},
				{ID: "dvd", Name: "DVD Order", Kind: "dvd", SeasonCount: 10},
			}},
			{Provider: "tmdb", Supported: true, Orders: []metadata.EpisodeOrder{{ID: "default", Name: "Seasons", Kind: "aired", IsDefault: true}}},
		},
	}, f.err
}

func (f *fakeAdminEpisodeOrders) SaveEpisodeOrder(_ context.Context, _ string, settings metadata.EpisodeOrderSettings, revision *int64, _ int) (int64, error) {
	f.saved, f.revision = settings, revision
	return 3, f.err
}

func adminEpisodeOrderFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_episode_order_read", operationID: "getAdminEpisodeOrder", method: "GET", path: Prefix + "/admin/items/item-1/episode-order", headers: bearer(memberToken), status: 200, schema: "#/components/schemas/AdminEpisodeOrder", assertHeaders: []string{"Content-Type", "ETag"}, scenario: "A curator reads a series' episode order with the orders each provider offers."},
		{name: "admin_episode_order_saved", operationID: "setAdminEpisodeOrder", method: "PUT", path: Prefix + "/admin/items/item-1/episode-order", body: `{"provider":"tvdb","order_id":"dvd","file_order":"","layout":"seasons"}`, headers: withIfMatch(bearer(memberToken), episodeOrderTag("item-1", 2)), status: 202, schema: "#/components/schemas/AdminTaskJob", assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, scenario: "Saving stores the order and queues the refresh that renumbers the series."},
	}
}

type fakeAdminCustomSeasons struct{}

func (fakeAdminCustomSeasons) CustomSeasons(context.Context, string, *metadata.EpisodeOrderSettings) (metadata.CustomSeasons, error) {
	return metadata.CustomSeasons{
		Saved: true, Revision: 4, StructureProvider: "tvdb",
		Settings: metadata.EpisodeOrderSettings{Provider: "tvdb", Layout: "custom"},
		Seasons: []metadata.CustomSeasonsSeason{
			{Number: 1, Title: "Arc one", ProviderTitle: "Season 1", Episodes: []metadata.CustomSeasonsEpisode{
				{Key: "tvdb:85173", Title: "Children of the Gods", ProviderSeason: 1, ProviderEpisode: 1, File: "Stargate SG-1 - S01E01.mkv"},
			}},
			{Number: 0, ProviderTitle: "Specials", Episodes: []metadata.CustomSeasonsEpisode{}},
		},
		FileCount: 2, MatchedFiles: 1, UnmatchedFiles: []string{"Stargate SG-1 - S01E02.mkv"},
		FileOrderFits: []metadata.EpisodeOrderFileFit{{FileOrder: "", MatchedFiles: 1, TitledFiles: 1, TitleMatches: 1}},
	}, nil
}

func (fakeAdminCustomSeasons) UploadCustomSeasonPoster(context.Context, string, []byte) (metadata.CustomSeasonPoster, error) {
	panic("unused")
}

func (fakeAdminCustomSeasons) SaveCustomSeasons(context.Context, string, metadata.CustomSeasonsSave, *int64, int) (int64, error) {
	return 5, nil
}

func adminCustomSeasonsFixtureCases() []fixtureCase {
	return []fixtureCase{
		{name: "admin_custom_seasons_read", operationID: "getAdminCustomSeasons", method: "GET", path: Prefix + "/admin/items/item-1/custom-seasons", headers: bearer(memberToken), status: 200, schema: "#/components/schemas/AdminCustomSeasons", assertHeaders: []string{"Content-Type", "ETag"}, scenario: "A curator reads the arranged seasons with each episode's key and file."},
		{name: "admin_custom_seasons_saved", operationID: "setAdminCustomSeasons", method: "PUT", path: Prefix + "/admin/items/item-1/custom-seasons", body: `{"provider":"tvdb","order_id":"","file_order":"","seasons":[{"number":1,"title":"Arc one","overview":"","episodes":["tvdb:85173"]},{"number":0,"title":"","overview":"","episodes":[]}]}`, headers: withIfMatch(bearer(memberToken), episodeOrderTag("item-1", 2)), status: 202, schema: "#/components/schemas/AdminTaskJob", assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, scenario: "Saving stores the arrangement and queues the refresh that renumbers the series."},
	}
}

func withIfMatch(headers map[string]string, tag EntityTag) map[string]string {
	out := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		out[k] = v
	}
	out["If-Match"] = tag.String()
	return out
}
