package apiv2

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// The guide's limits. A response covers at most tvGuideMaxWindow of at most
// tvGuideMaxChannels channels and holds at most tvGuideMaxCells cells in at
// most tvGuideMaxBytes; getTVGuide's summary states how a page gives way to
// the last two.
const (
	tvGuideMaxWindow       = 6 * time.Hour
	tvGuideDefaultWindow   = 3 * time.Hour
	tvGuideMaxChannels     = 50
	tvGuideDefaultChannels = 25
	tvGuideMaxCells        = tv.MaxGuideCells
	tvGuideMaxBytes        = 2 << 20
	// tvGuideEnvelopeBytes is set aside for everything in the body that is
	// not a row: the page with its cursor, the revision, the window and the
	// time zone name.
	tvGuideEnvelopeBytes = 2 << 10

	// What a guide row carries of each text, in characters. They are what
	// makes the size limit hold: a row's channel and one cell are at most
	// about 35 KiB however long the stored text is, so the one row a page
	// always holds, cut to one cell, fits. getTVChannel and getTVProgram
	// carry the text whole.
	tvGuideTextChars     = 500 // a title, a subtitle, a channel's name
	tvGuideLabelChars    = 64  // a number, a callsign, a rating
	tvGuideListItems     = 20  // categories, tags
	tvGuideListItemChars = 100

	opGetTVGuide = "getTVGuide"

	tvGuideCellProgram     = "program"
	tvGuideCellUnavailable = "unavailable"
	tvGuideCellBlock       = "block"

	locationQueryChannelID = "query.channel_id"
)

// TVGuideCell is one stretch of a channel's row: a program the acting
// profile may play, or time with nothing it can play.
type TVGuideCell struct {
	StartAt Instant       `json:"start_at" doc:"Where the cell starts: the window's start, or the end of the cell before it"`
	EndAt   Instant       `json:"end_at" doc:"Where the cell ends: at most the window's end"`
	Status  string        `json:"status" enum:"program,block,unavailable" doc:"program: the profile may play what is on, and program holds it. block: a run of two or more short programs the profile may play, shown as one entry, and block holds its span and count; treat a status the client does not know as unavailable. A live channel's time with no guide listing is a program with listing none, one cell however long it lasts. unavailable: nothing the profile can play, with no title, id or artwork; reason says which kind"`
	Program *TVProgram    `json:"program,omitempty" doc:"The slot, compact: no description, title and subtitle cut to 500 characters, rating to 64, and at most 20 categories of 100 characters each. Present exactly when status is program"`
	Block   *TVGuideBlock `json:"block,omitempty" doc:"Present exactly when status is block"`
	Reason  string        `json:"reason,omitempty" enum:"no_program" doc:"Present exactly when status is unavailable. no_program: nothing is scheduled, the scheduled file is gone, or the profile may not play it; the three are not told apart"`
}

// TVGuideBlock is a run of consecutive programs, each shorter than their
// channel's minimum guide duration, shown as one guide entry. It carries no
// title, id or item of any of them, and no text: a client words it from
// program_count.
type TVGuideBlock struct {
	StartAt      Instant `json:"start_at" doc:"When the first program of the run starts; this can be before the cell's own start"`
	EndAt        Instant `json:"end_at" doc:"When the last program of the run ends; this can be after the cell's own end"`
	ProgramCount int     `json:"program_count" minimum:"2" doc:"How many programs the run holds, all of them, whatever part of it the window shows" example:"12"`
}

// TVGuideRow is one channel's cells. They tile the window: in time order,
// the first starting at start, each starting where the one before ends, the
// last ending at end.
type TVGuideRow struct {
	Channel TVChannel     `json:"channel" doc:"The channel, compact: name cut to 500 characters, number, callsign and content_rating to 64, and at most 20 tags of 100 characters each"`
	Cells   []TVGuideCell `json:"cells" doc:"The row's cells in time order; never empty"`
}

