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

// openResponse opens a media response for a session that sends nothing.
func openResponse(t *testing.T, manager *SessionManager, sessionID string) {
	t.Helper()
	if err := manager.BeginTransport(sessionID); err != nil {
		t.Fatal(err)
	}
}

// Without playback moving its position (TouchPosition), only media sent to the
// client moves a play's clock. None of these do, however much they look like
// playing.
func TestOnlyMediaMovesTheProgressClock(t *testing.T) {
	position := 60.0
	for name, act := range map[string]func(*SessionManager, string) error{
		"new position":       func(m *SessionManager, id string) error { return m.UpdateProgress(id, 43, true) },
		"resume":             func(m *SessionManager, id string) error { return m.UpdateProgress(id, 42, false) },
		"listening report":   func(m *SessionManager, id string) error { return m.UpdateProgressReported(id, 44, 600) },
		"heartbeat":          func(m *SessionManager, id string) error { return m.TouchActivity(id) },
		"response, no bytes": func(m *SessionManager, id string) error { return errors.Join(m.BeginTransport(id), m.EndTransport(id)) },
		"sequenced report": func(m *SessionManager, id string) error {
			return m.UpdateProgressSample(id, ProgressSampleV3{Sequence: 1, Position: 45})
		},
		"confirmed resume": func(m *SessionManager, id string) error {
			_, err := m.SetPaused(id, false, 2, &ProgressSampleV3{Sequence: 2, Position: 46})
			return err
		},
		"replan": func(m *SessionManager, id string) error {
			_, err := m.ApplyReplacement(id, SessionReplacement{EffectiveMediaFileID: 1, PositionSeconds: &position})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			if err := manager.UpdateProgress(session.ID, 42, true); err != nil {
				t.Fatal(err)
			}
			stallPlaybackTestSession(manager, session.ID, time.Hour)
			stalled := progressClock(manager, session.ID)
			if err := act(manager, session.ID); err != nil {
				t.Fatal(err)
			}
			if !progressClock(manager, session.ID).Equal(stalled) {
				t.Fatal("moved the clock without any media")
			}
			if _, err := manager.TouchPlayback(session.ID, WholeStream); err != nil {
				t.Fatal(err)
			}
			if !progressClock(manager, session.ID).After(stalled) {
				t.Fatal("media did not move the clock")
			}
		})
	}
}

// After NoProgressSlotGrace without media a play stops holding its stream slot,
// native or Jellyfin, paused or not, and even with a response open, a new
// position reported and a replan just committed. It stays registered, keeps its
// transcode slot, and holds its stream slot again once media is sent.
func TestPlayWithoutMediaReleasesItsStreamSlot(t *testing.T) {
	for _, compat := range []bool{false, true} {
		for _, paused := range []bool{false, true} {
			t.Run(fmt.Sprintf("compat=%v paused=%v", compat, paused), func(t *testing.T) {
				manager := NewSessionManager(1, 0)
				session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
				session.IsJellyfinCompat = compat
				if compat {
					manager.SetCompatExpiryClaimer(func(context.Context, []SessionExpiryCandidate) (map[string]bool, error) {
						t.Error("offered a play that is not due to end")
						return nil, nil
					})
				}
				stallPlaybackTestSession(manager, session.ID, NoProgressSlotGrace+time.Minute)
				openResponse(t, manager, session.ID)
				if _, err := manager.ApplyReplacement(session.ID, SessionReplacement{EffectiveMediaFileID: 1}); err != nil {
					t.Fatal(err)
				}
				if err := manager.UpdateProgress(session.ID, 43, paused); err != nil {
					t.Fatal(err)
				}
				if expired := manager.CleanStale(); len(expired) != 0 {
					t.Fatal("the play was ended, not only released")
				}
				if got := manager.TranscodeCount(1); got != 1 {
					t.Fatalf("TranscodeCount = %d, want 1", got)
				}
				second, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
				if err != nil {
					t.Fatalf("the play still holds its stream slot: %v", err)
				}
				if err := manager.StopSession(second.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := manager.TouchPlayback(session.ID, WholeStream); err != nil {
					t.Fatal(err)
				}
				if _, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false); !errors.Is(err, ErrTooManyStreams) {
					t.Fatalf("second stream after media: %v, want %v", err, ErrTooManyStreams)
				}
			})
		}
	}
}

