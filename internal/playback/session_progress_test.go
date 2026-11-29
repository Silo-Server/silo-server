package playback

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// stallPlaybackTestSession makes a session look as if it last made playback
// progress age ago, past its startup window, without touching its contact.
func stallPlaybackTestSession(manager *SessionManager, sessionID string, age time.Duration) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	session := manager.sessions[sessionID]
	session.LastPlaybackAt = time.Now().Add(-age)
	session.PlanCommittedAt = session.LastPlaybackAt
}

// A session whose client keeps reporting the same position stops holding its
// user's stream slot after NoProgressSlotGrace but stays registered, and holds
// it again once it makes progress (#666). A Jellyfin session under the shared
// expiry claimer, paused and quiet, does the same (#5497). The transcode count
// and a session with a media response in flight are unchanged.
func TestSessionWithoutPlaybackProgressReleasesStreamSlot(t *testing.T) {
	for _, compat := range []bool{false, true} {
		t.Run(fmt.Sprint("compat=", compat), func(t *testing.T) {
			manager := NewSessionManager(1, 0)
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			paused := compat
			if compat {
				session.IsJellyfinCompat = true
				manager.SetCompatExpiryClaimer(func(context.Context, []SessionExpiryCandidate) (map[string]bool, error) {
					t.Fatal("claimed a session that still reports")
					return nil, nil
				})
			}
			blocked := func() bool {
				t.Helper()
				second, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
				if err == nil {
					_ = manager.StopSession(second.ID)
					return false
				}
				if !errors.Is(err, ErrTooManyStreams) {
					t.Fatalf("second stream: %v", err)
				}
				return true
			}
			report := func(position float64) {
				t.Helper()
				if err := manager.UpdateProgress(session.ID, position, paused); err != nil {
					t.Fatal(err)
				}
			}

			report(42)
			stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
			report(42)
			manager.CleanStale()
			if _, err := manager.GetSession(session.ID); err != nil {
				t.Fatalf("stalled session was removed: %v", err)
			}
			if blocked() {
				t.Fatal("a session reporting the same position still holds the stream slot")
			}
			if got := manager.TranscodeCount(1); got != 1 {
				t.Fatalf("TranscodeCount = %d, want 1: the stream slot rule must not change the transcode count", got)
			}

			report(43)
			if !blocked() {
				t.Fatal("a new position did not take the stream slot back")
			}

			stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
			if err := manager.BeginTransport(session.ID); err != nil {
				t.Fatal(err)
			}
			stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
			if !blocked() {
				t.Fatal("a session with a media response in flight released its stream slot")
			}
			if err := manager.EndTransport(session.ID); err != nil {
				t.Fatal(err)
			}
			if !blocked() {
				t.Fatal("served media did not take the stream slot back")
			}
		})
	}
}

