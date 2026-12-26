package apiv2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVViewerService is what the TV viewer routes answer from: one profile's
// projection of the server's channels (*handlers.TVViewerHandler). Every
// method takes the request's scope and answers, or writes, for its profile;
// none reads the server's lineup. A channel, collection or program outside the
// projection is tv.ErrNotFound, whether or not it exists.
type TVViewerService interface {
	// TVCollections answers the collections the scope's profile is shown and
	// how many of the channels it lists none of them holds, from one read of
	// its lineup.
	TVCollections(ctx context.Context, scope access.Scope, query tv.CollectionQuery) (collections []tv.VisibleCollection, lineupRevision string, uncollected int, err error)
	// TVChannelPage answers the page of the channels query lists that at
	// opens, at most limit; where in the list it starts; how many the list
	// holds; and the lineup revision. The page may be the cached lineup's
	// own: the caller copies what it changes.
	TVChannelPage(ctx context.Context, scope access.Scope, query tv.ChannelQuery, at tv.ListPosition, limit int) (
		channels []tv.VisibleChannel, offset, total int, revision tv.PageRevision, err error)
	// TVGroups lists the groups of the channels the scope's profile lists,
	// by name, each with its count for that profile.
	TVGroups(ctx context.Context, scope access.Scope) (groups []tv.VisibleGroup, lineupRevision string, err error)
	TVChannel(ctx context.Context, scope access.Scope, channelID string) (tv.VisibleChannel, error)
	TVGuidePage(ctx context.Context, scope access.Scope, query tv.GuideQuery) (tv.GuidePage, error)
	TVProgram(ctx context.Context, scope access.Scope, programID string) (tv.VisibleProgram, error)
	// TVTune answers what the scope's profile gets on a channel at at.
	TVTune(ctx context.Context, scope access.Scope, channelID string, at time.Time) (tv.Tune, error)
	// TVSetFavorite marks a channel as the scope's profile's favorite, or
	// takes the mark away. Marking a channel outside the projection is
	// tv.ErrNotFound; unmarking is not checked against it.
	TVSetFavorite(ctx context.Context, scope access.Scope, channelID string, favorite bool) error
	// TVSetCollectionHidden hides a collection from the scope's profile's
	// own lists, or shows it again, under the same rule.
	TVSetCollectionHidden(ctx context.Context, scope access.Scope, collectionID string, hidden bool) error
	// TVTimezone is the IANA time zone the scope's profile reads the guide
	// in: its tv.timezone setting, UTC when it has none.
	TVTimezone(ctx context.Context, scope access.Scope) string
	// TVOnNow answers what the scope's profile's listed channels have on air
	// at query.At and what follows, a page of channels at a time.
	TVOnNow(ctx context.Context, scope access.Scope, query tv.OnNowQuery) (tv.OnNowPage, error)
	// TVProgramSummaries describes the catalog items itemIDs name as the
	// catalog shows them to the scope's profile, keyed by item id, with
	// artwork at the size art asks for. An item the catalog would not show
	// the profile has no entry.
	TVProgramSummaries(ctx context.Context, scope access.Scope, itemIDs []string, art imagesize.Request) (map[string]tv.ProgramSummary, error)
	// SignTVChannelLogos signs the logos of channels, a page of
	// TVChannelPage, in place. The list leaves them unsigned: a lineup of
	// tens of thousands of live channels would otherwise sign them all for
	// a page of 500.
	SignTVChannelLogos(ctx context.Context, channels []tv.VisibleChannel)
}

