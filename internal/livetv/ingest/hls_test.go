package ingest

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeClock is a segmented channel's clock in the tests: real time run
// faster, so a reader runs minutes of a live window in seconds while its
// goroutines and the test's server share one clock. The live source of the
// tests reads the same clock. Its scale is low enough that a request's real
// latency stays a small part of a segment.
type fakeClock struct {
	start, began time.Time
	scale        int64
}

const clockScale = 25

func newFakeClock() *fakeClock {
	return &fakeClock{start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), began: time.Now(), scale: clockScale}
}

func (c *fakeClock) now() time.Time {
	return c.start.Add(time.Duration(int64(time.Since(c.began)) * c.scale))
}

func (c *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(time.Duration(int64(d) / c.scale))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// markerPID carries each test segment's own number, so a test can tell
// which segments the stream passed on, in what order.
const markerPID = 0x1FFE

func markerPacket(n int64) []byte {
	pkt := make([]byte, tsBytes)
	pkt[0], pkt[1], pkt[2], pkt[3] = tsSync, byte(markerPID>>8), byte(markerPID&0xFF), 0x10
	copy(pkt[4:], "SEGM")
	binary.BigEndian.PutUint64(pkt[8:], uint64(n))
	return pkt
}

// testSegment is segment n: tables, video with its header, and the marker.
func testSegment(n int64) []byte {
	seg := makeTS(tsStreamSpec{videoType: streamH264, sps: spsInterlaced1080(), padding: 8})
	return append(seg, markerPacket(n)...)
}

// markers lists the segment numbers in a stream's bytes, which start on a
// packet.
func markers(b []byte) []int64 {
	var out []int64
	for i := 0; i+tsBytes <= len(b); i += tsBytes {
		pkt := b[i : i+tsBytes]
		if pkt[0] == tsSync && int(pkt[1]&0x1F)<<8|int(pkt[2]) == markerPID && string(pkt[4:8]) == "SEGM" {
			out = append(out, int64(binary.BigEndian.Uint64(pkt[8:])))
		}
	}
	return out
}

// readMarkers reads s until it has passed on n segments, or fails.
func readMarkers(t *testing.T, s livetv.Stream, n int) ([]int64, error) {
	t.Helper()
	var got []byte
	buf := make([]byte, 64*tsBytes)
	deadline := time.Now().Add(20 * time.Second)
	for len(markers(got)) < n {
		if time.Now().After(deadline) {
			t.Fatalf("no %d segments in time: %v", n, markers(got))
		}
		k, err := s.Read(buf)
		got = append(got, buf[:k]...)
		if err != nil {
			return markers(got), err
		}
	}
	return markers(got), nil
}

// liveHLS is a live source for the tests: a sliding window of generated
// segments on the shared clock, numbered from zero at its start, a new one
// every target duration. Its knobs change what it serves.
type liveHLS struct {
	clock  *fakeClock
	srv    *httptest.Server
	mux    *http.ServeMux
	target time.Duration
	window int64

	mu    sync.Mutex
	start time.Time
	// shown is added to a segment's own number to make its media
	// sequence number; frozen shows every window from zero.
	shown  int64
	frozen bool
	// stopAt, when set, is the newest segment there will ever be.
	stopAt int64
	// segmentStatus answers a segment's request with a status.
	segmentStatus map[int64]int
	// segmentRedirect sends a segment's request to another address.
	segmentRedirect map[int64]string
	// oversize segments are larger than a segment may be.
	oversize map[int64]bool
	// playlistStatus, when set, answers the media playlist with it, for
	// the next playlistStatusN requests (all when negative).
	playlistStatus  int
	playlistStatusN int
	// head is tags put at the top of the media playlist.
	head string
	// before is tags put before a segment.
	before map[int64]string
	// segmentBase, when set, makes segment addresses absolute, on it.
	segmentBase string
	// stale serves the window as it was this many segments ago, once, or
	// at the staleAt'th playlist request when that is set.
	stale   int64
	staleAt int
	// period is how often a segment is added (target when zero); extinf,
	// when set, is the duration each segment is listed with.
	period time.Duration
	extinf string
	// playlistDelay and segmentDelay hold each answer back, in real time.
	playlistDelay, segmentDelay time.Duration
	// endWith, when set, ends the channel: the playlist lists up to that
	// segment and the end tag.
	endWith int64
	// gzip compresses the playlist for a client that asks for it.
	gzip bool
	// pad is null packets added to each segment; chunked sends segments
	// without their length, in pieces.
	pad     int
	chunked bool
	// encrypt encrypts segments with AES-128: one key, or a key a segment
	// when rotate is set, the initialization vector in the tag when
	// withIV is set. keyBody, when set, is served in place of the key.
	encrypt, rotate, withIV bool
	keyBody                 []byte
	// reloadEnds are when each playlist answer was sent.
	reloadEnds []time.Time

	inflight, maxInflight int
	reloads               []time.Time
	served                []int64
	header                map[string][]string
	// agents is the client name each path was last asked with.
	agents map[string]string
	// conns counts the server's open connections.
	conns *connCounter
}

const testToken = "tokenvalue"

func newLiveHLS(t *testing.T, clock *fakeClock) *liveHLS {
	t.Helper()
	l := &liveHLS{clock: clock, mux: http.NewServeMux(), target: 2 * time.Second, window: 6, start: clock.now(),
		segmentStatus: map[int64]int{}, segmentRedirect: map[int64]string{}, oversize: map[int64]bool{}, before: map[int64]string{},
		header: map[string][]string{}, agents: map[string]string{}, stopAt: -1, endWith: -1}
	l.srv = httptest.NewUnstartedServer(l.count(l.mux))
	l.conns = countConns(l.srv)
	l.srv.Start()
	t.Cleanup(l.srv.Close)
	l.mux.HandleFunc("/live/media.m3u8", l.media)
	l.mux.HandleFunc("/seg/", l.segment)
	l.mux.HandleFunc("/key/", l.key)
	allow(t, l.srv)
	return l
}

// count tracks the requests in flight and who sent the header.
func (l *liveHLS) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.inflight++
		l.maxInflight = max(l.maxInflight, l.inflight)
		l.header[r.URL.Path] = append(l.header[r.URL.Path], r.Header.Get("X-Account"))
		l.agents[r.URL.Path] = r.Header.Get("User-Agent")
		l.mu.Unlock()
		defer func() {
			l.mu.Lock()
			l.inflight--
			l.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

func (l *liveHLS) url(path string) string { return l.srv.URL + path }

// newest is the newest segment at the clock's time.
func (l *liveHLS) newest() int64 {
	period := l.target
	if l.period > 0 {
		period = l.period
	}
	n := int64(l.clock.now().Sub(l.start)/period) + l.window - 1
	if l.stopAt >= 0 {
		n = min(n, l.stopAt)
	}
	return n
}

// jump moves the source on by n segments at once.
func (l *liveHLS) jump(n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.start = l.start.Add(-time.Duration(n) * l.target)
}

func (l *liveHLS) set(f func(l *liveHLS)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(l)
}

func (l *liveHLS) media(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.reloads = append(l.reloads, l.clock.now())
	delay := l.playlistDelay
	l.mu.Unlock()
	time.Sleep(delay) //nolint:forbidigo // a source slow to answer is what the knob makes
	l.mu.Lock()
	defer l.mu.Unlock()
	defer func() { l.reloadEnds = append(l.reloadEnds, l.clock.now()) }()
	if l.playlistStatus != 0 && l.playlistStatusN != 0 {
		l.playlistStatusN--
		w.WriteHeader(l.playlistStatus)
		return
	}
	newest := l.newest()
	if l.stale > 0 && (l.staleAt == 0 || l.staleAt == len(l.reloads)) {
		newest -= l.stale
		l.stale = 0
	}
	if l.endWith >= 0 {
		newest = l.endWith
	}
	first := max(newest-l.window+1, 0)
	seq := first + l.shown
	if l.frozen {
		seq = 0
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n%s", int(l.target/time.Second), seq, l.head)
	base := l.segmentBase
	if base == "" {
		// Relative, resolved against the playlist's address.
		base = "../"
	}
	extinf := l.extinf
	if extinf == "" {
		period := l.target
		if l.period > 0 {
			period = l.period
		}
		extinf = strconv.FormatFloat(period.Seconds(), 'f', 3, 64)
	}
	for n := first; n <= newest; n++ {
		b.WriteString(l.before[n])
		if l.encrypt && (n == first || l.rotate) {
			fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=AES-128,URI=\"%skey/%d.bin?token=%s\"", base, l.keyIndex(n), testToken)
			if l.withIV {
				iv := testIV(n)
				fmt.Fprintf(&b, ",IV=0x%x", iv[:])
			}
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "#EXTINF:%s,\n%sseg/%d.ts?token=%s\n", extinf, base, n, testToken)
	}
	if l.endWith >= 0 {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	if l.gzip && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		zw := gzip.NewWriter(w)
		_, _ = io.WriteString(zw, b.String())
		_ = zw.Close()
		return
	}
	_, _ = io.WriteString(w, b.String())
}

func (l *liveHLS) segment(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/seg/"), ".ts"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	l.mu.Lock()
	status, redirect, oversize, delay := l.segmentStatus[n], l.segmentRedirect[n], l.oversize[n], l.segmentDelay
	l.served = append(l.served, n)
	l.mu.Unlock()
	time.Sleep(delay) //nolint:forbidigo // a source slow to answer is what the knob makes
	switch {
	case status != 0:
		w.WriteHeader(status)
	case redirect != "":
		http.Redirect(w, r, redirect, http.StatusFound)
	case oversize:
		chunk := make([]byte, 1<<20)
		for range maxSegmentBytes>>20 + 1 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	case l.encrypt:
		l.mu.Lock()
		seq := n + l.shown
		l.mu.Unlock()
		iv := testIV(n)
		if !l.withIV {
			iv = [16]byte{}
			binary.BigEndian.PutUint64(iv[8:], uint64(seq))
		}
		l.mu.Lock()
		pad := l.pad
		l.mu.Unlock()
		data := append(testSegment(n), bytes.Repeat(nullPacket(), pad)...)
		_, _ = w.Write(encryptSegment(data, testKey(l.keyIndex(n)), iv))
	default:
		l.mu.Lock()
		pad, chunked := l.pad, l.chunked
		l.mu.Unlock()
		data := append(testSegment(n), bytes.Repeat(nullPacket(), pad)...)
		if !chunked {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		for len(data) > 0 {
			k := min(len(data), 64<<10)
			if _, err := w.Write(data[:k]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			data = data[k:]
		}
	}
}

func nullPacket() []byte {
	pkt := make([]byte, tsBytes)
	pkt[0], pkt[1], pkt[2], pkt[3] = tsSync, 0x1F, 0xFF, 0x10
	return pkt
}

func (l *liveHLS) keyIndex(n int64) int64 {
	if l.rotate {
		return n
	}
	return 0
}

func (l *liveHLS) key(w http.ResponseWriter, r *http.Request) {
	k, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/key/"), ".bin"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	l.mu.Lock()
	body := l.keyBody
	l.mu.Unlock()
	if body == nil {
		key := testKey(k)
		body = key[:]
	}
	_, _ = w.Write(body)
}

func testKey(k int64) [16]byte {
	var key [16]byte
	binary.BigEndian.PutUint64(key[:], uint64(k)*0x9E3779B97F4A7C15+1)
	return key
}

func testIV(n int64) [16]byte {
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[:], uint64(n)+0xABCDEF)
	return iv
}

// encryptSegment encrypts data with AES-128 in CBC mode and its padding.
func encryptSegment(data []byte, key, iv [16]byte) []byte {
	pad := aes.BlockSize - len(data)%aes.BlockSize
	out := append(slices.Clone(data), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(key[:])
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(out, out)
	return out
}

func (l *liveHLS) fetched() []int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.served)
}

// hlsAdapter is the playlist adapter on the clock.
func hlsAdapter(clock *fakeClock) *Playlist {
	a := NewPlaylist("")
	a.now, a.sleep = clock.now, clock.sleep
	a.openTimeout = 5 * time.Second
	a.hlsTimeout = 2 * time.Second
	return a
}

var testRef = livetv.SourceRef{ID: "src", ConfigGeneration: 1}

func hlsConfig() livetv.SourceConfig {
	return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "unused"},
		Headers: map[string]livetv.Secret{"X-Account": livetv.NewSecret("headervalue")}}}
}