// TVGuide is one page of the acting profile's guide.
//
// End is the page's own. A page that had to cut one channel short in time
// reports an earlier end than the request asked for, and so does every page
// after it; the pages before it reported the end asked for. A client reads
// end from each page and never carries it over from another.
type TVGuide struct {
	Collection[TVGuideRow]
	LineupRevision string                      `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup. A page whose revision differs from the page before it was cut from a different channel list; the cursor of the older one is refused"`
	Start          Instant                     `json:"start" doc:"Start of the window every row of this page covers, in UTC"`
	End            Instant                     `json:"end" doc:"End of the window every row of this page covers, in UTC. Read it from every page: a page can report an earlier end than the page before it and than the end asked for. That happens only when one channel alone would pass the cell or size limit; that page and the pages after it stop there, and a new request starting at this end reads the rest"`
	ServerTime     Instant                     `json:"server_time" doc:"The server's clock when it answered, in UTC. A client places its now-line by this, corrected for its own clock, not by the device's time alone"`
	Timezone       string                      `json:"timezone" doc:"The IANA time zone the acting profile reads the guide in: its tv.timezone setting, UTC when it has none. Every instant in the response is UTC; render them in this zone" example:"Europe/Berlin"`
	Summaries      map[string]TVProgramSummary `json:"summaries,omitempty" doc:"With include=summary: what the catalog shows the acting profile of the items this page's programs play, keyed by program.media_item_id. An item several cells play is here once. Absent without include=summary, and when no program on the page has a summary. A program whose media_item_id has no entry has no summary: draw it from the program alone"`
	UTCOffsets     []TVUTCOffset               `json:"utc_offsets" doc:"What timezone's offset from UTC is at every instant of this page, for a client with no time zone database. Never empty, in time order. The first entry's from is start, or the start of the earliest program on the page when that is earlier; an entry follows for each change of the offset up to end, or to the end of the latest program on the page when that is later. An instant takes the last entry whose from is not after it. Most pages have one entry; one whose time crosses a daylight saving change has two"`
	TVListState
}

// TVUTCOffset is the offset from UTC of the guide's time zone from one
// instant on.
type TVUTCOffset struct {
	From             Instant `json:"from" doc:"The instant this offset applies from, in UTC, up to the next entry's from"`
	UTCOffsetSeconds int     `json:"utc_offset_seconds" minimum:"-86400" maximum:"86400" doc:"Seconds to add to a UTC instant to get the wall-clock time in timezone; negative west of UTC" example:"3600"`
}

// TVGuideInput is the getTVGuide query.
type TVGuideInput struct {
	TVListFilter
	ChannelID string   `query:"channel_id" doc:"Read one channel's guide row instead of the listed channels, without paging the lineup. Any channel getTVChannel reads, one that is not listed included. The row merges blocks of short programs like any other, so its cell at the current instant can be a block that names no program: take what is playing and what is next from getTVOnNow with channel_id, which answers for a channel that is not listed too. A channel outside the acting profile's projection answers 404, as getTVChannel does. It cannot be sent with include_personal, personal_only, collection_id, favorites_only, mode, program_kind, group, q, around, from_number or offset" example:"ch-000"`
	Start     string   `query:"start" format:"date-time" doc:"Start of the window, in the years 1970 to 9999; the server's current time when absent" example:"2026-01-02T18:00:00Z"`
	End       string   `query:"end" format:"date-time" doc:"End of the window, after start, at most 6 hours from it and in the years 1970 to 9999; 3 hours after start when absent" example:"2026-01-02T21:00:00Z"`
	Limit     int      `query:"limit" minimum:"1" maximum:"50" default:"25" doc:"Channels per page; default 25, maximum 50" example:"25"`
	Cursor    string   `query:"cursor" doc:"Opaque cursor from page.next_cursor (the page after) or position.previous_cursor (the page before), sent with the query that returned it. limit is not part of that query: a cursor is a position in the channel list, and the next page may ask for another limit" example:"eyJvIjoyNX0"`
	Include   []string `query:"include,explode" enum:"summary" doc:"Parts to add to the page. summary: each program carries media_item_id and the page carries summaries, a summary of each catalog item its programs play, with artwork sized by the image parameters. A page with summaries is larger, so it can hold fewer channels than one without" example:"summary"`
	ArtworkQuery
}

// TVGuideOutput is the getTVGuide response.
type TVGuideOutput struct {
	Body TVGuide
}

