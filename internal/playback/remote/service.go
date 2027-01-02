package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	// waitPollFallbackInterval is the database fallback check interval during a
	// Sync long-poll when no event-bus subscription is active.
	waitPollFallbackInterval = time.Second
	// waitPollSubscribedInterval is the database fallback check interval once
	// the event-bus subscription succeeds. A missed wake can deliver a shared
	// Pause or autoplay late, but before a TV offer (8 s) expires.
	waitPollSubscribedInterval = 5 * time.Second
)

type viewer struct {
	user    int
	profile string
}

type waiting struct {
	changed chan struct{}
	logins  map[string]bool
}

// Service holds only local waiters. The database holds the authoritative
// roster so retries and responses may reach any replica.
type Service struct {
	db        *pgxpool.Pool
	sessions  *playback.SessionManager
	mu        sync.Mutex
	listeners map[viewer]*waiting
	node      string
	bus       cache.EventBus
	pollEvery time.Duration
}

func New(db *pgxpool.Pool, sessions *playback.SessionManager) *Service {
	s := &Service{db: db, sessions: sessions, listeners: make(map[viewer]*waiting), node: uuid.NewString(), pollEvery: waitPollFallbackInterval}
	if sessions != nil && db != nil {
		sessions.SetSharedAdmission(s.admit, s.release)
		sessions.AddFinishHook(s.release)
	}
	return s
}

func (s *Service) subscribe(a Actor) (<-chan struct{}, func()) {
	key := viewer{a.UserID, a.ProfileID}
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.listeners[key]
	if w == nil {
		w = &waiting{changed: make(chan struct{}), logins: make(map[string]bool)}
		s.listeners[key] = w
	}
	// A reconnect can arrive before the old poll is canceled. Still
	// process its player sample, but return the snapshot immediately
	// instead of starting another database poll for this login.
	if w.logins[a.LoginID] {
		return nil, func() {}
	}
	w.logins[a.LoginID] = true
	return w.changed, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(w.logins, a.LoginID)
		if len(w.logins) == 0 && s.listeners[key] == w {
			delete(s.listeners, key)
		}
	}
}

func (s *Service) notify(key viewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.listeners[key]; w != nil {
		close(w.changed)
		delete(s.listeners, key)
	}
}

// UseEventBus wakes devices waiting on other API nodes as soon as a change
// commits. Once subscribed, long-polling waiters widen their database fallback
// check from one second to five seconds; without an active subscription they
// keep the one-second check.
func (s *Service) UseEventBus(ctx context.Context, bus cache.EventBus) error {
	s.bus = bus
	if err := bus.Subscribe(ctx, cache.ChannelRemotePlayback, func(event cache.Event) {
		node, key, ok := parseWake(event.Payload)
		if ok && node != s.node {
			s.notify(key)
		}
	}); err != nil {
		return err
	}
	s.pollEvery = waitPollSubscribedInterval
	return nil
}

func (s *Service) announce(ctx context.Context, key viewer) {
	if s.bus == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		event := cache.Event{Type: cache.EventRemotePlaybackChanged, Payload: fmt.Sprintf("%s %d %s", s.node, key.user, key.profile)}
		if err := s.bus.Publish(ctx, cache.ChannelRemotePlayback, event); err != nil {
			slog.DebugContext(ctx, "remote playback wake was not published", "component", "playback", "error", err)
		}
	}()
}

func parseWake(payload string) (string, viewer, bool) {
	parts := strings.SplitN(payload, " ", 3)
	if len(parts) != 3 {
		return "", viewer{}, false
	}
	user, err := strconv.Atoi(parts[1])
	return parts[0], viewer{user, parts[2]}, err == nil
}

type mutation func(pgx.Tx, *room, string, int64) error