// After NoProgressSessionGrace without media a play ends on the same terms. A
// Jellyfin one is offered to the shared claim, judged by progress; one whose
// contact stopped is judged by contact. A play with recent media is kept.
func TestPlayWithoutMediaEnds(t *testing.T) {
	for _, compat := range []bool{false, true} {
		t.Run(fmt.Sprint("compat=", compat), func(t *testing.T) {
			manager := NewSessionManager(0, 0)
			start := func(position float64, paused bool) *Session {
				t.Helper()
				session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
				session.IsJellyfinCompat = compat
				stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
				if err := manager.UpdateProgress(session.ID, position, paused); err != nil {
					t.Fatal(err)
				}
				return session
			}
			open, replanned := start(43, false), start(43, false)
			openResponse(t, manager, open.ID)
			stopped, _ := manager.WatchTransportStop(open.ID)
			if err := manager.MarkPlanCommitted(replanned.ID); err != nil {
				t.Fatal(err)
			}
			quiet := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayTranscode)
			quiet.IsJellyfinCompat = compat
			stallPlaybackTestSession(manager, quiet.ID, 2*DefaultActiveSessionGrace)
			manager.mu.Lock()
			quiet.LastActivityAt = time.Now().Add(-2 * DefaultActiveSessionGrace)
			manager.mu.Unlock()
			byProgress := map[string]bool{
				start(42, false).ID: true, start(43, false).ID: true, start(43, true).ID: true,
				open.ID: true, replanned.ID: true, quiet.ID: false,
			}
			watched := start(42, true)
			if _, err := manager.TouchPlayback(watched.ID, WholeStream); err != nil {
				t.Fatal(err)
			}
			if compat {
				manager.SetCompatExpiryClaimer(func(_ context.Context, candidates []SessionExpiryCandidate) (map[string]bool, error) {
					claimed := map[string]bool{}
					for _, c := range candidates {
						claimed[c.ID] = true
						if want, ok := byProgress[c.ID]; !ok || c.ByProgress != want {
							t.Errorf("offered %s by progress=%v, want offered=%v by progress=%v", c.ID, c.ByProgress, ok, want)
						}
					}
					return claimed, nil
				})
			}
			expired := manager.CleanStale()
			if len(expired) != len(byProgress) {
				t.Errorf("ended %d plays, want %d", len(expired), len(byProgress))
			}
			for _, s := range expired {
				if want, ok := byProgress[s.ID]; !ok || s.ExpiredStalled != want {
					t.Errorf("ended %s stalled=%v, want ended=%v stalled=%v", s.ID, s.ExpiredStalled, ok, want)
				}
			}
			select {
			case <-stopped:
			default:
				t.Error("the open response was not stopped")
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
	manager.SetDeliveryActivityReader(func(_ context.Context, sessions []Session) (map[string]NodeDelivery, error) {
		return map[string]NodeDelivery{sessions[0].ID: {Contact: delivered, Media: delivered}}, nil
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

// A segment counts as progress only when it is not among the last few distinct
// segments counted: sequential playback and a seek move the clock, a player
// re-fetching the same two segments stops moving it after the first pass, and a
// direct or progressive response always moves it.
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
		if !moves(WholeStream) {
			t.Fatal("a direct response did not move the clock")
		}
	}
}

// A proxy node can send a Jellyfin play's media straight to the client, so this
// server learns of it only from the node's records. The play follows the same
// rules as any other: media keeps its slot and the play, without media it loses
// both, and records that cannot be read do not end it.
func TestNodeMediaCountsForJellyfinPlays(t *testing.T) {
	for name, tc := range map[string]struct {
		media              time.Duration // age of the node's last media; zero is none
		err                error
		slotHeld, survives bool
	}{
		"media":    {media: 10 * time.Second, slotHeld: true, survives: true},
		"no media": {},
		"unread":   {err: errors.New("unavailable"), survives: true},
	} {
		t.Run(name, func(t *testing.T) {
			manager := NewSessionManager(1, 0)
			manager.SetDeliveryActivityReader(func(_ context.Context, sessions []Session) (map[string]NodeDelivery, error) {
				deliveries := make(map[string]NodeDelivery)
				for _, s := range sessions {
					if tc.media > 0 {
						at := time.Now().Add(-tc.media)
						deliveries[s.ID] = NodeDelivery{Contact: at, Media: at}
					}
				}
				return deliveries, tc.err
			})
			session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
			session.IsJellyfinCompat = true
			stallPlaybackTestSession(manager, session.ID, NoProgressSessionGrace+time.Minute)
			if err := manager.TouchActivity(session.ID); err != nil {
				t.Fatal(err)
			}
			if got := len(manager.CleanStale()) == 0; got != tc.survives {
				t.Fatalf("play kept = %v, want %v", got, tc.survives)
			}
			_, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
			if got := errors.Is(err, ErrTooManyStreams); got != tc.slotHeld {
				t.Fatalf("second stream: %v; want slot held = %v", err, tc.slotHeld)
			}
		})
	}
}
