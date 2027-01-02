package naming

// FilenameHints contains information parsed from file/folder names.
type FilenameHints struct {
	Title       string
	Year        int
	Type        string // movie, series
	SeasonNum   int
	SeasonKnown bool // Distinguishes explicit specials (season 0) from an unspecified season.
	EpisodeNum  int
	AirDate     string // ISO date for daily/by-date episodes, e.g. 2026-04-24
}

// PathContext captures the classification and parsed hints for a media path
// after considering both naming heuristics and the declared library type.
type PathContext struct {
	Type                   string // movie, series
	RootPath               string
	LibraryRootPath        string // Deepest configured library path containing this file.
	Title                  string
	Year                   int
	SeasonNum              int
	SeasonKnown            bool
	EpisodeNum             int
	AirDate                string // ISO date for daily/by-date episodes, e.g. 2026-04-24
	HasEpisodePattern      bool
	HasAirDatePattern      bool
	HasSeasonStructure     bool
	HasMovieFolderEvidence bool
	// SeasonFromTitle reports that the season is only a label ending the show
	// title in the file name (Show S2 - 05), not a coordinate or a folder.
	SeasonFromTitle bool
	// EpisodeShowTitle and ShowFolderTitle are the show names an episode's file
	// name gives before its number and its show folder gives, without release
	// group and provider tags. The folder's year is left out; another year and
	// anything after a year stay (Show (2019) II). Each is empty when there is
	// none: 05.mkv, or a file directly in the library folder.
	EpisodeShowTitle, ShowFolderTitle string
}

// FolderIDHints contains external IDs parsed from folder names.
type FolderIDHints struct {
	TmdbID string
	ImdbID string
	TvdbID string
}

// CanonicalRoot describes the deduplicated content root for a media file.
// For series content this is the show folder; for movies it is the containing
// movie folder when one can be inferred, or a synthetic root derived from the
// filename stem for true loose files.
type CanonicalRoot struct {
	RootPath string // Absolute path to the canonical root directory (or synthetic path for true loose files).
	Type     string // "series" or "movie".
}

// VariantHints captures edition and presentation metadata parsed from a path.
type VariantHints struct {
	EditionRaw            string
	EditionKey            string
	EditionSource         string
	EditionConfidence     *float64
	PresentationKind      string
	PresentationGroupKey  string
	PresentationPartIndex int
	MultiEpisodeStart     int
	MultiEpisodeEnd       int
}
