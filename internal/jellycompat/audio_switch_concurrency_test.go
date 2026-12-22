package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// audioSwitchFFmpeg writes the one segment it is started at, then keeps
// running. In a directory with a "slow" file it leaves a child outside its
// process group holding its stderr, so stopping it takes the 3 second kill
// grace: long enough for a test to act while a restart is under way.
const audioSwitchFFmpeg = `#!/bin/sh
case "$2" in
  -bsfs|-filters) exit 0;;
  -encoders) printf ' A....D aac AAC\n'; exit 0;;
esac
case " $* " in *" -f lavfi "*) exit 0;; esac
start=0
for arg; do
	[ "$prev" = -start_number ] && start=$arg
	[ "$prev" = -hls_segment_filename ] && pattern=$arg
	prev=$arg
done
if [ -e "$(dirname "$0")/slow" ]; then
	setsid sh -c ': > "$0"; exec sleep 10' "$0.$$" &
	until [ -e "$0.$$" ]; do sleep 0.01; done
fi
printf x > "$(printf "$pattern" "$start")"
exec sleep 60
`

type audioSwitchFixture struct {
	handler *PlaybackHandler
	store   *PlaybackSessionStore
	source  PlaybackMediaSource
	session *playback.TranscodeSession
}

func newAudioSwitchFixture(t *testing.T, slowStop bool) audioSwitchFixture {
	t.Helper()
	version := testCompatVersion()
	source := testCompatSource(NewResourceIDCodec(), version)
	source.SelectedAudioStreamIndex = intPtr(len(version.VideoTracks))
	dir := t.TempDir()
	inputPath, ffmpeg := filepath.Join(dir, "movie.mkv"), filepath.Join(dir, "ffmpeg")
	files := map[string]string{inputPath: "video", ffmpeg: audioSwitchFFmpeg}
	if slowStop {
		if _, err := exec.LookPath("setsid"); err != nil {
			t.Skipf("setsid is needed to slow a restart down: %v", err)
		}
		files[filepath.Join(dir, "slow")] = ""
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	store := NewPlaybackSessionStore(time.Hour, nil)
	store.Put(PlaybackSession{
		ID: "play-1", UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
		MediaSources: []PlaybackMediaSource{source},
	})
	f := audioSwitchFixture{store: store, source: source, handler: &PlaybackHandler{
		playbackStore: store,
		sessionMgr: &testCompatSessionManager{sessions: map[string]*playback.Session{
			"upstream-1": {ID: "upstream-1", UserID: 7, ProfileID: "profile-1", MediaFileID: version.FileID, PlayMethod: playback.PlayTranscode},
		}},
		fileResolver: testCompatFileResolver{file: &models.MediaFile{ID: version.FileID, FilePath: inputPath}},
		TranscodeDir: t.TempDir(),
		FFmpegPath:   ffmpeg,
		HWAccel:      playback.HWAccelNone,
		tm:           keyedTranscodeManager(),
	}}
	session, err := f.handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	f.session = session
	f.waitFor(t, "FFmpeg to start", func() bool { return f.onDisk(0) })
	return f
}

func (f audioSwitchFixture) waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for deadline := time.After(10 * time.Second); !done(); {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func audioSwitchSegment(number int) string { return fmt.Sprintf("seg_%05d.ts", number) }

func (f audioSwitchFixture) onDisk(number int) bool {
	_, err := os.Stat(filepath.Join(f.session.Opts().OutputDir, audioSwitchSegment(number)))
	return err == nil
}

func (f audioSwitchFixture) restarting() bool {
	return f.session.SegmentProgress(time.Now()).Restarting
}

// otherTrack is the source with its second audio track selected.
func (f audioSwitchFixture) otherTrack() PlaybackMediaSource {
	source := f.source
	source.SelectedAudioStreamIndex = intPtr(len(source.Version.VideoTracks) + 1)
	return source
}

// switchAudio moves the live transcode to the other track at a position.
func (f audioSwitchFixture) switchAudio(ctx context.Context, positionSeconds float64) error {
	playSession, _ := f.store.Get("play-1")
	_, err := f.handler.restartCompatTranscodeForAudioSelection(ctx, playSession, f.otherTrack(), positionSeconds)
	return err
}

// request opens a segment as the segment route does, counting its restarts.
func (f audioSwitchFixture) request(ctx context.Context, name string) (restarts *atomic.Int32, result <-chan error) {
	var count atomic.Int32
	done := make(chan error, 1)
	go func() {
		lease, err := playback.OpenSegmentWithRecovery(ctx, f.session, name, playback.SegmentRecoveryOptions{
			Restart: func(ctx context.Context, segNum int, seen time.Time) (playback.SegmentRecoveryTarget, bool, error) {
				count.Add(1)
				return f.handler.tm.RestartSegmentLocked(ctx, "upstream-1", f.session, segNum, seen)
			},
		})
		if lease != nil {
			_ = lease.Close()
		}
		done <- err
	}()
	return &count, done
}

func requireServedWithin(t *testing.T, result <-chan error, limit time.Duration) {
	t.Helper()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("request = %v, want the segment", err)
		}
	case <-time.After(limit):
		t.Fatalf("the request is still waiting after %v", limit)
	}
}

