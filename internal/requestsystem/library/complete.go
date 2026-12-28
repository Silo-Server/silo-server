package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Complete reports, in the caller's transaction, whether the library already
// has everything a request asked for: the movie, or every season named. No
// seasons means the whole series, which takes every regular season that has
// started. It goes by enabled libraries and by nobody's access, and it takes
// no locks.
//
// Every aired episode must have a file. If no episode in the season has an
// air date, one file is enough.
//
// It says nothing about versions. A request that uses any permission beside
// "request" may want a copy the library does not have, so do not call it
// satisfied on this answer.
func Complete(ctx context.Context, tx pgx.Tx, title *pluginv1.RequestTitle, seasons []int32) (bool, error) {
	holdings, err := read(ctx, tx, []*pluginv1.RequestTitle{title}, nil)
	if err != nil {
		return false, err
	}
	held := holdings[0]
	facts := held.facts()
	if held.mediaType != mediaSeries || !facts.GetPresent() {
		return facts.GetPresent(), nil
	}
	// Dates compare in the database's day, as every other count of aired
	// episodes does. A series whose episode list is known to have gaps cannot
	// be called whole.
	var today string
	var gaps bool
	if err := tx.QueryRow(ctx, `
		SELECT current_date::text,
			EXISTS (SELECT 1 FROM media_items WHERE content_id = ANY($1) AND episode_metadata_incomplete)
			OR EXISTS (
				SELECT 1 FROM seasons s
				WHERE s.series_id = ANY($1) AND s.season_number > 0 AND s.air_date <= current_date
				  AND NOT EXISTS (SELECT 1 FROM episodes e WHERE e.series_id = s.series_id AND e.season_number = s.season_number))`,
		held.items).Scan(&today, &gaps); err != nil {
		return false, fmt.Errorf("reading a requested series: %w", err)
	}
	if len(seasons) == 0 && gaps {
		return false, nil
	}
	return CompleteSeasons(facts, seasons, today), nil
}

// CompleteSeries confirms a whole series against the same catalog and
// metadata checks that the store uses before finishing a pending request.
func CompleteSeries(ctx context.Context, pool *pgxpool.Pool, title *pluginv1.RequestTitle) (bool, error) {
	var complete bool
	err := pgx.BeginTxFunc(ctx, pool, snapshot, func(tx pgx.Tx) error {
		var err error
		complete, err = Complete(ctx, tx, title, nil)
		return err
	})
	return complete, err
}

// CompleteSeasons checks a selection against the episodes visible to a viewer
// or to the whole server. An empty selection covers regular seasons only.
func CompleteSeasons(facts *pluginv1.LibraryTitleFacts, seasons []int32, today string) bool {
	whole := len(seasons) == 0
	for _, season := range facts.GetSeasons() {
		aired, upcoming, have := count(season, today)
		if whole && season.GetNumber() > 0 && (aired > 0 || have > 0) {
			seasons = append(slices.Clip(seasons), season.GetNumber())
		}
		complete := have > 0 && upcoming == 0
		if aired > 0 {
			complete = have >= aired
		}
		if slices.Contains(seasons, season.GetNumber()) && !complete {
			return false
		}
	}
	// Every season asked for has to be on record at all.
	return len(seasons) > 0 && !slices.ContainsFunc(seasons, func(number int32) bool {
		return !slices.ContainsFunc(facts.GetSeasons(), func(season *pluginv1.LibrarySeasonFacts) bool { return season.GetNumber() == number })
	})
}

// count returns a season's episodes that have aired, that are dated to air
// later, and that have a file: among the aired ones once any has.
func count(season *pluginv1.LibrarySeasonFacts, today string) (aired, upcoming, have int) {
	haveAired := 0
	for _, episode := range season.GetEpisodes() {
		present := len(episode.GetFiles()) > 0
		switch date := episode.GetAirDate(); {
		case date == "":
		case date <= today:
			aired++
			if present {
				haveAired++
			}
		default:
			upcoming++
		}
		if present {
			have++
		}
	}
	if aired > 0 {
		have = haveAired
	}
	return aired, upcoming, have
}
