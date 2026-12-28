package startbench

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// Start is one start of a channel, from the press on.
type Start struct {
	Channel string `json:"channel"`
	Format  string `json:"format"`
	Sent    string `json:"delivery"`
	Source  string `json:"source"`
	// HEVC is a player that takes H.265, and Output the video the server says it
	// gives it.
	HEVC   bool    `json:"hevc"`
	Output string  `json:"output,omitempty"`
	Phase  float64 `json:"phase"`
	// The moments since the press, in milliseconds; 0 for one that never came.
	// Dialed is when the source had the server's request, SourceSent when its
	// first byte went, and SourcePicture when a whole keyframe had: no player
	// can show a picture before that. They are left out when nobody dialed the
	// bench's source: what it took is not known then.
	Dialed        float64 `json:"dialed_ms,omitempty"`
	SourceSent    float64 `json:"source_sent_ms,omitempty"`
	SourcePicture float64 `json:"source_picture_ms,omitempty"`
	// Ready is when the player learned that the session is ready, and
	// Picture when it had its first segment whole.
	Ready   float64 `json:"ready_ms"`
	Master  float64 `json:"master_ms"`
	Media   float64 `json:"media_ms"`
	Picture float64 `json:"picture_ms"`
	// Moving is when the picture began to move: a player that takes parts shows
	// the first frame and lets it stand for a moment.
	Moving float64 `json:"moving_ms"`
	// First is how long the first segment, or part of one, is that it loads, and
	// Listed how many segments the first playlist lists.
	First  float64 `json:"first_segment_seconds"`
	Listed int     `json:"first_listed"`
	Target int     `json:"target_seconds"`
	// Stalls counts how often a player that began with the first segment
	// ran dry in the watch, for stallCounts or longer, and Stalled for how long in all.
	Stalls  int     `json:"stalls"`
	Stalled float64 `json:"stalled_ms"`
	// Restarts counts the timelines the server gave up for another.
	Restarts int `json:"retired"`
	Dials    int `json:"dials"`
	// Error is why it failed: before the first picture, or after it when Picture
	// is not 0. A segment that the player had to skip is one of the latter.
	Error string `json:"error,omitempty"`
}

// Added is what the server added to the source's own time. It is NaN when there
// was no picture, or when it did not come from a dial the bench saw.
func (s Start) Added() float64 {
	if s.SourcePicture == 0 || s.Picture < s.SourcePicture {
		return math.NaN()
	}
	return s.Picture - s.SourcePicture
}

// Line is a start on one line.
func (s Start) Line() string {
	at := func(v float64) string {
		if v == 0 || math.IsNaN(v) {
			return "-"
		}
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%-16s %-32s hevc=%-5v source %6s ready %6s picture %6s adds %6s stalls %d (%.0f ms) %s", s.Source, s.Channel, s.HEVC,
		at(s.SourcePicture), at(s.Ready), at(s.Picture), at(s.Added()), s.Stalls, s.Stalled, s.Error)
}

