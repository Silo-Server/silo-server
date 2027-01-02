package ingest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// apartHLS is a live source whose picture and sound have a playlist each. Both
// run on one clock from origin on, with 25 pictures a second.
type apartHLS struct {
	*liveHLS
	origin int64
	// bare sends the sound as files of frames, and tagged says in front when
	// they begin. dated gives the playlists dates.
	bare, tagged, dated bool
	// soundEvery is how long a segment of sound is, numbered from soundFrom.
	soundEvery time.Duration
	soundFrom  int64
	// encrypted has the sound's segments encrypted, each with a key of its own.
	encrypted bool
	// lost are segments of sound that are not there, and gaps those listed as
	// missing.
	lost, gaps func(n int64) bool
	// answer, when set, is what a segment is answered with in place of body,
	// nothing for not found.
	answer func(w http.ResponseWriter, kind string, n int64, body []byte) []byte
}

func newApartHLS(t *testing.T, clock *fakeClock) *apartHLS {
	a := &apartHLS{liveHLS: newLiveHLS(t, clock), origin: clockWrap - ticks(14*time.Second), soundEvery: 2 * time.Second, lost: func(int64) bool { return false }, gaps: func(int64) bool { return false }}
	// The picture's segments listed first are 0 to 5.
	a.mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=9,CODECS="avc1.64001f,mp4a.40.2",AUDIO="aac"
apart/v.m3u8
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="other",URI="apart/none.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aac",NAME="main",DEFAULT=YES,URI="apart/a.m3u8"
`)
	})
	a.mux.HandleFunc("/apart/", a.serve)
	return a
}

func (a *apartHLS) serve(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/apart/")
	kind, every, from := name[:1], a.target, int64(0)
	if kind == "a" {
		every, from = a.soundEvery, a.soundFrom
	}
	if name[1:] == ".m3u8" {
		edge := a.clock.now().Sub(a.start) + 12*time.Second
		last := int64(edge/every) - 1
		first := max(last-int64(12*time.Second/every)+1, 0)
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", max(int(every/time.Second), 1), first+from)
		if a.dated {
			_, _ = fmt.Fprintf(w, "#EXT-X-PROGRAM-DATE-TIME:%s\n", a.start.Add(time.Duration(first)*every).Format("2006-01-02T15:04:05.000Z"))
		}
		for n := first; n <= last; n++ {
			if kind == "a" && a.gaps(n) {
				_, _ = io.WriteString(w, "#EXT-X-GAP\n")
			}
			if kind == "a" && a.encrypted {
				_, _ = fmt.Fprintf(w, "#EXT-X-KEY:METHOD=AES-128,URI=\"../key/%d.bin\"\n", n)
			}
			_, _ = fmt.Fprintf(w, "#EXTINF:%.3f,\n%s%d\n", every.Seconds(), kind, n)
		}
		return
	}
	n, err := strconv.ParseInt(name[1:], 10, 64)
	if err != nil || kind == "a" && a.lost(n) {
		http.NotFound(w, r)
		return
	}
	send := func(body []byte) {
		if a.answer != nil {
			if body = a.answer(w, kind, n, body); body == nil {
				return
			}
		}
		if kind == "a" && a.encrypted {
			var iv [16]byte
			binary.BigEndian.PutUint64(iv[8:], uint64(n+a.soundFrom))
			body = encryptSegment(body, testKey(n), iv)
		}
		_, _ = w.Write(body)
	}
	begins := a.origin + n*ticks(every)
	pw := &packetWriter{cc: map[uint16]byte{}}
	spec := tsStreamSpec{videoType: streamH264, sps: spsProgressive720()}
	tables := func() {
		pw.packet(pidPAT, true, false, psi(0, 1, patBody()))
		pw.packet(testPMTPID, true, false, psi(2, 1, pmtBody(spec)))
	}
	if kind == "v" {
		tables()
		for i := range int(every / (40 * time.Millisecond)) {
			pw.packet(testVideoPID, true, false, timedPES(0xe0, begins+int64(i)*3600, videoES(spec)))
		}
		send(append(pw.out, markerPacket(n)...))
		return
	}
	// Frames of 1024 samples at 48 kHz, as many as fit.
	var es []byte
	frames := int(every / (1024 * time.Second / 48000))
	frame := adtsFrames(1, 3, 2)
	frame = frame[:len(frame)/2]
	if !a.bare {
		spec = tsStreamSpec{videoType: streamADTS, sps: nil}
		tables()
		for i := range frames {
			pw.packet(testVideoPID, true, false, timedPES(0xc0, begins+int64(i)*1920, frame))
		}
		send(pw.out)
		return
	}
	if a.tagged {
		body := append([]byte("PRIV\x00\x00\x00\x35\x00\x00"), clockOwner...)
		body = binary.BigEndian.AppendUint64(body, uint64(begins&(clockWrap-1)))
		es = append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, byte(len(body))}, body...)
	}
	send(append(es, bytes.Repeat(frame, frames)...))
}

func timedPES(id byte, at int64, es []byte) []byte {
	b := append([]byte{0, 0, 1, id, 0, 0, 0x80, 0x80, 5, 0, 0, 0, 0, 0}, es...)
	at &= clockWrap - 1
	copy(b[9:], []byte{0x21 | byte(at>>29)&0x0e, byte(at >> 22), byte(at>>14) | 1, byte(at >> 7), byte(at<<1) | 1})
	return b
}

// heard is when the pictures and the sound of a stream's first segments are, up
// to the marker of segment last, in ticks from the source's origin.
func (a *apartHLS) heard(t *testing.T, s livetv.Stream, last int64) (pictures, sound []int64) {
	t.Helper()
	var tables mpegts.Tables
	buf := make([]byte, tsBytes)
	for {
		if _, err := io.ReadFull(s, buf); err != nil {
			t.Fatalf("read: %v, with %d pictures", err, len(pictures))
		}
		if n := markers(buf); len(n) > 0 {
			if n[0] >= last {
				return pictures, sound
			}
			continue
		}
		pid, begins, body := readPacket(buf)
		if tables.Read(pid, begins, buf, body) || !begins {
			continue
		}
		switch at := after(a.origin, mpegts.PESTime(body)); pid {
		case tables.Current.Video.PID:
			pictures = append(pictures, at)
		case tables.Current.Audio.PID:
			sound = append(sound, at)
		}
	}
}

// A channel whose sound has a playlist of its own plays with that sound, each
// piece of it once, in order, beside the pictures it belongs to. The clock of the
// stream begins anew on the way.
func TestHLSPlaysSoundOfItsOwnPlaylist(t *testing.T) {
	for name, set := range map[string]func(a *apartHLS){
		"stream":                    func(*apartHLS) {},
		"other lengths and numbers": func(a *apartHLS) { a.soundEvery, a.soundFrom = 3*time.Second, 700 },
		"pictures from the middle":  func(a *apartHLS) { a.soundEvery = 5 * time.Second },
		"encrypted":                 func(a *apartHLS) { a.encrypted = true },
		"tables once": func(a *apartHLS) {
			a.answer = func(_ http.ResponseWriter, kind string, n int64, body []byte) []byte {
				switch {
				case kind == "v" && n > 3:
					return body[2*tsBytes:]
				case kind == "a" && n > 8:
					// Its map lists another kind of sound from here on.
					return bytes.Replace(body, []byte{streamADTS, 0xe0 | testVideoPID>>8, testVideoPID & 0xff}, []byte{3, 0xe0 | testVideoPID>>8, testVideoPID & 0xff}, 1)
				}
				return body
			}
		},
		"bare frames":        func(a *apartHLS) { a.bare, a.tagged, a.soundFrom = true, true, 1 },
		"untimed":            func(a *apartHLS) { a.bare = true },
		"untimed with dates": func(a *apartHLS) { a.bare, a.dated, a.soundFrom = true, true, 40 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := newFakeClock()
			a := newApartHLS(t, clock)
			set(a)
			s, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8"))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if info := s.Info(); info.VideoCodec != codecH264 || info.AudioCodec != codecAAC || info.AudioChannels != 2 {
				t.Errorf("info %+v", info)
			}
			pictures, sound := a.heard(t, s, 14)
			if len(sound) == 0 {
				t.Fatal("no sound")
			}
			const frame = 1920
			slack := ticks(soundSlack)
			if off := sound[0] - pictures[0]; off < -slack || off > 2*frame {
				t.Errorf("the sound begins %d ticks after the picture", off)
			}
			if off := pictures[len(pictures)-1] - sound[len(sound)-1]; off > slack {
				t.Errorf("the sound ends %d ticks before the picture", off)
			}
			for i := 1; i < len(sound); i++ {
				// A segment holds whole frames only, so it ends up to one short.
				if gap := sound[i] - sound[i-1]; gap <= 0 || gap > 2*frame {
					t.Fatalf("unit %d of the sound comes %d ticks after the one before it", i, gap)
				}
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.maxInflight != 1 {
				t.Errorf("%d requests at once; one channel is one request at a time", a.maxInflight)
			}
		})
	}
}

// Sound that is missing for a segment is left out, and the pictures go on. Sound
// that stays away ends the stream, for the feeder to dial the channel anew, and a
// channel that never has any does not open.
func TestHLSLosesSoundOfItsOwnPlaylist(t *testing.T) {
	clock := newFakeClock()
	a := newApartHLS(t, clock)
	a.lost = func(n int64) bool { return n == 6 || n >= 12 }
	s, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	pictures, sound := a.heard(t, s, 11)
	missing := ticks(2 * time.Second)
	for i := 1; i < len(pictures); i++ {
		if pictures[i]-pictures[i-1] != 3600 {
			t.Fatalf("picture %d comes %d ticks after the one before it", i, pictures[i]-pictures[i-1])
		}
	}
	holes := 0
	for i := 1; i < len(sound); i++ {
		if gap := sound[i] - sound[i-1]; gap >= missing && gap < missing+2*1920 {
			holes++
		} else if gap <= 0 || gap > 2*1920 {
			t.Fatalf("unit %d of the sound comes %d ticks after the one before it", i, gap)
		}
	}
	if holes != 1 {
		t.Errorf("%d holes in the sound, want the one segment", holes)
	}
	var left []byte
	buf := make([]byte, 64*tsBytes)
	for err == nil {
		var n int
		n, err = s.Read(buf)
		left = append(left, buf[:n]...)
	}
	if !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("the sound stayed away: %v", err)
	}
	if n := markers(left); len(n) != maxSkippedSegments {
		t.Errorf("segments %v went on without sound, want %d", n, maxSkippedSegments)
	}

	// What is around a short segment that is lost keeps its place, and so does
	// sound that does not say when it is heard.
	for _, bare := range []bool{false, true} {
		for _, n := range []int64{18, 20} {
			a = newApartHLS(t, clock)
			a.target, a.soundEvery, a.bare = 6*time.Second, time.Second, bare
			a.lost = func(k int64) bool { return k == n }
			if s, err = openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8")); err != nil {
				t.Fatalf("open: %v", err)
			}
			_, sound := a.heard(t, s, 6)
			for i := 1; i < len(sound); i++ {
				want := int64(2 * 1920)
				if from := n * ticks(time.Second); sound[i-1] < from && sound[i] > from {
					want += ticks(time.Second)
				}
				if gap := sound[i] - sound[i-1]; gap <= 0 || gap > want {
					t.Fatalf("bare %v, %d lost: unit %d at %d comes %d ticks after the one before it", bare, n, i, sound[i], gap)
				}
			}
			if last := sound[len(sound)-1]; last < ticks(35*time.Second) {
				t.Errorf("bare %v, %d lost: the sound ends at %d", bare, n, last)
			}
		}
	}

	// Sound that never gets anywhere is not gathered without end.
	a = newApartHLS(t, clock)
	a.answer = func(_ http.ResponseWriter, kind string, _ int64, body []byte) []byte {
		if kind == "a" {
			return append(body[:3*tsBytes:3*tsBytes], bytes.Repeat(nullPacket(), maxSoundBytes/2/tsBytes)...)
		}
		return body
	}
	a.origin, a.soundEvery = 0, time.Second
	if _, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8")); !errors.Is(err, livetv.ErrStreamUnreadable) {
		t.Errorf("open with sound that stands still: %v", err)
	}

	a = newApartHLS(t, clock)
	a.lost = func(int64) bool { return true }
	if _, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8")); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("open without any sound: %v", err)
	}
}

// Sound that was passed on is not passed on again when it is looked for anew,
// after a segment of the picture was lost or the session renewed.
func TestHLSDoesNotRepeatSound(t *testing.T) {
	for name, status := range map[string]int{"lost picture": http.StatusNotFound, "renewed session": http.StatusForbidden} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := newFakeClock()
			a := newApartHLS(t, clock)
			a.soundEvery = 5 * time.Second
			var refused atomic.Bool
			a.answer = func(w http.ResponseWriter, kind string, n int64, body []byte) []byte {
				if kind == "v" && n == 8 && !refused.Swap(true) {
					w.WriteHeader(status)
					return nil
				}
				return body
			}
			s, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8"))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			_, sound := a.heard(t, s, 14)
			longest := int64(2 * 1920)
			if status == http.StatusNotFound {
				longest += ticks(a.target)
			}
			for i := 1; i < len(sound); i++ {
				if gap := sound[i] - sound[i-1]; gap <= 0 || gap > longest {
					t.Fatalf("unit %d of the sound comes %d ticks after the one before it", i, gap)
				}
			}
			if !refused.Load() {
				t.Error("nothing was refused")
			}
		})
	}
}

// Reading starts as far back as sound in longer segments needs, or its pictures
// run out while they wait for it.
func TestHLSStartsAsFarBackAsItsSound(t *testing.T) {
	m := &hlsMedia{target: 4 * time.Second, first: 20, count: 8}
	for n := range m.count {
		m.segments = append(m.segments, hlsSegment{seq: m.first + n, duration: m.target})
	}
	for sound, want := range map[time.Duration]int64{2 * time.Second: 25, 4 * time.Second: 25, 6 * time.Second: 23, 30 * time.Second: 20} {
		in := &hlsInput{sound: &hlsSound{media: &hlsMedia{target: sound}}, recent: newRecentSet(1), seen: newRecentSet(1)}
		if got := in.pending(m); got[0].seq != want {
			t.Errorf("sound of %v: starts at %d, want %d", sound, got[0].seq, want)
		}
	}
}

// A channel does not begin without its sound when that begins with a gap, or
// with an encrypted segment that has nothing in it.
func TestHLSWaitsForTheFirstSound(t *testing.T) {
	for name, set := range map[string]func(a *apartHLS){
		"gap": func(a *apartHLS) { a.gaps = func(n int64) bool { return n <= 3 } },
		"gaps in each": func(a *apartHLS) {
			a.target, a.soundEvery = 6*time.Second, time.Second
			a.gaps = func(n int64) bool { return n%6 == 0 }
		},
		"empty": func(a *apartHLS) {
			a.encrypted = true
			a.answer = func(_ http.ResponseWriter, kind string, n int64, body []byte) []byte {
				if kind == "a" && n <= 3 {
					return []byte{}
				}
				return body
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			clock := newFakeClock()
			a := newApartHLS(t, clock)
			set(a)
			s, err := openHLSChannel(t, hlsAdapter(clock), a.url("/master.m3u8"))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if info := s.Info(); info.AudioCodec != codecAAC {
				t.Errorf("began without sound: %+v", info)
			}
			pictures, sound := a.heard(t, s, 6)
			if len(sound) == 0 || sound[0]-pictures[0] > ticks(1100*time.Millisecond) {
				t.Errorf("the pictures begin at %d, the sound %d", pictures[0], sound[:min(len(sound), 1)])
			}
		})
	}
}
