package playback

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// TestAdmissionCountsOtherStreams: an account's live TV streams count
// toward its playback stream and transcode limits, other accounts' do not,
// and PlaybackCounts leaves them out for the live side's own admission.
func TestAdmissionCountsOtherStreams(t *testing.T) {
	m := NewSessionManager(2, 1)
	m.SetOtherStreams(func(_ context.Context, userID int) (int, int, error) {
		if userID == 7 {
			return 1, 1, nil
		}
		return 0, 0, nil
	})
	if _, err := m.StartSession(7, "p", 1, PlayDirect, false); err != nil {
		t.Fatalf("a first playback beside one live stream: %v", err)
	}
	if _, err := m.StartSession(7, "p", 2, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("a playback past the limit with a live stream: %v", err)
	}
	if _, err := m.StartSession(8, "p", 3, PlayTranscode, false); err != nil {
		t.Fatalf("another account: %v", err)
	}
	m2 := NewSessionManager(0, 1)
	m2.SetOtherStreams(func(context.Context, int) (int, int, error) { return 1, 1, nil })
	if _, err := m2.StartSession(7, "p", 1, PlayTranscode, false); !errors.Is(err, ErrTooManyTranscodes) {
		t.Fatalf("a transcode past the limit with a live transcode: %v", err)
	}
	if streams, transcodes := m.PlaybackCounts(7); streams != 1 || transcodes != 0 {
		t.Fatalf("playback counts %d, %d; want the one playback session alone", streams, transcodes)
	}
	m.SetOtherStreams(nil)
	if _, err := m.StartSession(7, "p", 2, PlayDirect, false); err != nil {
		t.Fatalf("with no live streams counted: %v", err)
	}
}

// A session admitted on either replica must be visible by the time the
// other replica counts it. Its own ID can be reconstructed on the peer,
// and a replacement must see a transcode already held by another player.
func TestAccountAdmissionAcrossReplicas(t *testing.T) {
	first, second := NewSessionManager(1, 1), NewSessionManager(1, 1)
	var account sync.Mutex
	connect := func(local, peer *SessionManager) {
		local.SetAcquireAccount(func(_ context.Context, userID int, except string) (int, int, func(), error) {
			account.Lock()
			var streams, transcodes int
			for _, held := range peer.PlaybackReservations(userID, except) {
				if held.Stream {
					streams++
				}
				if held.Transcode {
					transcodes++
				}
			}
			return streams, transcodes, account.Unlock, nil
		})
	}
	connect(first, second)
	connect(second, first)
	type outcome struct {
		manager *SessionManager
		session *Session
		err     error
	}
	results := make(chan outcome, 2)
	for _, m := range []*SessionManager{first, second} {
		go func() {
			session, err := m.StartSession(7, "p", 1, PlayDirect, false)
			results <- outcome{m, session, err}
		}()
	}
	won, lost := <-results, <-results
	if won.err != nil {
		won, lost = lost, won
	}
	if won.err != nil || !errors.Is(lost.err, ErrTooManyStreams) {
		t.Fatalf("two starts for one slot: %v, %v", won.err, lost.err)
	}
	lost.manager.SetAdmissionDecider(func(_ context.Context, req AdmissionRequest) (AdmissionDecision, error) {
		return AdmissionDecision{Allowed: req.CurrentActiveStreams < req.Limits.MaxStreams, ReasonCode: AdmissionReasonMaxStreamsExceeded}, nil
	})
	if _, err := lost.manager.StartSession(7, "p", 2, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("playback policy missed a peer's active slot: %v", err)
	}
	// A switch takes over the slot of the session it replaces, wherever that plays.
	switched, err := lost.manager.StartSessionWithFilesContext(WithReplacedSession(t.Context(), won.session.ID), 7, "p", 2, 2, PlayDirect, false)
	if err != nil {
		t.Fatalf("replacing the peer's session: %v", err)
	}
	if err := lost.manager.StopSession(switched.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := lost.manager.RegisterReconstructedWithLimits(t.Context(), &Session{ID: "other", UserID: 7, PlayMethod: PlayDirect}); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("a different session reconstructed past the cap: %v", err)
	}
	if _, err := lost.manager.RegisterReconstructedWithLimits(t.Context(), &Session{ID: won.session.ID, UserID: 7, PlayMethod: PlayDirect}); err != nil {
		t.Fatalf("reconstructing the same stream: %v", err)
	}
	if err := lost.manager.CheckReplacementAllowed(t.Context(), won.session.ID, PlayTranscode, false); err != nil {
		t.Fatalf("replacement counted its own slot twice: %v", err)
	}
	won.manager.SetLimitProvider(func(context.Context, int) (SessionLimits, error) {
		return SessionLimits{MaxTranscodes: 1}, nil
	})
	if _, err := won.manager.StartSession(7, "p", 2, PlayTranscode, false); !errors.Is(err, ErrTooManyTranscodes) {
		t.Fatalf("a new transcode ignored the peer's reservation: %v", err)
	}
}

// A replica that cannot be asked, crashed or cut off, stops nobody's library
// playback: a start, a rebuild and a replan of a limited account are decided
// on this server's own count, whose limit still holds.
func TestPlaybackGoesOnWhenPeersCannotBeCounted(t *testing.T) {
	sessions := NewSessionManager(2, 1)
	sessions.SetAcquireAccount(func(context.Context, int, string) (int, int, func(), error) {
		return 0, 0, nil, errors.New("a registered server does not answer")
	})
	rebuilder := NewTranscodeManager()
	rebuilder.Sessions = sessions
	card := NewDirectRecipeCard("lost", 7, "p", 1)
	if _, status := rebuilder.LoadOrReconstructSession(t.Context(), sessions.GetSession, "lost", 7, &card); status != SessionLoaded {
		t.Fatalf("rebuilding a session of a server that is gone: status %v", status)
	}
	started, err := sessions.StartSession(7, "p", 2, PlayDirect, false)
	if err != nil {
		t.Fatalf("a start within the limit: %v", err)
	}
	if err := sessions.CheckReplacementAllowed(t.Context(), started.ID, PlayTranscode, false); err != nil {
		t.Fatalf("a replan within the limit: %v", err)
	}
	if _, err := sessions.StartSession(7, "p", 3, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("a start past this server's own count: %v", err)
	}
}
