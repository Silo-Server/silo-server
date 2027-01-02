package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// TVProgram is one slot of a channel's timeline that the acting profile may
// play. The guide carries it compact; getTVProgram adds its details. A slot
// the profile may not play is never a TVProgram: the guide shows its time as
// unavailable and getTVProgram answers 404.
type TVProgram struct {
	ID            ID                `json:"id"`
	ChannelID     ID                `json:"channel_id"`
	StartAt       Instant           `json:"start_at" doc:"When the slot starts; in a guide cell this can be before the cell's own start"`
	EndAt         Instant           `json:"end_at" doc:"When the slot ends; in a guide cell this can be after the cell's own end"`
	Title         string            `json:"title" doc:"The movie's or the series' title; data, not translated. With listing none it is the channel's name, for a client that does not read listing"`
	Listing       string            `json:"listing,omitempty" enum:"none" doc:"Absent for a program. none: a live channel's time that no guide listing covers. The channel plays as always, and the client says there are no listings. The time between two listed programs is one slot, however long it is, so a client merges nothing. Only a guide cell, getTVProgram, tuneTVChannel and getTVOnNow's now carry one; getTVOnNow's next and upcoming never do. Treat a value the client does not know as absent"`
	Kind          string            `json:"kind,omitempty" enum:"movie,series,sports,news,kids,music,documentary,shopping" doc:"What the program is, for coloring a guide and naming a program's type. From the library item a scheduled channel plays, a live channel's guide categories, the kind an administrator set for the channel, or else inferred. Absent when the server cannot tell; more values can be added, and a client treats one it does not know as absent"`
	KindInferred  bool              `json:"kind_inferred,omitempty" doc:"Whether the server worked kind out, from an episode number, the guide's texts and times or the channel's group or name, because nothing states it. Absent when not"`
	Subtitle      string            `json:"subtitle,omitempty" doc:"An episode's title, when the slot is an episode with one"`
	SeasonNumber  *int              `json:"season_number,omitempty"`
	EpisodeNumber *int              `json:"episode_number,omitempty"`
	Categories    []string          `json:"categories" doc:"Genres; empty, never null"`
	Rating        string            `json:"rating,omitempty" doc:"The slot's content rating, when it has one"`
	Year          int               `json:"year,omitempty" doc:"The release year. For a live channel's slot, the year its guide gives, on every read. For a scheduled slot, only on tuneTVChannel and getTVProgram: the year of the item on air, the movie's or an episode's series', as the catalog shows it to the acting profile; the guide and getTVOnNow carry a scheduled slot's year in its summary instead. getTVProgram answers it for both. Absent when there is none" example:"1995"`
	IsLive        bool              `json:"is_live" doc:"Whether guide data marks the slot as a live broadcast"`
	IsNew         bool              `json:"is_new" doc:"Whether guide data marks the slot as a first airing"`
	IsPremiere    bool              `json:"is_premiere,omitempty" doc:"Whether guide data marks the slot as a premiere: a film's or a series' first showing, on this channel or anywhere. Absent when not"`
	StarRating    string            `json:"star_rating,omitempty" doc:"A live channel's slot: the rating its guide gives. A scheduled slot, on getTVProgram only: the library's rating of the movie or the episode, out of 10. Written as a score out of a scale (\"7.5/10\", \"3.5/5\") or a bare number up to 10, written without spaces or trailing zeros; a guide's rating in any other form is left out" example:"7.5/10"`
	ImageURL      string            `json:"image_url,omitempty" format:"uri-reference" doc:"A live channel's slot only: the URL of the wide image its guide names for the program, served by getTVProgramImage: a still, else a backdrop, else the image the guide names without saying what it shows, which can be a poster. A scheduled slot's artwork is in its summary. Follow it; never build it. Signed for this response; absent when the guide names none. Draw the program without it while it answers 404 or 503"`
	PosterURL     string            `json:"poster_url,omitempty" format:"uri-reference" doc:"Only on getTVProgram, for a live channel's slot: the URL of the poster its guide names, served as image_url is and under the same rules. Absent when the guide names no image as a poster; a poster-shaped space then draws image_url"`
	IsRepeat      bool              `json:"is_repeat,omitempty" doc:"Only on getTVProgram, for a live channel's slot: whether guide data marks it as shown before. Absent when not"`
	AirDate       string            `json:"air_date,omitempty" format:"date" doc:"Only on getTVProgram: the day an episode first aired, from the guide or the library, when that gives a full date. Show it in place of year. Absent for anything that is not an episode" example:"2008-01-20"`
	ReleaseDate   string            `json:"release_date,omitempty" format:"date" doc:"Only on getTVProgram: the full date the guide or the library gives a program that is not an episode. A guide does not say what happened on it, so show year unless the program is a movie. Never with air_date" example:"1995-06-30"`
	Credits       []TVProgramCredit `json:"credits,omitempty" maxItems:"10" doc:"Only on getTVProgram: the people credited on the program, at most 10. For a live channel's slot those its guide credits, in the guide's order; for a scheduled slot those the library credits on the movie or the episode's series, directors first and then the cast in billing order, so an episode's guest actors can be missing"`
	Language      string            `json:"language,omitempty" doc:"Only on getTVProgram, for a live channel's slot: the language its guide gives for the program, as the guide writes it: usually an ISO 639-1 code or a BCP 47 tag (\"en\", \"pt-BR\"), sometimes a language's name; not validated, data, not translated"`
	Description   string            `json:"description,omitempty" doc:"Only on getTVProgram: the whole description, the guide's for a live channel's slot and the library's, in the profile's metadata language, for a scheduled one. Absent when there is none"`
	MediaItemID   *ID               `json:"media_item_id,omitempty" doc:"For a slot of a scheduled channel: the catalog item it plays, an episode or a movie. On getTVProgram, on getTVOnNow, and in a guide read with include=summary, where it is the key of the slot's entry in summaries; a guide read without it leaves the member out. The catalog's item routes give the item's full description and artwork for the acting profile. tuneTVChannel answers the same value for the slot on air, beside file_id"`
	Summary       *TVProgramSummary `json:"summary,omitempty" doc:"Only on getTVProgram, for a scheduled channel's slot: the catalog item it plays as the guide's summaries and getTVOnNow carry it, with its artwork. Absent when the catalog does not show the item to the acting profile; what this read takes from the library is absent with it"`
}

