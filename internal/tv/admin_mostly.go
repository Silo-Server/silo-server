package tv

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

const (
	// mostlyWindow is how much of the guide says what a channel mostly
	// shows, from now on: a whole day, so no part of it weighs more.
	mostlyWindow = 24 * time.Hour
	// mostlyKept is how long the answer is kept with the index.
	mostlyKept = 5 * time.Minute
)

// adminMostly is what each channel of an index mostly shows, by place.
type adminMostly struct {
	mu    sync.Mutex
	at    time.Time
	kinds []programkind.Kind
}

// mostly is the kind each channel of the index mostly shows, by place: the
// one an administrator chose for it, or else the kind of more than half the
// time its guide fills over the next day; "" for a channel with neither.
func (a *AdminChannels) mostly(ctx context.Context, x *adminIndex) ([]programkind.Kind, error) {
	x.mostly.mu.Lock()
	defer x.mostly.mu.Unlock()
	now := a.now()
	if age := now.Sub(x.mostly.at); x.mostly.kinds != nil && age >= 0 && age < mostlyKept {
		return x.mostly.kinds, nil
	}
	type airtime struct {
		all    float64
		byKind map[programkind.Kind]float64
	}
	shown := map[int32]*airtime{}
	rows, err := a.repo.db.Query(ctx, `
		SELECT channel_id, origin, categories, inferred_kind, season_number IS NOT NULL OR episode_number IS NOT NULL,
			SUM(EXTRACT(EPOCH FROM LEAST(end_at, $2) - GREATEST(start_at, $1)))::float8
		FROM tv_epg_programs
		WHERE end_at > $1 AND start_at < $2 AND origin <> 'placeholder'
		GROUP BY 1, 2, 3, 4, 5`, now, now.Add(mostlyWindow))
	if err != nil {
		return nil, err
	}
	var (
		id, origin, inferred string
		categories           []string
		numbered             bool
		seconds              float64
	)
	if _, err := pgx.ForEachRow(rows, []any{&id, &origin, &categories, &inferred, &numbered, &seconds}, func() error {
		place, ok := x.base.index[id]
		if !ok {
			return nil
		}
		program := Program{Origin: ProgramOrigin(origin), Categories: categories, InferredKind: programkind.Kind(inferred)}
		if numbered {
			program.EpisodeNumber = new(int)
		}
		channel := x.base.channels[place]
		channel.Group = ViewerGroup(channel.SourceGroup) // the index keeps the source's text alone
		kind, _ := program.Kind(channel)
		air := shown[place]
		if air == nil {
			air = &airtime{byKind: map[programkind.Kind]float64{}}
			shown[place] = air
		}
		air.all += seconds
		air.byKind[kind] += seconds
		return nil
	}); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kinds := make([]programkind.Kind, len(x.base.channels))
	for place := range kinds {
		if chosen := x.base.channels[place].ProgramKind; chosen != "" {
			if chosen != programkind.None {
				kinds[place] = chosen
			}
			continue
		}
		air := shown[int32(place)]
		if air == nil {
			continue
		}
		for kind, seconds := range air.byKind {
			if seconds > air.all/2 {
				kinds[place] = kind
			}
		}
	}
	x.mostly.kinds, x.mostly.at = kinds, now
	return kinds, nil
}
