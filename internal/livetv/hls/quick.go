package hls

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// What a player that takes parts of segments is given (livetv.QuickRendition).
//
// It is the playlist everybody has, with three things more. The segment that is
// being written is listed by its parts, as are the newest finished ones. The
// segment a channel opened with is listed as so many short ones, each a part of
// it: a player shows nothing before it has a whole segment, and hls.js goes by
// parts only once it has more behind it than the segment that is being written
// holds, which at the start it never has. And what a run left unfinished is in
// it, where players were given parts of that (segment.tail).
//
// So the numbers of a quick playlist are its own: the pieces of the opening
// segment count from 1, and the segments after it from there. Not from 0: hls.js
// takes a part of segment 0 for one it never loaded, and waits for it. A segment
// that is too short for a part is not in it, but in the next (lead).

// quickName is the name of a part, of a segment that is numbered as everybody's, or of
// all of that with its lead.
var quickName = regexp.MustCompile(`^part_(\d{6,9})(?:_(\d{2,4}))?\.ts$`)

func partName(seq int64, i int) string { return fmt.Sprintf("part_%06d_%02d.ts", seq, i) }

// partOf reads such a name: the segment's number and the part's, -1 for all of it.
func partOf(name string) (seq int64, i int, ok bool) {
	m := quickName.FindStringSubmatch(name)
	if m == nil {
		return 0, 0, false
	}
	seq, _ = strconv.ParseInt(m[1], 10, 64)
	if m[2] == "" {
		return seq, -1, true
	}
	i, _ = strconv.Atoi(m[2])
	return seq, i, true
}

const (
	// quickParts is how many of the newest finished segments are listed by their
	// parts too, for a player that is behind by less than a segment. It is more of
	// them when they are short (listedInParts).
	quickParts = 2
	// partTarget is what a part lasts at most, and a quick playlist says so. One is
	// longer only where pictures are that far apart (longestPart).
	partTarget = 0.5
	// formatBytes is how much of a run's first part is read for what it says of the
	// stream: its first picture and its sound are there.
	formatBytes = 4 << 20
)

var _ livetv.QuickRendition = (*rendition)(nil)

// Opened is livetv.QuickRendition.Opened.
func (r *rendition) Opened() <-chan struct{} { return r.opened }

// openLocked lets players that take parts begin, once the first run has a part.
// A channel known to come unevenly is left until there is enough to last it.
func (r *rendition) openLocked(ep *epochState) {
	r.goOnLocked(ep)
	if holdBack(ep.arrivals.known, max(ep.target, copyCut)) > 0 {
		return
	}
	if r.cur == nil && r.pending == ep && ep.cut != nil {
		g := ep.cut.grown(ep.read)
		if len(g.parts) == 0 {
			return
		}
		r.cur, r.pending = ep, nil
		ep.n, ep.split = r.firstEpoch, true
		ep.opening = r.openingFormat(ep, g)
	}
	if r.cur == ep {
		r.openOnce.Do(func() {
			close(r.opened)
			r.logger.InfoContext(r.ctx, "live channel can be watched", "after_ms", time.Since(r.began).Milliseconds())
		})
	}
}

// goOnLocked has a run that follows another go on in its epoch from the first part on,
// where players are given parts: they have a second or two in hand, and the first
// segment is whole after the next keyframe but one. Otherwise, and whenever that
// segment could turn out not to fit, it is that which decides (goesOn). When it does
// not fit after all, the run begins the next epoch with it (nextEpochLocked).
func (r *rendition) goOnLocked(ep *epochState) {
	old := r.cur
	if old == nil || !old.over || !r.givesParts() || r.pending != ep || ep.cut == nil {
		return
	}
	g := ep.cut.grown(ep.read)
	if len(g.parts) == 0 || old.told && r.keys.room() > old.target {
		return
	}
	ep.opening = r.openingFormat(ep, g)
	if ep.segmentFormat = ep.opening; !ep.goesOn(old) {
		ep.segmentFormat = segmentFormat{}
		return
	}
	ep.takeOver(old)
	ep.wentOn = true
	ep.segmentFormat = old.segmentFormat // the same, and it knows the frame rate
	r.cur, r.pending = ep, nil
}