// Edit a single profile under a row lock. Never hold a database connection
// while waiting for the TV or an event from another server.
func (s *Service) change(ctx context.Context, a Actor, register bool, mutate mutation) (Snapshot, error) {
	if a.UserID <= 0 || a.ProfileID == "" || a.LoginID == "" {
		return Snapshot{}, ErrForbidden
	}
	if s.db == nil {
		return Snapshot{}, ErrNotFound
	}
	var result Snapshot
	var changed bool
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if register {
			_, err := tx.Exec(ctx, `INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, a.UserID, a.ProfileID)
			if err != nil {
				return err
			}
		}
		var r room
		var revision, now int64
		err := tx.QueryRow(ctx, `SELECT revision,roster,(EXTRACT(EPOCH FROM clock_timestamp())*1000)::bigint FROM playback_remote_profiles WHERE user_id=$1 AND profile_id=$2 FOR UPDATE`, a.UserID, a.ProfileID).Scan(&revision, &r, &now)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if r.Devices == nil {
			r.Devices = make(map[string]*device)
		}
		r.Revision = revision
		if err := r.recoverMoves(ctx, tx, a, now); err != nil {
			return err
		}
		r.expire(now)
		var self string
		for id, d := range r.Devices {
			if d.Login == a.LoginID {
				self = id
				break
			}
		}
		if err := r.dropEnded(ctx, tx, self, now); err != nil {
			return err
		}
		if self == "" {
			if !register {
				return ErrNotFound
			}
			if len(r.Devices) >= 64 {
				return ErrConflict
			}
			self = uuid.NewString()
			r.Devices[self] = &device{RemoteDevice: RemoteDevice{ID: self}, Login: a.LoginID}
		}
		d := r.Devices[self]
		if d.Until <= now {
			if !register {
				return ErrNotFound
			}
			r.Revision++
		}
		d.Until = max(d.Until, now+leaseMS)
		if mutate != nil {
			if err := mutate(tx, &r, self, now); err != nil {
				return err
			}
		}
		result = r.snapshot(self, now)
		changed = r.Revision != revision
		if changed {
			for _, d := range r.Devices {
				d.Told, d.ToldMS = d.Position, d.SampleMS
			}
			if err := r.reserve(ctx, tx, a); err != nil {
				return err
			}
			if err := r.history(ctx, tx, a); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE playback_remote_profiles SET revision=$3,roster=$4,updated_at=clock_timestamp() WHERE user_id=$1 AND profile_id=$2`, a.UserID, a.ProfileID, r.Revision, r)
		return err
	})
	if err != nil {
		return Snapshot{}, err
	}
	if changed {
		key := viewer{a.UserID, a.ProfileID}
		s.notify(key)
		s.announce(ctx, key)
	}
	return result, nil
}

func (r *room) expire(now int64) {
	r.settleChannels(now)
	// A screen that stays after all can lead again.
	for _, op := range r.Operations {
		if op.State.Status == statusPending && op.Stage == commandStop {
			r.expireStops(op, now)
		}
	}
	for _, op := range r.Operations {
		if op.State.Status != statusPending {
			continue
		}
		if transport(op.Request.Action) {
			r.expireControl(op, now)
		}
		if op.awaitsTarget() {
			// Nothing is left to do once this screen is gone. It may play a channel
			// out of reach, so the source of that move stays off.
			if d := r.Devices[op.Request.TargetIDs[0]]; d == nil || d.Until <= now {
				r.Revision++
				r.skip(op, op.Request.TargetIDs[0], reasonTimeout)
				op.finish(reasonTimeout, now)
			}
		}
		if src := r.Devices[op.Request.SourceID]; op.Request.Action == actionTune && op.Stage == commandTune && (src == nil || src.Until <= now) {
			r.Revision++
			r.endTune(op, reasonTimeout, now)
		}
		if !op.fansOut() {
			continue
		}
		waiting := len(op.Commands)
		for _, id := range slices.Sorted(maps.Keys(op.Commands)) {
			if d := r.Devices[id]; d == nil || d.Until <= now || op.Commands[id].ExpiresAtMS <= now {
				r.skip(op, id, reasonTimeout)
			}
		}
		if waiting > len(op.Commands) {
			r.Revision++
		}
		op.settle(now)
	}
	r.Operations = slices.DeleteFunc(r.Operations, func(op *operation) bool {
		if op.Deadline > now {
			return false
		}
		if op.State.Status != statusPending {
			return true
		}
		if transport(op.Request.Action) {
			return false // Waits for an earlier control.
		}
		r.Revision++
		if op.Request.Action == actionMove || op.Request.Action == actionLaunch {
			r.skip(op, op.Request.TargetIDs[0], reasonTimeout)
		}
		op.finish(reasonTimeout, now)
		return false
	})
	for id, d := range r.Devices {
		if d.Until > now {
			continue
		}
		saved := slices.ContainsFunc(r.Groups, func(g RemoteGroup) bool { return slices.Contains(g.DeviceIDs, id) })
		if d.Until == 0 {
			if !saved {
				delete(r.Devices, id)
			}
			continue
		}
		r.leaveTunes(d)
		r.detach(d, now)
		d.Until = 0
		if !saved {
			delete(r.Devices, id)
		}
		r.Revision++
	}
	r.deliver(now)
}

