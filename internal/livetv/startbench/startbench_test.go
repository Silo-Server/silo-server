package startbench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// keyedClip is a clip whose packets say whether they are of a keyframe ('K')
// or not, and how many came since the last began: ten a second, and the first
// three of every two seconds are.
func keyedClip() *Clip {
	c := &Clip{}
	for i := range 600 {
		packet, at := make([]byte, packetBytes), i*packetBytes
		if i%20 == 0 {
			c.keys = append(c.keys, keyframe{from: at, to: at + 3*packetBytes, seconds: float64(i) / 10})
		}
		if i%20 < 3 {
			packet[4] = 'K'
		}
		packet[5] = byte(i % 20)
		c.clock = append(c.clock, clockAt{at, float64(i) / 10})
		c.data = append(c.data, packet...)
	}
	return c
}

// slowReader takes a keyframe, and looks at what the origin says of it when it
// is given what comes after.
type slowReader struct {
	*httptest.ResponseRecorder
	known func() bool

	keyed, sent, past, timed bool
}

// Flush is when the keyframe is really sent. The time is taken after it.
func (r *slowReader) Flush() { r.sent = r.sent || r.keyed && !r.known() }

func (r *slowReader) Write(p []byte) (int, error) {
	for at := 0; at < len(p); at += packetBytes {
		switch {
		case p[at+4] == 'K':
			r.keyed = true
		case r.keyed:
			r.past, r.timed = true, r.known()
			return at, errors.New("the reader takes no more")
		}
	}
	return len(p), nil
}

func TestPictureIsTimedBeforeWhatFollowsIsRead(t *testing.T) {
	format, _ := FormatOf("h264-1080p30-aac")
	for path, delivery := range map[string]string{"/ts/h264-1080p30-aac/ahead10/a.ts": "ahead10", "/hls/h264-1080p30-aac/hls2/3.ts": "hls2"} {
		sent, _ := DeliveryOf(delivery)
		ch := Channel{Format: format, Delivery: sent}
		o := NewOrigin("http://bench", []Channel{ch}, map[string]*Clip{format.Name: keyedClip()})
		o.Prepare(ch, 0.5) // halfway between two keyframes, and so is what is sent from before
		r := &slowReader{ResponseRecorder: httptest.NewRecorder(), known: func() bool { return !o.Dialed(ch).Picture.IsZero() }}
		o.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if !r.past || !r.sent || !r.timed {
			t.Errorf("%s: went on past the keyframe %v, which was sent before its time was taken %v, its time known by then %v", delivery, r.past, r.sent, r.timed)
		}
	}
}

func TestHeadIsNoDial(t *testing.T) {
	format, _ := FormatOf("h264-1080p30-aac")
	sent, _ := DeliveryOf("hls2")
	ch := Channel{Format: format, Delivery: sent}
	o := NewOrigin("http://bench", []Channel{ch}, map[string]*Clip{format.Name: keyedClip()})
	for _, name := range []string{"a.m3u8", "3.ts"} {
		o.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, "/hls/h264-1080p30-aac/hls2/"+name, nil))
		if dial := o.Dialed(ch); dial != (Dial{}) || len(o.turns) > 0 {
			t.Errorf("%s: a HEAD counts as %+v, and moved the source on %d times", name, dial, len(o.turns))
		}
	}
}

func TestDialFallsWhereItWasPrepared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		format, _ := FormatOf("h264-1080p30-aac")
		ch := Channel{Format: format, Delivery: Live}
		o := NewOrigin("http://bench", []Channel{ch}, map[string]*Clip{format.Name: keyedClip()})
		ctx, hangUp := context.WithCancel(t.Context())
		dial := func() *httptest.ResponseRecorder {
			sent := httptest.NewRecorder()
			go o.ServeHTTP(sent, httptest.NewRequestWithContext(ctx, http.MethodGet, "/ts/h264-1080p30-aac/live/a.ts", nil))
			return sent
		}
		// A proxy looks at the channel before the start, and has its first whole
		// keyframe only after the press.
		dial()
		time.Sleep(1900 * time.Millisecond) //nolint:forbidigo // the synctest clock, which moves at once.
		silo := playing(answered{body: packets, after: 3 * time.Second})
		silo["/live/grant/master.m3u8"] = answered{body: pictureOnly, after: time.Second}
		var sent *httptest.ResponseRecorder
		start, _ := measure(t.Context(), server(told{silo, func(path string) {
			if strings.HasSuffix(path, "/video.m3u8") && sent == nil {
				sent = dial()
			}
		}}), o, time.Second, job{ch: ch, lineups: []map[string]string{{ch.Name(): "1"}}, phase: 0.1}, nil)
		hangUp()
		synctest.Wait()
		if begins := sent.Body.Bytes()[5]; start.Phase != 0.1 || begins != 2 {
			t.Errorf("began %d packets of 20 after a keyframe, and says %v of the way; want 2, and 0.1", begins, start.Phase)
		}
		// Its first packet is due after a tenth of a second, and the next keyframe whole
		// after 2.1.
		if start.Dials != 1 || start.Dialed != 1000 || start.SourceSent != 1100 || start.SourcePicture != 3100 || start.Added() != 900 {
			t.Errorf("%d dials, at %v, first sent at %v, keyframe at %v, added %v; want 1, 1000, 1100, 3100 and 900", start.Dials, start.Dialed, start.SourceSent, start.SourcePicture, start.Added())
		}
	})
}

func TestStartWithoutADialAddsNothing(t *testing.T) {
	var undialed Start
	synctest.Test(t, func(t *testing.T) {
		media := answered{body: packets, after: time.Second}
		silo := playing(media)
		undialed, _ = measure(t.Context(), server(silo), NewOrigin("http://bench", nil, nil), time.Second, job{lineups: []map[string]string{{(Channel{}).Name(): "1"}}}, nil)
	})
	var kept bytes.Buffer
	if err := Write(&kept, undialed); err != nil || undialed.Picture != 1000 || strings.Contains(kept.String(), "source_") {
		t.Errorf("kept as %s (%v), with a time for the source", kept.String(), err)
	}
	// Nor does one whose picture came before the dial's.
	row := Summarize([]Start{undialed, {SourcePicture: 600, Picture: 1000}, {SourcePicture: 1200, Picture: 1000}})[0]
	if row.Added != 400 || row.SourcePicture != 600 || row.Timed != 1 || row.Starts != 3 {
		t.Errorf("added %v over %v in %d of %d starts, want 400 over 600 in 1 of 3", row.Added, row.SourcePicture, row.Timed, row.Starts)
	}
	if row := Summarize([]Start{undialed})[0]; !math.IsNaN(row.Added) {
		t.Errorf("added %v without a dial", row.Added)
	}
}

func TestCompareShowsWhatFailedAndWhatIsMissing(t *testing.T) {
	start := func(format string, picture float64, failure string) Start {
		return Start{Source: "bench playlist", Sent: "live", Format: format, Phase: 0.1, SourcePicture: 100, Picture: picture, Error: failure}
	}
	moved := start("moved", 1100, "")
	moved.Phase = 0.9
	// Nobody dialed the source: the channel was still open.
	open, held := start("open", 200, ""), start("held", 200, "")
	open.SourcePicture, held.SourcePicture = 0, 0
	table := Compare(
		[]Start{start("good", 4100, ""), start("fails", 4100, ""), start("fails", 0, "refused"), start("gone", 4100, ""), start("moved", 4100, ""), start("oftener", 4100, ""), start("open", 4100, ""), held},
		[]Start{start("good", 1100, "broke off"), start("fails", 1100, ""), start("fails", 1100, ""), start("new", 1100, ""), moved, start("oftener", 1100, ""), start("oftener", 1100, ""), open, start("held", 1100, "")})
	// By column: how much faster, how much less was added, and what failed.
	for format, want := range map[string][4]string{
		"good":    {"3.7", "4.0", "0/1", "0/1, 1 later"},
		"fails":   {"-", "-", "1/2", "0/2"},
		"gone":    {"-", "-", "0/1", "-"},
		"new":     {"-", "-", "-", "0/1"},
		"moved":   {"-", "-", "0/1", "0/1"},
		"oftener": {"-", "-", "0/1", "0/2"},
		"open":    {"-", "-", "0/1", "0/1"},
		"held":    {"-", "-", "0/1", "0/1"},
	} {
		var got [4]string
		for line := range strings.Lines(table) {
			if cells := strings.Split(line, " | "); len(cells) > 15 && cells[1] == format {
				got = [4]string{cells[8], cells[11], cells[14], strings.TrimSuffix(cells[15], " |\n")}
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", format, got, want)
		}
	}
	_, below, _ := strings.Cut(table, "\n\n")
	for _, named := range []string{"before: bench playlist, new", "after: bench playlist, gone", "keyframe offsets or counts): bench playlist, moved", "keyframe offsets or counts): bench playlist, oftener", "without a source timestamp): bench playlist, open", "without a source timestamp): bench playlist, held"} {
		if !strings.Contains(below, named) {
			t.Errorf("below the table: %q, without %q", below, named)
		}
	}
}

// site is a Silo server with one session, by path and query: what it answers,
// after how long.
type site map[string]answered

// fakes is held while a site is read, and by what changes one that is in use: a player asks
// for its playlist and its media side by side.
var fakes sync.Mutex

type answered struct {
	body string
	// after is when it begins to come, and rest how much later the body does.
	after, rest time.Duration
	err         error
	// status is 200 when it is not given, to where a redirect goes, and wait the seconds to
	// leave it alone.
	status   int
	to, wait string
}

// A picture and a sound begin as FFmpeg has them begin, the picture with a clock in front.
// Only a keyframe is marked as one that can be decoded by itself, and all of the sound.
var (
	tablePacket  = "\x47\x40\x00\x10" + strings.Repeat("\xFF", 184)
	picturePES   = "\x47\x41\x00\x30\x07\x50" + strings.Repeat("\x10", 6) + "\x00\x00\x01\xE0" + strings.Repeat("\xFF", 172)
	laterPES     = strings.Replace(picturePES, "\x07\x50", "\x07\x10", 1)
	soundPES     = "\x47\x41\x01\x30\x01\x40\x00\x00\x01\xC0" + strings.Repeat("\xFF", 178)
	packets      = tablePacket + soundPES + picturePES
	laterPackets = tablePacket + soundPES + laterPES
	soundPackets = tablePacket + soundPES
	initFile     = boxed("ftyp", "") + boxed("moov", handler("vide"))
	fragment     = fragmentOf(keyed, "\x00\x00\x02\x05", "\x00\x00\x00\x02"+moofSize+keyed+"SIZESIZE")
)

// What FFmpeg says of a sample that is a keyframe, and of one that is not.
const keyed, dependent, moofSize = "\x02\x00\x00\x00", "\x01\x01\x00\x00", "\x00\x00\x00\x64"

// fragmentOf is a fragment whose samples are of all, unless its run says otherwise.
func fragmentOf(all, has, run string) string {
	head := boxed("tfhd", "\x00\x02\x00\x38"+"\x00\x00\x00\x01"+"TIMESIZE"+all)
	return boxed("styp", "") + boxed("moof", boxed("mfhd", "x")+boxed("traf", head+boxed("trun", has+run))) + boxed("mdat", "x")
}

// handler says what a track is of.
func handler(of string) string { return boxed("hdlr", strings.Repeat("\x00", 8)+of) }

func boxed(name, body string) string {
	return string(binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))) + name + body
}

