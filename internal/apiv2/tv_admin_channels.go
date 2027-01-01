package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// AdminTVChannelSchedule is what the server knows of a channel's stored
// timeline. It changes as timelines are built, without the channel's etag
// changing.
type AdminTVChannelSchedule struct {
	BuiltAt        *Instant `json:"built_at,omitempty" doc:"When the timeline was last built from the channel's current schedule rule. Absent for a channel with no rule, and for one whose rule was put and has not been built yet"`
	CandidateCount *int     `json:"candidate_count,omitempty" minimum:"0" maximum:"50000" doc:"How many files the rule's selector matched at that build, counted up to the 50,000 a channel schedules from. Absent with built_at"`
	HorizonAt      *Instant `json:"horizon_at,omitempty" doc:"When the last stored slot ends: how far ahead the timeline reaches. Absent when the channel has no slot"`
}

// AdminTVChannel is a channel as an administrator edits it: the server's one
// lineup, not a profile's projection of it. Its etag validates the channel
// together with its schedule rule, and nothing else: schedule and
// collection_ids are read with the channel and change without it.
type AdminTVChannel struct {
	ID                      ID                     `json:"id"`
	ETag                    string                 `json:"etag" doc:"Validator of the channel and its schedule rule. Send it as If-Match, or as an item's etag in a bulk edit"`
	Number                  string                 `json:"number,omitempty" doc:"Display number such as 5 or 5.1, when the channel has one. Not unique and never a key" example:"5.1"`
	SharesNumber            bool                   `json:"shares_number,omitempty" doc:"On listAdminTVChannels alone: true when this channel and another that is on, each with its source on, have the same number. Absent otherwise. Not covered by etag"`
	Name                    string                 `json:"name" doc:"Display name; data, not translated" example:"Movies"`
	Callsign                string                 `json:"callsign,omitempty" doc:"Short station name, when the channel has one"`
	Mode                    string                 `json:"mode" enum:"scheduled,live" doc:"How the channel plays. Only scheduled channels can be created here"`
	Enabled                 bool                   `json:"enabled" doc:"False keeps the channel out of every profile's lineup and stops its timeline being built"`
	Tags                    []string               `json:"tags" doc:"The administrator's tags; empty, never null"`
	ContentRating           string                 `json:"content_rating,omitempty" doc:"The channel's own content rating, when it has one. It hides the channel from a profile whose rating ceiling does not admit it"`
	Color                   string                 `json:"color,omitempty" enum:"red,orange,amber,green,teal,cyan,blue,indigo,purple,pink,slate" doc:"The channel's color, when it has one. A name, not a value: each client draws it from its own theme"`
	LogoURL                 string                 `json:"logo_url,omitempty" format:"uri-reference" doc:"The channel's logo as viewers get it, when one was uploaded with putAdminTVChannelLogo. Presigned, short-lived"`
	ScheduleRule            *AdminTVScheduleRule   `json:"schedule_rule,omitempty" doc:"What the channel plays. Absent until a rule is put; such a channel has nothing on air"`
	Schedule                AdminTVChannelSchedule `json:"schedule" doc:"The state of the channel's stored timeline. Not covered by etag"`
	CollectionIDs           []ID                   `json:"collection_ids" doc:"The TV collections that list the channel, in id order; empty, never null. Changed with replaceAdminTVCollectionChannels and not covered by etag"`
	GuideMinDurationSeconds int                    `json:"guide_min_duration_seconds" minimum:"0" maximum:"3600" doc:"The shortest program the channel's guide row shows by itself, in seconds. A run of consecutive programs each shorter than this reads as one block in getTVGuide. 0 turns that off; a new channel gets 300" example:"300"`
	ProgramKind             string                 `json:"program_kind,omitempty" enum:"movie,series,sports,news,kids,music,documentary,shopping,none" doc:"The kind an administrator set for every program on the channel, over what the library, the guide or the server says. none: its programs have no kind. Absent: each program's kind is worked out"`
	OnScreenLogo            *TVOnScreenLogo        `json:"on_screen_logo,omitempty" doc:"How the logo shows over a scheduled channel's picture, as an administrator last set it, on or off; absent when never set, and on a live channel"`
	OnScreenLogoURL         string                 `json:"on_screen_logo_url,omitempty" format:"uri-reference" doc:"The image uploaded to show over the picture in place of the logo; absent when the logo shows. putAdminTVChannelOnScreenLogo sets it"`
	Live                    *AdminTVChannelLive    `json:"live,omitempty" doc:"Where a live channel comes from; absent for a scheduled one. A live channel plays its source's stream: it has no schedule_rule, and its name, number, callsign, color and logo are what an administrator edits of it"`
	CreatedAt               Instant                `json:"created_at"`
	UpdatedAt               Instant                `json:"updated_at"`
}