func millis(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// The web app's START_POLL_MS, START_WAIT_SECONDS, HELD_READ_MS and
// START_GIVE_UP_MS: how often it reads a session that is starting, how long it asks
// for the answer to be held, what came sooner than a held one does, and when it
// gives up.
const (
	pollEvery   = time.Second
	holdSeconds = 10
	heldRead    = 500 * time.Millisecond
	startGiveUp = 45 * time.Second
	// pictureIn is as long again, for the picture of a session that is ready.
	pictureIn = startGiveUp
)

// startHold and startEnough are the web app's START_HOLD_MS and START_SECONDS:
// the first frame stands that long, or until so many seconds are loaded.
const (
	startHold   = 500 * time.Millisecond
	startEnough = 2.0
)

// paceEvery and nudge are the web app's SAMPLE_MS and NUDGE: how often it looks how far
// from live the picture is, and how much slower or faster it then plays.
const (
	paceEvery = 500 * time.Millisecond
	nudge     = 0.05
)

// stallCounts is the web app's STALL_COUNTS_MS: nobody sees a picture stop for less.
const stallCounts = 250 * time.Millisecond

// refillTo, refillLimit and againWithin are the web app's REFILL_SECONDS, REFILL_LIMIT_MS
// and AGAIN_WITHIN_MS (LiveRefill): a picture that stops again so soon stands still until so
// many seconds are loaded, or for so long. The app has it only so near to live, but one that
// ran out of a playlist is.
const (
	refillTo    = 5.0
	refillLimit = 5 * time.Second
	againWithin = 5 * time.Minute
)

// reloadsInSpan and reloadSpan are the web app's too: a stream that is gone more
// often than that has failed.
const (
	reloadsInSpan = 3
	reloadSpan    = time.Minute
)

// spare, wholeFrom and partsBelow are the web app's SPARE_SECONDS,
// WHOLE_SEGMENTS_AT_SECONDS and PARTS_BELOW_SECONDS (LiveParts): with so much in hand
// it goes by whole segments, and with so little by parts again.
const spare, wholeFrom, partsBelow = 2.0, 5.0, 1.5

// open starts a session as the web app does, and returns once it is ready.
func (s *Server) open(ctx context.Context, channel string, seat Seat, takes Takes) (session, error) {
	got, err := s.start(ctx, channel, seat, takes)
	if err != nil {
		return got, err
	}
	// A server that gives parts holds the read until there is something to tell, whether
	// or not the player takes them. Another is asked every second, as is one that didn't
	// hold it or whose read failed: that is no end of the start.
	pause, wait := pollEvery, 0
	if s.holds {
		pause, wait = 0, holdSeconds
	}
	var failed error
	for answered := time.Now(); got.State == "starting"; {
		if time.Since(answered) >= startGiveUp {
			err := fmt.Errorf("not ready after %v", startGiveUp)
			if failed != nil {
				err = fmt.Errorf("%w; last read: %w", err, failed)
			}
			return got, err
		}
		select {
		case <-ctx.Done():
			return got, ctx.Err()
		case <-time.After(pause):
		}
		asked := time.Now()
		var now session
		if now, failed = s.read(ctx, got.ID, wait); failed == nil {
			got = now
		} else {
			wait = 0
		}
		if pause = pollEvery; wait > 0 && time.Since(asked) >= heldRead {
			pause = 0
		}
	}
	if got.State == "ended" {
		why := got.EndReason
		if got.Refusal != nil {
			why = got.Refusal.Type + " " + got.Refusal.Code
		}
		return got, fmt.Errorf("refused: %s", why)
	}
	return got, nil
}

// lost is why a player can't come from the session it had: nothing when that goes on.
func (s *Server) lost(ctx context.Context, id string) string {
	switch had, err := s.read(ctx, id, 0); {
	case err != nil:
		return "previous session unknown: " + err.Error()
	case had.State != "ready":
		return strings.TrimSuffix("previous session "+had.State+": "+had.EndReason, ": ")
	}
	return ""
}

// Watch starts a channel, loads it as hls.js does, and plays it for watch. A seat
// is left on the channel when that showed a picture and goes on; without one the
// session is stopped. The error is of a session that may not be over.
func (s *Server) Watch(ctx context.Context, channel string, takes Takes, watch time.Duration, seat *Seat) (out Start, err error) {
	pressed := time.Now()
	once := seat == nil
	if once {
		seat = &Seat{player: newID()}
	}
	got, failed := s.open(ctx, channel, *seat, takes)
	if failed != nil {
		out.Error = failed.Error()
		// The channel it was on is left all the same: the next start may be of
		// that one, and has to dial.
		err = errors.Join(s.stop(got.ID), s.stop(seat.session))
		if errors.Is(failed, errUnanswered) {
			err = errors.Join(failed, err)
		}
		seat.session = ""
		return out, err
	}
	left := seat.session
	seat.session = got.ID
	p := &player{s: s, out: &out, pressed: pressed, master: s.Base + got.MasterURL, parts: takes.Parts, watch: watch}
	out.Ready = p.since(time.Now())
	if failed = p.play(ctx); failed != nil {
		out.Error = failed.Error()
	}
	over := errors.Is(failed, errEnded)
	if out.Output = got.Playback.Video.Codec; out.Output == "" {
		// A session can be ready before the server says what it does.
		if later, err := s.read(ctx, got.ID, 0); err == nil {
			out.Output = later.Playback.Video.Codec
			if later.State == "ended" {
				over = true
				out.Error = strings.TrimPrefix(out.Error+"; session ended: "+later.EndReason, "; ")
			}
		}
	}
	if once || over || out.Picture == 0 {
		err = s.stop(got.ID)
		seat.session = ""
	}
	if out.Picture == 0 {
		// The server ends the session it came from only once it fetched something.
		err = errors.Join(err, s.stop(left))
	}
	return out, err
}

// player plays one session's playlists, the picture's and the sound's when that
// has its own, as hls.js does: segments in order as they are listed, and the
// playlist again when hls.js would. The two load side by side once the picture
// has its first piece, which hls.js times the sound by. Its clock runs while it
// has something to show.
type player struct {
	s       *Server
	pressed time.Time
	master  string
	// parts is a player that takes parts of segments.
	parts bool
	// watch is how long to go on after the first picture.
	watch time.Duration
	// over ends the loading, and so does dark while there is no picture.
	over func()
	dark *time.Timer

	video, sound track
	// first is the segment the picture starts at, and the sound with it. seen
	// is closed, by see, once the first piece of that is loaded.
	first int64
	seen  chan struct{}
	see   func()

	// mu is over the clock: what follows, how much each track has loaded, and
	// what of out it counts.
	mu  sync.Mutex
	out *Start
	// began is when the picture first showed, and end when the watch is over.
	began, end time.Time
	// played is the seconds shown, up to moved, and had those loaded of both
	// tracks. dry is since when there is nothing to show, or not enough for a picture
	// that is held. stopped is when the last stall that counts began.
	played, had         float64
	moved, dry, stopped time.Time
	held                bool
	// list is the picture's playlist as last read, nudged how much slower or faster than
	// usual it plays for it, and paced when it is next looked at.
	list   mediaPlaylist
	nudged float64
	paced  time.Time
	// low is hls.js's lowLatencyMode: off while the web app goes by whole segments.
	low bool
}

func (p *player) since(at time.Time) float64 { return millis(at.Sub(p.pressed)) }

// track is one media playlist being followed.
type track struct {
	address string
	// picture is the picture's track, which can have the sound in it too.
	picture bool
	// next is the segment to load next, and part the part of it: 0 while
	// nothing of it was.
	next, part int64
	// parted is hls.js's loadingParts: whether it was going by parts after the last
	// segment.
	parted bool
	inits  map[string]bool
	// loaded is the media fetched, in seconds, last the segment that came last, and
	// lastPart the last of its parts that did: allParts when it came whole.
	loaded         float64
	last, lastPart int64
}

const allParts = math.MaxInt64

type listed struct {
	seq int64
	// part counts from 0, and is -1 for a whole segment.
	part    int64
	seconds float64
	uri     string
	init    string
	// from and to are where its segment lies, in seconds from the playlist's start.
	from, to float64
}

type mediaPlaylist struct {
	target int
	// segments are the whole ones, and pieces what there is to load, in order:
	// the parts of a segment go before it. growing is the seconds in parts after
	// the last whole one, and longest the web app's longestSegment.
	segments, pieces []listed
	growing, longest float64
	blocks           bool
	// start is where the playlist says to begin, from its end when negative. The
	// others are how far from the end it says to stay, 0 when it doesn't.
	start                  *float64
	holdBack, partHoldBack float64
}

// openingPiece is the name of a piece of the segment that a channel opened with, which
// a playlist with parts lists as so many segments.
var openingPiece = regexp.MustCompile(`^part_\d+_`)

func parseMedia(body []byte) mediaPlaylist {
	out := mediaPlaylist{longest: 2}
	var seq, part int64
	var seconds, at, opening float64
	var init string
	// ends says where the segment ends that is read, to its parts too.
	ends := func(to float64) {
		for i := range part {
			out.pieces[len(out.pieces)-1-int(i)].to = to
		}
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		name, value, _ := strings.Cut(line, ":")
		number := func(attr string) float64 {
			n, _ := strconv.ParseFloat(attribute(value, attr), 64)
			return n
		}
		switch {
		case name == "#EXT-X-TARGETDURATION":
			out.target, _ = strconv.Atoi(value)
		case name == "#EXT-X-MEDIA-SEQUENCE":
			seq, _ = strconv.ParseInt(value, 10, 64)
		case name == "#EXT-X-START":
			out.start = new(number("TIME-OFFSET"))
		case name == "#EXT-X-SERVER-CONTROL":
			out.blocks = attribute(value, "CAN-BLOCK-RELOAD") == "YES"
			out.holdBack, out.partHoldBack = number("HOLD-BACK"), number("PART-HOLD-BACK")
		case name == "#EXT-X-PART":
			piece := listed{seq: seq, part: part, seconds: number("DURATION"), uri: attribute(value, "URI"), init: init, from: at}
			out.pieces, out.growing = append(out.pieces, piece), out.growing+piece.seconds
			part++
		case name == "#EXT-X-MAP":
			init = attribute(value, "URI")
		case name == "#EXTINF":
			d, _, _ := strings.Cut(value, ",")
			seconds, _ = strconv.ParseFloat(d, 64)
		case line == "" || line[0] == '#':
		default:
			whole := listed{seq: seq, part: -1, seconds: seconds, uri: line, init: init, from: at, to: at + seconds}
			ends(whole.to)
			out.segments, out.pieces, out.growing = append(out.segments, whole), append(out.pieces, whole), 0
			seq, part, at = seq+1, 0, whole.to
			if openingPiece.MatchString(line) {
				opening += seconds
			} else {
				out.longest = max(out.longest, seconds)
			}
		}
	}
	ends(at + out.growing)
	out.longest = math.Ceil(max(out.longest, out.growing, opening) - 0.1)
	return out
}

// byParts is hls.js's shouldLoadParts, for a segment that ends at to: it goes by
// parts when that is further from the first part listed than the segment that is still
// written has come, and the picture no more than a segment before that part.
func (m mediaPlaylist) byParts(to, playhead float64) bool {
	i := slices.IndexFunc(m.pieces, func(l listed) bool { return l.part >= 0 })
	if i < 0 {
		return false
	}
	first := m.pieces[i]
	return to >= first.from+first.seconds+m.growing && playhead > first.from-(first.to-first.from)
}

// attribute is an attribute of a tag's list, without its quotes.
func attribute(list, name string) string {
	for list != "" {
		key, value, _ := strings.Cut(list, "=")
		if quoted, ok := strings.CutPrefix(value, `"`); ok {
			value, list, _ = strings.Cut(quoted, `"`)
			list = strings.TrimPrefix(list, ",")
		} else {
			value, list, _ = strings.Cut(value, ",")
		}
		if strings.TrimSpace(key) == name {
			return value
		}
	}
	return ""
}

func resolve(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

var (
	// errRetired is an epoch that is gone: the master names the next.
	errRetired = errors.New("epoch retired")
	// errEnded is a session that is over: there is no next.
	errEnded = errors.New("session ended")
	// errWatched is the end of the watch.
	errWatched = errors.New("watched")
	// errDark is a start that shows nothing for too long.
	errDark    = fmt.Errorf("no picture %v after the session was ready", pictureIn)
	errNoMedia = errors.New("not a media file")
	errNoKey   = errors.New("picture begins without a keyframe")
	errNoWhole = errors.New("no whole segment listed")
)

// gone reports an address that the web app never asks again.
func gone(err error) bool { return errors.Is(err, errRetired) || errors.Is(err, errEnded) }

// status is an answer that is not the file.
type status int

func (s status) Error() string { return fmt.Sprintf("status %d", int(s)) }

// passing is hls.js's shouldRetry: an answer that may be another the next time, or
// one that took too long. A request that failed without one is not among them.
func passing(err error) bool {
	s, ok := errors.AsType[status](err)
	return ok && s/100 != 4 || errors.Is(err, errLate)
}

func always(error) bool { return true }

// retrying loads again after a failure that again accepts, as often as the web
// app's hls.js does and after the same waits.
func retrying(ctx context.Context, again func(error) bool, load func() error) error {
	for try := 0; ; try++ {
		err := load()
		tries := 4
		if errors.Is(err, errLate) {
			tries = 2
		}
		if err == nil || try >= tries || gone(err) || !again(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond * time.Duration(min(1<<try, 4))):
		}
	}
}

// load fetches an address.
func (p *player) load(ctx context.Context, address string) ([]byte, error) {
	body, code, err := p.s.fetch(ctx, address)
	switch {
	case err != nil:
		return nil, err
	case code == http.StatusOK:
		return body, nil
	case code == http.StatusGone && bytes.Contains(body, []byte("tv_session_ended")):
		return nil, errEnded
	case code == http.StatusGone:
		return nil, errRetired
	}
	return nil, status(code)
}

// loadMedia fetches a file a playlist lists. hls.js skips one that the playlist
// goes on after, so only a passing failure has it asked again. check says what is wrong
// with the file.
func (p *player) loadMedia(ctx context.Context, t *track, uri string, check func([]byte) error, goesOn bool) error {
	return retrying(ctx, func(err error) bool { return !goesOn || passing(err) }, func() error {
		body, err := p.load(ctx, resolve(t.address, uri))
		if err == nil {
			err = check(body)
		}
		return err
	})
}

// loadPiece fetches a piece, and the init file when it is the first that needs it. hls.js
// asks for that side by side with a segment, but has it before it asks for a part. missed
// is why there is no piece, and err what the stream can't go on after: that ends the other
// request too.
func (p *player) loadPiece(ctx context.Context, t *track, l listed, goesOn bool) (missed, err error) {
	both, within := errgroup.WithContext(ctx)
	if l.init != "" && !t.inits[l.init] {
		t.inits[l.init] = true
		load := func() error {
			if err := p.loadMedia(within, t, l.init, t.checkInit, false); err != nil {
				return fmt.Errorf("init file: %w", err)
			}
			return nil
		}
		if l.part < 0 {
			both.Go(load)
		} else if err := load(); err != nil {
			return nil, err
		}
	}
	both.Go(func() error {
		if err := p.loadMedia(within, t, l.uri, t.checkPiece, goesOn); err != nil {
			missed = fmt.Errorf("segment: %w", err)
		}
		if gone(missed) {
			return missed
		}
		return nil
	})
	err = both.Wait()
	return missed, err
}

// checkPiece says why a player shows nothing of a file: it has nothing of the track in
// it, or is the first of the picture's and does not begin with a keyframe.
func (t *track) checkPiece(body []byte) error {
	media, keyed := false, false
	if bytes.HasPrefix(body, []byte{packetSync}) {
		media, keyed = inPackets(body, t.picture)
	} else if traf := box(box(body, "moof"), "traf"); len(traf) > 0 {
		media, keyed = len(box(body, "mdat")) > 0, inFragment(traf)
	}
	switch {
	case !media:
		return errNoMedia
	case t.picture && t.last < 0 && !keyed:
		return errNoKey
	}
	return nil
}

// checkInit says when a file is not the init file of an MP4 with such a track.
func (t *track) checkInit(body []byte) error {
	of := "soun"
	if t.picture {
		of = "vide"
	}
	if !bytes.Contains(box(body, "moov"), []byte("hdlr"+strings.Repeat("\x00", 8)+of)) {
		return errNoMedia
	}
	return nil
}

// packetSize and packetSync are how long a packet of a transport stream is, and what it
// begins with.
const packetSize, packetSync = 188, 0x47

// inPackets reports whether a transport stream has its program table and, after that,
// the beginning of a picture, or else of some sound, and whether the first can be decoded
// without what was before it.
func inPackets(body []byte, picture bool) (media, keyed bool) {
	table := false
	for ; len(body) >= packetSize && body[0] == packetSync; body = body[packetSize:] {
		table = table || body[1]&0x1F == 0 && body[2] == 0
		payload := body[4:packetSize]
		if body[3]&0x20 != 0 { // an adaptation field, with its length and flags, goes before it
			keyed = payload[0] > 0 && payload[1]&0x40 != 0
			payload = payload[min(1+int(payload[0]), len(payload)):]
		} else {
			keyed = false
		}
		begins := body[1]&0x40 != 0 && len(payload) > 3 && bytes.HasPrefix(payload, []byte{0, 0, 1})
		if !table || !begins {
			continue
		}
		if isPicture := payload[3]>>4 == 0xE; isPicture == picture {
			return true, keyed
		}
	}
	return false, false
}

// inFragment reports whether the first sample of a track's fragment can be decoded
// without what was before it. Its flags say so: the sample's own, or else what the
// fragment has for all.
func inFragment(traf []byte) bool {
	run, head := box(traf, "trun"), box(traf, "tfhd")
	// Which fields a box has is in its flags. Each is 4 bytes, but for one of 8.
	fields := func(of uint32) int { return 4 * bits.OnesCount32(of) }
	number := func(b []byte, at int) uint32 {
		if len(b) < at+4 {
			return math.MaxUint32
		}
		return binary.BigEndian.Uint32(b[at:])
	}
	const dependent = 0x10000
	switch has, all := number(run, 0), number(head, 0); {
	case has&0x4 != 0: // the first sample's
		return number(run, 8+fields(has&0x1))&dependent == 0
	case has&0x400 != 0: // each sample's, after its duration and its size
		return number(run, 8+fields(has&0x301))&dependent == 0
	default:
		return number(head, 8+fields(all&0x1)+fields(all&0x1B))&dependent == 0
	}
}

// box is what is in the first box of that name of an MP4, or of a box of one.
func box(body []byte, name string) []byte {
	for len(body) >= 8 {
		size := int64(binary.BigEndian.Uint32(body))
		if size < 8 || size > int64(len(body)) {
			return nil
		}
		if string(body[4:8]) == name {
			return body[8:size]
		}
		body = body[size:]
	}
	return nil
}

func (p *player) loadMaster(ctx context.Context) error {
	var body []byte
	err := retrying(ctx, passing, func() (err error) {
		body, err = p.load(ctx, p.master)
		return err
	})
	if err != nil {
		return fmt.Errorf("master: %w", err)
	}
	// A new timeline goes on from what was shown.
	fresh := func(picture bool) track {
		return track{picture: picture, inits: map[string]bool{}, loaded: p.played, last: -1, parted: true}
	}
	p.mu.Lock()
	p.video, p.sound = fresh(true), fresh(false)
	p.list, p.low = mediaPlaylist{}, p.parts
	p.mu.Unlock()
	seen := make(chan struct{})
	p.seen, p.see = seen, sync.OnceFunc(func() { close(seen) })
	for line := range strings.SplitSeq(string(body), "\n") {
		line = strings.TrimSpace(line)
		media, isMedia := strings.CutPrefix(line, "#EXT-X-MEDIA:")
		switch {
		case isMedia && attribute(media, "TYPE") == "AUDIO" && attribute(media, "URI") != "":
			p.sound.address = resolve(p.master, attribute(media, "URI"))
		case line != "" && line[0] != '#':
			p.video.address = resolve(p.master, line)
		}
	}
	if p.video.address == "" {
		return errors.New("master names no playlist")
	}
	return nil
}

// begin is the segment hls.js starts at: the one its start falls in. That is
// where the playlist says to start, or else as far from the end as it says to
// stay, or three targets when it says neither.
func begin(m mediaPlaylist, parts bool) int64 {
	length := m.growing
	for _, s := range m.segments {
		length += s.seconds
	}
	behind := cmp.Or(m.holdBack, float64(3*m.target))
	if parts {
		behind = cmp.Or(m.partHoldBack, behind)
	}
	at := length - behind
	if m.start != nil {
		if at = *m.start; at < 0 {
			at += length
		}
	}
	end, last := 0.0, int64(0)
	for _, s := range m.segments {
		if end, last = end+s.seconds, s.seq; at < end {
			return last
		}
	}
	// The segment that is still written is only had in parts.
	if parts && m.byParts(length, at) {
		return last + 1
	}
	return last
}

// wants reports whether a piece is loaded next, and takes that it is. A segment is
// loaded in parts or whole, which hls.js decides before the first of it. One that is
// still written it takes only when it was going by parts already.
func (p *player) wants(t *track, m mediaPlaylist, l listed) bool {
	switch written := l.seq > m.segments[len(m.segments)-1].seq; {
	case l.seq < t.next:
		return false
	case l.part < 0 && l.seq == t.next && t.part > 0:
		// Its parts were loaded. This is the whole of the same.
		t.next, t.part = l.seq+1, 0
		t.parted = p.byParts(t, m, l.to, l.to)
		return false
	case l.part < 0:
		t.next, t.part = l.seq+1, 0
		return true
	case l.part == 0 && (l.seq > t.next || t.part == 0):
		t.parted = (t.parted || !written) && p.byParts(t, m, l.from, l.to)
		if !t.parted {
			return false
		}
	case l.seq != t.next || l.part != t.part:
		return false
	}
	t.next, t.part = l.seq, l.part+1
	return true
}

// byParts is the playlist's, for a track that is loaded up to at.
func (p *player) byParts(t *track, m mediaPlaylist, at, to float64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advance()
	return p.low && m.byParts(to, at-(t.loaded-p.played))
}

// goBy is the web app's LiveParts, but for a player that can't keep up with the
// parts. It looks at each playlist, and the web app every half second: after a burst
// the two load other files for that long, with wholeFrom or more in hand.
func (p *player) goBy(t *track, m mediaPlaylist) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advance()
	if !p.parts {
		return
	}
	switch ahead := p.had - p.played; {
	case p.low:
		p.low = ahead < max(m.longest+spare, wholeFrom)
	case ahead < partsBelow:
		p.low, t.parted = true, true
	}
}