// dropEnded takes the other screens whose playback has ended out of their
// groups. An app sent to the background stops its player but cannot report
// that anymore, and until its lease ends every change to its group would fail.
func (r *room) dropEnded(ctx context.Context, tx pgx.Tx, self string, now int64) error {
	sessions := make(map[string]*device)
	for id, d := range r.Devices {
		// The reply to a yield or stop still needs the session.
		if pending := r.outstanding(id); id != self && d.ChannelID == "" && canonical(d.SessionID) && pending != commandYield && pending != commandStop {
			sessions[d.SessionID] = d
		}
	}
	if len(sessions) == 0 {
		return nil
	}
	// A screen that only opens its next episode reports that itself.
	rows, err := tx.Query(ctx, `SELECT session_id::text FROM playback_v3_attempts
		WHERE session_id=ANY($1::text[]::uuid[]) AND stopped_at<clock_timestamp()-interval '2 seconds'`, slices.Sorted(maps.Keys(sessions)))
	if err != nil {
		return err
	}
	ended, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, session := range ended {
		r.leave(sessions[session], now)
		r.Revision++
	}
	return nil
}

// expireStops gives up on each screen by itself. One can have much longer to
// answer than the others.
func (r *room) expireStops(op *operation, now int64) {
	if op.Request.Action == actionTune {
		for _, id := range slices.Sorted(maps.Keys(op.Commands)) {
			if cmd := op.Commands[id]; cmd.Action == commandStop && cmd.ExpiresAtMS <= now {
				r.Revision++
				r.dropRoom(op, id, reasonTimeout, now)
			}
		}
		return
	}
	pending := len(op.Commands)
	maps.DeleteFunc(op.Commands, func(_ string, cmd RemoteCommand) bool { return cmd.ExpiresAtMS <= now })
	if len(op.Commands) == pending {
		return
	}
	op.State.Reason = reasonTimeout
	r.Revision++
	if len(op.Commands) == 0 {
		op.finish(op.State.Reason, now)
	}
}