func openHLSChannel(t *testing.T, a *Playlist, address string) (livetv.Stream, error) {
	t.Helper()
	s, err := a.Open(t.Context(), testRef, hlsConfig(), livetv.NewSecret(address))
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

// consecutive reports whether ns are consecutive numbers from first.
func consecutive(ns []int64, first int64) bool {
	for i, n := range ns {
		if n != first+int64(i) {
			return false
		}
	}
	return true
}

// A live media playlist plays: reading starts three segments from the live
// edge, each segment is passed on once and in order as the window slides,
// reloads keep to the target duration's schedule, and one request is out at
// a time.
func TestHLSMediaPlaylistPlays(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8?token="+testToken))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if info := s.Info(); info.VideoCodec != codecH264 || info.Height != 1080 {
		t.Errorf("info %+v", info)
	}
	got, err := readMarkers(t, s, 20)
	if err != nil {
		t.Fatalf("read: %v after %v", err, got)
	}
	// The window is 0..5 at the start: reading starts at 3.
	if !consecutive(got, 3) {
		t.Errorf("segments passed on %v, want consecutive from 3", got)
	}
	_ = s.Close()
	fetched := l.fetched()
	if unique := slices.Compact(slices.Sorted(slices.Values(fetched))); len(unique) != len(fetched) {
		t.Errorf("a segment was fetched twice: %v", fetched)
	}
	l.mu.Lock()
	reloads, maxInflight := slices.Clone(l.reloads), l.maxInflight
	l.mu.Unlock()
	if maxInflight != 1 {
		t.Errorf("%d requests at once; one channel is one request at a time", maxInflight)
	}
	for i := 1; i < len(reloads); i++ {
		if gap := reloads[i].Sub(reloads[i-1]); gap < l.target/2 {
			t.Errorf("reload %d came %v after the last; the least is half the target duration", i, gap)
		}
	}
	// About one reload a target duration: 17 segments after the first
	// three took about 17 target durations.
	if len(reloads) < 15 || len(reloads) > 40 {
		t.Errorf("%d reloads for 20 segments", len(reloads))
	}
}

