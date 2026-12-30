package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// fakeSessionRegistry is a GetSession + RegisterReconstructed double.
type fakeSessionRegistry struct {
	mu       sync.Mutex
	sessions map[string]*Session
	// limitsErr, when non-nil, is returned by RegisterReconstructedWithLimits to
	// simulate a limit-provider failure (e.g. a transient Postgres error), so the
	// fail-open admission path can be exercised. A real SessionManager surfaces
	// such failures wrapped with ErrLimitProviderUnavailable.
	limitsErr error
}

func (f *fakeSessionRegistry) GetSession(id string) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		return s, nil
	}
	return nil, ErrSessionNotFound
}

func (f *fakeSessionRegistry) RegisterReconstructed(s *Session) *Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions == nil {
		f.sessions = map[string]*Session{}
	}
	if existing, ok := f.sessions[s.ID]; ok {
		return existing
	}
	f.sessions[s.ID] = s
	return s
}

// RegisterReconstructedWithLimits mirrors RegisterReconstructed for the tests.
func (f *fakeSessionRegistry) RegisterReconstructedWithLimits(_ context.Context, s *Session) (*Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessions == nil {
		f.sessions = map[string]*Session{}
	}
	if existing, ok := f.sessions[s.ID]; ok {
		return existing, nil
	}
	if f.limitsErr != nil {
		return nil, f.limitsErr
	}
	f.sessions[s.ID] = s
	return s, nil
}

func (f *fakeSessionRegistry) RollbackReconstructedToneMap(expected *Session) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if expected == nil || f.sessions[expected.ID] != expected {
		return false
	}
	delete(f.sessions, expected.ID)
	return true
}

func (f *fakeSessionRegistry) CaptureReconstructedExecution(sessionID string) (*Session, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	current := f.sessions[sessionID]
	if current == nil {
		return nil, 0
	}
	return current, current.streamRevision
}

func (f *fakeSessionRegistry) CaptureTokenExecution(sessionID string) (*Session, uint64) {
	return f.CaptureReconstructedExecution(sessionID)
}

func (f *fakeSessionRegistry) ConfirmReconstructedExecution(expected *Session, revision uint64, mode tonemap.Mode, encoderHWAccel string) *Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	if expected == nil {
		return nil
	}
	current := f.sessions[expected.ID]
	if current == expected && current.streamRevision == revision {
		current.ToneMapMode = mode
		current.TranscodeHWAccel = encoderHWAccel
	}
	return current
}