// ready is a session that can be played, by its id.
const ready = `{"id":"%v","state":"ready","master_url":"/live/grant/master.m3u8","playback":{"video":{"codec":"h264"}}}`

func (s site) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	fakes.Lock()
	a, given := s[r.URL.RequestURI()]
	fakes.Unlock()
	id, session := strings.CutPrefix(r.URL.Path, "/api/v2/tv/sessions/")
	switch {
	case session && r.Method == http.MethodDelete:
		a.status = cmp.Or(a.status, http.StatusNoContent)
	case given:
	case session:
		a.body = fmt.Sprintf(ready, id)
	case strings.HasSuffix(r.URL.Path, "/session"):
		a.body = fmt.Sprintf(ready, 1)
	}
	if channel, start := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/v2/tv/channels/"), "/session"); start {
		a.body = strings.Replace(a.body, "{", fmt.Sprintf(`{"channel_id":%q,`, channel), 1)
	}
	select {
	case <-time.After(a.after):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	if a.err != nil {
		return nil, a.err
	}
	return &http.Response{Request: r, StatusCode: cmp.Or(a.status, http.StatusOK), Header: http.Header{"Location": {a.to}, "Retry-After": {a.wait}}, Body: io.NopCloser(&slowBody{strings.NewReader(a.body), r.Context().Done(), a.rest})}, nil
}

type slowBody struct {
	io.Reader
	over <-chan struct{}
	rest time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	select {
	case <-time.After(b.rest):
	case <-b.over:
		return 0, context.Canceled
	}
	b.rest = 0
	return b.Reader.Read(p)
}

// playing is a site whose stream is two segments of the picture.
func playing(media answered) site {
	return site{"/live/grant/master.m3u8": {body: pictureOnly}, "/live/grant/video.m3u8": {body: twoSegments}, "/live/grant/1.ts": media, "/live/grant/2.ts": media}
}

func (s site) watch(t *testing.T, takes Takes, watch time.Duration) Start {
	start, _ := server(s).Watch(t.Context(), "1", takes, watch, nil)
	return start
}

// told is a site that says which path it is asked for, before it answers.
type told struct {
	site
	asked func(path string)
}

func (s told) RoundTrip(r *http.Request) (*http.Response, error) {
	fakes.Lock()
	s.asked(r.URL.Path)
	fakes.Unlock()
	return s.site.RoundTrip(r)
}

func server(answers http.RoundTripper) *Server {
	return &Server{Base: "http://silo", client: &http.Client{Transport: answers}}
}

const (
	pictureOnly = "#EXT-X-STREAM-INF:BANDWIDTH=1\nvideo.m3u8\n"
	twoSegments = "#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:2,\n1.ts\n#EXTINF:2,\n2.ts\n"
)

func TestSoundLoadsBesideThePicture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		media := answered{body: packets, after: time.Second}
		start := site{
			"/live/grant/master.m3u8": {body: `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="sound",URI="sound/list.m3u8"` + "\n" + pictureOnly},
			"/live/grant/video.m3u8":  {body: twoSegments}, "/live/grant/1.ts": media, "/live/grant/2.ts": media,
			"/live/grant/sound/list.m3u8": {body: twoSegments}, "/live/grant/sound/1.ts": {body: soundPackets, after: 1500 * time.Millisecond}, "/live/grant/sound/2.ts": {body: soundPackets, after: time.Second},
		}.watch(t, Takes{}, 2*time.Second)
		// The first sound is asked for once the first of the picture is there,
		// and does not wait for the second.
		if start.Picture != 2500 || start.Stalls != 0 || start.Error != "" {
			t.Errorf("picture after %v ms, %d stalls, error %q; want it with the first sound, after 2500", start.Picture, start.Stalls, start.Error)
		}
	})
}

func TestWatchEndsOnTime(t *testing.T) {
	// What is shown of the five seconds, before the second segment that is still on
	// its way when they are over: two seconds, the last of them slower, or one that a
	// player with little in hand begins half a second later and plays slower.
	for _, c := range []struct {
		takes   Takes
		list    string
		stalled float64
	}{
		{Takes{}, twoSegments, 2947},
		{Takes{Parts: true}, strings.ReplaceAll(twoSegments, "#EXTINF:2", "#EXTINF:1"), 3447},
	} {
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			start := site{
				"/live/grant/master.m3u8": {body: pictureOnly},
				"/live/grant/video.m3u8":  {body: c.list},
				"/live/grant/1.ts":        {body: packets, after: time.Second},
				"/live/grant/2.ts":        {body: packets, after: time.Hour},
			}.watch(t, c.takes, 5*time.Second)
			if start.Error != "" || start.Stalls != 1 || math.Round(start.Stalled) != c.stalled {
				t.Errorf("%d stalls of %v ms, error %q; want 1 of %v ms", start.Stalls, start.Stalled, start.Error, c.stalled)
			}
			if took := time.Since(began); took != 6*time.Second {
				t.Errorf("took %v, want 6s", took)
			}
		})
	}
}

func TestPaceIsTheWebApps(t *testing.T) {
	// What liveFollow in web/src/lib/tv/liveTimeline.ts says for these segments and starts.
	at := func(seconds float64) *float64 { return &seconds }
	for _, c := range []struct {
		longest       float64
		start         *float64
		parts         bool
		nudged        float64
		ahead, behind float64
		want          float64
	}{
		{longest: 2, ahead: 1.4, behind: 3.4, want: 0.95},
		{longest: 2, ahead: 1.6, behind: 3.4, want: 1},
		{longest: 2, ahead: 1.4, behind: 3.6, want: 1},
		{longest: 2, nudged: -nudge, ahead: 6.4, behind: 6.4, want: 0.95},
		{longest: 2, nudged: -nudge, ahead: 6.6, behind: 6.6, want: 1},
		{longest: 2, ahead: 11, behind: 12.1, want: 1.05},
		{longest: 2, nudged: nudge, ahead: 8.6, behind: 8.6, want: 1.05},
		{longest: 2, nudged: nudge, ahead: 8.4, behind: 8.4, want: 1},
		{longest: 2, parts: true, ahead: 5, behind: 8.4, want: 0.95},
		{longest: 2, parts: true, ahead: 5, behind: 8.6, want: 1},
		{longest: 6, ahead: 2.9, behind: 11.4, want: 0.95},
		{longest: 6, ahead: 3.1, behind: 11.4, want: 1},
		{longest: 2, start: at(-20), ahead: 1.4, behind: 17.4, want: 0.95},
		{longest: 2, start: at(-20), ahead: 1.6, behind: 37.9, want: 1},
	} {
		p := &player{low: c.parts, nudged: c.nudged, had: c.ahead, video: track{loaded: c.ahead},
			list: mediaPlaylist{longest: c.longest, start: c.start, segments: []listed{{seq: 1, seconds: c.behind - c.ahead}}}}
		if p.pace(); 1+p.nudged != c.want {
			t.Errorf("%+v: plays at %v", c, 1+p.nudged)
		}
	}
}

func TestDistanceFromLiveCountsParts(t *testing.T) {
	// Two seconds in four parts, and then six tenths that are still written.
	list := `#EXT-X-MEDIA-SEQUENCE:1
#EXT-X-PART:DURATION=0.5,URI="part_000001_00.ts"
#EXT-X-PART:DURATION=0.5,URI="part_000001_01.ts"
#EXT-X-PART:DURATION=0.5,URI="part_000001_02.ts"
#EXT-X-PART:DURATION=0.5,URI="part_000001_03.ts"
#EXTINF:2.0,
seg_000001.ts
#EXT-X-PART:DURATION=0.3,URI="part_000002_00.ts"
#EXT-X-PART:DURATION=0.3,URI="part_000002_01.ts"
`
	for loads, pieces := range map[string][]listed{
		"nothing":                 nil,
		"a part":                  {{seq: 1, part: 0, seconds: 0.5}},
		"the segment":             {{seq: 1, part: -1, seconds: 2}},
		"the segment, and a part": {{seq: 1, part: -1, seconds: 2}, {seq: 2, part: 0, seconds: 0.3}},
		"all there is":            {{seq: 1, part: -1, seconds: 2}, {seq: 2, part: 0, seconds: 0.3}, {seq: 2, part: 1, seconds: 0.3}},
	} {
		p := &player{out: &Start{}, video: track{last: -1, lastPart: -1}, dark: time.NewTimer(time.Hour), watch: time.Hour, over: func() {}}
		for _, l := range pieces {
			p.took(&p.video, l)
		}
		p.played = 0
		if got := p.fromEnd(parseMedia([]byte(list))); math.Abs(got-2.6) > 1e-9 {
			t.Errorf("with %s loaded: %.2f s from the end, want 2.6", loads, got)
		}
	}
}

