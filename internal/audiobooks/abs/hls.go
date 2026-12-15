package abs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// Transcoded (HLS) playback of Audiobookshelf sessions: playMethod 2.
//
// Audiobookshelf transcodes a session it cannot play directly into one HLS
// stream of the whole book (objects/Stream.js) and serves it without a token
// from /hls/{sessionId}/ (routers/HlsRouter.js): a fixed VOD playlist of
// 6-second segments named output-N.ts, written before FFmpeg starts, and the
// segments as FFmpeg writes them.
//
// Silo serves the same playlist and segment names, and produces the segments
// with native playback's transcode machinery (playback.TranscodeSession and
// TranscodeManager): segment waits, a seek restart for a segment outside the
// encoded range, the forward-buffer throttle, crash cleanup and the learned
// end of the stream. Where Audiobookshelf answers 404 for a segment it has not
// encoded and restarts FFmpeg for the client to retry, Silo waits for the
// segment, restarting FFmpeg there when it is far from what is encoded, and
// answers with it.
//
// The abs_playback_sessions row (play_method 2) is the stream's shared state,
// with the transcode node that runs it when there is one (hls_nodes.go).
// Otherwise every API server can serve any request for it: a server without
// a local transcode starts one at the requested segment, from the same
// timeline, so segments from different servers fit together. A local
// transcode is only a cache of that timeline. It ends when the session is
// closed or expires here, when a sweep finds the row closed by another
// server, or after hlsIdleTimeout without a request.

const (
	// hlsSegmentSeconds is Stream.segmentLength.
	hlsSegmentSeconds = 6
	// hlsMaxSeekBackSeconds is Stream.maxSeekBackTime: a transcode for a
	// session starts this far before its position.
	hlsMaxSeekBackSeconds = 30
	hlsPlaylistName       = "output.m3u8"
	hlsPlaylistMimeType   = "application/vnd.apple.mpegurl"
	hlsSegmentMimeType    = "video/mp2t"
	// hlsCacheControl forbids shared and private caches from storing an
	// authorized session's HLS playlist or segments.
	hlsCacheControl = "private, no-store"
	// hlsIdleTimeout ends a local transcode no request has used for this
	// long. The session stays open; its next request starts a transcode at
	// the segment it asks for.
	hlsIdleTimeout = 10 * time.Minute
	// hlsSweepInterval is how often idle transcodes and those of sessions
	// closed elsewhere are ended.
	hlsSweepInterval = time.Minute
	// hlsAudioCodec and hlsAudioBitrateKbps are the audio of a transcoded
	// book.
	hlsAudioCodec       = "aac"
	hlsAudioBitrateKbps = 128
)

// HLSRuntime is the live playback configuration transcoded playback runs
// under.
type HLSRuntime struct {
	// TranscodeEnabled false turns transcoding off for the server: every
	// session then plays directly.
	TranscodeEnabled        bool
	TranscodeDir            string
	FFmpegPath              string
	SegmentRetentionSeconds int
}

// HLSConfig turns on transcoded playback.
type HLSConfig struct {
	// Runtime returns the current configuration; it is read for every new
	// transcode, so configuration changes apply without a restart.
	Runtime func() HLSRuntime
	// ThrottleSettings reads the transcode throttle settings native
	// playback uses. Nil leaves transcodes unthrottled.
	ThrottleSettings playback.TranscodeThrottleSettings
	// Nodes runs streams on transcode nodes as native playback places them.
	// Nil runs every stream on the API servers.
	Nodes *HLSNodes
}

// HLSExecutor is where a transcoded session's stream runs: the transcode
// node with this id and URL, or the API servers when zero. MoveGen is the
// monotonic move generation recorded on the session row to fence concurrent
// recipe-card updates in Redis.
type HLSExecutor struct {
	NodeID  int
	NodeURL string
	MoveGen int
}

// Remote reports whether a transcode node runs the stream.
func (e HLSExecutor) Remote() bool { return e.NodeURL != "" }

// SameNode reports whether e and other name the same executor regardless of
// move generation.
func (e HLSExecutor) SameNode(other HLSExecutor) bool {
	return e.NodeID == other.NodeID && e.NodeURL == other.NodeURL
}

