package epg

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// guideMisses is how long a channel's guide channel has been missing from
// its guide's applied refreshes; zero for a channel that has it.
type guideMisses struct {
	count int
	since time.Time
}

// missesJoin joins the misses a channel has with the guide source it is
// mapped to now, as missesColumns; misses with a source it has left count
// for nothing, but say which source has the channel back once it lists it
// again (livetv.MappableChannel.TakenFrom).
const (
	missesJoin = ` LEFT JOIN tv_channel_guide_misses gm ON gm.channel_id = tv_channels.id AND gm.epg_source_id = tv_channels.guide_source_id`
	// COALESCE of since only avoids a NULL: misses is 0 beside it.
	missesColumns = `COALESCE(gm.misses, 0), COALESCE(gm.since, 'epoch'::timestamptz)`
)

// recordMisses counts one more applied refresh of the guide source for the
// channels missing from it, and forgets the misses of every other channel.
// One in missing that another source has taken meanwhile is left as it is.
//
// The channels are locked before any row of misses, as a delete of channels
// locks them before it takes their misses by cascade.
func (s *Store) recordMisses(ctx context.Context, tx pgx.Tx, guideSourceID string, missing []string) error {
	if missing == nil {
		// An empty array, not NULL, which would forget nothing.
		missing = []string{}
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`, missing); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_channel_guide_misses WHERE epg_source_id = $1 AND NOT (channel_id = ANY($2))`,
		guideSourceID, missing); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO tv_channel_guide_misses AS gm (channel_id, epg_source_id, misses, since)
		SELECT id, $1, 1, $3 FROM tv_channels WHERE id = ANY($2) AND guide_source_id = $1 ORDER BY id
		ON CONFLICT (channel_id) DO UPDATE SET epg_source_id = EXCLUDED.epg_source_id,
			misses = CASE WHEN gm.epg_source_id = EXCLUDED.epg_source_id THEN gm.misses + 1 ELSE 1 END,
			since = CASE WHEN gm.epg_source_id = EXCLUDED.epg_source_id THEN gm.since ELSE EXCLUDED.since END`,
		guideSourceID, missing, s.now())
	return err
}

// coverage is when the last listing a guide source gives each channel ends,
// in the past for a channel that has run out: before a publication, and from
// it, where one that has none since livetv.GuidePast is left out.
type coverage struct {
	before, ends map[string]time.Time
	// kept are the channels the publication left as they were.
	kept []string
}

// coveredBefore reads coverage.before for the shown channels, at the cost of
// this guide source rather than of every guide on the server. Nearly every
// channel that has its rows is mapped to it, and is answered from its last
// row by the index on channel and start: reading all the rows costs several
// times more once a guide feeds tens of thousands of channels. A channel
// mapped to another guide since, or to none, may still hold its rows. The
// planner can start from those channels or from the source's rows; which is
// cheaper depends on the source, so each run is planned for its arguments.
//
// OFFSET 0 keeps the source out of each channel's lookup: the planner takes
// it to be independent of the channel, and would search the index on source,
// which lists every row of the guide, once per channel.
func (p *Publisher) coveredBefore(ctx context.Context, guideSourceID string, now time.Time) (map[string]time.Time, error) {
	//nolint:rowserrcheck // pgx.ForEachRow answers the rows' error
	rows, err := p.pool.Query(ctx, `
		SELECT c.id, last.end_at FROM (SELECT id FROM tv_channels WHERE guide_source_id = $1 AND `+shownChannels+`) c CROSS JOIN LATERAL (
			SELECT end_at FROM (SELECT end_at, epg_source_id FROM tv_epg_programs
				WHERE channel_id = c.id AND start_at > $2 ORDER BY start_at DESC OFFSET 0) p
			WHERE epg_source_id = $1 LIMIT 1) last
		UNION ALL
		(SELECT DISTINCT ON (channel_id) channel_id, end_at FROM tv_epg_programs
			WHERE epg_source_id = $1 AND start_at > $2
			  AND channel_id IN (SELECT id FROM tv_channels WHERE guide_source_id IS DISTINCT FROM $1 AND `+shownChannels+`)
			ORDER BY channel_id, start_at DESC)`,
		database.PlanPerRunArgs(p.pool, []any{guideSourceID, now.Add(-livetv.GuidePast)})...)
	if err != nil {
		return nil, storeError(err)
	}
	covered := map[string]time.Time{}
	var (
		id  string
		end time.Time
	)
	_, err = pgx.ForEachRow(rows, []any{&id, &end}, func() error {
		covered[id] = end
		return nil
	})
	return covered, storeError(err)
}

// counts are how many channels lost and gained listings ahead of now.
func (c coverage) counts(now time.Time) (lost, gained int) {
	for id, end := range c.before {
		if end.After(now) && !c.ends[id].After(now) {
			lost++
		}
	}
	for id, end := range c.ends {
		if end.After(now) && !c.before[id].After(now) {
			gained++
		}
	}
	return lost, gained
}

// runOut is when each channel the source feeds runs out of listings, or has,
// sorted: by what the publication gave it, or by what it keeps.
func (c coverage) runOut() []time.Time {
	ends := slices.Collect(maps.Values(c.ends))
	for _, id := range c.kept {
		if end, had := c.before[id]; had {
			ends = append(ends, end)
		}
	}
	slices.SortFunc(ends, time.Time.Compare)
	return ends
}