func TestLoadOrReconstructSession(t *testing.T) {
	ctx := context.Background()
	cardPtr := func(c RecipeCard) *RecipeCard { return &c }
	registered := func(t *testing.T, reg *fakeSessionRegistry) {
		t.Helper()
		if _, err := reg.GetSession("s"); err != nil {
			t.Fatalf("reconstructed session not registered: %v", err)
		}
	}

	tests := []struct {
		name       string
		live       *Session // registered under its ID before the lookup
		limitsErr  error
		id         string // defaults to "s"
		caller     int
		card       *RecipeCard
		wantStatus SessionLoadStatus
		check      func(*testing.T, *Session, *fakeSessionRegistry)
	}{
		{
			name: "live session, matching owner -> loaded", live: &Session{ID: "s", UserID: 5}, caller: 5, wantStatus: SessionLoaded,
			check: func(t *testing.T, got *Session, _ *fakeSessionRegistry) {
				if got == nil || got.ID != "s" {
					t.Fatalf("session = %+v", got)
				}
			},
		},
		{name: "live session, mismatched owner -> forbidden", live: &Session{ID: "s", UserID: 5}, caller: 9, wantStatus: SessionForbidden},
		{name: "live session, zero caller -> loaded (UUID as bearer)", live: &Session{ID: "s", UserID: 5}, caller: 0, wantStatus: SessionLoaded},
		// A v3 transport that negotiated header-authenticated media never treats its
		// session UUID as a credential, so the front door refuses an anonymous
		// caller instead of leaving that rule to each serve handler.
		{
			name: "live media-authorized session, zero caller -> unauthorized", live: &Session{ID: "s", UserID: 5, RequireMediaAuthorization: true},
			caller: 0, wantStatus: SessionUnauthorized,
			check: func(t *testing.T, got *Session, _ *fakeSessionRegistry) {
				if got != nil {
					t.Fatalf("session = %+v, want unauthorized", got)
				}
			},
		},
		{name: "live media-authorized session, owner -> loaded", live: &Session{ID: "s", UserID: 5, RequireMediaAuthorization: true}, caller: 5, wantStatus: SessionLoaded},
		{
			name: "miss + remux token + matching owner -> reconstructed with method", caller: 5,
			card: cardPtr(NewRemuxRecipeCard("s", 5, "p", 77, true, 2)), wantStatus: SessionLoaded,
			check: func(t *testing.T, got *Session, reg *fakeSessionRegistry) {
				if got == nil || got.PlayMethod != PlayRemux || got.MediaFileID != 77 || !got.TranscodeAudio || got.AudioTrackIndex != 2 {
					t.Fatalf("reconstructed remux session wrong: %+v", got)
				}
				registered(t, reg)
			},
		},
		{name: "miss + token + mismatched owner -> missing (reconstruct refuses)", caller: 9, card: cardPtr(NewDirectRecipeCard("s", 5, "p", 77)), wantStatus: SessionMissing},
		{name: "miss + token for a different session id -> missing", caller: 5, card: cardPtr(NewDirectRecipeCard("other", 5, "p", 77)), wantStatus: SessionMissing},
		{name: "miss + no token -> missing", id: "nope", caller: 5, wantStatus: SessionMissing},
		// The fail-open admission surfaces as SessionLoaded (not SessionMissing
		// -> 404) when the limit provider is transiently unavailable.
		{
			name:      "miss + token + provider error -> loaded (fails open)",
			limitsErr: fmt.Errorf("load session limits: %w", errors.Join(ErrLimitProviderUnavailable, errors.New("db timeout"))),
			caller:    5, card: cardPtr(NewDirectRecipeCard("s", 5, "p", 77)), wantStatus: SessionLoaded,
			check: func(t *testing.T, got *Session, reg *fakeSessionRegistry) {
				if got == nil || got.ID != "s" || got.UserID != 5 {
					t.Fatalf("admitted session wrong: %+v", got)
				}
				registered(t, reg)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeSessionRegistry{limitsErr: tt.limitsErr}
			if tt.live != nil {
				reg.sessions = map[string]*Session{tt.live.ID: tt.live}
			}
			m := NewTranscodeManager()
			m.Sessions = reg
			id := tt.id
			if id == "" {
				id = "s"
			}
			got, status := m.LoadOrReconstructSession(ctx, reg.GetSession, id, tt.caller, tt.card)
			if status != tt.wantStatus {
				t.Fatalf("status = %v session = %+v, want %v", status, got, tt.wantStatus)
			}
			if tt.check != nil {
				tt.check(t, got, reg)
			}
		})
	}
}

