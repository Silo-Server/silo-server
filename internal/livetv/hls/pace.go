package hls

import (
	"sync"
	"sync/atomic"
	"time"
)

// A conversion slower than the channel falls further and further behind, and
// its players stall for ever. So a rendition is measured until it has shown
// that it keeps up, and one that cannot ends with livetv.ErrConversionTooSlow.
//
// The measure is how long the packager has been busy without a pause, and how
// much it made meanwhile. One that keeps up works off what came, and then waits
// for the source. One that is too slow never does, for the ring always holds
// more. Nothing else tells: output is slow when the source pauses, and any
// packager falls out of the ring when a source that was gone sends half a
// minute at once.
//
// A rendition that has kept up is not measured again. What slows it later is
// often a conversion that began since, and that one's own measure ends it and
// gives this one its processor time back. For the same reason one is not judged
// while a later one has yet to keep up (Packager.crowded). If it falls out of
// the ring all the same, it is measured as at first. Found too slow then, it has
// the newest of those that began since make room for it, once
// (Packager.makeRoom).
var (
	// paceSettle is how long a rendition is left alone at first.
	paceSettle = 10 * time.Second
	// paceSpan is how long a conversion is looked at for each judgement. Two
	// slow ones in a row end it: one can be a hard scene, or other work.
	paceSpan = 10 * time.Second
	// pacePart is the end of a span in which it must not be catching up, and
	// how long the feed is watched for its waits.
	pacePart = 5 * time.Second
	// paceSteady is how long without falling behind shows that a conversion
	// keeps up, for a source that sends in bursts and hardly has it wait.
	paceSteady = time.Minute
)

const (
	// paceIdle is the share of its time a packager that keeps up waits for the
	// source, at least.
	paceIdle = 0.05
	// paceFloor is the seconds of media made in a second below which a
	// conversion is too slow.
	paceFloor = 0.9
	// paceBehind is how many seconds one that is hardly too slow may fall
	// behind, and paceEven how many are none.
	paceBehind = 10.0
	paceEven   = 2.5
	// paceFalls is how many falls out of the ring end a conversion that never
	// had the source wait as one that keeps up does. A source that sends in
	// bursts as large as the ring hides it otherwise: each run after a fall has
	// nothing to do until the next burst.
	paceFalls = 5
	// paceWait is what a single wait counts at most as a sign of keeping up.
	// The source was gone in a long one.
	paceWait = 100 * time.Millisecond
)

// paceMeter measures one rendition. Its run uses it from one goroutine; waits
// and got are the feed's, and kept anyone's.
type paceMeter struct {
	// copies is a rendition that converts no video, which is not measured.
	copies bool
	// kept is set once the rendition kept up.
	kept atomic.Bool
	// proved is since when it is known to keep up unless a later one hinders
	// it, zero before that and once room was made for it.
	proved time.Time
	// fell is how often it fell out of the ring since the source last had it
	// wait as one that keeps up does.
	fell int
	// since is when the measure began to settle.
	since time.Time

	// busy is since when the packager has not had to wait, and made what it had
	// finished each time a segment came since.
	busy time.Time
	made []progress
	// earlier is what the runs before made, within the same stretch, and
	// lapped that the next run goes on in it.
	earlier, current float64
	lapped           bool
	// from is when the present span of the stretch began, and slow how many
	// before it in a row were.
	from time.Time
	slow int

	// part is what the feed had waited when the present part began, and good
	// how many in a row had it wait as one that keeps up does.
	part pause
	good int
	// even is since when the rendition has not fallen behind.
	even time.Time

	mu sync.Mutex
	// total is how the feed has waited so far, and waiting since when it waits
	// now, zero when it does not.
	total   pause
	waiting time.Time
}

// progress is how much media there was at a time.
type progress struct {
	at   time.Time
	made float64
}

// pause is how long the feed had waited by a time: in all, and with paceWait
// at most for each wait.
type pause struct {
	at           time.Time
	long, capped time.Duration
}

func newPaceMeter(copies bool) *paceMeter {
	p := &paceMeter{copies: copies}
	p.again()
	return p
}

// waits notes that the feed begins to wait for input, and got that it is done
// waiting.
func (p *paceMeter) waits() {
	p.mu.Lock()
	p.waiting = time.Now()
	p.mu.Unlock()
}

func (p *paceMeter) got() {
	p.mu.Lock()
	p.total = p.waitedLocked(time.Now())
	p.waiting = time.Time{}
	p.mu.Unlock()
}

