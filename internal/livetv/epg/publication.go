package epg

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A publication takes a bounded set of channels in each transaction, and
// limits the number of new programs in it, except that a single schedule
// always stays whole.
const (
	publicationChunk    = 50
	publicationPrograms = 2000
)

// writtenChannel is a channel a publication went over, and whether that
// changed anything of it.
type writtenChannel struct {
	id      string
	changed bool
}

type publication struct {
	sourceID   string
	generation int64
	channels   map[string]schedule
}

type schedule struct {
	key    string
	rows   []row
	capped int
}

// Keep a channel's schedule together even when it exceeds the program budget.
func (g *publication) batchSize(ids []string) int {
	n := min(len(ids), publicationChunk)
	programs := 0
	for i, id := range ids[:n] {
		programs += len(g.channels[id].rows)
		if i > 0 && programs > publicationPrograms {
			return i
		}
	}
	return n
}

func lockGeneration(ctx context.Context, tx pgx.Tx, sourceID string, generation int64) error {
	var current int64
	if err := tx.QueryRow(ctx, `SELECT config_generation FROM tv_epg_sources WHERE id = $1 FOR SHARE`, sourceID).Scan(&current); err != nil {
		return storeError(err)
	}
	if current != generation {
		return livetv.ErrStale
	}
	return nil
}

type lockedChannel struct{ ID, Key string }

// writeChunk publishes to the channels ids. It checks each mapping again
// under the lock, then reads the rows in a separate statement to see any
// writer that committed while it waited.
// No edit or cue escapes a batch that rolls back.
func (p *Publisher) writeChunk(ctx context.Context, ids []string, now time.Time, guide *publication) ([]writtenChannel, error) {
	var out []writtenChannel
	err := p.inChannelTx(ctx, func(tx pgx.Tx) error {
		if err := lockGeneration(ctx, tx, guide.sourceID, guide.generation); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, guide_channel_key FROM tv_channels
			WHERE id = ANY($1) AND `+shownChannels+` AND guide_source_id = $2 AND guide_match IN ('override', 'guide_id', 'name')
			ORDER BY id FOR NO KEY UPDATE`, ids, guide.sourceID)
		if err != nil {
			return storeError(err)
		}
		channels, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lockedChannel])
		if err != nil {
			return storeError(err)
		}
		from := now.Add(-livetv.GuidePast)
		locked := make([]string, len(channels))
		var reaching []string
		var starts []time.Time
		for i, c := range channels {
			locked[i] = c.ID
			// Only the first can start before the window (normalize).
			if s := guide.channels[c.ID]; s.key == c.Key && len(s.rows) > 0 && s.rows[0].Start.Before(from) {
				reaching, starts = append(reaching, c.ID), append(starts, s.rows[0].Start)
			}
		}
		if err := clearExpired(ctx, tx, reaching, starts, from); err != nil {
			return err
		}

		var programs plan
		err = readTimelines(ctx, tx, locked, from, func(i int, stored []row) error {
			c := channels[i]
			schedule := guide.channels[c.ID]
			if schedule.key != c.Key {
				return nil
			}
			p.openIcons(stored)
			edits := planPublication(stored, schedule.rows, now)
			out = append(out, writtenChannel{id: c.ID, changed: edits.changesSchedule()})
			programs.renewIcons = append(programs.renewIcons, edits.renewIcons...)
			if !edits.changesSchedule() && len(edits.moved) == 0 {
				return nil
			}
			if err := p.sealIcons(&edits); err != nil {
				return err
			}
			programs.appendChannel(c.ID, edits)
			return nil
		})
		if err != nil {
			return err
		}
		return programs.apply(ctx, tx, guide.generation)
	})
	return out, err
}

// clearExpired deletes the rows that ended by from, which readTimelines
// leaves out, where a program starting at starts[i] on channel ids[i] and
// reaching past from takes their time: one of the same start would refuse
// it. Prune deletes them anyway, and may be doing so: this waits for it.
func clearExpired(ctx context.Context, tx pgx.Tx, ids []string, starts []time.Time, from time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		DELETE FROM tv_epg_programs p USING unnest($1::text[], $2::timestamptz[]) AS t (channel_id, start_at)
		WHERE p.channel_id = t.channel_id AND p.start_at < $3 AND p.end_at <= $3 AND p.end_at > t.start_at
		  AND p.origin IN ('xmltv', 'placeholder')`, ids, starts, from)
	return storeError(err)
}

func (p *plan) appendChannel(channelID string, edits plan) {
	for i := range edits.updates {
		edits.updates[i].ChannelID = channelID
	}
	for i := range edits.inserts {
		edits.inserts[i].ChannelID = channelID
	}
	p.moved = append(p.moved, edits.moved...)
	p.deletes = append(p.deletes, edits.deletes...)
	p.updates = append(p.updates, edits.updates...)
	p.inserts = append(p.inserts, edits.inserts...)
}
