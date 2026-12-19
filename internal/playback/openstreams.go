package playback

import (
	"context"
	"sync"
	"time"
)

const (
	// openStreamCutMemory is how long a cut is remembered, so a response that
	// registers just after the cut that should have ended it is ended too.
	// It has to cover the gap between a request's entry check and its
	// registration, which holds file lookups and can hold a cold mount.
	openStreamCutMemory = 30 * time.Second
	// openStreamCutMemoryMax bounds the remembered cuts.
	openStreamCutMemoryMax = 4096
)

// OpenStream names what can revoke one media response that is being written.
type OpenStream struct {
	// SessionID is the playback session, and TransportID its transcode
	// transport when that has an id of its own: the ids a deny marker names.
	SessionID   string
	TransportID string
	// UserID and LoginSessionID name the login session whose credential
	// authorized the response. Both are zero for a response that a stream
	// token authorized, which no login session can end.
	UserID         int
	LoginSessionID string
}

// OpenStreams is the registry of media responses this process is still
// writing. An entry check refuses a revoked session's next request, but a
// direct-play or progressive response can run for the length of a title
// behind one request, so a revocation has to reach the response itself. A
// handler registers its response with Watch and ends it when the returned
// channel closes; whatever learns of a revocation calls Cut or
// CutEndedLogins.
//
// The registry holds one entry per open response and drops it when the
// handler releases it, so its size follows the number of responses in
// flight. A nil *OpenStreams registers nothing and cuts nothing.
type OpenStreams struct {
	now func() time.Time

	mu     sync.Mutex
	byID   map[string]map[*openStream]struct{}
	logins map[openStreamLogin]map[*openStream]struct{}
	// recent remembers cuts for openStreamCutMemory; see Watch.
	recent     map[openStreamCut]time.Time
	nextForget time.Time
}

type openStreamLogin struct {
	userID    int
	sessionID string
}

// openStreamCut is the key of one remembered cut: an id, or a login session.
type openStreamCut struct {
	id    string
	login openStreamLogin
}

type openStream struct {
	ids   []string
	login openStreamLogin
	cut   chan struct{}
}

// NewOpenStreams returns an empty registry.
func NewOpenStreams() *OpenStreams {
	return newOpenStreams(time.Now)
}

func newOpenStreams(now func() time.Time) *OpenStreams {
	return &OpenStreams{
		now:    now,
		byID:   make(map[string]map[*openStream]struct{}),
		logins: make(map[openStreamLogin]map[*openStream]struct{}),
		recent: make(map[openStreamCut]time.Time),
	}
}

// Watch registers one open response and returns a channel that closes when
// the response is revoked, with the release its handler must run when the
// response ends.
//
// A response whose id or login session was cut within openStreamCutMemory
// gets a closed channel: its request passed the entry check just before the
// revocation landed, and the cut that would have ended it has already run. A
// stream that names nothing gets a nil channel, which never closes.
func (o *OpenStreams) Watch(stream OpenStream) (<-chan struct{}, func()) {
	if o == nil {
		return nil, func() {}
	}
	entry := &openStream{cut: make(chan struct{})}
	if stream.SessionID != "" {
		entry.ids = append(entry.ids, stream.SessionID)
	}
	if stream.TransportID != "" && stream.TransportID != stream.SessionID {
		entry.ids = append(entry.ids, stream.TransportID)
	}
	if stream.UserID > 0 && stream.LoginSessionID != "" {
		entry.login = openStreamLogin{userID: stream.UserID, sessionID: stream.LoginSessionID}
	}
	bound := entry.login != openStreamLogin{}
	if len(entry.ids) == 0 && !bound {
		return nil, func() {}
	}

	o.mu.Lock()
	if o.recentlyCutLocked(entry, bound) {
		o.mu.Unlock()
		close(entry.cut)
		return entry.cut, func() {}
	}
	for _, id := range entry.ids {
		if o.byID[id] == nil {
			o.byID[id] = make(map[*openStream]struct{})
		}
		o.byID[id][entry] = struct{}{}
	}
	if bound {
		if o.logins[entry.login] == nil {
			o.logins[entry.login] = make(map[*openStream]struct{})
		}
		o.logins[entry.login][entry] = struct{}{}
	}
	o.mu.Unlock()

	var once sync.Once
	return entry.cut, func() {
		once.Do(func() {
			o.mu.Lock()
			o.removeLocked(entry)
			o.mu.Unlock()
		})
	}
}

