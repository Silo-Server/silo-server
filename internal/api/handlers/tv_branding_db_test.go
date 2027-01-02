package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvSummaryFixture is a lineup of one channel whose slots play a film in
// each of two libraries, a film over a rating ceiling, and three episodes,
// one of a series in the second library, with the viewer handler that reads
// them through the real catalog.
type tvSummaryFixture struct {
	*tvAdminFixture
	viewer            *TVViewerHandler
	details           *catalog.DetailService
	main, other       int
	channel           string
	start             time.Time
	open, elsewhere   string
	mature            string
	still, plain, far string
}

func newTVSummaryFixture(t *testing.T, pool *pgxpool.Pool) *tvSummaryFixture {
	t.Helper()
	base := newTVAdminFixture(t)
	if pool == nil {
		pool = base.pool
	}
	f := &tvSummaryFixture{tvAdminFixture: base, start: time.Now().UTC().Truncate(time.Hour)}
	items, episodes := catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool)
	f.details = catalog.NewDetailService(items, episodes, catalog.NewSeasonRepository(pool), catalog.NewPersonRepository(pool), scanner.NewFileRepository(pool))
	f.viewer = NewTVViewerHandler(tv.NewProjector(tv.NewRepository(pool)), nil)
	f.viewer.SetCatalog(f.details, episodes)

	f.main, _ = f.library("main", "Drama")
	f.other, _ = f.library("other", "Drama")
	item := func(name, kind string, folder, age int) string {
		id := f.prefix + name
		f.exec(`INSERT INTO media_items (content_id, type, title, year, runtime, content_rating, content_rating_age, genres, overview,
				poster_path, poster_thumbhash, backdrop_path, backdrop_thumbhash, logo_path)
			VALUES ($1, $2, $3, 1995, 112, $4, NULLIF($5, 0), ARRAY['Drama','Crime','Thriller','Mystery','Noir'], $6,
				$7, 'poster-hash', $8, 'backdrop-hash', $9)`,
			id, kind, "Title of "+name, map[bool]string{true: "R"}[age > 0], age, "Overview of "+name+". "+strings.Repeat("More. ", 80),
			"https://img.example/"+name+"/poster.jpg", "https://img.example/"+name+"/backdrop.jpg", "https://img.example/"+name+"/logo.png")
		f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, folder)
		return id
	}
	file := func(folder int, movie, episode string) int {
		var id int
		if err := f.pool.QueryRow(context.Background(), `
			INSERT INTO media_files (content_id, episode_id, media_folder_id, file_path, duration, file_size)
			VALUES (NULLIF($1, ''), NULLIF($2, ''), $3, $4 || nextval(pg_get_serial_sequence('media_files', 'id')), 3600, 1) RETURNING id`,
			movie, episode, folder, "/"+f.prefix).Scan(&id); err != nil {
			t.Fatalf("seed file: %v", err)
		}
		return id
	}
	episode := func(series string, number int, still string) string {
		id := fmt.Sprintf("%s-e%d", series, number)
		f.exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, overview, runtime, still_path, still_thumbhash)
			VALUES ($1, $2, 2, $3, $4, $5, 52, NULLIF($6, ''), NULLIF($7, ''))`,
			id, series, number, fmt.Sprintf("Episode %d", number), "Overview of "+id, still, map[bool]string{true: "still-hash"}[still != ""])
		return id
	}
	f.open, f.elsewhere, f.mature = item("open", "movie", f.main, 0), item("elsewhere", "movie", f.other, 0), item("mature", "movie", f.main, 17)
	near, distant := item("near", "series", f.main, 0), item("distant", "series", f.other, 0)
	f.still = episode(near, 1, "https://img.example/near/e1-still.jpg")
	f.plain, f.far = episode(near, 2, ""), episode(distant, 1, "https://img.example/distant/e1-still.jpg")

	channel, err := f.repo.CreateChannel(context.Background(), tv.Channel{SourceID: tv.ScheduledSourceID, Name: f.prefix + "channel", Enabled: true, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	f.channel = channel.ID
	for i, fileID := range []int{
		file(f.main, f.open, ""), file(f.other, f.elsewhere, ""), file(f.main, f.mature, ""),
		file(f.main, "", f.still), file(f.main, "", f.plain), file(f.other, "", f.far),
	} {
		if _, err := f.repo.CreateProgram(context.Background(), tv.Program{
			ChannelID: f.channel, StartAt: f.start.Add(time.Duration(i) * time.Hour), EndAt: f.start.Add(time.Duration(i+1) * time.Hour),
			Title: "slot", Origin: tv.ProgramOriginScheduled, FileID: &fileID,
		}); err != nil {
			t.Fatalf("create slot: %v", err)
		}
	}
	return f
}

// credit has the catalog credit a new person on item.
func (f *tvSummaryFixture) credit(item string, kind models.PersonKind, name, character string, order int) {
	f.t.Helper()
	var person int64
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO people (id, name) SELECT COALESCE(max(id), 0) + 1, $1 FROM people RETURNING id`, name).Scan(&person); err != nil {
		f.t.Fatalf("seed person: %v", err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM people WHERE id = $1`, person) })
	f.exec(`INSERT INTO item_people (id, content_id, person_id, kind, character, sort_order)
		SELECT COALESCE(max(id), 0) + 1, $1, $2, $3, $4, $5 FROM item_people`, item, person, int(kind), character, order)
}

// guideItems lists the catalog items the cells of a guide page name, and
// fails when a cell names an item without holding a program or the reverse.
func guideItems(t *testing.T, page tv.GuidePage) []string {
	t.Helper()
	var named []string
	for _, row := range page.Rows {
		for _, cell := range row.Cells {
			if (cell.Program == nil) != (cell.MediaItemID == "") {
				t.Errorf("cell %+v names item %q; want an item exactly on a program", cell, cell.MediaItemID)
			}
			if cell.MediaItemID != "" {
				named = append(named, cell.MediaItemID)
			}
		}
	}
	slices.Sort(named)
	return named
}

// TestTVProgramSummariesSayOnlyWhatTheCatalogShowsDB pins the access rule of
// a program summary, through the guide and against the real catalog. For
// each kind of profile, the items the guide's cells name are the slots that
// profile may play, and the summaries the handler gives when asked about
// every item of the channel, the withheld ones included, are exactly those
// the catalog's own item read answers for the profile, with the same title.
// So a summary cannot show a profile a film in a library it cannot see, a
// film over its rating ceiling, or an episode of a series it cannot see,
// even if it were asked about one. A child profile sees its granted
// channel's summaries and, without a grant, no guide row to have one.
func TestTVProgramSummariesSayOnlyWhatTheCatalogShowsDB(t *testing.T) {
	f := newTVSummaryFixture(t, nil)
	ctx := context.Background()
	credited := map[string]string{f.open: f.open, f.elsewhere: f.elsewhere, f.mature: f.mature, f.still: f.prefix + "near", f.plain: f.prefix + "near", f.far: f.prefix + "distant"}
	for _, item := range []string{f.open, f.elsewhere, f.mature, f.prefix + "near", f.prefix + "distant"} {
		f.credit(item, models.PersonKindActor, "Star of "+item, "Lead", 0)
	}
	account := f.account()
	adult, restricted, capped := f.profile(account, "adult", false), f.profile(account, "restricted", false), f.profile(account, "capped", false)
	restricted.AllowedLibraryIDs = []int{f.main}
	capped.MaxContentRating, capped.AllowUnratedContent = "PG-13", true
	child, lone := f.profile(account, "child", true), f.profile(account, "lone", true)
	collection, err := f.repo.CreateCollection(ctx, tv.Collection{Name: f.prefix + "kids", DefaultVisible: true})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	if _, err := f.repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{f.channel}); err != nil {
		t.Fatalf("fill collection: %v", err)
	}
	if _, err := f.repo.ReplaceCollectionProfiles(ctx, collection.ID, []tv.ProfileRef{{UserID: account, ProfileID: child.ProfileID}}, account); err != nil {
		t.Fatalf("grant: %v", err)
	}
	all := []string{f.open, f.elsewhere, f.mature, f.still, f.plain, f.far}
	window := tv.GuideQuery{ChannelQuery: tv.ChannelQuery{CollectionID: collection.ID}, Limit: 50, From: f.start, To: f.start.Add(6 * time.Hour)}
	for name, c := range map[string]struct {
		profile access.Scope
		want    []string
	}{
		"adult":      {adult, all},
		"restricted": {restricted, []string{f.open, f.mature, f.still, f.plain}},
		"capped":     {capped, []string{f.open, f.elsewhere, f.still, f.plain, f.far}},
		"child":      {child, all},
	} {
		page, err := f.viewer.TVGuidePage(ctx, c.profile, window)
		if err != nil {
			t.Fatalf("%s: guide: %v", name, err)
		}
		if named := guideItems(t, page); !slices.Equal(named, slices.Sorted(slices.Values(c.want))) {
			t.Errorf("%s: the guide names %v; want %v", name, named, c.want)
		}
		// Asked about every item, a profile is told of those the catalog
		// item read shows it and no other.
		summaries, err := f.viewer.TVProgramSummaries(ctx, c.profile, all, imagesize.Request{})
		if err != nil {
			t.Fatalf("%s: summaries: %v", name, err)
		}
		filter := accessFilterFromScope(c.profile, c.profile.UserID, c.profile.ProfileID, "")
		for _, id := range all {
			detail, readErr := f.details.GetItemDetail(ctx, id, filter)
			summary, ok := summaries[id]
			switch {
			case ok != (readErr == nil):
				t.Errorf("%s: %s has a summary = %v, the catalog item read answers %v", name, id, ok, readErr)
			case ok && summary.Title != detail.Title:
				t.Errorf("%s: %s is summarized as %q, the catalog item read says %q", name, id, summary.Title, detail.Title)
			case ok != slices.Contains(c.want, id):
				t.Errorf("%s: %s has a summary = %v; the guide shows its slot = %v", name, id, ok, !ok)
			}
			// Its details are under the same rule, credits included.
			details, err := f.viewer.TVProgramDetails(ctx, c.profile, id, imagesize.Request{})
			if err != nil {
				t.Fatalf("%s: details: %v", name, err)
			}
			want := tv.ProgramDetails{}
			if ok {
				want = tv.ProgramDetails{ProgramSummary: summary, Credits: []tv.Credit{{Role: "actor", Name: "Star of " + credited[id], Character: "Lead"}}}
			}
			if !reflect.DeepEqual(details, want) {
				t.Errorf("%s: details of %s = %+v\nwant %+v", name, id, details, want)
			}
		}
	}
	// A child with no grant has no guide row, of the collection or at all.
	if _, err := f.viewer.TVGuidePage(ctx, lone, window); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("the guide of a collection a child was not granted: %v, want ErrNotFound", err)
	}
	window.ChannelQuery = tv.ChannelQuery{}
	if page, err := f.viewer.TVGuidePage(ctx, lone, window); err != nil || len(page.Rows) != 0 {
		t.Errorf("the guide of a child with no grant = %d rows, %v; want none", len(page.Rows), err)
	}
}

// TestTVProgramSummariesCarryTheCatalogsCardDB pins what a summary holds: a
// film's own card members and artwork; an episode's own title, numbers,
// runtime and overview with its series' title, year, rating, genres, poster
// and logo, and for the 16:9 image its still, or its series' backdrop when it
// has none, saying which.
func TestTVProgramSummariesCarryTheCatalogsCardDB(t *testing.T) {
	f := newTVSummaryFixture(t, nil)
	// An episode in a library also resolves as a Watch Party card. TV still needs its full summary.
	f.exec(`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, f.still, f.main)
	adult := f.profile(f.account(), "adult", false)
	summaries, err := f.viewer.TVProgramSummaries(context.Background(), adult, []string{f.open, f.mature, f.still, f.plain}, imagesize.Request{})
	if err != nil {
		t.Fatalf("summaries: %v", err)
	}
	genres := []string{"Drama", "Crime", "Thriller", "Mystery", "Noir"}
	image := func(item, kind string) string { return "https://img.example/" + item + "/" + kind }
	film := tv.ProgramSummary{
		MediaItemID: f.open, Type: "movie", Title: "Title of open", Year: 1995, Runtime: 112, Genres: genres,
		BackdropURL: image("open", "backdrop.jpg"), BackdropThumbhash: "backdrop-hash",
		PosterURL: image("open", "poster.jpg"), PosterThumbhash: "poster-hash", LogoURL: image("open", "logo.png"),
	}
	episode := tv.ProgramSummary{
		MediaItemID: f.still, Type: "episode", Title: "Episode 1", SeriesID: f.prefix + "near", SeriesTitle: "Title of near",
		SeasonNumber: new(2), EpisodeNumber: new(1), Year: 1995, Runtime: 52, Genres: genres, Overview: "Overview of " + f.still,
		BackdropURL: image("near", "e1-still.jpg"), BackdropThumbhash: "still-hash", BackdropIsEpisodeStill: new(true),
		PosterURL: image("near", "poster.jpg"), PosterThumbhash: "poster-hash", LogoURL: image("near", "logo.png"),
	}
	noStill := episode
	noStill.MediaItemID, noStill.Title, noStill.EpisodeNumber, noStill.Overview = f.plain, "Episode 2", new(2), "Overview of "+f.plain
	noStill.BackdropURL, noStill.BackdropThumbhash, noStill.BackdropIsEpisodeStill = image("near", "backdrop.jpg"), "backdrop-hash", new(false)
	for name, want := range map[string]tv.ProgramSummary{"film": film, "episode with a still": episode, "episode without a still": noStill} {
		got := summaries[want.MediaItemID]
		if want.Type == "movie" {
			// The film's overview is long; its start is what is compared.
			if !strings.HasPrefix(got.Overview, "Overview of open") {
				t.Errorf("%s: overview %q", name, got.Overview)
			}
			got.Overview = ""
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: summary = %+v\nwant %+v", name, got, want)
		}
	}
	if rated := summaries[f.mature]; rated.ContentRating != "R" {
		t.Errorf("the rated film's summary carries rating %q, want R", rated.ContentRating)
	}
}

