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
	// since is when the window being judged began, and played is what watch
	// had credited by then. A window holds only playing time.
	since  time.Time
	played float64
}

// observe records a report made at now and reports whether it ends a window in
// which playback moved the position forward, within the runtime. WatchTime
// decides what playback can explain, so the first report, a pause, a rewind
// and a jump too large to have been played do not count.
func (p *positionProgress) observe(report PositionReport, now time.Time) bool {
	starts := !p.watch.Measured || p.watch.lastPaused
	p.watch.Observe(report.Position, report.Paused, now)
	window := secondsBetween(p.since, now)
	if !starts && window < positionMinWindow {
		return false
	}
	played := p.watch.PlayedSeconds - p.played
	p.since, p.played = now, p.watch.PlayedSeconds
	return !starts && played >= window*positionMinRate && report.Position <= report.Runtime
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
// With no copy of the session here it returns ErrSessionNotFound, and the
// report still counts as the play's shared progress: after a restart, a client
// that needs no more media sends nothing that would rebuild its session.
func (m *SessionManager) TouchPosition(sessionID string, report PositionReport) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	s, ok := m.sessions[sessionID]
	if !ok {
		if u := m.unheldLocked(sessionID, now); u != nil && u.position.observe(report, now) {
			u.at = now
		}
		return false, ErrSessionNotFound
	}
	if !s.position.observe(report, now) {
		return false, nil
	}
	s.progressLocked(now)
	return true, nil
}
