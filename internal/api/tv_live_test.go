package api

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeAdapters is Adapters over the one fake adapter.
type fakeAdapters struct{ adapter *livetvfake.Adapter }

func (a fakeAdapters) Adapter(kind tv.SourceKind) (livetv.Adapter, bool) {
	return a.adapter, kind == a.adapter.SourceKind
}

// fakeLiveParts is the live core as five parts over the fakes, written the
// way the server's own parts are: Build makes the part's own members, Start
// binds the neighbors it needs and does nothing when one is missing, Close
// records itself.
func fakeLiveParts(closed *[]string) map[string]liveTVPart {
	// Several cores built from one set of parts close on their own
	// goroutines.
	var mu sync.Mutex
	closer := func(name string) func(context.Context, *liveTV) error {
		return func(context.Context, *liveTV) error {
			mu.Lock()
			defer mu.Unlock()
			*closed = append(*closed, name)
			return nil
		}
	}
	profile := livetvfake.Profile{UserID: 1, ProfileID: "p"}
	allowed := livetvfake.Access{profile: {"a": {SourceID: "s1", Timeshift: time.Minute, AccessRevision: "r1"}}}
	sessions := &livetvfake.Sessions{Store: livetvfake.NewSessionStore(), Access: allowed, Limits: livetvfake.AccountLimits{}, Grants: livetvfake.Grants{}, Window: time.Minute}
	delivery := &livetvfake.Delivery{Grants: livetvfake.Grants{}}
	return map[string]liveTVPart{
		"sources": {Name: "sources", Close: closer("sources"), Build: func(_ Dependencies, core *liveTV) error {
			admin := livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist})
			core.Sources, core.SourceAdmin, core.Adapters, core.Feeder = admin.SourceStore, admin, fakeAdapters{admin.Adapter}, &livetvfake.Feeder{}
			return nil
		}},
		"hub": {Name: "hub", Close: closer("hub"), Build: func(_ Dependencies, core *liveTV) error {
			core.Hub = livetvfake.NewHub(0, 0)
			return nil
		}},
		"packager": {Name: "packager", Close: closer("packager"), Build: func(_ Dependencies, core *liveTV) error {
			core.Planner, core.Packager = livetvfake.Planner{}, &livetvfake.Packager{}
			return nil
		}},
		"sessions": {Name: "sessions", Close: closer("sessions"),
			Build: func(_ Dependencies, core *liveTV) error {
				core.Sessions, core.FetchGuard, core.Access, core.Grants = sessions, sessions, allowed, livetvfake.Grants{}
				core.ViewerSessions = viewerSessions{sessions}
				return nil
			},
			Start: func(_ context.Context, core *liveTV) error {
				if hub, ok := core.Hub.(*livetvfake.Hub); ok {
					sessions.Hub = hub
				}
				return nil
			}},
		"delivery": {Name: "delivery", Close: closer("delivery"),
			Build: func(_ Dependencies, core *liveTV) error {
				core.Delivery = delivery
				return nil
			},
			Start: func(_ context.Context, core *liveTV) error {
				delivery.Guard, delivery.Hub = core.FetchGuard, core.Hub
				return nil
			}},
	}
}

func permutations(names []string) [][]string {
	if len(names) <= 1 {
		return [][]string{slices.Clone(names)}
	}
	var out [][]string
	for i, name := range names {
		rest := slices.Concat(names[:i], names[i+1:])
		for _, tail := range permutations(rest) {
			out = append(out, append([]string{name}, tail...))
		}
	}
	return out
}

func setLiveParts(t *testing.T, parts ...liveTVPart) {
	t.Helper()
	saved := liveTVParts
	t.Cleanup(func() { liveTVParts = saved })
	liveTVParts = nil
	for _, part := range parts {
		registerLiveTVPart(part)
	}
}

