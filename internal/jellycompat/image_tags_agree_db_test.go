package jellycompat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// searchStub answers every search with a fixed page of list rows, so the
// Search Hints route runs over the same rows the lists show without a search
// index.
type searchStub struct {
	ContentService
	items []upstreamListItem
}

func (s searchStub) SearchItems(context.Context, *Session, SearchItemsOptions) (*upstreamBrowseResponse, error) {
	return &upstreamBrowseResponse{Total: len(s.items), Items: s.items}, nil
}

// imageTagFixture is the parity fixture plus what the tag checks add: a season
// per series, episodes linked to it, and a way to give every artwork row a
// legacy or a revisioned path.
type imageTagFixture struct {
	*latestParityFixture
	seasons []string
}

func newImageTagFixture(t *testing.T) *imageTagFixture {
	t.Helper()
	f := &imageTagFixture{latestParityFixture: newLatestParityFixture(t, 2, 2, 2)}
	f.handler.nextUpRepo = catalog.NewNextUpRepository(f.pool, pgstore.NewPostgresProvider(f.pool))
	for _, seriesID := range f.series {
		seasonID := seriesID + "-s1"
		f.seasons = append(f.seasons, seasonID)
		// The season reader scans every text column without a default, so each is set.
		f.exec(t, `INSERT INTO seasons (content_id, series_id, season_number, title, overview, poster_path, poster_source_path, poster_thumbhash,
				metadata_s3_path, metadata_etag, metadata_source, backdrop_path, backdrop_source_path, backdrop_thumbhash,
				original_title, tagline, imdb_id, tmdb_id, tvdb_id)
			VALUES ($1, $2, 1, 'Season 1', '', '', '', '', '', '', '', '', '', '', '', '', '', '', '')`, seasonID, seriesID)
		f.exec(t, `UPDATE episodes SET season_id = $1 WHERE series_id = $2`, seasonID, seriesID)
	}
	// The episode detail reads each file's size into a plain int64, and the
	// parity fixture leaves it NULL on its episode files.
	f.exec(t, `UPDATE media_files SET file_size = 1 WHERE content_id = ANY($1) AND file_size IS NULL`, f.series)
	pool, series := f.pool, f.series
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM seasons WHERE series_id = ANY($1)`, series)
	})
	return f
}

// setArtwork gives every movie, series, season and episode a stored image path
// of the requested shape: revision "" is the legacy name, any other text a
// content-addressed one. The first series has a thumb, the second has none.
func (f *imageTagFixture) setArtwork(t *testing.T, revision string) {
	t.Helper()
	name := func(dir, typ string) string {
		file := "original.webp"
		if revision != "" {
			file = "original." + revision + ".webp"
		}
		return fmt.Sprintf("local/%s/%s/%s", dir, typ, file)
	}
	for _, id := range f.movies {
		f.exec(t, `UPDATE media_items SET poster_path = $2, backdrop_path = $3 WHERE content_id = $1`,
			id, name(id, "poster"), name(id, "backdrop"))
	}
	for i, id := range f.series {
		thumb := ""
		if i == 0 {
			thumb = name(id, "thumb")
		}
		f.exec(t, `UPDATE media_items SET poster_path = $2, backdrop_path = $3, logo_path = $4, thumb_path = $5 WHERE content_id = $1`,
			id, name(id, "poster"), name(id, "backdrop"), name(id, "logo"), thumb)
	}
	for _, id := range f.seasons {
		f.exec(t, `UPDATE seasons SET poster_path = $2 WHERE content_id = $1`, id, name(id, "poster"))
	}
	for _, seriesID := range f.series {
		for e := 1; e <= 2; e++ {
			epID := fmt.Sprintf("%s-e%d", seriesID, e)
			f.exec(t, `UPDATE episodes SET still_path = $2 WHERE content_id = $1`, epID, name(epID, "still"))
		}
	}
}

// bumpUpdatedAt moves updated_at on every row the tags once read it from.
func (f *imageTagFixture) bumpUpdatedAt(t *testing.T) {
	t.Helper()
	f.exec(t, `UPDATE media_items SET updated_at = updated_at + interval '1 hour' WHERE content_id = ANY($1)`, append(append([]string{}, f.movies...), f.series...))
	f.exec(t, `UPDATE seasons SET updated_at = updated_at + interval '1 hour' WHERE series_id = ANY($1)`, f.series)
	f.exec(t, `UPDATE episodes SET updated_at = updated_at + interval '1 hour' WHERE series_id = ANY($1)`, f.series)
}

// call runs one handler as the fixture's viewer, with the route's URL
// parameters, and returns the body of a 200 answer. Any other answer is an
// error and gives an empty body, so one run reports every failing request.
func (f *imageTagFixture) call(t *testing.T, serve http.HandlerFunc, target string, params map[string]string) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	routeCtx := chi.NewRouteContext()
	for key, value := range params {
		routeCtx.URLParams.Add(key, value)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx)
	ctx = context.WithValue(ctx, compatSessionKey, f.session)
	rec := httptest.NewRecorder()
	serve(rec, req.WithContext(ctx))
	if rec.Code != http.StatusOK {
		t.Errorf("GET %s: status %d: %s", target, rec.Code, rec.Body.String())
		return nil
	}
	return rec.Body.Bytes()
}

func decodeItems(t *testing.T, body []byte) map[string]baseItemDTO {
	t.Helper()
	var result queryResultDTO
	if body == nil {
		return nil
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode items: %v: %s", err, body)
	}
	return itemsByID(result.Items)
}

func itemsByID(items []baseItemDTO) map[string]baseItemDTO {
	out := make(map[string]baseItemDTO, len(items))
	for _, item := range items {
		out[item.ID] = item
	}
	return out
}

func decodeItem(t *testing.T, body []byte) baseItemDTO {
	t.Helper()
	var item baseItemDTO
	if body == nil {
		return item
	}
	if err := json.Unmarshal(body, &item); err != nil {
		t.Fatalf("decode item: %v: %s", err, body)
	}
	return item
}

func pickItem(t *testing.T, label string, items map[string]baseItemDTO, id string) baseItemDTO {
	t.Helper()
	item, ok := items[id]
	if !ok {
		t.Errorf("%s: item %s is not in the response (has %d items)", label, id, len(items))
	}
	return item
}

func firstTag(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	return tags[0]
}

// collect reads every response that carries tags for the fixture's items and
// returns the tags by name, as "<item>.<response>.<image>".
func (f *imageTagFixture) collect(t *testing.T) map[string]string {
	t.Helper()
	h := f.handler
	codec := h.codec
	tags := map[string]string{}
	item := func(id string) string { return codec.EncodeStringID(EncodedIDItem, id) }
	movieID, series0, series1 := item(f.movies[0]), item(f.series[0]), item(f.series[1])
	movieLib := codec.EncodeIntID(EncodedIDLibrary, int64(f.movieLib))
	tvLib := codec.EncodeIntID(EncodedIDLibrary, int64(f.tvLib))

	// The movie, in a list, in its detail, in Search Hints and in Latest.
	movieList := decodeItems(t, f.call(t, h.HandleItems, "/Users/u/Items?"+url.Values{"ParentId": {movieLib}, "IncludeItemTypes": {"Movie"}, "Limit": {"50"}}.Encode(), nil))
	movie := pickItem(t, "movie list", movieList, movieID)
	tags["movie.list.primary"], tags["movie.list.backdrop"] = movie.ImageTags["Primary"], firstTag(movie.BackdropImageTags)
	movie = decodeItem(t, f.call(t, h.HandleItem, "/Items/"+movieID, map[string]string{"id": movieID}))
	tags["movie.detail.primary"], tags["movie.detail.backdrop"] = movie.ImageTags["Primary"], firstTag(movie.BackdropImageTags)
	browsed, err := h.content.BrowseItems(context.Background(), f.session, buildLatestBrowseParams(parseItemsQuery(f.latestRequest(latestInfuseFields, f.movieLib, nil), codec)))
	if err != nil || len(browsed.Items) == 0 {
		t.Fatalf("browse movies for Search Hints: %d items, %v", len(browsed.Items), err)
	}
	hintsHandler := *h
	hintsHandler.content = searchStub{ContentService: h.content, items: browsed.Items}
	var hints searchHintResultDTO
	if err := json.Unmarshal(f.call(t, hintsHandler.HandleSearchHints, "/Search/Hints?SearchTerm=movie", nil), &hints); err != nil {
		t.Fatalf("decode hints: %v", err)
	}
	for _, hint := range hints.SearchHints {
		if hint.ItemID == movieID {
			tags["movie.hints.primary"], tags["movie.hints.backdrop"] = hint.PrimaryImageTag, hint.BackdropImageTag
		}
	}
	latestBody, _, _ := f.serveLatest(t, f.latestRequest(latestInfuseFields, f.movieLib, nil))
	var latest []baseItemDTO
	if err := json.Unmarshal(latestBody, &latest); err != nil {
		t.Fatalf("decode latest: %v", err)
	}
	movie = pickItem(t, "latest", itemsByID(latest), movieID)
	tags["movie.latest.primary"], tags["movie.latest.backdrop"] = movie.ImageTags["Primary"], firstTag(movie.BackdropImageTags)

	// The series, which the episodes name as their parent.
	seriesList := decodeItems(t, f.call(t, h.HandleItems, "/Users/u/Items?"+url.Values{"ParentId": {tvLib}, "IncludeItemTypes": {"Series"}, "Limit": {"50"}}.Encode(), nil))
	for name, id := range map[string]string{"series0": series0, "series1": series1} {
		series := pickItem(t, "series list", seriesList, id)
		tags[name+".primary"], tags[name+".backdrop"] = series.ImageTags["Primary"], firstTag(series.BackdropImageTags)
		tags[name+".logo"], tags[name+".thumb"] = series.ImageTags["Logo"], series.ImageTags["Thumb"]
	}

	// An episode of each series, in the episode list and in its detail; the
	// first series' also in Next Up.
	addEpisode := func(name string, ep baseItemDTO) {
		tags[name+".primary"] = ep.ImageTags["Primary"]
		tags[name+".seriesPrimary"] = ep.SeriesPrimaryImageTag
		tags[name+".parentBackdrop"] = firstTag(ep.ParentBackdropImageTags)
		tags[name+".parentLogo"] = ep.ParentLogoImageTag
		tags[name+".parentThumb"] = ep.ParentThumbImageTag
	}
	for i, seriesRoute := range []string{series0, series1} {
		epID := item(f.series[i] + "-e2")
		episodes := decodeItems(t, f.call(t, h.HandleEpisodes, "/Shows/"+seriesRoute+"/Episodes", map[string]string{"id": seriesRoute}))
		addEpisode(fmt.Sprintf("episode%d.list", i), pickItem(t, "episode list", episodes, epID))
		addEpisode(fmt.Sprintf("episode%d.detail", i), decodeItem(t, f.call(t, h.HandleItem, "/Items/"+epID, map[string]string{"id": epID})))
	}
	nextUp := decodeItems(t, f.call(t, h.HandleNextUp, "/Shows/NextUp?"+url.Values{"SeriesId": {series0}}.Encode(), nil))
	addEpisode("episode0.nextUp", pickItem(t, "Next Up (the watched first episode makes the second the next one)", nextUp, item(f.series[0]+"-e2")))

	// The season, in the season list and in its detail.
	seasonRoute := codec.EncodeStringID(EncodedIDSeason, f.seasons[0])
	seasons := decodeItems(t, f.call(t, h.HandleSeasons, "/Shows/"+series0+"/Seasons", map[string]string{"id": series0}))
	tags["season.list.primary"] = pickItem(t, "season list", seasons, seasonRoute).ImageTags["Primary"]
	tags["season.detail.primary"] = decodeItem(t, f.call(t, h.HandleItem, "/Items/"+seasonRoute, map[string]string{"id": seasonRoute})).ImageTags["Primary"]
	return tags
}

// TestItemImageTagsAgreeAcrossResponsesDB: one image has one tag in every
// response that offers it, and the tag changes with the stored path only, for a
// legacy path and for a revisioned one.
func TestItemImageTagsAgreeAcrossResponsesDB(t *testing.T) {
	f := newImageTagFixture(t)
	for _, tc := range []struct{ name, revision string }{
		{"legacy path", ""},
		{"revisioned path", strings.Repeat("a", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.setArtwork(t, tc.revision)
			tags := f.collect(t)

			same := func(keys ...string) {
				t.Helper()
				want := tags[keys[0]]
				if want == "" {
					t.Errorf("%s has no tag", keys[0])
				}
				for _, key := range keys[1:] {
					if tags[key] != want {
						t.Errorf("%s = %q, want %q (the tag of %s)", key, tags[key], want, keys[0])
					}
				}
			}
			same("movie.list.primary", "movie.detail.primary", "movie.hints.primary", "movie.latest.primary")
			same("movie.list.backdrop", "movie.detail.backdrop", "movie.hints.backdrop", "movie.latest.backdrop")
			same("episode0.list.primary", "episode0.detail.primary", "episode0.nextUp.primary")
			same("season.list.primary", "season.detail.primary")
			for _, response := range []string{"list", "detail", "nextUp"} {
				e := "episode0." + response
				same("series0.primary", e+".seriesPrimary")
				same("series0.backdrop", e+".parentBackdrop")
				same("series0.logo", e+".parentLogo")
				same("series0.thumb", e+".parentThumb")
			}
			for _, response := range []string{"list", "detail"} {
				e := "episode1." + response
				same("series1.primary", e+".seriesPrimary")
				same("series1.backdrop", e+".parentBackdrop")
				same("series1.logo", e+".parentLogo")
				// No thumb of its own: the series' Thumb is its backdrop, so the
				// parent thumb is a Thumb tag over the backdrop path.
				if tags[e+".parentThumb"] == "" || tags[e+".parentThumb"] == tags[e+".parentBackdrop"] {
					t.Errorf("%s.parentThumb = %q, want a tag of its own, not the backdrop tag %q", e, tags[e+".parentThumb"], tags[e+".parentBackdrop"])
				}
			}
			if tags["series1.thumb"] != "" {
				t.Errorf("series1 has no thumb but offers the Thumb tag %q", tags["series1.thumb"])
			}

			f.bumpUpdatedAt(t)
			after := f.collect(t)
			for key, want := range tags {
				if after[key] != want {
					t.Errorf("%s changed from %q to %q when only updated_at moved", key, want, after[key])
				}
			}

			// A new path changes that image's tags and no other's.
			f.exec(t, `UPDATE media_items SET poster_path = $2 WHERE content_id = $1`, f.movies[0], "local/"+f.movies[0]+"/poster/original.replaced.webp")
			f.exec(t, `UPDATE media_items SET backdrop_path = $2 WHERE content_id = $1`, f.series[1], "local/"+f.series[1]+"/backdrop/original.replaced.webp")
			replaced := f.collect(t)
			for _, key := range []string{"movie.list.primary", "movie.detail.primary", "movie.hints.primary", "movie.latest.primary"} {
				if replaced[key] == tags[key] {
					t.Errorf("%s kept tag %q after its poster path changed", key, tags[key])
				}
			}
			for _, key := range []string{"episode1.list.parentThumb", "episode1.detail.parentThumb", "episode1.list.parentBackdrop", "series1.backdrop"} {
				if replaced[key] == tags[key] {
					t.Errorf("%s kept tag %q after the series' backdrop path changed", key, tags[key])
				}
			}
			for key, want := range tags {
				changed := strings.HasPrefix(key, "movie.") && strings.HasSuffix(key, ".primary") ||
					strings.Contains(key, "series1.backdrop") || strings.HasPrefix(key, "episode1.") && (strings.HasSuffix(key, "parentThumb") || strings.HasSuffix(key, "parentBackdrop"))
				if !changed && replaced[key] != want {
					t.Errorf("%s changed from %q to %q though its image did not", key, want, replaced[key])
				}
			}
		})
	}
}

// Under a quality ceiling a season's ChildCount and UnplayedItemCount cover
// the episodes the season lists, in the season list and in its detail, and a
// season with nothing within the ceiling is not listed. An episode whose file is
// missing is not above the ceiling: it stays listed and counted.
func TestSeasonCountsFollowTheQualityCeilingDB(t *testing.T) {
	f := newImageTagFixture(t)
	codec := f.handler.codec
	// The first series has its first episode watched and gets a 4K second
	// one; the second series is 4K only.
	f.exec(t, `UPDATE media_files SET resolution = '1080p' WHERE episode_id = $1`, f.series[0]+"-e1")
	f.exec(t, `UPDATE media_files SET resolution = '2160p' WHERE episode_id = ANY($1)`, []string{f.series[0] + "-e2", f.series[1] + "-e1", f.series[1] + "-e2"})

	for _, tc := range []struct {
		ceiling string
		missing bool // the second series' first file has gone
		want    [2]string
	}{
		{"", false, [2]string{"2 episodes, 1 unplayed", "2 episodes, 2 unplayed"}},
		{"1080p", false, [2]string{"1 episodes, 0 unplayed", "not listed"}},
		{"1080p", true, [2]string{"1 episodes, 0 unplayed", "1 episodes, 1 unplayed"}},
	} {
		f.restrict = func(filter *catalog.AccessFilter) { filter.MaxPlaybackQuality = tc.ceiling }
		if tc.missing {
			f.exec(t, `UPDATE media_files SET missing_since = now() WHERE episode_id = $1`, f.series[1]+"-e1")
		}
		for i, seriesID := range f.series {
			route, seasonID := codec.EncodeStringID(EncodedIDItem, seriesID), codec.EncodeStringID(EncodedIDSeason, f.seasons[i])
			seasons := decodeItems(t, f.call(t, f.handler.HandleSeasons, "/Shows/"+route+"/Seasons", map[string]string{"id": route}))
			got := "not listed"
			if season, ok := seasons[seasonID]; ok {
				got = fmt.Sprintf("%d episodes, %d unplayed", season.ChildCount, season.UserData.UnplayedItemCount)
				listed := decodeItems(t, f.call(t, f.handler.HandleEpisodes, "/Shows/"+route+"/Episodes?SeasonId="+seasonID, map[string]string{"id": route}))
				detail := decodeItem(t, f.call(t, f.handler.HandleItem, "/Items/"+seasonID, map[string]string{"id": seasonID}))
				if len(listed) != season.ChildCount || detail.ChildCount != season.ChildCount {
					t.Errorf("ceiling %q, series %d: ChildCount = %d, detail %d, episodes listed %d", tc.ceiling, i, season.ChildCount, detail.ChildCount, len(listed))
				}
			}
			if got != tc.want[i] {
				t.Errorf("ceiling %q, series %d: season = %s, want %s", tc.ceiling, i, got, tc.want[i])
			}
		}
	}
}
