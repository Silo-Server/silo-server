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