// pollCountingContext counts how often a segment wait checks it.
type pollCountingContext struct {
	context.Context //nolint:containedctx // It is a context: the wait under test polls Done.
	polls           atomic.Int32
}

func (c *pollCountingContext) Done() <-chan struct{} {
	c.polls.Add(1)
	return c.Context.Done()
}

// A request the player left open keeps waiting near an audio switch. When the
// viewer then seeks, it must not restart FFmpeg back there: the seek would wait
// for a position nobody watches.
func TestSeekAfterAudioSwitchIsNotUndoneByAnOlderRequest(t *testing.T) {
	f := newAudioSwitchFixture(t, false)
	if err := f.switchAudio(t.Context(), 118); err != nil { // segment 59
		t.Fatal(err)
	}
	ctx := &pollCountingContext{Context: t.Context()}
	restarts, _ := f.request(ctx, audioSwitchSegment(60))
	f.waitFor(t, "the request to wait", func() bool { return ctx.polls.Load() > 0 })

	if err := f.handler.tm.RestartSessionLocked(t.Context(), "upstream-1", f.session, 1000, 500); err != nil {
		t.Fatal(err)
	}
	seen := ctx.polls.Load()
	f.waitFor(t, "the request to look again", func() bool { return restarts.Load() > 0 || ctx.polls.Load() > seen+5 })
	if start := f.session.Opts().StartSegmentNumber; restarts.Load() != 0 || start != 500 {
		t.Fatalf("the older request restarted FFmpeg %d times, now at segment %d; want it left at 500", restarts.Load(), start)
	}
}

// A request for a buffered segment can arrive while an audio switch restarts
// FFmpeg. The switch removes the segment, and its FFmpeg starts past it or far
// before it, so the request must restart FFmpeg once the switch is done rather
// than wait 12 seconds for a 404.
func TestRequestDuringAudioSwitchIsServed(t *testing.T) {
	for name, number := range map[string]int{"ahead of the switch position": 95, "behind the switch position": 40} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAudioSwitchFixture(t, true)
			segment := audioSwitchSegment(number)
			if err := os.WriteFile(filepath.Join(f.session.Opts().OutputDir, segment), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			switched := make(chan error, 1)
			go func() { switched <- f.switchAudio(t.Context(), 130) }() // segment 65
			f.waitFor(t, "the switch to restart FFmpeg", f.restarting)
			restarts, result := f.request(t.Context(), segment)
			if err := <-switched; err != nil {
				t.Fatal(err)
			}
			if f.onDisk(number) && restarts.Load() == 0 {
				t.Fatal("the switch left the old track's segment on disk")
			}
			requireServedWithin(t, result, 8*time.Second)
			if restarts.Load() == 0 {
				t.Fatal("the segment was served without restarting FFmpeg for it")
			}
			if track := f.session.Opts().AudioTrackIndex; track != 1 {
				t.Fatalf("FFmpeg runs audio track %d, want 1", track)
			}
		})
	}
}

