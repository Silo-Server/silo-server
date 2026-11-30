package metadata

import (
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func intRef(v int) *int { return &v }

type slotOf struct{ season, episode int }

func fileSlots(episodes []EpisodeResult) []any {
	out := make([]any, len(episodes))
	for i, ep := range episodes {
		if !ep.FileNumbered {
			out[i] = nil
			continue
		}
		out[i] = slotOf{ep.FileSeasonNumber, ep.FileEpisodeNumber}
	}
	return out
}

func TestApplyAbsoluteLayout(t *testing.T) {
	seasons := []SeasonResult{
		{SeasonNumber: 0, Title: "Specials"},
		{SeasonNumber: 1, Title: "The Substitute", PosterPath: "/s1.jpg"},
		{SeasonNumber: 2, Title: "The Entry"},
	}
	episodes := []EpisodeResult{
		{SeasonNumber: 2, EpisodeNumber: 1, Title: "c"},
		{SeasonNumber: 0, EpisodeNumber: 1, Title: "special"},
		{SeasonNumber: 1, EpisodeNumber: 2, Title: "b"},
		{SeasonNumber: 1, EpisodeNumber: 1, Title: "a"},
	}
	gotSeasons, gotEpisodes := applyAbsoluteLayout(seasons, episodes)

	var numbers []slotOf
	titles := map[slotOf]string{}
	for _, ep := range gotEpisodes {
		s := slotOf{ep.SeasonNumber, ep.EpisodeNumber}
		numbers = append(numbers, s)
		titles[s] = ep.Title
	}
	want := map[slotOf]string{{1, 1}: "a", {1, 2}: "b", {1, 3}: "c", {0, 1}: "special"}
	if !reflect.DeepEqual(titles, want) || len(numbers) != 4 {
		t.Fatalf("absolute episodes = %v, want %v", titles, want)
	}
	if len(gotSeasons) != 2 || gotSeasons[0].SeasonNumber != 0 || gotSeasons[1].SeasonNumber != 1 ||
		gotSeasons[1].PosterPath != "/s1.jpg" || gotSeasons[1].Title != "Season 1" {
		t.Fatalf("absolute seasons = %+v, want specials and one Season 1 with the first season's poster", gotSeasons)
	}
}

func TestAssignFileNumbers(t *testing.T) {
	cases := []struct {
		name      string
		episodes  []EpisodeResult
		structure string
		fileOrder string
		providers []providerStructure
		want      []any
	}{
		{
			// Files follow the show's provider in its default order: the
			// numbers the episodes have.
			name:      "default order names files by the episode numbers",
			episodes:  []EpisodeResult{{SeasonNumber: 2, EpisodeNumber: 5}},
			structure: "tvdb",
			want:      []any{slotOf{2, 5}},
		},
		{
			// The show follows TVDB's absolute order; files are still named
			// in TVDB's aired order, which the provider gives per episode.
			name: "another order of the same provider uses its default numbers",
			episodes: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 21, DefaultSeasonNumber: intRef(2), DefaultEpisodeNumber: intRef(1)},
			},
			structure: "tvdb",
			want:      []any{slotOf{2, 1}},
		},
		{
			// The show follows TMDB (one 366-episode season); the files are
			// named in TVDB's seasons. The bridge to TVDB's episodes names
			// them.
			name: "files named in the other provider's order bridge by id",
			episodes: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 21, ProviderIDs: map[string]string{"tmdb": "m21", "tvdb": "t21"}},
				{SeasonNumber: 1, EpisodeNumber: 400, ProviderIDs: map[string]string{"tmdb": "m400"}},
			},
			structure: "tmdb",
			fileOrder: "tvdb",
			providers: []providerStructure{{slug: "tvdb", episodes: []EpisodeResult{
				{SeasonNumber: 2, EpisodeNumber: 1, ProviderIDs: map[string]string{"tvdb": "t21"}},
			}}},
			want: []any{slotOf{2, 1}, nil},
		},
		{
			// The show follows TVDB's DVD order and the files are named in
			// it: each file carries the DVD numbers, not the aired ones.
			name: "files named in the chosen order take the order's own numbers",
			episodes: []EpisodeResult{
				{SeasonNumber: 1, EpisodeNumber: 2, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3)},
				{SeasonNumber: 1, EpisodeNumber: 3, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(2)},
			},
			structure: "tvdb",
			fileOrder: "order",
			want:      []any{slotOf{1, 2}, slotOf{1, 3}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			episodes := append([]EpisodeResult(nil), tc.episodes...)
			assignFileNumbers(episodes, tc.structure, tc.fileOrder, tc.providers)
			if got := fileSlots(episodes); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("file numbers = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestApplyCustomLayout(t *testing.T) {
	ep := func(season, number int, id, title string) EpisodeResult {
		return EpisodeResult{SeasonNumber: season, EpisodeNumber: number, Title: title, ProviderIDs: map[string]string{"tvdb": id}}
	}
	seasons := []SeasonResult{
		{SeasonNumber: 0, Title: "Specials"},
		{SeasonNumber: 1, Title: "The Substitute", Overview: "Ichigo gets his powers.", PosterPath: "/s1.jpg"},
		{SeasonNumber: 2, Title: "The Entry", PosterPath: "/s2.jpg"},
	}
	episodes := []EpisodeResult{
		ep(1, 1, "a", "A"), ep(1, 2, "b", "B"), ep(2, 1, "c", "C"), ep(2, 2, "d", "D"), ep(0, 1, "x", "Special"),
	}
	layout := customLayout{
		Seasons: []customSeason{
			{Number: 1, Title: "Arc one", Poster: CustomSeasonPoster{Path: "series/x/poster/original.ab.webp", Source: "upload://sha256:ab"}},
			{Number: 2, Overview: "My words."},
		},
		// c moves into season 1; d is new to the layout (aired after it was
		// saved), so it lands after the last custom season's episodes.
		Slots: map[string]episodeSlot{
			"tvdb:a": {1, 1}, "tvdb:c": {1, 2}, "tvdb:b": {2, 1}, "tvdb:x": {0, 1},
		},
	}
	gotSeasons, gotEpisodes := applyCustomLayout(seasons, episodes, "tvdb", layout)

	where := map[string]slotOf{}
	for _, e := range gotEpisodes {
		where[e.Title] = slotOf{e.SeasonNumber, e.EpisodeNumber}
	}
	wantWhere := map[string]slotOf{"A": {1, 1}, "C": {1, 2}, "B": {2, 1}, "D": {2, 2}, "Special": {0, 1}}
	if !reflect.DeepEqual(where, wantWhere) {
		t.Fatalf("episodes at %v, want %v", where, wantWhere)
	}
	byNumber := map[int]SeasonResult{}
	for _, s := range gotSeasons {
		byNumber[s.SeasonNumber] = s
	}
	// Season 1 takes the admin's title and season 1's provider overview and
	// poster; season 2 keeps its provider title and takes the admin's text.
	if s := byNumber[1]; s.Title != "Arc one" || s.Overview != "Ichigo gets his powers." || s.PosterPath != "/s1.jpg" {
		t.Fatalf("season 1 = %+v", s)
	}
	if s := byNumber[2]; s.Title != "The Entry" || s.Overview != "My words." || s.PosterPath != "/s2.jpg" || s.customPoster != nil {
		t.Fatalf("season 2 = %+v", s)
	}
	// The uploaded poster goes with the arranged season it was set on.
	if p := byNumber[1].customPoster; p == nil || p.Source != "upload://sha256:ab" {
		t.Fatalf("season 1 custom poster = %+v", p)
	}
	if _, ok := byNumber[0]; !ok || len(gotSeasons) != 3 {
		t.Fatalf("seasons = %+v, want specials and two custom seasons", gotSeasons)
	}
}

// Watch sync and marker lookups address episodes by their provider's default
// numbers: an episode keeps them through an alternate order and a layout.
func TestAssignProviderNumbers(t *testing.T) {
	episodes := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1},
		{SeasonNumber: 1, EpisodeNumber: 2, DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(8)},
		{SeasonNumber: 2, EpisodeNumber: 1},
	}
	assignProviderNumbers(episodes)
	_, laidOut := applyAbsoluteLayout(nil, episodes)
	var got []slotOf
	for _, ep := range laidOut {
		got = append(got, slotOf{ep.ProviderSeasonNumber, ep.ProviderEpisodeNumber})
	}
	if want := []slotOf{{1, 1}, {1, 8}, {2, 1}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("provider numbers = %v, want %v", got, want)
	}
	if laidOut[2].SeasonNumber != 1 || laidOut[2].EpisodeNumber != 3 {
		t.Fatalf("absolute numbering = S%dE%d, want S1E3", laidOut[2].SeasonNumber, laidOut[2].EpisodeNumber)
	}
}