// ask is the address to load the playlist from next: with what comes after the last
// it listed. The web app asks less often while it goes by whole segments. Here each
// answer is also when goBy looks.
func (t *track) ask(m mediaPlaylist) string {
	if !m.blocks {
		return t.address
	}
	join := "?"
	if strings.Contains(t.address, "?") {
		join = "&"
	}
	last := m.pieces[len(m.pieces)-1]
	switch {
	case last.part >= 0:
		return fmt.Sprintf("%s%s_HLS_msn=%d&_HLS_part=%d", t.address, join, last.seq, last.part+1)
	case len(m.pieces) > len(m.segments):
		return fmt.Sprintf("%s%s_HLS_msn=%d&_HLS_part=0", t.address, join, last.seq+1)
	}
	return fmt.Sprintf("%s%s_HLS_msn=%d", t.address, join, last.seq+1)
}

// play loads both tracks, through every timeline the server sets up, until the
// watch is over.
func (p *player) play(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	p.over = func() { cancel(errWatched) }
	p.dark = time.AfterFunc(pictureIn, func() { cancel(errDark) })
	defer p.dark.Stop()
	var err error
	var reloads []time.Time
	for {
		if err = p.loadMaster(ctx); err != nil {
			break
		}
		if p.out.Master == 0 {
			p.out.Master = p.since(time.Now())
		}
		tracks, inEpoch := errgroup.WithContext(ctx)
		tracks.Go(func() error { return p.follow(inEpoch, &p.video) })
		if p.sound.address != "" {
			tracks.Go(func() error { return p.follow(inEpoch, &p.sound) })
		}
		if err = tracks.Wait(); !errors.Is(err, errRetired) {
			break
		}
		reloads = slices.DeleteFunc(reloads, func(at time.Time) bool { return time.Since(at) >= reloadSpan })
		if len(reloads) == reloadsInSpan {
			break
		}
		reloads = append(reloads, time.Now())
		p.out.Restarts++
		// What was loaded of the old timeline goes with it.
		p.mu.Lock()
		now := p.advance()
		p.had, p.held = p.played, false
		if p.out.Moving > 0 && p.dry.IsZero() {
			p.dry = now
		}
		p.mu.Unlock()
	}
	switch why := context.Cause(ctx); {
	case errors.Is(why, errWatched):
		err = nil // what was still asked for is cut off, and did not fail
	case errors.Is(why, errDark):
		err = why
	}
	p.finish()
	return err
}