// openingFormat is what a run's first part says of the stream, until its first
// segment is whole.
func (r *rendition) openingFormat(ep *epochState, g growing) segmentFormat {
	f, err := ep.root.Open(ep.cut.name(g.n))
	if err != nil {
		return segmentFormat{}
	}
	defer func() { _ = f.Close() }()
	head, _ := io.ReadAll(io.NewSectionReader(f, 0, min(g.parts[0].to, formatBytes)))
	return formatOf(head, 0)
}

// changedLocked wakes the playlists that wait for more.
func (r *rendition) changedLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

// QuickMaster is livetv.QuickRendition.QuickMaster.
func (r *rendition) QuickMaster() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil || r.ended {
		return nil
	}
	format := r.cur.segmentFormat
	if format.codecs == "" {
		format = r.cur.opening
	}
	master := r.masterLocked(format)
	if r.cur.split {
		// The pieces of the opening segment are none, but for the first.
		master = bytes.Replace(master, []byte("#EXT-X-INDEPENDENT-SEGMENTS\n"), nil, 1)
	}
	return master
}

// playlistHold is how long a playlist is held at most. hls.js gives up on one with
// parts after four fifths of the target duration that it names.
func (r *rendition) playlistHold() time.Duration {
	if !livetv.InParts(r) {
		return livetv.QuickWait
	}
	return time.Duration(r.quickTarget()) * time.Second * 3 / 5
}

// quickTarget is the target duration that the playlist of a player that takes parts
// names. It may not change, and a copy's is not known before its first segment is whole,
// or for H.265 before its keyframes are. So it is the longest there could be, and nobody
// else's is settled by it. One with a lead can be that much longer than any is by itself.
func (r *rendition) quickTarget() int {
	switch {
	case !r.req.Plan.VideoCopy:
		return transcodeTarget
	case r.req.Plan.Output() == livetv.OutputHEVC:
		return copyTargetMax
	}
	return copyTargetMax + 1
}

// quickEdge is the least that such a playlist lists: three of the target durations it
// names are left once its oldest segment goes (RFC 8216, 6.2.2), which can come to one
// segment less than what a window is of. A segment can last half a second more than the
// target duration it is rounded to.
func (r *rendition) quickEdge(ep *epochState) time.Duration {
	return time.Duration(3*r.quickTarget()+2*max(ep.target, copyCut)+1) * time.Second
}

// QuickPlaylist is livetv.QuickRendition.QuickPlaylist.
func (r *rendition) QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, at livetv.Await) (livetv.Playlist, error) {
	enough := time.NewTimer(r.playlistHold())
	defer enough.Stop()
	for waited := false; ; {
		r.mu.Lock()
		ep, err := r.servedLocked(epoch)
		if err != nil {
			r.mu.Unlock()
			return livetv.Playlist{}, err
		}
		if waited || !at.Set || ep.has(at) {
			out := r.quickPlaylistLocked(ep, window)
			r.mu.Unlock()
			return out, nil
		}
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-enough.C:
			waited = true
		case <-ctx.Done():
			return livetv.Playlist{}, ctx.Err()
		}
	}
}

// has reports whether the epoch has what a player waits for.
func (e *epochState) has(at livetv.Await) bool {
	next, parts := e.nextNumber()
	if at.Segment == next-1 && at.Part >= e.newestParts() {
		at = livetv.Await{Set: true, Segment: next} // one that ended with the part before
	}
	if at.Segment < next || at.Segment > next+1 {
		return true // or nothing to wait for: no player is that far ahead
	}
	return at.Segment == next && at.Part >= 0 && at.Part < parts
}

// numberOf is the number a quick playlist gives a segment that has so many too short ones
// before it: the first of its pieces, for the one the epoch was opened with.
func (e *epochState) numberOf(seq, shorts int64) int64 {
	if e.split && seq > 1 {
		seq += int64(e.opened) - 1
	}
	return seq - shorts
}

// nextNumber is the number of what a quick playlist has not listed whole, and how many
// parts there are of it.
func (e *epochState) nextNumber() (number, parts int64) {
	have := int64(len(e.grownParts().parts))
	if e.split && e.last < 1 {
		return have + 1, 0 // each part so far is a segment
	}
	return e.numberOf(e.last+1, e.shorts), have
}

