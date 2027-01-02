package embeddedsub

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/matroska"
)

const (
	videoTrack     = 1
	textTrack      = 3
	forcedTrack    = 4
	pgsTrack       = 5
	assTrack       = 6
	strippedTrack  = 7
	lacedTrack     = 8
	scannedTrack   = 9
	uncuedTrack    = 10
	defaultTrack   = 11
	lzoTrack       = 12
	encryptedTrack = 13
)

var assHeader = []byte("[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname\nStyle: Default,Arial\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")

// videoBlock is a keyframe of the video track: data no subtitle read
// should touch.
func videoBlock(rel int16, size int) fixtureBlock {
	return fixtureBlock{track: videoTrack, rel: rel, simple: true, frames: [][]byte{bytes.Repeat([]byte{0xAA}, size)}, cue: cueNone}
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// libraryFixture is one file with a track for each layout the reader
// handles. Large video blocks sit between the subtitle blocks.
func libraryFixture(t testing.TB) mkvFixture {
	pgs := zlibBytes(t, bytes.Repeat([]byte{0x16, 0x00, 0x03, 1, 2, 3}, 2000))
	assEvent := func(n int, text string) []byte {
		return zlibBytes(t, []byte(string(rune('0'+n))+",0,Default,,0,0,0,,"+text))
	}
	return mkvFixture{
		tracks: []fixtureTrack{
			{number: videoTrack, uid: 0x11, kind: matroska.TrackTypeVideo, codec: "V_MPEG4/ISO/AVC"},
			{number: textTrack, uid: 0x33, codec: "S_TEXT/UTF8"},
			{number: forcedTrack, uid: 0x44, codec: "S_TEXT/UTF8", extra: [][]byte{
				strEl(matroska.IDLanguage, "ger"), strEl(matroska.IDLanguageBCP47, "de-CH"), strEl(matroska.IDName, "Forced"),
				uintEl(matroska.IDFlagForced, 1), uintEl(matroska.IDFlagDefault, 0), uintEl(matroska.IDFlagHearingImpaired, 1)}},
			{number: pgsTrack, uid: 0x55, codec: "S_HDMV/PGS", extra: [][]byte{encodingEl(1, matroska.CompressionZlib, nil)}},
			{number: assTrack, uid: 0x66, codec: "S_TEXT/ASS", private: zlibBytes(t, assHeader),
				extra: [][]byte{encodingEl(3, matroska.CompressionZlib, nil)}},
			{number: strippedTrack, uid: 0x77, codec: "S_TEXT/UTF8", extra: [][]byte{encodingEl(1, matroska.CompressionHeaderStripping, []byte("Line: "))}},
			{number: lacedTrack, uid: 0x88, codec: "S_TEXT/UTF8"},
			{number: scannedTrack, uid: 0x99, codec: "S_TEXT/UTF8"},
			{number: uncuedTrack, uid: 0xAA, codec: "S_TEXT/UTF8"},
			{number: defaultTrack, uid: 0xBB, codec: "S_TEXT/UTF8", extra: [][]byte{uintEl(matroska.IDDefaultDuration, 1_500_000_000)}},
			{number: lzoTrack, uid: 0xCC, codec: "S_TEXT/UTF8", extra: [][]byte{encodingEl(1, matroska.CompressionLZO, nil)}},
			{number: encryptedTrack, uid: 0xDD, codec: "S_TEXT/UTF8", extra: [][]byte{el(matroska.IDContentEncodings,
				el(matroska.IDContentEncoding, uintEl(matroska.IDContentEncodingType, 1)))}},
		},
		frameCounts: map[uint64]int64{0x33: 3, 0x44: 5},
		clusters: []fixtureCluster{
			{ticks: 0, crc: true, blocks: []fixtureBlock{
				videoBlock(0, 100_000),
				textBlock(textTrack, 500, 2000, "First"),
				textBlock(forcedTrack, 1000, 1500, "Erste"),
				{track: pgsTrack, rel: 1000, frames: [][]byte{pgs}, duration: -1},
				{track: assTrack, rel: 1200, frames: [][]byte{assEvent(1, "{\\i1}Styled{\\i0}")}, duration: 1800},
				{track: strippedTrack, rel: 1500, frames: [][]byte{[]byte("one")}, duration: 700},
				{track: lacedTrack, rel: 2000, lacing: 1, frames: [][]byte{[]byte("x1"), bytes.Repeat([]byte("y"), 300), []byte("x3")}, duration: 3000},
				{track: scannedTrack, rel: 2500, frames: [][]byte{[]byte("scan one")}, duration: 900, cue: cueWithoutPosition},
				videoBlock(3000, 120_000),
				{track: scannedTrack, rel: 3500, simple: true, frames: [][]byte{[]byte("scan two")}, duration: -1, cue: cueWithoutPosition},
				{track: uncuedTrack, rel: 3600, frames: [][]byte{[]byte("no cue")}, duration: 500, cue: cueNone},
				{track: defaultTrack, rel: 3700, simple: true, frames: [][]byte{[]byte("default")}, duration: -1},
			}},
			{ticks: 5000, blocks: []fixtureBlock{
				videoBlock(0, 150_000),
				{track: textTrack, rel: 100, frames: [][]byte{[]byte("Second")}, duration: 1000, cueDuration: true},
				{track: pgsTrack, rel: 200, frames: [][]byte{zlibBytes(t, []byte{0x80, 0x00, 0x00})}, duration: -1},
				{track: lacedTrack, rel: 300, lacing: 3, frames: [][]byte{[]byte("e1"), []byte("e22"), []byte("e3")}, duration: 1000},
				{track: lacedTrack, rel: 2000, lacing: 2, frames: [][]byte{[]byte("f1"), []byte("f2")}, duration: 999},
				{track: strippedTrack, rel: 2500, simple: true, frames: [][]byte{[]byte("two")}, duration: -1, references: true},
				textBlock(textTrack, 4000, 500, "Third {\\an8}"),
			}},
		},
	}
}

func readFixture(t *testing.T, f mkvFixture) (string, *Index) {
	t.Helper()
	path := writeFixture(t, f.build())
	idx, err := ReadIndex(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	return path, idx
}

type wantPacket struct {
	pts, duration time.Duration
	data          string
}

// FFmpeg reads a laced frame's text on into the next one, and can end a packet
// at another time when its block leaves the duration out, so neither packet can
// be converted without it.
func TestStandalonePackets(t *testing.T) {
	path, idx := readFixture(t, libraryFixture(t))
	for number, want := range map[uint64]bool{textTrack: true, lacedTrack: false, defaultTrack: false} {
		res, err := ReadPackets(t.Context(), path, idx, number, WholeFrom, WholeTo, ReadOptions{})
		if err != nil || len(res.Packets) == 0 {
			t.Fatalf("track %d: %+v, %v", number, res, err)
		}
		for _, p := range res.Packets {
			if p.Standalone() != want {
				t.Errorf("track %d, packet %q: Standalone = %v, want %v", number, p.Data, !want, want)
			}
		}
	}
}

func TestReadPacketsRefusals(t *testing.T) {
	path, idx := readFixture(t, libraryFixture(t))
	// The PGS track's first packet decompresses to 12 kB.
	if _, err := ReadPackets(context.Background(), path, idx, pgsTrack, WholeFrom, WholeTo, ReadOptions{MaxBytes: 8 << 10}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over the memory limit: err = %v", err)
	}
	// A limit hit while walking a cluster for cues without relative
	// positions is the same refusal, never a partial read reported as damage.
	for limit := int64(1); limit <= 64; limit++ {
		res, err := ReadPackets(context.Background(), path, idx, scannedTrack, WholeFrom, WholeTo, ReadOptions{MaxBytes: limit})
		if err == nil && len(res.Packets) == 2 {
			continue
		}
		if !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrDamaged) {
			t.Fatalf("scanned read with a %d-byte limit: %d packets, err = %v", limit, len(res.Packets), err)
		}
	}
	tests := []struct {
		number uint64
		want   error
	}{
		{uncuedTrack, ErrNoCues},
		{forcedTrack, ErrIncompleteCues},
		{lzoTrack, ErrUnsupported},
		{encryptedTrack, ErrUnsupported},
		{42, ErrTrackNotFound},
	}
	for _, tt := range tests {
		if _, err := ReadPackets(context.Background(), path, idx, tt.number, WholeFrom, WholeTo, ReadOptions{}); !errors.Is(err, tt.want) {
			t.Errorf("track %d: err = %v, want %v", tt.number, err, tt.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadPackets(ctx, path, idx, textTrack, WholeFrom, WholeTo, ReadOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: err = %v", err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackets(context.Background(), path, idx, textTrack, WholeFrom, WholeTo, ReadOptions{}); !errors.Is(err, ErrFileChanged) {
		t.Errorf("changed file: err = %v", err)
	}
}

func TestParseBlockRejectsBadLacing(t *testing.T) {
	head := []byte{0x83, 0x00, 0x00}
	tests := map[string][]byte{
		"no lace count":            append(head, 1<<1),
		"Xiph sizes past the end":  append(head, 1<<1, 2, 200, 1),
		"fixed sizes don't divide": append(head, 2<<1, 1, 'a', 'b', 'c'),
		"EBML first size past end": append(head, 3<<1, 1, 0x90, 'a'),
		"header cut off":           {0x83, 0x00},
	}
	for name, b := range tests {
		if _, _, err := parseBlock(b); !errors.Is(err, errCorrupt) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestSharedIndexOutlivesFirstStart(t *testing.T) {
	path := writeFixture(t, libraryFixture(t).build())
	firstFile, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Open(path)
	if err != nil {
		_ = firstFile.Close()
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache(1 << 20)
		movie := NewVerifiedFile(firstFile, "original")
		second := NewVerifiedFile(other, "original")
		defer second.Release()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		key := cacheKey{path: path, revision: movie.Revision()}
		resume := make(chan struct{})
		first := make(chan error, 1)
		want := &Index{}
		go func() {
			_, err := cache.index(ctx, key, movie, func(context.Context) (*Index, error) {
				<-resume
				_, err := firstFile.Stat()
				return want, err
			})
			movie.Release()
			first <- err
		}()
		synctest.Wait()
		survivor := make(chan error, 1)
		go func() {
			idx, err := cache.IndexFile(t.Context(), second)
			if err == nil && idx != want {
				err = errors.New("second start did not join the shared index read")
			}
			survivor <- err
		}()
		synctest.Wait()
		cancel()
		err := <-first
		close(resume)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("first start: %v", err)
		}
		if err := <-survivor; err != nil {
			t.Errorf("surviving start: %v", err)
		}
		if _, err := firstFile.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("index read left the file open: %v", err)
		}
	})
}

func TestVerifiedSubtitleFileSurvivesPathReplacement(t *testing.T) {
	path := writeFixture(t, libraryFixture(t).build())
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	movie := NewVerifiedFile(file, "original")
	defer movie.Release()
	cache := NewCache(1 << 20)
	byPath, err := cache.Index(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	idx, err := cache.IndexFile(t.Context(), movie)
	if err != nil || idx == byPath {
		t.Fatalf("index must come from the open file: %v", err)
	}
	again, err := cache.IndexFile(t.Context(), movie)
	if err != nil || again != idx {
		t.Fatalf("verified index was not reused: %v", err)
	}
	res, err := ReadPackets(t.Context(), path, idx, textTrack, WholeFrom, WholeTo, ReadOptions{Source: movie})
	if err != nil || len(res.Packets) == 0 || string(res.Packets[0].Data) != "First" {
		t.Fatalf("read from the open file: %v", err)
	}
	if _, err := file.Stat(); err != nil {
		t.Fatalf("reader closed the caller's file: %v", err)
	}
}

func TestVerifiedPathChecksEachOpen(t *testing.T) {
	ctx := t.Context()
	path, _ := readFixture(t, libraryFixture(t))
	rev, err := fspath.CurrentFileRevision(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if rev == "" {
		t.Skip("no file revision on this host")
	}
	cache := NewCache(1 << 20)
	movie := NewVerifiedPath(path, rev)
	idx, err := cache.IndexFile(ctx, movie)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, idx.ModTime, idx.ModTime); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackets(ctx, path, idx, textTrack, WholeFrom, WholeTo, ReadOptions{Source: movie}); !errors.Is(err, ErrFileChanged) {
		t.Fatalf("accepted replacement packets for an earlier revision: %v", err)
	}
	if _, err := NewCache(1<<20).IndexFile(ctx, movie); !errors.Is(err, ErrFileChanged) {
		t.Fatalf("indexed a replacement under an earlier revision: %v", err)
	}
	newRev, err := fspath.CurrentFileRevision(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if next, err := cache.IndexFile(ctx, NewVerifiedPath(path, newRev)); err != nil || next == idx {
		t.Fatalf("expected a fresh index for the replacement: %v", err)
	}
}

func TestCacheKeysOnFileVersion(t *testing.T) {
	path, _ := readFixture(t, libraryFixture(t))
	c := NewCache(1 << 20)
	ctx := context.Background()
	a, err := c.Index(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Index(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("second lookup read the index again")
	}
	// Every lookup stats the file within its context, cached or not, so a
	// stat on a stalled mount can't hold a caller whose context ended.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.Index(ended, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup with an ended context: err = %v", err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	fresh, err := c.Index(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if fresh == a {
		t.Fatal("a changed file kept its old index")
	}

	// A budget smaller than two indexes keeps only the latest.
	small := NewCache(a.memSize() + 1)
	other, _ := readFixture(t, libraryFixture(t))
	if _, err := small.Index(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := small.Index(ctx, other); err != nil {
		t.Fatal(err)
	}
	if len(small.entries) != 1 || small.used > small.maxBytes {
		t.Fatalf("cache holds %d entries, %d of %d bytes", len(small.entries), small.used, small.maxBytes)
	}
}

func TestPacketReadsBoundAbandonedWork(t *testing.T) {
	for _, sameWindow := range []bool{true, false} {
		name := "across windows"
		if sameWindow {
			name = "repeated window"
		}
		t.Run(name, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "movie")
			if err != nil {
				t.Fatal(err)
			}
			movie := NewVerifiedFile(file, "original")
			releaseMovie := sync.OnceFunc(movie.Release)
			defer releaseMovie()
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer func() {
					unblock()
					synctest.Wait()
				}()
				var started atomic.Int32
				key := packetReadKey{source: cacheKey{path: "/media/a.mkv"}, number: 3}
				for i := range maxPacketReads + 1 {
					if !sameWindow {
						key.from = time.Duration(i) * time.Second
					}
					ctx, cancel := context.WithCancel(t.Context())
					done := make(chan error, 1)
					go func() {
						_, err := runPacketRead(ctx, key, movie, func(func(*Result, error, time.Duration)) (*Result, error) {
							_, err := runJobs(ctx, 2, 2, func(int) bool {
								started.Add(1)
								<-release
								return true
							})
							return nil, err
						})
						done <- err
					}()
					synctest.Wait()
					cancel()
					wantErr := context.Canceled
					if (sameWindow && i > 0) || i == maxPacketReads {
						wantErr = ErrReadBusy
					}
					if err := <-done; !errors.Is(err, wantErr) {
						t.Fatalf("window %d: %v, want %v", i, err, wantErr)
					}
				}
				want := int32(2 * maxPacketReads)
				if sameWindow {
					want = 2
				}
				if got := started.Load(); got != want {
					t.Fatalf("started %d blocked packet workers, want %d", got, want)
				}
				releaseMovie()
				if _, err := file.Stat(); err != nil {
					t.Fatalf("caller cancellation closed the workers' file: %v", err)
				}
				unblock()
				synctest.Wait()
				if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("last worker left the file open: %v", err)
				}
				if _, err := runPacketRead(t.Context(), key, nil, func(func(*Result, error, time.Duration)) (*Result, error) { return &Result{}, nil }); err != nil {
					t.Fatalf("read after blocked workers exit: %v", err)
				}
				if _, err := runPacketRead(t.Context(), key, nil, func(func(*Result, error, time.Duration)) (*Result, error) { panic("bad packet") }); err == nil {
					t.Fatal("packet read panic did not fail the caller")
				}
				if _, err := runPacketRead(t.Context(), key, nil, func(func(*Result, error, time.Duration)) (*Result, error) { return &Result{}, nil }); err != nil {
					t.Fatalf("read after a panic: %v", err)
				}
			})
		})
	}
}

// slowReaderAt takes delay over every read, as a mount of remote storage
// that fetches a large chunk for each small read does.
type slowReaderAt struct {
	r     io.ReaderAt
	delay time.Duration
	reads atomic.Int32
}

func (s *slowReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.reads.Add(1)
	time.Sleep(s.delay) //nolint:forbidigo // Inside a synctest bubble this only advances the fake clock.
	return s.r.ReadAt(p, off)
}

// On storage where every read takes a second, a whole read with SlowRead
// gives way after its first round of reads instead of reading every cue for
// minutes. A track whose reads all went out in that round still comes back
// whole: nothing is left to refuse.
func TestSlowReadsGiveWay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cues     int
		giveWay  bool
		maxReads int32
	}{
		{name: "many cues", cues: 64, giveWay: true, maxReads: 2 * slowReadSample},
		{name: "one round of cues", cues: slowReadSample, maxReads: slowReadSample},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mkvFixture{tracks: []fixtureTrack{{number: textTrack, uid: 0x3003, codec: "S_TEXT/UTF8"}}}
			for i := range tc.cues {
				f.clusters = append(f.clusters, fixtureCluster{ticks: uint64(i) * 10_000,
					blocks: []fixtureBlock{textBlock(textTrack, 0, 1000, "line")}})
			}
			data := f.build()
			_, idx := readFixture(t, f)
			track, ok := idx.Track(textTrack)
			if !ok {
				t.Fatal("fixture has no text track")
			}
			synctest.Test(t, func(t *testing.T) {
				src := &slowReaderAt{r: bytes.NewReader(data), delay: time.Second}
				r := newFileReader(t.Context(), src, DefaultConcurrency)
				r.giveWayWhenSlow(250 * time.Millisecond)
				res, err := readMatroskaPackets(t.Context(), r, newBudget(0), idx, track, WholeFrom, WholeTo, ReadOptions{}, DefaultConcurrency)
				if got := src.reads.Load(); got > tc.maxReads {
					t.Fatalf("made %d reads, want at most %d", got, tc.maxReads)
				}
				if tc.giveWay {
					if !errors.Is(err, ErrSlowReads) {
						t.Fatalf("err = %v, want ErrSlowReads", err)
					}
					return
				}
				if err != nil || len(res.Packets) != tc.cues {
					t.Fatalf("read %d packets, err %v; want %d", len(res.Packets), err, tc.cues)
				}
			})
		})
	}
}

