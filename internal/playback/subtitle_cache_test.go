package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestServeExtractTextCacheVariants(t *testing.T) {
	c, source := newTestCache(t)
	for _, target := range []string{"", "vtt", ""} {
		opts := StreamExtractOpts{InputPath: source, SourceCodec: "ass", TargetFormat: target}
		_, format := streamExtractOutput(opts.SourceCodec, opts.TargetFormat)
		payload := "complete " + format + " track"
		calls := 0
		extract := func(_ context.Context, opts StreamExtractOpts) error {
			calls++
			_, err := io.WriteString(opts.Writer, payload)
			return err
		}
		for range 2 {
			rec := httptest.NewRecorder()
			if err := c.ServeExtract(rec, httptest.NewRequest(http.MethodGet, "/subtitle", nil), opts, extract); err != nil {
				t.Fatal(err)
			}
			if rec.Body.String() != payload {
				t.Fatalf("format %q body = %q, want %q", target, rec.Body.String(), payload)
			}
		}
		if calls > 1 {
			t.Fatalf("format %q extracted %d times, want at most once", target, calls)
		}
	}
	// Both current variants must survive another variant's commit.
	for _, format := range []string{"ass", "vtt"} {
		f, _, ok := c.lookup(source, 0, format)
		if !ok {
			t.Fatalf("missing %s variant", format)
		}
		_ = f.Close()
	}
}

func TestServeExtractConcurrentViewersShareOneFill(t *testing.T) {
	for _, tc := range []struct {
		codec, format string
		failTemp      bool
	}{
		{codec: "subrip", format: "vtt"},
		{codec: "hdmv_pgs_subtitle", format: "sup"},
		// The temp file fails after the second viewer has the first cues: it
		// extracts the rest itself without repeating them.
		{codec: "subrip", format: "vtt", failTemp: true},
	} {
		t.Run(fmt.Sprintf("%s/failTemp=%v", tc.codec, tc.failTemp), func(t *testing.T) {
			c, source := newTestCache(t)
			opts := StreamExtractOpts{InputPath: source, SourceCodec: tc.codec}
			const track = "first cues, rest of the track"
			secondGotCues := make(chan struct{})
			var calls atomic.Int32
			extract := func(ctx context.Context, opts StreamExtractOpts) error {
				if calls.Add(1) > 1 {
					_, err := io.WriteString(opts.Writer, track)
					return err
				}
				fill := inflightFill(c)
				if _, err := io.WriteString(opts.Writer, "first cues, "); err != nil {
					return err
				}
				select {
				case <-secondGotCues:
				case <-ctx.Done():
					return ctx.Err()
				}
				if tc.failTemp {
					fill.mu.Lock()
					_ = fill.tmp.Close()
					fill.mu.Unlock()
				}
				_, err := io.WriteString(opts.Writer, "rest of the track")
				return err
			}
			// The first viewer's client stops reading.
			stalled := &stalledResponse{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{}), release: make(chan struct{})}
			firstCtx, leave := context.WithCancel(t.Context())
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- c.ServeExtract(stalled, httptest.NewRequestWithContext(firstCtx, http.MethodGet, "/subtitle", nil), opts, extract)
			}()
			defer func() {
				leave()
				close(stalled.release)
				<-firstDone
			}()
			// Stall the first viewer before the second can break the temp file.
			<-stalled.wrote

			second := &signalingResponse{ResponseRecorder: httptest.NewRecorder(), wrote: secondGotCues}
			if err := c.ServeExtract(second, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/subtitle", nil), opts, extract); err != nil {
				t.Fatal(err)
			}
			if got := second.Body.String(); got != track {
				t.Fatalf("second viewer body = %q, want %q", got, track)
			}
			wantCalls := int32(1)
			if tc.failTemp {
				wantCalls = 2
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("extract ran %d times, want %d", got, wantCalls)
			}
			f, _, ok := c.lookup(source, 0, tc.format)
			if ok == tc.failTemp {
				t.Fatalf("cached=%v with failed temp file=%v", ok, tc.failTemp)
			}
			if ok {
				if got := readAllAndClose(t, f); got != track {
					t.Fatalf("cached track = %q", got)
				}
			}
		})
	}
}