// newestParts is how many parts the newest segment has that a quick playlist lists whole.
func (e *epochState) newestParts() int64 {
	for _, s := range slices.Backward(e.segs) {
		if e.split && s.seq == 1 {
			break
		}
		if len(s.parts) > 0 {
			return int64(len(s.parts))
		}
	}
	return 1 // a piece
}

// forParts are segments as players that take parts are given them: one with a lead has
// that too, and the one it was is left out. Those and the tails have a name that others
// are refused.
func forParts(segs []segment) []segment {
	given := make([]segment, 0, len(segs))
	for _, s := range segs {
		if s.lead.bytes > 0 || s.tail {
			s.name, s.duration = fmt.Sprintf("part_%06d.ts", s.seq), s.duration+s.lead.seconds
		}
		if len(s.parts) > 0 {
			given = append(given, s)
		}
	}
	return given
}

// quickVersion changes with what a playlist with parts says: the finished segments, the
// one being written, and the target duration, which is raised before a segment that
// needs it is one of the finished (roomier).
type quickVersion struct {
	segments, growing int64
	parts, target     int
}

func (r *rendition) quickPlaylistLocked(ep *epochState, window time.Duration) livetv.Playlist {
	if window > 0 && r.capWindow > 0 {
		window = min(window, r.capWindow)
	}
	now := time.Now()
	r.quickAt.Store(&now)
	g := ep.grownParts()
	if len(g.parts) > 0 {
		ep.given = ep.last + 1
	}
	if at := (quickVersion{ep.version, g.n, len(g.parts), ep.target}); ep.quick == nil || ep.quickFor != at {
		ep.quick, ep.quickFor = map[time.Duration]livetv.Playlist{}, at
	}
	if out, ok := ep.quick[window]; ok {
		return out
	}
	segs, start := ep.viewOf(window, r.quickEdge(ep), true)
	out := livetv.Playlist{StartOffset: start, Hold: time.Duration(ep.hold) * time.Second}
	if len(segs) > 0 {
		out.WindowStart, out.LiveEdge = segs[0].date(), segs[len(segs)-1].date()
	}
	behind := max(3*max(ep.target, copyCut), ep.hold)
	if r.req.Plan.Output() == livetv.OutputHEVC {
		// Whole segments, and held all the same. How far behind its player stays goes by
		// how long they are, and not by the target duration.
		control := fmt.Sprintf("#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,HOLD-BACK=%d.0\n", behind)
		out.Body = bytes.Replace(renderPlaylist(segs, r.quickTarget(), start), []byte(targetTag), []byte(control+targetTag), 1)
		ep.quick[window] = out
		return out
	}
	segs = forParts(segs)
	if ep.split && (len(segs) == 0 || segs[0].seq == 1) {
		start = startOnKeyframe(segs, g, start, time.Duration(behind)*time.Second)
		out.StartOffset = start
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n%s%d\n", targetTag, r.quickTarget())
	parted := r.listedInParts(segs)
	fmt.Fprintf(&b, "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=%d.0\n#EXT-X-PART-INF:PART-TARGET=%.1f\n", behind, longestPart(segs[parted:], g))
	if start > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.3f\n", start.Seconds())
	}
	number := ep.numberOf(ep.last+1, ep.shorts)
	if len(segs) > 0 {
		number = ep.numberOf(segs[0].seq, segs[0].shorts)
	}
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", number)
	if len(segs) > 0 && segs[0].splice > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", segs[0].splice)
	}
	for i, s := range segs {
		if i > 0 {
			writeSplices(&b, segs[i-1].splice, s.splice)
		}
		inParts := i >= parted
		if ep.split && s.seq == 1 {
			writePieces(&b, s.seq, s.parts, inParts)
			continue
		}
		if inParts {
			writeParts(&b, s.seq, s.parts)
		}
		fmt.Fprintf(&b, "#EXTINF:%.6f,\n%s\n", s.duration, s.name)
	}
	if len(segs) > 0 && len(g.parts) > 0 {
		writeSplices(&b, segs[len(segs)-1].splice, ep.splice)
	}
	if ep.split && ep.last < 1 {
		writePieces(&b, 1, g.parts, true)
	} else {
		writeParts(&b, ep.last+1, g.parts)
	}
	// What comes next, which a player may ask for already. hls.js needs the line
	// to tell that the last whole segment is not the one being written.
	fmt.Fprintf(&b, "#EXT-X-PRELOAD-HINT:TYPE=PART,URI=%q\n", partName(ep.last+1, len(g.parts)))
	out.Body = b.Bytes()
	ep.quick[window] = out
	return out
}