// HLSSession is a transcoded session's row with where its stream runs.
type HLSSession struct {
	ABSPlaybackSession
	Executor HLSExecutor
}

// HLSSessionStore records which /play sessions play over HLS and where
// their streams run. *audiobooks.ABSPlaybackSessionStore implements it next
// to ABSPlaybackSessionStore.
type HLSSessionStore interface {
	// SetTranscodePlaybackSession records a session as transcoded, its
	// stream run by executor.
	SetTranscodePlaybackSession(ctx context.Context, id string, executor HLSExecutor) error
	// GetTranscodePlaybackSession returns ErrNotFound for a missing session
	// and for one that plays directly.
	GetTranscodePlaybackSession(ctx context.Context, id string) (HLSSession, error)
	// MoveTranscodePlaybackSession moves an open session's stream from one
	// executor to another, only while it runs on from. moved false returns
	// where it runs instead; a closed or missing session is ErrNotFound.
	MoveTranscodePlaybackSession(ctx context.Context, id string, from, to HLSExecutor) (current HLSExecutor, moved bool, err error)
}

// hlsStreams holds this server's transcodes of HLS sessions.
type hlsStreams struct {
	tm      *playback.TranscodeManager
	runtime func() HLSRuntime
	// start starts FFmpeg; playback.StartTranscode outside tests.
	start func(context.Context, playback.TranscodeOpts) (*playback.TranscodeSession, error)
	// store is the handler's HLSSessionStore.
	store HLSSessionStore
	// nodes is nil without transcode nodes; native and throttle serve
	// streams placed on them (hls_nodes.go).
	nodes    *HLSNodes
	native   PlaybackSessionManager
	throttle playback.TranscodeThrottleSettings
	// moves single-flights this server's moves of a stream off a node.
	moves singleflight.Group

	mu sync.Mutex
	// used is when each local transcode last served a request.
	used map[string]time.Time
	// streamSig records the book file list each local transcode was started with,
	// so rescanning a book invalidates a stale concat timeline.
	streamSig map[string]string
	// startIDs records the start_id sent to a remote node when this replica
	// started the stream, so a later release only retires that start.
	startIDs map[string]hlsStartRecord
}

type hlsStartRecord struct {
	nodeURL string
	startID string
}

// EnableHLS turns on transcoded playback. Call it once, before serving
// requests. The idle sweep runs, and every local transcode is closed, when
// ctx ends; the returned channel closes once that cleanup is done.
func (h *Handler) EnableHLS(ctx context.Context, cfg HLSConfig) <-chan struct{} {
	if cfg.Runtime == nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	runtime := func() HLSRuntime {
		rt := cfg.Runtime()
		if rt.TranscodeDir == "" {
			rt.TranscodeDir = filepath.Join(os.TempDir(), "silo-transcode")
		}
		return rt
	}
	tm := playback.NewTranscodeManager()
	tm.Config = func() playback.TranscodeRuntimeConfig {
		rt := runtime()
		return playback.TranscodeRuntimeConfig{
			TranscodeDir:            rt.TranscodeDir,
			FFmpegPath:              rt.FFmpegPath,
			HWAccel:                 playback.HWAccelNone,
			SegmentRetentionSeconds: rt.SegmentRetentionSeconds,
		}
	}
	tm.StartThrottler = func(ctx context.Context, ts *playback.TranscodeSession) {
		playback.StartConfiguredTranscodeThrottler(ctx, cfg.ThrottleSettings, ts)
	}
	s := &hlsStreams{
		tm: tm, runtime: runtime, start: playback.StartTranscode,
		used: map[string]time.Time{}, streamSig: map[string]string{}, startIDs: map[string]hlsStartRecord{},
		store: h.hlsSessionStore(), native: h.deps.NativeSessions, throttle: cfg.ThrottleSettings,
	}
	if nodes := cfg.Nodes; nodes != nil && nodes.Planner != nil && nodes.Recipes != nil {
		s.nodes = nodes
		// Stops sign with each node's key and delete the stopped stream's
		// recipe card first.
		tm.NodeKeysFn = func() nodeauth.Keyring { return nodes.Keys }
		tm.NodeRecipesFn = func() playback.NodeRecipeDeleter { return nodes.Recipes }
	}
	h.hls = s

	// A close or an expiry on this server ends the session's transcode here
	// at once; the sweep covers the other servers.
	if hooks, ok := h.deps.NativeSessions.(interface {
		AddFinishHook(func(context.Context, *playback.Session))
		AddExpirationHook(func(*playback.Session))
	}); ok {
		hooks.AddFinishHook(func(_ context.Context, sess *playback.Session) { s.end(sess.ID) })
		// Off the expiry sweep's goroutine: a close waits for FFmpeg to exit.
		hooks.AddExpirationHook(func(sess *playback.Session) { go s.expire(sess) })
	}
	go s.sweep(ctx, s.store)
	return tm.StartShutdownCleanup(ctx)
}

