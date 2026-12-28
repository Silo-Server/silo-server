package ingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// accountProvider is a provider that allows its account one stream at a
// time, as many do, whatever the source's stream limit says. When a second
// connection comes, it either drops the oldest (newest wins) or refuses the
// newest. It counts what a viewer zapping between channels costs it.
type accountProvider struct {
	srv          *httptest.Server
	refuseNewest bool
	// allows is how many streams the account allows at once: one unless
	// set (under mu), as a tuner of two would.
	allows int
	// chunk is what a stream repeats, set before the first is opened.
	chunk []byte

	mu        sync.Mutex
	active    map[int]context.CancelFunc
	next      int
	dials     int
	overlaps  int
	drops     int
	refusals  int
	maxActive int
	// byPath counts each channel's connections.
	byPath map[string]int
}

func newAccountProvider(t *testing.T, refuseNewest bool) *accountProvider {
	t.Helper()
	p := &accountProvider{refuseNewest: refuseNewest, allows: 1, active: map[int]context.CancelFunc{}, byPath: map[string]int{}}
	p.chunk = makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720(), padding: 20})
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.dials++
		p.byPath[r.URL.Path]++
		if len(p.active) >= p.allows {
			p.overlaps++
			if p.refuseNewest {
				p.refusals++
				p.mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				return
			}
			oldest := -1
			for id := range p.active {
				if oldest < 0 || id < oldest {
					oldest = id
				}
			}
			p.active[oldest]()
			delete(p.active, oldest)
			p.drops++
		}
		ctx, kick := context.WithCancel(r.Context())
		id := p.next
		p.next++
		p.active[id] = kick
		p.maxActive = max(p.maxActive, len(p.active))
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.active, id)
			p.mu.Unlock()
		}()
		tick := time.NewTicker(40 * time.Millisecond)
		defer tick.Stop()
		for {
			if _, err := w.Write(p.chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}))
	t.Cleanup(p.srv.Close)
	allow(t, p.srv)
	return p
}

func (p *accountProvider) counts() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("dials %d, overlaps %d, drops %d, refusals %d, most at once %d", p.dials, p.overlaps, p.drops, p.refusals, p.maxActive)
}

// zapRig is a hub with the real feeder and playlist adapter over a source
// of channels the provider serves, its stream limit set higher than the
// account allows, as an administrator may.
type zapRig struct {
	hub      *hub.Hub
	feeder   *Feeder
	sourceID string
	channels []string
}

func newZapRig(t *testing.T, p *accountProvider, channels, streamLimit int, grace time.Duration) *zapRig {
	t.Helper()
	return newRigOf(t, tv.SourceKindPlaylist, p, channels, streamLimit, grace)
}

// newRigOf is newZapRig for a source of kind: its channels are read with
// the playlist adapter whatever the kind, which is all the hub's rules for
// the kind need.
func newRigOf(t *testing.T, kind tv.SourceKind, p *accountProvider, channels, streamLimit int, grace time.Duration) *zapRig {
	t.Helper()
	store := livetvfake.NewSourceStore()
	ctx := t.Context()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	source, err := store.CreateSource(ctx, kind, livetv.SourceEdit{Config: &config, StreamLimit: &streamLimit})
	if err != nil {
		t.Fatal(err)
	}
	var lineup []livetv.LineupChannel
	for i := range channels {
		lineup = append(lineup, livetv.LineupChannel{Key: strconv.Itoa(i), Name: "Channel " + strconv.Itoa(i),
			Locator: livetv.NewSecret(fmt.Sprintf("%s/live/%d.ts", p.srv.URL, i))})
	}
	if _, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, livetv.Lineup{Channels: lineup}); err != nil {
		t.Fatal(err)
	}
	listed, _ := store.ListSourceChannels(ctx, source.ID)
	adapter := NewPlaylist("")
	feeder := NewFeeder(func() livetv.SourceStore { return store }, func() livetv.Adapters { return Adapters{kind: adapter} })
	h := hub.New(hub.Config{
		Parts:    &livetv.Parts{Sources: store, Feeder: feeder, Planner: livetvfake.Planner{}, Packager: &livetvfake.Packager{}},
		Owners:   hub.NewOwners(),
		Settings: func(context.Context) (tv.Settings, error) { return tv.DefaultSettings(), nil },
		Grace:    grace,
	})
	h.SetSessionEnder(func(context.Context, []string, livetv.EndReason) {})
	t.Cleanup(func() {
		closing, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = h.Close(closing)
	})
	rig := &zapRig{hub: h, feeder: feeder, sourceID: source.ID}
	for _, c := range listed {
		rig.channels = append(rig.channels, c.ID)
	}
	return rig
}

// zap starts a session on each channel in turn, every gap, each replacing
// the last as the web player does, then holds the last channel for hold.
func (r *zapRig) zap(t *testing.T, gap, hold time.Duration) {
	t.Helper()
	previous := ""
	for i, channel := range r.channels {
		session := fmt.Sprint("session-", i)
		if _, err := r.hub.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: r.sourceID,
			ReplaceSessionID: previous, UserID: 1}); err != nil {
			t.Logf("join of channel %d: %v", i, err)
		}
		previous = session
		wait := gap
		if i == len(r.channels)-1 {
			wait = hold
		}
		time.Sleep(wait) //nolint:forbidigo // a viewer's pace between channels is what is measured
	}
}