func (o *OpenStreams) recentlyCutLocked(entry *openStream, bound bool) bool {
	if len(o.recent) == 0 {
		return false
	}
	now := o.now()
	recent := func(key openStreamCut) bool {
		at, ok := o.recent[key]
		return ok && now.Sub(at) < openStreamCutMemory
	}
	for _, id := range entry.ids {
		if recent(openStreamCut{id: id}) {
			return true
		}
	}
	return bound && recent(openStreamCut{login: entry.login})
}

// removeLocked takes entry out of both indexes. It is safe for an entry that
// a cut already removed.
func (o *OpenStreams) removeLocked(entry *openStream) {
	for _, id := range entry.ids {
		if set := o.byID[id]; set != nil {
			delete(set, entry)
			if len(set) == 0 {
				delete(o.byID, id)
			}
		}
	}
	if set := o.logins[entry.login]; set != nil {
		delete(set, entry)
		if len(set) == 0 {
			delete(o.logins, entry.login)
		}
	}
}

// Cut ends every open response registered under a playback session or
// transport id, and reports how many it ended.
func (o *OpenStreams) Cut(id string) int {
	if o == nil || id == "" {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rememberLocked(openStreamCut{id: id})
	return o.cutLocked(o.byID[id])
}

// CutLogin ends every open response that one login session's credential
// authorized, and reports how many it ended.
func (o *OpenStreams) CutLogin(userID int, loginSessionID string) int {
	if o == nil || userID <= 0 || loginSessionID == "" {
		return 0
	}
	login := openStreamLogin{userID: userID, sessionID: loginSessionID}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rememberLocked(openStreamCut{login: login})
	return o.cutLocked(o.logins[login])
}

// cutLocked closes each entry's channel once: an entry leaves both indexes
// here, so no later cut or release finds it again.
func (o *OpenStreams) cutLocked(set map[*openStream]struct{}) int {
	entries := make([]*openStream, 0, len(set))
	for entry := range set {
		entries = append(entries, entry)
	}
	for _, entry := range entries {
		o.removeLocked(entry)
		close(entry.cut)
	}
	return len(entries)
}

func (o *OpenStreams) rememberLocked(key openStreamCut) {
	now := o.now()
	if len(o.recent) >= openStreamCutMemoryMax {
		o.forgetLocked(now)
	}
	o.recent[key] = now
}

// forgetLocked makes room in a full cut memory. It drops the cuts that are
// past their window, at most once a second, and when every cut is younger
// than that, any one of them.
func (o *OpenStreams) forgetLocked(now time.Time) {
	if !now.Before(o.nextForget) {
		for remembered, at := range o.recent {
			if now.Sub(at) >= openStreamCutMemory {
				delete(o.recent, remembered)
			}
		}
		o.nextForget = now.Add(time.Second)
	}
	for remembered := range o.recent {
		if len(o.recent) < openStreamCutMemoryMax {
			return
		}
		delete(o.recent, remembered)
	}
}

// IDs returns the playback session and transport ids that have an open
// response, in no particular order.
func (o *OpenStreams) IDs() []string {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	ids := make([]string, 0, len(o.byID))
	for id := range o.byID {
		ids = append(ids, id)
	}
	return ids
}

// OpenStreamLogin is a login session behind at least one open response.
type OpenStreamLogin struct {
	UserID         int
	LoginSessionID string
}

// Logins returns the login sessions that authorized an open response, once
// each, in no particular order. A process that cannot read the login
// sessions itself (a key-only proxy) lists them to whoever can, and cuts
// the revoked ones with CutLogin.
func (o *OpenStreams) Logins() []OpenStreamLogin {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	logins := make([]OpenStreamLogin, 0, len(o.logins))
	for login := range o.logins {
		logins = append(logins, OpenStreamLogin{UserID: login.userID, LoginSessionID: login.sessionID})
	}
	return logins
}

// CutEndedLogins checks the login sessions behind userID's open responses
// with active and ends the responses of those that are no longer active. It
// reports how many responses it ended.
//
// It is what a node runs when it hears that some of an account's login
// sessions were revoked: the notice names the account, not the sessions, and
// a session that stays signed in keeps its streams. A check that fails says
// nothing about the session, so its responses are left alone.
func (o *OpenStreams) CutEndedLogins(ctx context.Context, userID int, active func(ctx context.Context, loginSessionID string, userID int) (bool, error)) int {
	if o == nil || userID <= 0 || active == nil {
		return 0
	}
	o.mu.Lock()
	var sessions []string
	for login := range o.logins {
		if login.userID == userID {
			sessions = append(sessions, login.sessionID)
		}
	}
	o.mu.Unlock()

	ended := 0
	for _, sessionID := range sessions {
		if ok, err := active(ctx, sessionID, userID); err != nil || ok {
			continue
		}
		ended += o.CutLogin(userID, sessionID)
	}
	return ended
}

// RecheckLogins checks every login session that has an open response with
// one call of live, and ends the responses of those it does not report as
// signed in. live gets the sessions as parallel slices, loginSessionIDs[i]
// being a session of account userIDs[i], and answers by session id. It
// reports how many responses it ended.
//
// It is the safety net under CutEndedLogins, which only runs when a process
// hears that an account's login sessions ended: an announcement that never
// arrived, a check that failed then, or a session that expired with no
// announcement at all is caught here. With no such response open, live is
// not called. When live fails, nothing is ended.
func (o *OpenStreams) RecheckLogins(ctx context.Context, live func(ctx context.Context, loginSessionIDs []string, userIDs []int) (map[string]bool, error)) (int, error) {
	if o == nil || live == nil {
		return 0, nil
	}
	o.mu.Lock()
	sessions := make([]string, 0, len(o.logins))
	accounts := make([]int, 0, len(o.logins))
	for login := range o.logins {
		sessions = append(sessions, login.sessionID)
		accounts = append(accounts, login.userID)
	}
	o.mu.Unlock()
	if len(sessions) == 0 {
		return 0, nil
	}
	signedIn, err := live(ctx, sessions, accounts)
	if err != nil {
		return 0, err
	}
	ended := 0
	for i, sessionID := range sessions {
		if !signedIn[sessionID] {
			ended += o.CutLogin(accounts[i], sessionID)
		}
	}
	return ended, nil
}

// OnAbort runs cut, once, if abort closes before the returned stop is called.
// stop ends the wait and reports whether cut ran; it returns only after a cut
// that had started has finished, so cut never runs once stop has returned. A
// nil abort never fires.
//
// A handler that writes one long response uses it to let a revocation break
// the write it is blocked in.
func OnAbort(abort <-chan struct{}, cut func()) (stop func() bool) {
	if abort == nil {
		return func() bool { return false }
	}
	done := make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		select {
		case <-abort:
			cut()
			ran <- true
		case <-done:
			ran <- false
		}
	}()
	var (
		once  sync.Once
		fired bool
	)
	return func() bool {
		once.Do(func() {
			close(done)
			fired = <-ran
		})
		return fired
	}
}

// FirstClosed returns a channel that closes when a or b closes, and the
// release its caller must run when it stops waiting. A nil channel never
// closes.
func FirstClosed(a, b <-chan struct{}) (<-chan struct{}, func()) {
	switch {
	case a == nil:
		return b, func() {}
	case b == nil:
		return a, func() {}
	}
	either := make(chan struct{})
	done := make(chan struct{})
	go func() {
		select {
		case <-a:
			close(either)
		case <-b:
			close(either)
		case <-done:
		}
	}()
	var once sync.Once
	return either, func() { once.Do(func() { close(done) }) }
}
