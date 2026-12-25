package apiv2

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A live source's channels as an administrator pages, filters and switches
// them: a source has no bound on how many channels it lists.

// AdminTVSourceChannelsInput asks for a page of a source's channels.
type AdminTVSourceChannelsInput struct {
	SourceID  string `path:"source_id" maxLength:"64"`
	ChannelID string `query:"channel_id" maxLength:"64" doc:"Only this lineup channel of the source"`
	Group     string `query:"group" maxLength:"2048" doc:"Keep the channels of this group, as source_group names it"`
	Ungrouped bool   `query:"ungrouped" doc:"Keep the channels the source puts in no group. It cannot be sent with group"`
	Enabled   string `query:"enabled" enum:"true,false" doc:"Keep the channels turned on (true) or off (false)"`
	Present   string `query:"present" enum:"true,false" doc:"Keep the channels the last refresh listed (true), or those it no longer lists (false)"`
	Matched   string `query:"matched" enum:"true,false" doc:"Keep the channels a guide maps, by override, guide id or name (true), or those none does (false)"`
	Match     string `query:"match" enum:"override,guide_id,name,none,shared_guide_id,off" doc:"Keep the channels whose guide.match is this: how a guide maps the channel, or why none does. Sent with a matched that contradicts it, it keeps none"`
	Playable  string `query:"playable" enum:"true,false" doc:"Keep the channels that can be played (true), or those with an unsupported_reason (false)"`
	Search    string `query:"q" maxLength:"200" doc:"Keep the channels whose name, source name, number, group or guide id holds this, compared without case"`
	Limit     int    `query:"limit" minimum:"1" maximum:"1000" default:"500" doc:"Page size; default 500, maximum 1000"`
	Cursor    string `query:"cursor" doc:"Opaque cursor from page.next_cursor, sent with the same filters"`
}

// adminTVSourceChannelAfter is where a page of a source's channels
// continues.
type adminTVSourceChannelAfter struct {
	ID string `json:"i"`
}

// AdminTVSourceGroup is one group of a source's channels.
type AdminTVSourceGroup struct {
	Name         string `json:"name" doc:"The group as the source names it (source_group of its channels); empty for the channels the source puts in no group"`
	ChannelCount int    `json:"channel_count" minimum:"1" doc:"Channels of the group, absent ones included"`
	PresentCount int    `json:"present_count" minimum:"0" doc:"Channels of the group the last refresh listed"`
	EnabledCount int    `json:"enabled_count" minimum:"0" doc:"Channels of the group turned on"`
}

// AdminTVSourceGroupsInput asks for a page of a source's groups.
type AdminTVSourceGroupsInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
	Limit    int    `query:"limit" minimum:"1" maximum:"1000" default:"500" doc:"Page size; default 500, maximum 1000"`
	Cursor   string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
	Q        string `query:"q" maxLength:"200" doc:"Only the groups whose name holds this text, whatever the case; a cursor continues only the search that made it. At most 200 bytes of UTF-8, since group names are bounded in bytes: a longer text is refused with 422"`
}
type AdminTVSourceGroupListOutput struct {
	Body Collection[AdminTVSourceGroup]
}

// AdminTVSourceGroupLookup selects groups for an edit preview.
type AdminTVSourceGroupLookup struct {
	Groups []string `json:"groups" minItems:"1" maxItems:"500" doc:"Exact source group names. An empty name selects ungrouped channels."`
}

type AdminTVSourceGroupLookupInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
	RawBody  []byte
	Body     AdminTVSourceGroupLookup
}

type AdminTVSourceGroupLookupResult struct {
	Groups []AdminTVSourceGroup `json:"groups" maxItems:"500" doc:"Existing groups in name order, each listed once."`
}

type AdminTVSourceGroupLookupOutput struct {
	Body AdminTVSourceGroupLookupResult
}

// adminTVSourceGroupAfter is where a page of a source's groups continues.
type adminTVSourceGroupAfter struct {
	Name string `json:"n"`
}

// AdminTVSourceChannelList is a page of a source's channels.
type AdminTVSourceChannelList struct {
	Collection[AdminTVSourceChannel]
	Matching *int `json:"matching,omitempty" minimum:"0" doc:"How many channels of the source the filters keep in all, on the first page only (a read without cursor)"`
}