func TestLoadOrReconstructTranscode_TransientExecutorFailureRetriesWithoutZombie(t *testing.T) {
	ctx := context.Background()
	sessions := NewSessionManager(0, 0)
	m := NewTranscodeManager()
	m.Sessions = sessions
	m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{} }
	// The encoder from before the restart, which the rebuild replaces.
	m.RestoreReconstructedClient = func(_ context.Context, card *RecipeCard) { card.EncoderHWAccel = transcodeHWQSV }

	card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{
		SessionID:            "s",
		ToneMapPolicy:        tonemap.PolicySoftwareOnly,
		ToneMapMode:          tonemap.ModeSoftware,
		ToneMapSourceKind:    tonemap.SourcePQ,
		ToneMapRecipeVersion: TransformationHDRToSDRToneMapRecipeVersionV3,
		TargetCodecVideo:     "h264",
		FastStart:            true,
	})

	var resolveCalls int
	m.resolveToneMapExecutor = func(_ context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
		resolveCalls++
		provisional, err := sessions.GetSession("s")
		if err != nil {
			t.Fatalf("provisional session missing during executor resolution: %v", err)
		}
		if provisional.ToneMapMode != "" {
			t.Fatalf("provisional ToneMapMode = %q, want empty until executor confirmation", provisional.ToneMapMode)
		}
		if resolveCalls == 1 {
			return opts, errors.New("temporary capability probe failure")
		}
		opts.ToneMapMode = tonemap.ModeSoftware
		opts.ToneMapFilter = tonemap.SoftwareFilterHable
		opts.HWAccel = HWAccelNone
		return opts, nil
	}
	m.startTranscode = func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		// Checked here too, because the report below would hide a lost state.
		if restored, err := sessions.GetSession("s"); err != nil || !restored.IsPaused || restored.Position != 123 {
			t.Errorf("session during the rebuild = %+v (err %v), want the control copy's pause and position", restored, err)
		}
		// The player reports progress while its transcode is rebuilt.
		if err := sessions.UpdateProgress("s", 123, true); err != nil {
			t.Error(err)
		}
		return &TranscodeSession{opts: opts}, nil
	}

	// The control connection restored before the first media request must
	// outlast the failed attempt.
	if !m.RestoreForControl(ctx, card, 5, &ProgressSampleV3{Sequence: 3, Position: 123, IsPaused: true}) {
		t.Fatal("no control copy")
	}
	if err := sessions.SetRealtimeConnection("s", true); err != nil {
		t.Fatal(err)
	}

	got, runtime, status := m.LoadOrReconstructTranscode(ctx, sessions.GetSession, "s", 5, -1, &card)
	if status != SessionUnavailable || got != nil || runtime != nil {
		t.Fatalf("first attempt = status %v session %v runtime %v, want retryable unavailable", status, got, runtime)
	}
	if _, err := sessions.GetSession("s"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("failed attempt left a zombie session: %v", err)
	}
	if control, err := sessions.ControllableSession("s"); err != nil || !control.HasRealtimeConnection {
		t.Fatalf("control copy after the failed attempt = %+v (err %v), want it connected", control, err)
	}

	got, runtime, status = m.LoadOrReconstructTranscode(ctx, sessions.GetSession, "s", 5, -1, &card)
	if status != SessionLoaded || got == nil || runtime == nil {
		t.Fatalf("retry = status %v session %v runtime %v, want loaded", status, got, runtime)
	}
	if runtime.Opts().FastStart {
		t.Fatal("reconstructed runtime retained fresh-start manifest tuning")
	}
	if got.ToneMapMode != tonemap.ModeSoftware {
		t.Fatalf("confirmed ToneMapMode = %q, want software", got.ToneMapMode)
	}
	stored, err := sessions.GetSession("s")
	if err != nil || stored.ToneMapMode != tonemap.ModeSoftware || stored.TranscodeHWAccel != HWAccelNone {
		t.Fatalf("stored confirmed session = %+v, err %v", stored, err)
	}
	if !stored.HasRealtimeConnection || !stored.IsPaused || stored.Position != 123 {
		t.Fatalf("retry lost the control copy's state: connected %v, paused %v, position %v", stored.HasRealtimeConnection, stored.IsPaused, stored.Position)
	}
	if resolveCalls != 2 {
		t.Fatalf("executor resolution calls = %d, want one per attempt", resolveCalls)
	}
}