// follow plays one track in its own time: it keeps up with the playlist and loads what that
// lists, side by side as hls.js does. It returns when either can't go on, or when ctx ends.
func (p *player) follow(ctx context.Context, t *track) error {
	newest := make(chan mediaPlaylist, 1)
	both, ctx := errgroup.WithContext(ctx)
	both.Go(func() error { return p.reload(ctx, t, newest) })
	both.Go(func() error { return p.loadListed(ctx, t, newest) })
	return both.Wait()
}

// reload keeps the newest playlist of a track in newest.
func (p *player) reload(ctx context.Context, t *track, newest chan mediaPlaylist) error {
	before := listed{seq: -1}
	for address := t.address; ; {
		var asked time.Time
		var m mediaPlaylist
		// hls.js asks for a playlist again whatever the failure, without having it
		// held, and takes one that lists no whole segment for a failure, parts or not.
		err := retrying(ctx, always, func() error {
			asked = time.Now()
			body, err := p.load(ctx, address)
			address = t.address
			if m = parseMedia(body); err == nil && len(m.segments) == 0 {
				err = errNoWhole
			}
			return err
		})
		if err != nil {
			return fmt.Errorf("playlist: %w", err)
		}
		if t == &p.video {
			p.mu.Lock()
			p.advance()
			p.list = m
			if p.out.Media == 0 {
				p.out.Media, p.out.Listed, p.out.Target = p.since(time.Now()), len(m.segments), m.target
			}
			p.mu.Unlock()
		}
		select {
		case <-newest: // nobody took it
		default:
		}
		newest <- m
		address = t.ask(m)
		// hls.js's computeReloadInterval: the target duration, the last segment's when
		// that is shorter and the picture within four targets of live, half when nothing
		// was new. A server that holds the playlist until there is more is asked at once.
		wait, last := seconds(float64(m.target)), m.pieces[len(m.pieces)-1]
		if last.seq == before.seq && last.part == before.part {
			wait /= 2
		} else if last.seconds > 0 && last.seconds < float64(m.target) && p.behind(m) < float64(4*m.target) {
			wait = seconds(last.seconds)
		}
		if m.blocks {
			wait = 0
		}
		before = last
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait - time.Since(asked)):
		}
	}
}