// AdminTVSourceChannelFilter is the source channel list's filter in a body;
// each member is the list's query parameter of the same name. A member is
// sent with a value or left out: null and an empty text are refused, so that
// a filter never widens to the whole source by accident.
type AdminTVSourceChannelFilter struct {
	Search    string `json:"q,omitempty" minLength:"1" maxLength:"200" doc:"As the list's q"`
	Group     string `json:"group,omitempty" minLength:"1" maxLength:"2048" doc:"As the list's group"`
	Ungrouped bool   `json:"ungrouped,omitempty" doc:"As the list's ungrouped. It cannot be sent with group"`
	Enabled   *bool  `json:"enabled,omitempty" doc:"As the list's enabled"`
	Present   *bool  `json:"present,omitempty" doc:"As the list's present"`
	Matched   *bool  `json:"matched,omitempty" doc:"As the list's matched"`
	Match     string `json:"match,omitempty" enum:"override,guide_id,name,none,shared_guide_id,off" doc:"As the list's match"`
	Playable  *bool  `json:"playable,omitempty" doc:"As the list's playable"`
}

// AdminTVSourceChannelSwitch turns channels of one source on or off.
type AdminTVSourceChannelSwitch struct {
	Enabled    bool                        `json:"enabled" doc:"true turns the channels on, false off"`
	All        bool                        `json:"all,omitempty" doc:"Every channel of the source, absent ones included"`
	Groups     []string                    `json:"groups,omitempty" minItems:"1" maxItems:"500" doc:"The channels of these groups, as listAdminTVSourceGroups names them; an empty name is the channels in no group"`
	ChannelIDs []ID                        `json:"channel_ids,omitempty" minItems:"1" maxItems:"10000" doc:"These channels; an id that is not a channel of the source is passed over"`
	Filter     *AdminTVSourceChannelFilter `json:"filter,omitempty" doc:"The channels the filters of listAdminTVSourceChannels keep, at least one of them; the whole source is asked for with all"`
	Expected   *int                        `json:"expected_matched,omitempty" minimum:"0" doc:"With all, groups or filter: how many channels the caller believes the switch selects, the count it was shown. When it would select a different number now, as after a refresh that added channels, nothing is switched and the answer is 409 with errors[0].code count_changed, so that what is switched is what was shown. Not with channel_ids"`
}
type AdminTVSourceChannelSwitchInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
	RawBody  []byte
	Body     AdminTVSourceChannelSwitch
}

// AdminTVSourceChannelSwitchResult says what a switch did.
type AdminTVSourceChannelSwitchResult struct {
	Matched int `json:"matched" minimum:"0" doc:"Channels the switch selected"`
	Changed int `json:"changed" minimum:"0" doc:"Of those, the channels it turned on or off; the others already were"`
}
type AdminTVSourceChannelSwitchOutput struct {
	Body AdminTVSourceChannelSwitchResult
}

// adminTVTriState reads an enum:"true,false" query value; empty is nil.
func adminTVTriState(v string) *bool {
	if v == "" {
		return nil
	}
	b := v == strconv.FormatBool(true)
	return &b
}

// adminTVGuideMatch is the match a wire value names (adminTVGuideMappingOf).
func adminTVGuideMatch(v string) livetv.GuideMatch {
	if v == adminTVMatchSharedID {
		return livetv.GuideMatchSharedID
	}
	return livetv.GuideMatch(v)
}

// filter is the filter a switch's body names, read as the list's filters
// are. Its members were checked by adminTVSourceChannelFilterOf.
func (f AdminTVSourceChannelFilter) filter() livetv.SourceChannelFilter {
	out := livetv.SourceChannelFilter{Enabled: f.Enabled, Present: f.Present, Matched: f.Matched, Match: adminTVGuideMatch(f.Match),
		Playable: f.Playable, Search: f.Search}
	switch {
	case f.Group != "":
		out.Group = &f.Group
	case f.Ungrouped:
		out.Group = new("")
	}
	return out
}

// The members of a source switch's body and of its filter, as they are
// named (adminTVChannelSwitchMembers).
var (
	adminTVSourceSwitchMembers = jsonMemberNames(reflect.TypeFor[AdminTVSourceChannelSwitch]())
	adminTVSourceFilterMembers = jsonMemberNames(reflect.TypeFor[AdminTVSourceChannelFilter]())
)

// adminTVSourceChannelFilterOf reads a switch's filter from the body as it
// was sent, with the care switchAdminTVChannels takes: a member misspelled,
// sent twice or null, and a search of no words, are refused, never read as
// "no filter", so that a switch is never wider than what was asked.
func adminTVSourceChannelFilterOf(in *AdminTVSourceChannelSwitchInput) (*livetv.SourceChannelFilter, *Problem) {
	if in.Body.Filter == nil {
		return nil, nil //nolint:nilnil // the body names no filter, which another member may make up for
	}
	members, p := exactMembers(in.RawBody, locationBody, adminTVSourceSwitchMembers)
	if p != nil {
		return nil, p
	}
	if _, p := exactMembers(members["filter"], locationBody+".filter", adminTVSourceFilterMembers); p != nil {
		return nil, p
	}
	filter := in.Body.Filter
	switch {
	case filter.Search != "" && strings.TrimSpace(filter.Search) == "":
		return nil, validationProblem(locationBody+".filter.q", codeInvalid, "a search of no words; leave q out to search for nothing")
	case filter.Ungrouped && filter.Group != "":
		return nil, validationProblem(locationBody+".filter.ungrouped", codeInvalid, "group and ungrouped cannot be sent together")
	}
	return new(filter.filter()), nil
}

