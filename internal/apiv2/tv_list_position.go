package apiv2

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// TVListQuery is the search and the opening position the channel list, the
// guide and On Now take.
type TVListQuery struct {
	Q          string `query:"q" maxLength:"200" doc:"Keep the channels whose name or call sign holds every word of it, or whose number begins with a word, without regard to case, and with the accents of Latin, Greek and Cyrillic letters set aside ('cafe' finds 'Café'; a word of such accents alone is left out). Ranked: the channel whose number is the search (one word), then those whose name begins with it, then the rest; each in the list's own order, those that answer with the accents as typed first. After all of those, the channels whose program on air, as the profile may see it, has a title that holds every word of it; then those with such a program starting within the next 24 hours, soonest first (matched says which, with the title and times). Words after the eighth are ignored. Text with no words narrows nothing. Combines with collection_id, favorites_only and group" example:"news"`
	Around     string `query:"around" maxLength:"64" doc:"Open the first page with this channel near its middle, as the player opens its list on the channel playing. A channel the list does not hold answers 404, whether or not it exists. Not with cursor or from_number" example:"ch-000"`
	FromNumber string `query:"from_number" maxLength:"32" doc:"Open the first page at the first channel whose number is this one or after it, for number entry: a channel with a lower number is before it, one with no number after. Past the last channel the page is the list's last. Needs lineup order: not with collection_id, q, cursor or around" example:"105"`
	Offset     int    `query:"offset" minimum:"0" maximum:"10000000" doc:"Open the first page at this place in the list the query names (collection_id, favorites_only, group and q applied; for a search, in its ranked order), counting from 0, as position.offset counts: for a client that knows position.total and jumps to a place in a long list. An offset at or past the list's end answers no channel, with position.offset as sent, position.total, and position.previous_cursor to the list's last page. Not with cursor, around or from_number, nor with channel_id on getTVGuide and getTVOnNow" example:"8000"`
	// offsetSent says the request named offset, at 0 too.
	offsetSent bool
}

// Resolve notes whether the request named offset: 0 is its default, and an
// offset of 0 sent with a cursor is still two positions at once.
func (q *TVListQuery) Resolve(ctx huma.Context) []error {
	if r, _ := humachi.Unwrap(ctx); r != nil {
		q.offsetSent = r.URL.Query().Has("offset")
	}
	return nil
}

// TVListFilter is which of the acting profile's channels the channel list,
// the guide and On Now keep, and where their first page opens.
type TVListFilter struct {
	CollectionID    string `query:"collection_id" doc:"Keep one collection's channels, in that collection's order"`
	FavoritesOnly   bool   `query:"favorites_only" doc:"Keep the acting profile's favorites"`
	IncludePersonal bool   `query:"include_personal" doc:"List the acting profile's personal channels first, newest first, followed by server channels in their usual order. By default the list contains only server channels."`
	PersonalOnly    bool   `query:"personal_only" doc:"List only the acting profile's personal channels. This also works without include_personal. Incompatible with collection_id, group and mode=live."`
	Mode            string `query:"mode" enum:"scheduled,live" doc:"Keep the channels of this mode, as a channel's mode says it. The list is then of those channels alone: position.offset, position.total and offset count no other, and a cursor continues only the mode it was made with. Absent, it holds both" example:"scheduled"`
	TVGroupQuery
	TVListQuery
}

// channels is the filter as the projector takes it.
func (f *TVListFilter) channels() tv.ChannelQuery {
	return tv.ChannelQuery{
		CollectionID: f.CollectionID, FavoritesOnly: f.FavoritesOnly,
		IncludePersonal: f.IncludePersonal, PersonalOnly: f.PersonalOnly,
		Mode: tv.Mode(f.Mode), Group: f.Group, Kind: programkind.Kind(f.Kind), Search: f.Q,
	}
}

// addTo adds what the filter keeps to a cursor's filter.
func (f *TVListFilter) addTo(filter *cursorFilter) {
	filter.add("collection", f.CollectionID)
	filter.add("favorites", strconv.FormatBool(f.FavoritesOnly))
	if f.IncludePersonal {
		filter.add("include_personal", "true")
	}
	if f.PersonalOnly {
		filter.add("personal_only", "true")
	}
	if f.Mode != "" {
		filter.add("mode", f.Mode)
	}
	f.TVGroupQuery.addTo(filter)
	f.TVListQuery.addTo(filter)
}

