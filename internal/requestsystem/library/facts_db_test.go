package library

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

func (w *world) ask(who requestsystem.Person, titles ...*pluginv1.RequestTitle) *pluginv1.GetLibraryFactsResponse {
	w.t.Helper()
	req := &pluginv1.GetLibraryFactsRequest{Titles: titles}
	if who != (requestsystem.Person{}) {
		req.AccountId, req.ProfileId = strconv.Itoa(who.AccountID), who.ProfileID
	}
	response, err := w.facts.GetLibraryFacts(w.t.Context(), w.owner, req)
	if err != nil {
		w.t.Fatal(err)
	}
	if len(response.GetTitles()) != len(titles) {
		w.t.Fatalf("facts for %d titles, want %d", len(response.GetTitles()), len(titles))
	}
	return response
}

// describe is one title's facts on a line: files as height and languages,
// episodes by number, with a star when the air date is known.
func describe(facts *pluginv1.LibraryTitleFacts) string {
	list := func(files []*pluginv1.LibraryFileFacts) string {
		var out []string
		for _, file := range files {
			out = append(out, strings.TrimSuffix(fmt.Sprintf("%d/%s", file.GetHeight(), strings.Join(file.GetAudioLanguages(), "+")), "/"))
		}
		slices.Sort(out)
		return "[" + strings.Join(out, " ") + "]"
	}
	if !facts.GetPresent() && len(facts.GetSeasons()) == 0 && len(facts.GetFiles()) == 0 {
		return "absent"
	}
	if len(facts.GetSeasons()) == 0 {
		return list(facts.GetFiles())
	}
	var out []string
	for _, season := range facts.GetSeasons() {
		for _, episode := range season.GetEpisodes() {
			dated := ""
			if episode.GetAirDate() != "" {
				dated = "*"
			}
			out = append(out, fmt.Sprintf("%dx%d%s%s", season.GetNumber(), episode.GetNumber(), dated, list(episode.GetFiles())))
		}
	}
	return strings.Join(out, " ")
}

func TestFactsReportWhatIsThereDB(t *testing.T) {
	w := newWorld(t)
	movies, off, shows := w.library("movies"), w.library("movies"), w.library("series")
	w.enable(off, false)

	movie := newTitle(mediaMovie)
	item := w.item(movies, movie)
	w.file(movies, item, "2160p", "ger", "eng", "eng")
	w.file(off, item, "720p")
	w.gone(w.file(movies, item, "1080p"))

	// Asked for by TMDB and TVDB ID, cataloged under the TVDB ID alone.
	show := newTitle(mediaSeries)
	show.ExternalIds["tvdb"] = "9" + show.ExternalIds["tmdb"]
	series := w.item(shows, &pluginv1.RequestTitle{MediaType: mediaSeries, ExternalIds: map[string]string{"tvdb": show.ExternalIds["tvdb"]}})
	double := w.episode(shows, series, 1, 1, -10, "1080p")
	w.exec(`UPDATE media_files SET multi_episode_start = 1, multi_episode_end = 2 WHERE id = $1`, double[0])
	w.episode(shows, series, 1, 2, -9)
	w.episode(shows, series, 1, 3, 9)
	w.episode(shows, series, 0, 1, -9, "480p")
	w.episode(shows, series, 2, 1, -9)
	w.exec(`UPDATE episodes SET air_date = NULL WHERE series_id = $1 AND season_number = 0`, series)

	// Its own IDs name another film.
	mistaken := newTitle(mediaMovie)
	mistaken.ExternalIds["imdb"] = "tt" + mistaken.ExternalIds["tmdb"]
	other := newTitle(mediaMovie)
	other.ExternalIds["imdb"] = mistaken.ExternalIds["imdb"]
	w.file(movies, w.item(movies, other), "1080p")

	got := w.ask(requestsystem.Person{}, mistaken, show, movie, &pluginv1.RequestTitle{MediaType: "book", ExternalIds: movie.ExternalIds})
	for i, want := range []string{"absent", "0x1[480] 1x1*[1080] 1x2*[1080] 1x3*[] 2x1*[]", "[2160/de+en]", "absent"} {
		if facts := describe(got.GetTitles()[i]); facts != want {
			t.Errorf("title %d: %s, want %s", i, facts, want)
		}
	}
}