// TestLiveTVPartsAssembleInAnyOrder wires the fakes in every order the
// part files could be compiled in. In each, the core comes up ready, a
// session starts through it, and shutdown closes every part, last started
// first, before the shutdown is reported done.
func TestLiveTVPartsAssembleInAnyOrder(t *testing.T) {
	names := []string{"sources", "hub", "packager", "sessions", "delivery"}
	for _, order := range permutations(names) {
		var closed []string
		parts := fakeLiveParts(&closed)
		var registered []liveTVPart
		for _, name := range order {
			registered = append(registered, parts[name])
		}
		setLiveParts(t, registered...)
		ctx, cancel := context.WithCancel(t.Context())
		core := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
		if core.ready() {
			t.Fatalf("%v: ready before the parts started", order)
		}
		done := startLiveTV(ctx, core)
		if !core.ready() {
			t.Fatalf("%v: not ready; missing %v", order, core.Missing())
		}
		viewer := livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "p"}, PlayerInstanceID: "tv"}
		if _, err := core.Sessions.Start(ctx, livetv.StartRequest{Viewer: viewer, ChannelID: "a", AttemptID: "t1"}); err != nil {
			t.Fatalf("%v: a session did not start: %v", order, err)
		}
		var v2 apiv2.Dependencies
		core.install(&v2)
		if v2.TVLive == nil || v2.AdminTVSources == nil || v2.AdminTVJobs == nil || v2.AdminTVGuide != nil || v2.AdminTVStreams != nil {
			t.Fatalf("%v: installed %v", order, []any{v2.TVLive, v2.AdminTVSources, v2.AdminTVJobs, v2.AdminTVGuide, v2.AdminTVStreams})
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%v: shutdown did not finish", order)
		}
		want := slices.Clone(order)
		slices.Reverse(want)
		if !slices.Equal(closed, want) {
			t.Fatalf("%v: closed %v, want the reverse", order, closed)
		}
		if job := core.Jobs.Start(livetv.JobSourceRefresh, "s1", func(context.Context) (livetv.JobOutcome, error) { return livetv.JobOutcome{}, nil }); job.State != livetv.JobFailed {
			t.Fatalf("%v: the job runner took work after shutdown: %+v", order, job)
		}
	}
}

// TestLiveTVPartsMissingOrFailing pins what an incomplete build does: with
// any one part absent, or failing to build, or failing to start, the others
// keep their members, nothing panics, and live channels are not ready.
func TestLiveTVPartsMissingOrFailing(t *testing.T) {
	names := []string{"sources", "hub", "packager", "sessions", "delivery"}
	broken := errors.New("a required setting is missing")
	for _, absent := range names {
		for _, how := range []string{"absent", "build fails", "start fails"} {
			var closed []string
			parts := fakeLiveParts(&closed)
			var registered []liveTVPart
			for _, name := range names {
				part := parts[name]
				if name == absent {
					switch how {
					case "absent":
						continue
					case "build fails":
						build := part.Build
						part.Build = func(deps Dependencies, core *liveTV) error { _ = build(deps, core); return broken }
					case "start fails":
						part.Start = func(context.Context, *liveTV) error { return broken }
					}
				}
				registered = append(registered, part)
			}
			setLiveParts(t, registered...)
			ctx, cancel := context.WithCancel(t.Context())
			core := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
			done := startLiveTV(ctx, core)
			if core.ready() {
				t.Fatalf("%s %s: live channels are ready", absent, how)
			}
			if how != "start fails" && len(core.Missing()) == 0 {
				t.Fatalf("%s %s: nothing reported missing", absent, how)
			}
			if absent != "sources" && core.SourceAdmin == nil {
				t.Fatalf("%s %s: took the source part with it", absent, how)
			}
			cancel()
			<-done
			// A part that is absent, was not built or did not start is not
			// closed either.
			if len(closed) != len(names)-1 || slices.Contains(closed, absent) {
				t.Fatalf("%s %s: closed %v", absent, how, closed)
			}
		}
	}
}