func (p *paceMeter) waitedLocked(now time.Time) pause {
	w := p.total
	w.at = now
	if !p.waiting.IsZero() {
		wait := now.Sub(p.waiting)
		w.long += wait
		w.capped += min(wait, paceWait)
	}
	return w
}

func (p *paceMeter) waited(now time.Time) pause {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitedLocked(now)
}

// again measures the rendition as at first, whatever it has shown.
func (p *paceMeter) again() {
	p.kept.Store(false)
	p.since = time.Now()
	p.begin(p.since)
	p.even = p.since
	p.part, p.good = p.waited(p.since), 0
}

// begin begins a new stretch of work.
func (p *paceMeter) begin(now time.Time) {
	p.busy, p.made = now, nil
	p.from, p.slow = now, 0
}

// fellOut notes that the run fell out of the ring. The next goes on in the same
// stretch of work.
func (p *paceMeter) fellOut() {
	if p.kept.Load() {
		p.again()
	}
	p.lapped = true
	p.fell++
}

// newRun takes that a run begins: it counts its media from 0.
func (p *paceMeter) newRun() {
	p.earlier += p.current
	p.current = 0
	if !p.lapped {
		p.begin(time.Now())
	}
	p.lapped = false
}

// tooSlow takes the seconds of media the run has made by now, and reports a
// rendition that cannot keep up, with its speed. A crowded one is not judged.
func (p *paceMeter) tooSlow(now time.Time, made float64, crowded bool) (speed float64, slow bool) {
	if p.copies || p.kept.Load() {
		return 0, false
	}
	if made > p.current {
		p.current = made
		p.made = append(p.made, progress{now, p.earlier + made})
	}
	waited := p.waited(now)
	if now.Sub(p.since) < paceSettle {
		// Its pipe is filling, and what the source opened with is worked off.
		p.begin(now)
		p.part, p.even = waited, now
		return 0, false
	}
	enough := time.Duration(paceIdle * float64(pacePart))
	if crowded || waited.long-p.part.long >= enough {
		p.begin(now)
	}
	if now.Sub(p.part.at) >= pacePart {
		if p.good++; waited.capped-p.part.capped < enough {
			p.good = 0
		}
		p.part = waited
	}
	if p.good > 0 || crowded {
		p.fell = 0 // beside a later one, falls say nothing of this one
	}
	if p.behind() > paceEven || crowded {
		p.even = now
	}
	if p.fell >= paceFalls && !crowded {
		return p.speed(now, now.Sub(p.busy)), true
	}
	if p.good >= 2 || now.Sub(p.even) >= paceSteady {
		if p.proved.IsZero() {
			p.proved = now
		}
		p.kept.Store(true)
		return 0, false
	}
	if p.behind() < paceBehind && now.Sub(p.from) < paceSpan {
		return 0, false
	}
	if p.slow++; p.speed(now, now.Sub(p.from)) >= paceFloor {
		p.slow = 0
	}
	p.from = now
	catchingUp := p.speed(now, pacePart) >= 1
	return p.speed(now, now.Sub(p.busy)), !catchingUp && (p.slow >= 2 || p.behind() >= paceBehind)
}

// behind is how many seconds the packager has fallen behind the channel since
// it last had to wait, by its newest segment.
func (p *paceMeter) behind() float64 {
	if len(p.made) == 0 {
		return 0
	}
	first, last := p.made[0], p.made[len(p.made)-1]
	return last.at.Sub(first.at).Seconds() - (last.made - first.made)
}

// speed is how many seconds of media the packager made in a second, over the
// latest span of the stretch: between the segments that came in it, or since
// the last before it when fewer than two did.
func (p *paceMeter) speed(now time.Time, span time.Duration) float64 {
	from, last := progress{at: p.busy}, progress{at: p.busy}
	if n := len(p.made); n > 0 {
		in := 0 // the first in the span
		for in < n && now.Sub(p.made[in].at) > span {
			in++
		}
		from, last = p.made[max(0, min(in, n-2))], p.made[n-1]
	}
	// The one that is being made may be all but done.
	most := (last.made - from.made + segmentSeconds) / max(now.Sub(from.at).Seconds(), 1e-3)
	if last.at.After(from.at) {
		return min(most, (last.made-from.made)/last.at.Sub(from.at).Seconds())
	}
	return most
}

// segmentSeconds is the length of a conversion's segments.
const segmentSeconds = float64(transcodeTarget)