// channelIDAlone refuses channel_id beside anything that picks from the
// listed channels or opens a place among them, uncollected included: a
// channel read by id need not be listed, so together they would have no one
// meaning.
func (f *TVListFilter) channelIDAlone(uncollected bool) *Problem {
	if f.channels() == (tv.ChannelQuery{}) && f.Around == "" && f.FromNumber == "" && !f.offsetSent && !uncollected {
		return nil
	}
	return validationProblem(locationQueryChannelID, codeInvalid,
		"channel_id reads one channel; it cannot be sent with a filter, a search or a place in the list")
}

// addTo adds the search to a cursor's filter, as tv.SearchKey reads it. A
// search of no words narrows nothing, so it adds nothing: its cursor and a
// cursor of no search are one. The opening position is not part of the
// filter: a cursor of a page opened around a channel goes on as any page of
// the same list does.
func (q *TVListQuery) addTo(filter *cursorFilter) {
	if key := tv.SearchKey(q.Q); key != "" {
		filter.add("q", key)
	}
}

// opening is where a first page of query opens, checked with it as
// tv.CheckList checks it, or a problem naming the parameter refused.
func (q *TVListQuery) opening(query tv.ChannelQuery, cursor string) (tv.ListPosition, *Problem) {
	switch {
	case query.HiddenOnly && !query.Manage:
		return tv.ListPosition{}, validationProblem("query.hidden_only", codeInvalid, "hidden_only requires manage=true")
	case query.Manage && query != (tv.ChannelQuery{Manage: true, HiddenOnly: query.HiddenOnly, Search: query.Search}):
		return tv.ListPosition{}, validationProblem("query.manage", codeInvalid, "manage accepts only q, hidden_only and paging parameters")
	case query.PersonalOnly && (query.CollectionID != "" || query.Group != "" || query.Mode == tv.ModeLive):
		return tv.ListPosition{}, validationProblem("query.personal_only", codeInvalid, "personal channels are scheduled and belong to no server collection or source group")
	case q.offsetSent && cursor != "":
		return tv.ListPosition{}, validationProblem("query.offset", codeInvalid, "offset opens a first page; it cannot be sent with cursor")
	case q.offsetSent && (q.Around != "" || q.FromNumber != ""):
		return tv.ListPosition{}, validationProblem("query.offset", codeInvalid, "offset cannot be sent with around or from_number")
	case cursor != "" && q.Around != "":
		return tv.ListPosition{}, validationProblem("query.around", codeInvalid, "around opens a first page; it cannot be sent with cursor")
	case cursor != "" && q.FromNumber != "":
		return tv.ListPosition{}, validationProblem("query.from_number", codeInvalid, "from_number opens a first page; it cannot be sent with cursor")
	}
	at := tv.ListPosition{Around: q.Around, FromNumber: q.FromNumber, Offset: q.Offset}
	if err := tv.CheckList(query, at); err != nil {
		return tv.ListPosition{}, tvListProblem(err, "")
	}
	return at, nil
}

// TVListPosition is where a page sits in the list it was cut from.
type TVListPosition struct {
	Offset         int    `json:"offset" minimum:"0" doc:"Where in the list this page starts, counting from 0: the offset asked for, past total for a page opened past the list's end"`
	Total          int    `json:"total" minimum:"0" doc:"How many channels the query lists in all: for a search, how many it keeps"`
	PreviousCursor string `json:"previous_cursor,omitempty" doc:"Opaque cursor for the page that ends where this one starts (or, for a page opened past the list's end, the list's last page), sent as cursor with the same query; limit may differ, and that page is as long as limit or the list's start allows. Absent when this page starts the list" example:"eyJvIjoyNSwiYiI6dHJ1ZX0"`
}

// TVListState is where a page sits in its list and what a search of the list
// found.
type TVListState struct {
	SearchRevision string          `json:"search_revision,omitempty" doc:"With q or program_kind, identifies the program matches for this query and lineup. A cursor is refused if that order changes. Start again if pages opened with offset disagree."`
	SearchPartial  bool            `json:"search_partial,omitempty" doc:"True when the program index was not ready and only channel names, call signs and numbers were searched. Refresh the search to include programs."`
	Position       *TVListPosition `json:"position,omitempty" doc:"Always present in this server's answers. Where this page sits in the list of channels the query lists, how long that list is, and the cursor of the page before it. A read of one channel (channel_id) is a list of that channel alone"`
}

// tvListCursor is where a page of the channel list, the guide or On Now
// continues, and what the pages before it settled. A lineup that changed is
// a different list, so an offset into the old one would repeat or skip a
// channel; the cursor carries the revision it was cut from, and that of a
// search's order.
type tvListCursor struct {
	Offset   int    `json:"o"`
	Revision string `json:"r"`
	Search   string `json:"q,omitempty"`
	// Backward makes Offset where the page ends: the page before one.
	Backward bool `json:"b,omitempty"`
	// FromMS and ToMS are the guide's window, and FromMS alone the instant
	// On Now is read for, in milliseconds since 1970.
	FromMS int64 `json:"s,omitempty"`
	ToMS   int64 `json:"e,omitempty"`
}