// A master playlist is followed to the variant the rule picks.
func TestHLSMasterPicksAVariant(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="en",URI="audio/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=9000000,CODECS="hvc1.2.4.L150.B0,mp4a.40.2"
hevc/media.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,CODECS="avc1.640028",AUDIO="aud"
separate/media.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,CODECS="mp4a.40.2"
radio/media.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=200000,URI="iframes.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2"
low/media.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,CODECS="avc1.64001f,mp4a.40.2"
live/media.m3u8?v=720
`)
	})
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/master.m3u8?token="+testToken))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := readMarkers(t, s, 3); err != nil || !consecutive(got, 3) {
		t.Errorf("read %v, %v", got, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for path := range l.header {
		if strings.Contains(path, "hevc") || strings.Contains(path, "separate") || strings.Contains(path, "radio") || strings.Contains(path, "low") {
			t.Errorf("fetched %s: the rule picks the 3 Mbit/s variant", path)
		}
	}
}

func TestChooseVariant(t *testing.T) {
	base, _ := url.Parse("http://h.example/m/master.m3u8")
	parse := func(doc string) *hlsPlaylist {
		p, err := parseHLS(strings.NewReader(doc), base)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		return p
	}
	for _, tc := range []struct {
		doc, want string
	}{
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3\nb.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nc.m3u8\n", "b.m3u8"},
		// A tie is the first listed.
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3\na.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=3\nb.m3u8\n", "a.m3u8"},
		// An audio group without its own playlist is in the variant's segments.
		{"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"x\"\n#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO=\"a\"\nin.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n", "in.m3u8"},
		// Audio with a playlist of its own only where no variant carries its own, and
		// never audio that is listed nowhere.
		{"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"a.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO=\"a\"\napart.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n", "low.m3u8"},
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=8,CODECS=\"avc1.64001f,mp4a.40.2\",AUDIO=\"a\"\nv.m3u8?aac\n#EXT-X-STREAM-INF:BANDWIDTH=9,CODECS=\"avc1.64001f,ec-3\",AUDIO=\"none\"\nw.m3u8\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"a.m3u8\"\n", "v.m3u8?aac"},
		// The best picture's AAC, whatever is listed between the two.
		{"#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"a.m3u8\"\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"b\",URI=\"b.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=79,CODECS=\"avc1.64001f,mp4a.40.5\",AUDIO=\"b\"\nhigh.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=80,CODECS=\"avc1.64001f,mp4a.40.2\",AUDIO=\"a\"\nhigh.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=81,CODECS=\"avc1.64001f,ac-3\",AUDIO=\"b\"\nlow.m3u8\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=84,CODECS=\"avc1.64001f,ac-3\",AUDIO=\"b\"\nhigh.m3u8\n", "high.m3u8 a.m3u8"},
		// H.265 only where nothing else has a picture: every player shows the others as they are.
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=9,CODECS=\"hvc1.2.4.L150.B0\"\nhevc.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2,CODECS=\"avc1.64001f\"\navc.m3u8\n", "avc.m3u8"},
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,CODECS=\"avc1.64001f\"\navc.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=9,CODECS=\"hev1.1.6.L93.B0\"\nhevc.m3u8\n", "avc.m3u8"},
		{"#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2,CODECS=\"hvc1.1.6.L93.B0\"\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=9,CODECS=\"hvc1.1.6.L120.B0\"\nhigh.m3u8\n", "high.m3u8"},
		// A quoted comma is part of the codecs list; an unknown codec is left to validation.
		{"#EXTM3U\n#EXT-X-STREAM-INF:CODECS=\"avc1.64001f,ac-3\",BANDWIDTH=5\nac3.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=7,CODECS=\"xyz1\"\nunknown.m3u8\n", "unknown.m3u8"},
	} {
		v, ok := chooseVariant(parse(tc.doc))
		want, sound, _ := strings.Cut(tc.want, " ")
		if !ok || v.uri.String() != "http://h.example/m/"+want || sound != "" && v.sound.String() != "http://h.example/m/"+sound {
			t.Errorf("chose %v (%v) of %q, want %s", v.uri, ok, tc.doc, tc.want)
		}
	}
}

// What the address answers decides how it is read, not its name.
func TestHLSDecidedByContent(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	stream := h264Stream(200)
	l.mux.HandleFunc("/tv/7/index.m3u8", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(stream) })
	// No extension, and a redirect to the playlist: segments resolve
	// against where the redirect led.
	l.mux.HandleFunc("/play/7", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/live/media.m3u8?token="+testToken, http.StatusFound)
	})
	a := hlsAdapter(clock)
	s, err := openHLSChannel(t, a, l.url("/tv/7/index.m3u8"))
	if err != nil {
		t.Fatalf("a playlist address that answers a transport stream: %v", err)
	}
	if got := readSome(t, s, len(stream)); len(got) != len(stream) {
		t.Errorf("read %d of %d bytes", len(got), len(stream))
	}
	s, err = openHLSChannel(t, a, l.url("/play/7"))
	if err != nil {
		t.Fatalf("an address with no extension that answers a playlist: %v", err)
	}
	if got, err := readMarkers(t, s, 3); err != nil || !consecutive(got, 3) {
		t.Errorf("read %v, %v", got, err)
	}
	// A playlist with a byte order mark and blank lines first is one.
	l.mux.HandleFunc("/bom", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "\r\n\ufeff\r\n\r\n#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/seg/1.ts\n")
	})
	s, err = openHLSChannel(t, a, l.url("/bom"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, _ := readMarkers(t, s, 1); len(got) != 1 || got[0] != 1 {
		t.Errorf("read %v", got)
	}
}

// What is refused is refused as a source the server cannot play, so the
// channel is marked.
func TestHLSRefusals(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	// What the server has read of a live channel and cannot play.
	lasting := []string{"fmp4", "drm", "key-scheme", "sample", "byterange", "ac4", "sound-fmp4"}
	docs := map[string]string{
		"fmp4":       "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\n/seg/1.m4s\n",
		"drm":        "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\",KEYFORMAT=\"com.example.drm\"\n#EXTINF:2,\n/seg/1.ts\n",
		"key-scheme": "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"skd://k\"\n#EXTINF:2,\n/seg/1.ts\n",
		"key-iv":     "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\",IV=0x" + strings.Repeat("1", 33) + "\n#EXTINF:2,\n/seg/1.ts\n",
		"key-iv-hex": "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\",IV=0x12g4\n#EXTINF:2,\n/seg/1.ts\n",
		"no-key":     "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128\n#EXTINF:2,\n/seg/1.ts\n",
		"sample":     "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\n#EXTINF:2,\n/seg/1.ts\n",
		"byterange":  "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n#EXT-X-BYTERANGE:1000@0\n/seg/1.ts\n",
		"ended":      "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/seg/1.ts\n#EXT-X-ENDLIST\n",
		"vod":        "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/seg/1.ts\n",
		"ended-fmp4": "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\n/seg/1.m4s\n#EXT-X-ENDLIST\n",
		"ended-drm":  "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\n#EXTINF:2,\n/seg/1.ts\n#EXT-X-ENDLIST\n",
		"channels":   "#EXTM3U\n#EXTINF:-1,One\nhttp://h.example/1.ts\n",
		// Audio that is listed nowhere, and audio in segments the server cannot play.
		"no-sound":   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO=\"a\"\n/live/media.m3u8\n",
		"sound-fmp4": "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"fmp4\"\n#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO=\"a\"\n/live/media.m3u8\n",
		"no-video":   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"mp4a.40.2\"\n/live/media.m3u8\n",
		"ac4":        "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.64001f,ac-4.02.01.01\"\n/live/media.m3u8\n",
		"nested":     "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/doc/no-video\n",
		"mixed":      "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live/media.m3u8\n#EXTINF:2,\n/seg/1.ts\n",
		"bad-seq":    "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:-4\n#EXTINF:2,\n/seg/1.ts\n",
		"too-long":   "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/seg/1.ts?" + strings.Repeat("x", livetv.MaxPlaylistLineBytes+1) + "\n",
		"lines":      "#EXTM3U\n" + strings.Repeat("\n", maxHLSPlaylistLines+1),
		"dash":       `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"></MPD>`,
	}
	for name, doc := range docs {
		l.mux.HandleFunc("/doc/"+name, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, doc) })
	}
	l.mux.HandleFunc("/doc/large", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n")
		line := "#" + strings.Repeat("c", 1023) + "\n"
		for range maxHLSPlaylistBytes/len(line) + 2 {
			if _, err := io.WriteString(w, line); err != nil {
				return
			}
		}
	})
	a := hlsAdapter(clock)
	for _, name := range append(slices.Collect(maps.Keys(docs)), "large") {
		want := livetv.ErrStreamUnreadable
		if slices.Contains(lasting, name) {
			want = livetv.ErrUnsupportedSource
		}
		if _, err := openHLSChannel(t, a, l.url("/doc/"+name)); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
	}
	// A key whose method is NONE is no encryption.
	l.mux.HandleFunc("/doc/clear", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:2,\n/seg/1.ts\n")
	})
	if _, err := openHLSChannel(t, a, l.url("/doc/clear")); err != nil {
		t.Errorf("a clear key tag: %v", err)
	}
}

// A missing or failed segment is skipped, a few in a row at most.
// An authorization refusal ends the requests immediately.
func TestHLSSkipsMissingSegments(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) {
		l.segmentStatus[6], l.segmentStatus[7] = http.StatusNotFound, http.StatusBadGateway
		l.segmentStatus[9] = http.StatusBadGateway
		for n := int64(14); n < 14+maxSkippedSegments+1; n++ {
			l.segmentStatus[n] = http.StatusNotFound
		}
	})
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, err := readMarkers(t, s, 100)
	if err == nil {
		t.Fatalf("read on past %d segments missing in a row", maxSkippedSegments+1)
	}
	if want := []int64{3, 4, 5, 8, 10, 11, 12, 13}; !slices.Equal(got, want) {
		t.Errorf("passed on %v, want %v", got, want)
	}

	// A channel none of whose first segments arrives fails its open with
	// what the source said, without waiting for another.
	l = newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.segmentStatus[3], l.segmentStatus[4], l.segmentStatus[5] = 404, 403, 403 })
	if _, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8")); !errors.Is(err, livetv.ErrUpstreamDenied) ||
		outageReason(err) != "http_403" || len(l.fetched()) != 2 {
		t.Errorf("first segments refused: %v (%s) after %v", err, outageReason(err), l.fetched())
	}
}

