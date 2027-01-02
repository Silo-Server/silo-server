package handlers

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// LiveStreams is the admin stream list (livetv.StreamAdmin): what this
// server is ingesting, who is watching it, and the disk the live segments
// hold. It keeps nothing of its own. Its three neighbors belong to other
// parts of the live core and are read on each call, since a part may not
// read a neighbor while it is built.
type LiveStreams struct {
	Hub      func() livetv.Hub
	Sessions func() livetv.Sessions
	Scratch  func() livetv.Scratch
	// DB names what the list shows by id: each viewer's profile and the
	// program on air for it. Nil leaves the names out.
	DB *pgxpool.Pool
	// Artwork signs the logos administrators uploaded, and LiveLogos those a
	// live source names (asked on each read; it may answer nil). Both answer
	// paths on this server, never an object store's URL. Either may be nil.
	Artwork   artworkurl.Resolver
	LiveLogos func() TVLiveLogos

	// stopping holds the streams being stopped, each closed when its stop
	// is made: two administrators who stop one stream at once make one stop
	// and one audit row (the second finds it gone), and a stream slow to
	// stop holds up no other's.
	stopsMu  sync.Mutex
	stopping map[string]chan struct{}
}

var _ livetv.StreamAdmin = (*LiveStreams)(nil)

// Streams lists the ingests and the viewers, each oldest first so the list
// does not reorder between two reads.
//
// What has ended is left out, of both lists: an ended ingest is no longer a
// stream, and an ended session's record is kept a while only so its player
// can learn why. With neither a hub
// nor a session part in the build there is nothing to list from, and the
// answer is livetv.ErrNotAvailable; with one of the two, the other's half is
// empty.
func (l *LiveStreams) Streams(ctx context.Context) ([]livetv.IngestStatus, []livetv.Session, livetv.ScratchUsage, error) {
	hub, sessions := l.Hub(), l.Sessions()
	if hub == nil && sessions == nil {
		return nil, nil, livetv.ScratchUsage{}, livetv.ErrNotAvailable
	}

	var ingests []livetv.IngestStatus
	if hub != nil {
		ingests = slices.DeleteFunc(slices.Clone(hub.Ingests()), func(ingest livetv.IngestStatus) bool {
			return ingest.State == livetv.IngestEnded
		})
		slices.SortStableFunc(ingests, func(a, b livetv.IngestStatus) int {
			return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.IngestID, b.IngestID))
		})
		for i := range ingests {
			if report, known := livetv.IngestReportOf(hub, ingests[i].IngestID); known {
				ingests[i].Report = &report
			}
			ingests[i].Outputs = livetv.OutputReportsOf(hub, ingests[i].IngestID)
		}
	}

	var viewers []livetv.Session
	if sessions != nil {
		all, err := sessions.List(ctx)
		if err != nil {
			return nil, nil, livetv.ScratchUsage{}, err
		}
		// The hub may still hold expired sessions until the next reap.
		// Use this same snapshot for both viewer counts and the list.
		counts := make(map[string]int, len(ingests))
		byChannel := make(map[string]string, len(ingests))
		for _, in := range ingests {
			byChannel[in.ChannelID] = in.IngestID
		}
		for _, session := range all {
			if session.State == livetv.SessionEnded {
				continue
			}
			// A viewer waiting for the rendition has no ingest id on
			// its record until Join returns.
			if session.IngestID == "" && session.State == livetv.SessionStarting {
				session.IngestID = byChannel[session.ChannelID]
			}
			// The record's report is as old as its last refresh. A stream that
			// another server runs has only that.
			if hub != nil {
				if report, known := hub.SessionReport(session.ID); known {
					session.Playback = &report
				}
			}
			viewers = append(viewers, session)
			counts[session.IngestID]++
		}
		for i := range ingests {
			ingests[i].Viewers = counts[ingests[i].IngestID]
			if report := ingests[i].Report; report != nil {
				report.Health.Viewers = ingests[i].Viewers
			}
		}
		slices.SortStableFunc(viewers, func(a, b livetv.Session) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
		})
	}

	l.name(ctx, viewers)

	var usage livetv.ScratchUsage
	if scratch := l.Scratch(); scratch != nil {
		usage = scratch.Usage()
	}
	return ingests, viewers, usage, nil
}

// name fills each viewer's profile name, the channel it watches and the
// title of the program on air for it. A profile is named by its account and
// id together: ids repeat across accounts (each has a "default"). A read that
// fails leaves the names out: the list is still the list.
func (l *LiveStreams) name(ctx context.Context, viewers []livetv.Session) {
	if l.DB == nil || len(viewers) == 0 {
		return
	}
	users, profiles := make([]int32, 0, len(viewers)), make([]string, 0, len(viewers))
	channels, programs := make([]string, 0, len(viewers)), make([]string, 0, len(viewers))
	for _, v := range viewers {
		users = append(users, int32(v.Viewer.Scope.UserID)) //nolint:gosec // an account id is an int4
		profiles = append(profiles, v.Viewer.Scope.ProfileID)
		channels = append(channels, v.ChannelID)
		if v.ProgramID != "" {
			programs = append(programs, v.ProgramID)
		}
	}
	names := l.lookup(ctx, `SELECT p.user_id::text || '/' || p.id, p.name FROM user_profiles p
		JOIN unnest($1::int[], $2::text[]) AS k(user_id, id) ON p.user_id = k.user_id AND p.id = k.id`, users, profiles)
	watched := l.channels(ctx, channels)
	logos, _ := channelLogoURLs(ctx, l.Artwork, l.LiveLogos, slices.Collect(maps.Values(watched)))
	titles := l.lookup(ctx, `SELECT id, title FROM tv_epg_programs WHERE id = ANY($1)`, programs)
	for i := range viewers {
		v := &viewers[i]
		v.ProfileName = names[strconv.Itoa(v.Viewer.Scope.UserID)+"/"+v.Viewer.Scope.ProfileID]
		channel := watched[v.ChannelID]
		v.ChannelName, v.ChannelNumber, v.ChannelColor = channel.Name, channel.Number, channel.Color
		v.ChannelLogoURL = logos[v.ChannelID]
		v.ProgramTitle = titles[v.ProgramID]
	}
}