// TVProgramCredit is one person a guide credits on a program.
type TVProgramCredit struct {
	Role string `json:"role" enum:"director,actor,writer,adapter,producer,composer,editor,presenter,commentator,guest" doc:"What they are credited as"`
	Name string `json:"name" doc:"Data, not translated"`
	// Character is an actor's alone.
	Character string `json:"character,omitempty" doc:"Who an actor plays, when the guide or the library says. Data, not translated"`
}

// TVProgramInput names one program.
type TVProgramInput struct {
	ProgramID string `path:"program_id" doc:"A program id from the guide"`
	ArtworkQuery
}

// TVProgramOutput is the getTVProgram response.
type TVProgramOutput struct {
	Body TVProgram
}

// tvListingNone is TVProgram.Listing for time no guide listing covers.
const tvListingNone = "none"

// tvProgramOf is the compact form the guide carries of a program on channel.
func tvProgramOf(p tv.Program, channel tv.Channel) TVProgram {
	kind, inferred := p.Kind(channel)
	listing := ""
	if p.Origin == tv.ProgramOriginPlaceholder {
		listing = tvListingNone
	}
	return TVProgram{
		Listing: listing, Kind: string(kind), KindInferred: inferred,
		ID: ID(p.ID), ChannelID: ID(p.ChannelID), StartAt: NewInstant(p.StartAt), EndAt: NewInstant(p.EndAt),
		Title: p.Title, Subtitle: p.Subtitle, SeasonNumber: p.SeasonNumber, EpisodeNumber: p.EpisodeNumber,
		Categories: NonNil(p.Categories), Rating: p.Rating, IsLive: p.IsLive, IsNew: p.IsNew,
		Year: p.Year, IsPremiere: p.IsPremiere, StarRating: p.StarRating, ImageURL: p.ImageURL,
	}
}

// isTVEpisode reports whether a live channel's program is an episode: it has
// a season or episode number, or is of a series and has a title of its own.
// A film is none, though some guides number one.
func isTVEpisode(p TVProgram) bool {
	if p.Kind == string(programkind.Movie) {
		return false
	}
	return p.SeasonNumber != nil || p.EpisodeNumber != nil || p.Kind == string(programkind.Series) && p.Subtitle != ""
}

// setDate answers a program's full date, "" for none, as the one member that
// says what it is.
func (p *TVProgram) setDate(date string, episode bool) {
	if episode {
		p.AirDate = date
	} else {
		p.ReleaseDate = date
	}
}

// describe adds what the library says of the item a scheduled slot plays.
// What the slot itself carries stays.
func (p *TVProgram) describe(details tv.ProgramDetails) {
	p.Description, p.Year, p.StarRating = details.Overview, details.Year, details.StarRating
	p.setDate(details.Date, details.SeriesID != "")
	if p.Rating == "" {
		p.Rating = details.ContentRating
	}
	if len(p.Categories) == 0 {
		p.Categories = NonNil(details.Genres)
	}
	for _, c := range details.Credits {
		p.Credits = append(p.Credits, TVProgramCredit(c))
	}
	p.Summary = new(tvProgramSummaryOf(details.ProgramSummary))
}

func registerTVPrograms(reg *Registry) {
	Register(reg, reg.tvReadOperation("/tv/programs/{program_id}", "getTVProgram",
		"Read one program in full. A program the acting profile may not play, or on a channel outside its projection, answers 404, the same as one that does not exist.", true),
		func(ctx context.Context, in *TVProgramInput) (*TVProgramOutput, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			program, err := service.TVProgram(ctx, scope, in.ProgramID)
			if err != nil {
				return nil, tvViewerProblem(err, "TV program")
			}
			body := tvProgramOf(program.Program, program.Channel)
			body.Description = program.Description
			body.Language, body.IsRepeat, body.PosterURL = program.Language, program.PreviouslyShown, program.PosterURL
			body.setDate(program.Date, isTVEpisode(body))
			for _, c := range program.Credits {
				body.Credits = append(body.Credits, TVProgramCredit(c))
			}
			if program.MediaItemID != "" {
				body.MediaItemID = new(ID(program.MediaItemID))
				// A catalog read that fails leaves the details out; the
				// program is answered all the same, as a tune is.
				if details, err := service.TVProgramDetails(ctx, scope, program.MediaItemID, in.Artwork()); err == nil && details.MediaItemID != "" {
					body.describe(details)
				}
			}
			return &TVProgramOutput{Body: body}, nil
		})
}