func registerTVGuide(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, reg.tvReadOperation("/tv/guide", opGetTVGuide,
		"Read a window of the acting profile's guide, a page of channels at a time, or of one channel when channel_id names it. A response holds at most 1,500 cells and 2 MiB: a page ends before the channel that would pass either, and page.next_cursor continues with that channel. When one channel alone would pass a limit, the page is that channel cut short in time, and it and the pages after it report the earlier end, so read end from every page. Rows carry text cut to fixed lengths, which is what lets one cell always fit. A profile that is allowed no channel gets no rows.", true),
		func(ctx context.Context, in *TVGuideInput) (*TVGuideOutput, error) {
			return reg.tvGuide(ctx, cursors, in)
		})
}

func (reg *Registry) tvGuide(ctx context.Context, cursors *Cursors, in *TVGuideInput) (*TVGuideOutput, error) {
	service, scope, p := reg.tvViewer(ctx)
	if p != nil {
		return nil, p
	}
	now := reg.now()
	at, p := in.opening(in.channels(), in.Cursor)
	if p != nil {
		return nil, p
	}
	query := tv.GuideQuery{ChannelQuery: in.channels(), Limit: in.Limit}
	// The cursor belongs to every parameter but limit: it is a position in
	// the channel list, good at any page size.
	var filter cursorFilter
	in.addTo(&filter)
	filter.add("start", in.Start)
	filter.add("end", in.End)
	// what is the thing a not-found answer names: the one id the query has.
	what := "TV collection"
	if in.ChannelID != "" {
		if p := in.channelIDAlone(false); p != nil {
			return nil, p
		}
		filter.add("channel", in.ChannelID)
		query.ChannelID, what = in.ChannelID, "TV channel"
	}
	withSummary := slices.Contains(in.Include, tvIncludeSummary)
	if withSummary {
		// A page with summaries is cut at other channels than one without,
		// and its artwork is of one size.
		filter.add("include", tvIncludeSummary)
		filter.add("artwork", in.artworkCursorFilter())
	}
	pager, p := newTVListPager(ctx, cursors, opGetTVGuide, filter, in.Cursor)
	if p != nil {
		return nil, p
	}
	query.ListPosition = pager.at(at)
	if after := pager.after; after != nil {
		// The cursor is bound to the start and end the first page was asked
		// with, so the window it carries is theirs, or the earlier end a
		// page before this one was cut to.
		query.From, query.To = time.UnixMilli(after.FromMS).UTC(), time.UnixMilli(after.ToMS).UTC()
	} else if query.From, query.To, p = tvGuideWindow(in, now); p != nil {
		return nil, p
	}

	page, err := service.TVGuidePage(ctx, scope, query)
	if err != nil {
		return nil, tvListProblem(err, what)
	}
	revision := tv.PageRevision{Lineup: page.LineupRevision, Search: page.Search}
	if p := pager.changed(revision, page.Channels); p != nil {
		return nil, p
	}

	// The rows are laid out in the order the budget cuts them (fitPage),
	// and the summaries looked up for the rows in that order. A page laid
	// out again asks only for the items it had not read yet.
	var summaries map[string]TVProgramSummary
	var end time.Time
	found, asked := map[string]TVProgramSummary{}, map[string]bool{}
	render := func(read []tv.GuideRow) ([]TVGuideRow, error) {
		if withSummary {
			missing := slices.DeleteFunc(tvGuideItemIDs(read), func(id string) bool { return asked[id] })
			more, err := tvProgramSummaries(ctx, service, scope, missing, in.Artwork())
			if err != nil {
				return nil, err
			}
			maps.Copy(found, more)
			for _, id := range missing {
				asked[id] = true
			}
		}
		var rows []TVGuideRow
		rows, summaries, end, err = tvGuideRows(read, now, query.To, withSummary, found)
		return rows, err
	}
	target := -1
	if query.Around != "" {
		target = slices.IndexFunc(page.Rows, func(row tv.GuideRow) bool { return row.Channel.ID == query.Around })
	}
	rows, skipped, err := fitPage(page.Rows, query.Backward, target, render)
	if err != nil {
		// A summary that could not be read, or a row that does not encode:
		// a slot with no start or end.
		return nil, serviceProblem(err)
	}
	state, next, p := pager.state(revision, page.Offset+skipped, len(rows), page.Channels, tvListCursor{FromMS: query.From.UnixMilli(), ToMS: end.UnixMilli()})
	if p != nil {
		return nil, p
	}
	zone, offsets := tvGuideOffsets(ctx, service.TVTimezone(ctx, scope), rows, query.From, end)
	return &TVGuideOutput{Body: TVGuide{
		Collection:     Paginated(rows, next),
		LineupRevision: page.LineupRevision,
		Start:          NewInstant(query.From),
		End:            NewInstant(end),
		ServerTime:     NewInstant(now),
		Timezone:       zone,
		Summaries:      summaries,
		UTCOffsets:     offsets,
		TVListState:    state,
	}}, nil
}

