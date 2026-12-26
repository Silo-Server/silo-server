package apiv2

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	// tvOnNowCursorMaxAge is how long after its first page a read may be
	// continued. Every page answers for the first page's instant, so a
	// cursor followed much later would answer for a moment that has passed
	// and report it as server_time.
	tvOnNowCursorMaxAge = 5 * time.Minute
	opGetTVOnNow        = "getTVOnNow"
)

// TVOnNowProgram is a slot the acting profile may play, with what the catalog
// shows the profile of the item it plays.
type TVOnNowProgram struct {
	Program TVProgram         `json:"program" doc:"The slot, compact, as a guide cell carries it, with media_item_id. Its start_at and end_at are the slot's own"`
	Summary *TVProgramSummary `json:"summary,omitempty" doc:"The catalog item the slot plays. Absent for a slot that plays no catalog item"`
}

// TVOnNowItem is one channel with what it has on air and what follows.
type TVOnNowItem struct {
	Channel  TVChannel        `json:"channel" doc:"The channel, compact, as a guide row carries it"`
	Now      *TVOnNowProgram  `json:"now,omitempty" doc:"What is on air at server_time, when the profile may play it: exactly the slot tuneTVChannel would answer on_air with, or for a live channel (channel.mode live) the program tuneTVChannel answers session_required with, which has no summary. Draw progress from program.start_at, program.end_at and server_time. On a live channel with no guide listing now, program.listing is none. Absent when there is nothing to play; reason says why"`
	Reason   string           `json:"reason,omitempty" enum:"no_program" doc:"Present exactly when now is absent, as tuneTVChannel answers it. no_program: nothing is scheduled now, the scheduled file is gone, or the profile may not play it; the three are not told apart"`
	Next     *TVOnNowProgram  `json:"next,omitempty" doc:"The next slot the profile may play, never one with program.listing none, among the ten slots that follow the one on air. It need not start where now ends. Absent when none of those is playable or nothing is scheduled; getTVGuide with channel_id reads further ahead"`
	Upcoming []TVOnNowProgram `json:"upcoming,omitempty" maxItems:"5" doc:"With upcoming=N: the first N programs the profile may play among the ten slots that follow the one on air, in time order, each as next is and the first of them equal to next. A shorter list is the start of a longer one. Single programs with their own start_at and end_at, never blocks, whatever the channel's guide shows. A program the profile may not play is left out, so two neighbors need not follow one another in time, and the list is shorter than N when fewer than N of those ten slots are playable. Absent without the parameter, and when none of the ten is playable"`
}

// TVOnNow is one page of what the acting profile's channels have on air.
type TVOnNow struct {
	Collection[TVOnNowItem]
	LineupRevision string        `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup, as on the channel list and the guide. The cursor of a page with an older one is refused"`
	ServerTime     Instant       `json:"server_time" doc:"The instant every item of this page is for, on the server's clock, in UTC. A cursor carries it, so every page of one read is for the same instant: on a page read with a cursor it is the first page's instant, up to five minutes old, not the clock at the answer"`
	Timezone       string        `json:"timezone" doc:"The IANA time zone the acting profile reads TV times in, as on the guide" example:"Europe/Berlin"`
	UTCOffsets     []TVUTCOffset `json:"utc_offsets" doc:"What timezone's offset from UTC is at every instant of this page, as on the guide: from the earliest program start on the page, or server_time when that is earlier, to the latest program end. Never empty"`
	TVListState
}

// TVOnNowInput is the getTVOnNow query.
type TVOnNowInput struct {
	TVListFilter
	Uncollected bool   `query:"uncollected" doc:"Keep the listed channels that no collection the acting profile is shown holds, in lineup order: On Now's shelf of the channels in no collection, which listTVCollections counts in uncollected_count. Not with collection_id"`
	ChannelID   string `query:"channel_id" doc:"Read one channel's item instead of the listed channels: what is playing on a channel and what follows, without reading the lineup. Any channel getTVChannel reads, one that is not listed included. The page holds that one item and has no further page. A channel outside the acting profile's projection answers 404, as getTVChannel does. It cannot be sent with include_personal, personal_only, collection_id, favorites_only, mode, program_kind, uncollected, group, q, around, from_number or offset" example:"ch-000"`
	Upcoming    int    `query:"upcoming" minimum:"0" maximum:"5" default:"0" doc:"How many programs after the one on air each item lists in upcoming; 0, the default, lists none" example:"5"`
	Limit       int    `query:"limit" minimum:"1" maximum:"100" default:"50" doc:"Channels per page; default 50, maximum 100" example:"50"`
	Cursor      string `query:"cursor" doc:"Opaque cursor from page.next_cursor (the page after) or position.previous_cursor (the page before), sent with the query that returned it; limit is not part of that query and may differ from page to page. It is good for five minutes after its read's first page; after that it answers 400 invalid_cursor, and the client starts again from the first page" example:"eyJvIjo1MH0"`
	ArtworkQuery
}