// A bare number (Show - 045.mkv) is the 45th episode counted through the
// provider's default order once an admin chose the show's order; without one
// it is read only where per-season and absolute numbering agree, season 1.
func TestUnseasonedAbsoluteNumbers(t *testing.T) {
	ep := func(id string, season, number int, provider ...int) *models.Episode {
		e := &models.Episode{ContentID: id, SeasonNumber: season, EpisodeNumber: number, TvdbID: "t" + id, MetadataSource: "provider", Title: "Title " + id}
		if len(provider) == 2 {
			e.ProviderSeasonNumber, e.ProviderEpisodeNumber = &provider[0], &provider[1]
		}
		return e
	}
	// One absolute season shown; the provider's default order has two
	// seasons of two episodes, and a special.
	episodes := []*models.Episode{
		ep("a", 1, 1, 1, 1), ep("b", 1, 2, 1, 2), ep("c", 1, 3, 2, 1), ep("d", 1, 4, 2, 2), ep("sp", 0, 1),
	}
	counted := newUnseasonedEpisodeIndex(episodes, true)
	for number, want := range map[int]string{1: "a", 3: "c", 4: "d"} {
		got, ok := counted.resolve(number, "")
		if !ok || got.ContentID != want {
			t.Fatalf("absolute %d = %v, %v; want %s", number, got, ok, want)
		}
	}
	if _, ok := counted.resolve(5, ""); ok {
		t.Fatal("absolute 5 resolved past the last episode")
	}
	perSeason := newUnseasonedEpisodeIndex([]*models.Episode{ep("x", 1, 1), ep("y", 2, 1)}, false)
	if _, ok := perSeason.resolve(3, ""); ok {
		t.Fatal("without a chosen order, a number past season 1 must not resolve")
	}
}