// The instants a guide window may lie between: those the wire's four-digit
// years and the cursor's milliseconds since 1970 both carry.
var (
	tvGuideEarliest = time.Unix(0, 0).UTC()
	tvGuideLatest   = time.Date(9999, 12, 31, 23, 59, 59, int(999*time.Millisecond), time.UTC)
)

// tvGuideWindow reads the window a first page asks for, in whole
// milliseconds, which is what the wire carries.
func tvGuideWindow(in *TVGuideInput, now time.Time) (from, to time.Time, p *Problem) {
	instant := func(raw, location string) (time.Time, *Problem) {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}, validationProblem(location, codeInvalid, "expected an RFC 3339 instant")
		}
		if t = NewInstant(t).Time; t.Before(tvGuideEarliest) || t.After(tvGuideLatest) {
			return time.Time{}, validationProblem(location, codeOutOfRange, "expected an instant from 1970 to 9999")
		}
		return t, nil
	}
	from = NewInstant(now).Time
	if in.Start != "" {
		if from, p = instant(in.Start, locationQueryStart); p != nil {
			return time.Time{}, time.Time{}, p
		}
	}
	to = from.Add(tvGuideDefaultWindow)
	if in.End != "" {
		if to, p = instant(in.End, locationQueryEnd); p != nil {
			return time.Time{}, time.Time{}, p
		}
	}
	switch {
	case !to.After(from):
		return time.Time{}, time.Time{}, validationProblem(locationQueryEnd, codeInvalid, "end must be after start")
	case to.Sub(from) > tvGuideMaxWindow:
		return time.Time{}, time.Time{}, validationProblem(locationQueryEnd, codeOutOfRange, "the window cannot exceed 6 hours")
	case to.After(tvGuideLatest):
		// Only a default end can be: one given was checked above.
		return time.Time{}, time.Time{}, validationProblem(locationQueryStart, codeOutOfRange, "the window cannot end after the year 9999")
	}
	return from, to, nil
}

// tvGuideItemIDs lists the catalog items the cells of rows play, each once,
// up to the cells a page can hold: rows are kept in order and a page never
// holds more than tvGuideMaxCells cells, so no later cell can be on it.
func tvGuideItemIDs(rows []tv.GuideRow) []string {
	var ids []string
	seen := map[string]struct{}{}
	cells := 0
	for _, row := range rows {
		for _, cell := range row.Cells {
			if cells++; cells > tvGuideMaxCells {
				return ids
			}
			if cell.MediaItemID == "" {
				continue
			}
			if _, ok := seen[cell.MediaItemID]; !ok {
				seen[cell.MediaItemID] = struct{}{}
				ids = append(ids, cell.MediaItemID)
			}
		}
	}
	return ids
}

// tvGuideBudget counts what a page holds against the response's limits. A
// summary is counted once, with the first cell that names it.
type tvGuideBudget struct {
	cells, size int
	summaries   map[string]TVProgramSummary
	// used are the summaries of the cells counted so far.
	used map[string]TVProgramSummary
}

// summaryBytes is what the summaries cells name add to the body that it
// does not hold yet, and the ids of those summaries.
func (b *tvGuideBudget) summaryBytes(cells []TVGuideCell, pending map[string]struct{}) (int, []string) {
	size := 0
	var ids []string
	for _, cell := range cells {
		if cell.Program == nil || cell.Program.MediaItemID == nil {
			continue
		}
		id := string(*cell.Program.MediaItemID)
		summary, ok := b.summaries[id]
		if !ok {
			continue
		}
		if _, held := b.used[id]; held {
			continue
		}
		if _, held := pending[id]; held {
			continue
		}
		// A summary is strings, numbers and booleans, which always encode.
		encoded, _ := json.Marshal(summary)
		key, _ := json.Marshal(id)
		pending[id] = struct{}{}
		ids = append(ids, id)
		size += len(key) + len(encoded) + 2
	}
	return size, ids
}