func TestLoadOrReconstructTranscode_ConcurrentReplacementKeepsItsEncoder(t *testing.T) {
	for name, duringLookup := range map[string]bool{
		"during session lookup":     true,
		"during client restoration": false,
	} {
		t.Run(name, func(t *testing.T) {
			sessions := NewSessionManager(0, 0)
			m := NewTranscodeManager()
			m.Sessions = sessions
			m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{HWAccel: HWAccelNone} }
			m.startTranscode = func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
				return &TranscodeSession{opts: opts}, nil
			}
			card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{SessionID: "s", TargetCodecVideo: "h264"})
			// Another request registers the session and changes the plan while
			// this request still holds the original token.
			replace := sync.OnceFunc(func() {
				sessions.RegisterReconstructed(&Session{ID: "s", UserID: 5, PlayMethod: PlayTranscode})
				_, err := sessions.ApplyReplacement("s", SessionReplacement{
					EffectiveMediaFileID: 77,
					StreamState: SessionStreamState{
						PlayMethod: PlayTranscode, PlanID: "new", TranscodeRouteSet: true,
						TranscodeHWAccel: transcodeHWQSV, ToneMapMode: tonemap.ModeHardware,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			getSession := sessions.GetSession
			if duringLookup {
				getSession = func(id string) (*Session, error) {
					replace()
					return sessions.GetSession(id)
				}
			} else {
				m.RestoreReconstructedClient = func(context.Context, *RecipeCard) { replace() }
			}

			checkReplacement := func(request string, got *Session) {
				t.Helper()
				if got.PlanID != "new" || got.TranscodeHWAccel != transcodeHWQSV || got.ToneMapMode != tonemap.ModeHardware {
					t.Errorf("%s: plan %q has encoder %q and tone mapping %q, want new, qsv and hardware", request, got.PlanID, got.TranscodeHWAccel, got.ToneMapMode)
				}
			}
			for _, request := range []string{"rebuild", "queued request reusing the runtime"} {
				got, runtime, status, err := m.LoadOrReconstructTranscodeWithError(t.Context(), getSession, "s", 5, -1, &card)
				if err != nil || status != SessionLoaded || got == nil || runtime == nil || runtime.Opts().EffectiveEncoderHWAccel() != HWAccelNone {
					t.Fatalf("%s: expected software, got status %v, runtime %v, err %v", request, status, runtime, err)
				}
				checkReplacement(request, got)
			}

			// A manifest or segment request that saw no runtime before the
			// replacement can still find the old one on its second lookup.
			if runtime, err := m.ReconstructServedTranscode(t.Context(), "s", -1, card); err != nil || runtime == nil {
				t.Fatalf("second lookup: runtime %v, err %v", runtime, err)
			}
			current, err := sessions.GetSession("s")
			if err != nil {
				t.Fatal(err)
			}
			checkReplacement("second lookup", current)
		})
	}
}

// A request that finds no runtime builds one from its token. After a replan was
// rolled back that is the session's own execution again; while a replan is in
// force, or the transcode runs on a node, it is not.
func TestRebuildNamesItsEncoderOnlyOnTheTokensRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		state    SessionStreamState
		rollback bool
		want     string
	}{
		"replan rolled back": {state: SessionStreamState{PlanID: "new"}, rollback: true, want: string(HWAccelNone)},
		"replan in force":    {state: SessionStreamState{PlanID: "new"}, want: transcodeHWQSV},
		"moved to a node":    {state: SessionStreamState{TranscodeNodeURL: "http://node"}, want: transcodeHWQSV},
	} {
		t.Run(name, func(t *testing.T) {
			sessions := NewSessionManager(0, 0)
			m := NewTranscodeManager()
			m.Sessions = sessions
			m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{HWAccel: HWAccelNone} }
			m.startTranscode = func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
				return &TranscodeSession{opts: opts}, nil
			}
			sessions.RegisterReconstructed(&Session{ID: "s", UserID: 5, PlayMethod: PlayTranscode, TranscodeHWAccel: transcodeHWQSV})
			tc.state.PlayMethod, tc.state.TranscodeRouteSet, tc.state.TranscodeHWAccel = PlayTranscode, true, transcodeHWQSV
			rollback, err := sessions.ApplyReplacement("s", SessionReplacement{EffectiveMediaFileID: 77, StreamState: tc.state})
			if err != nil {
				t.Fatal(err)
			}
			if tc.rollback {
				if err := sessions.RollbackReplacement("s", rollback); err != nil {
					t.Fatal(err)
				}
			}
			card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{SessionID: "s", TargetCodecVideo: "h264"})
			if runtime, err := m.ReconstructServedTranscode(t.Context(), "s", -1, card); err != nil || runtime == nil {
				t.Fatalf("runtime %v, err %v", runtime, err)
			}
			got, err := sessions.GetSession("s")
			if err != nil {
				t.Fatal(err)
			}
			if got.TranscodeHWAccel != tc.want {
				t.Errorf("encoder = %q, want %q", got.TranscodeHWAccel, tc.want)
			}
		})
	}
}