// A media playlist that is not found at open is the feeder's outage path,
// with its status; one that fails to reload a few times is tolerated, and
// one that keeps failing ends the stream.
func TestHLSPlaylistFailures(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	a := hlsAdapter(clock)
	l.set(func(l *liveHLS) { l.playlistStatus, l.playlistStatusN = http.StatusNotFound, 1 })
	_, err := openHLSChannel(t, a, l.url("/live/media.m3u8"))
	if !errors.Is(err, livetv.ErrUpstreamUnavailable) || outageReason(err) != "http_404" {
		t.Fatalf("open of a missing playlist: %v (%s)", err, outageReason(err))
	}
	// Through a master: the variant's status.
	l.mux.HandleFunc("/master", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live/media.m3u8\n")
	})
	l.set(func(l *liveHLS) { l.playlistStatus, l.playlistStatusN = http.StatusForbidden, 1 })
	if _, err := openHLSChannel(t, a, l.url("/master")); !errors.Is(err, livetv.ErrUpstreamDenied) || outageReason(err) != "http_403" {
		t.Errorf("a refused variant: %v (%s)", err, outageReason(err))
	}

	s, err := openHLSChannel(t, a, l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// A read can end inside a fourth segment.
	before, err := readMarkers(t, s, 3)
	if err != nil {
		t.Fatal(err)
	}
	l.set(func(l *liveHLS) {
		l.playlistStatus, l.playlistStatusN = http.StatusServiceUnavailable, maxReloadFailures
	})
	if got, err := readMarkers(t, s, 6); err != nil || !consecutive(got, before[len(before)-1]+1) {
		t.Errorf("after %d failed reloads: %v, %v", maxReloadFailures, got, err)
	}
	l.set(func(l *liveHLS) { l.playlistStatus, l.playlistStatusN = http.StatusNotFound, -1 })
	if _, err := readMarkers(t, s, 100); err == nil {
		t.Error("a playlist that keeps failing did not end the stream")
	}
}

// A playlist that stops advancing ends the stream after three target
// durations, Watchdog at least, and the feeder redials.
func TestHLSPlaylistThatStopsAdvancing(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.stopAt = 8 })
	start := clock.now()
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, err := readMarkers(t, s, 100)
	if err == nil || !slices.Equal(got, []int64{3, 4, 5, 6, 7, 8}) {
		t.Errorf("read %v, %v", got, err)
	}
	// 6 segments of 2 s with 6 s ahead of real time, the last new one
	// at 6 s; then Watchdog with nothing new.
	if took := clock.now().Sub(start); took < Watchdog || took > Watchdog+8*l.target {
		t.Errorf("gave up after %v", took)
	}
}

// A sequence that jumps forward, or a reader far behind, jumps to near the
// live edge; a renumbered window carries on without repeating a segment; a
// stale copy of the window repeats nothing; a sequence number that never
// advances still plays.
func TestHLSSequenceChanges(t *testing.T) {
	t.Run("jump", func(t *testing.T) {
		clock := newFakeClock()
		l := newLiveHLS(t, clock)
		s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := readMarkers(t, s, 3); err != nil {
			t.Fatal(err)
		}
		l.jump(40)
		edge := l.newest()
		got, err := readMarkers(t, s, 8)
		if err != nil {
			t.Fatal(err)
		}
		// Not the window's oldest (edge-5): liveStartSegments from the edge.
		at := slices.IndexFunc(got, func(n int64) bool { return n > 20 })
		if at < 0 || !consecutive(got[at:], got[at]) || got[at] < edge+1-liveStartSegments {
			t.Errorf("after a jump to %d: %v", edge, got)
		}
	})
	t.Run("renumbered", func(t *testing.T) {
		clock := newFakeClock()
		l := newLiveHLS(t, clock)
		l.set(func(l *liveHLS) { l.shown = 1000 })
		s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := readMarkers(t, s, 4); err != nil {
			t.Fatal(err)
		}
		l.set(func(l *liveHLS) { l.shown = 0 })
		got, err := readMarkers(t, s, 12)
		if err != nil || !consecutive(got, 7) {
			t.Errorf("across a renumbering: %v, %v", got, err)
		}
	})
	t.Run("stale", func(t *testing.T) {
		clock := newFakeClock()
		l := newLiveHLS(t, clock)
		s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := readMarkers(t, s, 6); err != nil {
			t.Fatal(err)
		}
		l.set(func(l *liveHLS) { l.stale = 4 })
		got, err := readMarkers(t, s, 12)
		if err != nil || !consecutive(got, 9) {
			t.Errorf("across a stale copy: %v, %v", got, err)
		}
	})
	t.Run("frozen", func(t *testing.T) {
		clock := newFakeClock()
		l := newLiveHLS(t, clock)
		l.set(func(l *liveHLS) { l.frozen = true })
		s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		got, err := readMarkers(t, s, 10)
		if err != nil || !consecutive(got, 3) {
			t.Errorf("with a sequence that never advances: %v, %v", got, err)
		}
	})
	t.Run("discontinuity", func(t *testing.T) {
		clock := newFakeClock()
		l := newLiveHLS(t, clock)
		l.set(func(l *liveHLS) { l.before[7] = "#EXT-X-DISCONTINUITY\n"; l.before[8] = "#EXT-X-GAP\n" })
		s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		got, err := readMarkers(t, s, 8)
		if want := []int64{3, 4, 5, 6, 7, 9, 10, 11}; err != nil || !slices.Equal(got, want) {
			t.Errorf("across a discontinuity and a gap: %v, %v; want %v", got, err, want)
		}
		if slices.Contains(l.fetched(), 8) {
			t.Error("a segment listed as a gap was fetched")
		}
	})
}

// The source's headers go to the channel's own host and port alone: its
// playlists and segments there, not segments elsewhere nor a redirect
// elsewhere.
func TestHLSHeadersStayOnTheChannelsHost(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	other := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) {
		l.segmentBase = other.url("/")
		l.segmentRedirect[0] = other.url("/seg/0.ts")
	})
	// The variant is on this host, the segments on the other.
	l.mux.HandleFunc("/master", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlive/media.m3u8\n")
	})
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/master"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := readMarkers(t, s, 4); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	l.mu.Lock()
	for path, values := range l.header {
		for _, v := range values {
			if v != "headervalue" {
				t.Errorf("%s on the channel's host had %q", path, v)
			}
		}
	}
	l.mu.Unlock()
	other.mu.Lock()
	defer other.mu.Unlock()
	if len(other.header) == 0 {
		t.Fatal("no segment came from the other host")
	}
	for path, values := range other.header {
		for _, v := range values {
			if v != "" {
				t.Errorf("%s on another host had the source's header", path)
			}
		}
	}
}

// A segment, a variant or a reload that leads to an address the rule
// refuses is refused, and ends the stream for good.
func TestHLSRefusedAddresses(t *testing.T) {
	const blocked = "http://192.0.2.9/seg.ts?token=" + testToken
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	a := hlsAdapter(clock)
	// Hold the first six segments until both opens have seen the same
	// window. The accelerated clock can otherwise move past segment 3
	// while the other requests run.
	l.set(func(l *liveHLS) {
		l.stopAt = 5
		l.segmentRedirect[3] = blocked
	})
	if _, err := openHLSChannel(t, a, l.url("/live/media.m3u8")); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a first segment redirected to a refused address: %v", err)
	}
	l.mux.HandleFunc("/master", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://10.1.2.3/media.m3u8\n")
	})
	if _, err := openHLSChannel(t, a, l.url("/master")); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a variant at a private address: %v", err)
	}
	l.mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, blocked, http.StatusFound) })
	l.mux.HandleFunc("/master2", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/away\n")
	})
	if _, err := openHLSChannel(t, a, l.url("/master2")); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a variant redirected to a refused address: %v", err)
	}
	l.set(func(l *liveHLS) { delete(l.segmentRedirect, 3); l.segmentRedirect[7] = blocked })
	s, err := openHLSChannel(t, a, l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	l.set(func(l *liveHLS) { l.stopAt = 8 })
	l.jump(3)
	got, err := readMarkers(t, s, 100)
	if err == nil || !slices.Equal(got, []int64{3, 4, 5, 6}) {
		t.Errorf("a later segment redirected to a refused address: %v, %v", got, err)
	}
	if slices.Contains(l.fetched(), 8) {
		t.Error("reading went on past a refused address")
	}
}

