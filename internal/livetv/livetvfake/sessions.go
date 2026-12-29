package livetvfake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// SessionStore keeps sessions in a map and expires them by Now.
type SessionStore struct {
	Now func() time.Time

	mu       sync.Mutex
	sessions map[string]livetv.Session
}

func NewSessionStore() *SessionStore {
	return &SessionStore{Now: time.Now, sessions: map[string]livetv.Session{}}
}

func (s *SessionStore) live(session livetv.Session) bool {
	return session.State != livetv.SessionEnded && session.ExpiresAt.After(s.Now())
}

func (s *SessionStore) Create(_ context.Context, session livetv.Session) (livetv.Session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, held := range s.sessions {
		if held.ExpiresAt.After(s.Now()) && held.AttemptID == session.AttemptID && sameProfile(held.Viewer.Scope, session.Viewer.Scope) &&
			held.Viewer.PlayerInstanceID == session.Viewer.PlayerInstanceID {
			return held, false, nil
		}
	}
	s.sessions[session.ID] = session
	return session, true, nil
}

func (s *SessionStore) Get(_ context.Context, id string) (livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	if !ok || !session.ExpiresAt.After(s.Now()) {
		return livetv.Session{}, livetv.ErrNotFound
	}
	return session, nil
}

func (s *SessionStore) Touch(_ context.Context, id string, expiresAt time.Time, change func(*livetv.Session)) (livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	switch {
	case !ok || !session.ExpiresAt.After(s.Now()):
		return livetv.Session{}, livetv.ErrNotFound
	case session.State == livetv.SessionEnded:
		return session, livetv.ErrSessionEnded
	}
	if !expiresAt.IsZero() {
		session.ExpiresAt = expiresAt
	}
	if change != nil {
		change(&session)
	}
	s.sessions[id] = session
	return session, nil
}

func (s *SessionStore) Refuse(_ context.Context, id string, refusal livetv.Refusal, retry livetv.Retry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if session, ok := s.sessions[id]; ok && session.State != livetv.SessionEnded {
		session.State, session.EndReason, session.Refusal = livetv.SessionEnded, livetv.EndRefused, refusal
		session.Retry = retry
		session.ExpiresAt = s.Now().Add(livetv.SessionExpiry)
		s.sessions[id] = session
	}
	return nil
}

func (s *SessionStore) End(_ context.Context, id string, reason livetv.EndReason) error {
	s.EndOnce(id, reason, time.Time{})
	return nil
}

func (s *SessionStore) EndOnce(id string, reason livetv.EndReason, expected time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	if !ok || session.State == livetv.SessionEnded || (!expected.IsZero() && !session.ExpiresAt.Equal(expected)) {
		return false
	}
	session.State, session.EndReason = livetv.SessionEnded, reason
	session.ExpiresAt = s.Now().Add(livetv.SessionExpiry)
	s.sessions[id] = session
	return true
}

// Settle has nothing to answer: an expired record is gone.
func (s *SessionStore) Settle() []livetv.Session { return nil }

func (s *SessionStore) EndReplaced(ctx context.Context, id, by string) (bool, error) {
	newer, err := s.Get(ctx, by)
	if err != nil || newer.State == livetv.SessionEnded {
		return false, nil //nolint:nilerr // a session that is gone replaces nothing
	}
	return true, s.End(ctx, id, livetv.EndReplaced)
}

func matches(session livetv.Session, f livetv.SessionFilter) bool {
	return (f.ID == "" || session.ID == f.ID) &&
		(f.UserID == 0 || session.Viewer.Scope.UserID == f.UserID) &&
		(f.ProfileID == "" || session.Viewer.Scope.ProfileID == f.ProfileID) &&
		(f.LoginSessionID == "" || session.Viewer.LoginSessionID == f.LoginSessionID) &&
		(f.PlayerInstanceID == "" || session.Viewer.PlayerInstanceID == f.PlayerInstanceID) &&
		(f.ChannelID == "" || session.ChannelID == f.ChannelID)
}

