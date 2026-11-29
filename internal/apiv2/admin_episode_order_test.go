package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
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

func (f *fakeAdminEpisodeOrders) PreviewEpisodeOrder(context.Context, string, metadata.EpisodeOrderSettings) (metadata.EpisodeOrderPreview, error) {
	return metadata.EpisodeOrderPreview{
		StructureProvider: "tvdb", EpisodeCount: 22, FileCount: 21, MatchedFiles: 20,
		UnmatchedFiles: []string{"Stargate SG-1 - S01E02.mkv"},
		TitledFiles:    20, TitleMatches: 20,
		Seasons: []metadata.EpisodeOrderPreviewSeason{{Number: 1, Title: "Season 1", EpisodeCount: 22, FileCount: 20}},
		FileOrderFits: []metadata.EpisodeOrderFileFit{
			{FileOrder: "", MatchedFiles: 21, TitledFiles: 21, TitleMatches: 1},
			{FileOrder: "tmdb", MatchedFiles: 18, TitledFiles: 18, TitleMatches: 1},
			{FileOrder: "order", MatchedFiles: 20, TitledFiles: 20, TitleMatches: 20},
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
		{name: "admin_episode_order_previewed", operationID: "previewAdminEpisodeOrder", method: "POST", path: Prefix + "/admin/items/item-1/episode-order/preview", body: `{"provider":"tvdb","order_id":"dvd","file_order":"order","layout":"seasons"}`, headers: bearer(memberToken), status: 200, schema: "#/components/schemas/AdminEpisodeOrderPreview", assertHeaders: []string{"Content-Type"}, scenario: "A preview reports the order's seasons, the files it would not place, and how each file order's titles agree with the episodes."},
		{name: "admin_episode_order_saved", operationID: "setAdminEpisodeOrder", method: "PUT", path: Prefix + "/admin/items/item-1/episode-order", body: `{"provider":"tvdb","order_id":"dvd","file_order":"","layout":"seasons"}`, headers: withIfMatch(bearer(memberToken), episodeOrderTag("item-1", 2)), status: 202, schema: "#/components/schemas/AdminTaskJob", assertHeaders: []string{"Content-Type", "Location", "Retry-After"}, scenario: "Saving stores the order and queues the refresh that renumbers the series."},
	}
}

// A save is guarded by the order's ETag: a stale tag answers 412 with the
// current one and stores nothing; a save without If-Match answers 428.
func TestSetAdminEpisodeOrderPreconditions(t *testing.T) {
	deps := fixtureDeps()
	orders := &fakeAdminEpisodeOrders{}
	deps.AdminEpisodeOrders = orders
	h := newTestHandler(t, deps)
	body := `{"provider":"tmdb","order_id":"","file_order":"tvdb","layout":"absolute"}`
	stale := bearer(memberToken)
	stale["If-Match"] = episodeOrderTag("item-1", 1).String()
	rec := do(t, h, http.MethodPut, Prefix+"/admin/items/item-1/episode-order", body, stale)
	requireProblem(t, rec, TypePreconditionFailed)
	if got := rec.Header().Get("ETag"); got != episodeOrderTag("item-1", 2).String() {
		t.Fatalf("412 ETag = %q, want the current tag", got)
	}
	if orders.saved.Layout != "" {
		t.Fatalf("a stale save stored %+v", orders.saved)
	}
	requireProblem(t, do(t, h, http.MethodPut, Prefix+"/admin/items/item-1/episode-order", body, bearer(memberToken)), TypePreconditionRequired)

	current := bearer(memberToken)
	current["If-Match"] = episodeOrderTag("item-1", 2).String()
	rec = do(t, h, http.MethodPut, Prefix+"/admin/items/item-1/episode-order", body, current)
	if rec.Code != http.StatusAccepted || orders.revision == nil || *orders.revision != 2 || orders.saved.FileOrder != "tvdb" {
		t.Fatalf("current save = %d, service got %+v revision %v", rec.Code, orders.saved, orders.revision)
	}
}

// A save whose refresh cannot run (a series with no indexed files) answers
// the refresh's problem and stores nothing, instead of storing an order that
// no job applies.
func TestSetAdminEpisodeOrderResolvesRefreshBeforeSaving(t *testing.T) {
	deps := fixtureDeps()
	orders := &fakeAdminEpisodeOrders{}
	deps.AdminEpisodeOrders = orders
	items := &fakeAdminItemMetadata{resolveErr: &handlers.APIError{Status: http.StatusConflict, Code: "conflict", Message: adminjob.ErrScopeHasNoFiles.Error()}}
	deps.AdminItemMetadata = items
	h := newTestHandler(t, deps)
	rec := do(t, h, http.MethodPut, Prefix+"/admin/items/item-1/episode-order",
		`{"provider":"tmdb","order_id":"","file_order":"","layout":"seasons"}`, withIfMatch(bearer(memberToken), episodeOrderTag("item-1", 2)))
	requireProblem(t, rec, TypeConflict)
	if orders.saved.Layout != "" || items.queued != 0 {
		t.Fatalf("a save whose refresh cannot run stored %+v and queued %d jobs", orders.saved, items.queued)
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
	return metadata.CustomSeasonPoster{Path: "series/series-1/poster/original.ab12.webp", Source: "upload://sha256:ab12", Thumbhash: "th"}, nil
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
