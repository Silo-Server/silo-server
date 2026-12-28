package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVProgram is one slot of a channel's timeline that the acting profile may
// play. The guide carries it compact; getTVProgram adds description and
// media_item_id. A slot the profile may not play is never a TVProgram: the
// guide shows its time as unavailable and getTVProgram answers 404.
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
	Year          int               `json:"year,omitempty" doc:"The release year. For a live channel's slot, the year its guide gives, on every read. For a scheduled slot, only on tuneTVChannel: the year of the item on air, the movie's or an episode's series', as the catalog shows it to the acting profile; the guide and getTVOnNow carry a scheduled slot's year in its summary instead. Absent when there is none" example:"1995"`
	IsLive        bool              `json:"is_live" doc:"Whether guide data marks the slot as a live broadcast"`
	IsNew         bool              `json:"is_new" doc:"Whether guide data marks the slot as a first airing"`
	IsPremiere    bool              `json:"is_premiere,omitempty" doc:"Whether guide data marks the slot as a premiere: a film's or a series' first showing, on this channel or anywhere. Absent when not"`
	StarRating    string            `json:"star_rating,omitempty" doc:"A live channel's slot only: the rating its guide gives, as a score out of a scale (\"7.5/10\", \"3.5/5\") or a bare number up to 10, written without spaces or trailing zeros; a guide's rating in any other form is left out" example:"7.5/10"`
	ImageURL      string            `json:"image_url,omitempty" format:"uri-reference" doc:"A live channel's slot only: the URL of the image its guide names for the program (a still or a poster), served by getTVProgramImage. Follow it; never build it. Signed for this response; absent when the guide names none. Draw the program without it while it answers 404 or 503"`
	Credits       []TVProgramCredit `json:"credits,omitempty" doc:"Only on getTVProgram, for a live channel's slot: the people its guide credits, in the guide's order, at most 10"`
	Language      string            `json:"language,omitempty" doc:"Only on getTVProgram, for a live channel's slot: the language its guide gives for the program, as the guide writes it: usually an ISO 639-1 code or a BCP 47 tag (\"en\", \"pt-BR\"), sometimes a language's name; not validated, data, not translated"`
	Description   string            `json:"description,omitempty" doc:"Only on getTVProgram, and only when the slot stores one. A scheduled slot stores none: take media_item_id from this response and read that item's description from the catalog"`
	MediaItemID   *ID               `json:"media_item_id,omitempty" doc:"For a slot of a scheduled channel: the catalog item it plays, an episode or a movie. On getTVProgram, on getTVOnNow, and in a guide read with include=summary, where it is the key of the slot's entry in summaries; a guide read without it leaves the member out. The catalog's item routes give the item's full description and artwork for the acting profile. tuneTVChannel answers the same value for the slot on air, beside file_id"`
}

// TVProgramCredit is one person a guide credits on a program.
type TVProgramCredit struct {
	Role string `json:"role" enum:"director,actor,writer,adapter,producer,composer,editor,presenter,commentator,guest" doc:"What the guide credits them as"`
	Name string `json:"name" doc:"Data, not translated"`
}

// TVProgramInput names one program.
type TVProgramInput struct {
	ProgramID string `path:"program_id" doc:"A program id from the guide"`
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
			body.Language = program.Language
			for _, c := range program.Credits {
				body.Credits = append(body.Credits, TVProgramCredit(c))
			}
			if program.MediaItemID != "" {
				body.MediaItemID = new(ID(program.MediaItemID))
			}
			return &TVProgramOutput{Body: body}, nil
		})
}
