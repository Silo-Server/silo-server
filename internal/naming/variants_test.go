package naming

import "testing"

type editionHintCase struct {
	name        string
	filePath    string
	libraryType string
	roots       []string
	wantKey     string
	wantSource  string
}

func TestMixedLibraryEpisodeParts(t *testing.T) {
	got := ParseVariantHints("/r/Show.S01E02.cd1.mkv", "mixed", "/r")
	if got.PresentationKind != "split_episode" || got.PresentationPartIndex != 1 {
		t.Fatalf("expected the first part of a split episode, got %+v", got)
	}
}

func TestEpisodeRangeReadsDateBuiltNumbers(t *testing.T) {
	for name, want := range map[string][2]int{
		"s2016e031398-e031399 - Trailer.mp4":      {31398, 31399},
		"s2016e031398-s2016e031399 - Trailer.mp4": {31398, 31399},
		"Show S01E05-20160313.mp4":                {0, 0},
		"Show S01E05 E1234567.mp4":                {0, 0},
	} {
		got := ParseVariantHints("/tv/Show/Season 2016/"+name, "series", "/tv")
		if got.MultiEpisodeStart != want[0] || got.MultiEpisodeEnd != want[1] {
			t.Errorf("%s covers %d-%d, want %v", name, got.MultiEpisodeStart, got.MultiEpisodeEnd, want)
		}
	}
}

func TestParseVariantHintsEditionScopingAndPrecedence(t *testing.T) {
	runEditionHintCases(t, []editionHintCase{
		{
			name:        "ignores heuristic edition token above library root",
			filePath:    "/mnt/Remastered/Movies/Alien (1979)/Alien (1979).mkv",
			libraryType: "movies",
			roots:       []string{"/mnt/Remastered/Movies"},
			wantKey:     "",
			wantSource:  "",
		},
		{
			name:        "ignores grouping folder heuristic inside library root",
			filePath:    "/movies/Film Noir/Alien (1979)/Alien (1979).mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "",
			wantSource:  "",
		},
		{
			name:        "empty filename plex tag does not hide the next one",
			filePath:    "/movies/Alien (1979) {edition-Final Cut}/Alien (1979) {edition- } {edition-Theatrical}.mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "theatrical",
			wantSource:  "plex_tag_file",
		},
		{
			name:        "filename plex tag overrides folder plex tag",
			filePath:    "/movies/Blade Runner (1982) {edition-Final Cut}/Blade Runner (1982) {edition-Theatrical}.mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "theatrical",
			wantSource:  "plex_tag_file",
		},
		{
			name:        "folder plex tag applies across nested disc folder inside root",
			filePath:    "/movies/Blade Runner (1982) {edition-Final Cut}/Disc 1/Blade Runner (1982).mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "final_cut",
			wantSource:  "plex_tag_folder",
		},
		{
			name:        "explicit folder plex tag still beats filename heuristic",
			filePath:    "/movies/Blade Runner (1982) {edition-Final Cut}/Blade Runner (1982) Extended.mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "final_cut",
			wantSource:  "plex_tag_folder",
		},
		{
			name:        "filename heuristic overrides immediate folder heuristic",
			filePath:    "/movies/Blade Runner (1982) Director's Cut/Blade Runner (1982) Theatrical.mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "theatrical",
			wantSource:  "heuristic_file",
		},
	})
}

func TestLongestEditionLabel(t *testing.T) {
	got := ParseVariantHints("/movies/Film (2002) IMAX Enhanced.mkv", "movies", "/movies")
	if got.EditionRaw != "IMAX Enhanced" {
		t.Fatalf("edition label = %q, want IMAX Enhanced", got.EditionRaw)
	}
}

func TestParseVariantHintsEditionTagBrackets(t *testing.T) {
	tag := func(name, fileName, wantKey, wantSource string) editionHintCase {
		return editionHintCase{
			name:        name,
			filePath:    "/movies/Alien (1979)/" + fileName + ".mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     wantKey,
			wantSource:  wantSource,
		}
	}
	runEditionHintCases(t, []editionHintCase{
		tag("provider tag inside an edition word", "Alien (1979) Remas(tmdb-1)tered", "remastered", "heuristic_file"),
		tag("square brackets", "Alien (1979) [edition-4K Remux]", "4k_remux", "plex_tag_file"),
		tag("parentheses", "Alien (1979) (Edition-4K Remux) (1080p)", "4k_remux", "plex_tag_file"),
		tag("parentheses inside a parenthesized tag", "Alien (1979) (edition-Fan Edit (2007))", "fan_edit_(2007)", "plex_tag_file"),
		tag("unclosed tag does not take the next bracket", "Alien (1979) [edition-Fan Restoration [1080p]", "", ""),
		tag("well-known name keeps its rule key", "Alien (1979) [edition-Director's Cut]", "director_cut", "plex_tag_file"),
		tag("well-known name with a no-break space", "Alien (1979) (edition-Director's\u00a0Cut)", "director_cut", "plex_tag_file"),
		tag("curly tag keeps its literal key", "Alien (1979) {edition-Director's Cut}", "directors_cut", "plex_tag_file"),
		tag("custom name around a well-known one", "Alien (1979) (edition-Bob's Extended Cut)", "bobs_extended_cut", "plex_tag_file"),
		tag("mismatched brackets are not a tag", "Alien (1979) [edition-4K Remux}", "", ""),
		tag("first named tag wins across styles", "Alien (1979) [edition- ] (edition-Fan Restoration) {edition-Theatrical}", "fan_restoration", "plex_tag_file"),
		{
			name:        "square bracket folder tag",
			filePath:    "/movies/Alien (1979) [edition-4K Remux]/Alien (1979).mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "4k_remux",
			wantSource:  "plex_tag_folder",
		},
	})
}

// The item folder is the movie or show folder, above any disc or season folder.
func TestParseVariantHintsEditionItemFolder(t *testing.T) {
	runEditionHintCases(t, []editionHintCase{
		{
			name:        "movie folder heuristic applies across disc image folders",
			filePath:    "/movies/Blade Runner (1982) Director's Cut/BDMV/STREAM/00001.m2ts",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "director_cut",
			wantSource:  "heuristic_folder",
		},
		{
			name:        "show folder heuristic applies across season folder",
			filePath:    "/tv/Show (2000) Extended/Season 01/Show S01E01.mkv",
			libraryType: "series",
			roots:       []string{"/tv"},
			wantKey:     "extended",
			wantSource:  "heuristic_folder",
		},
		{
			name:        "season folder heuristic applies before show folder",
			filePath:    "/tv/Friends/Season 01 Extended/Friends S01E01.mkv",
			libraryType: "series",
			roots:       []string{"/tv"},
			wantKey:     "extended",
			wantSource:  "heuristic_folder",
		},
		{
			name:        "yearless filename title words are not its edition",
			filePath:    "/movies/Uncut Gems (2019) Remastered/Uncut Gems.mkv",
			libraryType: "movies",
			roots:       []string{"/movies"},
			wantKey:     "remastered",
			wantSource:  "heuristic_folder",
		},
	})
}

func runEditionHintCases(t *testing.T, tests []editionHintCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseVariantHints(tc.filePath, tc.libraryType, tc.roots...)
			if got.EditionKey != tc.wantKey || got.EditionSource != tc.wantSource {
				t.Fatalf("ParseVariantHints(%q) = (key=%q, source=%q), want (key=%q, source=%q)",
					tc.filePath, got.EditionKey, got.EditionSource, tc.wantKey, tc.wantSource)
			}
		})
	}
}