// TVOnNowOutput is the getTVOnNow response.
type TVOnNowOutput struct {
	Body TVOnNow
}

func registerTVOnNow(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, reg.tvReadOperation("/tv/on-now", opGetTVOnNow,
		"Read what every channel the acting profile lists has on air now and what follows, a page of channels at a time, in lineup order or the order of the collection asked for. Each item carries the channel, the slot on air and the next one, each with a summary of the catalog item it plays. A channel with nothing to play still has an item, without now. The cost of a page does not depend on how short a channel's programs are. A response holds at most 2 MiB: a page ends before the channel that would pass it. A profile that is allowed no channel gets no items. A collection the profile is not shown answers 404. With channel_id it reads one channel's item, listed or not: where a client learns what is playing and what is next on one channel. It is a read: it starts nothing, writes nothing and is not counted as a tune.", true),
		func(ctx context.Context, in *TVOnNowInput) (*TVOnNowOutput, error) {
			return reg.tvOnNow(ctx, cursors, in)
		})
}

func (reg *Registry) tvOnNow(ctx context.Context, cursors *Cursors, in *TVOnNowInput) (*TVOnNowOutput, error) {
	service, scope, p := reg.tvViewer(ctx)
	if p != nil {
		return nil, p
	}
	now := NewInstant(reg.now()).Time
	channels := in.channels()
	channels.Uncollected = in.Uncollected
	at, p := in.opening(channels, in.Cursor)
	if p != nil {
		return nil, p
	}
	query := tv.OnNowQuery{ChannelQuery: channels, Limit: in.Limit, At: now, Upcoming: in.Upcoming}
	// limit is left out, as on the guide: the cursor is a position.
	var filter cursorFilter
	in.addTo(&filter)
	if in.Uncollected {
		filter.add("uncollected", "true")
	}
	filter.add("artwork", in.artworkCursorFilter())
	if in.Upcoming > 0 {
		// A page with lists is cut at other channels than one without.
		filter.add("upcoming", strconv.Itoa(in.Upcoming))
	}
	// what is the thing a not-found answer names: the one id the query has.
	what := "TV collection"
	if in.ChannelID != "" {
		if p := in.channelIDAlone(in.Uncollected); p != nil {
			return nil, p
		}
		filter.add("channel", in.ChannelID)
		query.ChannelID, what = in.ChannelID, "TV channel"
	}
	pager, p := newTVListPager(ctx, cursors, opGetTVOnNow, filter, in.Cursor)
	if p != nil {
		return nil, p
	}
	query.ListPosition = pager.at(at)
	if pager.after != nil {
		// Every page of one read is for the instant of its first page, so a
		// slot that ends between two pages is not on one and gone from the
		// next.
		query.At = time.UnixMilli(pager.after.FromMS).UTC()
		// The instant has an age limit, on either side of the clock: a
		// server whose clock was set back is not answered for a time ahead.
		if age := now.Sub(query.At); age > tvOnNowCursorMaxAge || age < -tvOnNowCursorMaxAge {
			return nil, NewProblem(TypeInvalidCursor, "The cursor is too far from the server's current time to continue the read; start again from the first page.")
		}
	}
	page, err := service.TVOnNow(ctx, scope, query)
	if err != nil {
		return nil, tvListProblem(err, what)
	}
	revision := tv.PageRevision{Lineup: page.LineupRevision, Search: page.Search}
	if p := pager.changed(revision, page.Channels); p != nil {
		return nil, p
	}

	var itemIDs []string
	seen := map[string]struct{}{}
	for _, row := range page.Rows {
		ids := []string{row.Now.MediaItemID}
		if row.Next != nil {
			ids = append(ids, row.Next.MediaItemID)
		}
		for _, cell := range row.Upcoming {
			ids = append(ids, cell.MediaItemID)
		}
		// Each item once: next is the first of the list, and channels
		// repeat titles.
		for _, id := range ids {
			if _, ok := seen[id]; id != "" && !ok {
				seen[id] = struct{}{}
				itemIDs = append(itemIDs, id)
			}
		}
	}
	summaries, err := tvProgramSummaries(ctx, service, scope, itemIDs, in.Artwork())
	if err != nil {
		return nil, serviceProblem(err)
	}
	target := -1
	if query.Around != "" {
		target = slices.IndexFunc(page.Rows, func(row tv.OnNowRow) bool { return row.Now.Channel.ID == query.Around })
	}
	items, skipped, err := fitPage(page.Rows, query.Backward, target, func(read []tv.OnNowRow) ([]TVOnNowItem, error) {
		return tvOnNowItems(read, now, summaries)
	})
	if err != nil {
		return nil, serviceProblem(err)
	}
	state, next, p := pager.state(revision, page.Offset+skipped, len(items), page.Channels, tvListCursor{FromMS: query.At.UnixMilli()})
	if p != nil {
		return nil, p
	}
	from, to := tvOnNowSpan(items, query.At)
	zone, location := tvZoneOf(ctx, service.TVTimezone(ctx, scope))
	return &TVOnNowOutput{Body: TVOnNow{
		Collection:     Paginated(items, next),
		LineupRevision: page.LineupRevision,
		ServerTime:     NewInstant(query.At),
		Timezone:       zone,
		UTCOffsets:     tvZoneOffsets(location, from, to),
		TVListState:    state,
	}}, nil
}