// The reaper ends a session that has gone NoProgressSessionGrace without
// playback progress however often its client reports; a Jellyfin one is
// offered to the shared expiry claim. A Jellyfin session is ended paused or
// not, while a paused native one is left to the paused grace and the native
// paused timeout. A session whose position moves, one with a media response in
// flight and one inside its startup window are kept. A Jellyfin session offered
// for stalled progress asks the claim to judge the play's progress stamp
// against NoProgressSessionGrace; one whose contact stopped keeps the contact
// comparison.
func TestSessionWithoutPlaybackProgressExpires(t *testing.T) {
	for _, compat := range []bool{false, true} {
		t.Run(fmt.Sprint("compat=", compat), func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			startPaused := func(position, newPosition float64, paused bool) *Session {
				t.Helper()
				session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
				session.IsJellyfinCompat = compat
				if err := manager.UpdateProgress(session.ID, position, paused); err != nil {
					t.Fatal(err)
				}
				stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
				if err := manager.UpdateProgress(session.ID, newPosition, paused); err != nil {
					t.Fatal(err)
				}
				return session
			}
			start := func(position, newPosition float64) *Session {
				t.Helper()
				return startPaused(position, newPosition, false)
			}
			stuck := start(42, 42)
			pausedStuck := startPaused(42, 42, true)
			advancing := start(42, 43)
			inFlight := start(42, 42)
			if err := manager.BeginTransport(inFlight.ID); err != nil {
				t.Fatal(err)
			}
			stallPlaybackTestSession(manager, inFlight.ID, NoProgressSessionGrace+time.Minute)
			replanned := start(42, 42)
			manager.mu.Lock()
			replanned.PlanCommittedAt = time.Now()
			manager.mu.Unlock()
			quiet := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			quiet.IsJellyfinCompat = compat
			manager.mu.Lock()
			silent := time.Now().Add(-2 * DefaultActiveSessionGrace)
			quiet.LastActivityAt, quiet.UpdatedAt, quiet.LastPlaybackAt, quiet.PlanCommittedAt = silent, silent, silent, silent
			manager.mu.Unlock()

			offered := map[string]SessionExpiryCandidate{}
			if compat {
				manager.SetCompatExpiryClaimer(func(_ context.Context, candidates []SessionExpiryCandidate) (map[string]bool, error) {
					claimed := map[string]bool{}
					for _, candidate := range candidates {
						offered[candidate.ID] = candidate
						claimed[candidate.ID] = true
					}
					return claimed, nil
				})
			}

			want := map[string]bool{stuck.ID: true, quiet.ID: true}
			kept := []*Session{advancing, inFlight, replanned}
			if compat {
				want[pausedStuck.ID] = true
			} else {
				kept = append(kept, pausedStuck)
			}
			before := time.Now()
			expired := manager.CleanStale()
			after := time.Now()
			got := map[string]bool{}
			for _, s := range expired {
				got[s.ID] = true
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("expired %d sessions, want %d (every stuck or quiet session but a paused native one)", len(got), len(want))
			}
			for _, kept := range kept {
				if _, err := manager.GetSession(kept.ID); err != nil {
					t.Fatalf("session removed: %v", err)
				}
			}
			if !compat {
				return
			}
			if len(offered) != len(want) {
				t.Fatalf("offered %d sessions to the shared claim, want %d", len(offered), len(want))
			}
			for id := range want {
				candidate, grace := offered[id], NoProgressSessionGrace
				if id == quiet.ID {
					grace = DefaultActiveSessionGrace
				}
				if candidate.ByProgress != (id != quiet.ID) || candidate.InactiveBefore.Before(before.Add(-grace)) || candidate.InactiveBefore.After(after.Add(-grace)) {
					t.Fatalf("candidate by progress=%v inactive before %v, want by progress=%v and %v before the sweep",
						candidate.ByProgress, candidate.InactiveBefore, id != quiet.ID, grace)
				}
			}
		})
	}
}