// sparseReaderAt serves a large virtual file without allocating its body,
// counts bytes read, and aborts with errRunawayRead past abortAfter so tests
// fail promptly against unbounded readers.
type sparseReaderAt struct {
	size       int64
	abortAfter int64
	bytes      atomic.Int64
	reads      atomic.Int64
	fill       func(p []byte, off int64)
}

var errRunawayRead = errors.New("test: runaway source read")

func (s *sparseReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= s.size {
		return 0, io.EOF
	}
	n := len(p)
	var err error
	if int64(n) > s.size-off {
		n = int(s.size - off)
		err = io.EOF
	}
	s.reads.Add(1)
	if s.abortAfter > 0 && s.bytes.Add(int64(n)) > s.abortAfter {
		return 0, errRunawayRead
	}
	clear(p[:n])
	if s.fill != nil {
		s.fill(p[:n], off)
	}
	return n, err
}

func copyRange(dst []byte, dstOff int64, src []byte, srcOff int64) {
	lo := max(dstOff, srcOff)
	hi := min(dstOff+int64(len(dst)), srcOff+int64(len(src)))
	if lo < hi {
		copy(dst[lo-dstOff:], src[lo-srcOff:hi-srcOff])
	}
}

func unknownClusterHeader(ticks uint64) []byte {
	// 4-byte Cluster ID + 1-byte unknown size (0xFF) + Timestamp element.
	b := matroska.AppendID(nil, matroska.IDCluster)
	b = append(b, 0xFF)
	return matroska.AppendUint(b, matroska.IDClusterTimestamp, ticks)
}