// TestLiveTVIsBuiltOncePerProcess pins that a second router of the same
// server reuses the started core, that shutdown work is registered, and
// that a router without an application context starts nothing.
func TestLiveTVIsBuiltOncePerProcess(t *testing.T) {
	starts := 0
	setLiveParts(t, liveTVPart{Name: "hub", Start: func(context.Context, *liveTV) error { starts++; return nil }})
	// No application context, or one that never ends: a core of its own,
	// never started and never ready, with a job runner all the same, since a
	// part's handler may start a job through such a router.
	for name, deps := range map[string]Dependencies{"no context": {}, "a context that never ends": {AppContext: context.Background()}} {
		one, two := liveTVFor(deps, nil, nil, nil), liveTVFor(deps, nil, nil, nil)
		if one == two || one.Jobs == nil || one.ready() || starts != 0 {
			t.Fatalf("%s: shared %t, job runner %t, ready %t, %d starts", name, one == two, one.Jobs != nil, one.ready(), starts)
		}
		job := one.Jobs.Start(livetv.JobSourceRefresh, "s1", func(context.Context) (livetv.JobOutcome, error) { return livetv.JobOutcome{}, nil })
		if job.ID == "" || job.State == livetv.JobFailed {
			t.Fatalf("%s: its job runner refused work: %+v", name, job)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var waits []<-chan struct{}
	deps := Dependencies{AppContext: ctx, RegisterShutdownWork: func(done <-chan struct{}) { waits = append(waits, done) }}
	first, second := liveTVFor(deps, nil, nil, nil), liveTVFor(deps, nil, nil, nil)
	if first != second || starts != 1 || len(waits) != 1 {
		t.Fatalf("two routers: same core %t, %d starts, %d shutdown registrations", first == second, starts, len(waits))
	}
	cancel()
	select {
	case <-waits[0]:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
}

// TestLiveSessionsEndWithTheLoginSession pins the sign-out hook: what ends
// a login session or deletes a profile ends its live sessions, and
// forgetting a device does not.
func TestLiveSessionsEndWithTheLoginSession(t *testing.T) {
	hub := livetvfake.NewHub(0, 0)
	allowed := livetvfake.Access{
		{UserID: 1, ProfileID: "p"}: {"a": {SourceID: "s1", AccessRevision: "r1"}},
		{UserID: 1, ProfileID: "q"}: {"a": {SourceID: "s1", AccessRevision: "r1"}},
	}
	sessions := livetvfake.NewSessions(hub, allowed)
	core := &liveTV{}
	core.Sessions = sessions
	ender := &liveSessionEnder{}
	ender.RevokeSession(t.Context(), 1, "login-1") // no live core yet: nothing to do
	ender.live.Store(core)
	start := func(profile, login, player string) livetv.Session {
		t.Helper()
		viewer := livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: profile}, LoginSessionID: login, PlayerInstanceID: player}
		session, err := sessions.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: "a", AttemptID: player})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		return session
	}
	state := func(id string) (livetv.SessionState, livetv.EndReason) {
		session, _ := sessions.Store.Get(t.Context(), id)
		return session.State, session.EndReason
	}
	one, two, three := start("p", "login-1", "tv"), start("p", "login-2", "phone"), start("q", "login-2", "tablet")
	ender.RevokeProfileDevice(t.Context(), 1, "device", "p")
	ender.RevokeSession(t.Context(), 1, "login-1")
	if _, reason := state(one.ID); reason != livetv.EndSignedOut {
		t.Fatalf("the signed-out login session's stream: %q", reason)
	}
	if s, _ := state(two.ID); s == livetv.SessionEnded {
		t.Fatal("another login session's stream ended")
	}
	ender.RevokeProfile(t.Context(), 1, "q")
	if _, reason := state(three.ID); reason != livetv.EndProfileChange {
		t.Fatalf("the deleted profile's stream: %q", reason)
	}
	if s, _ := state(two.ID); s == livetv.SessionEnded {
		t.Fatal("another profile's stream ended")
	}
	four := start("p", "login-4", "tablet")
	kept := start("q", "login-5", "browser")
	ender.RevokeSessions(t.Context(), 1, []string{"login-2", "login-4"})
	for _, id := range []string{two.ID, four.ID} {
		if _, reason := state(id); reason != livetv.EndSignedOut {
			t.Errorf("batch sign-out left %s with reason %q", id, reason)
		}
	}
	if s, _ := state(kept.ID); s == livetv.SessionEnded {
		t.Fatal("batch sign-out ended an unrelated login session's stream")
	}
}

// viewerSessions stands in for the handler that fills a request's viewer.
type viewerSessions struct{ livetv.Sessions }

func (viewerSessions) StartTVLiveSession(context.Context, access.Scope, livetv.StartRequest) (livetv.Session, error) {
	return livetv.Session{}, livetv.ErrNotAvailable
}

func (viewerSessions) TVLiveSession(context.Context, access.Scope, string, time.Duration) (livetv.Session, error) {
	return livetv.Session{}, livetv.ErrNotAvailable
}

func (viewerSessions) HeartbeatTVLiveSession(context.Context, access.Scope, string, livetv.Beat) (livetv.Session, error) {
	return livetv.Session{}, livetv.ErrNotAvailable
}

func (viewerSessions) StopTVLiveSession(context.Context, access.Scope, string, bool) error {
	return nil
}

