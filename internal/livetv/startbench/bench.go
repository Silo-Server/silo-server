package startbench

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// phases are where between two keyframes the dials of a channel fall, turn by
// turn: spread evenly, and the same in every run.
var phases = []float64{0.1, 0.5, 0.9, 0.3, 0.7}

// Group is alike sources to start channels from, each one start at a time. A channel's
// name is the same in all of them, whatever stands between.
type Group struct {
	// Label is what the results call them.
	Label    string
	Sources  []Source
	Channels []Channel
	// Lineups are the ids of the channels by name, for each source.
	Lineups []map[string]string
}

// Plan is what to run.
type Plan struct {
	Groups []Group
	Rounds int
	Watch  time.Duration
	// Convert also starts H.265 as a player that does not take it.
	Convert bool
	// Parts has the player take parts of segments.
	Parts bool
	// Lanes is how many channels are started side by side.
	Lanes int
	// Cold is how long a channel and the source it was started from are left alone
	// after a start: longer than the server keeps one that nobody watches, so that
	// each start dials, and dials at once. The server closes a playlist's channel
	// that nobody watches before it opens another, and then waits for a moment.
	Cold time.Duration
	// Zap has one player go from channel to channel, each start from another
	// channel of the same source. It takes one lane, and two channels a group.
	Zap bool
}

// job is one start to make.
type job struct {
	from    place
	lineups []map[string]string
	ch      Channel
	takes   Takes
	phase   float64
	// aside is a start that only takes the player away from another channel. It
	// is not measured, and does not have to be cold.
	aside bool
}

// place is one of a group's sources, which has the lineup of that number. The queue
// chooses it.
type place struct {
	source string // the label of the group
	n      int
}

// zapped orders jobs so that each is a start from another channel of its source,
// with a start aside where the one before is not. From a channel to itself the
// server would go on with the stream it has.
func zapped(jobs []job) []job {
	zaps := func(on, to job) bool { return on.from.source == to.from.source && on.ch.Name() != to.ch.Name() }
	var out []job
	var on job
	for left := slices.Clone(jobs); len(left) > 0; {
		i := slices.IndexFunc(left, func(j job) bool { return zaps(on, j) })
		if i < 0 {
			i = 0
			if n := slices.IndexFunc(jobs, func(j job) bool { return zaps(j, left[0]) }); n >= 0 {
				from := jobs[n]
				from.aside = true
				out = append(out, from)
			}
		}
		on = left[i]
		out, left = append(out, on), slices.Delete(left, i, i+1)
	}
	return out
}

// queue hands out jobs in order, but for one whose channel is not cold yet, or none
// of whose sources is. One that zaps waits for the channel, and stays on its source.
type queue struct {
	mu   sync.Mutex
	jobs []job
	cold time.Duration
	zap  bool
	// on is the job that a player that zaps did last.
	on job
	// free is when a channel may be started again, and rested a source; in use they
	// are far ahead.
	free   map[string]time.Time
	rested map[place]time.Time
}

// next is the first job whose channel is cold and has a source that is, or how long to
// wait for one. The origin tells two dials of a channel apart by what was prepared
// last, so a channel is started from one source at a time.
func (q *queue) next() (j job, wait time.Duration, done bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.jobs) == 0 {
		return job{}, 0, true
	}
	now, wait := time.Now(), time.Second
	for i, j := range q.jobs {
		for n := range j.lineups {
			if other := (place{j.from.source, n}); q.rested[other].Before(q.rested[j.from]) {
				j.from = other
			}
		}
		if left := max(q.free[j.ch.Name()].Sub(now), q.rested[j.from].Sub(now)); left > 0 && !j.aside {
			wait = min(wait, left)
			if q.zap {
				break
			}
			continue
		}
		q.free[j.ch.Name()] = now.Add(time.Hour)
		if !q.zap {
			q.rested[j.from] = now.Add(time.Hour)
		}
		q.jobs = slices.Delete(q.jobs, i, i+1)
		return j, 0, false
	}
	return job{}, wait, false
}