func (b *tvGuideBudget) hold(ids []string) {
	for _, id := range ids {
		if b.used == nil {
			b.used = map[string]TVProgramSummary{}
		}
		b.used[id] = b.summaries[id]
	}
}

// tvGuideRows renders the rows of a page that fit the response's limits, the
// summaries their cells name, and the end of the window they cover. Rows are
// kept whole while the cells and the encoded bytes, summaries included, stay
// within the limits; the first that would pass one ends the page. A first
// row that alone passes a limit is kept cut short: its cells up to the
// limit, at least one, and the window ends where the last kept cell does.
// The row's text and a summary's are bounded (tvGuideRowOf,
// tvProgramSummaryOf), so that one cell always fits and no page passes the
// size limit. withItems names each program's catalog item, which is what
// keys summaries.
func tvGuideRows(rows []tv.GuideRow, now, to time.Time, withItems bool, summaries map[string]TVProgramSummary) ([]TVGuideRow, map[string]TVProgramSummary, time.Time, error) {
	out := make([]TVGuideRow, 0, len(rows))
	budget := tvGuideBudget{size: tvGuideEnvelopeBytes, summaries: summaries}
	for _, row := range rows {
		rendered := tvGuideRowOf(row, now, withItems)
		// The body is encoded without HTML escaping, so a row is never
		// longer in it than here.
		encoded, err := json.Marshal(rendered)
		if err != nil {
			return nil, nil, time.Time{}, err
		}
		extra, ids := budget.summaryBytes(rendered.Cells, map[string]struct{}{})
		rowBytes := len(encoded) + 1 + extra
		if budget.cells+len(rendered.Cells) <= tvGuideMaxCells && budget.size+rowBytes <= tvGuideMaxBytes {
			out = append(out, rendered)
			budget.cells += len(rendered.Cells)
			budget.size += rowBytes
			budget.hold(ids)
			continue
		}
		if len(out) == 0 {
			if rendered.Cells, err = tvGuideCellsWithin(rendered, &budget); err != nil {
				return nil, nil, time.Time{}, err
			}
			out = append(out, rendered)
			to = rendered.Cells[len(rendered.Cells)-1].EndAt.Time
		}
		break
	}
	return out, budget.used, to, nil
}

// tvGuideCellsWithin returns the longest run of a row's first cells that
// fits the response's limits by itself, with the summaries they name, and
// holds those summaries in budget. It is never fewer than one, and one
// always fits: see the tvGuide*Chars and tvSummary* bounds.
func tvGuideCellsWithin(row TVGuideRow, budget *tvGuideBudget) ([]TVGuideCell, error) {
	channel, err := json.Marshal(row.Channel)
	if err != nil {
		return nil, err
	}
	size := tvGuideEnvelopeBytes + len(channel) + len(`{"channel":,"cells":[]}`)
	keep := 0
	pending := map[string]struct{}{}
	for i, cell := range row.Cells[:min(len(row.Cells), tvGuideMaxCells)] {
		encoded, err := json.Marshal(cell)
		if err != nil {
			return nil, err
		}
		extra, ids := budget.summaryBytes(row.Cells[i:i+1], pending)
		if size += len(encoded) + 1 + extra; size > tvGuideMaxBytes && keep > 0 {
			break
		}
		budget.hold(ids)
		keep++
	}
	return row.Cells[:keep], nil
}

