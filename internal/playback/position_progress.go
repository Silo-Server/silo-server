package playback

import "time"

// positionMinRate is the slowest playback a moving position counts as. A
// stuck player's position can still creep, such as when it nudges itself past
// a gap, and that is not playing.
const positionMinRate = 0.25

// positionMinWindow is the least playing time, in seconds, that rate is judged
// over. Reports can arrive moments apart, such as a timer's and a pause's, and
// any movement is fast over so short a time.
const positionMinWindow = 5.0

// PositionReport is what a client says about a play sent as one response.
type PositionReport struct {
	Position float64
	Paused   bool
	// Runtime is the length in seconds of the timeline Position is on. Without
	// it a report never counts, since nothing would bound the play.
	Runtime float64
}

// positionProgress tells a position that playback moved from one that did not
// move, or moved some other way. Its zero value is ready to use.
type positionProgress struct {
	watch WatchTime
	// window is the playing time being judged, in seconds, and played is what
	// watch had credited when it began. It carries over pauses, since a viewer
	// can keep playing for less than positionMinWindow at a time.
	window float64
	played float64
}

// observe records a report made at now and reports whether it ends a window in
// which playback moved the position forward, within the runtime. WatchTime
// decides what playback can explain, so the first report, movement while
// paused, a rewind and a jump too large to have been played do not count.
func (p *positionProgress) observe(report PositionReport, now time.Time) bool {
	playing := p.watch.Measured && !p.watch.lastPaused
	if playing {
		p.window += secondsBetween(p.watch.Until, now)
	}
	before := p.watch.PlayedSeconds
	// Players offer up to 3x. History uses a more conservative seek threshold.
	const maxPlaybackRate = 3.0
	p.watch.observeAtRate(report.Position, report.Paused, now, maxPlaybackRate)
	if !playing || p.window < positionMinWindow {
		return false
	}
	moved := p.watch.PlayedSeconds-p.played >= p.window*positionMinRate
	if moved && p.watch.PlayedSeconds == before {
		// Wait for a report that moves the position itself, or playback from
		// before a pause would count for a client that resumed and froze.
		return false
	}
	p.window, p.played = 0, p.watch.PlayedSeconds
	return moved && report.Position <= report.Runtime
}

// TouchPosition records a report as playback progress when it shows playback
// moving forward, as TouchPlayback does for media. A client can download all
// of a file and play it for longer than NoProgressSessionGrace without asking
// for more. It counts as progress only, not as contact.
//
// Call it once for each accepted report, and only for a play sent as one
// response: direct play, or a progressive remux. HLS plays are fetched as they
// play and can hold an encoder, so only media keeps those.
//
// With no copy of the session here, the report still counts as the play's
// shared progress: after a restart, a client that needs no more media sends
// nothing that would rebuild its session.
func (m *SessionManager) TouchPosition(sessionID string, report PositionReport) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	if s := m.copyLocked(sessionID); s != nil {
		if s.position.observe(report, now) {
			s.progressLocked(now)
		}
	} else if u := m.unheldLocked(sessionID, now); u != nil && u.position.observe(report, now) {
		u.at = now
	}
}