// A segment that does not arrive within its time is skipped; a channel
// whose first segments never arrive runs out of the open's time.
func TestHLSRequestTimeouts(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/hang/", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	l.mux.HandleFunc("/slow-first", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\n/hang/1.ts\n#EXTINF:2,\n/hang/2.ts\n#EXTINF:2,\n/hang/3.ts\n")
	})
	a := hlsAdapter(clock)
	a.hlsTimeout = 100 * time.Millisecond
	a.openTimeout = 250 * time.Millisecond
	if _, err := openHLSChannel(t, a, l.url("/slow-first")); !errors.Is(err, errOpenBudget) {
		t.Errorf("segments that never arrive: %v, want the open's time spent", err)
	}
	// A source of its own: the window above has moved on meanwhile.
	l = newLiveHLS(t, clock)
	l.mux.HandleFunc("/hang/", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	l.set(func(l *liveHLS) { l.segmentRedirect[4] = l.url("/hang/4.ts") })
	a.openTimeout = 5 * time.Second
	s, err := openHLSChannel(t, a, l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := readMarkers(t, s, 4); err != nil || !slices.Equal(got, []int64{3, 5, 6, 7}) {
		t.Errorf("a segment that hangs: %v, %v", got, err)
	}
}

func TestPacer(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := pacer{lead: 6 * time.Second}
	now := t0
	// The lead goes at once.
	for range 6 {
		if d := p.delay(now, time.Second); d != 0 {
			t.Fatalf("waited %v within the lead", d)
		}
	}
	// Then real time.
	if d := p.delay(now, time.Second); d != 0 {
		t.Errorf("waited %v at the lead's end", d)
	}
	if d := p.delay(now, time.Second); d != time.Second {
		t.Errorf("waited %v, want a second", d)
	}
	// Late by a minute: the catch-up is the lead, no more.
	now = now.Add(time.Minute)
	burst := 0
	for p.delay(now, time.Second) == 0 {
		burst++
	}
	if burst != 7 {
		t.Errorf("caught up by %d s; want the lead, 6 s, and the one in hand", burst)
	}
}

func TestParseHLSWindow(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/a/b/media.m3u8?token=x")
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:0\n")
	for n := range 40 {
		fmt.Fprintf(&b, "#EXTINF:1.5,title, with comma\nseg%d.ts\n", n)
	}
	// The sequence tag may come late; it numbers the window all the same.
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:100\n")
	p, err := parseHLS(strings.NewReader(b.String()), base)
	if err != nil {
		t.Fatal(err)
	}
	m := p.media
	if m.first != 100 || m.count != 40 || m.last() != 139 || len(m.segments) != hlsKeptSegments {
		t.Fatalf("window %d+%d, %d kept", m.first, m.count, len(m.segments))
	}
	if s := m.segments[len(m.segments)-1]; s.seq != 139 || s.uri.String() != "https://cdn.example/a/b/seg39.ts" || s.duration != 1500*time.Millisecond {
		t.Errorf("newest %+v %v", s, s.uri)
	}
	if m.target != minTargetDuration {
		t.Errorf("target %v, want the floor", m.target)
	}
}

// A source of segmented channels passes its test, which counts them and
// opens none of them.
func TestHLSChannelsInASourceTest(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,One\n%s\n#EXTINF:-1,Two\n%s\n", l.url("/live/media.m3u8"), l.url("/play/2/index.m3u8?token="+testToken))
	})
	a := hlsAdapter(clock)
	config := func(path string) livetv.SourceConfig {
		return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(l.url(path))}}}
	}
	if result, err := a.Test(t.Context(), livetv.SourceRef{}, config("/list")); err != nil || !result.OK || result.Channels != 2 {
		t.Errorf("a source of segmented channels: %+v, %v", result, err)
	}
	if l.fetched() != nil {
		t.Error("a test fetched a segment")
	}
}

// Through the feeder: a segmented channel feeds blocks, and one the server
// cannot play is marked.
func TestFeederPlaysASegmentedChannel(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/fmp4.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nseg/1.m4s\n")
	})
	store := livetvfake.NewSourceStore()
	ctx := t.Context()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "a", Name: "One", Locator: livetv.NewSecret(l.url("/live/media.m3u8?token=" + testToken))},
		{Key: "b", Name: "Two", Locator: livetv.NewSecret(l.url("/fmp4.m3u8"))}}}); err != nil {
		t.Fatal(err)
	}
	channels, _ := store.ListSourceChannels(ctx, source.ID)
	adapter := hlsAdapter(clock)
	f := NewFeeder(func() livetv.SourceStore { return store }, func() livetv.Adapters { return Adapters{tv.SourceKindPlaylist: adapter} })
	f.Playability = func() livetv.Playability { return store }
	target := func(i int) livetv.FeedTarget {
		return livetv.FeedTarget{Source: livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration}, Kind: tv.SourceKindPlaylist,
			ChannelID: channels[i].ID}
	}

	feedCtx, cancel := context.WithCancel(ctx)
	sink := &countingSink{want: 10 * len(testSegment(0)) / tsBytes, done: cancel}
	var ready bool
	if err := f.Feed(feedCtx, target(0), sink, func(s livetv.FeedState, info livetv.StreamInfo) {
		ready = ready || s == livetv.FeedReady && info.VideoCodec == codecH264
	}); err != nil {
		t.Fatalf("feed: %v", err)
	}
	if !ready || sink.packets < sink.want {
		t.Errorf("ready %v, %d packets", ready, sink.packets)
	}
	if err := f.Feed(ctx, target(1), &blockSink{}, nil); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Fatalf("an fMP4 channel: %v", err)
	}
	if _, marked, _ := store.Unplayable(ctx, channels[1].ID, time.Now()); !marked {
		t.Error("an fMP4 channel was not marked unplayable")
	}
}

// countingSink ends the feed once it has want packets.
type countingSink struct {
	mu      sync.Mutex
	packets int
	want    int
	done    func()
}

func (c *countingSink) WriteBlocks(p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.packets += len(p) / tsBytes
	if c.packets >= c.want {
		c.done()
	}
	return nil
}

// A playlist reached through a redirect is reloaded where the redirect led,
// so a provider's session holds; a reload that fails there goes back to the
// channel's own address.
func TestHLSReloadsWhereTheRedirectLed(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	var entries atomic.Int32
	l.mux.HandleFunc("/play/7", func(w http.ResponseWriter, r *http.Request) {
		entries.Add(1)
		http.Redirect(w, r, "/live/media.m3u8?session=1", http.StatusFound)
	})
	entered := func() int { return int(entries.Load()) }
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/play/7"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := readMarkers(t, s, 10); err != nil || !consecutive(got, 3) || entered() != 1 {
		t.Fatalf("read %v, %v; entered %d times", got, err, entered())
	}
	l.set(func(l *liveHLS) { l.playlistStatus, l.playlistStatusN = http.StatusGone, 1 })
	if got, err := readMarkers(t, s, 5); err != nil || !consecutive(got, 13) || entered() != 2 {
		t.Errorf("after a failed reload: %v, %v; entered %d times", got, err, entered())
	}
}