func TestFactsForAPersonDB(t *testing.T) {
	w := newWorld(t)
	open, closed, shows := w.library("movies"), w.library("movies"), w.library("series")
	title, elsewhere, show := newTitle(mediaMovie), newTitle(mediaMovie), newTitle(mediaSeries)
	item := w.item(open, title)
	w.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item, closed)
	w.exec(`UPDATE media_items SET content_rating = 'R', content_rating_age = 17 WHERE content_id = $1`, item)
	w.file(open, item, "1080p")
	w.file(open, item, "2160p")
	w.file(closed, item, "720p")
	w.file(closed, w.item(closed, elsewhere), "1080p")
	series := w.item(shows, show)
	w.episode(shows, series, 1, 1, -5, "2160p")
	w.exec(`INSERT INTO seasons(content_id,series_id,season_number,air_date) VALUES ($1||'-s2',$1,2,current_date-1)`, series)

	member := func(set string, args ...any) requestsystem.Person {
		who := w.profile(w.who.AccountID)
		if set != "" {
			w.exec(`UPDATE user_profiles SET `+set+` WHERE user_id = $1 AND id = $2`, append([]any{who.AccountID, who.ProfileID}, args...)...)
		}
		return who
	}
	restricted := member("library_restrictions_enabled = true")
	for _, id := range []int{open, shows} {
		w.exec(`INSERT INTO user_profile_allowed_libraries (user_id, profile_id, library_id) VALUES ($1, $2, $3)`, restricted.AccountID, restricted.ProfileID, id)
	}
	for name, tc := range map[string]struct {
		who  requestsystem.Person
		want string
	}{
		"the whole server":        {requestsystem.Person{}, "[1080 2160 720], [1080], 1x1*[2160]"},
		"no limits":               {member(""), "[1080 2160 720], [1080], 1x1*[2160]"},
		"may not see a library":   {restricted, "[1080 2160], absent, 1x1*[2160]"},
		"may not play 4K":         {member("max_playback_quality = '1080p'"), "[1080 720], [1080], absent"},
		"over the rating limit":   {member("max_content_rating = 'PG'"), "absent, absent, absent"},
		"nobody":                  {requestsystem.Person{AccountID: w.who.AccountID, ProfileID: "nobody"}, "absent, absent, absent"},
		"someone else's profile":  {requestsystem.Person{AccountID: w.person().AccountID, ProfileID: w.who.ProfileID}, "absent, absent, absent"},
		"an account that is gone": {requestsystem.Person{AccountID: 1 << 30, ProfileID: w.who.ProfileID}, "absent, absent, absent"},
	} {
		got := w.ask(tc.who, title, elsewhere, show).GetTitles()
		if facts := describe(got[0]) + ", " + describe(got[1]) + ", " + describe(got[2]); facts != tc.want {
			t.Errorf("%s: %s, want %s", name, facts, tc.want)
		}
		if got[2].GetEpisodeMetadataIncomplete() != got[2].GetPresent() {
			t.Errorf("%s: an aired season without episodes should mark only a visible series incomplete: %v", name, got[2])
		}
	}
	for _, half := range []*pluginv1.GetLibraryFactsRequest{{AccountId: strconv.Itoa(w.who.AccountID)}, {ProfileId: w.who.ProfileID}} {
		half.Titles = []*pluginv1.RequestTitle{title}
		if _, err := w.facts.GetLibraryFacts(t.Context(), w.owner, half); !errors.Is(err, ErrHalfPerson) {
			t.Errorf("half a person: %v, want ErrHalfPerson", err)
		}
	}
}

