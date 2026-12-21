package remote

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/playback"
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
}

func New(db *pgxpool.Pool, sessions *playback.SessionManager) *Service {
	s := &Service{db: db, sessions: sessions, listeners: make(map[viewer]*waiting)}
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
		r.expire(now)
		var self string
		for id, d := range r.Devices {
			if d.Login == a.LoginID {
				self = id
				break
			}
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
		d.Until = now + leaseMS
		if mutate != nil {
			if err := mutate(tx, &r, self, now); err != nil {
				return err
			}
		}
		result = r.snapshot(self, now)
		changed = r.Revision != revision
		if changed {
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
		s.notify(viewer{a.UserID, a.ProfileID})
	}
	return result, nil
}

func (r *room) expire(now int64) {
	r.Operations = slices.DeleteFunc(r.Operations, func(op *operation) bool {
		if op.Deadline > now {
			return false
		}
		if op.State.Status != statusPending {
			return true
		}
		op.finish("timeout", now)
		r.Revision++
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
		r.detach(d)
		d.Until = 0
		if !saved {
			delete(r.Devices, id)
		}
		r.Revision++
	}
}

// Read the durable binding instead of trusting an id reported over LAN.
// Never attach a temporary Watch Party preparation or a client-owned clock.
func playbackFor(ctx context.Context, tx pgx.Tx, a Actor, session string) (RemotePlayback, string, error) {
	if !canonical(session) {
		return RemotePlayback{}, "", ErrInvalid
	}
	var p RemotePlayback
	var attempt string
	err := tx.QueryRow(ctx, `SELECT a.playback_attempt_id,a.effective_media_file_id::text,coalesce(f.content_id,'')
 FROM playback_v3_attempts a JOIN media_files f ON f.id=a.effective_media_file_id
 JOIN media_items item ON item.content_id=f.content_id AND item.type IN ('movie','episode')
 WHERE a.session_id=$1::uuid AND a.user_id=$2 AND a.profile_id=$3 AND a.login_session_id=$4
 AND coalesce(f.presentation_part_total,1)<=1 AND a.expires_at>clock_timestamp() AND a.stopped_at IS NULL
 AND a.party_preparation_revision IS NULL AND a.normalized_request->>'watch_party_preparation' IS NULL
 AND a.normalized_request->>'progress_persistence' IS DISTINCT FROM 'client'
 FOR SHARE OF a`, session, a.UserID, a.ProfileID, a.LoginID).Scan(&attempt, &p.FileID, &p.ContentID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && p.ContentID == "" {
		return RemotePlayback{}, "", ErrConflict
	}
	p.SessionID = session
	return p, attempt, err
}

func (s *Service) Sync(ctx context.Context, a Actor, req SyncRequest) (Snapshot, error) {
	if !validLabel(req.Name, 120) || !validPosition(&req.Position) || len(req.SubtitleTrackID) > 256 || len(req.AudioTrackID) > 256 || req.WaitMS < 0 || req.WaitMS > 15000 || req.Revision < 0 {
		return Snapshot{}, ErrInvalid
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
	check := time.NewTicker(time.Second)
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
	// Player disposal can reach Sync before its yield response. Keep the
	// outgoing identity until the transaction that acknowledges the stop.
	for _, op := range r.Operations {
		if cmd, ok := op.Commands[d.ID]; ok {
			if (cmd.Action == commandYield || cmd.Action == commandStop) && req.SessionID == "" {
				return nil
			}
			if (cmd.Action == commandStart || cmd.Action == commandRestore) && req.SessionID != "" {
				return nil
			}
		}
	}
	if req.SessionID == "" {
		if d.SessionID != "" {
			r.detach(d)
			r.Revision++
		}
		return nil
	}
	p, _, err := playbackFor(ctx, tx, a, req.SessionID)
	if err != nil {
		return err
	}
	if req.ContentID != "" && p.ContentID != req.ContentID {
		return ErrConflict
	}
	p.Position = req.Position
	p.Paused = req.Paused
	p.AudioTrackID = req.AudioTrackID
	p.SubtitleTrackID = req.SubtitleTrackID
	p.SubtitlesOff = req.SubtitlesOff
	previous := d.at(now)
	if previous.SessionID != p.SessionID || previous.FileID != p.FileID {
		r.detach(d)
	}
	if math.Abs(previous.Position-p.Position) < 1 {
		previous.Position = p.Position
	}
	if previous != p {
		r.Revision++
	}
	d.RemotePlayback = p
	d.SampleMS = now
	return nil
}

func (s *Service) Operate(ctx context.Context, a Actor, req OperationRequest) (Snapshot, error) {
	var limits playback.SessionLimits
	if req.Action == actionMove || req.Action == actionAdd {
		if s.sessions == nil {
			return Snapshot{}, ErrForbidden
		}
		var err error
		limits, err = s.sessions.LimitsForUser(ctx, a.UserID)
		if err != nil {
			return Snapshot{}, err
		}
	}
	return s.change(ctx, a, false, func(tx pgx.Tx, r *room, self string, now int64) error {
		before := r.Revision
		if err := r.operate(self, req, now); err != nil {
			return err
		}
		if before == r.Revision || req.Action == actionSaveGroup || req.Action == actionDeleteGroup {
			return nil
		}
		d := r.Devices[req.SourceID]
		owner := a
		owner.LoginID = d.Login
		current, _, err := playbackFor(ctx, tx, owner, d.SessionID)
		if err != nil {
			return err
		}
		if current.FileID != d.FileID || current.ContentID != d.ContentID {
			return ErrConflict
		}
		if req.Action == actionMove || req.Action == actionAdd {
			return r.Operations[len(r.Operations)-1].preflight(ctx, tx, a.UserID, limits, now)
		}
		return nil
	})
}

func (s *Service) Respond(ctx context.Context, a Actor, req ResponseRequest) (Snapshot, error) {
	if !canonical(req.CommandID) {
		return Snapshot{}, ErrInvalid
	}
	var limits playback.SessionLimits
	if req.Result == resultReady {
		if s.sessions == nil {
			return Snapshot{}, ErrForbidden
		}
		var err error
		limits, err = s.sessions.LimitsForUser(ctx, a.UserID)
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
			if req.Result == resultReady && cmd.Action == commandOffer && len(op.Commands) == 1 {
				return r.acceptOffer(ctx, tx, a, op, self, req, now, limits)
			}
			if req.Result == statusFailed && cmd.PlaybackAttemptID != "" {
				if err := canAbandon(ctx, tx, a, cmd); err != nil {
					return err
				}
			}
			if req.Result == resultStarted {
				p, attempt, err := playbackFor(ctx, tx, a, req.SessionID)
				if err != nil {
					return err
				}
				if attempt != cmd.PlaybackAttemptID || p.FileID != cmd.FileID || p.ContentID != cmd.ContentID {
					return ErrConflict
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
	op.finish(reason, now)
	op.Replies[req.CommandID] = answer{self, req}
	r.Revision++
	return nil
}

func (r *room) acceptOffer(ctx context.Context, tx pgx.Tx, a Actor, op *operation, self string, req ResponseRequest, now int64, limits playback.SessionLimits) error {
	source := r.Devices[op.Request.SourceID]
	if source == nil || source.SessionID != op.Request.SessionID {
		return r.rejectOffer(op, self, req, now, reasonSourceChanged)
	}
	owner := a
	owner.LoginID = source.Login
	current, _, err := playbackFor(ctx, tx, owner, source.SessionID)
	if errors.Is(err, ErrConflict) || err == nil && current.FileID != op.Playback.FileID {
		return r.rejectOffer(op, self, req, now, reasonSourceChanged)
	}
	if err != nil {
		return err
	}
	if err := op.preflight(ctx, tx, a.UserID, limits, now); err != nil {
		return err
	}
	if op.State.Status == statusFailed {
		return r.rejectOffer(op, self, req, now, op.State.Reason)
	}

	return r.respond(self, req, req.SessionID, now)
}
