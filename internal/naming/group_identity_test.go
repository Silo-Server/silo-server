package naming

import "testing"

// TestInferGroupIdentity_ProviderIDsResolveTitleConflicts checks title
// conflicts between folder and file. Provider IDs anchor the identity; without
// them the conflict stays ambiguous. Empty expectations are not checked.
func TestInferGroupIdentity_ProviderIDsResolveTitleConflicts(t *testing.T) {
	border := RootAssignment{
		InferredType:       "series",
		Title:              "Gränsbevakarna Sverige",
		HasSeasonStructure: true,
		HasEpisodePattern:  true,
	}
	for _, tt := range []struct {
		name        string
		path        string
		libraryType string
		root        RootAssignment
		wantState   string
		wantTitle   string
		wantTmdb    string
		wantImdb    string
		wantTvdb    string
	}{
		// A renamed release inside a provider-tagged folder must stay resolved:
		// the structured IDs anchor the identity even though folder and file
		// titles are unrelated (Radarr keeps the folder name from grab time
		// while the release inside carries the retitled name).
		{name: "structured IDs resolve a movie title conflict",
			path:        "/movies/20s/On Fire {imdb-tt28078628} {tmdb-1196791}/Soul on Fire (2025) [WEBDL-1080p 8-bit h264 EAC3 5.1]-FLUX.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/20s/On Fire {imdb-tt28078628} {tmdb-1196791}", InferredType: "movie"},
			wantState:   "resolved", wantTitle: "On Fire", wantTmdb: "1196791", wantImdb: "tt28078628"},
		// An unbracketed trailing IMDb id anchors identity the same way a
		// structured tag does — the tt prefix is unambiguous. Mirrors the
		// dev-library case "Eggs Run (2021) tt8049994" whose file carries a
		// different release title.
		{name: "trailing IMDb ID resolves a movie title conflict",
			path:        "/movies-int/es/Eggs Run (2021) tt8049994/Huevitos Congelados (2022) [WEBDL-1080p]-GRP.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies-int/es/Eggs Run (2021) tt8049994", InferredType: "movie"},
			wantState:   "resolved", wantImdb: "tt8049994"},
		// A trailing IMDb id on the file stem (folder carries none) must both
		// anchor the identity and be persisted into the group, so downstream
		// matching sees the provider ID that justified the resolution.
		{name: "file-level trailing IMDb ID anchors and persists",
			path:        "/movies/On Fire (2024)/Soul on Fire tt28078628.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/On Fire (2024)", InferredType: "movie"},
			wantState:   "resolved", wantImdb: "tt28078628"},
		// Scene files start with their group's tag, which the folder ends with.
		{name: "release group tag before the folder's title",
			path:        "/movies/Air.2023.German.DL.1080p.BluRay.x264-CLASSiCALHD/classicalhd-air.2023.1080p.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/Air.2023.German.DL.1080p.BluRay.x264-CLASSiCALHD", InferredType: "movie"},
			wantState:   "resolved", wantTitle: "Air"},
		{name: "shortened group tag before a shortened title",
			path:        "/movies/The.Slate.Harbour.2016.German.1080p.BluRay.x264-SIMGROUP/smg-tsh_2016.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/The.Slate.Harbour.2016.German.1080p.BluRay.x264-SIMGROUP", InferredType: "movie"},
			wantState:   "resolved", wantTitle: "The Slate Harbour"},
		{name: "release group tag before a title ending in a season word",
			path:        "/movies/Open.Season.2006.1080p-GRP/grp-open.season.2006.1080p.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/Open.Season.2006.1080p-GRP", InferredType: "movie"},
			wantState:   "resolved", wantTitle: "Open Season"},
		{name: "release group tag before a title of one letter",
			path:        "/movies/X.2022.1080p-GRP/grp-x.2022.1080p.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/X.2022.1080p-GRP", InferredType: "movie"},
			wantState:   "resolved", wantTitle: "X"},
		{name: "another movie from the folder's release group stays ambiguous",
			path:        "/movies/Air.2023.1080p.BluRay.x264-SIMGROUP/simgroup-barbie.2023.1080p.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/Air.2023.1080p.BluRay.x264-SIMGROUP", InferredType: "movie"},
			wantState:   "ambiguous", wantTitle: "Air"},
		{name: "hyphenated title ending in the folder's title stays ambiguous",
			path:        "/movies/Man (2002)/Spider-Man.2002.1080p.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/Man (2002)", InferredType: "movie"},
			wantState:   "ambiguous", wantTitle: "Man"},
		{name: "season pack read as a movie stays ambiguous",
			path:        "/mixed/The.Slate.Harbour.2016.Season.01.1080p-GRP/grp-the.slate.harbour.2016.1080p.mkv",
			libraryType: "mixed",
			root:        RootAssignment{RootPath: "/mixed/The.Slate.Harbour.2016.Season.01.1080p-GRP", InferredType: "movie"},
			wantState:   "ambiguous", wantTitle: "The Slate Harbour"},
		{name: "another movie of the folder's year stays ambiguous",
			path:        "/movies/Logan (2017)/Logan.Lucky.2017.2160p.BluRay-GRP.mkv",
			libraryType: "movies",
			root:        RootAssignment{RootPath: "/movies/Logan (2017)", InferredType: "movie"},
			wantState:   "ambiguous", wantTitle: "Logan"},
		{name: "structured IDs resolve a series title conflict",
			path:        "/tv/Border Control - Sweden (2023) {tvdb-442777}/Season 01/Gränsbevakarna Sverige S01E01.mkv",
			libraryType: "series",
			root:        withRootPath(border, "/tv/Border Control - Sweden (2023) {tvdb-442777}"),
			wantState:   "resolved", wantTvdb: "442777"},
		{name: "series title conflict without IDs stays ambiguous",
			path:        "/tv/Border Control - Sweden (2023)/Season 01/Gränsbevakarna Sverige S01E01.mkv",
			libraryType: "series",
			root:        withRootPath(border, "/tv/Border Control - Sweden (2023)"),
			wantState:   "ambiguous"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			group := InferGroupIdentity(tt.path, tt.libraryType, tt.root)
			if got := group.State; got != tt.wantState {
				t.Fatalf("State = %q, want %q", got, tt.wantState)
			}
			for _, check := range []struct{ field, got, want string }{
				{"BaseTitle", group.BaseTitle, tt.wantTitle},
				{"TmdbID", group.TmdbID, tt.wantTmdb},
				{"ImdbID", group.ImdbID, tt.wantImdb},
				{"TvdbID", group.TvdbID, tt.wantTvdb},
			} {
				if check.want != "" && check.got != check.want {
					t.Fatalf("%s = %q, want %q", check.field, check.got, check.want)
				}
			}
		})
	}
}