// A request the switch overtook decides again, but the viewer may seek before
// that restart gets the lifecycle lock. The seek is newer, so it must keep
// FFmpeg.
func TestSeekDuringAudioSwitchIsNotUndoneByAnOvertakenRequest(t *testing.T) {
	f := newAudioSwitchFixture(t, true)
	switched := make(chan error, 1)
	go func() { switched <- f.switchAudio(t.Context(), 130) }() // segment 65
	f.waitFor(t, "the switch to restart FFmpeg", f.restarting)
	decided, sought, older := make(chan struct{}, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := playback.OpenSegmentWithRecovery(t.Context(), f.session, audioSwitchSegment(40), playback.SegmentRecoveryOptions{
			Restart: func(ctx context.Context, segNum int, seen time.Time) (playback.SegmentRecoveryTarget, bool, error) {
				decided <- struct{}{}
				<-sought
				return f.handler.tm.RestartSegmentLocked(ctx, "upstream-1", f.session, segNum, seen)
			},
		})
		older <- err
	}()
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	<-decided
	if _, _, err := f.handler.tm.RestartSegmentLocked(t.Context(), "upstream-1", f.session, 500, time.Time{}); err != nil {
		t.Fatal(err)
	}
	close(sought)
	if err := <-older; !errors.Is(err, playback.ErrSegmentNotFound) {
		t.Errorf("overtaken request = %v, want ErrSegmentNotFound", err)
	}
	if start := f.session.Opts().StartSegmentNumber; start != 500 {
		t.Fatalf("FFmpeg runs from segment %d after the seek to 500", start)
	}
}

// holdLogHandler blocks the goroutine that logs message until release closes.
type holdLogHandler struct {
	slog.Handler
	message string
	reached chan struct{}
	release <-chan struct{}
}

func (h holdLogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h holdLogHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.message {
		select {
		case h.reached <- struct{}{}:
		default:
		}
		<-h.release
	}
	return h.Handler.Handle(ctx, record)
}