func TestHLSSourceGoesOnBetweenReloads(t *testing.T) {
	// A player of segments of eight seconds comes back after each, and one that has left
	// for longer than that begins again.
	synctest.Test(t, func(t *testing.T) {
		ch := Channel{Format: Format{Name: "f"}, Delivery: Delivery{Segment: 8}}
		o := NewOrigin("http://source", []Channel{ch}, nil)
		if !o.away(ch, 8) {
			t.Error("the first is taken for one that was there")
		}
		for range 3 {
			time.Sleep(9 * time.Second) //nolint:forbidigo // the bubble's clock
			if o.away(ch, 8) {
				t.Error("a player that comes for the next segment is taken for another")
			}
		}
		time.Sleep(20 * time.Second) //nolint:forbidigo // the bubble's clock
		if !o.away(ch, 8) {
			t.Error("one that comes after 20 seconds is taken for the same")
		}
	})
}

func TestServerThatNeverAnswersIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent := answering(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		began := time.Now()
		_, err := server(silent).TakesParts(context.Background())
		if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || took != answerIn {
			t.Errorf("gave up after %v with %v, want %v", took, err, answerIn)
		}
	})
}

func TestPictureThatStopsAgainIsHeld(t *testing.T) {
	const ms, late = time.Millisecond, time.Hour
	// The last second in hand is played slower, so a stall begins that much later.
	const slower = 1000/0.95 - 1000
	// Each segment lasts two seconds. The first is there after one, and what is given is how
	// long each of the others takes. The picture goes on with the first bit after a stall
	// that is the first. After another it waits for five seconds of video, or until five
	// seconds are over.
	for _, c := range []struct {
		takes   []time.Duration
		stalls  int
		stalled float64
	}{
		{[]time.Duration{2500 * ms, 2500 * ms, 2000 * ms, 1000 * ms}, 2, 500 + 3500 - slower},
		// What came is shown then, by half a second before the end.
		{[]time.Duration{2500 * ms, 2500 * ms, late}, 3, 500 + 5000 + 500 - 2*slower},
		{[]time.Duration{2500 * ms, 8000 * ms, late}, 2, 500 + 6000 - slower},
		// Nobody sees the first, and the picture goes on as slow as it was.
		{[]time.Duration{2200 * ms, 2500 * ms, late}, 2, 500 + 5300 - 3*slower},
	} {
		synctest.Test(t, func(t *testing.T) {
			silo := site{"/live/grant/master.m3u8": {body: pictureOnly}}
			list := fmt.Sprintf("#EXT-X-TARGETDURATION:2\n#EXT-X-START:TIME-OFFSET=-%d\n#EXT-X-MEDIA-SEQUENCE:1\n", 2*len(c.takes)+2)
			for i, after := range append([]time.Duration{time.Second}, c.takes...) {
				name := fmt.Sprintf("%d.ts", i+1)
				list += "#EXTINF:2,\n" + name + "\n"
				silo["/live/grant/"+name] = answered{body: packets, after: after}
			}
			silo["/live/grant/video.m3u8"] = answered{body: list}
			start := silo.watch(t, Takes{}, 12*time.Second)
			if start.Stalls != c.stalls || math.Abs(start.Stalled-c.stalled) > 0.1 || start.Error != "" {
				t.Errorf("%v: %d stalls of %v ms, error %q; want %d of %v ms", c.takes, start.Stalls, start.Stalled, start.Error, c.stalls, c.stalled)
			}
		})
	}
}

func TestPictureStandsStillUntilTheNextStream(t *testing.T) {
	// It stands for what the first segment of the next takes, which nobody sees when that
	// is short.
	for took, stalls := range map[time.Duration]int{200 * time.Millisecond: 0, 300 * time.Millisecond: 1} {
		synctest.Test(t, func(t *testing.T) {
			media := answered{body: packets, after: took}
			start := site{
				"/live/grant/master.m3u8": {body: pictureOnly},
				"/live/grant/video.m3u8":  {body: "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES\n" + twoSegments},
				"/live/grant/1.ts":        media, "/live/grant/2.ts": media,
				"/live/grant/video.m3u8?_HLS_msn=3": {status: http.StatusGone, after: 3 * time.Second},
			}.watch(t, Takes{}, 5*time.Second)
			if start.Restarts != 1 || start.Stalls != stalls || math.Round(start.Stalled) != float64(stalls)*millis(took) || start.Error != "" {
				t.Errorf("%d streams given up, %d stalls of %v ms, error %q; want one, and %d of %v", start.Restarts, start.Stalls, start.Stalled, start.Error, stalls, took)
			}
		})
	}
}

func TestStreamThatStaysGoneFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := site{
			"/live/grant/master.m3u8": {body: pictureOnly},
			"/live/grant/video.m3u8":  {body: twoSegments},
			"/live/grant/1.ts":        {body: packets, after: time.Second},
			"/live/grant/2.ts":        {status: http.StatusGone},
		}.watch(t, Takes{}, 20*time.Second)
		if start.Restarts != 3 || start.Error == "" || start.Picture != 1000 {
			t.Errorf("loaded again %d times, picture after %v ms, error %q; want it to fail after three", start.Restarts, start.Picture, start.Error)
		}
	})
}

func TestFailureIsKeptWithoutItsAddress(t *testing.T) {
	for _, c := range []struct {
		path  string
		fails answered
		want  string
	}{
		{"/api/v2/tv/channels/1/session", answered{err: errors.New("connection reset")}, "connection reset"},
		{"/api/v2/tv/channels/1/session", answered{status: http.StatusConflict, body: limitReached}, "status 409 tv_stream_limit_reached source"},
		{"/live/grant/video.m3u8", answered{err: errors.New("connection reset")}, "connection reset"},
		{"/live/grant/2.ts", answered{status: http.StatusFound, to: "http://silo:bad/live/grant/2.ts"}, "redirected"},
	} {
		synctest.Test(t, func(t *testing.T) {
			silo := playing(answered{body: packets})
			silo[c.path] = c.fails
			start := silo.watch(t, Takes{}, 10*time.Second)
			if !strings.Contains(start.Error, c.want) || strings.Contains(start.Error, "/live/") || strings.Contains(start.Error, "http://") {
				t.Errorf("%s: error %q, want %q without an address", c.path, start.Error, c.want)
			}
		})
	}
}

// limitReached is a problem of the API's, with an address in what it says.
const limitReached = `{"type":"https://siloserver.org/docs/api/v2/problems/tv_stream_limit_reached","detail":"no stream of http://provider/live/token",` +
	`"errors":[{"location":"/live/token","code":"source","detail":"http://provider/live/token"}]}`

func TestFailuresAreTakenAsTheWebAppTakesThem(t *testing.T) {
	const parts = "#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-PART:DURATION=0.5,URI=\"1.0.ts\"\n"
	const ended = `{"type":"https://siloserver.org/docs/api/v2/problems/tv_session_ended"}`
	const threeSegments = twoSegments + "#EXTINF:2,\n3.ts\n"
	for _, c := range []struct {
		path string
		// fails is the first answer, and all of them when it always fails.
		fails   answered
		always  bool
		picture float64
		failure string
	}{
		{path: "master.m3u8", fails: answered{status: http.StatusNotFound}, failure: "status 404"},
		{path: "master.m3u8", fails: answered{status: http.StatusServiceUnavailable}, picture: 1500},
		{path: "video.m3u8", fails: answered{status: http.StatusNotFound}, picture: 1500},
		{path: "video.m3u8", fails: answered{body: parts}, picture: 1500},
		{path: "video.m3u8", fails: answered{body: parts}, always: true, failure: "no whole segment"},
		{path: "video.m3u8", fails: answered{status: http.StatusGone, body: ended}, failure: "session ended"},
		{path: "1.ts", fails: answered{status: http.StatusServiceUnavailable}, picture: 1500},
		// The one after the first may begin with no keyframe, and is no picture.
		{path: "1.ts", fails: answered{status: http.StatusNotFound}, failure: "status 404"},
		{path: "1.ts", fails: answered{status: http.StatusServiceUnavailable}, always: true, failure: "status 503"},
		// After the picture the next is taken, and none comes after the last.
		{path: "2.ts", fails: answered{status: http.StatusNotFound}, picture: 1000, failure: "status 404"},
		{path: "3.ts", fails: answered{status: http.StatusNotFound}, picture: 1000},
	} {
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			media, asked := answered{body: packets, after: time.Second}, 0
			silo := playing(media)
			silo["/live/grant/1.0.ts"], silo["/live/grant/3.ts"], silo["/live/grant/video.m3u8"] = media, media, answered{body: threeSegments}
			at := "/live/grant/" + c.path
			usual := silo[at]
			silo[at] = c.fails
			start, _ := server(told{silo, func(path string) {
				if path != at {
					return
				}
				if asked++; asked == 2 && !c.always {
					silo[at] = usual
				}
			}}).Watch(t.Context(), "1", Takes{Parts: true}, 3*time.Second, nil)
			// With a picture it goes on to the end of the watch. Without one it ends at
			// once, or after the waits of all its tries.
			ends := millis(3*time.Second) + c.picture
			if c.always {
				ends = 5500
			} else if c.picture == 0 {
				ends = 0
			}
			if took := millis(time.Since(began)); took != ends {
				t.Errorf("%s after %+v: ended after %v ms, want %v", c.path, c.fails, took, ends)
			}
			if start.Picture != c.picture || start.Restarts != 0 || (start.Error == "") != (c.failure == "") || !strings.Contains(start.Error, c.failure) {
				t.Errorf("%s after %+v: picture after %v ms, %d streams given up, error %q; want %v ms and %q", c.path, c.fails, start.Picture, start.Restarts, start.Error, c.picture, c.failure)
			}
		})
	}
}