// listedInParts is from which segment on a playlist lists parts. A player that ran low on
// whole segments goes back to parts. hls.js does so only when what it has loaded goes on
// for longer after the first part listed than the segment being written has by now, which
// can be as long as any.
func (r *rendition) listedInParts(segs []segment) int {
	from, listed := len(segs), 0.0
	for from > 0 {
		if len(segs)-from >= quickParts && listed >= float64(r.quickTarget())+partTarget {
			break
		}
		from--
		listed += segs[from].duration
	}
	return from
}

// longestPart is what the parts of segments, and of the one being written, last at most,
// in tenths of a second. None may be listed as longer, by a clock tick even.
func longestPart(segs []segment, g growing) float64 {
	longest := partTarget
	for _, s := range append(segs[:len(segs):len(segs)], segment{parts: g.parts}) {
		for _, p := range s.parts {
			micros := math.Round(p.seconds * 1e6) // as it is listed
			longest = max(longest, math.Ceil(micros/1e5)/10)
		}
	}
	return longest
}

// startOnKeyframe is where a player starts in a playlist that begins with the
// opening segment, in time from its end: start, or behind when that is 0. Only the
// first piece of that segment begins with a keyframe, and hls.js fails for good when
// it starts at another. One that would starts at the first.
func startOnKeyframe(segs []segment, g growing, start, behind time.Duration) time.Duration {
	opening, all := g.parts, seconds(g.seconds())
	if len(segs) > 0 {
		opening, all = segs[0].parts, all+durationOf(segs)
	}
	if len(opening) == 0 {
		return start
	}
	at := all - cmp.Or(start, behind)
	if at > seconds(opening[0].seconds)-startSlack && at < seconds(growing{parts: opening}.seconds())+startSlack {
		return all
	}
	return start
}

// startSlack is how far from a piece's end a player may still take it for another.
const startSlack = 100 * time.Millisecond

// writePieces lists a segment's parts as segments, and inParts as the one part of
// each too: from a playlist without a part a player takes it that there will be
// none, and asks for whole segments (hls.js does).
func writePieces(b *bytes.Buffer, seq int64, parts []part, inParts bool) {
	for i, p := range parts {
		if inParts {
			writePart(b, seq, i, p)
		}
		fmt.Fprintf(b, "#EXTINF:%.6f,\n%s\n", p.seconds, partName(seq, i))
	}
}

func writeParts(b *bytes.Buffer, seq int64, parts []part) {
	for i, p := range parts {
		writePart(b, seq, i, p)
	}
}

func writePart(b *bytes.Buffer, seq int64, i int, p part) {
	fmt.Fprintf(b, "#EXT-X-PART:DURATION=%.6f,URI=%q", p.seconds, partName(seq, i))
	if p.keyed {
		b.WriteString(",INDEPENDENT=YES")
	}
	b.WriteByte('\n')
}