// hlsSessionStore is the session store's HLS side, or nil.
func (h *Handler) hlsSessionStore() HLSSessionStore {
	store, _ := h.deps.PlaybackSessionStore.(HLSSessionStore)
	return store
}

// hlsPlayback decides whether a /play session plays over HLS: when
// Audiobookshelf would transcode it (absPlayTranscodes) and this server can.
// A session this server cannot transcode plays directly, as every session
// did before transcoding existed. The transcode reads the book's files as one
// FFmpeg input, which needs every file to have a duration, placing it on the
// timeline, and one audio codec, as on Audiobookshelf, whose transcode of a
// book that mixes codecs fails.
func (h *Handler) hlsPlayback(ctx context.Context, opts absPlayOptions, files []*models.MediaFile) bool {
	if len(files) == 0 || !absPlayTranscodes(opts, files) {
		return false
	}
	if h.hls == nil || h.hlsSessionStore() == nil || !h.hls.runtime().TranscodeEnabled {
		slog.DebugContext(ctx, "abs play: transcoding unavailable; playing directly", "component", "audiobooks")
		return false
	}
	codec := hlsFileCodec(files[0])
	for _, f := range files {
		if fileDuration(f) <= 0 || hlsFileCodec(f) != codec {
			slog.WarnContext(ctx, "abs play: the book's files have no duration or mix audio codecs; playing directly",
				"component", "audiobooks", "media_file_id", f.ID)
			return false
		}
	}
	return true
}

// hlsFileCodec is a file's audio codec as the catalog probed it, else its
// extension.
func hlsFileCodec(f *models.MediaFile) string {
	if codec := strings.ToLower(strings.TrimSpace(f.CodecAudio)); codec != "" {
		return codec
	}
	return strings.ToLower(filepath.Ext(f.FilePath))
}

// hlsAudioTrack is the one track of a transcoded session
// (AudioTrack.setFromStream), with Audiobookshelf's keys and nulls.
type hlsAudioTrack struct {
	Index       int     `json:"index"`
	StartOffset float64 `json:"startOffset"`
	Duration    float64 `json:"duration"`
	Title       string  `json:"title"`
	ContentURL  string  `json:"contentUrl"`
	MimeType    string  `json:"mimeType"`
	Codec       *string `json:"codec"`
	Metadata    any     `json:"metadata"`
}

// startTranscodedStream starts a /play session's stream, which
// hlsPlayback decided to transcode, and returns the session's playMethod. It
// places the stream (on a transcode node, or on this server, which starts its
// transcode where the client resumes) and records it on the session's row.
// A session no executor may run, or whose row cannot record it, plays
// directly instead.
func (h *Handler) startTranscodedStream(ctx context.Context, sess ABSPlaybackSession, files []*models.MediaFile) int {
	startSegment := hlsStartSegment(sess.CurrentPositionSeconds)
	executor, ok := h.hls.placeStream(ctx, sess, files, startSegment)
	if !ok {
		return PlayMethodDirectPlay
	}
	if err := h.hlsSessionStore().SetTranscodePlaybackSession(ctx, sess.ID, executor); err != nil {
		// Without the row's play method no server serves the stream.
		slog.WarnContext(ctx, "abs play: record transcode session failed; playing directly", "component", "audiobooks",
			"session_id", sess.ID, "err", err)
		h.hls.cleanupFailedPlacement(ctx, sess.ID, executor)
		return PlayMethodDirectPlay
	}
	if h.hls.nodes != nil {
		h.hls.noteExecutor(sess.ID, executor)
	}
	if !executor.Remote() {
		if _, err := h.hls.stream(ctx, sess.ID, files, startSegment); err != nil {
			// The client's first segment request tries again.
			slog.WarnContext(ctx, "abs play: start transcode failed", "component", "audiobooks",
				"session_id", sess.ID, "err", err)
		}
	}
	return PlayMethodTranscode
}