// inflightFill returns the one fill in flight.
func inflightFill(c *SubtitleCache) *SubtitleCacheFill {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, fill := range c.inflight {
		return fill
	}
	return nil
}

// stalledResponse signals its write, blocks until release is closed, then fails it.
type stalledResponse struct {
	*httptest.ResponseRecorder
	wrote   chan struct{}
	release chan struct{}
}

func (s *stalledResponse) Write([]byte) (int, error) {
	close(s.wrote)
	<-s.release
	return 0, errors.New("client stopped reading")
}

// signalingResponse closes wrote after its first write.
type signalingResponse struct {
	*httptest.ResponseRecorder
	wrote chan struct{}
	once  sync.Once
}

func (s *signalingResponse) Write(p []byte) (int, error) {
	n, err := s.ResponseRecorder.Write(p)
	s.once.Do(func() { close(s.wrote) })
	return n, err
}

func TestServeExtractTextCancelledViewerDoesNotDiscardFill(t *testing.T) {
	c, source := newTestCache(t)
	fill := c.beginFill(source, 0, "vtt")
	if fill == nil {
		t.Fatal("failed to reserve fill")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := c.ServeExtract(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/subtitle", nil),
		StreamExtractOpts{InputPath: source, SourceCodec: "subrip"}, func(context.Context, StreamExtractOpts) error {
			t.Error("canceled request must not extract")
			return nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
	if _, err := fill.Tee(io.Discard).Write([]byte("complete track")); err != nil {
		t.Fatal(err)
	}
	if err := fill.Commit(); err != nil {
		t.Fatal(err)
	}
	f, _, ok := c.lookup(source, 0, "vtt")
	if !ok {
		t.Fatal("canceled viewer discarded the active fill")
	}
	_ = f.Close()
}

func TestServeExtractFillOutlivesViewerWhenWarmSlotFree(t *testing.T) {
	for _, slotsBusy := range []bool{false, true} {
		t.Run(fmt.Sprintf("slotsBusy=%v", slotsBusy), func(t *testing.T) {
			c, source := newTestCache(t)
			if slotsBusy {
				for range cap(c.warmSem) {
					c.warmSem <- struct{}{}
				}
			}
			ctx, leave := context.WithCancel(t.Context())
			var fill *SubtitleCacheFill
			err := c.ServeExtract(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, http.MethodGet, "/subtitle", nil),
				StreamExtractOpts{InputPath: source, SourceCodec: "subrip"}, func(ctx context.Context, opts StreamExtractOpts) error {
					fill = inflightFill(c)
					if _, err := io.WriteString(opts.Writer, "first cues, "); err != nil {
						return err
					}
					leave()
					if slotsBusy {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(5 * time.Second):
							t.Error("extract kept running without a warm slot")
						}
					}
					for len(c.warmSem) == 0 {
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(time.Millisecond):
						}
					}
					_, err := io.WriteString(opts.Writer, "rest of the track")
					return err
				})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want the viewer's cancellation", err)
			}
			<-fill.done
			f, _, ok := c.lookup(source, 0, "vtt")
			if ok == slotsBusy {
				t.Fatalf("cached=%v with slots busy=%v", ok, slotsBusy)
			}
			if ok {
				if got := readAllAndClose(t, f); got != "first cues, rest of the track" {
					t.Fatalf("cached track = %q", got)
				}
			}
			if !slotsBusy && len(c.warmSem) != 0 {
				t.Fatalf("fill kept %d warm slots after finishing", len(c.warmSem))
			}
		})
	}
}