// A library can hold a title more than once. The one a viewer is sent to has
// something to play.
func TestFindForNamesAnItemWithAFileDB(t *testing.T) {
	w := newWorld(t)
	movies, title := w.library("movies"), newTitle(mediaMovie)
	items := []string{w.item(movies, title), w.item(movies, title)}
	slices.Sort(items)
	files := []int{w.file(movies, items[0], "1080p"), w.file(movies, items[1], "1080p")}
	scope, err := ScopeOf(t.Context(), w.pool, w.facts.scopes, w.who)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{items[0], items[1], ""} {
		if got, err := FindFor(t.Context(), w.pool, title, scope); err != nil || got != want {
			t.Fatalf("with %d of 2 files gone: item %q, %v; want %q of %v", i, got, err, want, items)
		}
		if i < len(files) {
			w.gone(files[i])
		}
	}
}

// A copy that is missing is settling from the moment it is gone until the
// plugin hears of the loss, unless it was only replaced.
func TestFactsSettleDB(t *testing.T) {
	w := newWorld(t)
	title := newTitle(mediaMovie)
	library := w.library("movies")
	item := w.item(library, title)
	hd := w.file(library, item, "1080p")
	want := func(when string, settling bool) {
		t.Helper()
		if got := w.ask(requestsystem.Person{}, title).GetTitles()[0].GetSettling(); got != settling {
			t.Fatalf("%s: settling = %v", when, got)
		}
	}
	w.gone(hd)
	want("nobody requested it", false)
	w.back(hd)
	w.request(title, "done")
	w.news("the first sweep", title)
	want("it is there", false)

	w.gone(hd)
	want("it just went, and no sweep saw it", true)
	if w.ask(w.who, title).GetTitles()[0].GetSettling() {
		t.Fatal("an answer for one person tells what the server had")
	}
	// The plugin may know the title by fewer IDs, or by more.
	more := &pluginv1.RequestTitle{MediaType: title.GetMediaType(), ExternalIds: map[string]string{"tmdb": title.GetExternalIds()["tmdb"], "imdb": "tt1"}}
	if !w.ask(requestsystem.Person{}, newTitle(mediaMovie), more).GetTitles()[1].GetSettling() {
		t.Fatal("a title asked for with another ID does not settle")
	}
	w.quiet("within the grace")
	want("a sweep saw it", true)
	uhd := w.file(library, item, "2160p")
	w.news("a better copy", title)
	want("it was replaced", false)

	w.pass(2 * Grace)
	w.enable(library, false)
	w.quiet("its library is off")
	want("its library is off", true)
	w.enable(library, true)
	w.gone(uhd)
	w.quiet("just deleted")
	w.pass(Grace)
	w.news("after the grace", title)
	want("the plugin was told", false)
}

// 50 titles take as many queries as one.
func TestFactsQueriesDB(t *testing.T) {
	w := newWorld(t)
	shows := w.library("series")
	titles := make([]*pluginv1.RequestTitle, 50)
	for i := range titles {
		titles[i] = newTitle(mediaSeries)
		file := w.episode(shows, w.item(shows, titles[i]), 1, 1, -5, "1080p")
		w.exec(`UPDATE media_files SET multi_episode_start = 1, multi_episode_end = 2 WHERE id = $1`, file[0])
	}
	count := func(titles ...*pluginv1.RequestTitle) int32 {
		before := w.queries.Load()
		w.ask(requestsystem.Person{}, titles...)
		return w.queries.Load() - before
	}
	if one, all := count(titles[0]), count(titles...); all != one || all > 10 { // eight, BEGIN and COMMIT
		t.Fatalf("one title took %d queries and 50 took %d", one, all)
	}
}