func (s *hlsStreams) cleanupFailedPlacement(ctx context.Context, sid string, executor HLSExecutor) {
	if executor.Remote() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if s.nodes != nil && s.nodes.Recipes != nil {
			_ = s.nodes.Recipes.Delete(cleanupCtx, hlsTransportID(sid))
		}
		s.tm.StopRemoteTranscode(hlsTransportID(sid), executor.NodeURL)
		s.clearStartID(sid)
	}
	if s.nodes != nil {
		s.releaseReservation(sid)
	}
}

// stopTranscodedStream stops a closed session's stream on the transcode node
// that runs it, wherever the close lands. A stream this server or another
// API server transcodes ends through the session hooks and the sweep.
func (h *Handler) stopTranscodedStream(ctx context.Context, sess *ABSPlaybackSession) {
	if h.hls == nil || sess == nil || sess.PlayMethod != PlayMethodTranscode {
		return
	}
	h.hls.stopRemote(ctx, sess.ID)
}

// hlsSessionTrack is a transcoded session's one track. Its contentUrl is
// root-relative, as Audiobookshelf's: clients prefix their server address.
func hlsSessionTrack(sessionID, title string, duration float64) hlsAudioTrack {
	return hlsAudioTrack{
		Index:      1,
		Duration:   duration,
		Title:      title,
		ContentURL: "/hls/" + sessionID + "/" + hlsPlaylistName,
		MimeType:   hlsPlaylistMimeType,
	}
}

// hlsStartSegment is Stream.segmentStartNumber: the segment a transcode for
// a session at startTime starts from, hlsMaxSeekBackSeconds earlier.
func hlsStartSegment(startTime float64) int {
	return int(math.Floor(max(startTime-hlsMaxSeekBackSeconds, 0) / hlsSegmentSeconds))
}

// hlsPlaylist is Audiobookshelf's playlist for a stream of duration seconds
// (utils/generators/hlsPlaylistGenerator.js): every segment but the last is
// 6 seconds long.
func hlsPlaylist(duration float64) []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-ALLOW-CACHE:NO\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n")
	full := int(math.Floor(duration / hlsSegmentSeconds))
	for i := range full {
		b.WriteString("#EXTINF:6,\noutput-" + strconv.Itoa(i) + ".ts\n")
	}
	if last := duration - float64(full*hlsSegmentSeconds); last > 0 {
		b.WriteString("#EXTINF:" + strconv.FormatFloat(last, 'f', -1, 64) + ",\noutput-" + strconv.Itoa(full) + ".ts\n")
	}
	b.WriteString("#EXT-X-ENDLIST")
	return []byte(b.String())
}

// serveHLSPlaylist answers a playlist request. http.ServeContent evaluates
// the preconditions and Range on the uncompressed playlist, as
// Audiobookshelf's sendFile does, and its 304, 412, 206 and 416 answers go out
// as they are. A full 200 goes out through playback.WriteHLSManifest instead,
// in the coding the request negotiates. A 206 can only be identity, so a
// client that refuses identity has its Range ignored and gets the full 200,
// which RFC 9110 14.2 permits.
func serveHLSPlaylist(w http.ResponseWriter, r *http.Request, playlist []byte, modTime time.Time) {
	header := w.Header()
	header.Set("Content-Type", hlsPlaylistMimeType)
	setABSMediaNoStore(header, hlsCacheControl+", no-transform")
	httpstream.AddVary(header, "Accept-Encoding")
	if r.Header.Get("Range") != "" && !httpstream.CodingAcceptable(r.Header.Values("Accept-Encoding"), "identity") {
		r = r.Clone(r.Context())
		r.Header.Del("Range")
	}
	full := &fullPlaylistWriter{ResponseWriter: w}
	http.ServeContent(full, r, hlsPlaylistName, modTime, bytes.NewReader(playlist))
	if full.full {
		playback.WriteHLSManifest(w, r, playlist)
	}
}