// TVChannel is a channel as the acting profile sees it. Its identity is id:
// number is a display string that two channels can share.
//
// The TV types follow the contract's rule for optional text: a member the
// channel or program has no value for is absent, never an empty string
// (number, callsign, content_rating here; subtitle, rating and description
// on TVProgram). id, name, mode and a program's title are required and
// always present.
type TVChannel struct {
	ID              ID              `json:"id" doc:"The channel's identity. Key favorites, the last channel and caches by it. favorite and listed are the acting profile's, so a cached channel belongs to the profile it was read for"`
	Number          string          `json:"number,omitempty" doc:"Display number such as 5 or 5.1, when the channel has one. Not unique and never a key" example:"5.1"`
	Name            string          `json:"name" doc:"Display name; data, not translated" example:"Movies"`
	Callsign        string          `json:"callsign,omitempty" doc:"Short station name, when the channel has one"`
	Mode            string          `json:"mode" enum:"scheduled,live" doc:"How the channel plays. scheduled: the server lays library files on a timeline and tuning starts ordinary playback partway through a file. live: a channel ingested from a source"`
	Tags            []string        `json:"tags" doc:"The administrator's tags; empty, never null"`
	ContentRating   string          `json:"content_rating,omitempty" doc:"The channel's own content rating, when it has one"`
	Group           string          `json:"group,omitempty" doc:"The group the channel's source puts it in, as listTVGroups names it; data, not translated. Absent when it is in none, and on every scheduled channel" example:"News"`
	Color           string          `json:"color,omitempty" enum:"red,orange,amber,green,teal,cyan,blue,indigo,purple,pink,slate" doc:"The channel's color, when an administrator gave it one: a name, drawn by each client from its own theme, for the channel's tile, its monogram when it has no logo, and accents. Treat a name the client does not know as absent"`
	LogoURL         string          `json:"logo_url,omitempty" format:"uri-reference" doc:"The channel's logo: the one an administrator uploaded, a WebP image at most 300 pixels wide; else, on a live channel, the logo its source names, which this server fetches, keeps and serves itself (getTVChannelLogo: WebP, a w query parameter picks 64, 128 or 256 pixels, 256 by default; the first request may answer 503 with Retry-After while the server fetches it). Either way transparency is kept, so draw it on a ground that suits both dark and light art. Signed, short-lived, like catalog artwork: read it again with the channel rather than storing it. Absent when the channel has none or its logo could not be had; draw the channel's number or the first letters of its name on its color instead"`
	LogoTone        string          `json:"logo_tone,omitempty" enum:"light,dark" doc:"What a live source's logo's art is, as this server judged it when it rendered the logo: light art on a clear ground goes on a dark plate, dark art on a light one. Absent when the logo brings its own ground, is neither, is an uploaded logo, or has not been rendered yet; a client may then judge it from the logo's pixels where it can read them"`
	OnScreenLogo    *TVOnScreenLogo `json:"on_screen_logo,omitempty" doc:"How the player draws on_screen_logo_url over a scheduled channel's picture. Absent when it draws none: the administrator turned it off, or the channel has no image to draw. The tv.on_screen_logos setting of the profile or its device turns it off for a viewer"`
	OnScreenLogoURL string          `json:"on_screen_logo_url,omitempty" format:"uri-reference" doc:"The image to draw as on_screen_logo says, present exactly with it: one an administrator uploaded for that, at most 500 pixels wide, else the channel's logo. Signed and short-lived as logo_url is"`
	Unplayable      string          `json:"unplayable,omitempty" enum:"unsupported" doc:"Present on a live channel no viewer can play now. unsupported: the server found its stream to be of a kind it cannot play, as startTVLiveSession answers with 422 tv_unsupported_source. The channel stays in every list, and the member goes away when the server forgets or changes that finding: after 24 hours, when a refresh finds the channel's entry changed, or when an administrator refreshes its source. Mark the channel; do not hide it. A client that meets a value it does not know treats the channel as unplayable for a reason it cannot name"`
	Favorite        bool            `json:"favorite" doc:"Whether the acting profile marked the channel as a favorite"`
	Listed          bool            `json:"listed" doc:"Whether the channel appears in the profile's regular lists. An unlisted channel can still be read and tuned by id when access allows."`
	Personal        bool            `json:"personal,omitempty" doc:"True for a personal channel owned by the acting profile."`
	Hidden          bool            `json:"hidden,omitempty" doc:"True when the profile hid this individual server channel. This choice persists while all server channels are hidden."`
	ServerHidden    bool            `json:"server_hidden,omitempty" doc:"True when the profile turned off all server channels and this is a server channel."`
	Matched         *TVSearchMatch  `json:"matched,omitempty" doc:"Present exactly on a list read with q: what the search found the channel by"`
}

