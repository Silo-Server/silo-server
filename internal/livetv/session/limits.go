package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Playback is what the account limits read of playback's admission: the
// account's limits, its playback sessions without its live ones, and the
// admission policy a library start is asked by (playback.SessionManager).
type Playback interface {
	LimitsForUser(ctx context.Context, userID int) (playback.SessionLimits, error)
	PlaybackCounts(userID int) (streams, transcodes int)
	CheckAdmissionPolicy(ctx context.Context, userID int, limits playback.SessionLimits, streams, transcodes int, method playback.PlayMethod) error
}

var _ livetv.AccountLimits = Limits{}

// Limits is livetv.AccountLimits over playback's limits: an account's
// max_streams counts its playback sessions and its live sessions together,
// and so does max_transcodes. A start within them is asked of the playback
// policy, as a library start is. A nil Playback limits nothing.
type Limits struct {
	Playback Playback
}

// AdmitStream combines local playback with live and remote streams. Whether
// the channel needs a transcode is not known yet, so the policy is asked
// about a direct play; AdmitTranscode asks it again if one is started.
func (l Limits) AdmitStream(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	if l.Playback == nil {
		return nil
	}
	limits, err := l.Playback.LimitsForUser(ctx, userID)
	if err != nil {
		return err
	}
	if most, limited := limits.LiveStreams(); limited && live.Streams >= most {
		return &livetv.LimitError{Scope: livetv.LimitAccount, None: most <= 0}
	}
	active := l.active(userID, live, remote)
	if limits.MaxStreams > 0 && active.Streams >= limits.MaxStreams {
		return &livetv.LimitError{Scope: livetv.LimitAccount}
	}
	return l.askPolicy(ctx, userID, limits, active, playback.PlayDirect)
}

// Allowance is what the hub ranks an account's streams by when a source is full.
func (l Limits) Allowance(ctx context.Context, userID int) (livetv.Allowance, error) {
	if l.Playback == nil {
		return livetv.Allowance{Priority: models.DefaultLiveStreamPriority}, nil
	}
	limits, err := l.Playback.LimitsForUser(ctx, userID)
	return livetv.Allowance{Reserved: limits.ReservedLiveStreams, Priority: limits.LiveStreamPriority}, err
}

// AdmitTranscode admits one more transcoding rendition charged to the
// account beside live and remote transcodes. The stream it is for is held to
// the stream limit again, as a library title that has to be converted is: a
// channel can play for hours before it needs a transcode. An account with
// transcoding disabled may still join a rendition another account started.
func (l Limits) AdmitTranscode(ctx context.Context, userID int, live, remote livetv.AccountCounts) error {
	if l.Playback == nil {
		return nil
	}
	limits, err := l.Playback.LimitsForUser(ctx, userID)
	if err != nil {
		return err
	}
	if limits.TranscodingDisabled {
		return &livetv.LimitError{Scope: livetv.LimitConversionOff}
	}
	active := l.active(userID, live, remote)
	if limits.MaxStreams > 0 && active.Streams >= limits.MaxStreams {
		return &livetv.LimitError{Scope: livetv.LimitAccount}
	}
	if limits.MaxTranscodes > 0 && active.Transcodes >= limits.MaxTranscodes {
		return &livetv.LimitError{Scope: livetv.LimitConversions}
	}
	return l.askPolicy(ctx, userID, limits, active, playback.PlayTranscode)
}

// active is everything the account has running beside the start.
func (l Limits) active(userID int, live, remote livetv.AccountCounts) livetv.AccountCounts {
	streams, transcodes := l.Playback.PlaybackCounts(userID)
	return livetv.AccountCounts{Streams: streams + live.Streams + remote.Streams, Transcodes: transcodes + live.Transcodes + remote.Transcodes}
}

// askPolicy refuses a start the playback policy denies or cannot decide. The
// bundled policy compares the account's limits too. The callers have compared
// the same ones by now, so what is refused here is no full limit.
func (l Limits) askPolicy(ctx context.Context, userID int, limits playback.SessionLimits, active livetv.AccountCounts, method playback.PlayMethod) error {
	if err := l.Playback.CheckAdmissionPolicy(ctx, userID, limits, active.Streams, active.Transcodes, method); err != nil {
		return fmt.Errorf("%w: %w", livetv.ErrNotAllowed, err)
	}
	return nil
}