func (s *SessionStore) List(_ context.Context, filter livetv.SessionFilter) ([]livetv.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []livetv.Session
	for _, session := range s.sessions {
		if s.live(session) && matches(session, filter) {
			out = append(out, session)
		}
	}
	slices.SortFunc(out, func(a, b livetv.Session) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *SessionStore) CountAccount(ctx context.Context, userID int) (streams, transcodes int, err error) {
	live, err := s.List(ctx, livetv.SessionFilter{UserID: userID})
	players := map[string]struct{}{}
	for _, session := range live {
		players[session.Viewer.Scope.ProfileID+"\x00"+session.Viewer.PlayerInstanceID] = struct{}{}
		if session.ChargedTranscode {
			transcodes++
		}
	}
	return len(players), transcodes, err
}

// Profile names a profile in Access.
type Profile struct {
	UserID    int
	ProfileID string
}

func sameProfile(a, b access.Scope) bool { return a.UserID == b.UserID && a.ProfileID == b.ProfileID }

// Access admits a profile to the channels listed for it.
type Access map[Profile]map[string]livetv.LiveAccess

func (a Access) LiveAccess(_ context.Context, scope access.Scope, channelID string, _ time.Time) (livetv.LiveAccess, error) {
	answer, ok := a[Profile{scope.UserID, scope.ProfileID}][channelID]
	if !ok {
		return livetv.LiveAccess{}, livetv.ErrNotFound
	}
	return answer, nil
}

// AccountLimits allows MaxStreams live sessions and MaxTranscodes
// transcodes an account; 0 allows any.
type AccountLimits struct{ MaxStreams, MaxTranscodes int }

func (l AccountLimits) AdmitStream(_ context.Context, _ int, live, remote livetv.AccountCounts) error {
	if l.MaxStreams > 0 && live.Streams+remote.Streams >= l.MaxStreams {
		return &livetv.LimitError{Scope: livetv.LimitAccount}
	}
	return nil
}

func (l AccountLimits) AdmitTranscode(_ context.Context, _ int, live, remote livetv.AccountCounts) error {
	if l.MaxTranscodes > 0 && live.Transcodes+remote.Transcodes >= l.MaxTranscodes {
		return &livetv.LimitError{Scope: livetv.LimitConversions}
	}
	return nil
}

// Grants are the session id behind a fixed prefix: readable, and so only
// for tests.
type Grants struct{}

const grantPrefix = "grant-"

func (Grants) Issue(sessionID string) (string, error) { return grantPrefix + sessionID, nil }

func (Grants) Verify(grant string) (string, error) {
	id, ok := strings.CutPrefix(grant, grantPrefix)
	if !ok || id == "" {
		return "", livetv.ErrNotFound
	}
	return id, nil
}

// Sessions is Sessions and FetchGuard over the fakes above, in Start's
// documented order. It checks no installation and no login session.
type Sessions struct {
	Store  *SessionStore
	Hub    *Hub
	Access livetv.Access
	Limits livetv.AccountLimits
	Grants livetv.Grants
	// Window is the server's timeshift window.
	Window time.Duration
	// Playability refuses a marked channel before dialing.
	Playability livetv.Playability

	mu   sync.Mutex
	next int
}

func NewSessions(hub *Hub, allowed livetv.Access) *Sessions {
	return &Sessions{Store: NewSessionStore(), Hub: hub, Access: allowed, Limits: AccountLimits{}, Grants: Grants{}, Window: 30 * time.Minute}
}

func (s *Sessions) Start(ctx context.Context, req livetv.StartRequest) (livetv.Session, error) {
	for name, id := range map[string]string{"attempt_id": req.AttemptID, "player_instance_id": req.Viewer.PlayerInstanceID} {
		if id == "" || len(id) > livetv.MaxIDBytes {
			return livetv.Session{}, &livetv.FieldError{Field: name, Detail: "is required"}
		}
	}
	now := s.Store.Now()
	allowed, err := s.Access.LiveAccess(ctx, req.Viewer.Scope, req.ChannelID, now)
	if err != nil {
		return livetv.Session{}, err
	}
	// Counted before the reservation, so the session being admitted is not
	// among them.
	var live livetv.AccountCounts
	if live.Streams, live.Transcodes, err = s.Store.CountAccount(ctx, req.Viewer.Scope.UserID); err != nil {
		return livetv.Session{}, err
	}
	s.mu.Lock()
	s.next++
	id := fmt.Sprintf("session-%d", s.next)
	s.mu.Unlock()
	grant, _ := s.Grants.Issue(id)
	timeshift := min(s.Window, allowed.Timeshift)
	if req.MaxTimeshift > 0 {
		timeshift = min(timeshift, req.MaxTimeshift)
	}
	if req.LiveEdgeOnly {
		timeshift = 0
	}
	// Reserve the attempt first: of two requests with one attempt, one
	// creates and the other is answered its session.
	session, created, err := s.Store.Create(ctx, livetv.Session{
		ID: id, Viewer: req.Viewer, ChannelID: req.ChannelID, SourceID: allowed.SourceID, AttemptID: req.AttemptID,
		ReplacedSessionID: req.ReplaceSessionID, State: livetv.SessionStarting, MasterPath: livetv.MasterPath(grant),
		Timeshift: timeshift, ProgramID: allowed.ProgramID, AccessRevision: allowed.AccessRevision,
		CreatedAt: now, ExpiresAt: now.Add(livetv.SessionExpiry),
	})
	if err != nil || !created {
		if err == nil && (session.ChannelID != req.ChannelID || session.ReplacedSessionID != req.ReplaceSessionID) {
			return livetv.Session{}, livetv.ErrAttemptReused
		}
		if err == nil && session.EndReason == livetv.EndRefused {
			return livetv.Session{}, session.Refusal.Err()
		}
		return session, err
	}
	fail := func(err error) (livetv.Session, error) {
		_ = s.Hub.Leave(ctx, id)
		_ = s.Store.Refuse(ctx, id, livetv.RefusalOf(err), livetv.Retry{})
		return livetv.Session{}, err
	}
	if s.Playability != nil {
		if _, marked, err := s.Playability.Unplayable(ctx, req.ChannelID, now); err != nil || marked {
			return fail(cmp.Or(err, livetv.ErrUnsupportedSource))
		}
	}
	// The replaced session is this account's, so it does not count twice.
	if replaced, err := s.Store.Get(ctx, req.ReplaceSessionID); err == nil && replaced.State != livetv.SessionEnded {
		live.Streams--
		if replaced.ChargedTranscode {
			live.Transcodes--
		}
	}
	if err := s.Limits.AdmitStream(ctx, req.Viewer.Scope.UserID, live, livetv.AccountCounts{}); err != nil {
		return fail(err)
	}
	attached, err := s.Hub.Join(ctx, livetv.JoinRequest{SessionID: id, ChannelID: req.ChannelID, SourceID: allowed.SourceID,
		Capabilities: req.Capabilities, ReplaceSessionID: req.ReplaceSessionID, UserID: req.Viewer.Scope.UserID})
	if err == nil && attached.StartedTranscode {
		err = s.Limits.AdmitTranscode(ctx, req.Viewer.Scope.UserID, live, livetv.AccountCounts{})
	}
	if old := req.ReplaceSessionID; old != "" && (err == nil || !slices.Contains(s.Hub.Attached(), old)) {
		_ = s.Hub.Leave(ctx, old)
		_ = s.Store.End(ctx, old, livetv.EndReplaced)
	}
	if err != nil {
		return fail(err)
	}
	rendition, _ := s.Hub.Rendition(attached.IngestID)
	return s.Store.Touch(ctx, id, now.Add(livetv.SessionExpiry), func(session *livetv.Session) {
		session.State = livetv.SessionReady
		session.IngestID, session.ReleasedFirst = attached.IngestID, attached.ReleasedFirst
		session.ChargedTranscode = attached.StartedTranscode
		if rendition != nil {
			session.Inventory = rendition.Inventory()
		}
	})
}

// Reap detaches every attached session whose record is gone, expired or
// ended.
func (s *Sessions) Reap(ctx context.Context) (int, error) {
	reaped := 0
	for _, id := range s.Hub.Attached() {
		if session, err := s.Store.Get(ctx, id); err != nil || session.State == livetv.SessionEnded {
			_ = s.Hub.Leave(ctx, id)
			reaped++
		}
	}
	return reaped, nil
}

func (s *Sessions) owned(ctx context.Context, viewer livetv.Viewer, id string) (livetv.Session, error) {
	session, err := s.Store.Get(ctx, id)
	if err != nil || !sameProfile(session.Viewer.Scope, viewer.Scope) {
		return livetv.Session{}, livetv.ErrNotFound
	}
	return session, nil
}

func (s *Sessions) Get(ctx context.Context, viewer livetv.Viewer, id string) (livetv.Session, error) {
	return s.owned(ctx, viewer, id)
}

// Settled answers at once: a start here has come to something when it returns.
func (s *Sessions) Settled(ctx context.Context, viewer livetv.Viewer, id string, _ time.Duration) (livetv.Session, error) {
	return s.Get(ctx, viewer, id)
}

func (s *Sessions) Heartbeat(ctx context.Context, viewer livetv.Viewer, id string, beat livetv.Beat) (livetv.Session, error) {
	if _, err := s.owned(ctx, viewer, id); err != nil {
		return livetv.Session{}, err
	}
	return s.Store.Touch(ctx, id, s.Store.Now().Add(livetv.SessionExpiry), func(session *livetv.Session) { session.Paused = beat.Paused })
}

func (s *Sessions) end(ctx context.Context, id string, reason livetv.EndReason) {
	_ = s.Hub.Leave(ctx, id)
	_ = s.Store.End(ctx, id, reason)
}

func (s *Sessions) Release(ctx context.Context, viewer livetv.Viewer, id string) error {
	return s.Stop(ctx, viewer, id)
}

func (s *Sessions) Stop(ctx context.Context, viewer livetv.Viewer, id string) error {
	if _, err := s.owned(ctx, viewer, id); err != nil {
		if errors.Is(err, livetv.ErrNotFound) {
			return nil
		}
		return err
	}
	s.end(ctx, id, livetv.EndStopped)
	return nil
}

func (s *Sessions) EndFor(ctx context.Context, filter livetv.SessionFilter, reason livetv.EndReason) (int, error) {
	sessions, err := s.Store.List(ctx, filter)
	for _, session := range sessions {
		s.end(ctx, session.ID, reason)
	}
	return len(sessions), err
}

// TakeOver is livetv.Sessions.TakeOver.
func (s *Sessions) TakeOver(ctx context.Context, session livetv.Session) {
	if session.Replaces != "" {
		_, _ = s.Store.EndReplaced(ctx, session.Replaces, session.ID)
	}
}

func (s *Sessions) List(ctx context.Context) ([]livetv.Session, error) {
	return s.Store.List(ctx, livetv.SessionFilter{})
}

// Authorize is FetchGuard: the session must be live and its profile still
// admitted under the revision it started with.
func (s *Sessions) Authorize(ctx context.Context, sessionID string) (livetv.Session, error) {
	return s.check(ctx, sessionID, s.Store.Now().Add(livetv.SessionExpiry))
}

// Recheck is livetv.FetchGuard's: it leaves the expiry as it is.
func (s *Sessions) Recheck(ctx context.Context, sessionID string) (livetv.Session, error) {
	return s.check(ctx, sessionID, time.Time{})
}

func (s *Sessions) check(ctx context.Context, sessionID string, expires time.Time) (livetv.Session, error) {
	session, err := s.Store.Get(ctx, sessionID)
	if err != nil || session.State == livetv.SessionEnded {
		return livetv.Session{}, livetv.ErrSessionEnded
	}
	now := s.Store.Now()
	// Apart from the fetch's context: a canceled request fails nothing.
	ctx = context.WithoutCancel(ctx)
	allowed, err := s.Access.LiveAccess(ctx, session.Viewer.Scope, session.ChannelID, now)
	switch {
	case errors.Is(err, livetv.ErrNotFound):
		s.end(ctx, sessionID, livetv.EndAccessChanged)
		return livetv.Session{}, livetv.ErrSessionEnded
	case err != nil:
		// A read that failed is no verdict: the session goes on.
		return livetv.Session{}, livetv.ErrCheckUnavailable
	}
	return s.Store.Touch(ctx, sessionID, expires, func(held *livetv.Session) {
		held.AccessRevision = allowed.AccessRevision
	})
}

// Delivery serves the delivery paths from a Hub's renditions, with the
// documented statuses.
type Delivery struct {
	Grants livetv.Grants
	Guard  livetv.FetchGuard
	Hub    livetv.Hub
}

func (d *Delivery) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", livetv.DeliveryCache)
	// refuse names why, for the route to write the problem's body.
	refuse := func(status int, why string) {
		w.Header().Set(livetv.DeliveryRefusalHeader, why)
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", strconv.Itoa(livetv.MasterRetryAfter))
		}
		w.WriteHeader(status)
	}
	rest, ok := strings.CutPrefix(r.URL.Path, livetv.DeliveryPrefix)
	grant, name, found := strings.Cut(rest, "/")
	if !ok || !found {
		refuse(http.StatusNotFound, livetv.RefusalNotFound)
		return
	}
	sessionID, err := d.Grants.Verify(grant)
	if err != nil {
		refuse(http.StatusNotFound, livetv.RefusalNotFound)
		return
	}
	session, err := d.Guard.Authorize(r.Context(), sessionID)
	if errors.Is(err, livetv.ErrCheckUnavailable) {
		refuse(http.StatusServiceUnavailable, livetv.RefusalCheckUnavailable)
		return
	}
	if err != nil {
		refuse(http.StatusGone, livetv.RefusalSessionEnded)
		return
	}
	rendition, err := d.Hub.Rendition(session.IngestID)
	if err != nil {
		refuse(http.StatusGone, livetv.RefusalSessionEnded)
		return
	}
	if name == livetv.MasterName {
		master := rendition.Master()
		if master == nil {
			refuse(http.StatusServiceUnavailable, livetv.RefusalStarting)
			return
		}
		w.Header().Set("Content-Type", livetv.ContentTypeHLS)
		w.Header().Set("Content-Length", strconv.Itoa(len(master)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(master)
		}
		return
	}
	var epoch int64
	var file string
	if n, _ := fmt.Sscanf(name, "e/%d/%s", &epoch, &file); n != 2 {
		refuse(http.StatusNotFound, livetv.RefusalNotFound)
		return
	}
	if file == livetv.MediaName {
		playlist, err := rendition.Playlist(r.Context(), epoch, session.Timeshift)
		if err != nil {
			refuse(http.StatusGone, livetv.RefusalEpochRetired)
			return
		}
		w.Header().Set("Content-Type", livetv.ContentTypeHLS)
		w.Header().Set("Content-Length", strconv.Itoa(len(playlist.Body)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(playlist.Body)
		}
		return
	}
	segment, err := rendition.OpenSegment(r.Context(), epoch, file)
	switch {
	case errors.Is(err, livetv.ErrEpochRetired):
		refuse(http.StatusGone, livetv.RefusalEpochRetired)
	case err != nil:
		refuse(http.StatusNotFound, livetv.RefusalNotFound)
	default:
		defer func() { _ = segment.Close() }()
		w.Header().Set("Content-Type", segment.ContentType)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, segment)
		}
	}
}