// The session a request loaded can end while its transcode is rebuilt, also when
// nothing was registered as the rebuild began. Nothing would then stop the
// transcode, and a control-only copy restored meanwhile does not run one.
func TestLoadOrReconstructTranscode_EndedSessionKeepsNoRuntime(t *testing.T) {
	sessions := NewSessionManager(0, 0)
	m := NewTranscodeManager()
	m.Sessions = sessions
	dir := t.TempDir()
	m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{TranscodeDir: dir} }
	card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{SessionID: "s", TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2})
	lookups := 0
	getSession := func(id string) (*Session, error) {
		if lookups++; lookups == 1 && m.ReconstructSession(t.Context(), id, 5, card) == nil {
			t.Error("another request rebuilt no session")
		}
		return sessions.GetSession(id)
	}
	m.startTranscode = func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		if err := sessions.StopSession("s"); err != nil {
			t.Error(err)
		}
		if !m.RestoreForControl(t.Context(), card, 5, nil) {
			t.Error("the control request restored nothing")
		}
		return &TranscodeSession{opts: opts, stderr: newBoundedTailBuffer(stderrTailMaxBytes)}, nil
	}
	_, runtime, status := m.LoadOrReconstructTranscode(t.Context(), getSession, "s", 5, -1, &card)
	if status != SessionMissing || runtime != nil || m.GetTranscodeSession("s") != nil {
		t.Fatalf("load = status %v, runtime %v, registered %v; want a missing session and no transcode", status, runtime != nil, m.GetTranscodeSession("s") != nil)
	}
}

// CloseTranscodeSessionIf is a compare-and-delete: while a successor holds the
// id it returns false and leaves the successor alone; with the successor as
// expected it returns true.
func TestCloseTranscodeSessionIf_GateContract(t *testing.T) {
	m := NewTranscodeManager()
	dead := &TranscodeSession{}
	successor := &TranscodeSession{}

	// Reconstruct won the race: successor sits in the slot under the same id.
	m.RegisterTranscodeSession("s1", successor)

	// Crash teardown for the dead session must not match -> closure must NOT
	// proceed to stop the (successor's) playback session.
	if m.CloseTranscodeSessionIf("s1", dead, "") {
		t.Fatalf("gate must be false while a successor owns the id")
	}
	if got := m.GetTranscodeSession("s1"); got != successor {
		t.Fatalf("successor transcode must survive, got %v", got)
	}

	// Tearing down the successor itself (the ordinary later stop) must match.
	if !m.CloseTranscodeSessionIf("s1", successor, "") {
		t.Fatalf("gate must be true when expected matches the live entry")
	}
	if got := m.GetTranscodeSession("s1"); got != nil {
		t.Fatalf("successor must be removed once it is the expected session, got %v", got)
	}
}