func TestServeExtractOutlivesServerWriteTimeout(t *testing.T) {
	for _, codec := range []string{"subrip", "ass", "hdmv_pgs_subtitle"} {
		t.Run(codec, func(t *testing.T) {
			c, source := newTestCache(t)
			const timeout = 25 * time.Millisecond
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := c.ServeExtract(w, r, StreamExtractOpts{InputPath: source, SourceCodec: codec}, func(ctx context.Context, opts StreamExtractOpts) error {
					// Explicitly cross the listener's absolute deadline before producing cues.
					timer := time.NewTimer(3 * timeout)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						return ctx.Err()
					}
					_, err := io.WriteString(opts.Writer, "complete subtitle track")
					return err
				})
				if err != nil {
					t.Errorf("extract: %v", err)
				}
			}))
			server.Config.WriteTimeout = timeout
			server.Start()
			defer server.Close()
			resp, err := server.Client().Get(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "complete subtitle track" {
				t.Fatalf("body=%q error=%v", body, err)
			}
			f, _, ok := c.lookup(source, 0, map[string]string{"subrip": "vtt", "ass": "ass", "hdmv_pgs_subtitle": "sup"}[codec])
			if !ok {
				t.Fatal("completed extraction not cached")
			}
			_ = f.Close()
		})
	}
}