// AdminTVChannelOnAir is what a scheduled channel has on now.
type AdminTVChannelOnAir struct {
	Program     *AdminTVOnAirProgram `json:"program,omitempty" doc:"The program on air; absent when nothing is"`
	ViewerCount int                  `json:"viewer_count" doc:"How many playback sessions are playing the program on this channel, on every server. A play does not name its channel: with the same title on another channel at the same time it counts for the one whose position is nearer, and for both when they are at the same position"`
}

// AdminTVOnAirProgram is a scheduled channel's program on air.
type AdminTVOnAirProgram struct {
	ID       ID      `json:"id"`
	Title    string  `json:"title"`
	Subtitle string  `json:"subtitle,omitempty" doc:"An episode's own title"`
	StartAt  Instant `json:"start_at"`
	EndAt    Instant `json:"end_at"`
}
type AdminTVChannelOnAirOutput struct{ Body AdminTVChannelOnAir }

// AdminTVChannelLive is where a live channel comes from, and which of its
// values an administrator set over the source's.
type AdminTVChannelLive struct {
	Source           AdminTVChannelLiveSource `json:"source"`
	Present          bool                     `json:"present" doc:"False once the source stops listing the channel: it is out of every lineup until a refresh lists it again"`
	SourceName       string                   `json:"source_name,omitempty" doc:"What the source last called the channel. Setting name back to it hands the name back to the source"`
	SourceNumber     string                   `json:"source_number,omitempty" doc:"The number the source last gave the channel. While the source numbers in source mode, setting number back to it hands the number back; in list_order, clearing number hands it back to list order, and the next refresh numbers it; in ignore, the source gives none"`
	SourceGroup      string                   `json:"source_group,omitempty" doc:"The group the source puts the channel in, as it names it; absent for none"`
	NameOverridden   bool                     `json:"name_overridden" doc:"True when an administrator named the channel; a refresh then leaves the name"`
	NumberOverridden bool                     `json:"number_overridden" doc:"True when an administrator numbered the channel; a refresh then leaves the number"`
	SourceLogoURL    string                   `json:"source_logo_url,omitempty" format:"uri-reference" doc:"The logo the source names for the channel, as the server serves it, when it names one. logo_url, when present, is an uploaded logo that stands in for it; deleteAdminTVChannelLogo goes back to this one. A source names no callsign or color: those a live channel has only as an administrator set them, and null clears them"`
}

// AdminTVChannelLiveSource is the live source a channel comes from.
type AdminTVChannelLiveSource struct {
	ID         ID     `json:"id"`
	Name       string `json:"name"`
	Enabled    bool   `json:"enabled" doc:"False keeps every channel of the source out of every lineup"`
	NumberMode string `json:"number_mode" enum:"source,ignore,list_order" doc:"How the source numbers its channels, as AdminTVSource.number_mode"`
}