func TestCraftedCuesBoundSourceReads(t *testing.T) {
	t.Run("oversized padded blocks via cues", testCraftedOversizedBlocks)
	t.Run("overlapping clusters duplicating one large block", testCraftedOverlappingDuplicateBlock)
}

func testCraftedOversizedBlocks(t *testing.T) {
	const (
		numCues   = 2000
		stride    = int64(1 << 20)
		voidBytes = 512 << 10 // 16 concurrent workers hold 8 MiB < 14 MiB free memory
	)
	clusterHdr := unknownClusterHeader(0)
	// BlockGroup starting with a Void child so peekBlockTrack cannot skip it
	// from the initial window; each read pulls 512 KiB before returning damage.
	voidHdr := matroska.AppendSize(matroska.AppendID(nil, matroska.IDVoid), voidBytes)
	groupHdr := matroska.AppendSize(matroska.AppendID(nil, matroska.IDBlockGroup), uint64(len(voidHdr)+voidBytes))
	groupHdr = append(groupHdr, voidHdr...)
	relPos := int64(len(clusterHdr) - 5) // after 5-byte Cluster header

	src := &sparseReaderAt{
		size:       int64(numCues) * stride,
		abortAfter: 128 << 20,
		fill: func(p []byte, off int64) {
			for k := off / stride; k < numCues && k*stride < off+int64(len(p)); k++ {
				base := k * stride
				copyRange(p, off, clusterHdr, base)
				copyRange(p, off, groupHdr, base+int64(len(clusterHdr)))
			}
		},
	}
	cues := make([]Cue, numCues)
	for i := range cues {
		cues[i] = Cue{Time: ms(int64(i) * 1000), ClusterPosition: int64(i) * stride, RelativePosition: relPos}
	}
	idx := &Index{Container: ContainerMatroska, TimestampScale: 1_000_000, segmentEnd: src.size}
	track := &Track{Number: textTrack, CodecID: "S_TEXT/UTF8", Cues: packCues(cues)}
	r := newFileReader(t.Context(), src, DefaultConcurrency)
	_, err := readMatroskaPackets(t.Context(), r, newBudget(WindowMaxBytes), idx, track, WholeFrom, WholeTo, ReadOptions{MaxBytes: WindowMaxBytes}, DefaultConcurrency)
	if !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrDamaged) {
		t.Fatalf("crafted cue read: err = %v (read %d bytes), want ErrTooLarge", err, src.bytes.Load())
	}
	if got := src.bytes.Load(); got > 4*WindowMaxBytes+1 {
		t.Fatalf("read %d bytes, want at most %d", got, 4*WindowMaxBytes+1)
	}
}

