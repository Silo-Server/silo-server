package sourcestore

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

var _ livetv.Playability = (*Store)(nil)

// markSQL stores a mark, keeping the codecs already on the row where the
// mark has none (a scrambled stream says nothing; the lineup's declared
// codecs stay, so an unchanged refresh does not take them for a change),
// and never puts a timed mark over the source's own verdict, which has no
// age.
const markSQL = `
	UPDATE tv_channels SET unsupported_reason = $2,
		video_codec = CASE WHEN $3 = '' THEN video_codec ELSE $3 END,
		audio_codec = CASE WHEN $4 = '' THEN audio_codec ELSE $4 END,
		unsupported_at = $5, revision = revision + 1, updated_at = $6
	WHERE id = $1 AND source_id <> 'scheduled'
	  AND NOT ($5::timestamptz IS NOT NULL AND unsupported_reason <> '' AND unsupported_at IS NULL)`

// MarkUnplayable is livetv.Playability: it stores the mark on the channel,
// with the codecs found and when (Since; zero for the source's own verdict,
// which has no age), and gives the channel a new revision, since the admin
// channel answer shows it. Viewers are told, whose lists show it too.
func (s *Store) MarkUnplayable(ctx context.Context, channelID string, mark livetv.Unplayable) error {
	marked, err := s.mark(ctx, s.db, channelID, mark, markSQL)
	if marked {
		s.told(ctx, "", []string{channelID})
	}
	return err
}

// MarkUnplayableIf is MarkUnplayable for a mark found by an open, applied
// only if the channel's address is still the one that open read (version,
// from LocatorVersion). A refresh that moved the channel meanwhile wrote a
// new version, and the late mark of the old address is dropped: it must not
// lock a working address out. The channel is locked first and the version
// checked in a statement after it: a refresh holding the channel is waited
// for, and its new address seen, where one statement would compare against
// the address as it was when that statement began.
func (s *Store) MarkUnplayableIf(ctx context.Context, channelID string, mark livetv.Unplayable, version time.Time) error {
	return s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = $1 FOR UPDATE`, channelID); err != nil {
			return nil, dbError(err)
		}
		marked, err := s.mark(ctx, tx, channelID, mark, markSQL+`
	  AND EXISTS (SELECT 1 FROM tv_channel_locators l JOIN tv_sources s ON s.id = tv_channels.source_id
	              WHERE l.channel_id = $1 AND l.updated_at = $7 AND l.config_generation = s.config_generation)`, version)
		if err != nil || !marked {
			return nil, err
		}
		return func() { s.told(ctx, "", []string{channelID}) }, nil
	})
}

// execQuerier is what a mark runs on: the pool or a transaction.
type execQuerier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// mark runs a mark's query and reports whether it applied.
func (s *Store) mark(ctx context.Context, db execQuerier, channelID string, mark livetv.Unplayable, query string, extra ...any) (bool, error) {
	var since *time.Time
	if !mark.Since.IsZero() {
		since = &mark.Since
	}
	args := append([]any{channelID, mark.Reason, mark.VideoCodec, mark.AudioCodec, since, s.now()}, extra...)
	tag, err := db.Exec(ctx, query, args...)
	if err != nil {
		return false, dbError(err)
	}
	if tag.RowsAffected() == 0 {
		// A mark that did not apply is not an error; a channel that does
		// not exist is.
		var exists bool
		if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tv_channels WHERE id = $1 AND source_id <> 'scheduled')`,
			channelID).Scan(&exists); err != nil {
			return false, dbError(err)
		}
		if !exists {
			return false, livetv.ErrNotFound
		}
	}
	return tag.RowsAffected() > 0, nil
}