// TestTVProgramDetailsCarryDatesRatingsAndCreditsDB pins what an opened
// program adds to its summary: a film's release date and rating, an
// episode's own, and the credits of the film or the series, directors
// before the cast and ten in all.
func TestTVProgramDetailsCarryDatesRatingsAndCreditsDB(t *testing.T) {
	f := newTVSummaryFixture(t, nil)
	ctx := context.Background()
	adult := f.profile(f.account(), "adult", false)
	f.exec(`UPDATE media_items SET release_date = '1995-06-30', rating_imdb = 8.14 WHERE content_id = $1`, f.open)
	f.exec(`UPDATE episodes SET air_date = '2008-01-20', rating_tmdb = 7 WHERE content_id = $1`, f.still)
	f.credit(f.open, models.PersonKindWriter, "Wren Writer", "", 0)
	for i := range 12 {
		f.credit(f.open, models.PersonKindActor, fmt.Sprintf("Actor %d", i), fmt.Sprintf("Part %d", i), i)
	}
	f.credit(f.open, models.PersonKindDirector, "Dee Rector", "", 0)

	film, err := f.viewer.TVProgramDetails(ctx, adult, f.open, imagesize.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if film.Date != "1995-06-30" || film.StarRating != "8.1/10" || len(film.Credits) != 10 || film.Credits[0] != (tv.Credit{Role: "director", Name: "Dee Rector"}) ||
		film.Credits[1] != (tv.Credit{Role: "actor", Name: "Actor 0", Character: "Part 0"}) || film.Credits[9].Name != "Actor 8" {
		t.Errorf("film: date %q, rating %q, credits %+v", film.Date, film.StarRating, film.Credits)
	}
	episode, err := f.viewer.TVProgramDetails(ctx, adult, f.still, imagesize.Request{})
	if err != nil || episode.Date != "2008-01-20" || episode.StarRating != "7/10" || len(episode.Credits) != 0 {
		t.Errorf("episode: %+v, %v", episode, err)
	}
}

// tvStatements is a pgx tracer that counts the statements a pool runs.
type tvStatements struct{ n atomic.Int64 }

func (s *tvStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.n.Add(1)
	return ctx
}

func (*tvStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestTVProgramSummariesCostTheSameForAnyNumberOfItemsDB pins that the
// summaries of a page are read in batches: describing forty films and forty
// episodes runs the statements that describing one of each does.
func TestTVProgramSummariesCostTheSameForAnyNumberOfItemsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	counted := &tvStatements{}
	config.ConnConfig.Tracer = counted
	traced, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(traced.Close)
	f := newTVSummaryFixture(t, traced)
	ctx := context.Background()
	adult := f.profile(f.account(), "adult", false)
	films, episodes := []string{f.open}, []string{f.still}
	for i := range 40 {
		film := fmt.Sprintf("%sfilm-%d", f.prefix, i)
		f.exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', $1)`, film)
		f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, film, f.main)
		films = append(films, film)
		episode := fmt.Sprintf("%snear-x%d", f.prefix, i)
		f.exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 9, $3, 'x')`, episode, f.prefix+"near", i)
		t.Cleanup(func() {
			_, _ = f.pool.Exec(context.Background(), `DELETE FROM episodes WHERE content_id = $1`, episode)
		})
		episodes = append(episodes, episode)
	}
	cost := func(ids []string) int64 {
		before := counted.n.Load()
		summaries, err := f.viewer.TVProgramSummaries(ctx, adult, ids, imagesize.Request{})
		if err != nil || len(summaries) != len(ids) {
			t.Fatalf("summaries of %d items: %d, %v", len(ids), len(summaries), err)
		}
		return counted.n.Load() - before
	}
	few, many := cost([]string{f.open, f.still}), cost(append(slices.Clone(films), episodes...))
	onlyFilms := cost(films)
	t.Logf("summaries run %d statements for a page with films and episodes, %d for a page of films alone", many, onlyFilms)
	if few != many {
		t.Errorf("summaries ran %d statements for two items and %d for %d; want the same", few, many, len(films)+len(episodes))
	}
	// What docs/tv-api.md promises for a profile with no metadata language.
	if many > 5 || onlyFilms > 2 {
		t.Errorf("summaries ran %d statements for a page and %d for films alone; want at most 5 and 2", many, onlyFilms)
	}
}

// tvTestLogo is a PNG of one color with a transparent corner.
func tvTestLogo(t *testing.T, fill color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 640, 320))
	for y := range 320 {
		for x := range 640 {
			if x > 40 || y > 40 {
				img.SetNRGBA(x, y, fill)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tvLogoFixture is the admin handler with a real artwork store and signer,
// a viewer handler that signs with the same, and one channel.
type tvLogoFixture struct {
	*tvAdminFixture
	store   blobstore.Store
	viewer  *TVViewerHandler
	adult   access.Scope
	channel tv.AdminChannel
	dir     string
}

func newTVLogoFixture(t *testing.T) (*tvLogoFixture, context.Context) {
	t.Helper()
	f := &tvLogoFixture{tvAdminFixture: newTVAdminFixture(t)}
	admin := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/channels/{channel_id}/logo",
		Path: "/api/v2/admin/tv/channels/1/logo", UserID: &admin})
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resolver := artworkurl.NewServerResolver(artworkurl.NewSigner(strings.Repeat("s", 32), time.Hour))
	f.store = store
	f.h.SetArtwork(store, resolver)
	f.viewer = NewTVViewerHandler(tv.NewProjector(f.repo), nil)
	f.viewer.SetArtwork(resolver)
	f.adult = f.profile(admin, "adult", false)
	if f.channel, err = f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "branded", Enabled: true, Color: "teal"}); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	f.dir = tvChannelImagePrefix + "/" + f.channel.ID + "/logo/"
	return f, ctx
}

// stored lists the objects the artwork store holds for the channel.
func (f *tvLogoFixture) stored(ctx context.Context) []string {
	f.t.Helper()
	items, _, err := f.store.List(ctx, tvChannelImagePrefix+"/"+f.channel.ID+"/", "", 0)
	if err != nil {
		f.t.Fatalf("list logo objects: %v", err)
	}
	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = item.Key
	}
	slices.Sort(keys)
	return keys
}

func (f *tvLogoFixture) upload(ctx context.Context, revision int64, fill color.NRGBA) tv.AdminChannel {
	f.t.Helper()
	channel, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, revision, tvTestLogo(f.t, fill))
	if err != nil {
		f.t.Fatalf("upload: %v", err)
	}
	return channel
}

// TestTVChannelLogoDB pins a channel's logo against the real store and a
// real artwork store. A file that is not an image is refused and stores
// nothing, and so is a write at an old revision, before anything is stored.
// An upload is decoded and stored as collection artwork is, under the
// channel's own directory, and both the administrator's and a viewer's read
// of the channel then carry a signed URL of its 300-pixel variant. An edit of
// the channel's other fields keeps the logo.
func TestTVChannelLogoDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	if f.channel.Color != "teal" || f.channel.LogoURL != "" {
		t.Fatalf("a new channel = color %q logo %q; want its color and no logo", f.channel.Color, f.channel.LogoURL)
	}
	if _, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "hex", Enabled: true, Color: "#00ffaa"}); !errors.Is(err, tv.ErrInvalidInput) {
		t.Errorf("a channel with a hex color: %v, want it refused", err)
	}
	var apiErr *APIError
	markup := []byte("<svg xmlns='http://www.w3.org/2000/svg'><script>alert(1)</script></svg> not an image")
	if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, f.channel.Revision, markup); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Errorf("a file that is not a raster image: %v, want a 400", err)
	}
	if _, err := f.h.SetAdminTVChannelLogo(ctx, f.channel.ID, f.channel.Revision-1, tvTestLogo(t, color.NRGBA{R: 200, A: 255})); !errors.Is(err, tv.ErrStaleRevision) {
		t.Errorf("an upload at an old revision: %v, want ErrStaleRevision", err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Fatalf("refused uploads stored %v", keys)
	}

	first := f.upload(ctx, f.channel.Revision, color.NRGBA{R: 200, A: 255})
	if first.Revision != f.channel.Revision+1 || !strings.HasPrefix(first.ArtworkRef, f.dir+"original.") || !strings.HasSuffix(first.ArtworkRef, ".webp") || first.Color != "teal" {
		t.Errorf("after the upload: revision %d, ref %q, color %q; want a WebP original under %s at the next revision", first.Revision, first.ArtworkRef, first.Color, f.dir)
	}
	if keys := f.stored(ctx); len(keys) != 2 || !strings.Contains(first.LogoURL, f.dir+"w300.") || !strings.Contains(first.LogoURL, "sig=") {
		t.Errorf("after the upload: objects %v, url %q; want the original and a w300 variant, and a signed URL of the variant", keys, first.LogoURL)
	}
	seen, err := f.viewer.TVChannel(ctx, f.adult, f.channel.ID)
	if err != nil || seen.Color != "teal" || !strings.Contains(seen.LogoURL, f.dir+"w300.") {
		t.Errorf("the viewer's channel = color %q logo %q, %v; want both", seen.Color, seen.LogoURL, err)
	}
	// The list leaves logos to the page the route answers, which it signs.
	listed, _, _, _, err := f.viewer.TVChannelPage(ctx, f.adult, tv.ChannelQuery{}, tv.ListPosition{}, 500)
	f.viewer.SignTVChannelLogos(ctx, listed)
	if i := slices.IndexFunc(listed, func(c tv.VisibleChannel) bool { return c.ID == f.channel.ID }); err != nil || i < 0 || listed[i].LogoURL == "" {
		t.Errorf("the viewer's channel list does not carry the logo: %v", err)
	}
	edit := first.Channel
	edit.Number, edit.ArtworkRef = "7", ""
	if edited, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil || edited[0].ArtworkRef != first.ArtworkRef || edited[0].LogoURL == "" {
		t.Errorf("an edit of the number: %+v, %v; want the logo kept", edited, err)
	}
}

// TestTVChannelLogoObjectsFollowTheChannelDB pins what happens to a logo's
// stored objects: a replacement removes those of the logo it replaced,
// taking the logo away and deleting the channel leave none behind, and each
// change is audited as an update of the channel that names no storage key.
func TestTVChannelLogoObjectsFollowTheChannelDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	first := f.upload(ctx, f.channel.Revision, color.NRGBA{R: 200, A: 255})
	firstKeys := f.stored(ctx)
	second := f.upload(ctx, first.Revision, color.NRGBA{B: 200, A: 255})
	if keys := f.stored(ctx); second.ArtworkRef == first.ArtworkRef || len(keys) != 2 || slices.Equal(keys, firstKeys) {
		t.Errorf("after the replacement: ref %q, objects %v; want a new key and its two objects in place of %v", second.ArtworkRef, keys, firstKeys)
	}
	rows := audittest.Rows(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, f.channel.ID)
	if len(rows) != 2 || !slices.Equal(tvAuditedFields(rows[0]), []string{tvAuditFieldLogo}) || !slices.Equal(tvAuditedFields(rows[1]), []string{tvAuditFieldLogo}) ||
		strings.Contains(rows[1].Raw, tvChannelImagePrefix) {
		t.Errorf("audit rows = %+v; want one for each logo write, naming no storage key", rows)
	}

	cleared, err := f.h.DeleteAdminTVChannelLogo(ctx, f.channel.ID, second.Revision)
	if err != nil || cleared.ArtworkRef != "" || cleared.LogoURL != "" || cleared.Revision != second.Revision+1 {
		t.Fatalf("after the delete: %+v, %v; want no logo at the next revision", cleared.Channel, err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Errorf("a removed logo left %v in the artwork store", keys)
	}
	if again, err := f.h.DeleteAdminTVChannelLogo(ctx, f.channel.ID, cleared.Revision); err != nil || again.Revision != cleared.Revision {
		t.Errorf("deleting a logo the channel does not have: revision %d, %v; want the channel as it is", again.Revision, err)
	}

	third := f.upload(ctx, cleared.Revision, color.NRGBA{G: 200, A: 255})
	if err := f.h.DeleteAdminTVChannel(ctx, f.channel.ID, third.Revision); err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	if keys := f.stored(ctx); len(keys) != 0 {
		t.Errorf("a deleted channel left %v in the artwork store", keys)
	}
}

// TestTheOnScreenImageStandsInForTheLogoDB pins the image a scheduled channel
// shows over its picture: a viewer gets the logo until one is uploaded, then
// that, with the logo itself unchanged; an edit of the channel keeps it;
// replacing and removing it touch no object of the logo; and a deleted
// channel leaves neither.
func TestTheOnScreenImageStandsInForTheLogoDB(t *testing.T) {
	f, ctx := newTVLogoFixture(t)
	seen := func() tv.VisibleChannel {
		t.Helper()
		channel, err := f.viewer.TVChannel(ctx, f.adult, f.channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		return channel
	}
	withLogo := f.upload(ctx, f.channel.Revision, color.NRGBA{R: 200, A: 255})
	logoKeys := f.stored(ctx)
	if c := seen(); c.OnScreenLogoURL == "" || c.OnScreenLogoURL != c.LogoURL {
		t.Errorf("without an image of its own the picture shows %q, want the logo %q", c.OnScreenLogoURL, c.LogoURL)
	}
	current := withLogo
	for _, fill := range []color.NRGBA{{G: 200, A: 255}, {B: 200, A: 255}} {
		next, err := f.h.SetAdminTVChannelOnScreenLogo(ctx, f.channel.ID, current.Revision, tvTestLogo(t, fill))
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		if keys := f.stored(ctx); len(keys) != len(logoKeys)+2 || next.OnScreenLogoRef == current.OnScreenLogoRef || next.ArtworkRef != withLogo.ArtworkRef {
			t.Errorf("after an upload: objects %v, refs %q and %q; want the logo's and two of the image's", keys, next.OnScreenLogoRef, next.ArtworkRef)
		}
		current = next
	}
	if c := seen(); !strings.Contains(c.OnScreenLogoURL, "/on-screen/w500.") || !strings.Contains(c.LogoURL, "/logo/w300.") {
		t.Errorf("the viewer's channel shows %q and has the logo %q", c.OnScreenLogoURL, c.LogoURL)
	}
	edit := current.Channel
	edit.Number, edit.OnScreenLogoRef = "7", ""
	edited, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit})
	if err != nil || edited[0].OnScreenLogoRef != current.OnScreenLogoRef {
		t.Fatalf("an edit of the number: %+v, %v; want the image kept", edited, err)
	}
	cleared, err := f.h.DeleteAdminTVChannelOnScreenLogo(ctx, f.channel.ID, edited[0].Revision)
	if err != nil || cleared.OnScreenLogoURL != "" || !slices.Equal(f.stored(ctx), logoKeys) {
		t.Errorf("after the removal: url %q, objects %v, %v; want only the logo's %v", cleared.OnScreenLogoURL, f.stored(ctx), err, logoKeys)
	}
	if c := seen(); c.OnScreenLogoURL != c.LogoURL {
		t.Errorf("after the removal the picture shows %q, want the logo", c.OnScreenLogoURL)
	}
	again, err := f.h.SetAdminTVChannelOnScreenLogo(ctx, f.channel.ID, cleared.Revision, tvTestLogo(t, color.NRGBA{G: 90, A: 255}))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.DeleteAdminTVChannel(ctx, f.channel.ID, again.Revision); err != nil || len(f.stored(ctx)) != 0 {
		t.Errorf("a deleted channel left %v, %v", f.stored(ctx), err)
	}
}