// A session that runs out with a refusal is asked for again at the channel's
// own address, once, whether the playlist or a segment is refused; the segment
// refused is not lost. A refusal there ends the stream.
func TestHLSRefusedSessionIsRenewed(t *testing.T) {
	for _, refused := range []string{"playlist", "segment"} {
		for _, master := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, master %v", refused, master), func(t *testing.T) {
				clock := newFakeClock()
				l := newLiveHLS(t, clock)
				var entries atomic.Int32
				var over atomic.Bool
				l.mux.HandleFunc("/play/7", func(w http.ResponseWriter, r *http.Request) {
					switch n := entries.Add(1); {
					case over.Load():
						w.WriteHeader(http.StatusForbidden)
						return
					case n > 1:
						l.set(func(l *liveHLS) { l.playlistStatus = 0; clear(l.segmentStatus) })
					}
					if master {
						_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/live/media.m3u8?session=1\n")
						return
					}
					http.Redirect(w, r, "/live/media.m3u8?session=1", http.StatusFound)
				})
				expire := func() {
					l.set(func(l *liveHLS) {
						if refused == "playlist" {
							l.playlistStatus, l.playlistStatusN = http.StatusForbidden, -1
							return
						}
						for n := range l.newest() + 100 {
							if !slices.Contains(l.served, n) {
								l.segmentStatus[n] = http.StatusUnauthorized
							}
						}
					})
				}
				s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/play/7"))
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				if got, err := readMarkers(t, s, 5); err != nil || !consecutive(got, 3) {
					t.Fatalf("read %v, %v", got, err)
				}
				expire()
				if got, err := readMarkers(t, s, 6); err != nil || !consecutive(got, 8) || entries.Load() != 2 {
					t.Fatalf("after the session ran out: %v, %v; asked %d times", got, err, entries.Load())
				}
				over.Store(true)
				expire()
				if got, err := readMarkers(t, s, 100); !errors.Is(err, livetv.ErrUpstreamDenied) || !consecutive(got, 14) || entries.Load() != 3 {
					t.Errorf("a refusal at the channel's own address: %v, %v; asked %d times", got, err, entries.Load())
				}
			})
		}
	}
}

// openWith opens a channel under config.
func openWith(t *testing.T, a *Playlist, config livetv.SourceConfig, address string) (livetv.Stream, error) {
	t.Helper()
	s, err := a.Open(t.Context(), testRef, config, livetv.NewSecret(address))
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

// The source's headers never go over a scheme the channel's address did not
// use: an https channel's playlist that lists an address on the same host
// and port over http gets none of them.
func TestHLSHeadersNeverFollowASchemeChange(t *testing.T) {
	var got atomic.Value
	got.Store("")
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("X-Account"))
	}))
	defer plain.Close()
	origin, _ := url.Parse(strings.Replace(plain.URL, "http://", "https://", 1) + "/live.m3u8")
	in := &hlsInput{client: livetvtestClient(t, plain), src: &hlsSource{origin: origin,
		headers: map[string]livetv.Secret{"X-Account": livetv.NewSecret("headervalue")}}}
	downgraded, _ := url.Parse(plain.URL + "/seg.ts")
	resp, cancel, err := in.request(t.Context(), downgraded, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	cancel()
	if v := got.Load().(string); v != "" {
		t.Errorf("an http request on an https channel's host and port carried the source's header %q", v)
	}
}

// A playlist that came by a redirect from https to http cannot lead the server
// into its private networks, though the source allows them: each address it
// lists is a request of its own, which no redirect led to. Being on the
// channel's own host makes no difference.
func TestAPlaylistReachedInClearListsNoPrivateAddress(t *testing.T) {
	first := httptest.NewRequest(http.MethodGet, "https://10.255.255.1/live.m3u8", nil)
	redirected := httptest.NewRequest(http.MethodGet, "http://edge.test/live.m3u8", nil)
	redirected.Response = &http.Response{Request: first}
	src := &hlsSource{origin: first.URL, timeout: time.Second}
	client := makeClients(livetv.AddressPolicy{AllowPrivate: true}, time.Second).stream
	for _, segment := range []string{"http://10.255.255.2/1.ts", "https://10.255.255.1/1.ts"} {
		playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n" + segment + "\n"
		r, err := src.openHLS(t.Context(), client, &http.Response{Request: redirected, Body: http.NoBody}, bufio.NewReader(strings.NewReader(playlist)))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, r)
		if err := r.failure(); !errors.Is(err, livetv.ErrBlockedAddress) {
			t.Errorf("a segment at %s: %v, want it refused", segment, err)
		}
		_ = r.Close()
	}
}

// The same holds when the redirect to http is a later one: that of the variant
// a master playlist, itself read over https, leads to.
func TestAVariantReachedInClearListsNoPrivateAddress(t *testing.T) {
	origin, _ := url.Parse("https://provider.test/live.m3u8")
	client := makeClients(livetv.AddressPolicy{AllowPrivate: true}, time.Second).stream
	guarded := client.Transport
	client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		answer := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: req}
		switch req.URL.String() {
		case "https://provider.test/variant.m3u8":
			answer.StatusCode, answer.Body = http.StatusFound, http.NoBody
			answer.Header.Set("Location", "http://edge.test/variant.m3u8")
		case "http://edge.test/variant.m3u8":
			answer.Body = io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nhttp://10.255.255.2/1.ts\n"))
		default:
			return guarded.RoundTrip(req)
		}
		return answer, nil
	})
	src := &hlsSource{origin: origin, timeout: time.Second}
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nvariant.m3u8\n"
	r, err := src.openHLS(t.Context(), client, &http.Response{Request: &http.Request{URL: origin}, Body: http.NoBody}, bufio.NewReader(strings.NewReader(master)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	_, _ = io.Copy(io.Discard, r)
	if err := r.failure(); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a private segment of a variant reached over http: %v, want it refused", err)
	}
}

// A renewed session starts over at the administrator's own address: when that
// answers without a redirect to http, the session before it does not hold the
// new one to public addresses.
func TestARenewedSessionStartsWithItsOwnReach(t *testing.T) {
	origin, _ := url.Parse("https://10.255.255.1/live.m3u8")
	in := &hlsInput{src: &hlsSource{origin: origin}, client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
			Body: io.NopCloser(strings.NewReader("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\n1.ts\n"))}, nil
	})}}
	in.downgraded.Store(true)
	if _, err := in.renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if in.downgraded.Load() {
		t.Error("the renewed session is still held to public addresses")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func livetvtestClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	allow(t, srv)
	return makeClients(livetv.AddressPolicy{}, time.Second).stream
}

// One oversized segment costs its read and is let go: the reader keeps no
// buffer of that size for the rest of the channel's life.
func TestHLSOversizedSegmentIsLetGo(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.oversize[4] = true })
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// The window may move on while the oversized segment is read.
	got, err := readMarkers(t, s, 4)
	if err != nil || got[0] != 3 || slices.Contains(got, 4) || !consecutive(got[1:], got[1]) {
		t.Fatalf("read %v, %v", got, err)
	}
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	if mem.HeapAlloc > 24<<20 {
		t.Errorf("%d MiB held after an oversized segment", mem.HeapAlloc>>20)
	}
}

// A playlist slow to answer is not asked again the moment it answers.
func TestHLSReloadsKeepAGap(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	// 60 ms real is 1.5 s on the clock: longer than the half target
	// duration a load that brought nothing waits.
	l.set(func(l *liveHLS) { l.playlistDelay, l.stopAt = 60*time.Millisecond, 7 })
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_, _ = readMarkers(t, s, 100)
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := 1; i < len(l.reloads) && i < len(l.reloadEnds); i++ {
		if gap := l.reloads[i].Sub(l.reloadEnds[i-1]); gap < minReloadGap-100*time.Millisecond {
			t.Errorf("reload %d asked %v after the last answer", i, gap)
		}
	}
}

// A segment listed as lasting next to nothing is paced as the target
// duration says, not passed at once.
func TestHLSTinyDurationsArePaced(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.extinf, l.target = "0.000001", 4*time.Second })
	start := clock.now()
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := readMarkers(t, s, 3); err != nil {
		t.Fatal(err)
	}
	// The start's segments last the target's four seconds each, and six
	// seconds go at once: the third, eight seconds in, waits two.
	if took := clock.now().Sub(start); took < 3*time.Second/2 {
		t.Errorf("the start's three segments in %v", took)
	}
}

// A variant's video named by a codec other than H.264, or by one not known
// here, is left to the stream's own validation, not taken for audio.
func TestChooseVariantKeepsOtherVideo(t *testing.T) {
	base, _ := url.Parse("http://h.example/m/master.m3u8")
	for _, codecs := range []string{"mp4v.61,mp4a.40.2", "mp2v,ac-3", "xyz1,mp4a.40.2"} {
		p, err := parseHLS(strings.NewReader("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\""+codecs+"\"\na.m3u8\n"), base)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := chooseVariant(p); !ok {
			t.Errorf("CODECS=%q was taken for audio alone", codecs)
		}
	}
}

