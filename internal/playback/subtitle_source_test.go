package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// fakeEmbeddedSource stands in for keptsub.Store.
type fakeEmbeddedSource struct {
	mu          sync.Mutex
	whole       error // WholeTrack's error; nil returns a stream input
	window      error
	format      string
	wholeCalls  int
	windows     [][2]time.Duration
	keptCopy    chan string
	keptCopyErr error
}

func (f *fakeEmbeddedSource) WholeTrack(context.Context, string, EmbeddedSubtitleRef) (*SubtitlePacketInput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wholeCalls++
	if f.whole != nil {
		return nil, f.whole
	}
	return &SubtitlePacketInput{StreamFormat: "matroska", Stream: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("kept")), nil
	}}, nil
}

func (f *fakeEmbeddedSource) Window(_ context.Context, _ string, _ EmbeddedSubtitleRef, from, to time.Duration) (*SubtitlePacketInput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.windows = append(f.windows, [2]time.Duration{from, to})
	if f.window != nil {
		return nil, f.window
	}
	return &SubtitlePacketInput{StreamFormat: "matroska", Stream: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("window")), nil
	}}, nil
}

func (f *fakeEmbeddedSource) DemuxCopy(context.Context, string, EmbeddedSubtitleRef) (DemuxCopy, error) {
	if f.format == "" {
		return DemuxCopy{}, errors.New("not kept")
	}
	return DemuxCopy{Format: f.format, StartTime: time.Second}, nil
}

func (f *fakeEmbeddedSource) KeepDemuxed(_ context.Context, _ string, _ EmbeddedSubtitleRef, demuxCopy DemuxCopy, _ int64, _ time.Time) error {
	data, err := os.ReadFile(demuxCopy.Path)
	if err != nil {
		return err
	}
	if f.keptCopy != nil {
		f.keptCopy <- string(data)
	}
	return f.keptCopyErr
}

var testEmbeddedRef = &EmbeddedSubtitleRef{MediaFileID: 7, StreamIndex: 2, ContainerTrackID: "3", Codec: "subrip"}

// fakeConvert is an extract that writes "<source>:<what it read>": what a
// stream input holds, or "demux" for the source file, and copies "copy" to
// KeepPath when asked. failPackets fails a conversion of packets before it
// writes anything.
func fakeConvert(calls *[]StreamExtractOpts, mu *sync.Mutex, failPackets bool) SUPExtractFunc {
	return func(ctx context.Context, opts StreamExtractOpts) error {
		mu.Lock()
		*calls = append(*calls, opts)
		mu.Unlock()
		if opts.Packets != nil {
			if failPackets {
				return errors.New("conversion failed")
			}
			r, err := opts.Packets.Stream(ctx)
			if err != nil {
				return err
			}
			data, _ := io.ReadAll(r)
			_, err = io.WriteString(opts.Writer, "converted:"+string(data))
			return err
		}
		if opts.KeepPath != "" {
			if err := os.WriteFile(opts.KeepPath, []byte("copy"), 0o600); err != nil {
				return err
			}
		}
		_, err := io.WriteString(opts.Writer, "demuxed")
		return err
	}
}

func serveText(t *testing.T, c *SubtitleCache, opts StreamExtractOpts, extract SUPExtractFunc) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := c.ServeExtract(rec, httptest.NewRequest(http.MethodGet, "/subtitle", nil), opts, extract); err != nil {
		t.Fatal(err)
	}
	return rec
}

// A node with no room for another whole read, or another demux of a source,
// answers the request busy before writing anything, instead of demuxing the
// source.
func TestServeExtractAnswersBusyWithoutADemux(t *testing.T) {
	readsBusy := &fakeEmbeddedSource{whole: ErrSubtitleReadsBusy, format: "matroska"}
	for _, tc := range []struct {
		name   string
		source *fakeEmbeddedSource
		opts   StreamExtractOpts
		// demuxesBusy takes every demux slot first.
		demuxesBusy bool
	}{
		{name: "whole text track, no room to read", source: readsBusy, opts: StreamExtractOpts{SourceCodec: "subrip"}},
		{name: "whole track without a source, no room to demux", opts: StreamExtractOpts{SourceCodec: "hdmv_pgs_subtitle"}, demuxesBusy: true},
		{name: "text window, no room to demux", source: &fakeEmbeddedSource{window: embeddedsub.ErrNoCues},
			opts: StreamExtractOpts{SourceCodec: "subrip", SeekSeconds: 60, DurationSeconds: 60}, demuxesBusy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.demuxesBusy {
				occupyDemuxSlots(t)
			}
			c, source := newTestCache(t)
			if tc.source != nil {
				c.SetEmbeddedSource(tc.source)
			}
			var mu sync.Mutex
			var calls []StreamExtractOpts
			rec := httptest.NewRecorder()
			response := middleware.NewWrapResponseWriter(rec, 1)
			opts := tc.opts
			opts.InputPath, opts.Embedded = source, testEmbeddedRef
			err := c.ServeExtract(response, httptest.NewRequest(http.MethodGet, "/subtitle", nil), opts, fakeConvert(&calls, &mu, false))
			mu.Lock()
			defer mu.Unlock()
			demuxes := 0
			for _, call := range calls {
				if call.Packets == nil {
					demuxes++
				}
			}
			if !errors.Is(err, ErrSubtitleReadsBusy) || demuxes != 0 || rec.Body.Len() != 0 || response.Status() != 0 {
				t.Fatalf("err %v, %d demuxes, status %d, body %q", err, demuxes, response.Status(), rec.Body.String())
			}
		})
	}
}