// tvOnNowSpan is the stretch of time a page's instants lie in: from the
// earliest program start, or at when that is earlier, to the latest program
// end.
func tvOnNowSpan(items []TVOnNowItem, at time.Time) (from, to time.Time) {
	from, to = at, at
	for _, item := range items {
		slots := []*TVOnNowProgram{item.Now, item.Next}
		for i := range item.Upcoming {
			slots = append(slots, &item.Upcoming[i])
		}
		for _, slot := range slots {
			if slot == nil {
				continue
			}
			if start := slot.Program.StartAt.Time; start.Before(from) {
				from = start
			}
			if end := slot.Program.EndAt.Time; end.After(to) {
				to = end
			}
		}
	}
	return from, to
}

// tvOnNowItems renders the rows of a page that fit the response's size
// limit: rows are kept whole while the encoded bytes stay within it, and the
// first that would pass it ends the page. The first row is always kept; its
// text is bounded, so it fits.
func tvOnNowItems(rows []tv.OnNowRow, now time.Time, summaries map[string]TVProgramSummary) ([]TVOnNowItem, error) {
	items := make([]TVOnNowItem, 0, len(rows))
	size := tvGuideEnvelopeBytes
	for _, row := range rows {
		item := tvOnNowItemOf(row, now, summaries)
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		if size += len(encoded) + 1; size > tvGuideMaxBytes && len(items) > 0 {
			break
		}
		items = append(items, item)
	}
	return items, nil
}

func tvOnNowItemOf(row tv.OnNowRow, now time.Time, summaries map[string]TVProgramSummary) TVOnNowItem {
	slot := func(program tv.Program, itemID string) *TVOnNowProgram {
		out := &TVOnNowProgram{Program: tvGuideProgramOf(program, row.Now.Channel.Channel)}
		if itemID != "" {
			out.Program.MediaItemID = new(ID(itemID))
			if summary, ok := summaries[itemID]; ok {
				out.Summary = &summary
			}
		}
		return out
	}
	item := TVOnNowItem{Channel: tvGuideChannelOf(row.Now.Channel, now)}
	if _, ok := row.Now.PlayableFile(); ok {
		item.Now = slot(*row.Now.Program, row.Now.MediaItemID)
	} else if row.Now.Mode() == tv.ModeLive && row.Now.Program != nil {
		// A live channel's program on air plays through a session; it has
		// no catalog item and so no summary.
		item.Now = slot(*row.Now.Program, "")
	} else {
		item.Reason = string(tv.UnavailableNoProgram)
	}
	if row.Next != nil {
		item.Next = slot(*row.Next.Program, row.Next.MediaItemID)
	}
	for _, cell := range row.Upcoming {
		item.Upcoming = append(item.Upcoming, *slot(*cell.Program, cell.MediaItemID))
	}
	return item
}