func (q *queue) finished(j job) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cold := time.Now().Add(q.cold)
	if q.zap {
		// Its player is still on it, and has only now left the one before.
		j, q.on = q.on, j
	} else {
		q.rested[j.from] = cold
	}
	q.free[j.ch.Name()] = cold
}

// Run starts every channel of the plan and gives each start to each, one at a
// time. It ends when each can't take one.
func Run(ctx context.Context, s *Server, o *Origin, plan Plan, each func(Start) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	q := &queue{cold: plan.Cold, zap: plan.Zap, free: map[string]time.Time{}, rested: map[place]time.Time{}}
	for round := range plan.Rounds {
		for _, group := range plan.Groups {
			for _, ch := range group.Channels {
				j := job{from: place{source: group.Label}, lineups: group.Lineups, ch: ch, phase: phases[round%len(phases)], takes: Takes{Parts: plan.Parts}}
				if ch.Format.HEVC == "" || plan.Convert {
					q.jobs = append(q.jobs, j)
				}
				if ch.Format.HEVC != "" {
					j.takes.HEVC, j.takes.Ranges = true, []string{"hdr10", "hlg"}
					q.jobs = append(q.jobs, j)
				}
			}
		}
	}
	if plan.Zap {
		q.jobs = zapped(q.jobs)
	}
	var lanes sync.WaitGroup
	var told sync.Mutex
	// open is why a session may not be over. It ends the run, and is told too when
	// that was ended by something else.
	var open error
	mayBeOpen := func(err error) {
		told.Lock()
		defer told.Unlock()
		if err != nil && open == nil {
			open = err
			stop(err)
		}
	}
	for range max(plan.Lanes, 1) {
		lanes.Go(func() {
			var seat *Seat
			// failure is what went wrong with the start before.
			var failure string
			if plan.Zap {
				seat = &Seat{player: newID()}
				defer func() { mayBeOpen(s.stop(seat.session)) }()
			}
			for {
				j, wait, done := q.next()
				if done || ctx.Err() != nil {
					return
				}
				if wait > 0 {
					select {
					case <-ctx.Done():
					case <-time.After(wait):
					}
					continue
				}
				watch := plan.Watch
				if j.aside {
					watch = time.Second
				}
				// After a start that failed there is no channel to come from, and none
				// to let go first: the next is no zap, and quicker than one. Nor is there
				// when the session ended while the next channel got cold.
				var stray string
				if plan.Zap && !j.aside {
					stray = "previous start failed: " + failure
					if seat.session != "" {
						stray = s.lost(ctx, seat.session)
					}
				}
				start, err := measure(ctx, s, o, watch, j, seat)
				failure = start.Error
				if stray != "" {
					start.Picture = 0
					start.Error = strings.TrimPrefix(failure+"; did not zap, "+stray, "; ")
				}
				q.finished(j)
				told.Lock()
				// One that was cut off as the run ended did not fail.
				if ctx.Err() == nil && !j.aside {
					if err := each(start); err != nil {
						stop(err)
					}
				}
				told.Unlock()
				mayBeOpen(err)
			}
		})
	}
	lanes.Wait()
	why := context.Cause(ctx)
	if errors.Is(why, open) {
		return why
	}
	return errors.Join(why, open)
}

func measure(ctx context.Context, s *Server, o *Origin, watch time.Duration, j job, seat *Seat) (Start, error) {
	o.Prepare(j.ch, j.phase)
	pressed := time.Now()
	start, err := s.Watch(ctx, j.lineups[j.from.n][j.ch.Name()], j.takes, watch, seat)
	dial := o.Dialed(j.ch)
	start.Channel, start.Format, start.Sent, start.Source = j.ch.Name(), j.ch.Format.Name, j.ch.Delivery.Name, j.from.source
	start.HEVC, start.Phase, start.Dials = j.takes.HEVC, j.phase, dial.Dials
	ms := func(at time.Time) float64 {
		if at.IsZero() {
			return 0
		}
		return millis(at.Sub(pressed))
	}
	start.Dialed, start.SourceSent, start.SourcePicture = ms(dial.At), ms(dial.Sent), ms(dial.Picture)
	return start, err
}