// AdminTVChannelWritten is a channel after an edit, with what the edit found
// about its timeline.
type AdminTVChannelWritten struct {
	AdminTVChannel
	NumberInUse  bool                `json:"number_in_use" doc:"True when the write gave the channel a number another channel has. Numbers are labels, so the write is stored; this is something to tell the administrator, not a refusal"`
	NumberUsedBy []AdminTVChannelRef `json:"number_used_by" maxItems:"20" doc:"With number_in_use: the other channels that have this channel's number, oldest first, at most 20. Empty otherwise, never null"`
	Warnings     []string            `json:"warnings" enum:"selector_matches_nothing,schedule_not_built,selector_truncated,schedule_capped" doc:"What the write found about the channel's timeline that is not an error; empty, never null. selector_matches_nothing: no file in the library matches the rule now, so the channel has nothing on air. schedule_not_built: the timeline was not rebuilt before the answer, because the rebuild failed, ran out of time, or the server was already rebuilding as many timelines as it does at once; a background run builds it once TV channels and the channel are turned on. selector_truncated: the rule matches more than 50,000 files, and the rest are left out. schedule_capped: the files are so short that the timeline stops 20,000 slots ahead, before the end of its 14-day window; later runs move it on"`
}

// AdminTVChannelCreate creates a scheduled channel.
type AdminTVChannelCreate struct {
	Name                    string                   `json:"name" minLength:"1" maxLength:"200" doc:"Display name"`
	Number                  *string                  `json:"number,omitempty" minLength:"1" maxLength:"16" doc:"A number viewers can enter: 5, 5.1 or 5-2. Anything else answers 422"`
	Callsign                *string                  `json:"callsign,omitempty" minLength:"1" maxLength:"32"`
	ContentRating           *string                  `json:"content_rating,omitempty" minLength:"1" maxLength:"32"`
	Tags                    *[]string                `json:"tags,omitempty" maxItems:"20" doc:"At most 20 distinct tags of at most 50 characters"`
	Enabled                 *bool                    `json:"enabled,omitempty" doc:"True when omitted"`
	Color                   *string                  `json:"color,omitempty" enum:"red,orange,amber,green,teal,cyan,blue,indigo,purple,pink,slate" doc:"The channel's color; none when omitted"`
	GuideMinDurationSeconds *int                     `json:"guide_min_duration_seconds,omitempty" minimum:"0" maximum:"3600" doc:"The shortest program the guide shows by itself, in seconds; 0 turns merging off. 300 when omitted"`
	ProgramKind             *string                  `json:"program_kind,omitempty" enum:"movie,series,sports,news,kids,music,documentary,shopping,none" doc:"The kind of every program on the channel; worked out for each when omitted"`
	OnScreenLogo            *TVOnScreenLogo          `json:"on_screen_logo,omitempty" doc:"How the logo shows over the picture; off when omitted"`
	AutoNumber              *bool                    `json:"auto_number,omitempty" doc:"Give a channel that names no number the next free one. False when createAdminTVChannel omits it, true when a draft of bulkCreateAdminTVChannels does"`
	ScheduleRule            *AdminTVScheduleRuleBody `json:"schedule_rule,omitempty" doc:"What the channel plays, as putAdminTVScheduleRule takes it, without replace_program_id. Omitted, the channel has no rule and nothing on air"`
	CollectionIDs           *[]AdminTVID             `json:"collection_ids,omitempty" maxItems:"200" doc:"The TV collections that list the channel; it joins each at its end. Each collection once"`
}