// TVSearchMatch is what a search found a channel by.
type TVSearchMatch struct {
	By             string   `json:"by" enum:"channel,program,upcoming" doc:"channel: its name, call sign or number. program: the title of what it has on air. upcoming: the title of a program that starts within the next 24 hours. A channel appears once, by the first match. Personal channels come first in their usual order. Server channels follow in order of channel, program and upcoming matches. Upcoming matches are ordered by start time. A client that meets a value it does not know shows the channel without the reason"`
	ProgramTitle   string   `json:"program_title,omitempty" doc:"With by program or upcoming: the title of the program the search found, as the acting profile may see it; data, not translated. Show it under the channel's name: it says why the channel is in the list. Absent with by channel" example:"Morning News"`
	ProgramID      *ID      `json:"program_id,omitempty" doc:"With by program or upcoming: the program the search found, as getTVProgram reads it. With upcoming it is the channel's soonest program that answers the search"`
	ProgramStartAt *Instant `json:"program_start_at,omitempty" doc:"With by program or upcoming: when that program starts"`
	ProgramEndAt   *Instant `json:"program_end_at,omitempty" doc:"With by program or upcoming: when that program ends"`
}

// TVChannelList is the acting profile's channel list.
type TVChannelList struct {
	Collection[TVChannel]
	LineupRevision string `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup. It changes when anything the profile sees of its channels and collections changes, and says nothing about another profile's"`
	TVListState
}

// TVChannelListInput is the listTVChannels query.
type TVChannelListInput struct {
	TVListFilter
	Manage     bool   `query:"manage" doc:"List all server channels the acting profile can access, including unlisted channels. Supports hidden_only, paging and search by channel name, call sign or number with q."`
	HiddenOnly bool   `query:"hidden_only" doc:"With manage=true, list only server channels the profile hid individually."`
	Limit      int    `query:"limit" minimum:"1" maximum:"500" default:"500" doc:"Page size; default and maximum 500" example:"500"`
	Cursor     string `query:"cursor" doc:"Opaque cursor from page.next_cursor or position.previous_cursor; absent for the first page" example:"eyJpIjo1MDB9"`
}

// sortLineup names lineup order in a cursor's scope.
const sortLineup = "lineup"

const (
	opListTVChannels = "listTVChannels"
	// tvChannelsPageSize is the default and largest channel list page.
	tvChannelsPageSize = 500
)

// TVChannelListOutput is the listTVChannels response.
type TVChannelListOutput struct {
	Body TVChannelList
}

// TVChannelInput names one channel.
type TVChannelInput struct {
	ChannelID string `path:"channel_id" doc:"A channel id from the channel list or the guide"`
}

// TVChannelOutput is the getTVChannel response.
type TVChannelOutput struct {
	Body TVChannel
}

func tvChannelOf(c tv.VisibleChannel, now time.Time) TVChannel {
	mode := tv.ModeLive
	if c.SourceID == tv.ScheduledSourceID {
		mode = tv.ModeScheduled
	}
	unplayable := ""
	if c.UnplayableAt(now) {
		unplayable = "unsupported"
	}
	onScreen, onScreenURL := tvShownLogoOf(c)
	return TVChannel{
		ID: ID(c.ID), Number: c.Number, Name: c.Name, Callsign: c.Callsign, Mode: string(mode),
		Tags: NonNil(c.Tags), ContentRating: c.ContentRating, Favorite: c.Favorite, Listed: c.Listed,
		Personal: c.Personal, Hidden: c.Hidden, ServerHidden: c.ServerHidden,
		Color: c.Color, LogoURL: c.LogoURL, LogoTone: c.LogoTone, Group: c.Group,
		Unplayable: unplayable, OnScreenLogo: onScreen, OnScreenLogoURL: onScreenURL,
		Matched: tvSearchMatchOf(c.Match),
	}
}

// tvSearchMatchOf is what a search found a channel by; nil for a list that
// searched nothing.
func tvSearchMatchOf(m *tv.SearchMatch) *TVSearchMatch {
	if m == nil {
		return nil
	}
	if !m.Program && !m.Upcoming {
		return &TVSearchMatch{By: "channel"}
	}
	out := &TVSearchMatch{By: "program", ProgramTitle: m.ProgramTitle, ProgramID: new(ID(m.ProgramID)),
		ProgramStartAt: new(NewInstant(m.StartAt)), ProgramEndAt: new(NewInstant(m.EndAt))}
	if m.Upcoming {
		out.By = "upcoming"
	}
	return out
}