// key is what the starts of a row have in common.
type key struct {
	Source, Sent, Format string
	// Player is what the player said it takes.
	Player string
}

func (k key) compare(o key) int {
	return cmp.Or(strings.Compare(k.Source, o.Source), strings.Compare(k.Sent, o.Sent), strings.Compare(k.Format, o.Format), strings.Compare(k.Player, o.Player))
}

func (k key) String() string {
	return fmt.Sprintf("%s, %s, %s, player %s", k.Source, k.Format, k.Sent, k.Player)
}

func group(starts []Start) map[key][]Start {
	out := map[key][]Start{}
	for _, s := range starts {
		k := key{Source: s.Source, Sent: s.Sent, Format: s.Format, Player: "takes H.264"}
		if s.HEVC {
			k.Player = "takes HEVC"
		}
		out[k] = append(out[k], s)
	}
	return out
}

// Row is the starts of one channel from one source by one kind of player.
type Row struct {
	key
	// Output is the video the server said it gives.
	Output string
	// Failed are the starts without a picture, Broken those that failed after
	// it, and Timed those with a source's time: what is Added is theirs.
	Starts, Failed, Broken, Timed int
	// Middles over the starts with a picture, in milliseconds.
	SourcePicture, Ready, Picture, Added float64
	WorstPicture                         float64
	First                                float64
	Stalls                               int
	Stalled                              float64
}

// Summarize groups starts by channel, source and player.
func Summarize(starts []Start) []Row {
	groups := group(starts)
	var out []Row
	for _, k := range slices.SortedFunc(maps.Keys(groups), key.compare) {
		out = append(out, rowOf(k, groups[k]))
	}
	return out
}

func rowOf(k key, starts []Start) Row {
	row := Row{key: k, Starts: len(starts), WorstPicture: math.NaN()}
	var source, ready, picture, added, first []float64
	var outputs []string
	for _, s := range starts {
		if s.Output != "" && !slices.Contains(outputs, s.Output) {
			outputs = append(outputs, s.Output)
		}
		if s.Picture == 0 {
			row.Failed++
			continue
		}
		if s.Error != "" {
			row.Broken++
		}
		if a := s.Added(); !math.IsNaN(a) {
			row.Timed++
			source, added = append(source, s.SourcePicture), append(added, a)
		}
		ready, picture, first = append(ready, s.Ready), append(picture, s.Picture), append(first, s.First)
		row.Stalls += s.Stalls
		row.Stalled += s.Stalled
	}
	row.Output = strings.Join(outputs, ", ")
	row.SourcePicture, row.Ready, row.Picture, row.Added, row.First = middle(source), middle(ready), middle(picture), middle(added), middle(first)
	if len(picture) > 0 {
		row.WorstPicture = slices.Max(picture)
	}
	return row
}

func middle(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	v = slices.Sorted(slices.Values(v))
	if n := len(v); n%2 == 0 {
		return (v[n/2-1] + v[n/2]) / 2
	}
	return v[len(v)/2]
}

// Table gives the rows as Markdown.
func Table(rows []Row) string {
	var w strings.Builder
	fmt.Fprintln(&w, "| Source | Stream | Sent | Player | Output | Source's first picture | Ready | First picture | Worst | Server adds | First segment | Stalls | Failed |")
	fmt.Fprintln(&w, "| --- | --- | --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, r := range rows {
		fmt.Fprintf(&w, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", r.Source, r.Format, r.Sent, r.Player, cmp.Or(r.Output, "-"),
			ms(r.SourcePicture), ms(r.Ready), ms(r.Picture), ms(r.WorstPicture), r.adds(), known("%.2f s", r.First), r.stalls(), r.failed())
	}
	return w.String()
}