// behind is how many seconds the picture is from the end of a playlist: from its start, as
// hls.js counts too, while nothing is loaded.
func (p *player) behind(m mediaPlaylist) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.advance()
	return p.fromEnd(m)
}

// fromEnd is behind, of a clock that is up to date: what is loaded, and what is listed
// after that. mu is held.
func (p *player) fromEnd(m mediaPlaylist) float64 {
	t, whole := &p.video, int64(-1)
	end := t.loaded - p.played
	for _, s := range m.segments {
		whole = s.seq
		if s.seq > t.last {
			end += s.seconds
		}
	}
	for _, l := range m.pieces {
		rest := l.seq == t.last && l.part > t.lastPart
		written := l.seq > t.last && l.seq > whole
		if l.part >= 0 && (rest || written) {
			end += l.seconds
		}
	}
	return end
}

// loadListed loads what the newest playlist of a track lists.
func (p *player) loadListed(ctx context.Context, t *track, newest <-chan mediaPlaylist) error {
	if t != &p.video {
		select {
		case <-p.seen:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	got := false // whether any of it is loaded
	for first := true; ; first = false {
		var m mediaPlaylist
		select {
		case m = <-newest:
		case <-ctx.Done():
			return ctx.Err()
		}
		if first {
			if t == &p.video {
				p.first = begin(m, p.parts)
			}
			t.next = p.first
		}
		p.goBy(t, m)
		for _, piece := range m.pieces {
			if !p.wants(t, m, piece) {
				continue
			}
			goesOn := piece.seq < m.segments[len(m.segments)-1].seq
			missed, err := p.loadPiece(ctx, t, piece, goesOn)
			if err != nil {
				return err
			}
			if missed != nil {
				// The first piece is not skipped: the next may not begin with a
				// keyframe, and hls.js then never shows a picture.
				if !goesOn || !got || ctx.Err() != nil {
					return missed
				}
				p.mu.Lock()
				p.out.Error = missed.Error()
				p.mu.Unlock()
				continue
			}
			got = true
			p.took(t, piece)
			if t == &p.video {
				p.out.First = cmp.Or(p.out.First, piece.seconds)
				p.see()
			}
		}
	}
}

// took counts a piece as loaded. The first picture is there when the first of
// each track is, and the watch ends so long after it.
func (p *player) took(t *track, l listed) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.advance()
	t.loaded, t.last, t.lastPart = t.loaded+l.seconds, l.seq, l.part
	if l.part < 0 {
		t.lastPart = allParts
	}
	p.had = p.video.loaded
	if p.sound.address != "" {
		p.had = min(p.had, p.sound.loaded)
	}
	switch {
	case p.had <= p.played:
	case p.began.IsZero():
		p.began, p.moved, p.end = now, now, now.Add(p.watch)
		p.out.Picture = p.since(now)
		p.dark.Stop()
		time.AfterFunc(p.watch, p.over)
	case p.out.Moving == 0:
		p.moved = now
	case !p.dry.IsZero() && !p.waits(now):
		p.goOn(now)
	}
}

// waits reports whether the picture stands still although some of it came. mu is held.
func (p *player) waits(now time.Time) bool {
	return p.held && p.had-p.played < refillTo && now.Sub(p.dry) < refillLimit
}

// goOn ends the stall. mu is held.
func (p *player) goOn(at time.Time) {
	p.stalled(at)
	if p.held {
		p.nudged = 0
	}
	p.paced = at
	p.dry, p.held, p.moved = time.Time{}, false, at
}

// stalled counts the stall that is over now. mu is held.
func (p *player) stalled(now time.Time) {
	if stood := now.Sub(p.dry); stood >= stallCounts {
		p.out.Stalls++
		p.out.Stalled += millis(stood)
		p.stopped = p.dry
	}
}

// advance moves the clock to now, or to the end of the watch when that has
// passed, and returns which. mu is held.
func (p *player) advance() time.Time {
	now := time.Now()
	if !p.end.IsZero() && now.After(p.end) {
		now = p.end
	}
	if over := p.dry.Add(refillLimit); p.held && p.had > p.played && !now.Before(over) {
		p.goOn(over)
	}
	if p.began.IsZero() || !p.dry.IsZero() {
		return now
	}
	if p.out.Moving == 0 {
		from := p.began
		if p.parts {
			from = from.Add(startHold)
		}
		if p.had >= startEnough && p.moved.Before(from) {
			from = p.moved
		}
		if now.Before(from) {
			return now
		}
		p.moved = from
		p.out.Moving = p.since(from)
	}
	for p.moved.Before(now) && p.dry.IsZero() {
		if !p.moved.Before(p.paced) {
			p.pace()
			p.paced = p.moved.Add(paceEvery)
		}
		step, rate := min(now.Sub(p.moved), p.paced.Sub(p.moved)), 1+p.nudged
		p.played, p.moved = p.played+step.Seconds()*rate, p.moved.Add(step)
		if p.played > p.had {
			// It ran dry when what it had was shown.
			p.dry = p.moved.Add(-seconds((p.played - p.had) / rate))
			p.played = p.had
			p.held = !p.stopped.IsZero() && p.dry.Sub(p.stopped) <= againWithin
		}
	}
	return now
}

// pace sets how fast the picture plays: a little slower close to the playlist's end with
// little in hand, or while it goes by parts, and a little faster far from it. The distances
// are those of the web app's liveFollow, which grow with the segments. mu is held.
func (p *player) pace() {
	long := max(p.list.longest, 2)
	usual := 3 * long
	delay := usual
	if start := p.list.start; start != nil && *start != 0 {
		delay = max(long+1, -*start)
	}
	slowBelow := delay - long - 0.5
	slowUntil := slowBelow + max(3, long+1)
	fastAbove := max(12, delay+long+2+max(0, delay-usual))
	fastUntil := fastAbove - max(3.5, long+1.5)

	behind, ahead := p.fromEnd(p.list), p.had-p.played
	switch {
	case p.nudged < 0:
		if behind >= slowUntil {
			p.nudged = 0
		}
	case p.nudged > 0:
		if behind <= fastUntil {
			p.nudged = 0
		}
	case behind < slowBelow && ahead < max(1.5, long/2), p.low && behind < fastUntil:
		p.nudged = -nudge
	case behind > fastAbove:
		p.nudged = nudge
	}
}

// finish counts what the clock has still to count.
func (p *player) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now := p.advance(); !p.dry.IsZero() {
		p.stalled(now)
	}
}

func seconds(n float64) time.Duration { return time.Duration(n * float64(time.Second)) }
