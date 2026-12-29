package livehistory

import (
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A session whose source began sending a repeating clip ended because the
// channel failed. A start an administrator stopped while it waited did
// not fail: nothing went wrong with the channel.
func TestARepeatingClipIsAFailureAndAStoppedStartIsNot(t *testing.T) {
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		reason  livetv.EndReason
		refusal livetv.Refusal
		want    string
	}{
		{"a repeating clip", livetv.EndRepeatingClip, "", OutcomeFailed},
		{"a start an administrator stopped", livetv.EndRefused, livetv.RefusedStopped, OutcomeWatched},
		{"a start the source refused", livetv.EndRefused, livetv.RefusedUnavailable, OutcomeFailed},
		{"a server that stopped its viewers", livetv.EndServerStopped, "", OutcomeFailed},
		{"a player that picked another channel", livetv.EndReplaced, "", OutcomeWatched},
	} {
		row := RowOf(livetv.Session{ID: "s1", ChannelID: "c1", CreatedAt: start, EndedAt: start.Add(time.Minute),
			State: livetv.SessionEnded, EndReason: c.reason, Refusal: c.refusal})
		if row.Outcome != c.want {
			t.Errorf("%s: outcome %q, want %q", c.name, row.Outcome, c.want)
		}
	}
}

// Watching begins when the channel is ready: the wait for it to open is not
// counted, and a start its viewer left before that was not watched at all.
func TestWatchedTimeBeginsWhenTheChannelIsReady(t *testing.T) {
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	session := livetv.Session{ID: "s1", ChannelID: "c1", CreatedAt: start, EndedAt: start.Add(20 * time.Second),
		State: livetv.SessionEnded, EndReason: livetv.EndStopped,
		Watch: livetv.WatchLog{Programs: []livetv.ProgramSpan{{ProgramID: "p1", From: start}}}}
	for _, c := range []struct {
		ready time.Time
		seen  bool
		want  float64
	}{
		{ready: time.Time{}, want: 0},
		{ready: start.Add(5 * time.Second), seen: true, want: 15},
		// Its viewer had gone back to the channel before.
		{ready: start.Add(5 * time.Second), want: 0},
	} {
		session.ReadyAt, session.Seen = c.ready, c.seen
		row := RowOf(session)
		if row.WatchedSeconds != c.want || len(row.Programs) != 1 || row.Programs[0].Seconds != c.want || !row.StartedAt.Equal(start) {
			t.Errorf("ready at %v, seen %t: watched %v s, programs %+v, started %v; want %v s", c.ready, c.seen, row.WatchedSeconds, row.Programs, row.StartedAt, c.want)
		}
	}
}