// A channel that ends passes on every segment it listed last, however long
// they took to fetch.
func TestHLSEndPassesEverySegment(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := readMarkers(t, s, 3); err != nil {
		t.Fatal(err)
	}
	// The last load brings four segments, each slower to fetch than half a
	// reload interval.
	l.set(func(l *liveHLS) { l.endWith, l.segmentDelay = l.newest()+4, 30*time.Millisecond })
	got, err := readMarkers(t, s, 100)
	if !errors.Is(err, io.EOF) || len(got) == 0 || got[len(got)-1] != l.endWith {
		t.Errorf("read %v, %v; want up to %d and the end", got, err, l.endWith)
	}
}

// A stale copy of the window before reading started repeats nothing; a
// playlist compressed because the source's own headers asked for it plays.
func TestHLSStaleAtStartAndCompressedPlaylists(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.stale, l.staleAt = 3, 2 })
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := readMarkers(t, s, 8); err != nil || !consecutive(got, 3) {
		t.Errorf("across a stale copy at the start: %v, %v", got, err)
	}

	l = newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.gzip = true })
	config := hlsConfig()
	config.Playlist.Headers = map[string]livetv.Secret{"Accept-Encoding": livetv.NewSecret("gzip")}
	s, err = openWith(t, hlsAdapter(clock), config, l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("a compressed playlist: %v", err)
	}
	if got, err := readMarkers(t, s, 3); err != nil || !consecutive(got, 3) {
		t.Errorf("a compressed playlist: %v, %v", got, err)
	}
}

// Close returns once the reading has ended, its request in flight included:
// with a stream limit of one, the source's next stream is not dialed while
// this one's last request is still open.
func TestHLSCloseWaitsForTheReader(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	asked := make(chan struct{})
	ended := make(chan struct{})
	l.mux.HandleFunc("/hang/", func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		<-r.Context().Done()
		close(ended)
	})
	l.set(func(l *liveHLS) { l.segmentRedirect[6] = l.url("/hang/6.ts") })
	a := hlsAdapter(clock)
	a.hlsTimeout = time.Minute
	s, err := openHLSChannel(t, a, l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := readMarkers(t, s, 3); err != nil {
		t.Fatal(err)
	}
	<-asked
	_ = s.Close()
	select {
	case <-s.(*tsStream).body.(*hlsReader).input.done:
	default:
		t.Error("Close returned with the reader still running")
	}
	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Error("the source still had the request open")
	}
}

// Segments encrypted with AES-128 are decrypted: the initialization vector
// from the tag or the media sequence number, the key fetched once while it
// does not change, and kept for a few addresses only.
func TestHLSDecryptsAES128(t *testing.T) {
	for _, tc := range []struct {
		name           string
		withIV, rotate bool
		pad            int
	}{{"sequence", false, false, 0}, {"tag", true, false, 0}, {"rotating", false, true, 0},
		// Segments read in several pieces, decrypted across them.
		{"pieces", false, false, 3*segmentPiece/tsBytes + 7}} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock()
			l := newLiveHLS(t, clock)
			l.set(func(l *liveHLS) {
				l.encrypt, l.withIV, l.rotate, l.shown, l.pad = true, tc.withIV, tc.rotate, 500, tc.pad
			})
			s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8?token="+testToken))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if info := s.Info(); info.VideoCodec != codecH264 {
				t.Errorf("info %+v", info)
			}
			got, err := readMarkers(t, s, 14)
			if err != nil || !consecutive(got, 3) {
				t.Fatalf("read %v, %v", got, err)
			}
			in := s.(*tsStream).body.(*hlsReader).input
			_ = s.Close()
			l.mu.Lock()
			defer l.mu.Unlock()
			fetches := 0
			for path, values := range l.header {
				if strings.HasPrefix(path, "/key/") {
					fetches += len(values)
					for _, v := range values {
						if v != "headervalue" {
							t.Errorf("a key on the channel's host was asked for without the source's header")
						}
					}
				}
			}
			switch {
			case !tc.rotate && fetches != 1:
				t.Errorf("one key fetched %d times", fetches)
			case tc.rotate && (fetches < 14 || len(in.keys) > maxCachedKeys):
				t.Errorf("%d fetches for 14 keys, %d kept", fetches, len(in.keys))
			}
		})
	}
}

// A key that is not one, or one that does not decrypt the segments, skips
// them, and the open fails as a stream that cannot be read for now; a key
// not found fails it with the source's status.
func TestHLSKeyFailures(t *testing.T) {
	clock := newFakeClock()
	a := hlsAdapter(clock)
	for _, tc := range []struct {
		name   string
		body   []byte
		want   error
		reason string
	}{
		{"long", make([]byte, 32), livetv.ErrStreamUnreadable, "unreadable"},
		{"wrong", make([]byte, 16), livetv.ErrStreamUnreadable, "unreadable"},
	} {
		l := newLiveHLS(t, clock)
		l.set(func(l *liveHLS) { l.encrypt, l.keyBody = true, tc.body })
		if _, err := openHLSChannel(t, a, l.url("/live/media.m3u8")); !errors.Is(err, tc.want) || outageReason(err) != tc.reason {
			t.Errorf("%s key: %v (%s)", tc.name, err, outageReason(err))
		}
	}
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.encrypt, l.segmentBase = true, l.url("/missing/") })
	l.mux.HandleFunc("/missing/seg/", l.segment)
	if _, err := openHLSChannel(t, a, l.url("/live/media.m3u8")); outageReason(err) != "http_404" {
		t.Errorf("a key not found: %v (%s)", err, outageReason(err))
	}
}

// An initialization vector is a number of up to 128 bits, its leading
// zeros left out or not.
func TestParseKeyIV(t *testing.T) {
	base, _ := url.Parse("http://h.example/live/media.m3u8")
	for value, want := range map[string]string{
		"0x1234":                             "00000000000000000000000000001234",
		"0X1":                                "00000000000000000000000000000001",
		"0x000102030405060708090a0b0c0d0e0f": "000102030405060708090a0b0c0d0e0f",
	} {
		key, err := parseKey(base, `METHOD=AES-128,URI="k",IV=`+value)
		if err != nil || !key.hasIV || fmt.Sprintf("%x", key.iv) != want {
			t.Errorf("IV=%s: %+v, %v", value, key, err)
		}
	}
}

// A key tag with no address but blank space, or an initialization vector
// without exactly one hexadecimal prefix, is refused before anything is
// fetched.
func TestParseKeyRefusesMalformedTags(t *testing.T) {
	base, _ := url.Parse("http://h.example/live/media.m3u8")
	for _, value := range []string{`METHOD=AES-128,URI="   "`, `METHOD=AES-128,URI="k",IV=1234`, `METHOD=AES-128,URI="k",IV=0x0X1234`,
		`METHOD=AES-128,URI="k",IV=0x`} {
		if key, err := parseKey(base, value); !errors.Is(err, livetv.ErrStreamUnreadable) {
			t.Errorf("%s: %+v, %v", value, key, err)
		}
	}
}

// A caller that cancels the open's context and neither reads nor closes
// the stream does not leave the reader running.
func TestHLSCancelledContextStopsTheReader(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	// Segments larger than the probe reads: the writer is left in the
	// middle of one, waiting for a reader.
	l.set(func(l *liveHLS) { l.pad = 40_000 })
	ctx, cancel := context.WithCancel(t.Context())
	s, err := hlsAdapter(clock).Open(ctx, testRef, hlsConfig(), livetv.NewSecret(l.url("/live/media.m3u8")))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	cancel()
	select {
	case <-s.(*tsStream).body.(*hlsReader).input.done:
	case <-time.After(2 * time.Second):
		t.Error("the reader still runs after its context ended")
	}
}