// demuxBlocker is an extract whose demuxes of the source wait to be
// released, for holding the node's demux slots.
type demuxBlocker struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	running sync.WaitGroup
}

// maxDemuxesHeld is more demuxes than the node runs at once.
const maxDemuxesHeld = 64

// newDemuxBlocker returns a blocker its test releases by its end.
func newDemuxBlocker(t *testing.T) *demuxBlocker {
	b := &demuxBlocker{started: make(chan struct{}, maxDemuxesHeld), release: make(chan struct{})}
	t.Cleanup(b.finish)
	return b
}

// occupyDemuxSlots holds every demux slot of the process until the test ends.
func occupyDemuxSlots(t *testing.T) {
	t.Helper()
	c, source := newTestCache(t)
	c.SetEmbeddedSource(&fakeEmbeddedSource{whole: embeddedsub.ErrNoCues})
	newDemuxBlocker(t).fillDemuxSlots(t, c, source)
}

func (b *demuxBlocker) extract(ctx context.Context, opts StreamExtractOpts) error {
	if opts.Packets != nil {
		return errors.New("demuxBlocker converts no packets")
	}
	b.started <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	_, err := fmt.Fprintf(opts.Writer, "demuxed %d", opts.TrackIndex)
	return err
}

// finish releases the demuxes and waits for their requests.
func (b *demuxBlocker) finish() {
	b.once.Do(func() { close(b.release) })
	b.running.Wait()
}

// fillDemuxSlots requests whole tracks of source from c, from ordinal 0 on,
// each demuxed by b, until the node refuses one; the admitted requests wait
// in their demuxes for b.finish. It returns their results in order.
func (b *demuxBlocker) fillDemuxSlots(t *testing.T, c *SubtitleCache, source string) []chan trackResult {
	t.Helper()
	var running []chan trackResult
	for ordinal := range maxDemuxesHeld {
		done := make(chan trackResult, 1)
		b.running.Add(1)
		go func() {
			defer b.running.Done()
			done <- serveWholeTrack(context.Background(), c, source, ordinal, b.extract)
		}()
		select {
		case <-b.started:
			running = append(running, done)
		case r := <-done:
			if !errors.Is(r.err, ErrSubtitleReadsBusy) || r.status != 0 || len(running) == 0 {
				t.Fatalf("track %d after %d demuxes: %+v, want a busy refusal", ordinal, len(running), r)
			}
			return running
		}
	}
	t.Fatalf("%d demuxes ran at once; none was refused", len(running))
	return nil
}

type trackResult struct {
	body   string
	status int
	err    error
}

// serveWholeTrack requests the whole PGS track at ordinal of source from c,
// demuxing it with extract when c's source can't read it.
func serveWholeTrack(ctx context.Context, c *SubtitleCache, source string, ordinal int, extract SUPExtractFunc) trackResult {
	rec := httptest.NewRecorder()
	response := middleware.NewWrapResponseWriter(rec, 1)
	ref := EmbeddedSubtitleRef{MediaFileID: 7, StreamIndex: ordinal, Codec: "hdmv_pgs_subtitle"}
	err := c.ServeExtract(response, httptest.NewRequest(http.MethodGet, "/subtitle.sup", nil).WithContext(ctx),
		StreamExtractOpts{InputPath: source, TrackIndex: ordinal, SourceCodec: "hdmv_pgs_subtitle", Embedded: &ref}, extract)
	return trackResult{body: rec.Body.String(), status: response.Status(), err: err}
}

