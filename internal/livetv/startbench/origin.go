package startbench

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Delivery is how a source sends a channel once it is dialed.
type Delivery struct {
	Name string
	// Ahead is how many seconds it sends at once, from before the moment it is
	// dialed, and Wait how long it takes to answer.
	Ahead float64
	Wait  time.Duration
	// Segment makes it an HLS channel of segments this long, three listed.
	Segment float64
}

// Live is how a tuner sends: nothing from before it is dialed.
var Live = Delivery{Name: "live"}

// Deliveries are how tuners and playlist sources send.
var Deliveries = []Delivery{
	Live,
	// A proxy, a panel or a provider that keeps so many seconds.
	{Name: "ahead2", Ahead: 2},
	{Name: "ahead10", Ahead: 10},
	{Name: "slow", Wait: 2 * time.Second},
	{Name: "hls2", Segment: 2},
	{Name: "hls6", Segment: 6},
}

// DeliveryOf finds a delivery by name.
func DeliveryOf(name string) (Delivery, bool) {
	for _, d := range Deliveries {
		if d.Name == name {
			return d, true
		}
	}
	return Delivery{}, false
}

// Channel is a format sent in one way.
type Channel struct {
	Format   Format
	Delivery Delivery
}

// Name is the channel's name in a lineup.
func (c Channel) Name() string { return c.Format.Name + " " + c.Delivery.Name }

// Dial is what the origin saw of one start.
type Dial struct {
	// At is when the first request came, Sent when its first byte went, and
	// Picture when a whole keyframe had.
	At, Sent, Picture time.Time
	Dials             int
}

// The paths of the tuners the origin emulates. A server counts how many
// channels of a source it opens by the tuners the device says it has.
const (
	TunerPath    = "/tuner"
	OneTunerPath = "/tuner1"
)

// Origin is the source: a playlist, a network tuner, and one of one tuner.
type Origin struct {
	// Base is the address the server reaches it at.
	Base     string
	channels []Channel
	clips    map[string]*Clip

	mu sync.Mutex
	// phase is where between two keyframes the next dial of a channel falls.
	phase map[string]float64
	dials map[string]*Dial
	// began is when an HLS channel was first asked for since it was prepared,
	// and asked when it last was.
	began, asked map[string]time.Time
	// turns counts the dials of a channel while nobody prepares it.
	turns map[string]int
}

// NewOrigin serves channels from clips by format name.
func NewOrigin(base string, channels []Channel, clips map[string]*Clip) *Origin {
	return &Origin{Base: strings.TrimSuffix(base, "/"), channels: channels, clips: clips,
		phase: map[string]float64{}, dials: map[string]*Dial{}, began: map[string]time.Time{}, asked: map[string]time.Time{}, turns: map[string]int{}}
}

// Prepare says where the next dial of a channel falls, and forgets the last.
func (o *Origin) Prepare(ch Channel, phase float64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.phase[ch.Name()] = phase
	delete(o.turns, ch.Name()) // of who came for it before, such as a proxy's probe
	delete(o.dials, ch.Name())
	delete(o.began, ch.Name())
}

// turn moves on where a channel's dial falls, when nobody prepares it: a
// browser or a proxy that comes for it finds it somewhere else each time.
func (o *Origin) turn(ch Channel) {
	o.mu.Lock()
	defer o.mu.Unlock()
	name := ch.Name()
	if _, prepared := o.phase[name]; prepared && o.turns[name] == 0 {
		return
	}
	o.phase[name] = phases[o.turns[name]%len(phases)]
	o.turns[name]++
	delete(o.began, name)
}

// away reports an HLS channel that nobody has asked for in a while, longer than a player
// takes from one segment to the next: who comes now begins to watch.
func (o *Origin) away(ch Channel, segment float64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	last := o.asked[ch.Name()]
	o.asked[ch.Name()] = time.Now()
	return time.Since(last) > 8*time.Second+seconds(segment)
}

// Dialed is what the origin saw since the channel was prepared.
func (o *Origin) Dialed(ch Channel) Dial {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d := o.dials[ch.Name()]; d != nil {
		return *d
	}
	return Dial{}
}