// tvViewer returns the viewer service and the request's scope. A request
// that resolved no scope names no profile, which sees nothing.
func (reg *Registry) tvViewer(ctx context.Context) (TVViewerService, access.Scope, *Problem) {
	if reg.deps.TVViewer == nil {
		return nil, access.Scope{}, unavailable(tvDomain)
	}
	scope, _ := scopeFrom(ctx)
	return reg.deps.TVViewer, scope, nil
}

// now is the server's clock.
func (reg *Registry) now() time.Time {
	if reg.deps.Now != nil {
		return reg.deps.Now()
	}
	return time.Now()
}

// tvViewerProblem renders a viewer read's failure. what is the thing asked
// for by id. Whatever is outside the profile's projection, existing or not,
// is the one not-found problem.
func tvViewerProblem(err error, what string) *Problem {
	if errors.Is(err, tv.ErrNotFound) {
		return NewProblem(TypeNotFound, what+" not found.")
	}
	return serviceProblem(err)
}

// tvReadOperation declares a TV viewer read that names something by id and
// so can answer 404.
func (reg *Registry) tvReadOperation(path, id, summary string, notFound bool) Operation {
	op := humaOp(http.MethodGet, Prefix+path, id, "tv", summary)
	if notFound {
		op.Errors = []int{http.StatusNotFound}
	}
	return withOrigins(reg.tvOperation(op), grantedCatalogRead)
}

func registerTVChannels(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	list := reg.tvReadOperation("/tv/channels", opListTVChannels,
		"List the channels the acting profile sees, in lineup order or the order of the collection asked for, at most 500 a page. Follow page.next_cursor until page.has_more is false, including for scheduled channels. Every page of one read is of one lineup: a cursor cut from a lineup that has since changed answers 400 invalid_cursor, and the client starts again from the first page. A profile that is allowed no channel gets an empty list. A collection the profile is not shown answers 404. group keeps one group's channels (listTVGroups); a name that is no group of the profile's gives an empty list, not 404. mode keeps the scheduled or the live channels.", true)
	list.Errors = append(list.Errors, http.StatusBadRequest)
	Register(reg, list,
		func(ctx context.Context, in *TVChannelListInput) (*TVChannelListOutput, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			query := in.channels()
			query.Manage, query.HiddenOnly = in.Manage, in.HiddenOnly
			at, p := in.opening(query, in.Cursor)
			if p != nil {
				return nil, p
			}
			var filter cursorFilter
			in.addTo(&filter)
			if in.Manage {
				filter.add("manage", "true")
			}
			if in.HiddenOnly {
				filter.add("hidden_only", "true")
			}
			pager, p := newTVListPager(ctx, cursors, opListTVChannels, filter, in.Cursor)
			if p != nil {
				return nil, p
			}
			limit := in.Limit
			if limit <= 0 {
				limit = tvChannelsPageSize
			}
			page, offset, total, revision, err := service.TVChannelPage(ctx, scope, query, pager.at(at), limit)
			if err != nil {
				return nil, tvListProblem(err, "TV collection")
			}
			if p := pager.changed(revision, total); p != nil {
				return nil, p
			}
			state, next, p := pager.state(revision, offset, len(page), total, tvListCursor{})
			if p != nil {
				return nil, p
			}
			// The list may be a cached lineup's own: the page is signed in a
			// copy.
			page = slices.Clone(page)
			service.SignTVChannelLogos(ctx, page)
			items, now := make([]TVChannel, 0, len(page)), reg.now()
			for _, channel := range page {
				items = append(items, tvChannelOf(channel, now))
			}
			return &TVChannelListOutput{Body: TVChannelList{Collection: Paginated(items, next), LineupRevision: revision.Lineup, TVListState: state}}, nil
		})

	Register(reg, reg.tvReadOperation("/tv/channels/{channel_id}", "getTVChannel",
		"Read one channel the acting profile may see, listed or not. A channel outside the profile's projection answers 404, the same as one that does not exist.", true),
		func(ctx context.Context, in *TVChannelInput) (*TVChannelOutput, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			channel, err := service.TVChannel(ctx, scope, in.ChannelID)
			if err != nil {
				return nil, tvViewerProblem(err, "TV channel")
			}
			return &TVChannelOutput{Body: tvChannelOf(channel, reg.now())}, nil
		})
}