// An arrangement saved with one provider's episodes leaves a series numbered
// by the other provider (a fallback) in that provider's seasons.
func TestApplyCustomLayoutOfAnotherProvider(t *testing.T) {
	seasons := []SeasonResult{{SeasonNumber: 1}, {SeasonNumber: 2}}
	episodes := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 1, ProviderIDs: map[string]string{"tmdb": "m1"}},
		{SeasonNumber: 2, EpisodeNumber: 1, ProviderIDs: map[string]string{"tmdb": "m2"}},
	}
	layout := customLayout{Seasons: []customSeason{{Number: 1}}, Slots: map[string]episodeSlot{"tvdb:a": {1, 1}}}
	gotSeasons, got := applyCustomLayout(seasons, episodes, "tmdb", layout)
	if len(gotSeasons) != 2 || got[1].SeasonNumber != 2 || got[1].EpisodeNumber != 1 {
		t.Fatalf("custom layout of tvdb keys renumbered tmdb episodes: %+v", got)
	}
}

func TestEpisodeOrderSettingsAcceptChosenFileOrder(t *testing.T) {
	settings := EpisodeOrderSettings{Provider: "tvdb", OrderID: "dvd", FileOrder: "order", Layout: episodeLayoutSeasons}
	if err := settings.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
	settings.OrderID = ""
	if got := settings.normalized().FileOrder; got != "" {
		t.Fatalf("file order without an order_id = %q, want empty", got)
	}
}