// ReconstructSession admission contract. A genuine over-cap rejection must
// STILL refuse even after the fail-open change: the ErrTooManyStreams /
// ErrTooManyTranscodes sentinels are not provider errors. The authless
// transcode delivery routes (HLS master.m3u8 / segment) present no userID, so
// a zero caller must be allowed and the rebuilt session bound to the card
// owner. A non-zero caller that does not match the card owner is still refused.
func TestReconstructSessionAdmission(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		limitsErr error
		card      RecipeCard
		caller    int
		wantNil   bool
	}{
		{name: "too many streams", limitsErr: ErrTooManyStreams, card: NewDirectRecipeCard("a", 7, "p", 100), caller: 7, wantNil: true},
		{name: "too many transcodes", limitsErr: ErrTooManyTranscodes, card: NewDirectRecipeCard("a", 7, "p", 100), caller: 7, wantNil: true},
		{name: "zero caller -> reconstructed, bound to card owner", card: NewDirectRecipeCard("s", 5, "p", 77), caller: 0},
		{name: "non-zero mismatched caller -> refused", card: NewDirectRecipeCard("s", 5, "p", 77), caller: 9, wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeSessionRegistry{limitsErr: tt.limitsErr}
			m := NewTranscodeManager()
			m.Sessions = reg
			got := m.ReconstructSession(ctx, tt.card.SessionID, tt.caller, tt.card)
			if tt.wantNil {
				if got != nil {
					t.Fatalf("ReconstructSession = %+v, want refused (nil)", got)
				}
				if _, err := reg.GetSession("a"); errors.Is(tt.limitsErr, ErrTooManyStreams) && err == nil {
					t.Fatal("over-cap reconstruct must not register the session")
				}
				return
			}
			if got == nil {
				t.Fatal("zero caller (UUID-as-bearer route) must reconstruct")
			}
			if got.UserID != 5 {
				t.Fatalf("reconstructed session UserID = %d, want 5 (card owner)", got.UserID)
			}
			if _, err := reg.GetSession("s"); err != nil {
				t.Fatalf("reconstructed session not registered: %v", err)
			}
		})
	}
}

// A rebuild is shared by every request waiting on it, so once it is admitted
// the request that triggered it can end without failing the others. Each step
// here answers an ended request as production does for some recipes: with
// that request's error.
func TestReconstructTranscodeOutlivesTriggeringRequest(t *testing.T) {
	m := NewTranscodeManager()
	m.Config = func() TranscodeRuntimeConfig {
		return TranscodeRuntimeConfig{TranscodeDir: t.TempDir(), HWAccel: transcodeHWQSV}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first step after admission: the request ends here.
	m.resolveToneMapExecutor = func(stepCtx context.Context, opts TranscodeOpts) (TranscodeOpts, error) {
		cancel()
		return opts, stepCtx.Err()
	}
	m.autoTranscodePipeline = func(stepCtx context.Context, opts TranscodeOpts) *AutoTranscodePipeline {
		if stepCtx.Err() != nil {
			t.Error("fallback order resolved on the ended request's context")
		}
		return NewAutoTranscodePipeline(stepCtx, opts)
	}
	m.startTranscode = func(stepCtx context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		if err := stepCtx.Err(); err != nil {
			return nil, err
		}
		return &TranscodeSession{opts: opts, stderr: newBoundedTailBuffer(stderrTailMaxBytes)}, nil
	}
	card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{
		SessionID: "s", InputPath: "/media/movie.mkv",
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2,
	})

	got, err := m.ReconstructTranscodeWithError(ctx, "s", -1, card)
	if err != nil || got == nil {
		t.Fatalf("reconstruct = %v, %v; want the session the other requests wait for", got, err)
	}
}

func TestLoadOrReconstructTranscode_JellyfinHLSRemux(t *testing.T) {
	sessions := NewSessionManager(0, 0)
	m := NewTranscodeManager()
	m.Sessions = sessions
	m.Config = func() TranscodeRuntimeConfig { return TranscodeRuntimeConfig{TranscodeDir: t.TempDir()} }
	m.startTranscode = func(_ context.Context, opts TranscodeOpts) (*TranscodeSession, error) {
		return &TranscodeSession{opts: opts, stderr: newBoundedTailBuffer(stderrTailMaxBytes)}, nil
	}
	card := NewRecipeCard(5, "p", 77, "", TranscodeOpts{
		SessionID: "s", InputPath: "/media/movie.mkv", TargetCodecVideo: "copy", TargetCodecAudio: "copy", SegmentDuration: 2,
	})
	card.IsJellyfinCompat = true
	session, runtime, status := m.LoadOrReconstructTranscode(t.Context(), sessions.GetSession, "s", 5, -1, &card)
	if status != SessionLoaded || runtime == nil || session.PlayMethod != PlayRemux {
		t.Fatalf("expected HLS runtime for remux, got status %v, runtime %v, session %+v", status, runtime, session)
	}
}