// newTestCache builds a cache rooted under a temp transcode dir and returns
// it with the path of a fake source media file.
func newTestCache(t *testing.T) (*SubtitleCache, string) {
	t.Helper()
	base := t.TempDir()
	source := filepath.Join(base, "movie.mkv")
	if err := os.WriteFile(source, []byte("fake mkv contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	return NewSubtitleCache(func() string { return base }), source
}

// fillEntry populates the cache for source+track with the given payload via
// the real BeginFill → Tee → Commit path.
func fillEntry(t *testing.T, c *SubtitleCache, source string, track int, payload string) {
	t.Helper()
	fill := c.BeginFill(source, track)
	if fill == nil {
		t.Fatalf("BeginFill returned nil for track %d", track)
	}
	if _, err := fill.Tee(io.Discard).Write([]byte(payload)); err != nil {
		t.Fatalf("tee write: %v", err)
	}
	if err := fill.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// supExtractOpts builds the base extract options a handler would pass to
// ServeSUPExtract for a PGS track.
func supExtractOpts(source string, track int) StreamExtractOpts {
	return StreamExtractOpts{
		InputPath:   source,
		TrackIndex:  track,
		SourceCodec: "hdmv_pgs_subtitle",
	}
}

// windowedSupOpts builds options for a windowed (?windowed=1) PGS request.
func windowedSupOpts(source string, track int, seek, duration float64) StreamExtractOpts {
	opts := supExtractOpts(source, track)
	opts.AllowWindow = true
	opts.SeekSeconds = seek
	opts.DurationSeconds = duration
	return opts
}

// waitForCacheEntry polls until the cache holds a committed entry for
// source+track — used to observe asynchronous background warms.
func waitForCacheEntry(t *testing.T, c *SubtitleCache, source string, track int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f, _, ok := c.Lookup(source, track); ok {
			_ = f.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("cache entry for track %d never appeared", track)
}

func readAllAndClose(t *testing.T, f *os.File) string {
	t.Helper()
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSubtitleCacheTextRoundTripAndFormatIsolation(t *testing.T) {
	c, source := newTestCache(t)
	if _, ok := c.LookupText(source, 0, "srt"); ok {
		t.Fatal("expected text miss on empty cache")
	}
	if _, err := c.ExtractText(t.Context(), source, 0, "subrip", func(context.Context) ([]byte, error) { return []byte("SRT DATA"), nil }); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.LookupText(source, 0, "srt"); !ok || string(got) != "SRT DATA" {
		t.Fatalf("SRT lookup = %q, %t", got, ok)
	}
	if _, ok := c.LookupText(source, 0, "ass"); ok {
		t.Fatal("SRT cache entry must not satisfy ASS lookup")
	}
	if _, ok := c.LookupText(source, 1, "srt"); ok {
		t.Fatal("text cache entry must not satisfy another track")
	}
}

func TestSubtitleCacheInvalidatedBySourceMtime(t *testing.T) {
	c, source := newTestCache(t)
	fillEntry(t, c, source, 0, "old extract")

	newTime := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(source, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Lookup(source, 0); ok {
		t.Fatal("expected miss after source mtime changed")
	}

	// Re-filling under the new source identity overwrites, and the stale
	// sibling entry is cleaned up.
	fillEntry(t, c, source, 0, "new extract")
	f, _, ok := c.Lookup(source, 0)
	if !ok {
		t.Fatal("expected hit after refill")
	}
	if got := readAllAndClose(t, f); got != "new extract" {
		t.Fatalf("cached content = %q", got)
	}
	if n := countCacheEntries(t, c); n != 1 {
		t.Fatalf("stale sibling not removed: %d entries", n)
	}
}

func TestSubtitleCacheInvalidatedBySourceSize(t *testing.T) {
	c, source := newTestCache(t)
	fillEntry(t, c, source, 0, "old extract")

	src, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("different length contents!"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Restore the original mtime so only size differs.
	if err := os.Chtimes(source, src.ModTime(), src.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := c.Lookup(source, 0); ok {
		t.Fatal("expected miss after source size changed")
	}
}

func TestSubtitleCacheCommitRefusesChangedSource(t *testing.T) {
	c, source := newTestCache(t)
	fill := c.BeginFill(source, 0)
	if fill == nil {
		t.Fatal("BeginFill returned nil")
	}
	if _, err := fill.Tee(io.Discard).Write([]byte("extract from old source")); err != nil {
		t.Fatal(err)
	}
	// Source replaced mid-extract.
	newTime := time.Now().Add(time.Hour)
	if err := os.Chtimes(source, newTime, newTime); err != nil {
		t.Fatal(err)
	}
	if err := fill.Commit(); err == nil {
		t.Fatal("Commit must refuse when source changed mid-fill")
	}
	if n := countCacheFiles(t, c); n != 0 {
		t.Fatalf("refused commit left %d files", n)
	}
}

func TestSubtitleCacheTeeWriteFailureKeepsServingClient(t *testing.T) {
	c, source := newTestCache(t)
	fill := c.BeginFill(source, 0)
	if fill == nil {
		t.Fatal("BeginFill returned nil")
	}
	// Force temp-file writes to fail (simulates disk full).
	_ = fill.tmp.Close()

	var client strings.Builder
	n, err := fill.Tee(&client).Write([]byte("bytes for the viewer"))
	if err != nil || n != len("bytes for the viewer") {
		t.Fatalf("client write must succeed despite cache failure: n=%d err=%v", n, err)
	}
	if client.String() != "bytes for the viewer" {
		t.Fatalf("client got %q", client.String())
	}
	if err := fill.Commit(); err == nil {
		t.Fatal("Commit must fail after tee write error")
	}
	if _, _, ok := c.Lookup(source, 0); ok {
		t.Fatal("failed fill must not be served")
	}
}

func TestSubtitleCacheEvictionUnderCap(t *testing.T) {
	c, source := newTestCache(t)
	c.maxBytes = 25 // each payload below is 10 bytes

	base := time.Now().Add(-time.Hour)
	for track := 0; track < 3; track++ {
		fillEntry(t, c, source, track, fmt.Sprintf("0123456%03d", track))
		// Pin distinct LRU mtimes: track 0 oldest.
		path := entryPath(t, c, source, track)
		mt := base.Add(time.Duration(track) * time.Minute)
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// 4th commit (10 bytes) pushes the total to 40 > 25; eviction must
	// remove the two oldest entries (tracks 0 and 1) to get back to 20.
	fillEntry(t, c, source, 3, "0123456003")

	for track, want := range map[int]bool{0: false, 1: false, 2: true, 3: true} {
		_, _, ok := c.Lookup(source, track)
		if ok != want {
			t.Errorf("track %d cached = %v, want %v", track, ok, want)
		}
	}
}

func TestServeSUPExtractCacheFlow(t *testing.T) {
	c, source := newTestCache(t)

	extractCalls := 0
	extract := func(_ context.Context, opts StreamExtractOpts) error {
		extractCalls++
		_, err := opts.Writer.Write([]byte("SUP PAYLOAD"))
		return err
	}

	// First request: miss → streamed 200 with no-store, entry committed.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sub.sup", nil)
	if err := c.ServeSUPExtract(rec, req, supExtractOpts(source, 0), extract); err != nil {
		t.Fatal(err)
	}
	if extractCalls != 1 {
		t.Fatalf("extract calls = %d", extractCalls)
	}
	if rec.Body.String() != "SUP PAYLOAD" {
		t.Fatalf("miss body = %q", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("miss Cache-Control = %q", cc)
	}

	// Second request: hit → served from cache, no extract, revalidatable.
	rec = httptest.NewRecorder()
	if err := c.ServeSUPExtract(rec, req, supExtractOpts(source, 0), extract); err != nil {
		t.Fatal(err)
	}
	if extractCalls != 1 {
		t.Fatal("cache hit must not invoke extract")
	}
	if rec.Body.String() != "SUP PAYLOAD" {
		t.Fatalf("hit body = %q", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("hit Cache-Control = %q", cc)
	}
	if rec.Header().Get("Last-Modified") == "" {
		t.Fatal("hit must carry Last-Modified")
	}
	if cl := rec.Header().Get("Content-Length"); cl != "11" {
		t.Fatalf("hit Content-Length = %q", cl)
	}

	// Range request against the cached entry.
	rec = httptest.NewRecorder()
	rangeReq := httptest.NewRequest(http.MethodGet, "/sub.sup", nil)
	rangeReq.Header.Set("Range", "bytes=4-10")
	if err := c.ServeSUPExtract(rec, rangeReq, supExtractOpts(source, 0), extract); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "PAYLOAD" {
		t.Fatalf("range: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// HEAD uses the same cached binary representation and metadata without
	// invoking a fresh extract or returning a body.
	rec = httptest.NewRecorder()
	headReq := httptest.NewRequest(http.MethodHead, "/sub.sup", nil)
	if err := c.ServeSUPExtract(rec, headReq, supExtractOpts(source, 0), extract); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("head: code=%d body=%q", rec.Code, rec.Body.String())
	}
	if extractCalls != 1 {
		t.Fatal("cached HEAD must not invoke extract")
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("head Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "11" {
		t.Fatalf("head Content-Length = %q", got)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("head Accept-Ranges = %q", got)
	}
}

// A windowed request against a cached track must run its extract with the
// cached .sup as input (small file → near-instant window) instead of
// re-demuxing the original media, must never publish its sliced output as a
// cache entry, and must bump the entry's LRU recency.
func TestServeSUPExtractWindowedUsesCachedTrack(t *testing.T) {
	c, source := newTestCache(t)
	fillEntry(t, c, source, 0, "FULL TRACK")

	// Age the entry so the LRU recency bump is observable.
	entry := entryPath(t, c, source, 0)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}

	var got StreamExtractOpts
	extractCalls := 0
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sub.sup?windowed=1&position=1200&duration=3600", nil)
	err := c.ServeSUPExtract(rec, req, windowedSupOpts(source, 0, 1200, 3600), func(_ context.Context, opts StreamExtractOpts) error {
		extractCalls++
		got = opts
		_, err := opts.Writer.Write([]byte("WINDOW SLICE"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if extractCalls != 1 {
		t.Fatalf("extract calls = %d", extractCalls)
	}
	if rec.Body.String() != "WINDOW SLICE" {
		t.Fatalf("windowed body = %q", rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("windowed Cache-Control = %q", cc)
	}
	if got.InputPath != entry {
		t.Fatalf("windowed extract input = %q, want cached entry %q", got.InputPath, entry)
	}
	if !got.InputIsExtractedSup {
		t.Fatal("windowed extract from cache must set InputIsExtractedSup")
	}
	if got.SeekSeconds != 1200 || got.DurationSeconds != 3600 || !got.AllowWindow {
		t.Fatalf("window parameters not preserved: %+v", got)
	}

	// The full-track entry must be untouched, with recency bumped.
	f, _, ok := c.Lookup(source, 0)
	if !ok {
		t.Fatal("full-track entry lost")
	}
	if content := readAllAndClose(t, f); content != "FULL TRACK" {
		t.Fatalf("full-track entry corrupted: %q", content)
	}
	info, err := os.Stat(entry)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(old.Add(time.Minute)) {
		t.Fatalf("windowed serve must bump LRU recency: mtime = %v", info.ModTime())
	}
}

// A window cut from the cached track must start at the last display set a PGS
// decoder can start from, or the screen up at the seek point can't be drawn
// (#2459), and still end where the client asked.
func TestServeSUPExtractWindowedStartsAtDecoderReset(t *testing.T) {
	// Epochs start at 100 s and 1000 s; every other set is a normal one.
	var cues []float64
	for at := 100.0; at <= 1100; at += 20 {
		cues = append(cues, at)
	}
	track := testSupStream(cues, 0)
	for offset, n := 0, 0; offset < len(track); offset += 13 + int(binary.BigEndian.Uint16(track[offset+11:])) {
		if track[offset+10] == 0x16 {
			if at := cues[n]; at != 100 && at != 1000 {
				track[offset+13+7] = 0
			}
			n++
		}
	}
	for _, tc := range []struct {
		name                       string
		position, duration         float64
		wantPosition, wantDuration float64
	}{
		{"inside an epoch", 1090, 600, 1000, 690},
		{"open to the end", 1090, 0, 1000, 0},
		{"too far into an epoch", 990, 600, 990, 600},
		{"before the first set", 50, 600, 0, 650},
		{"past a cut-off last header", 1200, 600, 1000, 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, source := newTestCache(t)
			fillEntry(t, c, source, 0, string(track)+"PG\x00")
			req := httptest.NewRequest(http.MethodGet, "/sub.sup", nil)
			var got StreamExtractOpts
			err := c.ServeSUPExtract(httptest.NewRecorder(), req, windowedSupOpts(source, 0, tc.position, tc.duration), func(_ context.Context, opts StreamExtractOpts) error {
				got = opts
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.SeekSeconds != tc.wantPosition || got.DurationSeconds != tc.wantDuration {
				t.Fatalf("window at %gs for %gs read from %gs for %gs, want %gs for %gs", tc.position, tc.duration,
					got.SeekSeconds, got.DurationSeconds, tc.wantPosition, tc.wantDuration)
			}
		})
	}
}

type countingReader struct {
	io.Reader
	reads int
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.reads++
	return r.Reader.Read(p)
}

// Every window cut from the cached track looks for its decoder reset, so a
// seek late in a long track must not cost a read per segment before it.
func TestReadSupDecoderResetLateInLongTrack(t *testing.T) {
	var cues []float64
	for at := 1.0; at <= 9000; at++ {
		cues = append(cues, at)
	}
	track := testSupStream(cues, 0)
	f := &countingReader{Reader: bytes.NewReader(track)}
	reset, ok := readSupDecoderReset(t.Context(), f, 8990.5)
	if !ok || reset != 8990 {
		t.Fatalf("reset = %g, %v, want 8990, true", reset, ok)
	}
	if limit := len(track)/supScanBufferBytes + 2; f.reads > limit {
		t.Fatalf("read a %d-byte track in %d reads, want at most %d", len(track), f.reads, limit)
	}
}

// A cached track its storage doesn't answer for costs the window its lead-in,
// not the window itself. A pipe nobody writes to holds up the open.
func TestWindowFromDecoderResetGivesUpOnStalledStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stalled.sup")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip("cannot create a named pipe:", err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
			_ = f.Close()
		}
	})
	want := StreamExtractOpts{InputPath: path, SeekSeconds: 1090, DurationSeconds: 600}
	got := make(chan StreamExtractOpts, 1)
	go func() { got <- windowFromDecoderReset(context.Background(), want, 10*time.Millisecond) }()
	select {
	case opts := <-got:
		if opts.SeekSeconds != want.SeekSeconds || opts.DurationSeconds != want.DurationSeconds {
			t.Fatalf("window = %g for %g, want %g for %g", opts.SeekSeconds, opts.DurationSeconds, want.SeekSeconds, want.DurationSeconds)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the window waited for a stalled read")
	}
}

// waitForDecoderResetScans waits until no search holds a place, those that
// outlived their window included.
func waitForDecoderResetScans(t *testing.T) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for i := range cap(supDecoderResetScans) {
		select {
		case supDecoderResetScans <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d searches never ended", cap(supDecoderResetScans)-i)
		}
	}
	for range cap(supDecoderResetScans) {
		<-supDecoderResetScans
	}
}

// Searches stuck on stalled storage outlive their windows. They must not pile
// up with every seek, and once the storage answers windows get their lead-in
// again.
func TestWindowFromDecoderResetBoundsStuckSearches(t *testing.T) {
	dir := t.TempDir()
	stalled, healthy := filepath.Join(dir, "stalled.sup"), filepath.Join(dir, "healthy.sup")
	if err := syscall.Mkfifo(stalled, 0o600); err != nil {
		t.Skip("cannot create a named pipe:", err)
	}
	// The writer stays open, so a search that only now reaches its open gets
	// through too.
	release := sync.OnceFunc(func() {
		if f, err := os.OpenFile(stalled, os.O_RDWR, 0); err == nil {
			t.Cleanup(func() { _ = f.Close() })
		}
	})
	t.Cleanup(release)
	if err := os.WriteFile(healthy, testSupStream([]float64{1, 1000}, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	from := func(path string, wait time.Duration) float64 {
		return windowFromDecoderReset(context.Background(), StreamExtractOpts{InputPath: path, SeekSeconds: 1090}, wait).SeekSeconds
	}
	waitForDecoderResetScans(t) // an earlier test may have left one
	var seeks sync.WaitGroup
	for range 3 * cap(supDecoderResetScans) {
		seeks.Go(func() { from(stalled, 10*time.Millisecond) })
	}
	seeks.Wait()
	if at := from(healthy, 10*time.Second); at != 1090 {
		t.Fatalf("with every search stuck, the window starts at %g, want 1090: searches are not bounded", at)
	}
	release()
	waitForDecoderResetScans(t)
	if at := from(healthy, 10*time.Second); at != 1000 {
		t.Fatalf("after the storage answered, the window starts at %g, want 1000", at)
	}
}

// A windowed miss must trigger exactly one detached background warm no
// matter how many windowed requests arrive while it runs, and once the warm
// commits, the next windowed request extracts from the cached track.
func TestServeSUPExtractWindowedMissWarmsOnce(t *testing.T) {
	c, source := newTestCache(t)

	var (
		mu          sync.Mutex
		warmOpts    []StreamExtractOpts
		windowOpts  []StreamExtractOpts
		warmRelease = make(chan struct{})
	)
	extract := func(_ context.Context, opts StreamExtractOpts) error {
		if opts.AllowWindow {
			mu.Lock()
			windowOpts = append(windowOpts, opts)
			mu.Unlock()
			_, err := opts.Writer.Write([]byte("WINDOW SLICE"))
			return err
		}
		mu.Lock()
		warmOpts = append(warmOpts, opts)
		mu.Unlock()
		<-warmRelease
		_, err := opts.Writer.Write([]byte("FULL TRACK"))
		return err
	}

	// N windowed misses: each still streams its own windowed slice from the
	// original file; only the first starts a warm (BeginFill coalescing keeps
	// the rest out — deterministic because the in-flight slot is reserved
	// synchronously before ServeSUPExtract returns).
	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sub.sup?windowed=1&position=100&duration=3600", nil)
		if err := c.ServeSUPExtract(rec, req, windowedSupOpts(source, 0, 100, 3600), extract); err != nil {
			t.Fatal(err)
		}
		if rec.Body.String() != "WINDOW SLICE" {
			t.Fatalf("windowed body = %q", rec.Body.String())
		}
	}
	close(warmRelease)
	waitForCacheEntry(t, c, source, 0)

	mu.Lock()
	if len(warmOpts) != 1 {
		t.Fatalf("warm extracts = %d, want exactly 1", len(warmOpts))
	}
	warm := warmOpts[0]
	if warm.InputPath != source || warm.SeekSeconds != 0 || warm.DurationSeconds != 0 || warm.AllowWindow || warm.InputIsExtractedSup {
		t.Fatalf("warm must be a full-track extract of the original file: %+v", warm)
	}
	if len(windowOpts) != 4 {
		t.Fatalf("windowed extracts = %d, want 4", len(windowOpts))
	}
	for _, wo := range windowOpts {
		if wo.InputPath != source || wo.InputIsExtractedSup {
			t.Fatalf("pre-warm windowed extract must read the original file: %+v", wo)
		}
	}
	mu.Unlock()

	// Warm committed → the next windowed request reads the cached track.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sub.sup?windowed=1&position=200&duration=3600", nil)
	if err := c.ServeSUPExtract(rec, req, windowedSupOpts(source, 0, 200, 3600), extract); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	last := windowOpts[len(windowOpts)-1]
	mu.Unlock()
	if last.InputPath != entryPath(t, c, source, 0) || !last.InputIsExtractedSup {
		t.Fatalf("post-warm windowed extract must read the cached track: %+v", last)
	}
}

// A warm that races an already-in-flight client fill must skip (BeginFill
// coalescing) and release its warm slot for other tracks.
func TestWarmInBackgroundSkipsInFlightFill(t *testing.T) {
	c, source := newTestCache(t)

	clientFill := c.BeginFill(source, 0)
	if clientFill == nil {
		t.Fatal("BeginFill returned nil")
	}
	warmed := make(chan struct{}, 1)
	c.WarmInBackground(supExtractOpts(source, 0), func(_ context.Context, opts StreamExtractOpts) error {
		warmed <- struct{}{}
		_, err := opts.Writer.Write([]byte("WARM"))
		return err
	})

	// The skipped warm must have released its slot synchronously: all
	// subtitleCacheWarmSlots slots are still available.
	for track := 1; track <= subtitleCacheWarmSlots; track++ {
		c.WarmInBackground(supExtractOpts(source, track), func(_ context.Context, opts StreamExtractOpts) error {
			_, err := opts.Writer.Write([]byte("FULL TRACK"))
			return err
		})
	}
	for track := 1; track <= subtitleCacheWarmSlots; track++ {
		waitForCacheEntry(t, c, source, track)
	}

	select {
	case <-warmed:
		t.Fatal("warm for an in-flight track must not run")
	default:
	}
	clientFill.Discard()
}

func TestServeSUPExtractDiscardsOnExtractError(t *testing.T) {
	c, source := newTestCache(t)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sub.sup", nil)
	wantErr := errors.New("ffmpeg exploded")
	err := c.ServeSUPExtract(rec, req, supExtractOpts(source, 0), func(_ context.Context, opts StreamExtractOpts) error {
		_, _ = opts.Writer.Write([]byte("PARTIAL"))
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v", err)
	}
	if _, _, ok := c.Lookup(source, 0); ok {
		t.Fatal("partial extract must not be cached")
	}
	if n := countCacheFiles(t, c); n != 0 {
		t.Fatalf("failed extract left %d files", n)
	}
}

// entryPath computes the committed entry path for source+track.
func entryPath(t *testing.T, c *SubtitleCache, source string, track int) string {
	t.Helper()
	src, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(c.dir(), subtitleCacheFormatKey(source, track, src.ModTime(), src.Size(), "sup"))
}

// countCacheEntries counts committed .sup entries in the cache dir.
func countCacheEntries(t *testing.T, c *SubtitleCache) int {
	t.Helper()
	return countMatching(t, c, func(name string) bool {
		return strings.HasSuffix(name, ".sup") && !strings.Contains(name, ".part-")
	})
}

// countCacheFiles counts every file in the cache dir, temp files included.
func countCacheFiles(t *testing.T, c *SubtitleCache) int {
	t.Helper()
	return countMatching(t, c, func(string) bool { return true })
}

func countMatching(t *testing.T, c *SubtitleCache, match func(string) bool) int {
	t.Helper()
	entries, err := os.ReadDir(c.dir())
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if match(e.Name()) {
			n++
		}
	}
	return n
}

func TestSubtitleCacheTextRejectsSourceChangedDuringExtraction(t *testing.T) {
	cache, source := newTestCache(t)
	data, err := cache.ExtractText(t.Context(), source, 0, "srt", func(context.Context) ([]byte, error) {
		if err := os.WriteFile(source, []byte("replacement source with a different size"), 0o600); err != nil {
			return nil, err
		}
		return []byte("old source subtitle"), nil
	})
	if err != nil || string(data) != "old source subtitle" {
		t.Fatalf("current extraction: %q %v", data, err)
	}
	if _, ok := cache.LookupText(source, 0, "srt"); ok {
		t.Fatal("old extract cached under replacement source")
	}
}
