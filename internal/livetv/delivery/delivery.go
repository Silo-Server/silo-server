package delivery

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// answer is a delivery refusal: its status, and the name the route writes
// its problem document for (livetv.DeliveryRefusalHeader).
type answer int

const (
	// answerNotFound: the path, the grant or the segment name is unknown.
	answerNotFound answer = iota
	// answerSessionEnded: the session ended, expired, or its ingest is gone.
	answerSessionEnded
	// answerEpochRetired: the epoch named was retired; the player loads the
	// master playlist again.
	answerEpochRetired
	// answerStarting: the channel is starting, or starting again after its
	// stream changed.
	answerStarting
	// answerUnavailable: the fetch could not be checked or read.
	answerUnavailable
	// answerBusy: the session has as many segment fetches in flight as it
	// may.
	answerBusy
)

func (a answer) status() int {
	switch a {
	case answerSessionEnded, answerEpochRetired:
		return http.StatusGone
	case answerStarting, answerUnavailable, answerBusy:
		return http.StatusServiceUnavailable
	}
	return http.StatusNotFound
}

func (a answer) refusal() string {
	switch a {
	case answerSessionEnded:
		return livetv.RefusalSessionEnded
	case answerEpochRetired:
		return livetv.RefusalEpochRetired
	case answerStarting:
		return livetv.RefusalStarting
	case answerUnavailable:
		return livetv.RefusalCheckUnavailable
	case answerBusy:
		return livetv.RefusalBusy
	}
	return livetv.RefusalNotFound
}

// initPrefix begins the name of an init file, which MP4 segments are read
// after.
const initPrefix = "init_"

// MaxSegmentName bounds a segment name; longer is unknown.
const MaxSegmentName = 64

// MaxSegmentFetches bounds a session's segment fetches in flight at once.
// Where the sound is apart, hls.js reaches four and AVPlayer five, both after
// a jump. One past the bound is answered 503 to try again, so a grant held by
// many, or a client that opens fetch after fetch and reads none, cannot hold
// more than this many of the server's connections and segment files.
const MaxSegmentFetches = 6

// DefaultSegmentWriteTimeout bounds the writing of one segment: many times
// what a segment of a few seconds takes on any link that can play it, and
// far less than the server's write timeout, so a player that stops reading
// does not hold a connection and a segment file (which the sweeper may have
// unlinked, and whose space is then kept) for minutes.
const DefaultSegmentWriteTimeout = 30 * time.Second

var _ livetv.Delivery = (*Handler)(nil)

// Handler is livetv.Delivery: the three delivery paths.
//
//	GET {prefix}{grant}/master.m3u8
//	GET {prefix}{grant}/e/{epoch}/index.m3u8
//	GET {prefix}{grant}/e/{epoch}/{segment}
//	GET {prefix}{grant}/stream.ts                 (stream.go)
//
// An H.265 copy's sound is at the same places under other names
// (livetv.SoundPlaylist), and is served just as its picture is.
//
// The path is read from the request's decoded path, element by element, so
// an encoded slash makes an extra element and the path unknown. The grant is
// verified first and the fetch checked (Guard) before anything of the
// rendition is read. A segment is served only when its name is one the
// session's own media playlist lists now: a name never reaches the
// rendition otherwise, and a profile held to the live edge cannot fetch
// what lies behind its window. The rendition then opens it by that name
// alone (Rendition.OpenSegment); nothing of the request reaches the file
// system.
//
// Answers:
//
//	200   the playlist (Content-Length set) or the segment (ranges, HEAD)
//	404   path, grant, epoch number or segment name unknown; a segment that
//	      left the session's window or is not written yet
//	410   session ended, expired or its ingest gone (any path); epoch
//	      retired (media playlist or segment): load the master again
//	503   master while the channel starts or starts again, with
//	      Retry-After; a fetch that could not be checked, with Retry-After,
//	      ending nothing; a segment fetch past the session's
//	      MaxSegmentFetches in flight, with Retry-After
//
// A segment is written within SegmentWriteTimeout, after which a player
// that stopped reading is let go.
//
// Every answer, refusals included, carries livetv.DeliveryCache: nothing
// of a session is kept by a cache, a miss included. A refusal is named in
// livetv.DeliveryRefusalHeader with no body; the route writes its problem
// document, so it is counted and logged with its error code.
type Handler struct {
	Grants livetv.Grants
	Guard  livetv.FetchGuard
	// Parts is read on each fetch for the Hub.
	Parts *livetv.Parts
	// SegmentWriteTimeout bounds the writing of one segment;
	// DefaultSegmentWriteTimeout when 0.
	SegmentWriteTimeout time.Duration

	warned atomic.Int64

	mu       sync.Mutex
	inFlight map[string]int // segment fetches by session id
	held     map[string]int // playlist requests that wait for more, by session id
	// shown is the oldest segment of the last media playlists each session
	// was given (shownPlaylist).
	shown     map[playlistOf]shownPlaylist
	nextSweep time.Time
}

