package tv

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/idgen"
)

// Reads and writes that only this package's tests make.

const sourceColumns = `id, kind, name, enabled, revision, created_at, updated_at`

func scanSource(row pgx.CollectableRow) (Source, error) {
	var s Source
	err := row.Scan(&s.ID, &s.Kind, &s.Name, &s.Enabled, &s.Revision, &s.CreatedAt, &s.UpdatedAt)
	return s, err
}

func (r *Repository) CreateSource(ctx context.Context, in Source) (Source, error) {
	id, err := idgen.NextID()
	if err != nil {
		return Source{}, err
	}
	return queryOne(ctx, r.db, scanSource, `
		INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, $2, $3, $4)
		RETURNING `+sourceColumns, id, in.Kind, in.Name, in.Enabled)
}

func (r *Repository) GetCollection(ctx context.Context, id string) (Collection, error) {
	return queryOne(ctx, r.db, scanCollection, `SELECT `+collectionColumns+` FROM tv_collections WHERE id = $1`, id)
}

// SlotAt returns the slot on air on a channel at at, or ErrNotFound when the
// channel's timeline has none there: before its first run, in a hole a
// removed file left, or with nothing to play. The slot's Slot().PositionAt(at)
// is where in the file the channel is.
func (r *Repository) SlotAt(ctx context.Context, channelID string, at time.Time) (Program, error) {
	// Slots of a channel never overlap, so the newest one that started is the
	// only one that can be on air; the unique index finds it directly.
	return queryOne(ctx, r.db, scanProgram, `
		SELECT newest.* FROM (
			SELECT `+programColumns+` FROM tv_epg_programs
			WHERE channel_id = $1 AND start_at <= $2
			ORDER BY start_at DESC LIMIT 1
		) newest WHERE end_at > $2`, channelID, at)
}

// buildLineup lays out a lineup of the given rows for the viewer, as one
// snapshot read them: channels already narrowed by rule 2, the collections,
// and their channels in position order.
func buildLineup(v viewer, channels []Channel, collections []Collection, members []CollectionChannel) lineup {
	return everyView(v, newLineupBase(channels, collections, members, false), nil)
}

// everyView is buildView for a profile whose account has every channel, unless
// the test says what it has.
func everyView(v viewer, base *lineupBase, rated map[string]string) lineup {
	if v.setting.Mode == "" {
		v.setting.Mode = liveaccess.ModeAll
	}
	return buildView(v, base, rated)
}

// given is v as a limited profile to which the collections were added.
func given(v viewer, collections ...string) viewer {
	v.limited, v.targets = true, nil
	for _, id := range collections {
		v.targets = append(v.targets, liveaccess.ProfileTarget{Target: liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: id}})
	}
	return v
}