// TestSigningAnAccountOutEverywhereEndsItsLiveSessions pins the second
// hook: what revokes every login session of an account ends every live
// session of it, after the server's own hook has run, and nobody else's.
func TestSigningAnAccountOutEverywhereEndsItsLiveSessions(t *testing.T) {
	hub := livetvfake.NewHub(0, 0)
	allowed := livetvfake.Access{
		{UserID: 1, ProfileID: "p"}: {"a": {SourceID: "s1", AccessRevision: "r1"}},
		{UserID: 2, ProfileID: "p"}: {"a": {SourceID: "s1", AccessRevision: "r1"}},
	}
	sessions := livetvfake.NewSessions(hub, allowed)
	core := &liveTV{}
	core.Sessions, core.SessionStore = sessions, sessions.Store
	liveTVProcess.Lock()
	savedCore := liveTVOfProcess
	liveTVOfProcess = core
	liveTVProcess.Unlock()
	t.Cleanup(func() { liveTVProcess.Lock(); liveTVOfProcess = savedCore; liveTVProcess.Unlock() })

	start := func(user int, player string) livetv.Session {
		t.Helper()
		viewer := livetv.Viewer{Scope: access.Scope{UserID: user, ProfileID: "p"}, LoginSessionID: "login-" + player, PlayerInstanceID: player}
		session, err := sessions.Start(t.Context(), livetv.StartRequest{Viewer: viewer, ChannelID: "a", AttemptID: player})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		return session
	}
	tv1, phone1, other := start(1, "tv"), start(1, "phone"), start(2, "tablet")
	if n, _, _ := core.LiveStreams(t.Context(), 1); n != 2 {
		t.Fatalf("the account's live streams count %d, want 2", n)
	}
	var inner []int
	hook := WithLiveSessionsEnded(func(_ context.Context, userID int) { inner = append(inner, userID) })
	hook(t.Context(), 1)
	for _, id := range []string{tv1.ID, phone1.ID} {
		if session, _ := sessions.Store.Get(t.Context(), id); session.State != livetv.SessionEnded || session.EndReason != livetv.EndSignedOut {
			t.Errorf("session %s after the account was signed out: %s %s", id, session.State, session.EndReason)
		}
	}
	if session, _ := sessions.Store.Get(t.Context(), other.ID); session.State == livetv.SessionEnded {
		t.Error("another account's session ended")
	}
	if n, _, _ := core.LiveStreams(t.Context(), 1); n != 0 || !slices.Equal(inner, []int{1}) {
		t.Errorf("after the hook: %d live streams, the server's own hook ran for %v", n, inner)
	}
	WithLiveSessionsEnded(nil)(t.Context(), 2) // no hook of the server's own
}

// TestPartsAreToldWhenLiveChannelsAreTurnedOn pins the hook a part
// registers on: every registered function runs once when the settings write
// says live channels were turned on, under the server's context and not the
// request's, without the write waiting; and nothing runs on a core whose
// parts have not started.
func TestPartsAreToldWhenLiveChannelsAreTurnedOn(t *testing.T) {
	setLiveParts(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ran := make(chan string, 4)
	block := make(chan struct{})
	register := func(core *liveTV) {
		core.OnLiveEnabled(func(ctx context.Context) { <-block; ran <- "fill" })
		core.OnLiveEnabled(func(ctx context.Context) {
			select {
			case <-ctx.Done():
				ran <- "canceled"
			case <-block:
				ran <- "refresh"
			}
		})
	}
	idle := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
	register(idle)
	idle.liveTurnedOn(t.Context())

	core := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
	register(core)
	startLiveTV(ctx, core)
	request, endRequest := context.WithCancel(t.Context())
	core.liveTurnedOn(request) // returns while both are still blocked
	endRequest()               // the settings request ends; the work does not
	close(block)
	got := []string{<-ran, <-ran}
	slices.Sort(got)
	if !slices.Equal(got, []string{"fill", "refresh"}) {
		t.Fatalf("the registered work ran as %v", got)
	}
	select {
	case extra := <-ran:
		t.Fatalf("work ran on a core that never started, or twice: %s", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

// A stopped packager must never report a stream failure while its hub
// still has viewers. Use the real registrations in the least favorable
// order, replacing their work with a record of what shutdown closed.
func TestTheHistoryPartClosesLast(t *testing.T) {
	var closed []string
	parts := make(map[string]liveTVPart)
	for _, part := range liveTVParts {
		part.Build, part.Start = nil, nil
		part.Close = func(context.Context, *liveTV) error {
			closed = append(closed, part.Name)
			return nil
		}
		parts[part.Name] = part
	}
	setLiveParts(t, parts["hub"], parts["hls"], parts["history"])
	ctx, cancel := context.WithCancel(t.Context())
	core := buildLiveTV(livetv.NewMemoryJobs(ctx), Dependencies{}, nil, nil, nil)
	done := startLiveTV(ctx, core)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if !slices.Equal(closed, []string{"hub", "hls", "history"}) {
		t.Fatalf("closed %v, want hub, HLS, history", closed)
	}
}