func TestLateAnswersAreTakenAsTheWebAppTakesThem(t *testing.T) {
	for _, c := range []struct {
		path string
		// late is the first answer, and all of them when it is always late.
		late    answered
		always  bool
		picture float64
		failure string
	}{
		{path: "master.m3u8", late: answered{after: 12 * time.Second}, picture: 11500},
		{path: "master.m3u8", late: answered{after: 12 * time.Second}, always: true, failure: "master: timed out"},
		{path: "video.m3u8", late: answered{after: 12 * time.Second}, picture: 11500},
		{path: "1.ts", late: answered{after: 12 * time.Second}, picture: 11500},
		// What has begun to come is waited for longer.
		{path: "1.ts", late: answered{body: packets, after: 9 * time.Second, rest: 9 * time.Second}, always: true, picture: 18000},
		{path: "1.ts", late: answered{body: packets, after: 9 * time.Second, rest: 12 * time.Second}, picture: 21500},
	} {
		synctest.Test(t, func(t *testing.T) {
			began, asked := time.Now(), 0
			silo, at := playing(answered{body: packets, after: time.Second}), "/live/grant/"+c.path
			usual := silo[at]
			silo[at] = c.late
			start, _ := server(told{silo, func(path string) {
				if path != at {
					return
				}
				if asked++; asked == 2 && !c.always {
					silo[at] = usual
				}
			}}).Watch(t.Context(), "1", Takes{}, time.Second, nil)
			// Three tries, and the waits between them.
			if took := time.Since(began); c.picture == 0 && took != 31500*time.Millisecond {
				t.Errorf("%s: gave up after %v, want 31.5s", c.path, took)
			}
			if start.Picture != c.picture || start.Error != c.failure {
				t.Errorf("%s after %+v: picture after %v ms, error %q; want %v ms and %q", c.path, c.late, start.Picture, start.Error, c.picture, c.failure)
			}
		})
	}
}

func TestReadThatFailsIsNoEndOfTheStart(t *testing.T) {
	const starting, held, polled = `{"id":"1","state":"starting"}`, "/api/v2/tv/sessions/1?wait_seconds=10", "/api/v2/tv/sessions/1"
	down := answered{status: http.StatusServiceUnavailable}
	for _, c := range []struct {
		// holds is a server that holds a read.
		holds bool
		// reads are the answers to the reads in turn, the last to all that follow.
		reads []answered
		// asks are the reads' addresses, when it is ready.
		asks    []string
		ready   float64
		failure string
	}{
		{reads: []answered{down, {body: fmt.Sprintf(ready, 1)}}, asks: []string{polled, polled}, ready: 2000},
		{reads: []answered{{body: "{}"}, {body: fmt.Sprintf(ready, 1)}}, asks: []string{polled, polled}, ready: 2000},
		// One that was to be held and failed is not held again.
		{holds: true, reads: []answered{down, {body: fmt.Sprintf(ready, 1)}}, asks: []string{held, polled}, ready: 1000},
		// One that was not held is not asked in a loop.
		{holds: true, reads: []answered{{body: starting, after: 4 * time.Second}, {body: starting}, {body: fmt.Sprintf(ready, 1)}}, asks: []string{held, held, held}, ready: 5000},
		{reads: []answered{down}, failure: "not ready after 45s; last read: status 503"},
	} {
		synctest.Test(t, func(t *testing.T) {
			silo := playing(answered{body: packets})
			silo["/api/v2/tv/channels/1/session"] = answered{body: starting}
			silo["/api/v2/tv/capabilities"] = answered{body: fmt.Sprintf(`{"live_quick_start":%t}`, c.holds)}
			var asks []string
			over := 0
			s := server(answering(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == polled && r.Method == http.MethodGet {
					silo[r.URL.RequestURI()] = c.reads[min(len(asks), len(c.reads)-1)]
					asks = append(asks, r.URL.RequestURI())
				} else if r.URL.Path == polled {
					over++
				}
				return silo.RoundTrip(r)
			}))
			if takes, err := s.TakesParts(t.Context()); takes != c.holds || err != nil {
				t.Fatalf("takes parts %t, %v", takes, err)
			}
			start, _ := s.Watch(t.Context(), "1", Takes{}, time.Second, nil)
			if start.Ready != c.ready || start.Error != c.failure || c.asks != nil && !slices.Equal(asks, c.asks) || over == 0 {
				t.Errorf("%+v: ready after %v ms by %q, error %q, ended %d times; want %v ms by %q, %q, and ended", c.reads, start.Ready, asks, start.Error, over, c.ready, c.asks, c.failure)
			}
		})
	}
}

// answering is a server by what it does with a request.
type answering func(*http.Request) (*http.Response, error)

func (a answering) RoundTrip(r *http.Request) (*http.Response, error) { return a(r) }

// inParts lists segments of two seconds from 1 on, those after whole by their parts
// too, and so many parts of the next.
func inParts(start string, whole, segments, more int) string {
	list := "#EXT-X-TARGETDURATION:2\n#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=6.0\n#EXT-X-MEDIA-SEQUENCE:1\n" + start
	for n := 1; n <= segments+1; n++ {
		parts := 4
		if n > segments {
			parts = more
		}
		for i := range parts {
			if n > whole {
				list += fmt.Sprintf("#EXT-X-PART:DURATION=0.5,URI=\"%d_%d.ts\"\n", n, i)
			}
		}
		if n <= segments {
			list += fmt.Sprintf("#EXTINF:2,\n%d.ts\n", n)
		}
	}
	return list
}

// What is loaded is what hls.js 1.7.5 was seen to load, with the web app's settings.
func TestPartsAndWholeSegmentsAreLoadedAsHlsLoadsThem(t *testing.T) {
	type lists map[string]answered
	// Six seconds that a channel opened with, in pieces.
	const opening = "#EXT-X-TARGETDURATION:6\n#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=6.0\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-PART:DURATION=3,URI=\"1_0.ts\"\n#EXTINF:3,\npart_000001_00.ts\n" +
		"#EXT-X-PART:DURATION=3,URI=\"2_0.ts\"\n#EXTINF:3,\npart_000001_01.ts\n#EXT-X-PART:DURATION=0.5,URI=\"3_0.ts\"\n"
	for name, c := range map[string]struct {
		lists lists
		watch time.Duration
		want  string
		// whole is a player that takes no parts.
		whole bool
	}{
		// The first ends before the segment that is written has come as far.
		"first shorter than the last": {lists: lists{"": {body: inParts("", 0, 2, 3) + "#EXT-X-PART:DURATION=0.25,URI=\"3_3.ts\"\n"}}, watch: time.Second,
			want: "1 2_0 2_1 2_2 2_3 3_0 3_1 3_2 3_3"},
		"no parts taken": {lists: lists{"": {body: inParts("", 0, 2, 3)}}, watch: time.Second, want: "1 2", whole: true},
		"first as long":  {lists: lists{"": {body: inParts("", 0, 2, 3)}}, watch: time.Second, want: "1_0 1_1 1_2 1_3 2_0 2_1 2_2 2_3 3_0 3_1 3_2"},
		// The third is had in parts to its end, which is no further than the fourth has come.
		"next longer than the last": {lists: lists{"": {body: inParts("#EXT-X-START:TIME-OFFSET=-0.5\n", 0, 2, 1)}, "?_HLS_msn=3&_HLS_part=1": {body: inParts("", 2, 3, 3) + "#EXT-X-PART:DURATION=0.25,URI=\"4_3.ts\"\n"}}, watch: time.Second, want: "3_0 3_1 3_2 3_3"},
		// It begins in the segment that is written, which it takes no parts of.
		"parts of the last only": {lists: lists{"": {body: inParts("#EXT-X-START:TIME-OFFSET=-0.5\n", 3, 3, 2)}, "?_HLS_msn=4&_HLS_part=2": {body: inParts("", 4, 4, 1), after: time.Second}}, watch: 2 * time.Second, want: "3 4"},
		"far behind the parts":   {lists: lists{"": {body: inParts("#EXT-X-START:TIME-OFFSET=-12.5\n", 5, 7, 1)}}, watch: time.Second, want: "2 3 4 5 6 7"},
		// Its pieces are one long segment, so that 6.5 seconds in hand are not enough.
		"long opening": {lists: lists{"": {body: opening}, "?_HLS_msn=3&_HLS_part=1": {body: opening + "#EXTINF:0.5,\n3.ts\n#EXT-X-PART:DURATION=0.5,URI=\"4_0.ts\"\n"}}, watch: time.Second, want: "part_000001_00 2_0 3_0 4_0"},
		// With enough in hand it goes by whole segments, and by parts again with little.
		"enough in hand": {lists: lists{"": {body: inParts("#EXT-X-START:TIME-OFFSET=-10.5\n", 0, 5, 1)},
			"?_HLS_msn=6&_HLS_part=1": {body: inParts("", 0, 7, 1)}, "?_HLS_msn=8&_HLS_part=1": {body: inParts("", 0, 7, 2), after: 9 * time.Second},
			"?_HLS_msn=8&_HLS_part=2": {body: inParts("", 0, 7, 3), after: 4 * time.Second}}, watch: 14 * time.Second,
			want: "1_0 1_1 1_2 1_3 2_0 2_1 2_2 2_3 3_0 3_1 3_2 3_3 4_0 4_1 4_2 4_3 5_0 5_1 5_2 5_3 6_0 6_1 6_2 6_3 7 8_0 8_1 8_2"},
	} {
		synctest.Test(t, func(t *testing.T) {
			var loaded []string
			start, _ := server(answering(func(r *http.Request) (*http.Response, error) {
				silo := site{"/live/grant/master.m3u8": {body: pictureOnly, after: time.Second}}
				for query, list := range c.lists {
					// The next one is never there before the player took the one before.
					list.after = max(list.after, time.Millisecond)
					silo["/live/grant/video.m3u8"+query] = list
				}
				if name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/live/grant/"), ".ts"); ok {
					// Only the first begins with a keyframe, which the others don't need.
					silo[r.URL.Path] = answered{body: packets}
					if len(loaded) > 0 {
						silo[r.URL.Path] = answered{body: laterPackets}
					}
					loaded = append(loaded, name)
				}
				return silo.RoundTrip(r)
			})).Watch(t.Context(), "1", Takes{Parts: !c.whole}, c.watch, nil)
			if got := strings.Join(loaded, " "); got != c.want || start.Error != "" {
				t.Errorf("%s: loaded %s, error %q; want %s", name, got, start.Error, c.want)
			}
		})
	}
}

