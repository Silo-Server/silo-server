package livetv

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The packager starts every viewer of a channel at one distance from live, by
// how evenly the channel arrives. An administrator can fix another distance for
// a channel, and a viewer can ask for more on top (the tv.live_buffer_seconds
// setting). The channel is packaged once for all of them, so neither is the
// packager's: they are put on the playlist a session is given, and a start
// waits a little for the channel to hold them.

const (
	// MaxBuffer is the most a viewer can add.
	MaxBuffer = 10 * time.Second
	// MaxFill is the most a start waits for a channel to hold more than it
	// began with. Longer, and people leave.
	MaxFill = 5 * time.Second
)

// StartDelay is what a session wants of its start position.
type StartDelay struct {
	// Fixed is the administrator's distance from live for the channel, in place
	// of the packager's own; 0 for none.
	Fixed time.Duration
	// Extra is what the viewer adds.
	Extra time.Duration
}

const targetTag, durationTag = "#EXT-X-TARGETDURATION:", "#EXTINF:"

// Playlist is the media playlist of an epoch as this session is given it: in
// its window, with its own start position. One given in parts is held until it
// has what at asks for.
func (s Session) Playlist(ctx context.Context, r Rendition, epoch int64, at Await) (Playlist, error) {
	playlist, err := s.listing(ctx, r, epoch, at)
	if err != nil {
		return Playlist{}, err
	}
	return playlist.Delayed(s.Delay, s.Timeshift), nil
}

// Listing is a playlist that lists what the session's does. Where the player starts is not
// put in, so that each segment that is asked for can be looked up in one the rendition keeps.
func (s Session) Listing(ctx context.Context, r Rendition, epoch int64) (Playlist, error) {
	return s.listing(ctx, r, epoch, Await{})
}

// listing is a playlist without the session's start position. A player that takes parts has
// its own also where there are none: what others are told is not settled by it.
func (s Session) listing(ctx context.Context, r Rendition, epoch int64, at Await) (Playlist, error) {
	if quick, ok := r.(QuickRendition); ok && s.Quick {
		return quick.QuickPlaylist(ctx, epoch, s.Timeshift, at)
	}
	return r.Playlist(ctx, epoch, s.Timeshift)
}

// Delayed is the playlist with the start position a session with this window
// wants: that, or all the playlist holds while it holds less.
func (p Playlist) Delayed(delay StartDelay, window time.Duration) Playlist {
	target := p.target()
	if delay == (StartDelay{}) || target <= 0 {
		return p
	}
	start := p.startWith(target, delay, window)
	from := min(start, p.held(start)).Truncate(time.Second)
	// A start position is three target durations at least, as the packager's.
	if from < 3*target {
		from = 0
	}
	if from == p.StartOffset {
		return p
	}
	var body bytes.Buffer
	for line := range bytes.Lines(p.Body) {
		if bytes.HasPrefix(line, []byte(startTag)) {
			continue
		}
		body.Write(line)
		if from > 0 && bytes.HasPrefix(line, []byte(targetTag)) {
			fmt.Fprintf(&body, "%sTIME-OFFSET=-%.1f\n", startTag, from.Seconds())
		}
	}
	p.Body, p.StartOffset = body.Bytes(), from
	return p
}

// Holds reports whether a player that begins now has in hand what the session
// wants. What it has in hand is how long ago the media it begins with came,
// whatever has come since: a source that sends half a minute at once holds it
// from the start, and any other gains a second each second.
func (p Playlist) Holds(delay StartDelay, window time.Duration, now time.Time) bool {
	target := p.target()
	if delay == (StartDelay{}) || target <= 0 || p.WindowStart.IsZero() {
		return true
	}
	return now.Sub(p.WindowStart) >= p.startWith(target, delay, window)-target
}

// FillTime is how much longer a start may wait for the channel to hold more: most
// in all, less what the packager waited by itself for a channel known to arrive
// unevenly. Without that a viewer's extra would come on top of a long wait.
func (p Playlist) FillTime(most time.Duration, now time.Time) time.Duration {
	if p.WindowStart.IsZero() {
		return most
	}
	return max(0, most-max(0, now.Sub(p.WindowStart)-ReadySegments*p.target()))
}

// startWith is how far from live the session's player begins. It stays inside
// the window by the longest gap the channel is known to have: the playlist
// moves on by that much at once, and a player must not drop out of its end. A
// profile that may not look back has little room there.
func (p Playlist) startWith(target time.Duration, delay StartDelay, window time.Duration) time.Duration {
	// A worker from before Hold says StartOffset alone.
	automatic := max(p.Hold, p.StartOffset, 3*target)
	own := automatic
	gap := max(target, own-2*target)
	if delay.Fixed > 0 {
		own = max(delay.Fixed, 3*target)
	}
	room := max(LiveEdgeSegments*SegmentSeconds*time.Second, 4*target)
	if window > 0 {
		// The packager lists at least twice the hold for one who may rewind.
		room = max(room, window, 2*automatic)
	}
	start := max(3*target, min(own+delay.Extra, room-gap))
	if delay.Fixed == 0 {
		// Asking for more never gives less than asking for nothing.
		start = max(start, p.StartOffset)
	}
	return start
}

func (p Playlist) target() time.Duration {
	_, rest, found := bytes.Cut(p.Body, []byte(targetTag))
	if !found {
		return 0
	}
	line, _, _ := bytes.Cut(rest, []byte("\n"))
	seconds, err := strconv.Atoi(strings.TrimSpace(string(line)))
	if err != nil {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// held is how much media the playlist lists, counted no further than enough.
func (p Playlist) held(enough time.Duration) time.Duration {
	var total time.Duration
	for line := range bytes.Lines(p.Body) {
		rest, found := bytes.CutPrefix(line, []byte(durationTag))
		if !found {
			continue
		}
		text, _, _ := strings.Cut(string(rest), ",")
		seconds, err := strconv.ParseFloat(text, 64)
		if err != nil {
			continue
		}
		if total += time.Duration(seconds * float64(time.Second)); total >= enough {
			break
		}
	}
	return total
}

// Stalls is how often a session's picture stopped to wait for more, and for
// how long in all, since the session began, as its player says.
type Stalls struct {
	Count int
	Time  time.Duration
}

// Beat is what a player says with a heartbeat.
type Beat struct {
	Paused bool
	// Stalls is nil from a player that does not count them.
	Stalls *Stalls
}