// A committed replan opens a startup window without moving the progress clock:
// the new plan serves no media until the client fetches it. A session released
// for stalled progress takes its stream slot back for that window, so a second
// stream cannot be admitted between the replan and the plan's first media.
func TestReplannedStalledSessionHoldsItsStreamSlot(t *testing.T) {
	manager := NewSessionManager(1, 0)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
	second, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
	if err != nil {
		t.Fatalf("a stalled session still holds the stream slot: %v", err)
	}
	if err := manager.StopSession(second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ApplyReplacement(session.ID, SessionReplacement{EffectiveMediaFileID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("second stream after the replan: %v, want %v", err, ErrTooManyStreams)
	}
}

// Going from paused to playing restarts the progress clock even at an unchanged
// position: a pause ages the clock, and without the restart the sweep right
// after a resume would count the whole pause as a stall and end the session. A
// position repeated while playing still does not move the clock.
func TestResumeRestartsTheProgressClock(t *testing.T) {
	const position = 42.0
	for name, resume := range map[string]func(*SessionManager, string) error{
		"progress report": func(m *SessionManager, id string) error {
			return m.UpdateProgressSample(id, ProgressSampleV3{Sequence: 3, Position: position})
		},
		"listening report": func(m *SessionManager, id string) error {
			return m.UpdateProgressReported(id, position, 600)
		},
		"confirmed remote resume": func(m *SessionManager, id string) error {
			_, err := m.SetPaused(id, false, 2, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			pausedReport := func(sequence int64) {
				t.Helper()
				if err := manager.UpdateProgressSample(session.ID, ProgressSampleV3{Sequence: sequence, Position: position, IsPaused: true}); err != nil {
					t.Fatal(err)
				}
			}
			pausedReport(1)
			stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
			pausedReport(2)
			stalled := progressClock(manager, session.ID)
			if err := resume(manager, session.ID); err != nil {
				t.Fatal(err)
			}
			if !progressClock(manager, session.ID).After(stalled) {
				t.Fatal("the resume did not restart the progress clock")
			}
			if expired := manager.CleanStale(); len(expired) != 0 {
				t.Fatal("the sweep after the resume ended the session")
			}

			stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
			if err := manager.UpdateProgress(session.ID, position, false); err != nil {
				t.Fatal(err)
			}
			if expired := manager.CleanStale(); len(expired) != 1 {
				t.Fatalf("expired %d sessions, want the one repeating its position while playing", len(expired))
			}
		})
	}
}

// Media a node delivers for a remote-transport session is playback progress: a
// Cast receiver keeps playing after its sender phone stops reporting.
func TestNodeDeliveryIsPlaybackProgress(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startAbandonedRemoteSession(t, manager)
	stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
	delivered := time.Now().Add(-10 * time.Second)
	manager.SetDeliveryActivityReader(func(_ context.Context, sessions []Session) (map[string]time.Time, error) {
		return map[string]time.Time{sessions[0].ID: delivered}, nil
	})

	if expired := manager.CleanStale(); len(expired) != 0 {
		t.Fatalf("reaped %d sessions whose node is still delivering media", len(expired))
	}
	got, err := manager.GetSession(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.LastPlaybackAt.Equal(delivered) {
		t.Fatalf("last playback = %v, want the delivery time %v", got.LastPlaybackAt, delivered)
	}
}

// progressClock reads a session's progress clock under the manager lock.
func progressClock(manager *SessionManager, sessionID string) time.Time {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return manager.sessions[sessionID].LastPlaybackAt
}

// A reported position moves the progress clock only when it differs from the
// session's: a client repeating its position is contact, not playback.
func TestReportedPositionMovesTheClockOnlyWhenItMoves(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
	if err := manager.UpdateProgressReported(session.ID, 42, 600); err != nil {
		t.Fatal(err)
	}
	stallPlaybackTestSession(manager, session.ID, time.Hour)
	stalled := progressClock(manager, session.ID)
	if err := manager.UpdateProgressReported(session.ID, 42, 600); err != nil {
		t.Fatal(err)
	}
	if !progressClock(manager, session.ID).Equal(stalled) {
		t.Fatal("a repeated position moved the progress clock")
	}
	if err := manager.UpdateProgressReported(session.ID, 43, 600); err != nil {
		t.Fatal(err)
	}
	if !progressClock(manager, session.ID).After(stalled) {
		t.Fatal("a new position did not move the progress clock")
	}
}

// A segment counts as progress only when it is not among the last few distinct
// segments counted: sequential playback and a seek move the clock, a player
// re-fetching the same two segments stops moving it after the first pass, and
// media without an index (an init segment) always moves it.
func TestSegmentRefetchIsNotProgress(t *testing.T) {
	manager := NewSessionManager(0, 0)
	session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
	moves := func(segment int) bool {
		t.Helper()
		stallPlaybackTestSession(manager, session.ID, time.Hour)
		stalled := progressClock(manager, session.ID)
		if _, err := manager.TouchPlayback(session.ID, segment); err != nil {
			t.Fatal(err)
		}
		return progressClock(manager, session.ID).After(stalled)
	}
	for segment := range 6 {
		if !moves(segment) {
			t.Fatalf("sequential segment %d did not move the clock", segment)
		}
	}
	for _, segment := range []int{4, 5, 4, 5} {
		if moves(segment) {
			t.Fatalf("re-fetched segment %d moved the clock", segment)
		}
	}
	if !moves(1) {
		t.Fatal("a seek back did not move the clock")
	}
	for range 2 {
		if !moves(-1) {
			t.Fatal("media without an index did not move the clock")
		}
	}
}

// A Jellyfin session whose media a proxy node sends straight to the client is
// not judged by the progress clock: this server sees none of its media, so it
// keeps its stream slot and is not ended while its client keeps contact. A
// session rebuilt from its recipe, which carries no node URL, is the same.
func TestProxyEgressedJellyfinSessionKeepsContactRules(t *testing.T) {
	for _, rebuilt := range []bool{false, true} {
		t.Run(fmt.Sprint("rebuilt=", rebuilt), func(t *testing.T) {
			manager := NewSessionManager(1, 0)
			var session *Session
			if rebuilt {
				card := NewDirectRecipeCard("11111111-1111-4111-8111-111111111111", 1, "profile", 1)
				card.IsJellyfinCompat = true
				card.RoutingEgress, card.RoutingEgressNodeID = "proxy", 1
				var err error
				session, err = (&TranscodeManager{Sessions: manager}).ReconstructSessionWithError(context.Background(), card.SessionID, 1, card)
				if err != nil || session == nil {
					t.Fatalf("rebuild = %v, %v", session, err)
				}
			} else {
				session = startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
				session.IsJellyfinCompat = true
				if err := manager.SetNodeRoutingAssignment(session.ID, NodeRoutingAssignment{Egress: "proxy", EgressNodeID: 1, EgressNodeURL: "http://proxy.invalid"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.UpdateProgress(session.ID, 0, false); err != nil {
				t.Fatal(err)
			}
			stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
			if err := manager.UpdateProgress(session.ID, 0, false); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
				t.Fatalf("second stream: %v, want %v: the proxy-egressed play lost its stream slot", err, ErrTooManyStreams)
			}
			if expired := manager.CleanStale(); len(expired) != 0 {
				t.Fatalf("reaped %d sessions, want the proxy-egressed play kept", len(expired))
			}
		})
	}
}