func TestRunEndsWhenASessionMayGoOn(t *testing.T) {
	const h264, refused = "/api/v2/tv/channels/h264-1080p30-aac/session", "the server did not end a session: status 503"
	down := answered{status: http.StatusServiceUnavailable}
	for _, c := range []struct {
		zap bool
		// bad is how each start of the H.264 channel fails, when it does.
		bad site
		// cut is a run that is stopped while its first start plays.
		cut bool
		// end is what the server answers so often, instead of ending a session.
		end           answered
		fails, starts int
		want          string
	}{
		{end: down, fails: 2, starts: 6, want: "<nil>"},
		{end: down, fails: 100, starts: 1, want: refused},
		{end: answered{after: time.Hour}, fails: 100, starts: 1, want: "the server did not end a session: context deadline exceeded"},
		// Something on the way that asks to sign in ends nothing.
		{end: answered{status: http.StatusOK, body: "<html>"}, fails: 100, starts: 1, want: "the server did not end a session: status 200"},
		{end: answered{status: http.StatusFound, to: "http://silo/login"}, fails: 100, starts: 1, want: "the server did not end a session: redirected"},
		// The last session of a player that zaps is only ended after its starts.
		{zap: true, end: down, fails: 100, starts: 6, want: refused},
		// A start that failed leaves its own session, and the one it came from.
		{bad: site{h264: {body: `{"id":"1","state":"ended"}`}}, end: down, fails: 100, starts: 1, want: refused},
		{zap: true, bad: site{h264: {status: http.StatusConflict, body: limitReached}}, end: down, fails: 100, starts: 1, want: refused},
		{cut: true, end: down, fails: 2, want: "context canceled"},
		{cut: true, end: down, fails: 100, want: "context canceled\n" + refused},
	} {
		synctest.Test(t, func(t *testing.T) {
			plan := zapPlan(0)
			plan.Zap = c.zap
			ctx, cut := context.WithCancel(t.Context())
			defer cut()
			silo, fails, starts, open := playing(answered{body: packets, after: 100 * time.Millisecond}), c.fails, 0, false
			maps.Copy(silo, c.bad)
			err := Run(ctx, server(answering(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodPost:
					open = true
				case r.Method == http.MethodDelete && fails > 0:
					fails--
					return site{r.URL.Path: c.end}.RoundTrip(r)
				case r.Method == http.MethodDelete:
					open = r.Context().Err() != nil
				case c.cut && r.URL.Path == "/live/grant/2.ts":
					cut()
				}
				return silo.RoundTrip(r)
			})), NewOrigin("http://bench", nil, nil), plan, func(Start) error {
				starts++
				return nil
			})
			if starts != c.starts || open != (c.fails == 100) || fmt.Sprint(err) != c.want {
				t.Errorf("%+v: %d starts, error %v, a session left open %v", c, starts, err, open)
			}
		})
	}
}

// A server makes the session of a start whether its answer arrives or not.
func TestStartWithoutAnAnswerLeavesNoSession(t *testing.T) {
	const unknown = "the server did not respond to a start request and may have opened a session: "
	lost, refusal := answered{err: io.ErrUnexpectedEOF}, answered{status: http.StatusServiceUnavailable, body: limitReached}
	for _, c := range []struct {
		// answers are what a start's requests get, instead of its session: the first
		// one's, or with zap the third's.
		answers []answered
		zap     bool
		// dark is whether that one's player can't reach the server afterwards.
		dark bool
		// cut is when the run is stopped.
		cut time.Duration
		// ready is when that start has its session, in ms.
		ready        float64
		starts, open int
		want         string
	}{
		{answers: []answered{lost, lost, {status: http.StatusBadGateway}}, ready: 7000, starts: 6, want: "<nil>"},
		{answers: []answered{{after: time.Hour}, {after: time.Hour}}, ready: 48000, starts: 6, want: "<nil>"},
		{answers: []answered{{status: http.StatusServiceUnavailable, wait: "5"}, {status: http.StatusServiceUnavailable, wait: "1"}}, ready: 7000, starts: 6, want: "<nil>"},
		{answers: []answered{lost}, zap: true, ready: 1000, starts: 6, want: "<nil>"},
		// What another session is answered for is not known to be over either.
		{answers: []answered{{body: `{"id":"9","state":"ready","master_url":"/live/grant/master.m3u8","channel_id":"9"}`}}, ready: 1000, starts: 6, want: "<nil>"},
		{answers: []answered{{body: `{"id":"9"}`}, {body: `{"id":"9","state":"ready"}`}, {body: `{"state":"starting"}`}}, ready: 7000, starts: 6, want: "<nil>"},
		// The server keeps the session a player came from until it fetches something.
		{dark: true, zap: true, starts: 6, want: "<nil>"},
		// What a repeat is answered can be of the repeat alone.
		{answers: []answered{lost, refusal, {body: "{}"}}, ready: 7000, starts: 6, want: "<nil>"},
		{answers: []answered{lost, refusal, refusal, refusal}, starts: 1, open: 1, want: unknown + "status 503 tv_stream_limit_reached source"},
		{answers: []answered{lost, lost, lost, lost}, starts: 1, open: 1, want: unknown + "unexpected EOF"},
		// It is stopped while the answer is on its way, which says what to end.
		{answers: []answered{{body: fmt.Sprintf(ready, "1"), after: 5 * time.Second}}, cut: time.Second, want: "context canceled"},
		{answers: []answered{{after: time.Hour}}, cut: time.Second, open: 1, want: "context canceled\n" + unknown + "context canceled"},
	} {
		synctest.Test(t, func(t *testing.T) {
			began := time.Now()
			ctx, cut := context.WithCancel(t.Context())
			defer cut()
			if c.cut > 0 {
				time.AfterFunc(c.cut, cut)
			}
			silo := playing(answered{body: packets, after: 100 * time.Millisecond})
			ids, open, attempts, requests := map[string]string{}, map[string]bool{}, map[string]bool{}, 0
			var starts []Start
			var left string
			// which session it is, and hit which of starts.
			plan, which, hit := zapPlan(0), 0, 0
			if plan.Zap = c.zap; c.zap {
				which = 2
			}
			err := Run(ctx, server(answering(func(r *http.Request) (*http.Response, error) {
				id := strings.TrimPrefix(r.URL.Path, "/api/v2/tv/sessions/")
				switch r.Method {
				case http.MethodPost:
					// A start of the same attempt is asked the same way.
					raw, _ := io.ReadAll(r.Body)
					asked := string(raw)
					if ids[asked] == "" {
						ids[asked] = strconv.Itoa(len(ids) + 1)
						open[ids[asked]] = true
						var start struct {
							Attempt  string `json:"attempt_id"`
							Replaces string `json:"replace_session_id"`
						}
						if err := json.Unmarshal(raw, &start); err != nil || attempts[start.Attempt] {
							t.Errorf("attempt %q of another start, %v", start.Attempt, err)
						}
						attempts[start.Attempt] = true
						if left = start.Replaces; len(ids) == which+1 {
							if hit = len(starts); (left != "") != c.zap {
								t.Errorf("%+v: it replaces %q", c, left)
							}
						}
					}
					answer := answered{body: fmt.Sprintf(ready, ids[asked])}
					if len(ids) == which+1 && requests < len(c.answers) {
						answer = c.answers[requests]
						requests++
					}
					return site{r.URL.Path: answer}.RoundTrip(r)
				case http.MethodDelete:
					delete(open, id)
				case http.MethodGet:
					if strings.HasPrefix(r.URL.Path, "/live/") {
						if c.dark && len(ids) == which+1 {
							return nil, io.ErrUnexpectedEOF
						}
						delete(open, left)
					}
				}
				return silo.RoundTrip(r)
			})), NewOrigin("http://bench", nil, nil), plan, func(start Start) error {
				starts = append(starts, start)
				return nil
			})
			if len(starts) != c.starts || len(open) != c.open || fmt.Sprint(err) != c.want {
				t.Errorf("%+v: %d starts, sessions left open %v, error %v", c, len(starts), open, err)
			}
			if c.ready > 0 && starts[hit].Ready != c.ready {
				t.Errorf("%+v: ready after %v ms", c, starts[hit].Ready)
			}
			if took := time.Since(began); c.cut > 0 && took > c.cut+repeatIn {
				t.Errorf("%+v: stopped after %v", c, took)
			}
		})
	}
}

// How long a start is watched says nothing of whether it worked.
func TestWatchDoesNotDecideWhetherAStartWorked(t *testing.T) {
	for _, c := range []struct {
		// answer is when the start is answered, and ready when the session is.
		answer, ready time.Duration
		slow          []string
		picture       float64
		failure       string
	}{
		{answer: 29500 * time.Millisecond, slow: []string{"1.ts"}, picture: 46500},
		{answer: 30 * time.Second, ready: 74 * time.Second, picture: 74000},
		{slow: []string{"master.m3u8", "video.m3u8", "1.ts"}, failure: "no picture 45s after the session was ready"},
	} {
		for _, watch := range []time.Duration{time.Second, MaxWatch} {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				silo := playing(answered{body: packets})
				for _, name := range c.slow {
					slow := silo["/live/grant/"+name]
					slow.after, slow.rest = 9*time.Second, 8*time.Second
					silo["/live/grant/"+name] = slow
				}
				start, _ := server(answering(func(r *http.Request) (*http.Response, error) {
					if session := strings.HasPrefix(r.URL.Path, "/api/"); session && time.Since(began) < c.ready {
						starting := answered{body: `{"id":"1","state":"starting"}`}
						if r.Method == http.MethodPost {
							starting.after = c.answer
						}
						return site{r.URL.RequestURI(): starting}.RoundTrip(r)
					} else if session && r.Method == http.MethodPost {
						return site{r.URL.RequestURI(): {body: fmt.Sprintf(ready, 1), after: c.answer}}.RoundTrip(r)
					}
					return silo.RoundTrip(r)
				})).Watch(t.Context(), "1", Takes{}, watch, nil)
				ends := seconds(c.picture/1000) + watch
				if c.picture == 0 {
					ends = pictureIn
				}
				if took := time.Since(began); start.Picture != c.picture || start.Error != c.failure || took != ends {
					t.Errorf("%+v, watched for %v: picture after %v ms, error %q, ended after %v; want it after %v", c, watch, start.Picture, start.Error, took, ends)
				}
			})
		}
	}
}

func TestInitFileIsLoadedBeforeAPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		part := answered{body: packets, after: 400 * time.Millisecond}
		start := site{
			"/live/grant/master.m3u8": {body: pictureOnly},
			"/live/grant/video.m3u8":  {body: inParts("#EXT-X-MAP:URI=\"init.mp4\"\n", 0, 1, 1)},
			"/live/grant/init.mp4":    {body: initFile, after: 300 * time.Millisecond},
			"/live/grant/1_0.ts":      part, "/live/grant/1_1.ts": part, "/live/grant/1_2.ts": part, "/live/grant/1_3.ts": part, "/live/grant/2_0.ts": part,
		}.watch(t, Takes{Parts: true}, time.Second)
		if start.Picture != 700 || start.Error != "" {
			t.Errorf("picture after %v ms, error %q; want it 400 ms after the init file, after 700", start.Picture, start.Error)
		}
	})
}

// The server gives a stream up while its first segment is still on the way.
func TestStreamGivenUpBeforeThePictureIsLeft(t *testing.T) {
	const list = "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES\n" + twoSegments
	for _, c := range []struct {
		master  answered
		picture float64
		failure string
	}{
		{master: answered{body: pictureOnly}, picture: 300},
		{master: answered{status: http.StatusGone, body: "tv_session_ended"}, failure: "master: session ended"},
	} {
		synctest.Test(t, func(t *testing.T) {
			silo := playing(answered{body: packets, after: 1200 * time.Millisecond})
			silo["/live/grant/video.m3u8"] = answered{body: list}
			silo["/live/grant/video.m3u8?_HLS_msn=3"] = answered{status: http.StatusGone, after: 200 * time.Millisecond}
			masters := 0
			start, _ := server(told{silo, func(path string) {
				if path != "/live/grant/master.m3u8" {
					return
				}
				if masters++; masters == 2 {
					silo[path], silo["/live/grant/1.ts"] = c.master, answered{body: packets, after: 100 * time.Millisecond}
					silo["/live/grant/video.m3u8?_HLS_msn=3"] = answered{after: time.Hour}
				}
			}}).Watch(t.Context(), "1", Takes{}, time.Second, nil)
			if start.Picture != c.picture || start.Error != c.failure || start.Restarts != 1 {
				t.Errorf("picture after %v ms, error %q, %d streams given up; want %v, %q and one", start.Picture, start.Error, start.Restarts, c.picture, c.failure)
			}
		})
	}
}

func TestPlaylistIsAskedForAsOftenAsHlsDoes(t *testing.T) {
	const list = "#EXT-X-TARGETDURATION:6\n#EXTINF:6,\n1.ts\n#EXTINF:2,\n2.ts\n"
	synctest.Test(t, func(t *testing.T) {
		silo, began := playing(answered{body: packets}), time.Now()
		silo["/live/grant/video.m3u8"] = answered{body: list}
		var asked []time.Duration
		_, _ = server(told{silo, func(path string) {
			if path != "/live/grant/video.m3u8" {
				return
			}
			if asked = append(asked, time.Since(began)); len(asked) == 4 {
				silo[path] = answered{body: list + "#EXTINF:6,\n1.ts\n"}
			}
		}}).Watch(t.Context(), "1", Takes{}, 15*time.Second, nil)
		// After the last segment's length, then half the target twice, then the target.
		if want := []time.Duration{0, 2 * time.Second, 5 * time.Second, 8 * time.Second, 14 * time.Second}; !slices.Equal(asked, want) {
			t.Errorf("asked after %v; want %v", asked, want)
		}
	})
}

// The last segment is a short one. The picture is at the start until it is loaded, so the
// end of nine seconds is not near. Then the next one listed is.
func TestShortSegmentIsWaitedForNearLiveOnly(t *testing.T) {
	const second, short = time.Second, "#EXTINF:1,\n2.ts\n"
	for before, want := range map[int][]time.Duration{3: {0, second}, 4: {0, 2 * second, 3 * second}} {
		synctest.Test(t, func(t *testing.T) {
			list := "#EXT-X-TARGETDURATION:2\n" + strings.Repeat("#EXTINF:2,\n1.ts\n", before) + short
			silo, began := playing(answered{body: packets, after: 100 * time.Millisecond}), time.Now()
			var asked []time.Duration
			_, _ = server(told{silo, func(path string) {
				if path == "/live/grant/video.m3u8" {
					asked = append(asked, time.Since(began))
					silo[path] = answered{body: list}
					list += short
				}
			}}).Watch(t.Context(), "1", Takes{}, 5*second, nil)
			if len(asked) < len(want) || !slices.Equal(asked[:len(want)], want) {
				t.Errorf("%d s listed: asked after %v; want %v", 2*before+1, asked, want)
			}
		})
	}
}

func TestSoundOfItsOwnNeedsSound(t *testing.T) {
	const list = "#EXT-X-MAP:URI=\"init.mp4\"\n" + twoSegments
	for of, plays := range map[string]bool{"soun": true, "vide": false} {
		synctest.Test(t, func(t *testing.T) {
			media := answered{body: fragment}
			start := site{
				"/live/grant/master.m3u8": {body: `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="sound",URI="sound/list.m3u8"` + "\n" + pictureOnly},
				"/live/grant/video.m3u8":  {body: list}, "/live/grant/init.mp4": {body: initFile}, "/live/grant/1.ts": media, "/live/grant/2.ts": media,
				"/live/grant/sound/list.m3u8": {body: list}, "/live/grant/sound/init.mp4": {body: boxed("moov", handler(of))}, "/live/grant/sound/1.ts": media, "/live/grant/sound/2.ts": media,
			}.watch(t, Takes{}, time.Second)
			if (start.Error == "") != plays {
				t.Errorf("a track of %q for the sound: error %q", of, start.Error)
			}
		})
	}
}

// A page that something on the way answers with has not ended the login.
func TestLoginIsOverOnlyWhenSiloSaysSo(t *testing.T) {
	for status, over := range map[int]bool{http.StatusNoContent: true, http.StatusOK: false, http.StatusServiceUnavailable: false} {
		if err := server(site{"/api/v2/auth/logout": {status: status}}).SignOut(); (err == nil) != over {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

// The run can fail or be stopped before it has its first answer.
func TestSignInThatFailsIsSignedOut(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		ctx, stop := context.WithCancel(t.Context())
		out := ""
		silo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				if stopped {
					stop()
					select {
					case <-r.Context().Done(): // nobody waits for the answer
					case <-time.After(50 * time.Millisecond):
					}
				}
				_, _ = io.WriteString(w, `{"access_token":"bearer of it"}`)
			case "/api/v2/auth/logout":
				out = r.Method + " " + r.Header.Get("Authorization")
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusForbidden)
			}
		}))
		if _, err := SignIn(ctx, silo.URL, "admin", "secret"); err == nil || out != "POST Bearer bearer of it" {
			t.Errorf("stopped %t: error %v, signed out with %q", stopped, err, out)
		}
		stop()
		silo.Close()
	}
}

func TestLoginNobodyCanEndIsReported(t *testing.T) {
	for status, open := range map[int]bool{http.StatusUnauthorized: false, http.StatusBadGateway: true} {
		silo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		if _, err := SignIn(t.Context(), silo.URL, "admin", "secret"); err == nil || errors.Is(err, errMaybeIn) != open {
			t.Errorf("status %d: %v", status, err)
		}
		silo.Close()
	}
}

func TestInitFileOfSoundIsNoPicture(t *testing.T) {
	for init, shows := range map[string]bool{initFile: true, boxed("moov", handler("soun")): false, boxed("moov", ""): false, packets: false} {
		synctest.Test(t, func(t *testing.T) {
			silo := playing(answered{body: fragment})
			silo["/live/grant/video.m3u8"], silo["/live/grant/init.mp4"] = answered{body: "#EXT-X-MAP:URI=\"init.mp4\"\n" + twoSegments}, answered{body: init, after: time.Second}
			if start := silo.watch(t, Takes{}, time.Second); (start.Picture != 0) != shows || (start.Error == "") != shows {
				t.Errorf("%.40q: picture after %v ms, error %q", init, start.Picture, start.Error)
			}
		})
	}
}

// A stream that is gone is left at once, whatever else of it is still on its way.
func TestGoneStreamIsNotWaitedFor(t *testing.T) {
	const list = "#EXT-X-MAP:URI=\"init.mp4\"\n" + twoSegments
	for _, other := range []answered{{}, {after: 1200 * time.Millisecond}, {status: http.StatusServiceUnavailable}} {
		for first, second := range map[string]string{"/live/grant/init.mp4": "/live/grant/1.ts", "/live/grant/1.ts": "/live/grant/init.mp4"} {
			synctest.Test(t, func(t *testing.T) {
				silo := playing(answered{body: fragment, after: 100 * time.Millisecond})
				silo["/live/grant/init.mp4"], silo["/live/grant/video.m3u8"] = answered{body: initFile}, answered{body: list}
				other.body = silo[second].body
				old := site{"/live/grant/video.m3u8": {body: strings.ReplaceAll(list, "#EXTINF:2", "#EXTINF:4")}, first: {status: http.StatusGone, after: 10 * time.Millisecond}, second: other}
				var masters atomic.Int32
				start, _ := server(answering(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/live/grant/master.m3u8" {
						masters.Add(1)
					} else if _, had := old[r.URL.Path]; had && masters.Load() == 1 {
						return old.RoundTrip(r)
					}
					return silo.RoundTrip(r)
				})).Watch(t.Context(), "1", Takes{}, time.Second, nil)
				if start.Picture != 110 || start.Restarts != 1 || start.First != 2 || start.Error != "" {
					t.Errorf("%s gone, %+v beside it: picture after %v ms of a segment of %v s, %d streams given up, error %q; want 110, 2 and one", first, other, start.Picture, start.First, start.Restarts, start.Error)
				}
			})
		}
	}
}