// One viewer zapping through a source's channels, where the account allows
// one stream: the provider never sees two connections of the account at
// once, so it drops nothing and refuses nothing, and the server dials each
// channel once.
func TestZappingKeepsToTheAccount(t *testing.T) {
	if testing.Short() {
		t.Skip("runs for seconds of real time")
	}
	for _, refuseNewest := range []bool{false, true} {
		name := "newest wins"
		if refuseNewest {
			name = "newest refused"
		}
		t.Run(strings.ReplaceAll(name, " ", "-"), func(t *testing.T) {
			t.Parallel()
			p := newAccountProvider(t, refuseNewest)
			rig := newZapRig(t, p, 5, 6, 3*time.Second)
			rig.zap(t, time.Second, 6*time.Second)
			counts := p.counts()
			t.Logf("%s: %s", name, counts)
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.overlaps != 0 || p.drops != 0 || p.refusals != 0 || p.dials != len(rig.channels) {
				t.Errorf("%s: %s; want each channel dialed once and never two at once", name, counts)
			}
		})
	}
}

// A viewer who leaves a channel it watched long enough to count as held,
// then starts another channel of the source (not a switch: from the guide),
// within the left channel's grace period: the provider never sees the two,
// so it drops nothing, refuses nothing, and the left channel does not dial
// again.
func TestStartingBesideAChannelInItsGracePeriod(t *testing.T) {
	if testing.Short() {
		t.Skip("runs for seconds of real time")
	}
	for _, refuseNewest := range []bool{false, true} {
		name := "newest-wins"
		if refuseNewest {
			name = "newest-refused"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newAccountProvider(t, refuseNewest)
			rig := newZapRig(t, p, 2, 6, 12*time.Second)
			// A stream counts as held after a second here, not thirty.
			rig.feeder.stableAfter = time.Second
			if _, err := rig.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "a", ChannelID: rig.channels[0], SourceID: rig.sourceID, UserID: 1}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Second) //nolint:forbidigo // watched long enough to hold
			_ = rig.hub.Leave(t.Context(), "a")
			if _, err := rig.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "b", ChannelID: rig.channels[1], SourceID: rig.sourceID, UserID: 1}); err != nil {
				t.Logf("start of the other channel: %v", err)
			}
			time.Sleep(6 * time.Second) //nolint:forbidigo // a viewer's pace is what is measured
			counts := p.counts()
			t.Logf("%s: %s", name, counts)
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.overlaps != 0 || p.drops != 0 || p.refusals != 0 || p.dials != 2 {
				t.Errorf("%s: %s; want each channel dialed once and never two at once", name, counts)
			}
		})
	}
}

// A viewer flips from A to B and back to A, a couple of seconds apart, on
// a source with room for two streams. A tuner keeps A in its grace period,
// so the way back is shared and at once; a playlist source gives A up
// first each time (its account may allow one stream), so the way back
// dials A again, after A's successor closed and settled.
func TestFlippingBack(t *testing.T) {
	if testing.Short() {
		t.Skip("runs for seconds of real time")
	}
	for _, kind := range []tv.SourceKind{tv.SourceKindTuner, tv.SourceKindPlaylist} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			p := newAccountProvider(t, false)
			if kind == tv.SourceKindTuner {
				// A tuner of two: two streams at once are its own.
				p.mu.Lock()
				p.allows = 2
				p.mu.Unlock()
			}
			rig := newRigOf(t, kind, p, 2, 2, 12*time.Second)
			join := func(session, channel, replace string) (livetv.Attachment, time.Duration) {
				at := time.Now()
				out, err := rig.hub.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: rig.sourceID,
					ReplaceSessionID: replace, UserID: 1})
				if err != nil {
					t.Fatalf("join of %s: %v", session, err)
				}
				took := time.Since(at)
				_ = rig.hub.Leave(t.Context(), replace)
				return out, took
			}
			a, b := rig.channels[0], rig.channels[1]
			join("1", a, "")
			time.Sleep(2 * time.Second) //nolint:forbidigo // a viewer's pace is what is measured
			toB, toBTook := join("2", b, "1")
			time.Sleep(2 * time.Second) //nolint:forbidigo // a viewer's pace is what is measured
			back, backTook := join("3", a, "2")
			counts := p.counts()
			t.Logf("%s: A to B %v (released first %v), B to A %v (shared %v, released first %v); %s",
				kind, toBTook.Round(time.Millisecond), toB.ReleasedFirst, backTook.Round(time.Millisecond), back.Shared, back.ReleasedFirst, counts)
			p.mu.Lock()
			defer p.mu.Unlock()
			switch kind {
			case tv.SourceKindTuner:
				if !back.Shared || toB.ReleasedFirst || p.dials != 2 || p.drops != 0 {
					t.Errorf("a tuner's flip back: shared %v, released first %v, %s; want A kept warm", back.Shared, toB.ReleasedFirst, counts)
				}
			default:
				if back.Shared || !toB.ReleasedFirst || !back.ReleasedFirst || p.overlaps != 0 || p.dials != 3 {
					t.Errorf("a playlist's flip back: shared %v, %s; want A given up and dialed again, never two at once", back.Shared, counts)
				}
			}
		})
	}
}