// dial is what a request writes to: what is seen since the channel was prepared.
// It is asked for once, as the request comes: one from before, such as a proxy's
// probe, must not write to the next start's.
func (o *Origin) dial(ch Channel) *Dial {
	o.mu.Lock()
	defer o.mu.Unlock()
	d := o.dials[ch.Name()]
	if d == nil {
		d = &Dial{At: time.Now()}
		o.dials[ch.Name()] = d
	}
	return d
}

func (o *Origin) note(set func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	set()
}

func (o *Origin) startOf(ch Channel, clip *Clip) float64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return clip.startAt(o.phase[ch.Name()])
}

// path is where a playlist lists a channel. The server knows a channel by the
// last part, so that names both.
func (o *Origin) path(ch Channel) string {
	at := "/" + ch.Format.Name + "/" + ch.Delivery.Name + "/" + ch.Format.Name + "-" + ch.Delivery.Name
	if ch.Delivery.Segment > 0 {
		return "/hls" + at + ".m3u8"
	}
	return "/ts" + at + ".ts"
}

// Tuned are the channels a tuner has: those sent live.
func Tuned(channels []Channel) []Channel {
	return slices.DeleteFunc(slices.Clone(channels), func(ch Channel) bool { return ch.Delivery != Live })
}

func (o *Origin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/playlist.m3u":
		list := "#EXTM3U\n"
		for i, ch := range o.channels {
			list += fmt.Sprintf("#EXTINF:-1 tvg-id=\"bench.%d\" tvg-chno=\"%d\" group-title=\"Bench\",%s\n%s%s\n", i+1, i+1, ch.Name(), o.Base, o.path(ch))
		}
		_, _ = io.WriteString(w, list)
	case strings.HasPrefix(r.URL.Path, TunerPath):
		o.tuner(w, r)
	case len(parts) == 4 && (parts[0] == "ts" || parts[0] == "hls"):
		format, known := FormatOf(parts[1])
		delivery, sent := DeliveryOf(parts[2])
		if !known || !sent || o.clips[format.Name] == nil {
			http.NotFound(w, r)
			return
		}
		ch := Channel{format, delivery}
		if parts[0] == "ts" {
			o.stream(w, r, ch)
			return
		}
		o.segmented(w, r, ch, parts[3])
	default:
		http.NotFound(w, r)
	}
}

// tunerPath is the path of a tuner, with a number where there are several, and one in it.
var tunerPath = regexp.MustCompile(`^(` + OneTunerPath + `|` + TunerPath + `(?:/\d+)?)(/.+)$`)

// tuner answers as a network tuner.
func (o *Origin) tuner(w http.ResponseWriter, r *http.Request) {
	in := tunerPath.FindStringSubmatch(r.URL.Path)
	if in == nil {
		http.NotFound(w, r)
		return
	}
	count := 8
	if in[1] == OneTunerPath {
		count = 1
	}
	base, channels := o.Base+in[1], Tuned(o.channels)
	switch at := in[2]; at {
	case "/discover.json":
		// A server takes two devices of one ID for the same.
		id := crc32.ChecksumIEEE(fmt.Appendf(nil, "%s %d", base, count))
		answer(w, map[string]any{"FriendlyName": "Start bench", "ModelNumber": "BENCH", "DeviceID": fmt.Sprintf("%08X", id), "TunerCount": count,
			"BaseURL": base, "LineupURL": base + "/lineup.json"})
	case "/lineup_status.json":
		answer(w, map[string]any{"ScanInProgress": 0, "ScanPossible": 0})
	case "/lineup.json":
		list := []map[string]any{}
		for i, ch := range channels {
			number := strconv.Itoa(i+1) + ".1"
			list = append(list, map[string]any{"GuideNumber": number, "GuideName": ch.Name(), "URL": base + "/auto/v" + number})
		}
		answer(w, list)
	default:
		number, _, _ := strings.Cut(strings.TrimPrefix(at, "/auto/v"), ".")
		if i, err := strconv.Atoi(number); err == nil && i >= 1 && i <= len(channels) {
			o.stream(w, r, channels[i-1])
			return
		}
		http.NotFound(w, r)
	}
}

func answer(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body) //nolint:errchkjson // maps of strings and numbers
}