func TestInitFileIsLoadedBesideTheFirstSegment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		media := answered{body: packets, after: time.Second}
		inits := 0
		start, _ := server(told{site{
			"/api/v2/tv/channels/1/session": {body: `{"id":"1","state":"ready","master_url":"/live/grant/master.m3u8"}`},
			"/api/v2/tv/sessions/1":         {body: `{"id":"1","playback":{"video":{"codec":"hevc"}}}`}, // known only later
			"/live/grant/master.m3u8":       {body: pictureOnly},
			"/live/grant/video.m3u8":        {body: "#EXT-X-MAP:URI=\"init.mp4\"\n" + twoSegments},
			"/live/grant/init.mp4":          {body: initFile, after: 2 * time.Second}, "/live/grant/1.ts": media, "/live/grant/2.ts": media,
		}, func(path string) {
			if strings.HasSuffix(path, "/init.mp4") {
				inits++
			}
		}}).Watch(t.Context(), "1", Takes{HEVC: true}, 2*time.Second, nil)
		if inits != 1 || start.Picture != 2000 {
			t.Errorf("asked for the init file %d times, picture after %v ms; want it once, and the picture when both are there, after 2000", inits, start.Picture)
		}
		if start.Output != "hevc" {
			t.Errorf("output %q, want what the server says it gives, hevc", start.Output)
		}
	})
}

func TestHeldRefreshIsNotTakenForTheLineup(t *testing.T) {
	format, _ := FormatOf("h264-1080p30-aac")
	ch := Channel{Format: format, Delivery: Live}
	silo := server(site{
		"/api/v2/admin/tv/sources":           {body: `{"items":[],"id":"1"}`},
		"/api/v2/admin/tv/sources/lookup":    {body: `{}`},
		"/api/v2/admin/tv/sources/1/refresh": {body: `{"id":"2","terminal":true,"held":{"code":"shrank"}}`},
		"/api/v2/admin/tv/channels?kind=live&available=true&listed=true&limit=200&source_id=1": {body: `{"items":[{"id":"3","name":"` + ch.Name() + `"}]}`},
	})
	lineup, err := silo.AddSource(t.Context(), Source{Name: "bench tuner 1", Kind: "tuner", Address: "http://bench/tuner"}, []Channel{ch})
	if err == nil || !strings.Contains(err.Error(), "remove the bench sources") {
		t.Errorf("lineup %v, error %v; want an error that says what to do", lineup, err)
	}
}

// zapPlan has one player go between two channels, whose ids are their formats.
func zapPlan(cold time.Duration) Plan {
	group := Group{Label: "bench zap playlist", Lineups: []map[string]string{{}}}
	for _, name := range []string{"h264-1080p30-aac", "hevc-1080p50-aac"} {
		format, _ := FormatOf(name)
		ch := Channel{Format: format, Delivery: Live}
		group.Channels, group.Lineups[0][ch.Name()] = append(group.Channels, ch), name
	}
	return Plan{Groups: []Group{group}, Rounds: 2, Watch: 2 * time.Second, Convert: true, Cold: cold, Zap: true}
}

func TestStartAfterAFailedOneIsNoZap(t *testing.T) {
	const h264, hevc = "/api/v2/tv/channels/h264-1080p30-aac/session", "/api/v2/tv/channels/hevc-1080p50-aac/session"
	const ready = `{"id":"bad","state":"ready","master_url":"/live/bad/master.m3u8","playback":{"video":{"codec":"h264"}}}`
	const lost = `{"id":"lost","state":"ready","master_url":"/live/grant/master.m3u8","playback":{"video":{"codec":"h264"}}}`
	const over = `{"id":"lost","state":"ended","end_reason":"upstream_lost"}`
	media := answered{body: packets, after: 100 * time.Millisecond}
	limit, noMaster := answered{status: http.StatusConflict, body: limitReached}, answered{status: http.StatusNotFound}
	for _, c := range []struct {
		// bad is how the H.264 channel fails, each time or once. The other always
		// comes from it.
		bad  site
		once bool
		// failed is how many starts have an error, each with want in it.
		failed int
		want   string
	}{
		{bad: site{h264: limit}, failed: 6, want: "status 409 tv_stream_limit_reached source"},
		{bad: site{h264: {body: ready}, "/live/bad/master.m3u8": noMaster}, failed: 6, want: "master: status 404"},
		{bad: site{h264: {body: ready}, "/live/bad/master.m3u8": {body: pictureOnly}, "/live/bad/video.m3u8": {body: twoSegments},
			"/live/bad/1.ts": media, "/live/bad/2.ts": {status: http.StatusGone, body: "tv_session_ended"}}, failed: 6, want: "session ended"},
		// Only it and the start after it: the one after that comes from a channel again.
		{bad: site{h264: {body: ready}, "/live/bad/master.m3u8": noMaster}, once: true, failed: 2, want: "master: status 404"},
		// Its session ends in the wait for the next channel.
		{bad: site{h264: {body: lost}, "/api/v2/tv/sessions/lost": {body: over}}, failed: 4, want: "did not zap, previous session ended: upstream_lost"},
		// Or whether it did is never answered.
		{bad: site{h264: {body: lost}, "/api/v2/tv/sessions/lost": {after: time.Hour}}, failed: 4, want: "did not zap, previous session unknown: context deadline exceeded"},
		// The other fails too, and its own reason goes before that.
		{bad: site{h264: limit, hevc: {status: http.StatusServiceUnavailable, body: limitReached}}, failed: 6, want: "; did not zap, previous start failed: status "},
	} {
		synctest.Test(t, func(t *testing.T) {
			silo := playing(media)
			maps.Copy(silo, c.bad)
			tries, open := 0, 0
			starts, failed := 0, 0
			if err := Run(t.Context(), server(told{silo, func(path string) {
				switch path {
				case h264:
					if tries++; c.once && tries == 2 {
						delete(silo, h264)
					}
					if silo[h264].body == ready {
						open++
					}
				case "/api/v2/tv/sessions/bad":
					open--
				}
			}}), NewOrigin("http://bench", nil, nil), zapPlan(0), func(s Start) error {
				if starts++; s.Error == "" {
					return nil
				}
				if failed++; !strings.Contains(s.Error, c.want) || s.Format == "hevc-1080p50-aac" && s.Picture != 0 {
					t.Errorf("%s: picture after %v ms, error %q; want it failed for %q", s.Channel, s.Picture, s.Error, c.want)
				}
				return nil
			}); err != nil || starts != 6 || failed != c.failed || open != 0 {
				t.Errorf("%s: %d starts, %d with an error, %d failed sessions left open, error %v; want 6, %d and 0", c.want, starts, failed, open, err, c.failed)
			}
		})
	}
}

func TestSeatIsLeftWhenItsSessionEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silo, seat := playing(answered{body: packets, after: time.Second}), Seat{}
		silo["/api/v2/tv/channels/1/session"] = answered{body: `{"id":"1","state":"ready","master_url":"/live/grant/master.m3u8"}`}
		silo["/api/v2/tv/sessions/1"] = answered{body: `{"id":"1","state":"ended","end_reason":"upstream_lost"}`}
		start, err := server(silo).Watch(t.Context(), "1", Takes{}, time.Second, &seat)
		if seat.session != "" || start.Error != "session ended: upstream_lost" || err != nil {
			t.Errorf("still on session %q, error %q, %v; want none, and why it ended", seat.session, start.Error, err)
		}
	})
}

// A server closes a channel that nobody watches before it opens another of its source,
// and then waits for a moment: that is no part of a cold start.
func TestSourceRestsUntilItIsCold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const cold = 13 * time.Second
		group := Group{Label: "bench playlist", Lineups: []map[string]string{{}, {}, {}}}
		for _, format := range Formats[:5] {
			ch := Channel{Format: format, Delivery: Live}
			group.Channels = append(group.Channels, ch)
			for n := range group.Lineups {
				group.Lineups[n][ch.Name()] = fmt.Sprintf("%d-%s", n, format.Name)
			}
		}
		// starts is how often each source and each channel was started, by its name, and
		// until is when it was last in use.
		var used sync.Mutex
		starts, until := map[string]int{}, map[string]time.Time{}
		err := Run(t.Context(), server(answering(func(r *http.Request) (*http.Response, error) {
			used.Lock()
			defer used.Unlock()
			id := strings.TrimPrefix(r.URL.Path, "/api/v2/tv/")
			if id, ok := strings.CutSuffix(strings.TrimPrefix(id, "channels/"), "/session"); ok {
				source, channel, _ := strings.Cut(id, "-")
				for _, name := range []string{source, channel} {
					if last, before := until[name]; before && time.Since(last) < cold {
						t.Errorf("%s started %v after it was used, want %v", name, time.Since(last), cold)
					}
					starts[name], until[name] = starts[name]+1, time.Now().Add(time.Hour)
				}
				return site{r.URL.Path: {body: fmt.Sprintf(ready, id)}}.RoundTrip(r)
			}
			if id, ok := strings.CutPrefix(id, "sessions/"); ok && r.Method == http.MethodDelete {
				source, channel, _ := strings.Cut(id, "-")
				until[source], until[channel] = time.Now(), time.Now()
			}
			return playing(answered{body: packets}).RoundTrip(r)
		})), NewOrigin("http://bench", nil, nil), Plan{Groups: []Group{group}, Rounds: 2, Watch: 8 * time.Second, Lanes: 2, Cold: cold}, func(s Start) error {
			if s.Error != "" {
				t.Error(s.Error)
			}
			return nil
		})
		want := map[string]int{"0": 4, "1": 3, "2": 3}
		for _, ch := range group.Channels {
			want[ch.Format.Name] = 2
		}
		if err != nil || !maps.Equal(starts, want) {
			t.Errorf("error %v, starts %v; want %v", err, starts, want)
		}
	})
}

