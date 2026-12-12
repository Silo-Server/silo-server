package playback

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// A report counts as progress only when playback can explain how its position
// moved forward since the report before it.
func TestOnlyPlaybackMovingThePositionIsProgress(t *testing.T) {
	const interval = 10 * time.Second
	at := func(position float64) PositionReport { return PositionReport{Position: position, Runtime: 3600} }
	paused := func(position float64) PositionReport {
		return PositionReport{Position: position, Paused: true, Runtime: 3600}
	}
	for name, tc := range map[string]struct {
		previous, report PositionReport
		want             bool
	}{
		"played":                    {at(100), at(110), true},
		"played at double speed":    {at(100), at(120), true},
		"maximum player speed":      {at(100), at(130), true},
		"seek beyond maximum speed": {at(100), at(133), false},
		"played, then paused":       {at(100), paused(108), true},
		"same position":             {at(100), at(100), false},
		"creeping while stuck":      {at(100), at(100.5), false},
		"rewound":                   {at(100), at(50), false},
		"jumped ahead":              {at(100), at(400), false},
		"moved while paused":        {paused(100), paused(110), false},
		"resumed":                   {paused(100), at(110), false},
		"played up to the end":      {at(3590), at(3600), true},
		"went on past the end":      {at(3600), at(3610), false},
		"played, runtime unknown":   {PositionReport{Position: 100}, PositionReport{Position: 110}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var p positionProgress
			now := time.Now()
			if p.observe(tc.previous, now) {
				t.Fatal("the first report counted")
			}
			if got := p.observe(tc.report, now.Add(interval)); got != tc.want {
				t.Fatalf("progress = %v, want %v", got, tc.want)
			}
		})
	}
}

// The rate is judged over enough playing time that two reports moments apart
// cannot make a stuck player's nudge look like playback, while a client that
// reports every second still counts.
func TestPositionIsJudgedOverEnoughPlayingTime(t *testing.T) {
	counted := func(steps int, report func(step int) (at time.Duration, position float64)) int {
		var p positionProgress
		start, n := time.Now(), 0
		for step := range steps {
			at, position := report(step)
			if p.observe(PositionReport{Position: position, Runtime: 3600}, start.Add(at)) {
				n++
			}
		}
		return n
	}
	// Every other report comes 200 ms after the one before, nudged by 0.1 s.
	if n := counted(100, func(step int) (time.Duration, float64) {
		pair, nudged := step/2, step%2
		return time.Duration(pair)*10*time.Second + time.Duration(nudged)*200*time.Millisecond, 100 + float64(pair+nudged)*0.1
	}); n != 0 {
		t.Fatalf("a nudged, stuck position counted %d times", n)
	}
	if n := counted(61, func(step int) (time.Duration, float64) {
		return time.Duration(step) * time.Second, 100 + float64(step)
	}); n != 12 {
		t.Fatalf("a minute of one-second reports counted %d times, want 12", n)
	}
	// With whole-second positions, every other report repeats the one before,
	// including the one that completes each 5 seconds.
	if n := counted(121, func(step int) (time.Duration, float64) {
		return time.Duration(step) * 500 * time.Millisecond, float64(100 + (step+1)/2)
	}); n < 10 {
		t.Fatalf("a minute of reports with whole-second positions counted %d times, want at least 10", n)
	}
}

// A viewer who keeps pausing can play less than that at a time, so playing time
// adds up across pauses. The time spent paused is not part of it.
func TestShortStretchesOfPlaybackAddUp(t *testing.T) {
	for name, tc := range map[string]struct {
		advance float64
		want    int
	}{
		"played": {3, 5},
		"stuck":  {0.1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var p positionProgress
			now, position, counted := time.Now(), 100.0, 0
			observe := func(paused bool) {
				if p.observe(PositionReport{Position: position, Paused: paused, Runtime: 3600}, now) {
					counted++
				}
			}
			for range 10 {
				observe(false)
				now, position = now.Add(3*time.Second), position+tc.advance
				observe(true)
				now = now.Add(time.Minute)
			}
			if counted != tc.want {
				t.Fatalf("counted %d times, want %d", counted, tc.want)
			}
		})
	}
}