func testCraftedOverlappingDuplicateBlock(t *testing.T) {
	const (
		numCues   = 400
		blockAt   = int64(16 << 10)
		voidBytes = 512 << 10 // 16 concurrent workers hold 8 MiB < 15 MiB free memory
	)
	clusterHdr := unknownClusterHeader(0)
	hdrLen := int64(len(clusterHdr))
	// Valid subtitle BlockGroup padded with a 512 KiB Void child so each
	// read only keeps a few bytes of packet data while reading 512 KiB.
	subBlock := matroska.AppendElement(nil, matroska.IDBlock, append([]byte{0x80 | byte(textTrack), 0, 0, 0}, []byte("hello")...))
	voidHdr := matroska.AppendSize(matroska.AppendID(nil, matroska.IDVoid), voidBytes)
	groupBodyLen := uint64(len(subBlock) + len(voidHdr) + voidBytes)
	groupPrefix := matroska.AppendSize(matroska.AppendID(nil, matroska.IDBlockGroup), groupBodyLen)
	groupPrefix = append(groupPrefix, subBlock...)
	groupPrefix = append(groupPrefix, voidHdr...)

	src := &sparseReaderAt{
		size:       blockAt + int64(len(groupPrefix)) + voidBytes,
		abortAfter: 128 << 20,
		fill: func(p []byte, off int64) {
			for k := range numCues {
				pos := int64(k) * hdrLen
				if pos >= off+int64(len(p)) {
					break
				}
				copyRange(p, off, clusterHdr, pos)
			}
			copyRange(p, off, groupPrefix, blockAt)
		},
	}
	cues := make([]Cue, numCues)
	for i := range cues {
		pos := int64(i) * hdrLen
		cues[i] = Cue{Time: ms(int64(i) * 10), ClusterPosition: pos, RelativePosition: blockAt - (pos + 5)}
	}
	idx := &Index{Container: ContainerMatroska, TimestampScale: 1_000_000, segmentEnd: src.size}
	track := &Track{Number: textTrack, CodecID: "S_TEXT/UTF8", Cues: packCues(cues)}
	r := newFileReader(t.Context(), src, DefaultConcurrency)
	res, err := readMatroskaPackets(t.Context(), r, newBudget(WindowMaxBytes), idx, track, WholeFrom, WholeTo, ReadOptions{MaxBytes: WindowMaxBytes}, DefaultConcurrency)
	if !errors.Is(err, ErrDamaged) {
		t.Fatalf("overlapping duplicate cues: err = %v (read %d bytes), want ErrDamaged", err, src.bytes.Load())
	}
	if len(res.Packets) != 1 || string(res.Packets[0].Data) != "hello" {
		t.Fatalf("overlapping duplicate cues returned %d packets, want 1", len(res.Packets))
	}
	if got := src.bytes.Load(); got > 8<<20 {
		t.Fatalf("overlapping duplicate cues read %d bytes, want single block read (< 8 MiB)", got)
	}
}
