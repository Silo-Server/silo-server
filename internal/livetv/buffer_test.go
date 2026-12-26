package livetv_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// packaged is a playlist as the packager writes it: count segments of target
// seconds, of a channel that needs hold seconds to last its gaps (0 for an even
// one). It says no more than it holds.
func packaged(target, count, hold int) livetv.Playlist {
	start := min(hold, target*count)
	if start < 3*target {
		start = 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n", target)
	if start > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%d.0\n", start)
	}
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:1\n")
	for n := range count {
		fmt.Fprintf(&b, "#EXTINF:%d.000,\nseg_%06d.ts\n", target, n+1)
	}
	return livetv.Playlist{Body: []byte(b.String()), StartOffset: time.Duration(start) * time.Second, Hold: time.Duration(hold) * time.Second}
}

// Where a session's player starts, by what the packager measured, what an
// administrator fixed and what the viewer adds. Every number is one a player
// reads from the playlist, and one tag alone says it.
func TestAPlaylistStartsWhereItsSessionWants(t *testing.T) {
	const s = time.Second
	for _, c := range []struct {
		name                string
		target, count, hold int
		delay               livetv.StartDelay
		window              time.Duration
		want                time.Duration
	}{
		{"nothing wanted, even", 2, 60, 0, livetv.StartDelay{}, 300 * s, 0},
		{"nothing wanted, uneven", 2, 60, 14, livetv.StartDelay{}, 300 * s, 14 * s},
		{"extra on an even channel", 2, 60, 0, livetv.StartDelay{Extra: 5 * s}, 300 * s, 11 * s},
		{"extra on an uneven channel", 2, 60, 14, livetv.StartDelay{Extra: 10 * s}, 300 * s, 24 * s},
		{"extra while the playlist is short", 2, 4, 0, livetv.StartDelay{Extra: 10 * s}, 300 * s, 8 * s},
		{"extra while an uneven channel's playlist is short", 2, 3, 14, livetv.StartDelay{Extra: 5 * s}, 300 * s, 6 * s},
		{"extra while there is hardly any", 2, 2, 14, livetv.StartDelay{Extra: 5 * s}, 300 * s, 0},
		// It lists twice the hold, more than the window of 30 seconds.
		{"extra with a short window and a long gap", 2, 24, 24, livetv.StartDelay{Extra: 5 * s}, 30 * s, 28 * s},
		{"extra on long segments", 6, 30, 0, livetv.StartDelay{Extra: 5 * s}, 300 * s, 23 * s},
		{"fixed above the measured", 2, 60, 14, livetv.StartDelay{Fixed: 20 * s}, 300 * s, 20 * s},
		{"fixed below the measured", 2, 60, 14, livetv.StartDelay{Fixed: 8 * s}, 300 * s, 8 * s},
		{"fixed at the least", 2, 60, 14, livetv.StartDelay{Fixed: 6 * s}, 300 * s, 6 * s},
		{"fixed and extra", 2, 60, 0, livetv.StartDelay{Fixed: 10 * s, Extra: 5 * s}, 300 * s, 15 * s},
		{"no rewind, even", 2, 12, 0, livetv.StartDelay{Extra: 10 * s}, 0, 16 * s},
		// The next burst takes 10 seconds off the end of the newest 24.
		{"no rewind, uneven", 2, 12, 14, livetv.StartDelay{Extra: 10 * s}, 0, 14 * s},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := packaged(c.target, c.count, c.hold).Delayed(c.delay, c.window)
			if got.StartOffset != c.want {
				t.Errorf("starts %v from live, want %v", got.StartOffset, c.want)
			}
			tag := fmt.Appendf(nil, "#EXT-X-START:TIME-OFFSET=-%.1f\n", c.want.Seconds())
			if n := bytes.Count(got.Body, []byte("#EXT-X-START:")); c.want == 0 && n != 0 || c.want > 0 && (n != 1 || !bytes.Contains(got.Body, tag)) {
				t.Errorf("want %v in\n%s", c.want, got.Body)
			}
			if segments := bytes.Count(got.Body, []byte("#EXTINF:")); segments != c.count {
				t.Errorf("%d segments, want %d", segments, c.count)
			}
		})
	}
}

// A player has in hand how long ago the media it begins with came. So a channel
// that runs, or opened with a burst, is ready at once, and another a second
// later for each second it lacks.
func TestAChannelHoldsABufferAsItsMediaAges(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	extra := livetv.StartDelay{Extra: 5 * time.Second}
	for _, c := range []struct {
		name  string
		hold  int
		delay livetv.StartDelay
		came  time.Duration
		want  bool
	}{
		{"nothing wanted", 0, livetv.StartDelay{}, 0, true},
		{"just ready", 0, extra, 4 * time.Second, false},
		{"almost", 0, extra, 8900 * time.Millisecond, false},
		{"filled", 0, extra, 9 * time.Second, true},
		{"on for minutes", 0, extra, 5 * time.Minute, true},
		// It needs thirteen seconds by itself, though it lists only eight.
		{"an uneven channel that just got ready", 13, extra, 10 * time.Second, false},
		{"an uneven channel, filled", 13, extra, 16 * time.Second, true},
	} {
		p := packaged(2, 4, c.hold)
		p.WindowStart = now.Add(-c.came)
		if got := p.Holds(c.delay, 300*time.Second, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A start waits five seconds longer than it has to, whoever does the waiting.
func TestTheWaitForABufferIsOneWait(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		came time.Duration
		want time.Duration
	}{
		{"ready with its first two segments", 4 * time.Second, 5 * time.Second},
		{"the packager waited three seconds", 7 * time.Second, 2 * time.Second},
		{"the packager waited longer", 12 * time.Second, 0},
	} {
		p := packaged(2, 2, 13)
		p.WindowStart = now.Add(-c.came)
		if got := p.FillTime(livetv.MaxFill, now); got != c.want {
			t.Errorf("%s: %v more, want %v", c.name, got, c.want)
		}
	}
}

// A transcode worker from before Hold says only where its playlist starts. A
// viewer who asks for more is not given less for it.
func TestExtraOnAnOlderWorkersPlaylist(t *testing.T) {
	p := packaged(2, 60, 24)
	p.Hold = 0
	if got := p.Delayed(livetv.StartDelay{Extra: 5 * time.Second}, 300*time.Second).StartOffset; got != 29*time.Second {
		t.Errorf("starts %v from live, want 29s", got)
	}
}