func TestCompleteDB(t *testing.T) {
	w := newWorld(t)
	movies, shows := w.library("movies"), w.library("series")
	have, lost, never := newTitle(mediaMovie), newTitle(mediaMovie), newTitle(mediaMovie)
	w.file(movies, w.item(movies, have), "1080p")
	w.gone(w.file(movies, w.item(movies, lost), "1080p"))

	show := newTitle(mediaSeries)
	series := w.item(shows, show)
	w.episode(shows, series, 1, 1, -30, "1080p") // complete
	w.episode(shows, series, 1, 2, -29, "1080p")
	w.episode(shows, series, 2, 1, -9, "1080p") // all that has aired
	w.episode(shows, series, 2, 2, 9)
	w.episode(shows, series, 4, 1, 5, "1080p") // not aired, one came early
	upToDate := newTitle(mediaSeries)
	other := w.item(shows, upToDate)
	w.episode(shows, other, 1, 1, -30, "1080p")
	w.episode(shows, other, 2, 1, 30)
	w.episode(shows, other, 0, 1, -30)

	complete := func(title *pluginv1.RequestTitle, seasons ...int32) (out bool) {
		t.Helper()
		if err := pgx.BeginFunc(t.Context(), w.pool, func(tx pgx.Tx) (err error) {
			out, err = Complete(t.Context(), tx, title, seasons)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	check := func(name string, want bool, title *pluginv1.RequestTitle, seasons ...int32) {
		t.Helper()
		if got := complete(title, seasons...); got != want {
			t.Errorf("%s: complete = %v, want %v", name, got, want)
		}
	}
	check("a movie", true, have)
	check("a movie whose file is gone", false, lost)
	check("a movie that never was", false, never)
	check("full seasons", true, show, 1, 2)
	check("an unknown season", false, show, 1, 3)
	check("a season that has not aired", false, show, 4)
	check("a series up to date", true, upToDate)
	w.episode(shows, series, 2, 3, -1)
	check("an aired episode is missing", false, show, 2)
	check("a series with that gap", false, show)
	w.exec(`UPDATE media_items SET episode_metadata_incomplete = true WHERE content_id = $1`, other)
	check("a series whose episodes are not all known", false, upToDate)
	check("a complete season of that series", true, upToDate, 1)
	got := w.ask(w.who, show, upToDate).GetTitles()
	if got[0].GetEpisodeMetadataIncomplete() || !got[1].GetEpisodeMetadataIncomplete() {
		t.Errorf("only the second series has a gap in its episode list: %v", got)
	}
	w.exec(`INSERT INTO seasons(content_id,series_id,season_number) VALUES ($1||'-s3',$1,3)`, series)
	if !w.ask(requestsystem.Person{}, show).GetTitles()[0].GetEpisodeMetadataIncomplete() {
		t.Error("season 3 has no episodes or air date, but season 4 already has episodes")
	}
}

func TestProfileSeesOnlyPartOfASeriesDB(t *testing.T) {
	w := newWorld(t)
	open, closed := w.library("series"), w.library("series")
	show := newTitle(mediaSeries)
	a, b := w.item(open, show), w.item(closed, show)
	w.episode(open, a, 1, 1, -4, "1080p")
	w.episode(closed, b, 1, 1, -4, "1080p")
	w.exec("UPDATE user_profiles SET library_restrictions_enabled=true WHERE user_id=$1 AND id=$2", w.who.AccountID, w.who.ProfileID)
	w.exec("INSERT INTO user_profile_allowed_libraries(user_id,profile_id,library_id) VALUES($1,$2,$3)", w.who.AccountID, w.who.ProfileID, open)
	if w.ask(w.who, show).Titles[0].GetEpisodeMetadataIncomplete() {
		t.Fatal("a duplicate file blocked the series")
	}
	w.episode(closed, b, 2, 1, -2, "1080p")
	global := w.ask(requestsystem.Person{}, show).Titles[0]
	scoped := w.ask(w.who, show).Titles[0]
	today := time.Now().UTC().Format(time.DateOnly)
	if !CompleteSeasons(global, nil, today) || CompleteSeasons(scoped, nil, today) || !CompleteSeasons(scoped, []int32{1}, today) || describe(scoped) != "1x1*[1080]" {
		t.Fatalf("split series: server %v, profile %v", global, scoped)
	}
}
