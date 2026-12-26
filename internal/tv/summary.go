package tv

// ProgramSummary is what the catalog says, to one profile, of the item a
// scheduled slot plays: enough to draw the slot without a catalog read. The
// package stores none of it; whoever serves the viewer routes reads it from
// the catalog under that profile's access, in that profile's language.
type ProgramSummary struct {
	// MediaItemID is the item: an episode's id or a movie's.
	MediaItemID string
	// Type is "movie" or "episode".
	Type string
	// Title is the item's own title: the movie's, or the episode's.
	Title string
	// SeriesID, SeriesTitle, SeasonNumber and EpisodeNumber are an episode's.
	SeriesID      string
	SeriesTitle   string
	SeasonNumber  *int
	EpisodeNumber *int
	// Year, ContentRating and Genres are the movie's, or the episode's series'.
	Year          int
	ContentRating string
	Genres        []string
	// Runtime is the item's own, in minutes; 0 when the catalog has none.
	Runtime  int
	Overview string
	// BackdropURL is the movie's backdrop, or the episode's still when it has
	// one and its series' backdrop otherwise. BackdropIsEpisodeStill says
	// which, for an episode.
	BackdropURL            string
	BackdropThumbhash      string
	BackdropIsEpisodeStill *bool
	// PosterURL and LogoURL are the movie's, or the episode's series'.
	PosterURL       string
	PosterThumbhash string
	LogoURL         string
}