// channels reads the channels watched, in one read: what names them and
// what their logos are signed from. A read that fails gives none.
func (l *LiveStreams) channels(ctx context.Context, ids []string) map[string]tv.Channel {
	out := map[string]tv.Channel{}
	rows, err := l.DB.Query(ctx, `SELECT id, source_id, name, number, color, artwork_ref FROM tv_channels WHERE id = ANY($1)`, ids)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var c tv.Channel
		if rows.Scan(&c.ID, &c.SourceID, &c.Name, &c.Number, &c.Color, &c.ArtworkRef) == nil {
			out[c.ID] = c
		}
	}
	if rows.Err() != nil {
		return map[string]tv.Channel{}
	}
	return out
}

// lookup reads (key, value) rows.
func (l *LiveStreams) lookup(ctx context.Context, query string, args ...any) map[string]string {
	out := map[string]string{}
	if len(args) == 0 {
		return out
	}
	if ids, ok := args[0].([]string); ok && len(ids) == 0 {
		return out
	}
	rows, err := l.DB.Query(ctx, query, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	if rows.Err() != nil {
		return map[string]string{}
	}
	return out
}

// StopStream is livetv.StreamAdmin.StopStream. The stop is recorded before
// it is made, once the stream is known to run here: an audit row stands for
// a stop asked of a running stream, whatever the hub then finds.
func (l *LiveStreams) StopStream(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	release, err := l.takeStop(ctx, ingestID)
	if err != nil {
		return livetv.IngestStatus{}, err
	}
	defer release()
	hub := l.Hub()
	if hub == nil {
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	// One read of the list: another stream may start or end meanwhile.
	ingests := hub.Ingests()
	i := slices.IndexFunc(ingests, func(in livetv.IngestStatus) bool {
		return in.IngestID == ingestID && in.State != livetv.IngestEnded
	})
	if i < 0 {
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	if err := l.recordStop(ctx, ingests[i]); err != nil {
		return livetv.IngestStatus{}, err
	}
	return hub.StopIngest(ctx, ingestID)
}

// takeStop makes the caller the one stopping the stream, once a stop of it
// already being made is done, or the caller's request ended; release gives
// it back.
func (l *LiveStreams) takeStop(ctx context.Context, ingestID string) (release func(), err error) {
	for {
		l.stopsMu.Lock()
		busy, ok := l.stopping[ingestID]
		if !ok {
			if l.stopping == nil {
				l.stopping = map[string]chan struct{}{}
			}
			done := make(chan struct{})
			l.stopping[ingestID] = done
			l.stopsMu.Unlock()
			return func() {
				l.stopsMu.Lock()
				delete(l.stopping, ingestID)
				l.stopsMu.Unlock()
				close(done)
			}, nil
		}
		l.stopsMu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// recordStop writes the stop's audit row: the stream's channel, its source,
// its state and how many watched it.
func (l *LiveStreams) recordStop(ctx context.Context, stream livetv.IngestStatus) error {
	if l.DB == nil || !auditmutation.Recording(ctx) {
		return nil
	}
	tx, err := l.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The acting accounts first, as every audited write locks them.
	if err := auditmutation.LockActors(ctx, tx); err != nil {
		return err
	}
	entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVStreamStopped, auditmutation.TargetTVChannel, stream.ChannelID,
		http.StatusNoContent, auditmutation.Changes(nil, map[string]any{"stopped": true, "ingest_id": stream.IngestID,
			"source_id": stream.SourceID, "state": string(stream.State), "viewers": stream.Viewers}))
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, entry)
	return nil
}

// Standings is livetv.StreamAdmin.Standings.
func (l *LiveStreams) Standings(ctx context.Context) livetv.Standings {
	hub := l.Hub()
	if hub == nil {
		return livetv.Standings{}
	}
	return hub.Standings(ctx)
}

// Resting is livetv.StreamAdmin.Resting: the channels still there, in one
// read of them. A failed read keeps the hub's list.
func (l *LiveStreams) Resting(ctx context.Context) []livetv.RestingChannel {
	hub := l.Hub()
	if hub == nil {
		return nil
	}
	resting := hub.Resting(ctx)
	if l.DB == nil || len(resting) == 0 {
		return resting
	}
	ids := make([]string, len(resting))
	for i, r := range resting {
		ids[i] = r.ChannelID
	}
	rows, err := l.DB.Query(ctx, `SELECT id FROM tv_channels WHERE id = ANY($1)`, ids)
	if err != nil {
		return resting
	}
	defer rows.Close()
	there := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			there[id] = true
		}
	}
	if rows.Err() != nil {
		return resting
	}
	return slices.DeleteFunc(resting, func(r livetv.RestingChannel) bool { return !there[r.ChannelID] })
}
