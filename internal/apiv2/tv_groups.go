package apiv2

import (
	"context"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVGroup is one group of the acting profile's live channels, as their
// sources name it.
type TVGroup struct {
	Name         string `json:"name" doc:"The group as the channels' sources name it: data, not translated, at most 200 characters, never empty. The same name from two sources is one group. Send it as group to listTVChannels, getTVGuide and getTVOnNow" example:"News"`
	ChannelCount int    `json:"channel_count" minimum:"1" doc:"How many of the acting profile's listed channels are in the group: what listTVChannels answers for it"`
}

// TVGroupList is the acting profile's groups.
type TVGroupList struct {
	Collection[TVGroup]
	LineupRevision string `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup, as on the channel list"`
}

// TVGroupListInput is the listTVGroups query.
type TVGroupListInput struct {
	Limit  int    `query:"limit" minimum:"1" maximum:"1000" default:"1000" doc:"Page size; default and maximum 1000" example:"1000"`
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor; absent for the first page" example:"eyJpIjoxMDAwfQ"`
}

// TVGroupListOutput is the listTVGroups response.
type TVGroupListOutput struct {
	Body TVGroupList
}

// TVGroupQuery is the group filter the channel list, the guide and On Now
// take, and the kind of program they keep by. The bound is generous: a group
// is at most 200 characters.
type TVGroupQuery struct {
	Group string `query:"group" maxLength:"1024" doc:"Keep the channels of one group, as listTVGroups names it, in lineup order (or the collection's order with collection_id). A name that is no group of the acting profile's keeps none" example:"News"`
	Kind  string `query:"program_kind" enum:"movie,series,sports,news,kids,music,documentary,shopping" doc:"Keep the channels whose program on air now is of this kind, as the program's kind says, whatever part of the guide is read. A channel comes and goes as its programs do, so search_revision is answered as with q: a cursor is refused once the list has changed" example:"movie"`
}

// addTo adds the group to a cursor's filter as the projector reads it, so a
// cursor is good for every spelling of one group. A query without a group
// adds nothing, and one whose group reads as no text adds an empty one.
func (q TVGroupQuery) addTo(filter *cursorFilter) {
	if q.Kind != "" {
		filter.add("kind", q.Kind)
	}
	if q.Group != "" {
		filter.add("group", tv.ViewerGroup(q.Group))
	}
}

const (
	opListTVGroups   = "listTVGroups"
	tvGroupsPageSize = 1000
)

func registerTVGroups(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	list := reg.tvReadOperation("/tv/groups", opListTVGroups,
		"List the groups of the acting profile's live channels, as their sources name them, by name without regard to case, each with how many of the profile's listed channels it holds. Only a group with a channel the profile lists is here, counted for this profile: a channel the profile may not see is in no name and no count. A channel in no group is in none of them, and the channel list without a group filter still has it. Paged, at most 1000 a page; every page of one read is of one lineup, and a cursor cut from a lineup that has since changed answers 400 invalid_cursor. A profile with no live channel in a group gets an empty list, and so does every profile while the administrator does not show source groups (show_source_groups of the TV settings).", false)
	Register(reg, list,
		func(ctx context.Context, in *TVGroupListInput) (*TVGroupListOutput, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			userID, profileID, p := viewerIdentity(ctx)
			if p != nil {
				return nil, p
			}
			cursorScope := CursorScope{
				OperationID: opListTVGroups,
				Security:    strconv.Itoa(userID) + "/" + profileID + "/" + viewerScopeDigest(ctx),
				Sort:        "name", Tiebreaker: tiebreakerOffset,
			}
			var from tvListCursor
			if in.Cursor != "" {
				if p := cursors.Decode(cursorScope, in.Cursor, &from); p != nil {
					return nil, p
				}
			}
			groups, revision, err := service.TVGroups(ctx, scope)
			if err != nil {
				return nil, serviceProblem(err)
			}
			if in.Cursor != "" && (from.Revision != revision || from.Offset < 0 || from.Offset > len(groups)) {
				return nil, NewProblem(TypeInvalidCursor, "The group list changed after the cursor was issued; start again from the first page.")
			}
			limit := in.Limit
			if limit <= 0 {
				limit = tvGroupsPageSize
			}
			page := groups[from.Offset:]
			next := ""
			if len(page) > limit {
				page = page[:limit]
				if next, err = cursors.Encode(cursorScope, tvListCursor{Offset: from.Offset + limit, Revision: revision}); err != nil {
					return nil, serviceProblem(err)
				}
			}
			items := make([]TVGroup, 0, len(page))
			for _, group := range page {
				items = append(items, TVGroup{Name: group.Name, ChannelCount: group.Channels})
			}
			return &TVGroupListOutput{Body: TVGroupList{Collection: Paginated(items, next), LineupRevision: revision}}, nil
		})
}