// Settings keeps the TV settings in memory for the reads made on every
// request: the access check of every fetch and the lineup's switch, which
// is asked inside the lineup's own transaction. Current answers from memory
// and never waits, never reads the table.
//
// What it holds is kept fresh from three places:
//   - Load, at boot, before the server takes requests, trying again a few
//     times; until a read succeeds, live channels are off.
//   - Refresh, which a settings write on this server runs after its commit,
//     before it answers: the next request sees the write. It wakes the
//     refresher whatever it read: a read that failed is tried again at once,
//     and one that succeeded ends the refresher's backoff.
//   - The refresher (Start), which reads the table every maxAge and backs
//     off, up to settingsMaxBackoff, while reads fail: a write another
//     server took is seen within maxAge.
//
// Reads run one at a time: one that begins while another runs waits for
// it, so its statement starts after the other's finished and sees no older
// snapshot. The value kept is therefore never older than one kept before,
// and two writes that each read the table back end on the last committed.
// A read that fails keeps the last value.
type Settings struct {
	read    func(context.Context) (tv.Settings, error)
	maxAge  time.Duration
	timeout time.Duration
	// reading admits one read at a time; a caller waiting for it can give
	// up with its context.
	reading chan struct{}
	// wake tells the refresher to read now and end its backoff.
	wake chan struct{}

	mu      sync.Mutex
	value   tv.Settings
	known   bool
	stop    context.CancelFunc
	stopped chan struct{}
}

// SettingsAge is how often the refresher reads the settings: a write
// another server took reaches this one within it, and turning live channels
// off reaches a running session within it and one segment.
const SettingsAge = time.Second

// settingsReadTimeout bounds one read of the settings.
const settingsReadTimeout = 2 * time.Second

// settingsMaxBackoff bounds the refresher's wait while reads fail. Once the
// database is back and nothing on this server writes the settings, it is
// what bounds how long this server keeps a value another server changed,
// so it stays short; a failing database sees one read in that time from
// each server, which costs it little.
const settingsMaxBackoff = 5 * time.Second

// settingsLoadTries is how many reads Load makes before the server starts
// with live channels off.
const settingsLoadTries = 4

// NewSettings keeps what read answers, read again every maxAge
// (SettingsAge when 0) once started.
func NewSettings(read func(context.Context) (tv.Settings, error), maxAge time.Duration) *Settings {
	if maxAge <= 0 {
		maxAge = SettingsAge
	}
	return &Settings{read: read, maxAge: maxAge, timeout: settingsReadTimeout,
		reading: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
}

// refresh reads the settings once the read before it has finished, and
// keeps them unless the read fails. Its bound covers the wait for the read
// before it as well as its own read, so read-backs queued behind a read
// that hangs each give up within one bound of their start.
func (s *Settings) refresh(ctx context.Context) (tv.Settings, error) {
	bounded, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	select {
	case s.reading <- struct{}{}:
	case <-bounded.Done():
		value, _ := s.Current(ctx)
		return value, bounded.Err()
	}
	defer func() { <-s.reading }()
	value, err := s.read(bounded)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		return s.value, err
	}
	s.value, s.known = value, true
	return value, nil
}

// Refresh reads the settings now, as a settings write does after its
// commit: under a bound of its own, whatever becomes of ctx, so that a
// write whose request is gone still reads the table back. It wakes the
// refresher.
func (s *Settings) Refresh(ctx context.Context) (tv.Settings, error) {
	value, err := s.refresh(context.WithoutCancel(ctx))
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return value, err
}

// Load reads the settings at boot, trying again with a growing wait, and
// answers the last error when no read succeeded: the server then starts
// with live channels off, and the refresher keeps trying.
func (s *Settings) Load(ctx context.Context) error {
	wait := 250 * time.Millisecond
	var err error
	for try := range settingsLoadTries {
		if _, err = s.refresh(ctx); err == nil {
			return nil
		}
		if try == settingsLoadTries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		wait *= 2
	}
	return err
}

// Start runs the refresher until Close or until ctx ends. A second Start
// does nothing.
func (s *Settings) Start(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		return
	}
	ctx, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	s.stop, s.stopped = stop, stopped
	go func() {
		defer close(stopped)
		wait := s.maxAge
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			case <-s.wake:
			}
			// The refresher's own read ends with ctx, so Close does not
			// wait out a read that hangs.
			if _, err := s.refresh(ctx); err != nil {
				wait = min(2*wait, settingsMaxBackoff)
			} else {
				wait = s.maxAge
			}
		}
	}()
}

// Close stops the refresher and waits for it, which is at once: its read
// ends with it.
func (s *Settings) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	stop, stopped := s.stop, s.stopped
	s.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	<-stopped
}

