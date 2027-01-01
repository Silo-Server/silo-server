package playback

import (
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
	"testing"
	"time"
)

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

// newTestCache builds a cache rooted under a temp transcode dir and returns
// it with the path of a fake source media file.
func newTestCache(t *testing.T) (*SubtitleCache, string) {
	t.Helper()
	base := t.TempDir()
	// The cache refuses a transcode dir writable by its group, which
	// t.TempDir creates under a 002 umask.
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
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

func readAllAndClose(t *testing.T, f *os.File) string {
	t.Helper()
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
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

// The cache must not use a cache dir another local account could control,
// which could hold entries that account wrote, and an entry must not resolve
// outside the cache dir or to anything but a regular file.
func TestSubtitleCacheRefusesEntriesOthersControl(t *testing.T) {
	const planted = "PLANTED-ENTRY"
	for _, tc := range []struct {
		name string
		// prepare sets up the cache dir and returns the directory its
		// entries resolve in, or "" to plant no entries.
		prepare func(t *testing.T, dir string) string
		// plant creates one entry from the file outside the cache.
		plant func(t *testing.T, entry, outside string)
		// usable reports whether the cache dir still takes fills.
		usable bool
	}{
		{name: "entry symlinked outside the cache", plant: linkEntry, usable: true, prepare: func(t *testing.T, dir string) string {
			mkdirMode(t, dir, 0o700)
			return dir
		}},
		{name: "entry is a symlink to a directory", plant: linkEntryToDir, usable: true, prepare: func(t *testing.T, dir string) string {
			mkdirMode(t, dir, 0o700)
			return dir
		}},
		{name: "cache dir writable by other users", plant: copyEntry, prepare: func(t *testing.T, dir string) string {
			mkdirMode(t, dir, 0o777)
			return dir
		}},
		{name: "cache dir is a symlink", plant: copyEntry, prepare: func(t *testing.T, dir string) string {
			target := t.TempDir()
			if err := os.Symlink(target, dir); err != nil {
				t.Fatal(err)
			}
			return target
		}},
		// Another account that can write the transcode dir could rename a
		// private cache dir aside and put its own in its place.
		{name: "transcode dir writable by other users", plant: copyEntry, prepare: func(t *testing.T, dir string) string {
			if err := os.Chmod(filepath.Dir(dir), 0o777); err != nil {
				t.Fatal(err)
			}
			mkdirMode(t, dir, 0o700)
			return dir
		}},
		{name: "existing 0755 cache dir of this user", usable: true, prepare: func(t *testing.T, dir string) string {
			mkdirMode(t, dir, 0o755)
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, source := newTestCache(t)
			outside := filepath.Join(t.TempDir(), "private")
			if err := os.WriteFile(outside, []byte(planted), 0o600); err != nil {
				t.Fatal(err)
			}
			if plantDir := tc.prepare(t, c.dir()); plantDir != "" {
				plantEntries(t, plantDir, source, outside, tc.plant)
			}

			if f, _, ok := c.Lookup(source, 0); ok {
				t.Errorf("Lookup served %q", readAllAndClose(t, f))
			}
			if data, ok := c.LookupText(source, 0, "srt"); ok {
				t.Errorf("LookupText served %q", data)
			}
			// Hold every warm slot so a windowed miss does not start a warm.
			for range cap(c.warmSem) {
				c.warmSem <- struct{}{}
			}
			var windowInput string
			if err := c.ServeSUPExtract(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/sub.sup?windowed=1", nil),
				windowedSupOpts(source, 0, 60, 600), func(_ context.Context, opts StreamExtractOpts) error {
					windowInput = opts.InputPath
					return nil
				}); err != nil {
				t.Fatal(err)
			}
			if windowInput != source {
				t.Errorf("windowed extract read %q, want the source", windowInput)
			}
			for range cap(c.warmSem) {
				<-c.warmSem
			}

			for _, opts := range []StreamExtractOpts{supExtractOpts(source, 0), {InputPath: source, SourceCodec: "subrip"}} {
				fresh := "fresh " + opts.SourceCodec
				rec := httptest.NewRecorder()
				if err := c.ServeExtract(rec, httptest.NewRequest(http.MethodGet, "/subtitle", nil), opts, func(_ context.Context, opts StreamExtractOpts) error {
					_, err := io.WriteString(opts.Writer, fresh)
					return err
				}); err != nil || rec.Body.String() != fresh {
					t.Errorf("%s served %q, %v; want a fresh extract", opts.SourceCodec, rec.Body.String(), err)
				}
			}
			if f, _, ok := c.Lookup(source, 0); ok {
				if got := readAllAndClose(t, f); !tc.usable || got != "fresh hdmv_pgs_subtitle" {
					t.Errorf("after the fill Lookup served %q", got)
				}
			} else if tc.usable {
				t.Error("the fill was not cached")
			}
			if data, err := os.ReadFile(outside); err != nil || string(data) != planted {
				t.Errorf("file outside the cache now holds %q, %v", data, err)
			}
		})
	}
}

func mkdirMode(t *testing.T, dir string, perm os.FileMode) {
	t.Helper()
	if err := os.Mkdir(dir, perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, perm); err != nil {
		t.Fatal(err)
	}
}

// plantEntries plants the sup, srt and vtt entries for source's track 0 in
// dir with plant.
func plantEntries(t *testing.T, dir, source, outside string, plant func(t *testing.T, entry, outside string)) {
	t.Helper()
	src, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"sup", "srt", "vtt"} {
		plant(t, filepath.Join(dir, subtitleCacheFormatKey(source, 0, src.ModTime(), src.Size(), format)), outside)
	}
}

func linkEntry(t *testing.T, entry, outside string) {
	t.Helper()
	if err := os.Symlink(outside, entry); err != nil {
		t.Fatal(err)
	}
}

func copyEntry(t *testing.T, entry, outside string) {
	t.Helper()
	data, err := os.ReadFile(outside)
	if err == nil {
		err = os.WriteFile(entry, data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// linkEntryToDir plants a symlink that stays inside the cache dir but names
// a directory.
func linkEntryToDir(t *testing.T, entry, _ string) {
	t.Helper()
	target := filepath.Base(entry) + ".dir"
	if err := os.Mkdir(filepath.Join(filepath.Dir(entry), target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, entry); err != nil {
		t.Fatal(err)
	}
}