// known is a number that is one, and "-" for NaN.
func known(format string, v float64) string {
	if math.IsNaN(v) {
		return "-"
	}
	return fmt.Sprintf(format, v)
}

func ms(v float64) string { return known("%.0f ms", v) }

// adds is what the server added, and of how many starts when not of all.
func (r Row) adds() string {
	if shown := r.Starts - r.Failed; r.Timed > 0 && r.Timed < shown {
		return fmt.Sprintf("%s (%d of %d)", ms(r.Added), r.Timed, shown)
	}
	return ms(r.Added)
}

func (r Row) stalls() string {
	if r.Starts == r.Failed {
		return "-"
	}
	return fmt.Sprintf("%d (%.1f s)", r.Stalls, r.Stalled/1000)
}

// failed is how many starts never showed a picture, and how many more broke off
// after it.
func (r Row) failed() string {
	switch {
	case r.Starts == 0:
		return "-"
	case r.Broken > 0:
		return fmt.Sprintf("%d/%d, %d later", r.Failed, r.Starts, r.Broken)
	}
	return fmt.Sprintf("%d/%d", r.Failed, r.Starts)
}

// Compare gives how two runs differ, channel by channel, as Markdown. What only
// one of them has is in it too, and named below.
func Compare(before, after []Start) string {
	var w, below strings.Builder
	was, is := group(before), group(after)
	all := maps.Clone(was)
	maps.Copy(all, is)
	fmt.Fprintln(&w, "| Source | Stream | Sent | Player | Output before | after | First picture before | after | Times faster | Server added before | after | Times less | Stalls before | after | Failed before | after |")
	fmt.Fprintln(&w, "| --- | --- | --- | --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	for _, k := range slices.SortedFunc(maps.Keys(all), key.compare) {
		b, a := rowOf(k, was[k]), rowOf(k, is[k])
		// The middle of the starts that worked is no measure when others did not.
		// Nor is it when the dials fell elsewhere between two keyframes: the wait for
		// the next one is the source's. Where a start fell that did not dial isn't
		// known, and it waited for nothing.
		faster, less := "-", "-"
		alike := slices.Equal(phasesOf(was[k]), phasesOf(is[k]))
		if alike && b.Timed == b.Starts && a.Timed == a.Starts {
			faster, less = known("%.1f", b.Picture/a.Picture), known("%.1f", b.Added/a.Added)
		}
		fmt.Fprintf(&w, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", k.Source, k.Format, k.Sent, k.Player,
			cmp.Or(b.Output, "-"), cmp.Or(a.Output, "-"), ms(b.Picture), ms(a.Picture), faster, b.adds(), a.adds(), less, b.stalls(), a.stalls(), b.failed(), a.failed())
		switch {
		case b.Starts == 0:
			fmt.Fprintf(&below, "\nNot in the results before: %s", k)
		case a.Starts == 0:
			fmt.Fprintf(&below, "\nNot in the results after: %s", k)
		case !alike:
			fmt.Fprintf(&below, "\nNot compared (different keyframe offsets or counts): %s", k)
		case b.Timed < b.Starts-b.Failed || a.Timed < a.Starts-a.Failed:
			fmt.Fprintf(&below, "\nNot compared (starts without a source timestamp): %s", k)
		}
	}
	if below.Len() > 0 {
		fmt.Fprintln(&w, below.String())
	}
	return w.String()
}

// phasesOf are where between two keyframes the dials of starts fell, in order.
func phasesOf(starts []Start) []float64 {
	var out []float64
	for _, s := range starts {
		out = append(out, s.Phase)
	}
	slices.Sort(out)
	return out
}

// Write and Read keep starts as JSON, one a line.
func Write(w io.Writer, s Start) error { return json.NewEncoder(w).Encode(s) }

func Read(r io.Reader) ([]Start, error) {
	var out []Start
	for dec := json.NewDecoder(r); ; {
		var s Start
		switch err := dec.Decode(&s); {
		case errors.Is(err, io.EOF):
			return out, nil
		case err != nil:
			return nil, err
		}
		out = append(out, s)
	}
}