// tvListPager continues one read of a list and cuts its cursors.
type tvListPager struct {
	cursors *Cursors
	scope   CursorScope
	// after is the cursor the request sent; nil on a first page.
	after *tvListCursor
}

// newTVListPager reads cursor, which is good for the acting profile's own
// reads of filter under the viewer policy it was cut under: the lists are
// access-filtered.
func newTVListPager(ctx context.Context, cursors *Cursors, operation string, filter cursorFilter, cursor string) (*tvListPager, *Problem) {
	userID, profileID, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	pager := &tvListPager{cursors: cursors, scope: CursorScope{OperationID: operation,
		Security: strconv.Itoa(userID) + "/" + profileID + "/" + viewerScopeDigest(ctx),
		Filter:   filter.String(), Sort: sortLineup, Tiebreaker: tiebreakerOffset}}
	if cursor == "" {
		return pager, nil
	}
	pager.after = new(tvListCursor)
	return pager, cursors.Decode(pager.scope, cursor, pager.after)
}

// at is where the page opens: where the cursor continues, or else opening.
func (l *tvListPager) at(opening tv.ListPosition) tv.ListPosition {
	if l.after != nil {
		opening.Offset, opening.Backward = max(l.after.Offset, 0), l.after.Backward
	}
	return opening
}

// changed refuses a cursor whose list is no longer the one it was cut from.
func (l *tvListPager) changed(now tv.PageRevision, total int) *Problem {
	if l.after == nil || l.after.Revision == now.Lineup && l.after.Search == now.Search.Revision && l.after.Offset >= 0 && l.after.Offset <= total {
		return nil
	}
	return NewProblem(TypeInvalidCursor, "The channel list changed after the cursor was issued; start again from the first page.")
}

// state is the state of a page of count channels that starts at offset in a
// list of total, and the cursor of the page after it. window is what the
// pages of the read settled, which their cursors carry.
func (l *tvListPager) state(now tv.PageRevision, offset, count, total int, window tvListCursor) (state TVListState, next string, p *Problem) {
	cut := func(at int, backward bool) string {
		window.Offset, window.Backward, window.Revision, window.Search = at, backward, now.Lineup, now.Search.Revision
		cursor, err := l.cursors.Encode(l.scope, window)
		if err != nil {
			p = serviceProblem(err)
		}
		return cursor
	}
	state = TVListState{SearchRevision: now.Search.Revision, SearchPartial: now.Search.Partial, Position: &TVListPosition{Offset: offset, Total: total}}
	if offset+count < total {
		next = cut(offset+count, false)
	}
	if offset > 0 {
		// A page opened past the end reads back from the end.
		state.Position.PreviousCursor = cut(min(offset, total), true)
	}
	return state, next, p
}

// tvListProblem renders a list read's failure: a parameter the read refused
// names its query location, and a page opened around a channel the list
// does not hold is the channel's not-found answer.
func tvListProblem(err error, what string) *Problem {
	if field, ok := errors.AsType[*tv.FieldError](err); ok {
		return validationProblem("query."+field.Field, codeInvalid, field.Detail)
	}
	if errors.Is(err, tv.ErrNotInList) {
		what = adminTVChannelNoun // the noun every TV route names a channel by
	}
	return tvViewerProblem(err, what)
}

// fitPage lays out the rows of a page whose size budget may cut it: render
// keeps the leading rows it is given that fit. It answers what render kept
// and how many of rows' leading rows the page leaves out, so that a
// page's cursors meet the pages next to it with nothing skipped:
//   - A page read backward ends where the page after it starts, so it is
//     laid out last row first and cut from its start.
//   - A page opened around a channel (rows[target]) keeps that channel: when
//     the budget cuts it off, the page is laid out again from about half the
//     rows that fit before it, and then from the channel itself.
//
// target is -1 for a page opened anywhere else.
func fitPage[R, I any](rows []R, backward bool, target int, render func([]R) ([]I, error)) ([]I, int, error) {
	if backward {
		read := slices.Clone(rows)
		slices.Reverse(read)
		items, err := render(read)
		if err != nil {
			return nil, 0, err
		}
		slices.Reverse(items)
		return items, len(rows) - len(items), nil
	}
	items, err := render(rows)
	if err != nil || target < len(items) {
		return items, 0, err
	}
	for _, from := range []int{max(target-len(items)/2, 0), target} {
		if items, err = render(rows[from:]); err != nil || target-from < len(items) {
			return items, from, err
		}
	}
	return items, target, nil
}