// The feeder's watchdog never sees a healthy stream silent. Long segments with
// little in them (a slate, a still frame) are passed on a little at a time, not
// a segment at a time. A playlist that declares a target well above its
// segments' length is reloaded and paced by their length, not by its target.
func TestHLSSparseSegmentsKeepFlowing(t *testing.T) {
	for name, tc := range map[string]struct {
		target, period time.Duration
		segments       int // at least so many come in four targets
	}{
		"long segments":                 {target: 15 * time.Second, segments: 4},
		"a long target, short segments": {target: 18 * time.Second, period: time.Second, segments: 48},
	} {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			l := newLiveHLS(t, clock)
			l.set(func(l *liveHLS) { l.target, l.period, l.window = tc.target, tc.period, 30 })
			s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer time.AfterFunc(20*time.Second, func() { _ = s.Close() }).Stop() // a read that never returns
			buf := make([]byte, 64*tsBytes)
			var last time.Time
			var longest time.Duration
			var got []byte
			for began := clock.now(); clock.now().Sub(began) < 4*tc.target; {
				n, err := s.Read(buf)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, buf[:n]...)
				now := clock.now()
				if !last.IsZero() {
					longest = max(longest, now.Sub(last))
				}
				last = now
			}
			if len(markers(got)) < tc.segments || longest >= Watchdog {
				t.Errorf("%d segments, and the stream was silent for %v between reads", len(markers(got)), longest)
			}
		})
	}
}

// Segments sent without their length cost what they hold: with nothing
// reading the stream, a channel holds its queue and no more, not twice that
// in buffers grown to fit.
func TestHLSQueuedSegmentsHoldWhatTheyCarry(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	// About 9 MiB a segment, sent in pieces.
	l.set(func(l *liveHLS) { l.pad, l.chunked = 9<<20/tsBytes, true })
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Nothing reads: the fetcher fills the queue and waits, and the server
	// has finished every answer (its own buffers are let go).
	in := s.(*tsStream).body.(*hlsReader).input
	waitFor(t, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return in.queued.Load() >= maxQueuedBytes && l.inflight == 0
	})
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if fetched := len(l.fetched()); fetched > 2 || held > 24<<20 {
		t.Errorf("%d segments fetched, %d MiB held", fetched, held>>20)
	}
	_ = s.Close()
}

// A channel off the air whose source answers with a page or a finished clip
// is not marked as one the server cannot play: the feed gives up as a source
// that could not be reached, and once the stream is back the channel plays.
// A stream of a kind the server cannot play is still marked.
func TestFeederDoesNotMarkAChannelOffTheAir(t *testing.T) {
	var offAir atomic.Bool
	offAir.Store(true)
	stream := h264Stream(200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ac4.ts":
			_, _ = w.Write(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate, audioDesc: []byte{descExtension, 1, extensionAC4}, sps: spsProgressive720()}))
		case r.URL.Path == "/hls/offline.m3u8":
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body>This channel is off the air</body></html>")
		case r.URL.Path == "/hls/clip.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\noffline.ts\n#EXT-X-ENDLIST\n")
		case offAir.Load():
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "<!DOCTYPE html><html><body>Channel offline</body></html>")
		default:
			_, _ = w.Write(stream)
		}
	}))
	defer srv.Close()
	allow(t, srv)
	store := livetvfake.NewSourceStore()
	ctx := t.Context()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "a", Name: "One", Locator: livetv.NewSecret(srv.URL + "/live/1.ts")},
		{Key: "b", Name: "Two", Locator: livetv.NewSecret(srv.URL + "/ac4.ts")},
		{Key: "c", Name: "Three", Locator: livetv.NewSecret(srv.URL + "/hls/offline.m3u8")},
		{Key: "d", Name: "Four", Locator: livetv.NewSecret(srv.URL + "/hls/clip.m3u8")}}}); err != nil {
		t.Fatal(err)
	}
	channels, _ := store.ListSourceChannels(ctx, source.ID)
	adapter := NewPlaylist("")
	f := NewFeeder(func() livetv.SourceStore { return store }, func() livetv.Adapters { return Adapters{tv.SourceKindPlaylist: adapter} })
	f.Playability = func() livetv.Playability { return store }
	f.budget, f.minDialGap = 300*time.Millisecond, 0
	target := func(i int) livetv.FeedTarget {
		return livetv.FeedTarget{Source: livetv.SourceRef{ID: source.ID, ConfigGeneration: source.ConfigGeneration}, Kind: tv.SourceKindPlaylist,
			ChannelID: channels[i].ID}
	}
	marked := func(i int) bool {
		_, ok, _ := store.Unplayable(ctx, channels[i].ID, time.Now())
		return ok
	}
	for _, i := range []int{0, 2, 3} {
		if err := f.Feed(ctx, target(i), &blockSink{}, nil); !errors.Is(err, livetv.ErrUpstreamUnavailable) || errors.Is(err, livetv.ErrUnsupportedSource) || marked(i) {
			t.Errorf("channel %d off the air: %v, marked %v", i, err, marked(i))
		} else if clip := i == 3; clip != errors.Is(err, livetv.ErrStreamUnreadable) {
			// The hub rests the channel for the one, not for the other.
			t.Errorf("channel %d off the air: %v", i, err)
		}
	}
	offAir.Store(false)
	feedCtx, cancel := context.WithCancel(ctx)
	sink := &countingSink{want: 100, done: cancel}
	if err := f.Feed(feedCtx, target(0), sink, nil); err != nil || sink.packets < 100 {
		t.Errorf("back on the air: %v, %d packets", err, sink.packets)
	}
	if err := f.Feed(ctx, target(1), &blockSink{}, nil); !errors.Is(err, livetv.ErrUnsupportedSource) || !marked(1) {
		t.Errorf("a stream the server cannot play: %v, marked %v", err, marked(1))
	}
}

// A variant that answers with another format's manifest, written over
// several lines, is told from one that answers with a page.
func TestHLSVariantAnsweringAManifestIsUnreadable(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/master", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/dash.mpd\n")
	})
	l.mux.HandleFunc("/dash.mpd", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<MPD xmlns=\"urn:mpeg:dash:schema:mpd:2011\" type=\"dynamic\"></MPD>\n")
	})
	l.mux.HandleFunc("/master-off", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n/off.m3u8\n")
	})
	l.mux.HandleFunc("/off.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "<!DOCTYPE html>\n<html>\n<body>Off the air</body>\n</html>\n")
	})
	a := hlsAdapter(clock)
	if _, err := openHLSChannel(t, a, l.url("/master")); !errors.Is(err, livetv.ErrStreamUnreadable) {
		t.Errorf("a variant answering a manifest: %v", err)
	}
	if _, err := openHLSChannel(t, a, l.url("/master-off")); !errors.Is(err, errDocument) {
		t.Errorf("a variant answering a page: %v", err)
	}
}

// An encrypted channel off the air, whose key and segment addresses
// answer with a page, is an outage, as a clear one is: nothing is marked.
func TestHLSEncryptedChannelOffTheAir(t *testing.T) {
	clock := newFakeClock()
	a := hlsAdapter(clock)
	page := "<html><body>This channel is off the air. Please come back later.</body></html>\n"
	l := newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.encrypt, l.keyBody = true, []byte(page) })
	if _, err := openHLSChannel(t, a, l.url("/live/media.m3u8")); !errors.Is(err, errDocument) {
		t.Errorf("a key answered with a page: %v", err)
	}
	l = newLiveHLS(t, clock)
	l.set(func(l *liveHLS) { l.encrypt = true; l.segmentBase = l.url("/off/") })
	l.mux.Handle("/off/key/", http.StripPrefix("/off", http.HandlerFunc(l.key)))
	l.mux.HandleFunc("/off/seg/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, page) })
	if _, err := openHLSChannel(t, a, l.url("/live/media.m3u8")); !errors.Is(err, errDocument) {
		t.Errorf("encrypted segments answered with a page: %v", err)
	}
}

// A segment whose body is cut short is skipped, not passed on in part.
func TestHLSCutSegmentIsSkipped(t *testing.T) {
	clock := newFakeClock()
	l := newLiveHLS(t, clock)
	l.mux.HandleFunc("/cut/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		_, _ = w.Write(testSegment(4))
	})
	l.set(func(l *liveHLS) { l.segmentRedirect[4] = l.url("/cut/4.ts") })
	s, err := openHLSChannel(t, hlsAdapter(clock), l.url("/live/media.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got, err := readMarkers(t, s, 3); err != nil || !slices.Equal(got, []int64{3, 5, 6}) {
		t.Errorf("read %v, %v; a cut segment was passed on", got, err)
	}
}

// waitFor waits for cond, which observable state makes true, up to ten
// seconds.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(10 * time.Second)
	for !cond() {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("not reached in time")
		}
	}
}
