package epg

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// MappableChannel answers one live channel as matching reads it; a
// scheduled channel, which has no guide mapping, is not found.
func (s *Store) MappableChannel(ctx context.Context, id string) (livetv.MappableChannel, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+mappingColumns+` FROM tv_channels`+missesJoin+` WHERE id = $2 AND `+liveChannels,
		s.now().Add(-livetv.SharedIDAbsentFor), id)
	if err != nil {
		return livetv.MappableChannel{}, storeError(err)
	}
	channel, err := pgx.CollectExactlyOneRow(rows, s.scanMappable)
	if err != nil {
		return channel, storeError(err)
	}
	channel.Scopes, err = readScopes(ctx, s.pool)
	return channel, storeError(err)
}

// SourceChannel answers a live channel as an administrator maps it.
func (s *Store) SourceChannel(ctx context.Context, id string) (livetv.SourceChannel, error) {
	channel, err := s.sourceChannel(ctx, s.pool, id, "")
	return channel, storeError(err)
}

// GuideChannelsByKey answers the guide channels of a guide source whose key
// is key, or is key but for case: what a suggestion offers by the guide id
// when the source's names are not read whole (livetv.GuideNamesCache).
func (s *Store) GuideChannelsByKey(ctx context.Context, id, key string) ([]livetv.GuideChannel, error) {
	if _, err := s.GetGuideSource(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT channel_key, display_names, declarations, declared FROM tv_epg_source_channels
		WHERE epg_source_id = $1 AND lower(channel_key) = lower($2) ORDER BY channel_key COLLATE "C"`, id, key)
	if err != nil {
		return nil, storeError(err)
	}
	channels, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.GuideChannel, error) {
		var c livetv.GuideChannel
		err := row.Scan(&c.Key, &c.DisplayNames, &c.Declarations, &c.Declared)
		return c, err
	})
	return channels, storeError(err)
}

func (s *Store) AllGuideChannels(ctx context.Context, id string) ([]livetv.GuideChannel, error) {
	if _, err := s.GetGuideSource(ctx, id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT channel_key, display_names, declarations, declared FROM tv_epg_source_channels WHERE epg_source_id = $1 ORDER BY channel_key COLLATE "C"`, id)
	if err != nil {
		return nil, storeError(err)
	}
	channels, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (livetv.GuideChannel, error) {
		var c livetv.GuideChannel
		err := row.Scan(&c.Key, &c.DisplayNames, &c.Declarations, &c.Declared)
		return c, err
	})
	return channels, storeError(err)
}

// GuideSourceAt answers the id of the guide source read from a web address,
// or "" when none is.
func (s *Store) GuideSourceAt(ctx context.Context, address livetv.Secret) (string, error) {
	sources, err := s.ListGuideSources(ctx)
	if err != nil {
		return "", err
	}
	for _, source := range sources {
		if !source.ConfigPresent {
			continue
		}
		if config, _, err := s.Config(ctx, source.ID); err == nil && livetv.SameAddress(config.Location.URL, address) {
			return source.ID, nil
		}
	}
	return "", nil
}