// recoverMoves takes the next step of a move nobody can acknowledge anymore.
// Playback must not end because a screen lost power or a reply was lost.
func (r *room) recoverMoves(ctx context.Context, tx pgx.Tx, a Actor, now int64) error {
	for _, op := range r.Operations {
		if op.State.Status != statusPending || op.Request.Action != actionMove || op.Playback.ChannelID != "" {
			continue // settleChannels recovers a channel.
		}
		var err error
		switch op.Stage {
		case commandStart:
			err = r.recoverStart(ctx, tx, a, op, now)
		case commandYield:
			err = r.recoverYield(ctx, tx, a, op, now)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// A destination that is gone, and never took the stream, cannot start late:
// its reservation ends with the command. The source can play again.
func (r *room) recoverStart(ctx context.Context, tx pgx.Tx, a Actor, op *operation, now int64) error {
	target := op.Request.TargetIDs[0]
	if d := r.Devices[target]; op.Deadline > now && d != nil && d.Until > now {
		return nil
	}
	if err := canAbandon(ctx, tx, a, op.Commands[target]); errors.Is(err, ErrConflict) {
		return nil
	} else if err != nil {
		return err
	}
	if r.restoreSource(op, now) {
		r.Revision++
	}
	return nil
}

// The source stopped, and only its reply is missing.
func (r *room) recoverYield(ctx context.Context, tx pgx.Tx, a Actor, op *operation, now int64) error {
	src := r.Devices[op.Request.SourceID]
	if op.Deadline > now || src == nil || src.SessionID != "" && src.SessionID != op.Request.SessionID {
		return nil // Without its source, or once that plays something else, the move fails.
	}
	var position *float64
	err := tx.QueryRow(ctx, `SELECT (last_sample->>'position')::float8 FROM playback_v3_attempts
		WHERE session_id=$1::uuid AND user_id=$2 AND profile_id=$3 AND stopped_at IS NOT NULL`,
		op.Request.SessionID, a.UserID, a.ProfileID).Scan(&position)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	op.leftAt(position, now)
	cmd := op.Commands[src.ID]
	r.detach(src, now)
	op.Commands = nil
	r.Revision++
	return r.advance(op, cmd, now)
}

// Read the durable binding instead of trusting an id reported over LAN.
// Never attach a temporary Watch Party preparation or a client-owned clock.
// An episode's file belongs to its series and links the episode itself. A
// file with several episodes plays as the one the device names.
func playbackFor(ctx context.Context, tx pgx.Tx, a Actor, session, content string) (RemotePlayback, string, error) {
	if !canonical(session) {
		return RemotePlayback{}, "", ErrInvalid
	}
	var p RemotePlayback
	var attempt string
	err := tx.QueryRow(ctx, `SELECT a.playback_attempt_id,a.effective_media_file_id::text,
  CASE WHEN f.episode_id IS NULL THEN coalesce(f.content_id,'')
       WHEN $5<>'' AND EXISTS(SELECT FROM (`+catalog.SpannedEpisodesSQL("mf.id=f.id")+`) spanned WHERE spanned.content_id=$5) THEN $5
       ELSE f.episode_id END
 FROM playback_v3_attempts a JOIN media_files f ON f.id=a.effective_media_file_id
 JOIN media_items item ON item.content_id=f.content_id
  AND (item.type='movie' AND f.episode_id IS NULL OR item.type='series' AND f.episode_id IS NOT NULL)
 WHERE a.session_id=$1::uuid AND a.user_id=$2 AND a.profile_id=$3 AND a.login_session_id=$4 AND f.extra_id IS NULL
 AND coalesce(f.presentation_part_total,1)<=1 AND a.expires_at>clock_timestamp() AND a.stopped_at IS NULL
 AND a.party_preparation_revision IS NULL AND a.normalized_request->>'watch_party_preparation' IS NULL
 AND a.normalized_request->>'progress_persistence' IS DISTINCT FROM 'client'
 FOR SHARE OF a`, session, a.UserID, a.ProfileID, a.LoginID, content).Scan(&attempt, &p.FileID, &p.ContentID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && p.ContentID == "" {
		return RemotePlayback{}, "", ErrConflict
	}
	p.SessionID = session
	return p, attempt, err
}

func (s *Service) Sync(ctx context.Context, a Actor, req SyncRequest) (Snapshot, error) {
	if !validLabel(req.Name, 120) || !validPosition(&req.Position) || len(req.SubtitleTrackID) > 256 || len(req.AudioTrackID) > 256 || req.WaitMS < 0 || req.WaitMS > 15000 || req.Revision < 0 || req.SampledAtMS < 0 || !req.validChannel() {
		return Snapshot{}, ErrInvalid
	}
	if !visible(req.ChannelID, req.Channel) {
		return Snapshot{}, ErrChannelNotFound
	}
	switch req.Platform {
	case "tvos", "ios", "android_tv", "android", "roku":
	default:
		return Snapshot{}, ErrInvalid
	}
	var ch <-chan struct{}
	if req.WaitMS > 0 {
		var unsubscribe func()
		ch, unsubscribe = s.subscribe(a)
		defer unsubscribe()
	}
	result, err := s.change(ctx, a, true, func(tx pgx.Tx, r *room, self string, now int64) error {
		d := r.Devices[self]
		name := strings.TrimSpace(req.Name)
		if d.Platform != req.Platform || d.Name != name {
			d.Platform = req.Platform
			d.Name = name
			r.Revision++
		}
		d.Direct = slices.Contains(req.Features, "direct_start")
		if channels := slices.Contains(req.Features, featureChannels); d.Channels != channels {
			d.Channels = channels
			r.Revision++
		}
		return r.report(ctx, tx, a, d, req, now)
	})
	if err != nil || ch == nil || req.Revision != result.Revision || len(result.Commands) > 0 {
		return result, err
	}
	if err := s.wait(ctx, a, ch, req); err != nil {
		return Snapshot{}, err
	}
	// A wake reads only current state: never reapply the old player's sample.
	return s.change(ctx, a, false, nil)
}

func (s *Service) wait(ctx context.Context, a Actor, ch <-chan struct{}, req SyncRequest) error {
	deadline := time.NewTimer(time.Duration(req.WaitMS) * time.Millisecond)
	defer deadline.Stop()
	check := time.NewTicker(s.pollEvery)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
			return nil
		case <-deadline.C:
			return nil
		case <-check.C:
			var revision int64
			if err := s.db.QueryRow(ctx, `SELECT revision FROM playback_remote_profiles WHERE user_id=$1 AND profile_id=$2`, a.UserID, a.ProfileID).Scan(&revision); err != nil {
				return err
			}
			if revision != req.Revision {
				return nil
			}
		}
	}
}

func (r *room) report(ctx context.Context, tx pgx.Tx, a Actor, d *device, req SyncRequest, now int64) error {
	d.see(sighting{req.SessionID, req.ChannelID, req.Revision}, r.pending(d.ID))
	if req.Revision < d.Settled && req.SessionID != d.SessionID {
		return nil // Overtaken. The next one says what the screen plays now.
	}
	if req.Revision < d.Settled && req.ChannelID != "" {
		req.Paused = d.Paused
	}
	// Player disposal can reach Sync before its yield response. Keep the
	// outgoing identity until the transaction that acknowledges the stop.
	// A channel change that was replaced can still show its picture. What the
	// screen ends up with is in its answer to the newer command.
	if _, opened := d.opening(req.SessionID); opened {
		return nil
	}
	for _, op := range r.Operations {
		if cmd, ok := op.Commands[d.ID]; ok {
			// It can also pause on its way out. The others would follow that.
			if (cmd.Action == commandYield || cmd.Action == commandStop) && (req.SessionID == "" || req.SessionID == cmd.SessionID) {
				return nil
			}
			if (cmd.Action == commandStart || cmd.Action == commandRestore) && req.SessionID != "" {
				return nil
			}
			// An overtaken sync can name what the screen played before. The next one
			// that knows of the command says whether its viewer chose that.
			if (cmd.Action == commandStop || cmd.Action == commandTune) && cmd.ChannelID != "" && (d.Carried == 0 || req.Revision < d.Carried) {
				return nil
			}
			if cmd.Action == commandTune && (req.SessionID == "" || req.SessionID == cmd.SessionID || req.SessionID == cmd.PlaybackAttemptID) {
				return nil
			}
		}
	}
	if req.SessionID == "" {
		if d.SessionID != "" {
			r.leave(d, now)
			r.Revision++
		}
		return nil
	}
	p := RemotePlayback{SessionID: req.SessionID, ChannelID: req.ChannelID}
	if req.ChannelID == "" {
		var err error
		if p, _, err = playbackFor(ctx, tx, a, req.SessionID, req.ContentID); err != nil {
			return err
		}
	}
	if req.ContentID != "" && p.ContentID != req.ContentID {
		return ErrConflict
	}
	p.Position = req.Position
	p.Paused = req.Paused
	p.AudioTrackID = req.AudioTrackID
	p.SubtitleTrackID = req.SubtitleTrackID
	p.SubtitlesOff = req.SubtitlesOff
	sample := sampled(req.SampledAtMS, now)
	previous := d.at(sample)
	replaced := previous.SessionID != p.SessionID || previous.ChannelID != p.ChannelID
	if replaced {
		r.forget(d, p.SessionID, now)
		r.leaveTunes(d)
	}
	if replaced || previous.FileID != p.FileID {
		// A quality change can play another version of the same title under
		// the same session. The screen is still where its group left it.
		if d.SessionID != "" && (replaced || previous.ContentID != p.ContentID) {
			r.leave(d, now)
		}
		d.Duration = 0
		if p.ChannelID == "" {
			var err error
			if d.Duration, err = duration(ctx, tx, p.FileID); err != nil {
				return err
			}
		}
	}
	previous.Position = p.Position
	named := d.RemoteDevice
	d.show(req.Channel)
	if previous != p || named != d.RemoteDevice || d.strayed(p.Position, sample) {
		r.Revision++
	}
	d.RemotePlayback = p
	d.SampleMS = sample
	if r.outstanding(d.ID) != commandStop {
		d.Unconfirmed = false
	}
	if replaced {
		return r.resume(ctx, tx, d, now)
	}
	if r.preferTV(d.GroupID, now) {
		r.Revision++
	}
	return nil
}

// strayed reports whether a new position is off from where the others believe
// this screen to be. Reports that each move it by little add up, as in a load.
func (d *device) strayed(position float64, at int64) bool {
	if d.ChannelID != "" {
		return false
	}
	told := RemotePlayback{Position: d.Told, Paused: d.Paused}
	told.elapse(d.ToldMS, at)
	return d.ToldMS == 0 || math.Abs(told.Position-position) >= strayTolerance
}

func duration(ctx context.Context, tx pgx.Tx, file string) (float64, error) {
	var seconds float64
	err := tx.QueryRow(ctx, `SELECT coalesce(precise_duration,duration,0)::float8 FROM media_files WHERE id=$1::text::bigint`, file).Scan(&seconds)
	return seconds, err
}

func (s *Service) Operate(ctx context.Context, a Actor, req OperationRequest) (Snapshot, error) {
	if !visible(req.ChannelID, req.Channel) {
		return Snapshot{}, ErrChannelNotFound
	}
	var allowed allowance
	if req.Action == actionMove || req.Action == actionAdd || req.Action == actionLaunch {
		var err error
		allowed, err = s.allowance(ctx, a.UserID)
		if err != nil {
			return Snapshot{}, err
		}
	}
	return s.change(ctx, a, false, func(tx pgx.Tx, r *room, self string, now int64) error {
		before := r.Revision
		if req.Action == actionRemove || req.Action == actionStopAll || req.Action == actionTune {
			if err := r.findAdmitted(ctx, tx, a); err != nil {
				return err
			}
		}
		if err := r.operate(self, req, now); err != nil {
			return err
		}
		if before == r.Revision || req.Action == actionSaveGroup || req.Action == actionDeleteGroup {
			return nil
		}
		if req.Action == actionLaunch {
			if req.ChannelID == "" {
				if err := canLaunch(ctx, tx, req); err != nil {
					return err
				}
			}
			return r.checkCapacity(ctx, tx, a, allowed, now)
		}
		if d := r.Devices[req.SourceID]; d.ChannelID == "" {
			owner := a
			owner.LoginID = d.Login
			current, _, err := playbackFor(ctx, tx, owner, d.SessionID, d.ContentID)
			if err != nil {
				return err
			}
			if current.FileID != d.FileID || current.ContentID != d.ContentID {
				return ErrConflict
			}
		}
		if req.Action == actionMove || req.Action == actionAdd {
			return r.checkCapacity(ctx, tx, a, allowed, now)
		}
		return nil
	})
}

func (s *Service) Respond(ctx context.Context, a Actor, req ResponseRequest) (Snapshot, error) {
	if !canonical(req.CommandID) || req.Reason != "" && req.Result != statusFailed {
		return Snapshot{}, ErrInvalid
	}
	var allowed allowance
	if req.Result == resultReady {
		var err error
		allowed, err = s.allowance(ctx, a.UserID)
		if err != nil {
			return Snapshot{}, err
		}
	}
	return s.change(ctx, a, false, func(tx pgx.Tx, r *room, self string, now int64) error {
		for _, op := range r.Operations {
			cmd, found := op.Commands[self]
			if !found || cmd.ID != req.CommandID {
				continue
			}
			if req.Result == resultReady && cmd.Action == commandOffer {
				return r.acceptOffer(ctx, tx, a, op, self, req, now, allowed)
			}
			if cmd.ChannelID != "" {
				break // No attempt to check. The screen's word counts.
			}
			if (req.Result == statusFailed || req.Result == resultDeclined) && cmd.PlaybackAttemptID != "" {
				if err := canAbandon(ctx, tx, a, cmd); err != nil {
					return err
				}
				if unsupported, err := versionUnsupported(ctx, tx, a, cmd.PlaybackAttemptID); err != nil {
					return err
				} else if unsupported {
					r.unsupported = cmd.ID
				}
			}
			if req.Result == resultStarted {
				p, attempt, err := playbackFor(ctx, tx, a, req.SessionID, cmd.ContentID)
				if err != nil {
					return err
				}
				if attempt != cmd.PlaybackAttemptID || p.FileID != cmd.FileID || p.ContentID != cmd.ContentID {
					return ErrConflict
				}
				if r.Devices[self].Duration, err = duration(ctx, tx, p.FileID); err != nil {
					return err
				}
			}
			if req.Result == resultEnded {
				if cmd.Action != commandYield && cmd.Action != commandStop {
					return ErrConflict
				}
				var ended bool
				err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM playback_v3_attempts WHERE session_id=$1::uuid AND user_id=$2 AND profile_id=$3 AND login_session_id=$4 AND stopped_at IS NOT NULL)`, cmd.SessionID, a.UserID, a.ProfileID, a.LoginID).Scan(&ended)
				if err != nil {
					return err
				}
				if !ended {
					return ErrConflict
				}
			}
			break
		}
		return r.respond(self, req, req.SessionID, now)
	})
}

// versionUnsupported reports whether the planner refused a start because of
// the version. A screen only knows that its start failed. All screens play the
// same version, so the viewer has to pick another one.
func versionUnsupported(ctx context.Context, tx pgx.Tx, a Actor, attempt string) (bool, error) {
	var response playback.DecisionResponseV3
	err := tx.QueryRow(ctx, `SELECT start_response FROM playback_v3_attempts
		WHERE playback_attempt_id=$1 AND user_id=$2 AND profile_id=$3 AND session_id IS NULL AND start_response IS NOT NULL`,
		attempt, a.UserID, a.ProfileID).Scan(&response)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return playback.PlannerResultV3{Terminal: response.Terminal}.AnotherVersionMayPlay(), err
}

// Available excludes sessions created through demo sign-in, even after demo mode ends.
func (s *Service) Available(ctx context.Context, a Actor) (bool, error) {
	if s.db == nil || s.sessions == nil {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM auth_sessions WHERE id=$1 AND user_id=$2 AND purpose='account' AND opened_via IS DISTINCT FROM 'demo' AND revoked_at IS NULL AND expires_at>now())`, a.LoginID, a.UserID).Scan(&ok)
	return ok, err
}

func (r *room) rejectOffer(op *operation, self string, req ResponseRequest, now int64, reason string) error {
	if op.fansOut() {
		r.skip(op, self, reason)
		op.settle(now)
	} else {
		r.abort(op, reason, now)
	}
	op.Replies[req.CommandID] = answer{self, req}
	r.Revision++
	return nil
}

func (r *room) acceptOffer(ctx context.Context, tx pgx.Tx, a Actor, op *operation, self string, req ResponseRequest, now int64, allowed allowance) error {
	if op.Request.Action != actionLaunch {
		source := r.playing(op)
		if source == nil || source.ChannelID != op.Playback.ChannelID {
			return r.rejectOffer(op, self, req, now, reasonSourceChanged)
		}
		if source.ChannelID == "" {
			owner := a
			owner.LoginID = source.Login
			current, _, err := playbackFor(ctx, tx, owner, source.SessionID, source.ContentID)
			// The start follows the source to another version, never to another title.
			if errors.Is(err, ErrConflict) || err == nil && (current.FileID != source.FileID || current.ContentID != op.Playback.ContentID) {
				return r.rejectOffer(op, self, req, now, reasonSourceChanged)
			}
			if err != nil {
				return err
			}
		}
	}
	if fits, err := op.fits(ctx, tx, a.UserID, allowed, 1); err != nil {
		return err
	} else if !fits {
		return r.rejectOffer(op, self, req, now, reasonStreamLimit)
	}

	return r.respond(self, req, req.SessionID, now)
}