func tvGuideRowOf(row tv.GuideRow, now time.Time, withItems bool) TVGuideRow {
	cells := make([]TVGuideCell, 0, len(row.Cells))
	for _, cell := range row.Cells {
		rendered := TVGuideCell{StartAt: NewInstant(cell.StartAt), EndAt: NewInstant(cell.EndAt)}
		if cell.Program != nil {
			rendered.Status = tvGuideCellProgram
			rendered.Program = new(tvGuideProgramOf(*cell.Program, row.Channel.Channel))
			if withItems && cell.MediaItemID != "" {
				rendered.Program.MediaItemID = new(ID(cell.MediaItemID))
			}
		} else if cell.Block != nil {
			rendered.Status = tvGuideCellBlock
			rendered.Block = &TVGuideBlock{StartAt: NewInstant(cell.Block.StartAt), EndAt: NewInstant(cell.Block.EndAt), ProgramCount: cell.Block.Programs}
		} else {
			rendered.Status = tvGuideCellUnavailable
			rendered.Reason = string(cell.Unavailable)
		}
		cells = append(cells, rendered)
	}
	return TVGuideRow{Channel: tvGuideChannelOf(row.Channel, now), Cells: cells}
}

// tvGuideChannelOf is tvChannelOf with its text cut to the guide's bounds.
func tvGuideChannelOf(c tv.VisibleChannel, now time.Time) TVChannel {
	channel := tvChannelOf(c, now)
	channel.Name = clipText(channel.Name, tvGuideTextChars)
	channel.Number = clipText(channel.Number, tvGuideLabelChars)
	channel.Callsign = clipText(channel.Callsign, tvGuideLabelChars)
	channel.ContentRating = clipText(channel.ContentRating, tvGuideLabelChars)
	channel.Tags = clipList(channel.Tags)
	if channel.Matched != nil {
		channel.Matched.ProgramTitle = clipText(channel.Matched.ProgramTitle, tvGuideTextChars)
	}
	if len(channel.LogoURL) > tvSummaryURLBytes {
		channel.LogoURL = ""
	}
	if len(channel.OnScreenLogoURL) > tvSummaryURLBytes {
		channel.OnScreenLogo, channel.OnScreenLogoURL = nil, ""
	}
	return channel
}

// tvGuideProgramOf is tvProgramOf with its text cut to the guide's bounds.
func tvGuideProgramOf(p tv.Program, channel tv.Channel) TVProgram {
	program := tvProgramOf(p, channel)
	program.Title = clipText(program.Title, tvGuideTextChars)
	program.Subtitle = clipText(program.Subtitle, tvGuideTextChars)
	program.Rating = clipText(program.Rating, tvGuideLabelChars)
	program.Categories = clipList(program.Categories)
	return program
}

// tvClipBackoff is how many characters clipText gives up to keep a cut from
// landing inside a combining sequence.
const tvClipBackoff = 16

// clipText returns at most the first chars characters (code points) of s,
// never part of one. It moves the cut back, by at most tvClipBackoff
// characters, so that it does not part a base character from the combining
// marks after it, an emoji from its skin-tone modifier, or the halves of a
// zero-width-joiner sequence; a sequence longer than that is cut where the
// bound falls. It knows nothing else of grapheme clusters (a flag's two
// regional indicators, conjoining Hangul jamo), so a cut can still fall
// inside what a reader sees as one character. Guide text is display text: a
// client keys on program.id and channel.id, never on a title.
func clipText(s string, chars int) string {
	// A string of at most chars bytes has at most chars characters.
	if len(s) <= chars {
		return s
	}
	cut, seen := len(s), 0
	for i := range s {
		if seen == chars {
			cut = i
			break
		}
		seen++
	}
	end := cut
	for range tvClipBackoff {
		if end == 0 || end == len(s) {
			break
		}
		next, _ := utf8.DecodeRuneInString(s[end:])
		last, size := utf8.DecodeLastRuneInString(s[:end])
		if !joinsThePrevious(next) && last != zeroWidthJoiner {
			return s[:end]
		}
		end -= size
	}
	return s[:cut]
}

const zeroWidthJoiner = '\u200d'

// joinsThePrevious reports whether r renders as part of the character before
// it: a combining mark (which the variation selectors are), a zero-width
// joiner, or an emoji skin-tone modifier.
func joinsThePrevious(r rune) bool {
	return unicode.In(r, unicode.M) || r == zeroWidthJoiner || (r >= 0x1F3FB && r <= 0x1F3FF)
}

// clipList returns the first tvGuideListItems of list, each cut to
// tvGuideListItemChars characters.
func clipList(list []string) []string {
	clipped := make([]string, min(len(list), tvGuideListItems))
	for i := range clipped {
		clipped[i] = clipText(list[i], tvGuideListItemChars)
	}
	return clipped
}
