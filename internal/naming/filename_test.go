package naming

import (
	"path/filepath"
	"testing"
)

func TestEpisodeCoordinateBoundaries(t *testing.T) {
	for _, tc := range []struct {
		stem   string
		parent string
	}{
		{"Show.S01E01S01E02", "Show"},
		{"Show - 01 - Preview", "Trailers"},
		{"Show - 2024-03-15 - Title 2x4", "Show"},
	} {
		if token, ok := parseEpisodeToken(tc.stem, []string{tc.parent}, true, true, true); ok {
			t.Errorf("%s/%s: unexpected episode %d", tc.parent, tc.stem, token.episode)
		}
	}
}

func TestDailyEpisodeTitleBoundaries(t *testing.T) {
	if token, ok := parseEpisodeToken("News - 2024-03-15 - 2024x246", nil, false, false); !ok || token.season != 2024 || token.episode != 246 {
		t.Errorf("coordinate directly after air date = %+v, %v", token, ok)
	}
	const stem = "News—2024-03-15 - The Update"
	if date, end := parseAirDate(stem); date != "2024-03-15" || end != len("News") {
		t.Errorf("date %q, title ends at %d, want 2024-03-15 after News", date, end)
	}
	if got := AirDateTitleSuffix(stem + ".mkv"); got != "The Update" {
		t.Errorf("episode title = %q, want The Update", got)
	}
}

func TestParseFilename(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		libraryType string
		wantTitle   string
		wantYear    int
		wantType    string
		wantSeason  int
		wantEp      int
		wantAirDate string
	}{
		{
			name:        "episode number from month, day and index",
			path:        "/tv/Channel/Season 2016/s2016e031399 - 300 - Trailer.mp4",
			libraryType: "series",
			wantTitle:   "Channel",
			wantType:    "series",
			wantSeason:  2016,
			wantEp:      31399,
		},
		{
			name:        "episode number from a full date",
			path:        "/tv/Channel/Season 1/s01e20160313 - Trailer.mp4",
			libraryType: "series",
			wantTitle:   "Channel",
			wantType:    "series",
			wantSeason:  1,
			wantEp:      20160313,
		},
		{
			name:        "air date beats an episode number built from a date",
			path:        "/tv/Channel/Season 2016/Channel - S2016E031399 - 2016-03-13 - Trailer.mp4",
			libraryType: "series",
			wantTitle:   "Channel",
			wantType:    "series",
			wantSeason:  2016,
			wantEp:      0,
			wantAirDate: "2016-03-13",
		},
		{
			name:        "checksum is not a long episode number",
			path:        "/tv/Channel/Season 1/Trailer [E1234567].mkv",
			libraryType: "series",
			wantTitle:   "Channel",
			wantType:    "series",
			wantSeason:  1,
			wantEp:      0,
		},
		{
			name:       "extras maps to season zero",
			path:       "/tv/Show Name/Extras/Show.Name.S00E01.mkv",
			wantTitle:  "Show Name",
			wantYear:   0,
			wantType:   "series",
			wantSeason: 0,
			wantEp:     1,
		},
		{
			name:        "movies library tv looking path stays movie",
			path:        "/movies/Show Name/Season 01/Show Name S01E03.mkv",
			libraryType: "movies",
			wantTitle:   "Show Name S01E03",
			wantYear:    0,
			wantType:    "movie",
			wantSeason:  0,
			wantEp:      0,
		},
		{
			name:       "dotted season and episode separator with year and provider tag",
			path:       "/tv/Castle (2009) {tvdb-83462}/Season 01/Castle.(2009).s01.e03.mkv",
			wantTitle:  "Castle",
			wantYear:   2009,
			wantType:   "series",
			wantSeason: 1,
			wantEp:     3,
		},
		{
			name:        "dotted separator keeps oversized episode tokens as series",
			path:        "/mixed/Show Name/Show.Name.s01.e1234567890.mkv",
			libraryType: "mixed",
			wantTitle:   "Show Name",
			wantType:    "series",
			wantSeason:  1,
			wantEp:      0,
		},
		{
			name:        "series daily date episode",
			path:        "/tv/Jeopardy! (1984)/Season 2026/Jeopardy! (1984) - 2026-04-24 - Jamie Ding Zach Pollock Nicco Martinez.mkv",
			libraryType: "series",
			wantTitle:   "Jeopardy!",
			wantYear:    1984,
			wantType:    "series",
			wantSeason:  2026,
			wantEp:      0,
			wantAirDate: "2026-04-24",
		},
		{
			name:        "series daily date episode with dotted separator",
			path:        "/tv/The Daily Show/The.Daily.Show.2024.02.15.Guest.Name.mkv",
			libraryType: "series",
			wantTitle:   "The Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-02-15",
		},
		{
			name:        "movie library date does not become tv air date",
			path:        "/movies/News Archive (2026)/News Archive 2026-04-24.mkv",
			libraryType: "movies",
			wantTitle:   "News Archive",
			wantYear:    2026,
			wantType:    "movie",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "",
		},
		{
			name:       "movie with imdbid tag no year",
			path:       "/movies/Big Buck Bunny [imdbid-tt1254207]/Big Buck Bunny.mp4",
			wantTitle:  "Big Buck Bunny",
			wantYear:   0,
			wantType:   "movie",
			wantSeason: 0,
			wantEp:     0,
		},
		{
			name:       "1080p in filename is not a year",
			path:       "/movies/Movie Name (2020)/Movie.Name.1080p.BluRay.mkv",
			wantTitle:  "Movie Name",
			wantYear:   2020,
			wantType:   "movie",
			wantSeason: 0,
			wantEp:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := ParseFilename(tt.path, tt.libraryType)
			if h.Type != tt.wantType {
				t.Errorf("Type = %q, want %q", h.Type, tt.wantType)
			}
			if h.Title != tt.wantTitle {
				t.Errorf("Title = %q, want %q", h.Title, tt.wantTitle)
			}
			if h.Year != tt.wantYear {
				t.Errorf("Year = %d, want %d", h.Year, tt.wantYear)
			}
			if h.SeasonNum != tt.wantSeason {
				t.Errorf("SeasonNum = %d, want %d", h.SeasonNum, tt.wantSeason)
			}
			if h.EpisodeNum != tt.wantEp {
				t.Errorf("EpisodeNum = %d, want %d", h.EpisodeNum, tt.wantEp)
			}
			if h.AirDate != tt.wantAirDate {
				t.Errorf("AirDate = %q, want %q", h.AirDate, tt.wantAirDate)
			}
		})
	}
}