// Files named in DVD order fit the aired reading by number alone; only their
// titles show that the aired reading places them on other episodes.
func TestFileOrderFitsCompareTitles(t *testing.T) {
	episodes := []EpisodeResult{
		{SeasonNumber: 1, EpisodeNumber: 2, Title: "The Enemy Within", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(3)},
		{SeasonNumber: 1, EpisodeNumber: 3, Title: "Emancipation", DefaultSeasonNumber: intRef(1), DefaultEpisodeNumber: intRef(2)},
	}
	files := []seriesFileLink{
		{Path: "/tv/SG-1/S01E02 - The Enemy Within.mkv", Season: 1, Episode: 2, Numbered: true, Title: "The Enemy Within"},
		{Path: "/tv/SG-1/S01E03 - Emancipation.mkv", Season: 1, Episode: 3, Numbered: true, Title: "Emancipation"},
	}
	fits := map[string]EpisodeOrderFileFit{}
	for _, fit := range fileOrderFits(files, episodes, "tvdb", true, nil) {
		fits[fit.FileOrder] = fit
	}
	if got, want := fits[""], (EpisodeOrderFileFit{FileOrder: "", MatchedFiles: 2, TitledFiles: 2, TitleMatches: 0}); got != want {
		t.Fatalf("aired reading = %+v, want %+v", got, want)
	}
	if got, want := fits["order"], (EpisodeOrderFileFit{FileOrder: "order", MatchedFiles: 2, TitledFiles: 2, TitleMatches: 2}); got != want {
		t.Fatalf("chosen-order reading = %+v, want %+v", got, want)
	}
}

// An anime name's absolute number before its title (S01E01 - 001 - Title)
// is not part of the title, or no title would match its episode's.
func TestSeriesFileTitleSkipsAbsoluteNumber(t *testing.T) {
	for path, want := range map[string]string{
		"/tv/One-Punch Man (2015)/Season 01/One-Punch Man (2015) - S01E01 - 001 - The Strongest Man [WEBDL-1080p].mkv": "The Strongest Man",
		"/tv/Stargate SG-1 (1997)/Season 01/Stargate SG-1 (1997) - S01E03 - Emancipation [DVDRip].mkv":                 "Emancipation",
		"/tv/Show/Season 02/Show - S02E01 - 1969.mkv":                                                                  "1969",
	} {
		if got := seriesFileTitle(path); got != want {
			t.Errorf("seriesFileTitle(%q) = %q, want %q", path, got, want)
		}
	}
}

// Providers and file names disagree on whether a two-part episode's title
// carries its part number; the fit must not call that a different episode.
func TestFileTitleMatchesEpisodePartMarkers(t *testing.T) {
	for _, tc := range []struct {
		file, episode string
		want          bool
	}{
		{"Politics", "Politics (1)", true},
		{"Children of the Gods (Part 2)", "Children of the Gods", true},
		{"Within the Serpent's Grasp", "Within the Serpent's Grasp, Part 1", true},
		{"Politics (1)", "Politics (2)", false},
		{"Politics", "Emancipation (1)", false},
		{"Emancipation", "Emancipation", true},
	} {
		if got := fileTitleMatchesEpisode(tc.file, tc.episode); got != tc.want {
			t.Errorf("fileTitleMatchesEpisode(%q, %q) = %v, want %v", tc.file, tc.episode, got, tc.want)
		}
	}
}

// A localization pass writes ep's IDs onto the row at its numbers, so a row
// that lacks the structure ID is not ep: the pass would take the ID from the
// row that holds it.
func TestRowIsStructureEpisode(t *testing.T) {
	ep := EpisodeResult{SeasonNumber: 1, EpisodeNumber: 5, ProviderIDs: map[string]string{"tvdb": "X"}}
	for _, tc := range []struct {
		name string
		row  *models.Episode
		want bool
	}{
		{"no row", nil, false},
		{"same id", &models.Episode{TvdbID: "X"}, true},
		{"other id", &models.Episode{TvdbID: "Y"}, false},
		{"no id", &models.Episode{}, false},
	} {
		if got := rowIsStructureEpisode(tc.row, ep, "tvdb"); got != tc.want {
			t.Errorf("%s: rowIsStructureEpisode = %v, want %v", tc.name, got, tc.want)
		}
	}
}
