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
		locked := make([]string, len(channels))
		for i, c := range channels {
			locked[i] = c.ID
		}

		var programs plan
		err = readTimelines(ctx, tx, locked, now.Add(-livetv.GuidePast), func(i int, stored []row) error {
			c := channels[i]
			schedule := guide.channels[c.ID]
			if schedule.key != c.Key {
				return nil
			}
			p.openIcons(stored)
			edits := planPublication(stored, schedule.rows, now)
			out = append(out, writtenChannel{id: c.ID, changed: edits.changesSchedule()})
			programs.renewIcons = append(programs.renewIcons, edits.renewIcons...)
			if !edits.changesSchedule() {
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

func (p *plan) appendChannel(channelID string, edits plan) {
	for i := range edits.updates {
		edits.updates[i].ChannelID = channelID
	}
	for i := range edits.inserts {
		edits.inserts[i].ChannelID = channelID
	}
	p.deletes = append(p.deletes, edits.deletes...)
	p.updates = append(p.updates, edits.updates...)
	p.inserts = append(p.inserts, edits.inserts...)
}