func registerAdminTVSourceChannels(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	channels := reg.adminTVLiveOperation(reg.hasSources, http.MethodGet, "/sources/{source_id}/channels", "listAdminTVSourceChannels",
		"List a live source's channels as an administrator maps them: what viewers get, what the source said last, and each channel's guide mapping. Paged, in the order the channels were added, at most 1000 a page: a source has no bound on how many channels it lists, so a client follows page.next_cursor until page.has_more is false. channel_id, group (or ungrouped), enabled, present, matched, match, playable and q narrow the list; a cursor is sent with the filters that made it, and the first page says how many channels they keep (matching). listAdminTVSourceGroups lists the groups with their counts, and switchAdminTVSourceChannels turns a whole source, some groups or some channels on or off at once. A channel's name, number and enabled flag are changed with updateAdminTVChannel and bulkUpdateAdminTVChannels, as a scheduled channel's are.",
		http.StatusNotFound, http.StatusBadRequest)
	Register(reg, channels, func(ctx context.Context, in *AdminTVSourceChannelsInput) (*AdminTVSourceChannelListOutput, error) {
		svc := reg.deps.AdminTVSources
		if in.Ungrouped && in.Group != "" {
			return nil, NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: "query.ungrouped", Code: codeInvalid, Detail: "group and ungrouped cannot be sent together"})
		}
		query := livetv.SourceChannelQuery{ChannelID: in.ChannelID, Limit: in.Limit, SourceChannelFilter: livetv.SourceChannelFilter{
			Enabled: adminTVTriState(in.Enabled), Present: adminTVTriState(in.Present), Matched: adminTVTriState(in.Matched),
			Match: adminTVGuideMatch(in.Match), Playable: adminTVTriState(in.Playable), Search: in.Search}}
		switch {
		case in.Group != "":
			query.Group = &in.Group
		case in.Ungrouped:
			query.Group = new("")
		}
		scope := CursorScope{OperationID: "listAdminTVSourceChannels", Security: adminTVScope(ctx, "source-channels"),
			Filter: in.SourceID + "\x00" + in.Group + "\x00" + strconv.FormatBool(in.Ungrouped) + "\x00" + in.Enabled + "\x00" + in.Present + "\x00" + in.Matched + "\x00" + in.Playable + "\x00" + in.Search,
			Sort:   "id", Tiebreaker: "id"}
		if in.ChannelID != "" {
			scope.Filter += "\x00" + in.ChannelID
		}
		if in.Match != "" {
			scope.Filter += "\x00match=" + in.Match
		}
		if in.Cursor != "" {
			var after adminTVSourceChannelAfter
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
			query.After = after.ID
		}
		page, err := svc.ListSourceChannelPage(ctx, in.SourceID, query)
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		items := make([]AdminTVSourceChannel, 0, len(page.Channels))
		for _, channel := range page.Channels {
			items = append(items, adminTVSourceChannelOf(ctx, channel))
		}
		next := ""
		if page.More && len(page.Channels) > 0 {
			if next, err = cursors.Encode(scope, adminTVSourceChannelAfter{ID: page.Channels[len(page.Channels)-1].ID}); err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminTVSourceChannelListOutput{Body: AdminTVSourceChannelList{Collection: Paginated(items, next), Matching: page.Matching}}, nil
	})

	registerAdminTVSourceGroups(reg, cursors)
	registerAdminTVSourceSwitch(reg)
	registerAdminTVSourceRemovalDue(reg)
}