// fullPlaylistWriter passes http.ServeContent's answer through unless it is
// a full 200, which it drops so serveHLSPlaylist can send it encoded. The
// headers ServeContent set stay; WriteHLSManifest replaces Content-Length.
type fullPlaylistWriter struct {
	http.ResponseWriter
	full bool
}

func (w *fullPlaylistWriter) WriteHeader(status int) {
	if status == http.StatusOK {
		w.full = true
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *fullPlaylistWriter) Write(p []byte) (int, error) {
	if w.full {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

// hlsLastSegment is the number of the playlist's last segment.
func hlsLastSegment(duration float64) int {
	return int(math.Ceil(duration/hlsSegmentSeconds)) - 1
}

// hlsSegmentNumber parses a segment name of the playlist, output-N.ts.
func hlsSegmentNumber(name string) (int, bool) {
	digits, ok := strings.CutPrefix(strings.TrimSuffix(name, ".ts"), "output-")
	if !ok {
		return 0, false
	}
	// Only the exact names the playlist lists, as Audiobookshelf serves
	// only files FFmpeg wrote.
	n, err := strconv.Atoi(digits)
	return n, err == nil && n >= 0 && strconv.Itoa(n) == digits
}

// handleHLSFile serves GET /hls/{sid}/{file} (HlsRouter.streamFileRequest):
// a transcoded session's playlist and segments. As on Audiobookshelf the
// route takes no token; the session id is the capability, as on the public
// track route. A file without a .ts or .m3u8 extension answers 400; a
// session that is not transcoded, closed or expired, or whose book the
// session's profile can no longer see, answers 404.
func (h *Handler) handleHLSFile(w http.ResponseWriter, r *http.Request) {
	setABSMediaNoStore(w.Header(), hlsCacheControl)
	sid, name := chi.URLParam(r, "sid"), chi.URLParam(r, "file")
	ext := filepath.Ext(name)
	if ext != ".ts" && ext != ".m3u8" {
		writeABSStatus(w, http.StatusBadRequest)
		return
	}
	notFound := func() { writeABSStatus(w, http.StatusNotFound) }
	store := h.hlsSessionStore()
	if h.hls == nil || store == nil {
		notFound()
		return
	}
	ctx := r.Context()
	sess, err := store.GetTranscodePlaybackSession(ctx, sid)
	if err != nil || sess.ClosedAt != nil || publicTrackSessionExpired(sess.ABSPlaybackSession, time.Now()) {
		if err != nil && !errors.Is(err, ErrNotFound) {
			slog.WarnContext(ctx, "abs hls: load session failed", "component", "audiobooks", "session_id", sid, "err", err)
		}
		notFound()
		return
	}
	access, err := h.sessionPlaybackOwnerAccess(ctx, sess.ABSPlaybackSession)
	if err != nil {
		notFound()
		return
	}
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, sess.ContentID, access)
	if err != nil || len(files) == 0 {
		notFound()
		return
	}
	attachABSSession(ctx, sid, sess.UserID, sess.ProfileID, files[0].ID, sess.StartedAt)
	duration := bookDurationSeconds(files)

	if ext == ".m3u8" {
		if name != hlsPlaylistName {
			notFound()
			return
		}
		h.hls.warm(ctx, sess, files)
		serveHLSPlaylist(w, r, hlsPlaylist(duration), sess.StartedAt)
		return
	}

	segment, ok := hlsSegmentNumber(name)
	if !ok || segment > hlsLastSegment(duration) {
		notFound()
		return
	}
	if h.beginNativePlaybackTransport(sid) {
		defer h.endNativePlaybackTransport(sid)
	}
	if h.deps.NativeSessions != nil {
		w = httpstream.NotifySegmentDelivery(w, r, func() { h.deps.NativeSessions.TouchPlayback(sid, segment) })
	}
	h.serveSegmentFrom(w, r, sess, files, segment)
}

// warm starts this server's transcode of a session whose playlist was asked
// for at the session's position, the way /play does, so the first segment is
// near. A node keeps its own, and rebuilds it at the first segment asked for.
func (s *hlsStreams) warm(ctx context.Context, sess HLSSession, files []*models.MediaFile) {
	if sess.Executor.Remote() && s.nodes != nil {
		return
	}
	if _, err := s.stream(ctx, sess.ID, files, hlsStartSegment(sess.CurrentPositionSeconds)); err != nil {
		slog.WarnContext(ctx, "abs hls: start transcode failed", "component", "audiobooks", "session_id", sess.ID, "err", err)
	}
}

// serveSegment answers one segment from this server's transcode of the
// session, starting the transcode at the segment when there is none.
func (s *hlsStreams) serveSegment(w http.ResponseWriter, r *http.Request, sid string, files []*models.MediaFile, segment int) {
	ctx := r.Context()
	ts, err := s.stream(ctx, sid, files, segment)
	if err != nil {
		if ctx.Err() != nil {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		slog.WarnContext(ctx, "abs hls: start transcode failed", "component", "audiobooks", "session_id", sid, "err", err)
		writeABSStatus(w, http.StatusInternalServerError)
		return
	}
	// The transcode names its segments as a native one does.
	internal := fmt.Sprintf("seg_%05d.ts", segment)
	lease, err := playback.OpenSegmentWithRecovery(ctx, ts, internal, playback.SegmentRecoveryOptions{
		SessionID: sid,
		Component: "abs",
		Restart: func(ctx context.Context, segNum int, seen time.Time) (playback.SegmentRecoveryTarget, bool, error) {
			return s.tm.RestartSegmentLocked(ctx, sid, ts, segNum, seen)
		},
	})
	if err != nil {
		// Past the end of the audio (a file shorter than the catalog
		// says), an empty segment ends the stream.
		if s.tm.ServePastEndOfStream(ctx, w, ts, files[len(files)-1].ID, internal, err) {
			return
		}
		status := http.StatusInternalServerError
		if errors.Is(err, playback.ErrSegmentNotFound) || errors.Is(err, playback.ErrTranscodeFailed) || ctx.Err() != nil {
			status = http.StatusNotFound
		} else {
			slog.WarnContext(ctx, "abs hls: serve segment failed", "component", "audiobooks", "session_id", sid,
				"segment", segment, "err", err)
		}
		writeABSStatus(w, status)
		return
	}
	defer func() { _ = lease.Close() }()
	w.Header().Set("Content-Type", hlsSegmentMimeType)
	setABSMediaNoStore(w.Header(), hlsCacheControl)
	sw := httpstream.NewRollingDeadlineWriter(w)
	http.ServeContent(sw, r, "output-"+strconv.Itoa(segment)+".ts", lease.Info.ModTime(), lease.File)
	if r.Method == http.MethodGet && sw.CompletedFullResponse(lease.Info.Size()) {
		ts.ReportSegmentDownloadedForGeneration(segment, lease.Generation)
	}
}

// stream returns this server's transcode of session sid, starting one at
// startSegment when there is none or when the book's files changed. Every
// server encodes the same timeline, so a transcode started here continues what
// another served.
func (s *hlsStreams) stream(ctx context.Context, sid string, files []*models.MediaFile, startSegment int) (*playback.TranscodeSession, error) {
	sig := hlsFilesSignature(files)
	// Always synchronize adoption and touch under sid's lifecycle lock so the
	// idle reaper cannot stop a session right as a segment request acquires it.
	unlock := s.tm.LockSessionLifecycle(sid)
	defer unlock()
	if ts := s.tm.GetTranscodeSession(sid); ts != nil {
		if s.matchesSignature(sid, sig) {
			s.touch(sid)
			return ts, nil
		}
		s.tm.CloseTranscodeSessionIf(sid, ts, "")
		s.clearLocalMeta(sid)
	}
	cfg := s.tm.Config()
	opts := hlsTranscodeOpts(sid, files, startSegment, cfg)
	var ts *playback.TranscodeSession
	// Starts after a restart pace themselves like native reconstructs.
	if err := s.tm.WithReconstructSlot(ctx, func() error {
		var err error
		ts, err = s.start(ctx, opts)
		return err
	}); err != nil {
		return nil, err
	}
	if !s.tm.RegisterTranscodeSession(sid, ts) {
		return nil, context.Canceled // shutting down; the session was closed
	}
	// Tracked once registered, so the sweep never drops a transcode it
	// cannot see yet.
	s.recordLocalStart(sid, sig)
	ts.SetRestartHook(func(ctx context.Context) {
		s.tm.StartThrottler(ctx, ts)
		s.tm.MonitorLocalTranscodeExit(sid, ts)
	})
	s.tm.StartInitialThrottler(ctx, ts)
	s.tm.MonitorLocalTranscodeExit(sid, ts)
	return ts, nil
}

// hlsFilesSignature identifies the ordered file list and durations of a book so
// a local transcode is restarted if rescanning replaces or reorders files.
func hlsFilesSignature(files []*models.MediaFile) string {
	var b strings.Builder
	for i, f := range files {
		if i > 0 {
			b.WriteByte('\x00')
		}
		b.WriteString(strconv.Itoa(f.ID))
		b.WriteByte(':')
		b.WriteString(f.FilePath)
		b.WriteByte(':')
		b.WriteString(strconv.FormatFloat(fileDuration(f), 'g', -1, 64))
	}
	return b.String()
}

// hlsTranscodeOpts is the transcode of a book's files from startSegment:
// AAC at hlsAudioBitrateKbps, mono books staying mono and every other book
// stereo. A file's place on the timeline is its catalog duration, the one
// the session's tracks and chapters are built from.
func hlsTranscodeOpts(sid string, files []*models.MediaFile, startSegment int, cfg playback.TranscodeRuntimeConfig) playback.TranscodeOpts {
	book := make([]playback.AudiobookFile, len(files))
	channels := 0
	for i, f := range files {
		book[i] = playback.AudiobookFile{MediaFileID: f.ID, Path: f.FilePath, Duration: fileDuration(f)}
		channels = max(channels, f.AudioChannels)
	}
	target := 2
	if channels == 1 {
		target = 1
	}
	return playback.TranscodeOpts{
		SessionID:               sid,
		AudiobookFiles:          book,
		OutputDir:               filepath.Join(cfg.TranscodeDir, sid),
		FFmpegPath:              cfg.FFmpegPath,
		HWAccel:                 playback.HWAccelNone,
		TargetCodecAudio:        hlsAudioCodec,
		TargetAudioChannels:     target,
		TargetAudioBitrateKbps:  hlsAudioBitrateKbps,
		SourceAudioChannels:     channels,
		SegmentDuration:         hlsSegmentSeconds,
		SegmentRetentionSeconds: cfg.SegmentRetentionSeconds,
		StartSegmentNumber:      startSegment,
		SeekSeconds:             float64(startSegment * hlsSegmentSeconds),
		TotalDuration:           bookDurationSeconds(files),
	}
}

func (s *hlsStreams) touch(sid string) {
	s.mu.Lock()
	s.used[sid] = time.Now()
	s.mu.Unlock()
}

func (s *hlsStreams) recordLocalStart(sid, sig string) {
	s.mu.Lock()
	s.used[sid] = time.Now()
	s.streamSig[sid] = sig
	s.mu.Unlock()
}

func (s *hlsStreams) matchesSignature(sid, sig string) bool {
	s.mu.Lock()
	cur, ok := s.streamSig[sid]
	s.mu.Unlock()
	return ok && cur == sig
}

func (s *hlsStreams) clearLocalMeta(sid string) {
	s.mu.Lock()
	delete(s.used, sid)
	delete(s.streamSig, sid)
	s.mu.Unlock()
}

func (s *hlsStreams) setStartID(sid, nodeURL, startID string) {
	if startID == "" {
		return
	}
	s.mu.Lock()
	s.startIDs[sid] = hlsStartRecord{nodeURL: nodeURL, startID: startID}
	s.mu.Unlock()
}

func (s *hlsStreams) takeStartID(sid, nodeURL string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.startIDs[sid]
	if !ok || rec.nodeURL != nodeURL {
		return ""
	}
	delete(s.startIDs, sid)
	return rec.startID
}

func (s *hlsStreams) clearStartID(sid string) {
	s.mu.Lock()
	delete(s.startIDs, sid)
	s.mu.Unlock()
}

// expire drops the local transcode on every reap. A stalled play whose
// Audiobookshelf session was closed by the shared claim also releases its node.
func (s *hlsStreams) expire(sess *playback.Session) {
	s.end(sess.ID)
	if !sess.ExpiredStalled || s.nodes == nil || s.store == nil || sess.OutputProtocol != playback.OutputProtocolHLS {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	row, err := s.store.GetTranscodePlaybackSession(ctx, sess.ID)
	if err == nil && row.ClosedAt != nil {
		row.TranscodeNodeURL = row.Executor.NodeURL
		s.stopRemoteSession(ctx, row.ABSPlaybackSession)
	}
}

// end closes this server's transcode of session sid, if it has one. The
// session hooks call it for every native session, so it costs a map lookup
// when there is none.
func (s *hlsStreams) end(sid string) {
	s.mu.Lock()
	delete(s.used, sid)
	delete(s.streamSig, sid)
	delete(s.startIDs, sid)
	s.mu.Unlock()
	s.tm.CloseTranscodeSession(sid, "")
}

// sweep ends local transcodes nothing uses any more until ctx ends.
func (s *hlsStreams) sweep(ctx context.Context, store HLSSessionStore) {
	ticker := time.NewTicker(hlsSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.reap(ctx, store, now)
		}
	}
}

// reap ends each local transcode that crashed, has been idle for
// hlsIdleTimeout, or whose session is closed, expired or gone. A session
// that cannot be read is kept until the next sweep.
type hlsReapReason uint8

const (
	hlsReapNone hlsReapReason = iota
	hlsReapMissing
	hlsReapIdle
	hlsReapClosed
)

func (s *hlsStreams) reap(ctx context.Context, store HLSSessionStore, now time.Time) {
	s.mu.Lock()
	used := make(map[string]time.Time, len(s.used))
	for sid, at := range s.used {
		used[sid] = at
	}
	s.mu.Unlock()
	for sid, at := range used {
		if reason := s.shouldReap(ctx, store, sid, at, now); reason != hlsReapNone {
			s.reapOne(sid, now, reason)
		}
	}
}

func (s *hlsStreams) shouldReap(ctx context.Context, store HLSSessionStore, sid string, at, now time.Time) hlsReapReason {
	if s.tm.GetTranscodeSession(sid) == nil {
		return hlsReapMissing
	}
	if now.Sub(at) >= hlsIdleTimeout {
		return hlsReapIdle
	}
	if store == nil {
		return hlsReapNone
	}
	sess, err := store.GetTranscodePlaybackSession(ctx, sid)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return hlsReapNone
	}
	if err == nil && sess.ClosedAt == nil && !publicTrackSessionExpired(sess.ABSPlaybackSession, now) {
		return hlsReapNone
	}
	return hlsReapClosed
}

// reapOne fences reaping under sid's lifecycle lock so it cannot tear down a
// transcode that a concurrent request just touched or freshly started.
func (s *hlsStreams) reapOne(sid string, now time.Time, reason hlsReapReason) {
	unlock := s.tm.LockSessionLifecycle(sid)
	defer unlock()
	s.mu.Lock()
	curAt, tracked := s.used[sid]
	s.mu.Unlock()
	if !tracked {
		return
	}
	ts := s.tm.GetTranscodeSession(sid)
	switch reason {
	case hlsReapMissing:
		if ts != nil {
			return
		}
	case hlsReapIdle:
		if ts != nil && now.Sub(curAt) < hlsIdleTimeout {
			return
		}
	}
	if ts != nil && !s.tm.CloseTranscodeSessionIf(sid, ts, "") {
		return
	}
	s.clearLocalMeta(sid)
}