func TestPrefixKeepalive(t *testing.T) {
	var out strings.Builder
	// The test sends the keepalive bytes itself.
	k := newPrefixKeepalive(&out, "WEBVTT\n", time.Hour, time.Hour)
	defer k.stop()
	for range 3 {
		k.tick()
	}
	if out.String() != "WEB" {
		t.Fatalf("sent ahead %q", out.String())
	}
	const converted = "WEBVTT\n\n00:00.500 --> 00:02.000\nAt the top\n"
	for _, part := range []string{"WE", "BVTT\n\n00:00.500", " --> 00:02.000\nAt the top\n"} {
		if _, err := k.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if k.tick(); out.String() != converted {
		t.Fatalf("output %q, want %q", out.String(), converted)
	}
	// A wait past the whole header goes on with blank lines, also while the
	// output has repeated only the header, as a demux of a sparse track does
	// before its first cue; the cues follow unchanged.
	out.Reset()
	k = newPrefixKeepalive(&out, "WEBVTT\n", time.Hour, time.Hour)
	defer k.stop()
	for range len("WEBVTT\n") + 1 {
		k.tick()
	}
	if _, err := k.Write([]byte("WEBVTT\n")); err != nil {
		t.Fatal(err)
	}
	k.tick()
	if _, err := k.Write([]byte(converted[len("WEBVTT\n"):])); err != nil {
		t.Fatal(err)
	}
	if k.tick(); out.String() != "WEBVTT\n\n\n"+converted[len("WEBVTT\n"):] {
		t.Fatalf("output after a long wait %q", out.String())
	}
	// Output that doesn't start with what went ahead fails.
	out.Reset()
	k = newPrefixKeepalive(&out, "WEBVTT\n", time.Hour, time.Hour)
	defer k.stop()
	k.tick()
	if _, err := k.Write([]byte("1\n00:00")); !errors.Is(err, errKeepalivePrefix) {
		t.Fatalf("mismatched output: %v", err)
	}
}

// A conversion of a track with packets that yields no cue, as FFmpeg does
// when it can't read its input yet exits cleanly, isn't served or cached.
func TestServeExtractRejectsAnEmptyConversionOfATrackWithPackets(t *testing.T) {
	c, source := newTestCache(t)
	c.SetEmbeddedSource(&cuesExpectedSource{fakeEmbeddedSource: &fakeEmbeddedSource{format: "matroska"}})
	extract := func(_ context.Context, opts StreamExtractOpts) error {
		if opts.Packets != nil {
			_, err := io.WriteString(opts.Writer, "WEBVTT\n")
			return err
		}
		_, err := io.WriteString(opts.Writer, "WEBVTT\n\n00:01.000 --> 00:02.000\ndemuxed\n")
		return err
	}
	opts := StreamExtractOpts{InputPath: source, SourceCodec: "subrip", Embedded: testEmbeddedRef}
	for range 2 {
		if body := serveText(t, c, opts, extract).Body.String(); !strings.Contains(body, "demuxed") {
			t.Fatalf("body %q", body)
		}
	}
	if _, ok, err := c.ExtractSourcedText(t.Context(), source, testEmbeddedRef, 1, "srt", "/bin/false"); ok || err != nil {
		t.Fatalf("an empty sourced text was used: ok %v, %v", ok, err)
	}
}

// cuesExpectedSource returns whole tracks known to hold packets.
type cuesExpectedSource struct{ *fakeEmbeddedSource }

func (s *cuesExpectedSource) WholeTrack(ctx context.Context, path string, ref EmbeddedSubtitleRef) (*SubtitlePacketInput, error) {
	in, err := s.fakeEmbeddedSource.WholeTrack(ctx, path, ref)
	if in != nil {
		in.ExpectCues = true
	}
	return in, err
}

// ffmpeg writes a kept copy by path, so a cache dir others can write never
// gets one: the track is demuxed without a copy.
func TestServeExtractKeepsNoCopyInARefusedCacheDir(t *testing.T) {
	c, source := newTestCache(t)
	dir := filepath.Join(filepath.Dir(source), "subtitle-cache")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	c.SetEmbeddedSource(&fakeEmbeddedSource{whole: errors.New("no cues"), format: "matroska"})
	var mu sync.Mutex
	var calls []StreamExtractOpts
	rec := serveText(t, c, StreamExtractOpts{InputPath: source, SourceCodec: "subrip", Embedded: testEmbeddedRef}, fakeConvert(&calls, &mu, false))
	if rec.Body.String() != "demuxed" || len(calls) != 1 {
		t.Fatalf("body %q, %d extracts", rec.Body.String(), len(calls))
	}
	if calls[0].KeepPath != "" {
		t.Fatalf("kept a copy at %q", calls[0].KeepPath)
	}
}