func registerAdminTVSourceGroups(reg *Registry, cursors *Cursors) {
	groups := reg.adminTVLiveOperation(reg.hasSources, http.MethodGet, "/sources/{source_id}/groups", "listAdminTVSourceGroups",
		"List the groups of a live source's channels, as the source names them, by name, each with how many channels it has, how many the last refresh listed and how many are turned on. Paged, at most 1000 a page. The channels the source puts in no group are one group with an empty name.",
		http.StatusNotFound, http.StatusBadRequest)
	Register(reg, groups, func(ctx context.Context, in *AdminTVSourceGroupsInput) (*AdminTVSourceGroupListOutput, error) {
		svc := reg.deps.AdminTVSources
		if len(in.Q) > livetv.MaxSourceGroupSearchBytes {
			return nil, validationProblem("query.q", codeOutOfRange, "text of at most "+strconv.Itoa(livetv.MaxSourceGroupSearchBytes)+" bytes")
		}
		filter := in.SourceID
		if in.Q != "" {
			// A search is part of the cursor's scope; a list with none keeps
			// the scope it always had.
			filter += "\nq=" + in.Q
		}
		scope := CursorScope{OperationID: "listAdminTVSourceGroups", Security: adminTVScope(ctx, "source-groups"),
			Filter: filter, Sort: "source_group", Tiebreaker: "source_group"}
		query := livetv.SourceGroupQuery{Limit: in.Limit, Search: in.Q}
		if in.Cursor != "" {
			var after adminTVSourceGroupAfter
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
			query.After = &after.Name
		}
		page, err := svc.ListSourceGroups(ctx, in.SourceID, query)
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		next := ""
		if page.More && len(page.Groups) > 0 {
			if next, err = cursors.Encode(scope, adminTVSourceGroupAfter{Name: page.Groups[len(page.Groups)-1].Name}); err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminTVSourceGroupListOutput{Body: Paginated(adminTVSourceGroups(page), next)}, nil
	})

	lookup := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/{source_id}/groups/lookup", "lookupAdminTVSourceGroups",
		"Read the counts for up to 500 groups by exact name in one request. Missing groups are omitted.", http.StatusNotFound)
	lookup.DefaultStatus = http.StatusOK
	lookup.RetrySafety = RetrySafetyNaturalIdempotent
	lookup.DemoRestricted = false
	Register(reg, lookup, func(ctx context.Context, in *AdminTVSourceGroupLookupInput) (*AdminTVSourceGroupLookupOutput, error) {
		svc := reg.deps.AdminTVSources
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		page, err := svc.ListSourceGroups(ctx, in.SourceID, livetv.SourceGroupQuery{Names: in.Body.Groups, Limit: livetv.MaxFollowedGroups})
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		return &AdminTVSourceGroupLookupOutput{Body: AdminTVSourceGroupLookupResult{Groups: adminTVSourceGroups(page)}}, nil
	})
}

func adminTVSourceGroups(page livetv.SourceGroupPage) []AdminTVSourceGroup {
	items := make([]AdminTVSourceGroup, 0, len(page.Groups))
	for _, g := range page.Groups {
		items = append(items, AdminTVSourceGroup{Name: g.Name, ChannelCount: g.Channels, PresentCount: g.Present, EnabledCount: g.Enabled})
	}
	return items
}

func registerAdminTVSourceSwitch(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/{source_id}/channels/switch", "switchAdminTVSourceChannels",
		"Turn channels of one live source on or off at once: every channel of the source (all), the channels of some groups (groups, up to 500), some channels by id (channel_ids, up to 10,000), or the channels a filter of listAdminTVSourceChannels keeps (filter); exactly one of them. With all, groups or filter, expected_matched, the count the caller was shown, makes the switch refuse (409, errors[0].code count_changed) when it would select a different number now. It is one write, recorded in the audit log as one update of the source (its enabled count), and answers how many channels it selected and changed. Viewers see the change as with any channel edit; a channel turned off leaves every lineup and its sessions end. A channel turned on gets its programs from a guide refresh the server queues itself, at most once every five minutes a guide source. While live channels are turned off the switch is stored at once, and the guide refreshes wait until live channels are turned on.",
		http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *AdminTVSourceChannelSwitchInput) (*AdminTVSourceChannelSwitchOutput, error) {
			svc := reg.deps.AdminTVSources
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			filter, p := adminTVSourceChannelFilterOf(in)
			if p != nil {
				return nil, p
			}
			change := livetv.ChannelSwitch{Enabled: in.Body.Enabled, All: in.Body.All, Groups: in.Body.Groups, Filter: filter, Expected: in.Body.Expected}
			if in.Body.ChannelIDs != nil {
				change.ChannelIDs = make([]string, len(in.Body.ChannelIDs))
				for i, id := range in.Body.ChannelIDs {
					change.ChannelIDs[i] = string(id)
				}
			}
			result, err := svc.SwitchSourceChannels(ctx, in.SourceID, change)
			if errors.Is(err, tv.ErrSwitchCountChanged) {
				return nil, switchCountChanged()
			}
			if err != nil {
				return nil, liveProblem(err, adminTVSourceNoun)
			}
			return &AdminTVSourceChannelSwitchOutput{Body: AdminTVSourceChannelSwitchResult{Matched: result.Matched, Changed: result.Changed}}, nil
		})
}