func (h holdLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

// A request can decide to wait for a switch that finishes before the wait
// begins. It must notice that too, not wait 12 seconds for a segment the
// switch removed. The log line between the two holds the request there.
func TestRequestDecidedDuringAudioSwitchNoticesItFinished(t *testing.T) {
	f := newAudioSwitchFixture(t, true)
	reached, release := make(chan struct{}, 1), make(chan struct{})
	previous := slog.Default()
	slog.SetDefault(slog.New(holdLogHandler{Handler: slog.DiscardHandler, message: "transcode segment wait", reached: reached, release: release}))
	t.Cleanup(func() { slog.SetDefault(previous) })

	switched := make(chan error, 1)
	go func() { switched <- f.switchAudio(t.Context(), 130) }() // segment 65
	f.waitFor(t, "the switch to restart FFmpeg", f.restarting)
	_, result := f.request(t.Context(), audioSwitchSegment(40))
	<-reached
	if err := <-switched; err != nil {
		t.Fatal(err)
	}
	close(release)
	requireServedWithin(t, result, 8*time.Second)
}

// updateSignalStore reports each update of the play once it is saved.
type updateSignalStore struct {
	CompatPlaybackStore
	updated chan struct{}
}

func (s updateSignalStore) Update(id string, fn func(*PlaybackSession) error) error {
	err := s.CompatPlaybackStore.Update(id, fn)
	select {
	case s.updated <- struct{}{}:
	default:
	}
	return err
}

// An audio switch can arrive while a segment recovery restarts FFmpeg on the
// old track. It must take effect after the recovery. Until then the play's
// saved selection is ahead of the transcode, and a playlist reload must wait
// for the switch: a mismatch there ends the play.
func TestAudioSwitchDuringARecoveryTakesEffect(t *testing.T) {
	f := newAudioSwitchFixture(t, true)
	saved := make(chan struct{}, 1)
	f.handler.playbackStore = updateSignalStore{CompatPlaybackStore: f.store, updated: saved}
	recovered := make(chan error, 1)
	go func() {
		_, _, err := f.handler.tm.RestartSegmentLocked(t.Context(), "upstream-1", f.session, 40, time.Time{})
		recovered <- err
	}()
	f.waitFor(t, "the recovery to restart FFmpeg", f.restarting)

	other := f.otherTrack()
	switched := make(chan error, 1)
	go func() {
		playSession, _ := f.store.Get("play-1")
		_, _, _, err := f.handler.applyCompatAudioSelection(t.Context(), playSession, f.source.ID, *other.SelectedAudioStreamIndex, 81)
		switched <- err
	}()
	<-saved
	live, err := f.handler.ensureTranscodeSession(t.Context(), "play-1", "upstream-1", other)
	if err != nil || live != f.session {
		t.Fatalf("playlist reload during the switch = %p, %v; want the live transcode %p", live, err, f.session)
	}
	if err := errors.Join(<-recovered, <-switched); err != nil {
		t.Fatal(err)
	}
	if track := f.session.Opts().AudioTrackIndex; track != 1 {
		t.Fatalf("FFmpeg runs audio track %d after the switch, want 1", track)
	}
	// A playlist request that read the selection before the switch fails, but
	// only has to retry: it must not end the play.
	if _, err := f.handler.ensureTranscodeManifest(t.Context(), &Session{StreamAppUserID: 7, ProfileID: "profile-1"}, "play-1", f.source); !errors.Is(err, errCompatRecipeSourceMismatch) {
		t.Fatalf("playlist request with the previous selection = %v, want a source mismatch", err)
	}
	if _, ok := f.store.Get("play-1"); !ok || f.handler.tm.GetTranscodeSession("upstream-1") != f.session {
		t.Fatal("a playlist request with the previous selection ended the play")
	}
}

// A switch waits behind a recovery, then it and its rollback both fail to
// validate the source, which leaves the recovery's FFmpeg running. That stream
// must stay playable, init segment included: a request for it never restarts
// FFmpeg.
func TestFailedAudioSwitchLeavesTheStreamPlayable(t *testing.T) {
	handler, _, _, store, source := newManifestToneMapFailoverHandler(t, "http://unused.invalid", true)
	useLocalToneMapFFmpeg(t, handler, source, "", testPQSoftwareToneMap)
	source.SelectedAudioStreamIndex = intPtr(len(source.Version.VideoTracks))
	if err := store.Update("play-1", func(play *PlaybackSession) error {
		play.MediaSources[0].SelectedAudioStreamIndex = source.SelectedAudioStreamIndex
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	session, err := handler.ensureTranscodeSessionWithToneMapMode(t.Context(), "play-1", "upstream-1", source, tonemap.ModeSoftware)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { handler.tm.CloseTranscodeSession("upstream-1", "") })
	f := audioSwitchFixture{handler: handler, store: store, source: source, session: session}

	unlock := handler.tm.LockSessionLifecycle("upstream-1") // as the recovery holds it
	switched := make(chan error, 1)
	go func() {
		playSession, _ := store.Get("play-1")
		_, _, _, err := handler.applyCompatAudioSelection(t.Context(), playSession, source.ID, *f.otherTrack().SelectedAudioStreamIndex, 0)
		switched <- err
	}()
	// Let the switch reach the lock.
	select {
	case err := <-switched:
		t.Fatalf("the switch did not wait for the recovery: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := session.Restart(t.Context(), 0, 0); err != nil {
		t.Fatal(err)
	}
	input := session.Opts().InputPath
	if err := os.Rename(input, input+".gone"); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-switched; err == nil {
		t.Fatal("the switch succeeded without its source")
	}
	if err := os.Rename(input+".gone", input); err != nil {
		t.Fatal(err)
	}
	playSession, ok := store.Get("play-1")
	if !ok || handler.tm.GetTranscodeSession("upstream-1") != session {
		t.Fatal("the failed switch ended the play")
	}
	if live, err := handler.liveCompatTranscode("play-1", "upstream-1", playSession.MediaSources[0]); live != session || err != nil {
		t.Fatalf("the play's selection does not match its transcode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(session.Opts().OutputDir, "init.mp4"), []byte("init"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, result := f.request(t.Context(), "init.mp4")
	requireServedWithin(t, result, 5*time.Second)
}