func TestParseFilename_SeriesReleasePackDirectoryRequiresCoherentParent(t *testing.T) {
	t.Parallel()
	flatPath := "/library/Becoming.You.S01.HDR.2160p.WEB-DL-GROUP/Becoming.You.S01E01.mkv"
	root, ok := DetectSeriesRoot(flatPath, "series")
	if !ok || root.RootPath != "/library/Becoming.You.S01.HDR.2160p.WEB-DL-GROUP" {
		t.Fatalf("flat release root = %+v, %v; must not collapse to the library root", root, ok)
	}

	nestedPath := "/library/Becoming You (2020)/Becoming.You.S01.1080p.WEB-DL/Becoming.You.S01E01.mkv"
	root, ok = DetectSeriesRoot(nestedPath, "series")
	if !ok || root.RootPath != "/library/Becoming You (2020)" {
		t.Fatalf("nested release root = %+v, %v; want coherent parent show folder", root, ok)
	}
}

func TestResolvePathContext(t *testing.T) {
	tests := []struct {
		name                    string
		path                    string
		libraryRoots            []string
		libraryType             string
		wantType                string
		wantRoot                string
		wantTitle               string
		wantYear                int
		wantSeason              int
		wantEpisode             int
		wantAirDate             string
		wantAirDatePattern      bool
		wantEpisodePattern      bool
		wantSeasonStructure     bool
		wantMovieFolderEvidence bool
	}{
		{
			name:                    "movies library episode token folder is movie",
			path:                    "/movies/s01e03 (2020) {imdb-tt12261772} {tmdb-588077}/s01e03 (2020).mkv",
			libraryType:             "movies",
			wantType:                "movie",
			wantRoot:                "/movies/s01e03 (2020) {imdb-tt12261772} {tmdb-588077}",
			wantTitle:               "s01e03",
			wantYear:                2020,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
		{
			// #1642: Sonarr adds the show's TVDB ID to series folders, so a
			// TVDB-only tag isn't movie evidence; the episode token decides.
			name:                    "mixed library tvdb-only show folder keeps episode token",
			path:                    "/mixed/Show (2024) {tvdb-12345}/Show S01E03.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show (2024) {tvdb-12345}",
			wantTitle:               "Show",
			wantYear:                2024,
			wantSeason:              1,
			wantEpisode:             3,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			// The title check still applies to a TVDB-only folder, so a file
			// repeating the folder's title and year is movie evidence.
			name:                    "mixed library tvdb-only movie folder stays movie",
			path:                    "/mixed/Movie (2020) {tvdb-12345}/Movie (2020).mkv",
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/mixed/Movie (2020) {tvdb-12345}",
			wantTitle:               "Movie",
			wantYear:                2020,
			wantEpisodePattern:      false,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
		{
			name:                    "mixed library obvious movie folder beats episode token",
			path:                    "/mixed/s01e03 (2020) {imdb-tt12261772} {tmdb-588077}/s01e03 (2020).mkv",
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/mixed/s01e03 (2020) {imdb-tt12261772} {tmdb-588077}",
			wantTitle:               "s01e03",
			wantYear:                2020,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
		{
			// Too long to be an episode number, so no number is reported, but
			// the file is still episodic.
			name:                    "oversized episode token reports no episode number",
			path:                    "/mixed/Show Name/Show Name S01E1234567890.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show Name",
			wantTitle:               "Show Name",
			wantSeason:              1,
			wantEpisode:             0,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "anime release with decimal episode suffix keeps show root",
			path:                    "/television/anime/A Sister's All You Need (2017) {tvdb-332994}/Season 01/A Sister's All You Need (2017) - S01E01.001 - I Only Need a Little Brother Who Can Cook a Beautiful Naked Girl and Friends I Can Relate to [Bluray-1080p][10bit][x265][AC3 5.1][EN+JA]-GHOST][.mkv",
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/television/anime/A Sister's All You Need (2017) {tvdb-332994}",
			wantTitle:               "A Sister's All You Need",
			wantYear:                2017,
			wantSeason:              1,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// #5148: a provider-tagged show folder named by its original title
			// holds season folders named by the international title.
			name:                    "season folder titled differently from a tagged show folder",
			path:                    "/tv/فوضى - 2015 {tmdb-227604}/Fauda - S02/Fauda - S02E01.mkv",
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/فوضى - 2015 {tmdb-227604}",
			wantTitle:               "فوضى - 2015",
			wantSeason:              2,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// A trailing bare IMDb id tags a show folder as well. The title keeps
			// the id, as it does under a Season 01 folder; matching uses the id.
			name:                    "season folder titled differently from a show folder with a bare IMDb id",
			path:                    "/tv/فوضى tt4565380/Fauda - S01/Fauda - S01E01.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/فوضى tt4565380",
			wantTitle:               "فوضى tt4565380",
			wantSeason:              1,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// A season folder with its own provider tag names another show.
			name:                    "tagged release folder under another tagged show folder keeps its own root",
			path:                    "/tv/Doctor Who (2005) {tvdb-78804}/Torchwood - S01 tt0485301/Torchwood - S01E01.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Doctor Who (2005) {tvdb-78804}/Torchwood - S01 tt0485301",
			wantTitle:               "Torchwood",
			wantSeason:              1,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
		{
			// Nor is a configured library folder ending in a bare IMDb id.
			name:                    "season folder in a library folder with a bare IMDb id keeps its own root",
			path:                    "/tv/Library tt4565380/Fauda - S02/E01.mkv",
			libraryRoots:            []string{"/tv/Library tt4565380"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Library tt4565380/Fauda - S02",
			wantTitle:               "Fauda",
			wantSeason:              2,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			// Season and Series also appear in titles, so a tagged movie folder
			// does not make World Series 2020 a season.
			name:                    "movie in a word-labeled subfolder of a tagged movie folder stays a movie",
			path:                    "/media/Baseball (2020) {tmdb-12345}/World Series 2020/Baseball (2020).mkv",
			libraryRoots:            []string{"/media"},
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/media/Baseball (2020) {tmdb-12345}/World Series 2020/Baseball (2020)",
			wantTitle:               "Baseball",
			wantYear:                2020,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			// An S followed by more title text is part of the title.
			name:                    "S token inside a title under a tagged show folder yields to a later season token",
			path:                    "/tv/別題 {tvdb-12345}/Agent S7 (2019) - S03/E01.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/別題 {tvdb-12345}",
			wantTitle:               "別題",
			wantSeason:              3,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// Release details before an S token name a release, not a season.
			name:                    "release folder with an S-like group under a tagged movie folder stays a movie",
			path:                    "/media/Movie (2020) {tmdb-1}/Movie.2020.2160p.WEB-DL.DDP5.1-S3/Movie.2020.2160p.mkv",
			libraryRoots:            []string{"/media"},
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/media/Movie (2020) {tmdb-1}/Movie.2020.2160p.WEB-DL.DDP5.1-S3",
			wantTitle:               "Movie",
			wantYear:                2020,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
		{
			// A season token whose title matches the show folder wins over the
			// tagged-folder fallback for an earlier token.
			name:                    "season token matching the tagged show title wins over an earlier S token",
			path:                    "/tv/Agent S7 (2019) {tvdb-12345}/Agent S7 - S03/E01.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Agent S7 (2019) {tvdb-12345}",
			wantTitle:               "Agent S7",
			wantYear:                2019,
			wantSeason:              3,
			wantEpisode:             1,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// Nothing separates the title from the code.
			name:                    "episode code attached to the title",
			path:                    "/tv/Gormiti/S01/nflx-gormitis01e07-1080p.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Gormiti",
			wantTitle:               "Gormiti",
			wantSeason:              1,
			wantEpisode:             7,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// A word follows the code directly.
			name:                    "episode code attached to the word after it",
			path:                    "/tv/Reporter Blues/S01/Reporter.Blues.S01E11German.DVDRiP.x264-GRP.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Reporter Blues",
			wantTitle:               "Reporter Blues",
			wantSeason:              1,
			wantEpisode:             11,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// The season folder is stronger than an attached code.
			name:                    "attached episode code that the season folder contradicts",
			path:                    "/tv/Gormiti/S02/nflx-gormitis01e07-1080p.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Gormiti",
			wantTitle:               "Gormiti",
			wantSeason:              2,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// The season folder is above the disc folder.
			name:                    "attached episode code that the season above a disc folder contradicts",
			path:                    "/tv/Show/S02/Disc 1/shows01e02.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              2,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// A trailer must stay an extra.
			name:                    "attached episode code in a trailer's name",
			path:                    "/tv/Show/S02/shows02e01-trailer.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              2,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// The code belongs to the episode title, and the date finds the episode.
			name:                    "attached episode code in the title of a dated name",
			path:                    "/tv/Show/S02/Show - 2024-03-02 - Review of Others02e02.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              2,
			wantAirDate:             "2024-03-02",
			wantAirDatePattern:      true,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// A code that stands apart beats an attached one.
			name:                    "bracketed episode code after an attached one",
			path:                    "/tv/Show/S01/Shows01e01 [1x02].mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              1,
			wantEpisode:             2,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// The day comes first in this date.
			name:                    "attached episode code in the title of a name dated day first",
			path:                    "/tv/Show/S01/Show - 25-10-2016 - Titles01e02.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              1,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// Reading only episode 1 would hide episode 2.
			name:                    "attached episode range with a word after it",
			path:                    "/tv/Show/S01/showS01E01E02German.mkv",
			libraryRoots:            []string{"/tv"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Show",
			wantTitle:               "Show",
			wantSeason:              1,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "series daily date has air date but no episode number",
			path:                    "/tv/Jeopardy! (1984)/Season 2026/Jeopardy! (1984) - 2026_04_24 - Jamie Ding.mkv",
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Jeopardy! (1984)",
			wantTitle:               "Jeopardy!",
			wantYear:                1984,
			wantSeason:              2026,
			wantEpisode:             0,
			wantAirDate:             "2026-04-24",
			wantAirDatePattern:      true,
			wantEpisodePattern:      false,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "numeric year folder is not season structure",
			path:                    "/movies/2024/Some.Movie.mkv",
			wantType:                "movie",
			wantRoot:                "/movies/2024/Some.Movie",
			wantTitle:               "Some Movie",
			wantEpisodePattern:      false,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "mixed library id tagged movie folder beats divergent release filename",
			path:                    "/mixed/The Expendables 4 {imdb-tt3291150} {tmdb-299054}/Expend4bles (2023) [Remux-1080p 8-bit AVC TrueHD Atmos 7.1]-CiNEPHiLES.mkv",
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/mixed/The Expendables 4 {imdb-tt3291150} {tmdb-299054}",
			wantTitle:               "The Expendables 4",
			wantYear:                0,
			wantEpisodePattern:      false,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := ResolvePathContext(tt.path, tt.libraryType, tt.libraryRoots...)
			if ctx == nil {
				t.Fatal("expected non-nil PathContext")
			}
			if ctx.Type != tt.wantType {
				t.Errorf("Type = %q, want %q", ctx.Type, tt.wantType)
			}
			if ctx.RootPath != tt.wantRoot {
				t.Errorf("RootPath = %q, want %q", ctx.RootPath, tt.wantRoot)
			}
			if ctx.Title != tt.wantTitle {
				t.Errorf("Title = %q, want %q", ctx.Title, tt.wantTitle)
			}
			if ctx.Year != tt.wantYear {
				t.Errorf("Year = %d, want %d", ctx.Year, tt.wantYear)
			}
			if ctx.SeasonNum != tt.wantSeason {
				t.Errorf("SeasonNum = %d, want %d", ctx.SeasonNum, tt.wantSeason)
			}
			if ctx.EpisodeNum != tt.wantEpisode {
				t.Errorf("EpisodeNum = %d, want %d", ctx.EpisodeNum, tt.wantEpisode)
			}
			if ctx.AirDate != tt.wantAirDate {
				t.Errorf("AirDate = %q, want %q", ctx.AirDate, tt.wantAirDate)
			}
			if ctx.HasAirDatePattern != tt.wantAirDatePattern {
				t.Errorf("HasAirDatePattern = %v, want %v", ctx.HasAirDatePattern, tt.wantAirDatePattern)
			}
			if ctx.HasEpisodePattern != tt.wantEpisodePattern {
				t.Errorf("HasEpisodePattern = %v, want %v", ctx.HasEpisodePattern, tt.wantEpisodePattern)
			}
			if ctx.HasSeasonStructure != tt.wantSeasonStructure {
				t.Errorf("HasSeasonStructure = %v, want %v", ctx.HasSeasonStructure, tt.wantSeasonStructure)
			}
			if ctx.HasMovieFolderEvidence != tt.wantMovieFolderEvidence {
				t.Errorf("HasMovieFolderEvidence = %v, want %v", ctx.HasMovieFolderEvidence, tt.wantMovieFolderEvidence)
			}
		})
	}
}

// TestMixedLibraryTVDBTaggedShowFolderIsSeries covers #1642 end to end: two
// episodes in a TVDB-tagged show folder with no season folder become one
// series group, not a single movie group.
func TestMixedLibraryTVDBTaggedShowFolderIsSeries(t *testing.T) {
	paths := []string{
		"/mixed/Show (2024) {tvdb-12345}/Show S01E03.mkv",
		"/mixed/Show (2024) {tvdb-12345}/Show S01E04.mkv",
	}
	assignments := inferTestRoots(paths, "mixed")
	keys := map[string]bool{}
	for _, filePath := range paths {
		assignment, ok := assignments[filepath.Clean(filePath)]
		if !ok {
			t.Fatalf("no root assignment for %q", filePath)
		}
		if assignment.InferredType != "series" {
			t.Fatalf("%q: InferredType = %q, want series", filePath, assignment.InferredType)
		}
		group := InferGroupIdentity(filePath, "mixed", assignment)
		if group.BaseType != "series" {
			t.Fatalf("%q: group BaseType = %q (key %q), want series", filePath, group.BaseType, group.ContentGroupKey)
		}
		keys[group.ContentGroupKey] = true
	}
	if len(keys) != 1 {
		t.Fatalf("episodes landed in %d groups %v, want one series group", len(keys), keys)
	}
}

func inferTestRoots(paths []string, libraryType string, libraryRoots ...string) map[string]RootAssignment {
	assignments := make(map[string]RootAssignment, len(paths))
	inference := NewRootInference(libraryType, libraryRoots...)
	for _, path := range paths {
		assignments[path] = inference.Add(path)
	}
	return assignments
}