// Playing time from before a pause must not make a client that resumes and
// freezes look like it is playing: its position has not moved since.
func TestCarriedPlaybackDoesNotCountForAFrozenPosition(t *testing.T) {
	var p positionProgress
	now := time.Now()
	for _, step := range []struct {
		after    time.Duration
		position float64
		paused   bool
	}{
		{0, 100, false},
		{4500 * time.Millisecond, 104.5, true},
		{29 * time.Minute, 104.5, false},
		{10 * time.Second, 104.5, false},
		{10 * time.Second, 104.5, false},
	} {
		now = now.Add(step.after)
		if p.observe(PositionReport{Position: step.position, Paused: step.paused, Runtime: 3600}, now) {
			t.Fatalf("a report at %v, %v after the one before, counted", step.position, step.after)
		}
	}
}

// A client that downloaded the whole file keeps its stream slot and its session
// for as long as it plays, without any more media. Once its position stops, the
// usual limits run from there, however often it reports.
func TestPlayingDownloadedMediaKeepsThePlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(1, 0)
		session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
		manager.TouchPlayback(session.ID, WholeStream)
		position := 0.0
		// report runs a 10-second report and reap, as a live client and
		// the reconciler do, and reports whether the play is still held.
		report := func(advance float64) bool {
			t.Helper()
			time.Sleep(10 * time.Second) //nolint:forbidigo // synctest's fake clock
			position += advance
			if err := manager.UpdateProgress(session.ID, position, false); err != nil {
				t.Fatal(err)
			}
			manager.TouchPosition(session.ID, PositionReport{Position: position, Runtime: 7200})
			return len(manager.CleanStale()) == 0
		}
		secondStream := func() error {
			second, err := manager.StartSession(1, "other-profile", 2, PlayDirect, false)
			if err == nil {
				err = manager.StopSession(second.ID)
			}
			return err
		}

		for range 6 * 60 {
			if !report(10) {
				t.Fatalf("ended a playing client at %.0f s", position)
			}
		}
		if err := secondStream(); !errors.Is(err, ErrTooManyStreams) {
			t.Fatalf("second stream while playing = %v, want %v", err, ErrTooManyStreams)
		}

		stopped := time.Now()
		for time.Since(stopped) < NoProgressSlotGrace {
			report(0)
		}
		if err := secondStream(); err != nil {
			t.Fatalf("a stopped position still holds the stream slot: %v", err)
		}
		for report(0) {
			if time.Since(stopped) > NoProgressSessionGrace {
				t.Fatalf("a stopped position still holds the play")
			}
		}
		if held := time.Since(stopped); held < NoProgressSessionGrace-10*time.Second {
			t.Fatalf("ended %v after the position stopped", held)
		}
	})
}

// After a restart, a client that needs no more media sends only reports, so
// nothing rebuilds its session. Its playback still has to reach the shared
// clock, or the lifecycle sweep ends it.
func TestPositionOfASessionHeldNowhereIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(0, 0)
		store := &fakeSharedProgress{}
		useSharedProgress(manager, store)
		const id = "held-nowhere"
		// saves reports one position a minute later and counts the saves.
		saves := func(position float64) int {
			t.Helper()
			time.Sleep(time.Minute) //nolint:forbidigo // synctest's fake clock
			manager.TouchPosition(id, PositionReport{Position: position, Runtime: 3600})
			store.saved = nil
			manager.CleanStale()
			return len(store.saved)
		}
		if saves(600) != 0 {
			t.Fatal("the first report was saved as progress")
		}
		if saves(660) != 1 || store.saved[0][id] != 0 {
			t.Fatalf("saved %v, want the play's progress now", store.saved)
		}
		if saves(660) != 0 {
			t.Fatalf("saved %v for a position that did not move", store.saved)
		}
	})
}

// An Audiobookshelf player can also have its whole file. Its syncs count on the
// book's timeline, and only while the position moves.
func TestListeningReportsAreProgressWhileThePositionMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewSessionManager(0, 0)
		session := startPlaybackTestSession(t, manager, 1, "profile", 1, PlayDirect)
		if err := manager.SetTimelineDuration(session.ID, 36000); err != nil {
			t.Fatal(err)
		}
		moves := func(position, total float64) bool {
			t.Helper()
			before := progressClock(manager, session.ID)
			time.Sleep(15 * time.Second) //nolint:forbidigo // synctest's fake clock
			if err := manager.UpdateProgressReported(session.ID, position, total); err != nil {
				t.Fatal(err)
			}
			return progressClock(manager, session.ID).After(before)
		}
		moves(9000, 15)
		if !moves(9015, 30) {
			t.Fatal("listening did not count")
		}
		if moves(9015, 45) {
			t.Fatal("a position that did not move counted")
		}
		session.OutputProtocol = OutputProtocolHLS
		if moves(9030, 60) {
			t.Fatal("an HLS sync counted without media")
		}
	})
}
