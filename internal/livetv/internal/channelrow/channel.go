// Package channelrow reads live channels for the admin source list and guide edits.
package channelrow

import (
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Columns selects the fields of an admin channel in Scan's order. A channel
// its source lists was last seen when the source was last refreshed; its own
// last_seen_at is written when it goes absent.
const Columns = `id, source_id, source_channel_id, number, name, callsign, enabled, present, tags, content_rating, artwork_ref, color,
	guide_min_duration_seconds, program_kind, revision, created_at, updated_at,
	key_method, source_name, source_number, source_group, name_overridden, number_overridden, guide_id,
	CASE WHEN present THEN COALESCE((SELECT s.last_success_at FROM tv_sources s WHERE s.id = tv_channels.source_id), last_seen_at) ELSE last_seen_at END,
	video_codec, audio_codec, unsupported_reason, unsupported_at, COALESCE(guide_source_id, ''), guide_channel_key, guide_match,
	placeholder_seconds, CASE WHEN NOT present THEN (SELECT GREATEST(s.remove_unlisted_after_days::bigint * 86400
		- (s.removal_clock - COALESCE(tv_channels.absent_clock, 0)), 0) FROM tv_sources s WHERE s.id = tv_channels.source_id) END`

// Scan reads Columns and clears an expired playback mark.
func Scan(now time.Time) pgx.RowToFunc[livetv.SourceChannel] {
	return func(row pgx.CollectableRow) (livetv.SourceChannel, error) {
		var c livetv.SourceChannel
		var placeholder int
		var removalIn *int64
		err := row.Scan(&c.ID, &c.SourceID, &c.SourceChannelID, &c.Number, &c.Name, &c.Callsign, &c.Enabled, &c.Present, &c.Tags,
			&c.ContentRating, &c.ArtworkRef, &c.Color, &c.GuideMinSeconds, &c.ProgramKind, &c.Revision, &c.CreatedAt, &c.UpdatedAt,
			&c.KeyMethod, &c.SourceName, &c.SourceNumber, &c.SourceGroup, &c.NameOverridden, &c.NumberOverridden, &c.GuideID,
			&c.LastSeenAt, &c.VideoCodec, &c.AudioCodec, &c.Unsupported, &c.UnsupportedAt, &c.Guide.GuideSourceID, &c.Guide.ChannelKey,
			&c.Guide.Match, &placeholder, &removalIn)
		c.Guide.Placeholder = time.Duration(placeholder) * time.Second
		if removalIn != nil {
			in := time.Duration(*removalIn) * time.Second
			c.RemovalIn = &in
		}
		if Lapsed(c.UnsupportedAt, now) {
			c.Unsupported, c.UnsupportedAt = "", nil
		}
		return c, err
	}
}

// Lapsed reports whether a mark made when opening a stream has expired.
func Lapsed(since *time.Time, now time.Time) bool {
	return since != nil && now.Sub(*since) > livetv.UnplayableFor
}
