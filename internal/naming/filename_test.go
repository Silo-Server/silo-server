package naming

import (
	"path/filepath"
	"testing"
)

func TestDetectSeriesRoot(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		libraryType string
		wantRoot    string
		wantOK      bool
	}{
		{
			name:     "season directory case insensitive",
			path:     "/tv/Show Name/season 03/Show.Name.S03E01.mkv",
			wantRoot: "/tv/Show Name",
			wantOK:   true,
		},
		{
			name:     "one pace arc folder collapses to series root",
			path:     "/television/anime/One Pace/Season 01 - Arc 01 - Romance Dawn/One.Piece.E01.1080p.mkv",
			wantRoot: "/television/anime/One Pace",
			wantOK:   true,
		},
		{
			name:     "specials directory",
			path:     "/tv/Show Name/Specials/Show.Name.S00E01.mkv",
			wantRoot: "/tv/Show Name",
			wantOK:   true,
		},
		{
			name:     "1080p in path is not a season dir",
			path:     "/movies/Movie Name/1080p/Movie.Name.mkv",
			wantRoot: "",
			wantOK:   false,
		},
		{
			name:        "series library remains authoritative",
			path:        "/tv/Standalone Folder/random-file.mkv",
			libraryType: "series",
			wantRoot:    "/tv/Standalone Folder",
			wantOK:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, ok := DetectSeriesRoot(tt.path, tt.libraryType)
			if ok != tt.wantOK {
				t.Fatalf("DetectSeriesRoot(%q, %q) ok = %v, want %v", tt.path, tt.libraryType, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if root.RootPath != tt.wantRoot {
				t.Errorf("DetectSeriesRoot(%q, %q) root = %q, want %q", tt.path, tt.libraryType, root.RootPath, tt.wantRoot)
			}
		})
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
			name:       "standard series episode",
			path:       "/tv/Breaking Bad (2008)/Season 01/Breaking.Bad.S01E01.mkv",
			wantTitle:  "Breaking Bad",
			wantYear:   2008,
			wantType:   "series",
			wantSeason: 1,
			wantEp:     1,
		},
		{
			name:        "four digit episode number",
			path:        "/tv/Long Running Show/Season 23/Long Running Show S23E1162.mkv",
			libraryType: "series",
			wantTitle:   "Long Running Show",
			wantType:    "series",
			wantSeason:  23,
			wantEp:      1162,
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
			name:       "dotted season and episode separator",
			path:       "/tv/Andor/Season 01/Andor.s01.e01.mkv",
			wantTitle:  "Andor",
			wantYear:   0,
			wantType:   "series",
			wantSeason: 1,
			wantEp:     1,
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
			name:        "dotted separator preserves the full episode number",
			path:        "/mixed/Show Name/Show.Name.s23.e11620.mkv",
			libraryType: "mixed",
			wantTitle:   "Show Name",
			wantType:    "series",
			wantSeason:  23,
			wantEp:      11620,
		},
		{
			name:        "dotted separator keeps oversized episode tokens as series",
			path:        "/mixed/Show Name/Show.Name.s01.e1234567.mkv",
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
			name:        "dated episode title with labeled S/E code stays air-dated",
			path:        "/tv/Channel Name/2024-03-15 - Sample Series S2 - E1 [Part 1 - 3] [abc123def].mkv",
			libraryType: "series",
			wantTitle:   "Channel Name",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-03-15",
		},
		{
			name:        "dated episode title with compact S02E01 stays air-dated",
			path:        "/tv/Channel Name/2024-03-15 - Sample Series S02E01.mkv",
			libraryType: "series",
			wantTitle:   "Channel Name",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-03-15",
		},
		{
			name:        "dated episode with directly adjacent explicit S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - S29E01 - Episode Title.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with dash-adjacent explicit S/E keeps coordinates",
			path:        "/tv/Daily Show/2024-10-01-S01E02.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  1,
			wantEp:      2,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "explicit S/E before date keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - S01E02 - 2024-10-01 - Episode Title.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  1,
			wantEp:      2,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "invalid date before title S/E keeps explicit coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-02-30 - Episode Title S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "",
		},
		{
			name:        "dated episode with spaced bracketed adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [ S29E01 ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with spaced bracketed range S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [ S29E01-E02 ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with tab-padded bracketed adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [\tS29E01\t].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with tab before bracketed adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01\t[ S29E01 ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with bracketed adjacent S/E and technical tag keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [ S29E01 1080p ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with parenthesized adjacent S/E and technical tag keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 ( S29E01 1080p ).mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode title before bracketed S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - Title [ S29E01 ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode title inside bracket before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [Title S29E01].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "bracketed date before adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show [2024-10-01] - S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "parenthesized date before adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show (2024-10-01) - S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with bracketed technical tag before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [1080p] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "bracketed date with multi-token technical tag before bracketed S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show [2024-10-01] [1080p WEB-DL] [ S29E01 ].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with dotted bare technical tags before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01.1080p.WEB-DL.S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "bracketed date before title S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show [2024-10-01] - Episode Title S2 - E1.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with non-technical bracketed title before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [Title] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode title followed by technical tag before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - Title [1080p] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "padded bracketed date before adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show [ 2024-10-01 ] - S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "padded parenthesized date before adjacent S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show ( 2024-10-01 ) - S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with bare dotted audio channel token before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 DDP5.1 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with bare AV1 tag before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 AV1 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with AV10 title word before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - AV10 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with bracketed spaced audio channel before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [EAC3 5.1] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with technical tag adjacent to bracketed S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 1080p[S29E01].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with technical tag and tab before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 1080p\tS29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with HEVC2 title word before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - HEVC2 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with WEB-DL2 title word before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - WEB-DL2 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with 1080p2 title word before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 - 1080p2 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with technical prefix inside bracketed S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [1080p S29E01].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with technical prefix inside parenthesized S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 (1080p S29E01).mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with en-dash separator before S/E keeps coordinates",
			path:        "/tv/Daily Show/2024-10-01 \u2013 S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with technical and title prose inside bracket before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [1080p Title S29E01].mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with NBSP around en-dash before S/E keeps coordinates",
			path:        "/tv/Daily Show/2024-10-01\u00a0\u2013\u00a0S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with NBSP between technical tag and S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 1080p\u00a0S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with nested technical-only group before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 ([1080p] S29E01).mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with nested prose group before S/E stays air-dated",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 ([Title] S29E01).mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with same-type nested brackets before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [1080p [WEB-DL]] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with same-type nested parentheses before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 (1080p (WEB-DL)) S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with NBSP audio channel suffix before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [EAC3\u00a05.1] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "dated episode with narrow NBSP audio channel suffix before S/E keeps coordinates",
			path:        "/tv/Daily Show/Daily Show - 2024-10-01 [EAC3\u202f5.1] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "bracketed date with technical suffix before S/E keeps coordinates",
			path:        "/tv/Daily Show/[2024-10-01 1080p] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  29,
			wantEp:      1,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "bracketed date with title prose suffix before S/E stays air-dated",
			path:        "/tv/Daily Show/[2024-10-01 Title] S29E01.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      0,
			wantAirDate: "2024-10-01",
		},
		{
			name:        "invalid date before title NxM preserves existing NxM precedence",
			path:        "/tv/Daily Show/Daily Show - 2024-02-30 - Title 2x4.mkv",
			libraryType: "series",
			wantTitle:   "Daily Show",
			wantYear:    0,
			wantType:    "series",
			wantSeason:  0,
			wantEp:      30,
			wantAirDate: "",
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
			name:       "movie in folder with year",
			path:       "/movies/Arrival (2016)/Arrival.2016.1080p.mkv",
			wantTitle:  "Arrival",
			wantYear:   2016,
			wantType:   "movie",
			wantSeason: 0,
			wantEp:     0,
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

func TestParseFilename_StripsStructuredProviderIDsFromTitles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path      string
		wantTitle string
		wantYear  int
	}{
		{
			path:      "/movies/10 Tricks (2022)/10 Tricks (2022) (tt0473100) [WEBDL-1080p.AAC.h264.GNOME].mp4",
			wantTitle: "10 Tricks",
			wantYear:  2022,
		},
		{path: "/movies/Some Movie [tt1234567]/Some Movie.mkv", wantTitle: "Some Movie"},
		{path: "/movies/Some Movie (tmdb-12345)/Some Movie.mkv", wantTitle: "Some Movie"},
	} {
		hints := ParseFilename(test.path, "movie")
		if hints.Title != test.wantTitle || hints.Year != test.wantYear {
			t.Errorf("ParseFilename(%q) = title %q year %d, want %q/%d", test.path, hints.Title, hints.Year, test.wantTitle, test.wantYear)
		}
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
			// A release name repeating the show's title and year still has its
			// episode token decide in a TVDB-only folder.
			name:                    "mixed library tvdb-only show folder with release-named episode is series",
			path:                    "/mixed/Show (2024) {tvdb-12345}/Show.2024.S01E03.1080p.WEB-DL.mkv",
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
			// ...even when that title looks like an episode code.
			name:                    "mixed library tvdb-only movie folder with episode-like title stays movie",
			path:                    "/mixed/s01e03 (2020) {tvdb-12345}/s01e03 (2020).mkv",
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/mixed/s01e03 (2020) {tvdb-12345}",
			wantTitle:               "s01e03",
			wantYear:                2020,
			wantEpisodePattern:      true,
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
			name:                    "mixed flat tv folder stays series",
			path:                    "/mixed/Show Name/Show Name S01E03.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show Name",
			wantTitle:               "Show Name",
			wantSeason:              1,
			wantEpisode:             3,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "five digit episode number is not truncated",
			path:                    "/tv/Long Running Show/Long Running Show S23E11620.mkv",
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/Long Running Show",
			wantTitle:               "Long Running Show",
			wantSeason:              23,
			wantEpisode:             11620,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			// A long episode token must not cost the file its episodic
			// evidence: in a mixed library that is the only thing keeping it
			// from being classified as a movie.
			name:                    "mixed library keeps long episode token as series",
			path:                    "/mixed/Show Name/Show Name S01E12345.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show Name",
			wantTitle:               "Show Name",
			wantSeason:              1,
			wantEpisode:             12345,
			wantEpisodePattern:      true,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: false,
		},
		{
			name:                    "mixed library numeric season dir with long episode token stays series",
			path:                    "/mixed/Show Name/23/Show Name S23E11620.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show Name",
			wantTitle:               "Show Name",
			wantSeason:              23,
			wantEpisode:             11620,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
			wantMovieFolderEvidence: false,
		},
		{
			// Too long to be an episode number, so no number is reported, but
			// the file is still episodic.
			name:                    "oversized episode token reports no episode number",
			path:                    "/mixed/Show Name/Show Name S01E1234567.mkv",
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
			name:                    "mixed season dir stays series",
			path:                    "/mixed/Show Name/Season 01/Show Name S01E03.mkv",
			libraryType:             "mixed",
			wantType:                "series",
			wantRoot:                "/mixed/Show Name",
			wantTitle:               "Show Name",
			wantSeason:              1,
			wantEpisode:             3,
			wantEpisodePattern:      true,
			wantSeasonStructure:     true,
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
			// A tagged configured library folder is not a parent show folder.
			name:                    "season folder in a tagged library folder keeps its own root",
			path:                    "/tv/فوضى - 2015 {tmdb-227604}/Fauda - S02/E01.mkv",
			libraryRoots:            []string{"/tv/فوضى - 2015 {tmdb-227604}"},
			libraryType:             "series",
			wantType:                "series",
			wantRoot:                "/tv/فوضى - 2015 {tmdb-227604}/Fauda - S02",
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
			// A spaced S, as in an abbreviation, is not the short season form.
			name:                    "spaced S folder under a tagged movie folder stays a movie",
			path:                    "/media/Documentary (2020) {tmdb-12345}/U.S. 2020/Documentary (2020).mkv",
			libraryRoots:            []string{"/media"},
			libraryType:             "mixed",
			wantType:                "movie",
			wantRoot:                "/media/Documentary (2020) {tmdb-12345}/U.S. 2020/Documentary (2020)",
			wantTitle:               "Documentary",
			wantYear:                2020,
			wantSeasonStructure:     false,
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
			name:                    "id tagged movie folder beats divergent release filename",
			path:                    "/movies/The Expendables 4 {imdb-tt3291150} {tmdb-299054}/Expend4bles (2023) [Remux-1080p 8-bit AVC TrueHD Atmos 7.1]-CiNEPHiLES.mkv",
			libraryType:             "movies",
			wantType:                "movie",
			wantRoot:                "/movies/The Expendables 4 {imdb-tt3291150} {tmdb-299054}",
			wantTitle:               "The Expendables 4",
			wantYear:                0,
			wantEpisodePattern:      false,
			wantSeasonStructure:     false,
			wantMovieFolderEvidence: true,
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

func TestDetectCanonicalRoot(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		libraryType string
		wantRoot    string
		wantType    string
		wantOK      bool
	}{
		{
			name:     "movie in folder",
			path:     "/movies/Arrival (2016)/Arrival.2016.1080p.mkv",
			wantRoot: "/movies/Arrival (2016)",
			wantType: "movie",
			wantOK:   true,
		},
		{
			name:     "loose movie file uses file stem as root",
			path:     "/movies/Arrival (2016).mkv",
			wantRoot: "/movies/Arrival (2016)",
			wantType: "movie",
			wantOK:   true,
		},
		{
			name:        "movies library tv looking path still uses movie root",
			path:        "/movies/Show Name/Season 01/Show Name S01E03.mkv",
			libraryType: "movies",
			wantRoot:    "/movies/Show Name/Season 01/Show Name S01E03",
			wantType:    "movie",
			wantOK:      true,
		},
		{
			name:     "movie root uses parent when comparable normalization differs",
			path:     "/movies/WALL-E {imdb-tt0910970}/Wall-E.mkv",
			wantRoot: "/movies/WALL-E {imdb-tt0910970}",
			wantType: "movie",
			wantOK:   true,
		},
		{
			name:   "absolute root-level file returns false",
			path:   "/single-file.mkv",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr, ok := DetectCanonicalRoot(tt.path, tt.libraryType)
			if ok != tt.wantOK {
				t.Fatalf("DetectCanonicalRoot(%q, %q) ok = %v, want %v", tt.path, tt.libraryType, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if cr.RootPath != tt.wantRoot {
				t.Errorf("RootPath = %q, want %q", cr.RootPath, tt.wantRoot)
			}
			if cr.Type != tt.wantType {
				t.Errorf("Type = %q, want %q", cr.Type, tt.wantType)
			}
		})
	}
}

// TestEpisodePatternAgreesAcrossClassifiers guards the two path classifiers
// against drifting apart. They used to compile their own copy of the
// season/episode pattern, so a fix to one silently left the other behind and
// the same file was reported as both a series and a movie.
func TestEpisodePatternAgreesAcrossClassifiers(t *testing.T) {
	paths := []string{
		"/mixed/Show Name/Show Name S01E03.mkv",
		"/mixed/Show Name/Show Name S23E1162.mkv",
		"/mixed/Show Name/Show Name S23E11620.mkv",
		"/mixed/Show Name/Show Name S01E1234567.mkv",
		"/mixed/Show Name/Show Name S23.E11620.mkv",
		"/mixed/Show Name/Show Name S01.E1234567.mkv",
		"/mixed/Some Movie (2019)/Some Movie (2019).mkv",
	}

	_, assignments := InferRootAssignments(paths, "mixed", 1, nil)
	for _, filePath := range paths {
		assignment, ok := assignments[filePath]
		if !ok {
			t.Fatalf("no root assignment for %q", filePath)
		}
		ctx := ResolvePathContext(filePath, "mixed")
		if ctx == nil {
			t.Fatalf("ResolvePathContext(%q) = nil", filePath)
		}
		if assignment.HasEpisodePattern != ctx.HasEpisodePattern {
			t.Errorf("%q: HasEpisodePattern = %v (inference) and %v (path context)",
				filePath, assignment.HasEpisodePattern, ctx.HasEpisodePattern)
		}
		if assignment.InferredType != ctx.Type {
			t.Errorf("%q: type = %q (inference) and %q (path context)",
				filePath, assignment.InferredType, ctx.Type)
		}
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
	_, assignments := InferRootAssignments(paths, "mixed", 1, nil)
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
