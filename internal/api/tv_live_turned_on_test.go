package api

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// turnedOnGuide records the batches of channels the core hands it: the
// channel ids in batches, and the whole batch in turned.
type turnedOnGuide struct {
	livetv.GuideAdmin
	batches chan []string
	turned  chan livetv.TurnedOn
}

func (g *turnedOnGuide) ChannelsTurnedOn(_ context.Context, turned livetv.TurnedOn) {
	if g.turned != nil {
		g.turned <- turned
		return
	}
	g.batches <- turned.ChannelIDs
}

// turnOn is what an edit calls for channels it turned on.
func turnOn(core *liveTV, ids ...string) {
	core.ChannelsTurnedOn(context.Background(), livetv.TurnedOn{ChannelIDs: ids})
}

// TestChannelsTurnedOnFollowTheCore pins the guide work of channels turned
// on to the live core: nothing before it starts or while live channels are
// off, the guide part told on the core's worker, and nothing once the core
// has shut down.
func TestChannelsTurnedOnFollowTheCore(t *testing.T) {
	setLiveParts(t)
	core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{}, nil, nil, nil)
	guide := &turnedOnGuide{GuideAdmin: livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}), batches: make(chan []string, 8)}
	core.GuideAdmin = guide
	var on atomic.Bool
	core.LiveEnabled = func(context.Context) (bool, error) { return on.Load(), nil }

	turnOn(core, "before-start")
	running, stop := context.WithCancel(t.Context())
	done := startLiveTV(running, core)

	turnOn(core, "while-off")
	select {
	case batch := <-guide.batches:
		t.Fatalf("told %v while live channels were off", batch)
	case <-time.After(200 * time.Millisecond):
		// Nothing came: the absence of a call is what is checked.
	}
	// Turned on: what was turned on meanwhile is told then, not dropped.
	on.Store(true)
	core.liveTurnedOn(t.Context())
	select {
	case batch := <-guide.batches:
		if !slices.Equal(batch, []string{"while-off"}) {
			t.Fatalf("after live channels were turned on: %v; want what was kept", batch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("what was turned on while live channels were off was dropped")
	}
	turnOn(core, "b", "a")
	select {
	case batch := <-guide.batches:
		if !slices.Equal(batch, []string{"a", "b"}) {
			t.Fatalf("batch %v; want a and b, and nothing asked before the core started", batch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the guide was not told of the channels turned on")
	}
	stop()
	<-done
	turnOn(core, "after-stop")
	select {
	case batch := <-guide.batches:
		t.Fatalf("told %v after shutdown", batch)
	default:
	}
}

// TestChannelsTurnedOnAreRetriedAfterAFailedRead pins that channels turned
// on are handed on when the read of whether live channels are on failed
// once, with no other wake.
func TestChannelsTurnedOnAreRetriedAfterAFailedRead(t *testing.T) {
	setLiveParts(t)
	core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{}, nil, nil, nil)
	guide := &turnedOnGuide{GuideAdmin: livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}), batches: make(chan []string, 8)}
	core.GuideAdmin = guide
	var reads atomic.Int32
	core.turnedOnRetry = time.Millisecond
	core.LiveEnabled = func(context.Context) (bool, error) {
		if reads.Add(1) == 1 {
			return false, errors.New("settings unreadable")
		}
		return true, nil
	}
	running, stop := context.WithCancel(t.Context())
	done := startLiveTV(running, core)
	defer func() { stop(); <-done }()
	turnOn(core, "a")
	select {
	case batch := <-guide.batches:
		if !slices.Equal(batch, []string{"a"}) {
			t.Fatalf("batch %v", batch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("channels turned on while the settings could not be read were never handed on")
	}
}

// TestChannelsKeptWhileLiveIsOffAreBounded pins what the core keeps while
// live channels are off: channel ids up to livetv.MaxTurnedOnKept, past
// which a source's channels are kept as the source, and channels of no
// named source as every channel; and all of it is handed on, once, when
// live channels are turned on.
func TestChannelsKeptWhileLiveIsOffAreBounded(t *testing.T) {
	setLiveParts(t)
	core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{}, nil, nil, nil)
	guide := &turnedOnGuide{GuideAdmin: livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}), turned: make(chan livetv.TurnedOn, 8)}
	core.GuideAdmin = guide
	var on atomic.Bool
	core.LiveEnabled = func(context.Context) (bool, error) { return on.Load(), nil }
	running, stop := context.WithCancel(t.Context())
	done := startLiveTV(running, core)
	defer func() { stop(); <-done }()

	many := func(prefix string, n int) []string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = prefix + strconv.Itoa(i)
		}
		return ids
	}
	kept := func() int {
		core.turnedOnMu.Lock()
		defer core.turnedOnMu.Unlock()
		return len(core.turnedOn.ids)
	}
	handOn := func() livetv.TurnedOn {
		t.Helper()
		on.Store(true)
		core.liveTurnedOn(t.Context())
		select {
		case turned := <-guide.turned:
			on.Store(false)
			return turned
		case <-time.After(10 * time.Second):
			t.Fatal("nothing was handed on when live channels were turned on")
		}
		return livetv.TurnedOn{}
	}

	core.ChannelsTurnedOn(t.Context(), livetv.TurnedOn{ChannelIDs: many("a", 10), Source: "a"})
	core.ChannelsTurnedOn(t.Context(), livetv.TurnedOn{ChannelIDs: many("b", livetv.MaxTurnedOnKept), Source: "b"})
	core.ChannelsTurnedOn(t.Context(), livetv.TurnedOn{ChannelIDs: many("b-more", 5), Source: "b"})
	turnOn(core, "edited")
	if n := kept(); n != 11 {
		t.Errorf("%d channel ids kept; want the 11 under the bound, the big source kept as itself", n)
	}
	turned := handOn()
	if len(turned.ChannelIDs) != 11 || !slices.Equal(turned.Sources, []string{"b"}) || turned.All {
		t.Errorf("handed on %d ids, sources %v, all %t; want the 11 and source b", len(turned.ChannelIDs), turned.Sources, turned.All)
	}

	// At the bound, a channel kept already is not one more.
	turnOn(core, many("x", livetv.MaxTurnedOnKept)...)
	turnOn(core, "x7")
	if n := kept(); n != livetv.MaxTurnedOnKept {
		t.Errorf("%d channel ids kept after one kept already came again; want the %d", n, livetv.MaxTurnedOnKept)
	}
	turnOn(core, many("y", 2)...)
	if n := kept(); n != 0 {
		t.Errorf("%d channel ids kept past the bound with no source to keep instead", n)
	}
	if turned := handOn(); !turned.All || turned.ChannelIDs != nil {
		t.Errorf("handed on %d ids, all %t; want every channel, as one", len(turned.ChannelIDs), turned.All)
	}
	select {
	case turned := <-guide.turned:
		t.Errorf("handed on again: %+v", turned)
	case <-time.After(100 * time.Millisecond):
		// Nothing more: the absence of a call is what is checked.
	}
}