// AwaitPart is livetv.QuickRendition.AwaitPart.
func (r *rendition) AwaitPart(ctx context.Context, epoch int64, name string) bool {
	seq, i, ok := partOf(name)
	if !ok || i < 0 {
		return false
	}
	enough := time.NewTimer(livetv.QuickWait)
	defer enough.Stop()
	for waited := false; ; waited = true {
		r.mu.Lock()
		ep, err := r.servedLocked(epoch)
		have := 0
		if err == nil {
			have = len(ep.grownParts().parts)
		}
		if err != nil || seq != ep.last+1 || i != have {
			// It came, by itself or as the last of its segment, or never will. It can
			// have since the playlist that hinted at it, but not long ago: an older one
			// is for the player's window to allow.
			came := err == nil && (seq == ep.last+1 && i < have || (waited && seq < ep.last || seq == ep.last) && ep.hasPart(seq, i))
			r.mu.Unlock()
			return came
		}
		changed := r.changed
		r.mu.Unlock()
		select {
		case <-changed:
		case <-enough.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (e *epochState) hasPart(seq int64, i int) bool {
	s, ok := e.find(fmt.Sprintf(segmentPattern, seq) + ".ts")
	return ok && i < len(s.parts)
}

// openQuickLocked opens what a quick playlist named, if the epoch still has it.
func (r *rendition) openQuickLocked(ep *epochState, name string) (livetv.Segment, error) {
	seq, i, ok := partOf(name)
	if !ok {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	run, file, parts := ep.runDir, "", []part(nil)
	s, whole := ep.find(fmt.Sprintf(segmentPattern, seq) + ".ts")
	switch g := ep.grownParts(); {
	case whole && i < 0:
		return openBytes(s.run.root, s.file, 0, s.onDisk())
	case whole:
		run, file, parts = s.run, s.file, s.parts
	case i >= 0 && seq == ep.last+1 && len(g.parts) > 0:
		file, parts = ep.cut.name(g.n), g.parts
		// One that was hinted at is had before a playlist lists it.
		ep.given = seq
	}
	if i < 0 || i >= len(parts) {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	return openBytes(run.root, file, parts[i].from, parts[i].to)
}

// openBytes opens the bytes of a segment's file from from to to.
func openBytes(root *os.Root, file string, from, to int64) (livetv.Segment, error) {
	f, err := root.Open(file)
	if err != nil {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	return livetv.Segment{ReadSeekCloser: filePart{io.NewSectionReader(f, from, to-from), f}, Size: to - from, ContentType: livetv.ContentTypeTS}, nil
}

// partsAskedFor is how long after its last playlist a player that takes parts is taken to
// have left. One that goes by whole segments comes once a segment, and one whose source
// stands still every few seconds.
const partsAskedFor = 15 * time.Second

// givesParts reports whether there are players that take parts. What they were given
// last does not say: one with enough in hand comes for whole segments, and may come when
// there is no part of the next one.
func (r *rendition) givesParts() bool {
	asked := r.quickAt.Load()
	return asked != nil && time.Since(*asked) < partsAskedFor
}

func (e *epochState) grownParts() growing {
	if e.cut == nil {
		return growing{}
	}
	return e.cut.grown(e.read)
}

// filePart is a part of a segment's file.
type filePart struct {
	*io.SectionReader
	file *os.File
}

func (p filePart) Close() error { return p.file.Close() }

// closeGrowingLocked is what becomes of the parts that a run that ended had of its
// next segment. Where players were given them, they are made a segment: the number
// they are known by may not become another one's. It is none for the players that take
// whole ones (segment.tail), who were never given what a run left: the next can begin
// further back, and they would see that twice. When a quick playlist can't list it either,
// the next run begins another epoch. Parts that nobody was given go with the run.
func (r *rendition) closeGrowingLocked(ep *epochState) {
	if r.cur != ep || ep.cut == nil {
		return
	}
	if ep.split && ep.last < 1 && ep.given == 0 {
		// Players were let in for the first part, and none has come for it yet: the
		// next run opens the channel for them.
		r.cur = nil
		return
	}
	// First one that the cutter finished since the last look, if it did. That is for
	// everybody, unless it is longer than the others may be.
	for ep.given > ep.last {
		g := ep.cut.grown(ep.read)
		if len(g.parts) == 0 {
			return
		}
		end := g.parts[len(g.parts)-1].to
		s := segment{seq: g.n, name: ep.cut.name(g.n), duration: g.seconds() - g.lead.seconds, size: end - g.lead.bytes, parts: g.parts, lead: g.lead, counts: g.counts, run: ep.runDir}
		s.file = s.name
		s.tail = !g.ended || s.rounded() > max(ep.target, copyCut)
		// What follows the parts in the file can be half a picture.
		if int(math.Round(g.seconds())) > r.quickTarget() || truncate(ep.root, s.file, end) != nil {
			// Its players keep what they were given until then.
			ep.broken = true
			ep.held++
			r.changedLocked() // one of them can be waited for
			return
		}
		if ep.codecs == "" {
			ep.segmentFormat = ep.opening
		}
		ep.read, r.counts = g.n, g.counts
		// It is no sign of how the source sends that this comes now.
		ep.put([]segment{s}, time.Now())
		r.pruneLocked(ep)
		r.tookSegmentsLocked(ep, []segment{s})
		r.changedLocked()
	}
}

func truncate(root *os.Root, name string, size int64) error {
	f, err := root.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}