// send sends what a server has to have before the time is taken.
func send(w http.ResponseWriter, pieces ...[]byte) error {
	for _, piece := range pieces {
		if _, err := w.Write(piece); err != nil {
			return err
		}
	}
	return http.NewResponseController(w).Flush()
}

// sendEvery is how often a live stream sends what is due.
const sendEvery = 5 * time.Millisecond

// stream sends a channel as one transport stream: what the source has from
// before at once, and then each packet at its time.
func (o *Origin) stream(w http.ResponseWriter, r *http.Request, ch Channel) {
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "video/mp2t")
		return
	}
	clip := o.clips[ch.Format.Name]
	o.turn(ch)
	dial := o.dial(ch)
	o.note(func() { dial.Dials++ })
	select {
	case <-time.After(ch.Delivery.Wait):
	case <-r.Context().Done():
		return
	}
	from := o.startOf(ch, clip)
	begin := clip.offsetAt(from - ch.Delivery.Ahead)
	at := begin
	picture := clip.keys[clip.keyAt(clip.secondsAt(begin))]
	w.Header().Set("Content-Type", "video/mp2t")
	began := time.Now()
	tick := time.NewTicker(sendEvery)
	defer tick.Stop()
	for at < len(clip.data) {
		due := clip.offsetAt(from + time.Since(began).Seconds())
		// The keyframe goes by itself: a server that reads slowly holds up what
		// comes after it, and that is not the source's time.
		for _, to := range []int{min(due, picture.to), due} {
			if to <= at {
				continue
			}
			going := time.Now()
			if err := send(w, clip.data[at:to]); err != nil {
				return
			}
			now := time.Now()
			if at == begin {
				o.note(func() {
					if dial.Sent.IsZero() {
						dial.Sent = going
					}
				})
			}
			if at < picture.to && to >= picture.to {
				o.note(func() {
					if dial.Picture.IsZero() {
						dial.Picture = now
					}
				})
			}
			at = to
		}
		select {
		case <-tick.C:
		case <-r.Context().Done():
			return
		}
	}
}

// listedSegments is how many segments a live playlist holds.
const listedSegments = 3

// segmented sends a channel as HLS: its playlist as it stands now, or one of
// the segments.
func (o *Origin) segmented(w http.ResponseWriter, r *http.Request, ch Channel, name string) {
	kind := "video/mp2t"
	if strings.HasSuffix(name, ".m3u8") {
		kind = "application/vnd.apple.mpegurl"
	}
	w.Header().Set("Content-Type", kind)
	if r.Method != http.MethodGet {
		return
	}
	clip := o.clips[ch.Format.Name]
	segments := clip.segments(ch.Delivery.Segment)
	target := 1.0
	for _, s := range segments {
		target = max(target, s.seconds)
	}
	if o.away(ch, target) {
		o.turn(ch)
	}
	from := o.startOf(ch, clip)
	if !strings.HasSuffix(name, ".m3u8") {
		i, err := strconv.Atoi(strings.TrimSuffix(name, ".ts"))
		if err != nil || i < 0 || i >= len(segments) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s := segments[i]
		dial := o.dial(ch)
		going := time.Now()
		if err := send(w, clip.tables(), clip.data[s.from.from:s.from.to]); err != nil {
			return
		}
		now := time.Now()
		o.note(func() {
			if dial.Picture.IsZero() {
				dial.Sent, dial.Picture = going, now
			}
		})
		_, _ = w.Write(clip.data[s.from.to:s.until.from])
		return
	}
	dial := o.dial(ch)
	o.mu.Lock()
	dial.Dials++
	if o.began[ch.Name()].IsZero() {
		o.began[ch.Name()] = time.Now()
	}
	live := from + time.Since(o.began[ch.Name()]).Seconds()
	o.mu.Unlock()
	last := -1
	for i, s := range segments {
		if s.until.seconds <= live {
			last = i
		}
	}
	first := max(0, last-listedSegments+1)
	list := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", int(target+0.999), first)
	for i := first; i <= last; i++ {
		list += fmt.Sprintf("#EXTINF:%.3f,\n%d.ts\n", segments[i].seconds, i)
	}
	_, _ = io.WriteString(w, list)
}