// TestChannelsKeptWhileLiveIsOffFollowAnotherServersSwitch pins that kept
// channels are handed on when live channels are turned on through another
// API server, whose settings write wakes no worker here: the worker reads
// the setting again while it keeps channels.
func TestChannelsKeptWhileLiveIsOffFollowAnotherServersSwitch(t *testing.T) {
	setLiveParts(t)
	core := buildLiveTV(livetv.NewMemoryJobs(t.Context()), Dependencies{}, nil, nil, nil)
	guide := &turnedOnGuide{GuideAdmin: livetvfake.NewAdmin(&livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist}), batches: make(chan []string, 8)}
	core.GuideAdmin = guide
	core.turnedOnRecheck = 10 * time.Millisecond
	var on atomic.Bool
	readOff := make(chan struct{}, 1)
	core.LiveEnabled = func(context.Context) (bool, error) {
		if !on.Load() {
			select {
			case readOff <- struct{}{}:
			default:
			}
		}
		return on.Load(), nil
	}
	running, stop := context.WithCancel(t.Context())
	done := startLiveTV(running, core)
	defer func() { stop(); <-done }()
	turnOn(core, "kept")
	<-readOff      // the worker found live channels off and kept the channel
	on.Store(true) // by another server: nothing here is woken
	select {
	case batch := <-guide.batches:
		if !slices.Equal(batch, []string{"kept"}) {
			t.Fatalf("batch %v", batch)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("channels kept while live channels were off waited for a wake that never comes")
	}
}