func TestEachTunerIsADeviceOfItsOwn(t *testing.T) {
	format, _ := FormatOf("h264-1080p30-aac")
	origin := NewOrigin("http://bench", []Channel{{Format: format, Delivery: Live}}, nil)
	ask := func(address string, into any) {
		t.Helper()
		answer := httptest.NewRecorder()
		origin.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, address, nil))
		if err := json.Unmarshal(answer.Body.Bytes(), into); err != nil {
			t.Errorf("%s: status %d, %v", address, answer.Code, err)
		}
	}
	ids := map[string]bool{}
	for path, tuners := range map[string]int{TunerPath: 8, TunerPath + "/1": 8, TunerPath + "/12": 8, OneTunerPath: 1} {
		var device struct {
			DeviceID, LineupURL string
			TunerCount          int
		}
		var lineup []struct{ URL string }
		ask("http://bench"+path+"/discover.json", &device)
		ask(device.LineupURL, &lineup)
		if ids[device.DeviceID] || device.TunerCount != tuners || len(lineup) != 1 || lineup[0].URL != "http://bench"+path+"/auto/v1.1" {
			t.Errorf("%s: %+v, lineup %+v", path, device, lineup)
		}
		ids[device.DeviceID] = true
	}
}

func TestZapsComeFromAnotherChannelToAColdOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const cold = 13 * time.Second
		media := answered{body: packets, after: 100 * time.Millisecond}
		var channels []string
		var at []time.Time
		site, player := playing(media), ""
		silo := answering(func(r *http.Request) (*http.Response, error) {
			if channel, ok := strings.CutSuffix(r.URL.Path, "/session"); ok {
				var asked struct {
					Player   string `json:"player_instance_id"`
					Replaces string `json:"replace_session_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&asked); err != nil {
					t.Error(err)
				}
				// It comes from the session that the start before was given.
				had := ""
				if len(at) == 0 {
					player = asked.Player
				} else {
					had = strconv.Itoa(len(at))
				}
				if asked.Player != player || player == "" || asked.Replaces != had {
					t.Errorf("start %d: player %q replaces session %q; want %q and %q", len(at), asked.Player, asked.Replaces, player, had)
				}
				channels, at = append(channels, channel), append(at, time.Now())
				site[r.URL.Path] = answered{body: fmt.Sprintf(ready, len(at))}
			}
			return site.RoundTrip(r)
		})
		var measured []int
		if err := Run(t.Context(), server(silo), NewOrigin("http://bench", nil, nil), zapPlan(cold), func(s Start) error {
			if measured = append(measured, len(at)-1); s.Error != "" {
				t.Errorf("%s failed: %s", s.Channel, s.Error)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(measured) != 6 {
			t.Errorf("%d starts measured, want 6", len(measured))
		}
		for _, i := range measured {
			// The channel was left when the one after its last start began.
			last := i - 1
			for last >= 0 && channels[last] != channels[i] {
				last--
			}
			if i == 0 || last == i-1 || last >= 0 && at[i].Sub(at[last+1]) < cold {
				t.Errorf("start %d of %q at %v, want it from another channel, and %v after its own was left", i, channels, at, cold)
			}
		}
	})
}

func TestOnlyMediaWithAKeyframeIsAPicture(t *testing.T) {
	const count = "\x00\x00\x00\x02"
	empty := boxed("moof", boxed("traf", boxed("tfhd", "\x00\x02\x00\x20"+"\x00\x00\x00\x01"+keyed)+boxed("trun", "\x00\x00\x00\x00"+count)))
	for body, shows := range map[string]bool{
		"": false, "<html>sign in</html>": false, strings.Repeat("G", 188*3): false,
		tablePacket + tablePacket + tablePacket: false, soundPackets: false, picturePES + soundPES: false, (tablePacket + picturePES)[:300]: false,
		initFile: false, empty: false, empty + boxed("mdat", ""): false, (empty + boxed("mdat", "xy"))[:26]: false, boxed("moof", "") + boxed("mdat", "x"): false,
		packets: true, fragment: true,
		// The sound can be decoded by itself, but the picture after it can't.
		laterPackets: false, tablePacket + soundPES + "\x47\x41\x00\x10\x00\x00\x01\xE0" + strings.Repeat("\xFF", 180): false,
		// The first sample's own flags, each sample's own, or what all have.
		fragmentOf(dependent, "\x00\x00\x02\x05", count+moofSize+keyed+"SIZESIZE"): true, fragmentOf(keyed, "\x00\x00\x02\x05", count+moofSize+dependent+"SIZESIZE"): false,
		fragmentOf(dependent, "\x00\x00\x0F\x01", count+moofSize+"TIMESIZE"+keyed+"LATE"): true, fragmentOf(keyed, "\x00\x00\x0F\x01", count+moofSize+"TIMESIZE"+dependent+"LATE"): false,
		fragmentOf(keyed, "\x00\x00\x02\x01", count+moofSize+"SIZESIZE"): true, fragmentOf(dependent, "\x00\x00\x02\x01", count+moofSize+"SIZESIZE"): false,
		// Its data's place, instead of how long and how large each sample is.
		strings.Replace(fragmentOf(keyed, "\x00\x00\x02\x01", count+moofSize+"SIZESIZE"), "\x00\x02\x00\x38", "\x00\x02\x00\x21", 1): true,
		fragmentOf(keyed, "\x00\x00\x00\x04", count): false, empty + boxed("mdat", "x"): true,
	} {
		synctest.Test(t, func(t *testing.T) {
			start := playing(answered{body: body, after: time.Second}).watch(t, Takes{}, time.Second)
			if (start.Picture != 0) != shows || (start.Error == "") != shows {
				t.Errorf("%.20q: picture after %v ms, error %q", body, start.Picture, start.Error)
			}
		})
	}
}

func TestFirstSegmentIsTheOneLoadedFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silo := playing(answered{body: packets})
		silo["/live/grant/video.m3u8"] = answered{body: "#EXT-X-START:TIME-OFFSET=-5\n#EXT-X-TARGETDURATION:4\n#EXTINF:2,\n2.ts\n#EXTINF:4,\n1.ts\n#EXTINF:1,\n2.ts\n"}
		if start := silo.watch(t, Takes{}, time.Second); start.First != 4 || start.Error != "" {
			t.Errorf("the first segment lasts %v s, error %q", start.First, start.Error)
		}
	})
}

func TestSourceWithAnotherLimitIsNotTaken(t *testing.T) {
	for _, c := range []struct {
		has, wants int
		taken      bool
	}{{1, 0, true}, {1, 1, true}, {16, 1, false}, {16, 16, true}} {
		id, err := server(site{
			"/api/v2/admin/tv/sources":        {body: fmt.Sprintf(`{"items":[{"id":"1","name":"bench","kind":"playlist","stream_limit":%d}]}`, c.has)},
			"/api/v2/admin/tv/sources/lookup": {body: `{"id":"1"}`},
		}).sourceID(t.Context(), Source{Name: "bench", Kind: "playlist", Limit: c.wants})
		if (id == "1") != c.taken || (err == nil) != c.taken {
			t.Errorf("%+v: source %q, %v", c, id, err)
		}
	}
}

func TestWhereAPlayerBegins(t *testing.T) {
	// Twelve seconds in whole segments of two, from 5 on, and one more in parts.
	const list = "#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\n5.ts\n#EXTINF:2,\n6.ts\n#EXTINF:2,\n7.ts\n" +
		"#EXTINF:2,\n8.ts\n#EXTINF:2,\n9.ts\n#EXTINF:2,\n10.ts\n#EXT-X-PART:DURATION=0.5,URI=\"11_0.ts\"\n#EXT-X-PART:DURATION=0.5,URI=\"11_1.ts\"\n"
	const control = "#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=2.0,HOLD-BACK=8.0\n"
	for _, c := range []struct {
		says  string
		parts bool
		want  int64
	}{
		{"", false, 8}, // three targets from the end, which is 13 s in
		{control, false, 7},
		{control, true, 10},
		{control + "#EXT-X-START:TIME-OFFSET=-12.0\n", true, 5},
		{control + "#EXT-X-START:TIME-OFFSET=3.0\n", true, 6},
		// In the segment that is written, which hls.js takes only when the ones before
		// it are in parts too.
		{"#EXT-X-START:TIME-OFFSET=-0.5\n", true, 10},
		{"#EXT-X-START:TIME-OFFSET=-60.0\n", true, 5},
	} {
		if got := begin(parseMedia([]byte(c.says+list)), c.parts); got != c.want {
			t.Errorf("%q, parts %v: begins at %d, want %d", c.says, c.parts, got, c.want)
		}
	}
	m := parseMedia([]byte(inParts("#EXT-X-START:TIME-OFFSET=-0.5\n", 0, 3, 2)))
	if got := begin(m, true); got != 4 {
		t.Errorf("begins at %d of the segments in parts, want 4", got)
	}
	m = parseMedia([]byte(control + list))
	if part := m.pieces[len(m.pieces)-1]; part.part != 1 || part.init != "init.mp4" {
		t.Errorf("the last part is %+v, want part 1 with the init file in force", part)
	}
	at := track{address: "/video.m3u8?behind=8", next: 11, part: 2}
	if got := at.ask(m); got != "/video.m3u8?behind=8&_HLS_msn=11&_HLS_part=2" {
		t.Errorf("asks for %s", got)
	}
}