func withRootPath(root RootAssignment, path string) RootAssignment {
	root.RootPath = path
	return root
}

// A full scan derives both the root and the group for every episode. Leave
// headroom for runtime variation but catch a return to repeated parsing and
// normalization even for an ordinary dated show.
func TestSeriesIdentityAllocationBudget(t *testing.T) {
	const file = "/tv/The Amber Valley (2026)/Season 01/The Amber Valley - S01E03.mkv"
	roots := NewRootInference("series", "/tv")
	allocs := testing.AllocsPerRun(50, func() {
		group := InferGroupIdentity(file, "series", roots.Add(file))
		if group.ContentGroupKey != "v1|series|amber valley|2026" {
			t.Fatalf("unexpected group key %q", group.ContentGroupKey)
		}
	})
	if allocs > 40 {
		t.Fatalf("root and group inference allocated %.0f times per file, want at most 40", allocs)
	}
}

func TestReleaseTitleBoundaries(t *testing.T) {
	for _, title := range []string{"S.W.A.T", "Mr. Robot"} {
		if got := normalizeNameSeparators(title); got != title {
			t.Errorf("title %q became %q", title, got)
		}
	}
	if got := movieTechnicalSuffixStart("Back (2008) Early 1080p"); got != len("Back (2008) Early") {
		t.Errorf("technical suffix starts at %d, want it after Early", got)
	}
	if title, year, ok := ParseInferFolderTitleYear("[1080p] Title 2010 - CD2"); !ok || year != 2010 || title != "Title" {
		t.Errorf("release folder = %q, %d, %v, want Title (2010)", title, year, ok)
	}
	if title, year, season, known := parseSeriesFolderIdentity("North (2008) S02"); !known || season != 2 || year != 2008 || title != "North" {
		t.Errorf("series folder = %q, %d, season %d, %v, want North (2008) season 2", title, year, season, known)
	}
}

func TestTitleComparisonTokens(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        bool
	}{
		{"Écho²", "écho 2", true},
		{"&", "&", true},
		{"{tmdb-1}", "{tmdb-1}", false},
	} {
		if got := InferTitlesCoherent(tc.left, tc.right); got != tc.want {
			t.Errorf("InferTitlesCoherent(%q, %q) = %v, want %v", tc.left, tc.right, got, tc.want)
		}
	}
}