// AdminTVChannelPatch changes the members it carries. number, callsign,
// content_rating, color and program_kind are cleared by an explicit null.
type AdminTVChannelPatch struct {
	Name                    *string         `json:"name,omitempty" minLength:"1" maxLength:"200"`
	Number                  *string         `json:"number,omitempty" nullable:"true" minLength:"1" maxLength:"16" doc:"null clears it. A number viewers can enter: 5, 5.1 or 5-2. Anything else answers 422; a channel that already has other text keeps it until its number is changed"`
	Callsign                *string         `json:"callsign,omitempty" nullable:"true" minLength:"1" maxLength:"32" doc:"null clears it"`
	ContentRating           *string         `json:"content_rating,omitempty" nullable:"true" minLength:"1" maxLength:"32" doc:"null clears it"`
	Tags                    *[]string       `json:"tags,omitempty" maxItems:"20" doc:"Replaces the whole list"`
	Enabled                 *bool           `json:"enabled,omitempty"`
	Color                   *string         `json:"color,omitempty" nullable:"true" minLength:"1" maxLength:"16" doc:"One of red, orange, amber, green, teal, cyan, blue, indigo, purple, pink, slate; null clears it. Any other value answers 422"`
	GuideMinDurationSeconds *int            `json:"guide_min_duration_seconds,omitempty" minimum:"0" maximum:"3600" doc:"The shortest program the guide shows by itself, in seconds; 0 turns merging off"`
	ProgramKind             *string         `json:"program_kind,omitempty" nullable:"true" minLength:"1" maxLength:"16" doc:"The kind of every program on the channel: one of movie, series, sports, news, kids, music, documentary, shopping, none. null has each program's kind worked out again. Any other value answers 422"`
	OnScreenLogo            *TVOnScreenLogo `json:"on_screen_logo,omitempty" doc:"Replaces the whole object; enabled false turns it off and keeps the rest. A live channel answers 422"`
}

// The members of AdminTVChannelPatch an explicit null clears.
var adminTVChannelClearable = []string{"number", "callsign", "content_rating", "color", "program_kind"}

type AdminTVChannelOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVChannel
}
type AdminTVChannelWrittenOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVChannelWritten
}
type AdminTVChannelWrittenListOutput struct {
	Body Collection[AdminTVChannelWritten]
}
type AdminTVChannelGetInput struct {
	ChannelID string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
}
type AdminTVChannelIDInput struct {
	ChannelID   string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminTVChannelCreateInput struct {
	RawBody []byte
	Body    AdminTVChannelCreate
}
type AdminTVChannelUpdateInput struct {
	RawBody     []byte
	ChannelID   string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVChannelPatch
}

func adminTVChannelTag(ctx context.Context, channel tv.Channel) EntityTag {
	return RenderETag(adminTVScope(ctx, "admin-tv-channels"), channel.ID, channel.Revision)
}

func adminTVChannelOf(ctx context.Context, c tv.AdminChannel) AdminTVChannel {
	mode := tv.ModeLive
	if c.SourceID == tv.ScheduledSourceID {
		mode = tv.ModeScheduled
	}
	out := AdminTVChannel{
		ID: ID(c.ID), ETag: adminTVChannelTag(ctx, c.Channel).String(), Number: c.Number, SharesNumber: c.SharesNumber, Name: c.Name, Callsign: c.Callsign,
		Mode: string(mode), Enabled: c.Enabled, Tags: NonNil(c.Tags), ContentRating: c.ContentRating,
		Color: c.Color, LogoURL: c.LogoURL, GuideMinDurationSeconds: c.GuideMinSeconds,
		ProgramKind:  string(c.ProgramKind),
		OnScreenLogo: tvOnScreenLogoOf(c.OnScreenLogo), OnScreenLogoURL: c.OnScreenLogoURL,
		CollectionIDs: adminTVIDList(c.CollectionIDs),
		CreatedAt:     NewInstant(c.CreatedAt), UpdatedAt: NewInstant(c.UpdatedAt),
	}
	if l := c.Live; l != nil {
		out.Live = &AdminTVChannelLive{
			Source:  AdminTVChannelLiveSource{ID: ID(c.SourceID), Name: l.SourceName, Enabled: l.SourceEnabled, NumberMode: l.NumberMode},
			Present: c.Present, SourceName: l.Name, SourceNumber: l.Number, SourceGroup: c.SourceGroup, NameOverridden: l.NameOverridden,
			NumberOverridden: l.NumberOverridden, SourceLogoURL: c.SourceLogoURL,
		}
	}
	if c.HorizonAt != nil {
		out.Schedule.HorizonAt = new(NewInstant(*c.HorizonAt))
	}
	if c.Rule != nil {
		out.ScheduleRule = adminTVScheduleRuleOf(*c.Rule)
		if c.Rule.BuiltAt != nil {
			out.Schedule.BuiltAt = new(NewInstant(*c.Rule.BuiltAt))
			out.Schedule.CandidateCount = c.Rule.BuiltCandidates
		}
	}
	return out
}

func adminTVChannelWrittenOf(ctx context.Context, c tv.ChannelWrite) AdminTVChannelWritten {
	return AdminTVChannelWritten{AdminTVChannel: adminTVChannelOf(ctx, c.AdminChannel), Warnings: adminTVWarnings(c.Warnings),
		NumberInUse: c.NumberInUse, NumberUsedBy: adminTVChannelRefs(c.NumberUsedBy)}
}

// apply returns channel with the patch's members set. nulls names the members
// the request sent as an explicit null.
func (p AdminTVChannelPatch) apply(channel tv.Channel, nulls map[string]bool) tv.Channel {
	text := func(member string, value *string, into *string) {
		switch {
		case nulls[member]:
			*into = ""
		case value != nil:
			*into = *value
		}
	}
	text("name", p.Name, &channel.Name)
	text("number", p.Number, &channel.Number)
	text("callsign", p.Callsign, &channel.Callsign)
	text("content_rating", p.ContentRating, &channel.ContentRating)
	text("color", p.Color, &channel.Color)
	kind := string(channel.ProgramKind)
	text("program_kind", p.ProgramKind, &kind)
	channel.ProgramKind = programkind.Kind(kind)
	if p.OnScreenLogo != nil {
		channel.OnScreenLogo = new(tv.OnScreenLogo(*p.OnScreenLogo))
	}
	if p.GuideMinDurationSeconds != nil {
		channel.GuideMinSeconds = *p.GuideMinDurationSeconds
	}
	if p.Tags != nil {
		channel.Tags = *p.Tags
	}
	if p.Enabled != nil {
		channel.Enabled = *p.Enabled
	}
	return channel
}

const (
	opListAdminTVChannels = "listAdminTVChannels"
	adminTVChannelNoun    = "TV channel"
)

func registerAdminTVChannels(reg *Registry) {
	registerAdminTVChannelList(reg)

	// Not a conditional read: the validator covers the channel and its rule,
	// while the answer also reports the timeline's state and the collections
	// that list the channel, which change without it. A 304 judged by it
	// would vouch for members it does not cover.
	get := adminTVOperation(http.MethodGet, "/channels/{channel_id}", "getAdminTVChannel",
		"Read one TV channel with its schedule rule, the state of its timeline, the collections that list it, and the validator its writes take. The read is not conditional: the validator does not cover schedule or collection_ids.")
	get.Errors = append(get.Errors, http.StatusNotFound)
	Register(reg, get, func(ctx context.Context, in *AdminTVChannelGetInput) (*AdminTVChannelOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		channel, err := svc.GetAdminTVChannel(ctx, in.ChannelID)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		body := adminTVChannelOf(ctx, channel)
		return &AdminTVChannelOutput{ETag: body.ETag, Body: body}, nil
	})

	onAir := adminTVOperation(http.MethodGet, "/channels/{channel_id}/on-air", "getAdminTVChannelOnAir",
		"Read what a scheduled channel has on now and how many are watching it: what replace_program_id of putAdminTVScheduleRule would end. A server without this operation does not take that member. A live channel answers without a program; listAdminTVStreams has its viewers.")
	onAir.Errors = append(onAir.Errors, http.StatusNotFound)
	Register(reg, onAir, func(ctx context.Context, in *AdminTVChannelGetInput) (*AdminTVChannelOnAirOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		now, err := svc.AdminTVChannelOnAir(ctx, in.ChannelID)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		body := AdminTVChannelOnAir{ViewerCount: now.Viewers}
		if program := now.Program; program != nil {
			body.Program = &AdminTVOnAirProgram{ID: ID(program.ID), Title: program.Title, Subtitle: program.Subtitle,
				StartAt: NewInstant(program.StartAt), EndAt: NewInstant(program.EndAt)}
		}
		return &AdminTVChannelOnAirOutput{Body: body}, nil
	})

	registerAdminTVChannelWrites(reg)
}

func registerAdminTVChannelWrites(reg *Registry) {
	create := adminTVOperation(http.MethodPost, "/channels", "createAdminTVChannel",
		"Create a scheduled channel, in one write with its schedule rule and the collections that list it when the body carries them: all of it is stored or none. Without schedule_rule it has nothing on air until putAdminTVScheduleRule gives it a rule. A channel created on with a rule has its timeline built before the answer, within about 20 seconds; warnings says what the build found, or that it was left to a background run; number_in_use and number_used_by say when another channel has its number. Other kinds of channel cannot be created. A server holds at most 500 scheduled channels; one more answers 409. Works while TV channels are turned off.")
	create.DefaultStatus = http.StatusCreated
	create.Errors = append(create.Errors, http.StatusConflict)
	Register(reg, create, func(ctx context.Context, in *AdminTVChannelCreateInput) (*AdminTVChannelWrittenCreatedOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		draft, p := in.Body.draft(in.RawBody, locationBody, false)
		if p != nil {
			return nil, p
		}
		created, err := svc.CreateAdminTVChannels(ctx, []tv.ChannelDraft{draft}, false)
		if err != nil {
			return nil, adminTVDraftProblem(err, false)
		}
		body := adminTVChannelWrittenOf(ctx, created[0].ChannelWrite)
		return &AdminTVChannelWrittenCreatedOutput{Location: Prefix + "/admin/tv/channels/" + created[0].ID, ETag: body.ETag, Body: body}, nil
	})

	Register(reg, adminTVGuardedOperation(http.MethodPatch, "/channels/{channel_id}", "updateAdminTVChannel",
		"Change a TV channel; omitted members keep their values. Turning a channel on rebuilds its timeline before the answer, within about 20 seconds; warnings says what the rebuild found, or that it was left to a background run. Its schedule rule is changed with putAdminTVScheduleRule.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVChannelUpdateInput) (*AdminTVChannelWrittenOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			nulls, p := adminTVNulls(in.RawBody, locationBody, adminTVChannelClearable...)
			if p != nil {
				return nil, p
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, svc, in.ChannelID),
				func(current tv.AdminChannel) (tv.ChannelWrite, error) {
					out, err := svc.UpdateAdminTVChannels(ctx, []tv.Channel{in.Body.apply(current.Channel, nulls)})
					if err != nil {
						// One edit: the member it names is the body's own.
						if batch, ok := err.(*tv.BatchError); ok { //nolint:errorlint // the service returns it unwrapped
							err = batch.Err
						}
						return tv.ChannelWrite{}, err
					}
					return out[0], nil
				})
			if p != nil {
				return nil, p
			}
			body := adminTVChannelWrittenOf(ctx, updated)
			return &AdminTVChannelWrittenOutput{ETag: body.ETag, Body: body}, nil
		})

	Register(reg, adminTVGuardedOperation(http.MethodDelete, "/channels/{channel_id}", "deleteAdminTVChannel",
		"Delete a TV channel with its schedule rule and timeline. It leaves every collection that listed it, each of which gets a new validator, and every profile's favorites. To take a channel off the air and keep it, turn it off instead.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVChannelIDInput) (*struct{}, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, svc, in.ChannelID),
				func(current tv.AdminChannel) (struct{}, error) {
					return struct{}{}, svc.DeleteAdminTVChannel(ctx, current.ID, current.Revision)
				})
			if p != nil {
				return nil, p
			}
			return nil, nil
		})

	registerAdminTVChannelLogo(reg)
}

// loadAdminTVChannel is the load step of a guarded channel write.
func (reg *Registry) loadAdminTVChannel(ctx context.Context, svc AdminTVService, id string) func() (tv.AdminChannel, EntityTag, error) {
	return func() (tv.AdminChannel, EntityTag, error) {
		channel, err := svc.GetAdminTVChannel(ctx, id)
		if err != nil {
			return tv.AdminChannel{}, EntityTag{}, err
		}
		return channel, adminTVChannelTag(ctx, channel.Channel), nil
	}
}