// Current answers the settings kept and whether any read succeeded. It
// never waits.
func (s *Settings) Current(context.Context) (tv.Settings, bool) {
	if s == nil {
		return tv.Settings{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value, s.known
}

// LiveEnabled reports, from memory, that an administrator has live channels
// turned on: tv.enabled and tv.live_enabled.
func (s *Settings) LiveEnabled(ctx context.Context) bool {
	value, known := s.Current(ctx)
	return known && value.Enabled && value.LiveEnabled
}

// Projection is the lineup's side of the access check (tv.Projector).
type Projection interface {
	LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time, window time.Duration) (tv.LiveAccess, error)
}

var _ livetv.Access = Access{}

// Access is livetv.Access over the lineup's projection, with the server's
// timeshift window from memory. It answers not found while live channels
// are not offered (tv.SetLiveChannelsOffered).
//
// It decides by what the profile may watch now, not by the scope a caller
// holds: Limits re-reads the profile's maturity limits, as the server
// resolves them for a request, at most every ProfileLimitsFresh; the
// projection reads the profile row, grants, the channel and the guide at
// most every 4 seconds. So a tightened rating limit, a revoked grant, a
// deleted profile or a disabled channel is seen within that time by every
// caller, fetches included, whatever scope the session started with.
//
// Only livetv.ErrNotFound refuses; any other error is a read that failed,
// for the caller to answer as unavailable for now. The reads run apart from
// the caller's context, so a player that cancels a fetch does not fail
// them.
type Access struct {
	Projection Projection
	Settings   *Settings
	// Limits, when set, gives the profile's maturity limits as they are
	// now; without it the scope's own are used.
	Limits *ProfileLimits
	// Holds, when set, reports that live channels play on this server. One
	// that just lost them offers none, which is no verdict on a profile: its
	// sessions end as the server stopping, which a player recovers from.
	Holds func() bool
}

// accessReadTimeout bounds the reads of one access check.
const accessReadTimeout = 5 * time.Second

func (a Access) LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time) (livetv.LiveAccess, error) {
	if a.Projection == nil {
		return livetv.LiveAccess{}, livetv.ErrNotAvailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), accessReadTimeout)
	defer cancel()
	if a.Limits != nil {
		limits, err := a.Limits.Current(ctx, scope.UserID, scope.ProfileID)
		if err != nil {
			return livetv.LiveAccess{}, err
		}
		scope.MaturityLimits = limits
	}
	var window time.Duration
	if settings, known := a.Settings.Current(ctx); known {
		window = time.Duration(settings.TimeshiftWindowSeconds) * time.Second
	}
	answer, err := a.Projection.LiveAccess(ctx, scope, channelID, at, window)
	if errors.Is(err, livetv.ErrNotFound) && a.Holds != nil && !a.Holds() {
		return livetv.LiveAccess{}, livetv.ErrCoordination
	}
	if err != nil {
		return livetv.LiveAccess{}, err
	}
	return livetv.LiveAccess{SourceID: answer.SourceID, Timeshift: answer.Timeshift, ProgramID: answer.ProgramID,
		Until: answer.Until, AccessRevision: answer.AccessRevision, NoStreams: answer.NoStreams}, nil
}

// ProfileLimitsFresh is how long a profile's resolved limits are reused.
const ProfileLimitsFresh = 4 * time.Second

// profileLimitsMax bounds the profiles whose limits are kept.
const profileLimitsMax = 4096

// ProfileLimits resolves a profile's maturity limits as a request would,
// and keeps each answer for ProfileLimitsFresh. A profile that no longer
// exists is livetv.ErrNotFound, kept as well; a failed read is not kept.
type ProfileLimits struct {
	resolve func(ctx context.Context, userID int, profileID string) (access.MaturityLimits, error)
	fresh   time.Duration

	mu      sync.Mutex
	entries map[profileKey]limitsEntry
}

type profileKey struct {
	userID    int
	profileID string
}

type limitsEntry struct {
	limits  access.MaturityLimits
	missing bool
	expires time.Time
}

// NewProfileLimits resolves through resolve, which answers
// access.ErrProfileNotFound for a profile that does not exist.
func NewProfileLimits(resolve func(ctx context.Context, userID int, profileID string) (access.MaturityLimits, error)) *ProfileLimits {
	return &ProfileLimits{resolve: resolve, fresh: ProfileLimitsFresh, entries: map[profileKey]limitsEntry{}}
}

// Current answers the profile's limits, at most fresh old.
func (p *ProfileLimits) Current(ctx context.Context, userID int, profileID string) (access.MaturityLimits, error) {
	key, now := profileKey{userID, profileID}, time.Now()
	p.mu.Lock()
	entry, ok := p.entries[key]
	p.mu.Unlock()
	if !ok || !now.Before(entry.expires) {
		limits, err := p.resolve(ctx, userID, profileID)
		switch {
		case errors.Is(err, access.ErrProfileNotFound):
			entry = limitsEntry{missing: true}
		case err != nil:
			return access.MaturityLimits{}, err
		default:
			entry = limitsEntry{limits: limits}
		}
		entry.expires = now.Add(p.fresh)
		p.mu.Lock()
		if len(p.entries) >= profileLimitsMax {
			clear(p.entries)
		}
		p.entries[key] = entry
		p.mu.Unlock()
	}
	if entry.missing {
		return access.MaturityLimits{}, livetv.ErrNotFound
	}
	return entry.limits, nil
}
