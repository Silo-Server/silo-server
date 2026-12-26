package tv

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

const (
	// onNowLookahead is how many of a channel's slots after the one on air
	// OnNow reads. It is what keeps a page's cost the same for a channel of
	// feature films and one of one-minute clips: the read is of slots, never
	// of a stretch of time. It is one number whatever list is asked for, so
	// what is next does not depend on the list, and asking for a longer list
	// reaches no further. It leaves room for the longest list behind five
	// slots the profile may not play.
	onNowLookahead = 10
	// MaxOnNowUpcoming is the most programs after the one on air a row lists.
	MaxOnNowUpcoming = 5
	// onNowHorizon is how far ahead a channel with no slot after the instant
	// is laid out as having nothing to play.
	onNowHorizon = 24 * time.Hour
)

// OnNowQuery asks for one page of what is on air: the channels query lists,
// from the Offset-th on, at most Limit of them, at the moment At.
type OnNowQuery struct {
	ChannelQuery
	// ChannelID, when set, asks for one channel's row instead of the listed
	// channels: a channel the profile may see, listed or not, as
	// VisibleChannel reads it. A channel outside the projection answers
	// ErrNotFound. The ChannelQuery is not applied to it.
	ChannelID string
	// ListPosition says where the page opens; with ChannelID it is not
	// read but for Offset.
	ListPosition
	Limit int
	At    time.Time
	// Upcoming is how many programs after the one on air each row lists, at
	// most MaxOnNowUpcoming; zero lists none.
	Upcoming int
}

// OnNowRow is what one channel has on air at a moment and what follows.
type OnNowRow struct {
	// Now is the tune answer for the moment: CanTune answers the same for the
	// same channel, profile and instant. Its LineupRevision is the page's.
	Now Tune
	// Next is the first slot after the moment's cell that the profile may
	// play, among the onNowLookahead slots that follow the one on air; nil
	// when none of them is, or nothing is scheduled. It need not start where
	// Now ends: time the profile has nothing to play in can lie between.
	Next *GuideCell
	// Upcoming are the first programs after the moment's cell that the
	// profile may play, in order, at most the query's Upcoming: single
	// programs, never blocks. The first is Next. A program the profile may
	// not play is left out, as the guide leaves it out, so two neighbors
	// need not follow one another in time.
	Upcoming []GuideCell
}

// OnNowPage is one page of what is on air.
type OnNowPage struct {
	LineupRevision string
	Rows           []OnNowRow
	Search         SearchState
	// Channels is how many channels the query lists in all.
	Channels int
	// Offset is where in the list the page starts: the query's ListPosition
	// resolved.
	Offset int
}

// OnNow returns, for one page of the channels VisibleChannels lists for the
// same ChannelQuery and in that order, what is on air at query.At and what
// follows it. Every listed channel has a row, one with nothing to play too.
//
// The page costs the lineup's reads, one read of slots and one file check,
// whatever the number of channels and however short their slots are: of each
// channel it reads the slot that started last and the onNowLookahead after
// it, through the index on (channel_id, start_at). Slots are decided as the
// guide decides them (lineup.cells), so a row shows nothing the guide would
// not, and what it says of a hidden slot is what the guide says: that the
// time has nothing to play.
func (p *Projector) OnNow(ctx context.Context, scope access.Scope, query OnNowQuery) (OnNowPage, error) {
	if query.Offset < 0 || query.Limit < 0 {
		return OnNowPage{}, fmt.Errorf("%w: the page starts or ends before the first channel", ErrInvalidInput)
	}
	if query.Upcoming < 0 || query.Upcoming > MaxOnNowUpcoming {
		return OnNowPage{}, fmt.Errorf("%w: a row lists from 0 to %d programs after the one on air", ErrInvalidInput, MaxOnNowUpcoming)
	}
	var page OnNowPage
	err := p.withListLineup(ctx, scope, listQuery(query.ChannelQuery, query.ChannelID), query.At, func(tx *Repository, l lineup) (err error) {
		var channels []VisibleChannel
		if query.ChannelID != "" {
			// Decided from the lineup alone, before any slot is read, as
			// GuidePage decides it: a withheld channel costs what one that
			// never existed does.
			channel, err := l.channel(query.ChannelID)
			if err != nil {
				return err
			}
			channels, page.Channels = pageOf([]VisibleChannel{channel}, query.Offset, query.Limit), 1
			page.Offset = min(max(query.Offset, 0), 1)
		} else if channels, page.Offset, page.Channels, err = l.listedPage(query.ChannelQuery, query.ListPosition, query.Limit, &page.Search); err != nil {
			return err
		}
		page.LineupRevision = l.revision
		page.Rows, err = tx.onNowRows(ctx, l, channels, query.At, query.Upcoming)
		return err
	})
	if err != nil {
		return OnNowPage{}, err
	}
	return page, nil
}

