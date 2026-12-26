package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// What a program summary carries of each text and list. With the bounds of
// the guide's own text they keep a summary under about 12 KiB whatever the
// catalog stores, so a guide cell with its summary always fits a page.
const (
	tvSummaryOverviewChars = 280
	tvSummaryGenres        = 4
	// tvSummaryURLBytes is the longest artwork URL a summary carries. Signed
	// URLs are a few hundred bytes; a longer one is a URL stored as entered,
	// and is left out rather than cut.
	tvSummaryURLBytes = 2048
	// tvSummaryHashChars bounds a ThumbHash, which is about 30 characters.
	tvSummaryHashChars = 128

	tvIncludeSummary = "summary"
)

// TVProgramSummary is what the catalog shows the acting profile of the item a
// scheduled slot plays, cut down to what a guide cell or an On Now card
// draws. Its members are the catalog item card's, under the same names and
// in the same form: artwork URLs are the presigned URLs the catalog routes
// return, sized by the same image_size and width parameters, with the same
// ThumbHash placeholders.
//
// It is read from the catalog for the acting profile, so it says nothing the
// catalog item read for media_item_id would not: the text is in the
// profile's metadata language, and a slot whose item the catalog would not
// show the profile has no summary. Such a slot is not in the guide either.
type TVProgramSummary struct {
	MediaItemID            ID       `json:"media_item_id" doc:"The catalog item: an episode or a movie. getCatalogItem reads it in full"`
	Type                   string   `json:"type" enum:"movie,episode"`
	Title                  string   `json:"title" doc:"The item's own title, in the profile's metadata language: the movie's, or the episode's, which can be empty. Cut to 500 characters"`
	SeriesID               *ID      `json:"series_id,omitempty" doc:"An episode's series"`
	SeriesTitle            string   `json:"series_title,omitempty" doc:"An episode's series title, cut to 500 characters. The heading of an episode's card"`
	SeasonNumber           *int     `json:"season_number,omitempty" doc:"An episode's season number"`
	EpisodeNumber          *int     `json:"episode_number,omitempty" doc:"An episode's number in its season"`
	Year                   int      `json:"year,omitempty" doc:"Release year: the movie's, or the series'" example:"1995"`
	Runtime                int      `json:"runtime,omitempty" doc:"The item's own runtime in minutes, as the catalog has it. The slot's length is its start_at and end_at" example:"170"`
	ContentRating          string   `json:"content_rating,omitempty" doc:"The movie's content rating, or the series'" example:"R"`
	Genres                 []string `json:"genres" maxItems:"4" doc:"The first four genres of the movie or the series; empty, never null"`
	Overview               string   `json:"overview,omitempty" doc:"The item's description, cut to 280 characters. getCatalogItem carries it whole"`
	BackdropURL            string   `json:"backdrop_url,omitempty" format:"uri-reference" doc:"A 16:9 image: the movie's backdrop, or the episode's still when it has one and its series' backdrop otherwise. Sized by backdrop_width or image_size. Presigned, short-lived"`
	BackdropThumbhash      string   `json:"backdrop_thumbhash,omitempty" doc:"ThumbHash of the image backdrop_url names"`
	BackdropIsEpisodeStill *bool    `json:"backdrop_is_episode_still,omitempty" doc:"On an episode: whether backdrop_url is the episode's own still. False when it is the series backdrop"`
	PosterURL              string   `json:"poster_url,omitempty" format:"uri-reference" doc:"The movie's poster, or the series'. Sized by poster_width or image_size. Presigned, short-lived"`
	PosterThumbhash        string   `json:"poster_thumbhash,omitempty" doc:"ThumbHash of the poster"`
	LogoURL                string   `json:"logo_url,omitempty" format:"uri-reference" doc:"The title's clear logo: the movie's, or the series'. Sized by logo_width or image_size. Presigned, short-lived"`
}

func tvProgramSummaryOf(s tv.ProgramSummary) TVProgramSummary {
	out := TVProgramSummary{
		MediaItemID: ID(s.MediaItemID), Type: s.Type, Title: clipText(s.Title, tvGuideTextChars),
		SeriesTitle: clipText(s.SeriesTitle, tvGuideTextChars), SeasonNumber: s.SeasonNumber, EpisodeNumber: s.EpisodeNumber,
		Year: s.Year, Runtime: s.Runtime, ContentRating: clipText(s.ContentRating, tvGuideLabelChars),
		Genres:      clipList(s.Genres[:min(len(s.Genres), tvSummaryGenres)]),
		Overview:    clipText(s.Overview, tvSummaryOverviewChars),
		BackdropURL: tvSummaryURL(s.BackdropURL), PosterURL: tvSummaryURL(s.PosterURL), LogoURL: tvSummaryURL(s.LogoURL),
		BackdropIsEpisodeStill: s.BackdropIsEpisodeStill,
	}
	if s.SeriesID != "" {
		out.SeriesID = new(ID(s.SeriesID))
	}
	// A placeholder stands in for an image that is on its way, so it goes
	// with a URL or not at all.
	if out.BackdropURL != "" && len(s.BackdropThumbhash) <= tvSummaryHashChars {
		out.BackdropThumbhash = s.BackdropThumbhash
	}
	if out.PosterURL != "" && len(s.PosterThumbhash) <= tvSummaryHashChars {
		out.PosterThumbhash = s.PosterThumbhash
	}
	return out
}

func tvSummaryURL(url string) string {
	if len(url) > tvSummaryURLBytes {
		return ""
	}
	return url
}

// tvProgramSummaries reads and renders the summaries of the catalog items
// itemIDs name for the scope's profile.
func tvProgramSummaries(ctx context.Context, service TVViewerService, scope access.Scope, itemIDs []string, art imagesize.Request) (map[string]TVProgramSummary, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	found, err := service.TVProgramSummaries(ctx, scope, itemIDs, art)
	if err != nil {
		return nil, err
	}
	out := make(map[string]TVProgramSummary, len(found))
	for id, summary := range found {
		out[id] = tvProgramSummaryOf(summary)
	}
	return out, nil
}

// artworkCursorFilter binds a cursor to the artwork sizes its page was
// rendered at.
func (q ArtworkQuery) artworkCursorFilter() string {
	return "&image_size=" + q.ImageSize + q.widthsCursorFilter()
}