// ClearUnplayable clears a mark made at open on a channel whose stream has
// just opened and validated, recording the codecs it found. Only a timed
// mark on the address this open read can be cleared; viewers are told of one
// that was.
func (s *Store) ClearUnplayable(ctx context.Context, channelID, video, audio string, version time.Time) error {
	tag, err := s.db.Exec(ctx, `
		UPDATE tv_channels SET unsupported_reason = '', unsupported_at = NULL,
			video_codec = CASE WHEN $2 = '' THEN video_codec ELSE $2 END,
			audio_codec = CASE WHEN $3 = '' THEN audio_codec ELSE $3 END,
			revision = revision + 1, updated_at = $4
		WHERE id = $1 AND unsupported_at IS NOT NULL
		  AND EXISTS (SELECT 1 FROM tv_channel_locators l JOIN tv_sources s ON s.id = tv_channels.source_id
		              WHERE l.channel_id = $1 AND l.updated_at = $5 AND l.config_generation = s.config_generation)`,
		channelID, video, audio, s.now(), version)
	if tag.RowsAffected() > 0 {
		s.told(ctx, "", []string{channelID})
	}
	return dbError(err)
}

// ClearMarks clears the marks made at open on a source's channels, so that the
// next start of each opens its stream again. The source's own verdicts stay.
// The rows are taken as SwitchSourceChannels takes them.
func (s *Store) ClearMarks(ctx context.Context, sourceID string) error {
	var cleared []string
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		if _, err := getSource(ctx, tx, sourceID, true); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `
			UPDATE tv_channels SET unsupported_reason = '', unsupported_at = NULL, revision = revision + 1, updated_at = $2
			WHERE id IN (SELECT id FROM tv_channels WHERE source_id = $1 AND unsupported_at IS NOT NULL ORDER BY id FOR NO KEY UPDATE)
			RETURNING id`, sourceID, s.now())
		if err != nil {
			return nil, dbError(err)
		}
		cleared, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return nil, dbError(err)
	})
	if err != nil {
		return err
	}
	s.told(ctx, sourceID, cleared)
	return nil
}

// LocatorVersion is Locator with the version of the stored address: what an
// open that found the stream unplayable passes to MarkUnplayableIf. The
// address and its version are read in one statement, so the version always
// names the address answered.
func (s *Store) LocatorVersion(ctx context.Context, channelID string) (livetv.Secret, int64, time.Time, error) {
	var ciphertext *string
	var generation *int64
	var version *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT l.locator_ciphertext, l.config_generation, l.updated_at
		FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id
		LEFT JOIN tv_channel_locators l ON l.channel_id = c.id
		WHERE c.id = $1 AND s.kind <> 'scheduled'`, channelID).Scan(&ciphertext, &generation, &version)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return livetv.Secret{}, 0, time.Time{}, livetv.ErrNotFound
	case err != nil:
		return livetv.Secret{}, 0, time.Time{}, dbError(err)
	case ciphertext == nil || *ciphertext == "" || generation == nil || version == nil:
		return livetv.Secret{}, 0, time.Time{}, livetv.ErrUpstreamUnavailable
	}
	plain, err := s.cipher.Decrypt(*ciphertext, locatorAAD(channelID))
	if err != nil {
		return livetv.Secret{}, 0, time.Time{}, livetv.ErrUpstreamUnavailable
	}
	return livetv.NewSecret(plain), *generation, *version, nil
}

// Unplayable is livetv.Playability: the channel's mark as of at, none when
// it has no mark or the mark was made at open more than
// livetv.UnplayableFor before at.
func (s *Store) Unplayable(ctx context.Context, channelID string, at time.Time) (livetv.Unplayable, bool, error) {
	var mark livetv.Unplayable
	var since *time.Time
	err := s.db.QueryRow(ctx, `
		SELECT unsupported_reason, video_codec, audio_codec, unsupported_at FROM tv_channels
		WHERE id = $1 AND source_id <> 'scheduled'`, channelID).Scan(&mark.Reason, &mark.VideoCodec, &mark.AudioCodec, &since)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return livetv.Unplayable{}, false, nil
	case err != nil:
		return livetv.Unplayable{}, false, dbError(err)
	case mark.Reason == "":
		return livetv.Unplayable{}, false, nil
	}
	if since != nil {
		if mark.Since = *since; at.Sub(mark.Since) > livetv.UnplayableFor {
			return livetv.Unplayable{}, false, nil
		}
	}
	return mark, true, nil
}