func (r *Repository) onNowRows(ctx context.Context, l lineup, channels []VisibleChannel, at time.Time, list int) ([]OnNowRow, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	ids := make([]string, len(channels))
	for i, channel := range channels {
		ids[i] = channel.ID
	}
	slots, err := r.listSlotsAround(ctx, ids, at, onNowLookahead)
	if err != nil {
		return nil, err
	}
	var fileIDs []int
	byChannel := make(map[string][]Program, len(channels))
	last := make(map[string]time.Time, len(channels))
	for _, slot := range slots {
		// The slot that started last can have ended: a gap in the timeline.
		if !slot.EndAt.After(at) {
			last[slot.ChannelID] = slot.EndAt
			continue
		}
		byChannel[slot.ChannelID] = append(byChannel[slot.ChannelID], slot)
		if slot.Origin == ProgramOriginScheduled && slot.FileID != nil {
			fileIDs = append(fileIDs, *slot.FileID)
		}
	}
	slices.Sort(fileIDs)
	playable, err := r.playableFileIDs(ctx, l.viewer.filter, slices.Compact(fileIDs))
	if err != nil {
		return nil, err
	}
	rows := make([]OnNowRow, len(channels))
	for i, channel := range channels {
		slots := byChannel[channel.ID]
		slices.SortFunc(slots, func(a, b Program) int { return a.StartAt.Compare(b.StartAt) })
		if len(slots) == 0 || slots[0].StartAt.After(at) {
			// Only the moment's own stretch without a listing is a slot
			// here: what is next is a program.
			gap := listingGaps{channel: channel.Channel, from: at, to: at, after: last[channel.ID]}
			var next time.Time
			if len(slots) > 0 {
				next = slots[0].StartAt
			}
			if none := gap.upTo(next); none != nil {
				slots = slices.Insert(slots, 0, *none)
			}
		}
		// The cells reach as far as the slots read do, so every slot read
		// can be next or in the list, however far ahead it starts. Only
		// program cells are read from them, so that the time past the last
		// slot read is laid out as unavailable says nothing: it is not
		// known to be empty.
		to := at.Add(onNowHorizon)
		for _, slot := range slots {
			if slot.EndAt.After(to) {
				to = slot.EndAt
			}
		}
		cells := l.cells(channel, slots, at, to, playable)
		row := OnNowRow{Now: tuneOf(l.revision, channel, cells[0], at)}
		for j := 1; j < len(cells); j++ {
			if cells[j].Program == nil {
				continue
			}
			if row.Next == nil {
				row.Next = &cells[j]
			}
			if len(row.Upcoming) >= list {
				break
			}
			row.Upcoming = append(row.Upcoming, cells[j])
		}
		rows[i] = row
	}
	return rows, nil
}

// listSlotsAround returns, for each of channelIDs, the slot that started last
// at or before at and the first upcoming slots that start after it, in one
// statement. Each half is a bounded walk of the (channel_id, start_at) index,
// so the cost per channel does not grow with how many slots the channel has
// or how short they are. A channel's slots are laid end to end, so the slot
// that started last is the only one that can be on air.
func (r *Repository) listSlotsAround(ctx context.Context, channelIDs []string, at time.Time, upcoming int) ([]Program, error) {
	return queryAll(ctx, r.db, scanProgram, `
		SELECT p.* FROM unnest($1::text[]) AS c (id)
		CROSS JOIN LATERAL (
			(SELECT `+programColumns+` FROM `+guidePrograms(channelIDs)+`
			 WHERE channel_id = c.id AND start_at <= $2 AND origin <> 'placeholder' ORDER BY start_at DESC LIMIT 1)
			UNION ALL
			(SELECT `+programColumns+` FROM `+guidePrograms(channelIDs)+`
			 WHERE channel_id = c.id AND start_at > $2 AND origin <> 'placeholder' ORDER BY start_at LIMIT $3)
		) p`, textArray(channelIDs), at, upcoming)
}

// listQuery is what a read applies to its list: a one-channel read
// (channelID) applies none, so it neither waits on a search nor refuses one.
func listQuery(query ChannelQuery, channelID string) ChannelQuery {
	if channelID != "" {
		return ChannelQuery{IncludePersonal: strings.HasPrefix(channelID, PersonalChannelPrefix)}
	}
	return query
}