// playlistOf is one of a session's media playlists. A player reads that of a
// copy's sound and that of its picture at different times.
type playlistOf struct {
	session string
	sound   bool
}

// shownPlaylist is the oldest segment of a session's last media playlist,
// in its epoch and its window. A segment that left the window since, but
// was in that playlist, is still served while the rendition keeps it (its
// grace, for a player that still holds that playlist). A session whose
// window changed since is held to the new one at once.
type shownPlaylist struct {
	epoch, first int64
	window       time.Duration
	at           time.Time
}

// shownFor is how long a session's last playlist is remembered: longer
// than the packager keeps a segment that left it (three target durations).
const shownFor = time.Minute

// remember notes the oldest segment of a media playlist given to a session.
func (h *Handler) remember(session livetv.Session, epoch int64, sound bool, body []byte) {
	first, ok := firstSegment(body)
	if !ok {
		return
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shown == nil {
		h.shown = map[playlistOf]shownPlaylist{}
	}
	// wasShown checks expiry on every read. Limit cleanup to one sweep
	// per retention window regardless of how many viewers poll.
	if !now.Before(h.nextSweep) {
		h.nextSweep = now.Add(shownFor)
		for of, s := range h.shown {
			if now.Sub(s.at) > shownFor {
				delete(h.shown, of)
			}
		}
	}
	h.shown[playlistOf{session.ID, sound}] = shownPlaylist{epoch: epoch, first: first, window: session.Timeshift, at: now}
}

// wasShown reports that a segment no longer in the window was in the last
// media playlist of its kind the session was given, in the same epoch and
// window.
func (h *Handler) wasShown(session livetv.Session, epoch int64, sound bool, name string) bool {
	seq, ok := segmentSequence(name)
	if !ok {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.shown[playlistOf{session.ID, sound}]
	return ok && s.epoch == epoch && s.window == session.Timeshift && time.Since(s.at) <= shownFor && seq >= s.first
}

// firstSegment is the number in the name of a media playlist's first segment. The
// playlist of a player that takes parts counts its own way.
func firstSegment(body []byte) (int64, bool) {
	for line := range bytes.Lines(body) {
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] != '#' {
			name := string(line)
			if picture, sound := livetv.SoundOf(name); sound {
				name = picture
			}
			return segmentSequence(name)
		}
	}
	return 0, false
}

// hinted waits for a part that the session's playlist said comes next.
func hinted(ctx context.Context, rendition livetv.Rendition, epoch int64, name string) bool {
	quick, ok := rendition.(livetv.QuickRendition)
	return ok && isPart(name) && quick.AwaitPart(ctx, epoch, name)
}

// partPrefix begins the name of a part of a segment (part_000001_02.ts).
const partPrefix = "part_"

func isPart(name string) bool { return strings.HasPrefix(name, partPrefix) }

// segmentSequence is the number in a segment's name (seg_000001.ts, or .m4s),
// or of the segment a part belongs to.
func segmentSequence(name string) (int64, bool) {
	name, extension, _ := strings.Cut(name, ".")
	if extension != "ts" && extension != "m4s" {
		return 0, false
	}
	kind, digits, _ := strings.Cut(name, "_")
	switch kind {
	case "seg":
	case "part":
		digits, _, _ = strings.Cut(digits, "_")
	default:
		return 0, false
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	return n, err == nil
}

// enter takes one of a session's segment fetches, or reports that all of
// them are taken.
func (h *Handler) enter(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inFlight[sessionID] >= MaxSegmentFetches {
		return false
	}
	if h.inFlight == nil {
		h.inFlight = map[string]int{}
	}
	h.inFlight[sessionID]++
	return true
}

func (h *Handler) leave(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.inFlight[sessionID]--; h.inFlight[sessionID] <= 0 {
		delete(h.inFlight, sessionID)
	}
}

// hold takes one of the playlist requests that a session may have waiting for more
// (maxHeld), or reports that all of them are taken: another is answered at once.
func (h *Handler) hold(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[sessionID] >= maxHeld {
		return false
	}
	if h.held == nil {
		h.held = map[string]int{}
	}
	h.held[sessionID]++
	return true
}

func (h *Handler) release(sessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held[sessionID]--; h.held[sessionID] <= 0 {
		delete(h.held, sessionID)
	}
}

// maxHeld is more than a player has: one for its picture and one for its sound, and
// those of a connection it has just left.
const maxHeld = 4

// request is a delivery path, parsed.
type request struct {
	grant   string
	master  bool
	stream  bool
	epoch   int64
	sound   bool   // the media playlist of a copy's sound
	segment string // empty for a media playlist
}

// parse reads a delivery path. Anything that is not exactly one of the
// three shapes is not one.
func parse(path string) (request, bool) {
	rest, ok := strings.CutPrefix(path, livetv.DeliveryPrefix)
	if !ok {
		return request{}, false
	}
	grant, rest, ok := strings.Cut(rest, "/")
	if !ok || grant == "" || len(grant) > MaxGrantLen {
		return request{}, false
	}
	if rest == livetv.MasterName {
		return request{grant: grant, master: true}, true
	}
	if rest == livetv.StreamName {
		return request{grant: grant, stream: true}, true
	}
	rest, ok = strings.CutPrefix(rest, "e/")
	if !ok {
		return request{}, false
	}
	number, name, ok := strings.Cut(rest, "/")
	if !ok {
		return request{}, false
	}
	epoch, ok := parseEpoch(number)
	if !ok || !validName(name) {
		return request{}, false
	}
	out := request{grant: grant, epoch: epoch}
	switch name {
	case livetv.MediaName:
	case livetv.SoundName:
		out.sound = true
	default:
		out.segment = name
	}
	return out, true
}

// parseEpoch reads an epoch: 1 to 19 decimal digits, above zero, with no
// leading zero, so that one epoch has one spelling.
func parseEpoch(s string) (int64, bool) {
	if s == "" || len(s) > 19 || s[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// validName is a file name of letters, digits, '_', '-' and '.', not
// starting with a dot.
func validName(name string) bool {
	if name == "" || len(name) > MaxSegmentName || name[0] == '.' {
		return false
	}
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// listed reports whether name is a URI line of a media playlist, or a part that
// is there. One that is only hinted at is still to come.
func listed(playlist []byte, name string) bool {
	part, uri := []byte("#EXT-X-PART:"), []byte(`,URI="`+name+`"`)
	for len(playlist) > 0 {
		line := playlist
		if i := bytes.IndexByte(playlist, '\n'); i >= 0 {
			line, playlist = playlist[:i], playlist[i+1:]
		} else {
			playlist = nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == len(name) && string(line) == name || isPart(name) && bytes.HasPrefix(line, part) && bytes.Contains(line, uri) {
			return true
		}
	}
	return false
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", livetv.DeliveryCache)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		header.Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	req, ok := parse(r.URL.Path)
	// An escaped slash makes one element of the request's path two once
	// decoded: such a path is not a delivery path, whatever it decodes to.
	if ok && r.URL.RawPath != "" && strings.Count(r.URL.EscapedPath(), "/") != strings.Count(r.URL.Path, "/") {
		ok = false
	}
	if !ok || h.Grants == nil || h.Guard == nil {
		h.refuse(w, r, answerNotFound)
		return
	}
	sessionID, err := h.Grants.Verify(req.grant)
	if err != nil {
		h.refuse(w, r, answerNotFound)
		return
	}
	session, err := h.Guard.Authorize(r.Context(), sessionID)
	switch {
	case errors.Is(err, livetv.ErrCheckUnavailable):
		h.warn(r.Context(), "check", sessionID, err)
		h.refuse(w, r, answerUnavailable)
		return
	case err != nil:
		// ErrSessionEnded, and anything else a guard refuses with.
		h.refuse(w, r, answerSessionEnded)
		return
	}
	var hub livetv.Hub
	if h.Parts != nil {
		hub = h.Parts.Hub
	}
	if hub == nil || session.IngestID == "" {
		// Not attached yet: the start has reserved the session and not
		// joined the channel.
		h.refuse(w, r, answerStarting)
		return
	}
	if session.Direct != req.stream {
		h.refuse(w, r, answerNotFound)
		return
	}
	if req.stream {
		h.stream(w, r, hub, session)
		return
	}
	var rendition livetv.Rendition
	var refusal answer
	var refused bool
	if req.master && session.Quick && h.hold(session.ID) {
		awaitBegun(r.Context(), hub, session)
		h.release(session.ID)
		session, rendition, refusal, refused = h.afterHold(r.Context(), hub, session, nil)
	} else {
		rendition, refusal, refused = h.renditionOf(r.Context(), hub, session, req.master)
	}
	if refused {
		h.refuse(w, r, refusal)
		return
	}
	switch {
	case req.master:
		h.master(w, r, rendition, session)
	case req.segment == "":
		h.media(w, r, hub, rendition, req, session)
	default:
		h.segment(w, r, hub, rendition, req, session)
	}
}

// afterHold is a session, and what it watches, once a request of its was held, or why it
// is refused now. It can have ended meanwhile, on a channel that others watch, or its
// viewer may look back less far than when they asked. on is what the request waited on,
// nil for a master playlist: a session that was moved off it loads the master again.
func (h *Handler) afterHold(ctx context.Context, hub livetv.Hub, asked livetv.Session, on livetv.Rendition) (session livetv.Session, rendition livetv.Rendition, refusal answer, refused bool) {
	session, err := h.Guard.Recheck(ctx, asked.ID)
	switch {
	case errors.Is(err, livetv.ErrCheckUnavailable):
		h.warn(ctx, "check", asked.ID, err)
		return asked, nil, answerUnavailable, true
	case err != nil:
		return asked, nil, answerSessionEnded, true
	}
	rendition, refusal, refused = h.renditionOf(ctx, hub, session, on == nil)
	if !refused && on != nil && rendition.ID() != on.ID() {
		return session, nil, answerEpochRetired, true
	}
	return session, rendition, refusal, refused
}

// renditionOf is what a session watches now, or why it is refused.
func (h *Handler) renditionOf(ctx context.Context, hub livetv.Hub, session livetv.Session, master bool) (rendition livetv.Rendition, refusal answer, refused bool) {
	rendition, err := hub.SessionRendition(session.ID)
	switch {
	case err == nil:
		return rendition, 0, false
	case errors.Is(err, livetv.ErrOutputStarting) && !master:
		// The player's address is of the output it was moved from. It loads
		// the master again, which says to wait.
		return nil, answerEpochRetired, true
	case errors.Is(err, livetv.ErrOutputStarting):
		return nil, answerStarting, true
	case errors.Is(err, livetv.ErrIngestEnded):
		return nil, answerSessionEnded, true
	}
	h.warn(ctx, "channel", session.ID, err)
	return nil, answerUnavailable, true
}

const (
	// masterWait is how long the master playlist of a player that takes parts is
	// held for a stream that is being set up. hls.js would ask again after half a
	// second, then one, then two, and stand still for most of that.
	masterWait = livetv.QuickWait
	masterPoll = 50 * time.Millisecond
)

// awaitBegun waits until the session's player can begin on the channel, the
// session is over, or masterWait is.
func awaitBegun(ctx context.Context, hub livetv.Hub, session livetv.Session) {
	ctx, cancel := context.WithTimeout(ctx, masterWait)
	defer cancel()
	poll := time.NewTicker(masterPoll)
	defer poll.Stop()
	for {
		rendition, err := hub.SessionRendition(session.ID)
		if err != nil && !errors.Is(err, livetv.ErrOutputStarting) || err == nil && begun(rendition, session) && session.Master(rendition) != nil {
			return
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			return
		}
	}
}

// begun reports whether a session's player can begin on a rendition now.
func begun(rendition livetv.Rendition, session livetv.Session) bool {
	select {
	case <-rendition.Done():
		return false
	default:
	}
	select {
	case <-session.BeginsOn(rendition):
		return true
	default:
		return false
	}
}

// master answers the master playlist once the rendition is ready, has
// written its first segment and has not ended. A rendition that ended while
// the session lives is one the hub is replacing (its stream changed): the
// player asks again.
func (h *Handler) master(w http.ResponseWriter, r *http.Request, rendition livetv.Rendition, session livetv.Session) {
	var body []byte
	if begun(rendition, session) {
		body = session.Master(rendition)
	}
	if body == nil {
		h.refuse(w, r, answerStarting)
		return
	}
	// Without the media playlist, which the player loads next, there is no
	// start position to name. One with parts says its own hold-back.
	inParts := session.Quick && livetv.InParts(rendition)
	if playlist, err := session.Playlist(r.Context(), rendition, rendition.Epoch(), livetv.Await{}); err == nil && !inParts {
		body = livetv.HoldBackAt(body, playlist.StartOffset)
	}
	writePlaylist(w, r, body)
}

func (h *Handler) media(w http.ResponseWriter, r *http.Request, hub livetv.Hub, rendition livetv.Rendition, req request, session livetv.Session) {
	at := livetv.AwaitOf(r.URL.Query())
	if at.Set {
		if h.hold(session.ID) {
			defer h.release(session.ID)
		} else {
			at = livetv.Await{}
		}
	}
	playlist, err := session.Playlist(r.Context(), rendition, req.epoch, at)
	if at.Set {
		now, _, refusal, refused := h.afterHold(r.Context(), hub, session, rendition)
		if refused {
			h.refuse(w, r, refusal)
			return
		}
		if now.Timeshift != session.Timeshift && err == nil {
			playlist, err = now.Playlist(r.Context(), rendition, req.epoch, livetv.Await{})
		}
		session = now
	}
	if answer, failed := h.readFailed(r.Context(), session.ID, err); failed {
		h.refuse(w, r, answer)
		return
	}
	h.remember(session, req.epoch, req.sound, playlist.Body)
	body := livetv.WithHoldBack(playlist.Body, r.URL.Query())
	if req.sound {
		body = livetv.SoundPlaylist(body)
	}
	writePlaylist(w, r, body)
}

func (h *Handler) segment(w http.ResponseWriter, r *http.Request, hub livetv.Hub, rendition livetv.Rendition, req request, session livetv.Session) {
	if !h.enter(session.ID) {
		h.refuse(w, r, answerBusy)
		return
	}
	defer h.leave(session.ID)
	playlist, err := session.Listing(r.Context(), rendition, req.epoch)
	if answer, failed := h.readFailed(r.Context(), session.ID, err); failed {
		h.refuse(w, r, answer)
		return
	}
	// An init file holds no picture, so a session's window does not bound it.
	// The rendition knows the ones it has.
	// Sound is held to the window by the picture it belongs to.
	name := req.segment
	picture, sound := livetv.SoundOf(name)
	if sound {
		name = picture
	}
	init := strings.HasPrefix(name, initPrefix)
	// Parts are for the players that are given them, whatever the rendition has.
	takesParts := session.Quick && livetv.InParts(rendition)
	if isPart(name) && !takesParts {
		h.refuse(w, r, answerNotFound)
		return
	}
	if !init && !listed(playlist.Body, name) {
		came := hinted(r.Context(), rendition, req.epoch, name)
		// It can have been waited for, also when it didn't come.
		now, _, refusal, refused := h.afterHold(r.Context(), hub, session, rendition)
		if refused {
			h.refuse(w, r, refusal)
			return
		}
		session = now
		if !came && !h.wasShown(session, req.epoch, sound, name) {
			h.refuse(w, r, answerNotFound)
			return
		}
	}
	segment, err := rendition.OpenSegment(r.Context(), req.epoch, req.segment)
	if answer, failed := h.readFailed(r.Context(), session.ID, err); failed {
		h.refuse(w, r, answer)
		return
	}
	defer func() { _ = segment.Close() }()
	w.Header().Set("Content-Type", segment.ContentType)
	timeout := h.SegmentWriteTimeout
	if timeout <= 0 {
		timeout = DefaultSegmentWriteTimeout
	}
	// The deadline stays set for the rest of this response, including what
	// the server flushes after the handler returns: clearing it would leave
	// that flush with no bound at all, the server's own write timeout
	// included. A kept-alive connection's next request is not held to it:
	// the API listener sets its write timeout again for every request it
	// reads, as library playback's rolling deadline relies on too. A writer
	// that cannot set one (an HTTP/3 stream) keeps the server's.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout))
	// Ranges, HEAD and conditional requests; no Last-Modified, since a
	// segment's time says nothing a player needs. The reader itself, and not the
	// Segment around it, is what the server can send as a file (keepCache).
	http.ServeContent(keepCache{w}, r, "", time.Time{}, segment.ReadSeekCloser)
}

// keepCache puts the delivery Cache-Control back on an answer
// http.ServeContent writes as an error (416 for a range past the end),
// which clears it.
type keepCache struct{ http.ResponseWriter }

func (k keepCache) WriteHeader(status int) {
	k.Header().Set("Cache-Control", livetv.DeliveryCache)
	k.ResponseWriter.WriteHeader(status)
}

func (k keepCache) Unwrap() http.ResponseWriter { return k.ResponseWriter }

// ReadFrom keeps the server's own copy from a file (sendfile) for a segment
// on disk, which wrapping would otherwise hide.
func (k keepCache) ReadFrom(src io.Reader) (int64, error) {
	if from, ok := k.ResponseWriter.(io.ReaderFrom); ok {
		return from.ReadFrom(src)
	}
	return io.Copy(k.ResponseWriter, src)
}

// readFailed maps a rendition read's error to its answer.
func (h *Handler) readFailed(ctx context.Context, sessionID string, err error) (answer, bool) {
	switch {
	case err == nil:
		return 0, false
	case errors.Is(err, livetv.ErrEpochRetired), errors.Is(err, livetv.ErrIngestEnded):
		// An ingest that ended under a living session is one being planned
		// again, or one whose sessions are being ended: either way the
		// player loads the master, which says which.
		return answerEpochRetired, true
	case errors.Is(err, livetv.ErrNotFound):
		return answerNotFound, true
	case ctx.Err() != nil:
		// The player gave up; whatever is written reaches nobody.
		return answerUnavailable, true
	}
	h.warn(ctx, "rendition", sessionID, err)
	return answerUnavailable, true
}

func writePlaylist(w http.ResponseWriter, r *http.Request, body []byte) {
	header := w.Header()
	header.Set("Content-Type", livetv.ContentTypeHLS)
	// The playlist is whole in memory: say its length, so it never goes
	// out chunked to a player that reads playlists through a ranged reader.
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body) //nolint:gosec // G705: a playlist the server wrote, sent as HLS
	}
}

func (h *Handler) refuse(w http.ResponseWriter, _ *http.Request, a answer) {
	header := w.Header()
	if a.status() == http.StatusServiceUnavailable {
		header.Set("Retry-After", strconv.Itoa(livetv.MasterRetryAfter))
	}
	header.Set(livetv.DeliveryRefusalHeader, a.refusal())
	w.WriteHeader(a.status())
}

// warnEvery bounds the warnings of fetches that could not be checked: a
// store that is down fails every viewer's every fetch.
const warnEvery = 10 * time.Second

// warn logs a fetch answered 503 for a reason of the server's, at most once
// every warnEvery: what failed (the check, the channel, the rendition), the
// session and the error. It names the session, never the request's path or
// grant.
func (h *Handler) warn(ctx context.Context, failed, sessionID string, err error) {
	now := time.Now().UnixNano()
	last := h.warned.Load()
	if now-last < int64(warnEvery) || !h.warned.CompareAndSwap(last, now) {
		return
	}
	slog.WarnContext(ctx, "a live fetch was answered 503", "component", "tv", "failed", failed, "live_session_id", sessionID, "error", err)
}
