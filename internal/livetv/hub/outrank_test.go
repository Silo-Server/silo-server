package hub

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// began is when the first of a test's players began to watch.
var began = time.Date(2026, 12, 24, 20, 0, 0, 0, time.UTC)

// household is a source and the accounts that watch it.
type household struct {
	*fixture
	source     string
	allowances map[int]livetv.Allowance
	minutes    int
}

func newHousehold(t *testing.T, limit int, allowances map[int]livetv.Allowance) *household {
	t.Helper()
	h := &household{allowances: allowances}
	h.fixture = newFixture(t, Config{Allowance: func(_ context.Context, userID int) (livetv.Allowance, error) {
		allowance, ok := allowances[userID]
		if !ok {
			return livetv.Allowance{}, errors.New("no such account")
		}
		return allowance, nil
	}})
	h.source = h.fixture.source(t, limit)
	return h
}

// watch starts a channel on a new player of an account. Each start is a minute
// after the last.
func (h *household) watch(t *testing.T, userID int, session, channel string) (livetv.Attachment, error) {
	t.Helper()
	h.minutes++
	return h.hub.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: h.source, UserID: userID,
		Player: session, Since: began.Add(time.Duration(h.minutes) * time.Minute)})
}

func (h *household) mustWatch(t *testing.T, userID int, session, channel string) {
	t.Helper()
	if _, err := h.watch(t, userID, session, channel); err != nil {
		t.Fatalf("%s on %s: %v", session, channel, err)
	}
}

// playing are the channels that run, sorted.
func (h *household) playing() []string {
	h.hub.mu.Lock()
	defer h.hub.mu.Unlock()
	return slices.Sorted(maps.Keys(h.hub.byChannel))
}

func (h *household) wantPlaying(t *testing.T, want ...string) {
	t.Helper()
	if got := h.playing(); !slices.Equal(got, want) {
		t.Fatalf("playing %v, want %v", got, want)
	}
}

// wantEnded checks the next end the session service is told of.
func (h *household) wantEnded(t *testing.T, reason livetv.EndReason, ids ...string) {
	t.Helper()
	select {
	case call := <-h.ended:
		if call.reason != reason || !slices.Equal(call.ids, ids) {
			t.Fatalf("told %v %s, want %v %s", call.ids, call.reason, ids, reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("nobody was told of the end of %v", ids)
	}
}

func (h *household) wantNobodyEnded(t *testing.T) {
	t.Helper()
	select {
	case call := <-h.ended:
		t.Fatalf("%v ended: %s", call.ids, call.reason)
	default:
	}
}

const (
	alice = 1
	bob   = 2
	carol = 3
	dan   = 4
)

// TestAStartEndsOnlyWhatRanksBelowIt: on a full source a start takes the
// connection of the lowest channel that ranks strictly below it, and is refused
// when there is none.
func TestAStartEndsOnlyWhatRanksBelowIt(t *testing.T) {
	type start struct {
		userID  int
		channel string
	}
	for name, test := range map[string]struct {
		allowances map[int]livetv.Allowance
		watching   []start
		next       start
		ends       []string // the sessions told, named after their channel and place
		playing    []string
	}{
		"reserved goes before conditional, whatever the priority": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 2, Priority: 90}, bob: {Reserved: 1, Priority: 0}},
			watching:   []start{{alice, "news"}, {alice, "sports"}, {alice, "movies"}},
			next:       start{bob, "kids"}, ends: []string{"movies-2"}, playing: []string{"kids", "news", "sports"},
		},
		"the higher priority goes first among reserved streams": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 1, Priority: 90}, bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 1, Priority: 10}},
			watching:   []start{{bob, "news"}, {dan, "sports"}},
			next:       start{alice, "kids"}, ends: []string{"sports-1"}, playing: []string{"kids", "news"},
		},
		"the higher priority goes first among conditional streams": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 0, Priority: 90}, dan: {Reserved: 0, Priority: 10}},
			watching:   []start{{dan, "news"}},
			next:       start{alice, "kids"}, ends: []string{"news-0"}, playing: []string{"kids"},
		},
		"equal ranks never end each other": {
			allowances: map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, carol: {Reserved: 1, Priority: 50}},
			watching:   []start{{bob, "news"}},
			next:       start{carol, "kids"}, playing: []string{"news"},
		},
		"a conditional stream never ends a reserved one": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 0, Priority: 100}, dan: {Reserved: 1, Priority: 0}},
			watching:   []start{{dan, "news"}},
			next:       start{alice, "kids"}, playing: []string{"news"},
		},
		"a reserved viewer keeps a shared channel": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 0, Priority: 90}, bob: {Reserved: 1, Priority: 50}, carol: {Reserved: 1, Priority: 50}},
			watching:   []start{{alice, "news"}, {carol, "news"}},
			next:       start{bob, "kids"}, playing: []string{"news"},
		},
		"everybody on a channel that ends is told": {
			allowances: map[int]livetv.Allowance{alice: {Reserved: 0, Priority: 90}, bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}},
			watching:   []start{{alice, "news"}, {dan, "news"}},
			next:       start{bob, "kids"}, ends: []string{"news-0", "news-1"}, playing: []string{"kids"},
		},
		"a viewer whose account cannot be read keeps their channel": {
			allowances: map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 100}},
			watching:   []start{{carol, "news"}},
			next:       start{bob, "kids"}, playing: []string{"news"},
		},
		"a start whose account cannot be read ends nobody": {
			allowances: map[int]livetv.Allowance{dan: {Reserved: 0, Priority: 0}},
			watching:   []start{{dan, "news"}},
			next:       start{bob, "kids"}, playing: []string{"news"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			channels := map[string]bool{}
			for _, w := range test.watching {
				channels[w.channel] = true
			}
			h := newHousehold(t, len(channels), test.allowances)
			for i, w := range test.watching {
				h.mustWatch(t, w.userID, w.channel+"-"+string(rune('0'+i)), w.channel)
			}
			_, err := h.watch(t, test.next.userID, "next", test.next.channel)
			if refused := limitScope(err) == livetv.LimitSource; refused != (len(test.ends) == 0) || (err != nil && !refused) {
				t.Fatalf("start: %v", err)
			}
			if len(test.ends) > 0 {
				h.wantEnded(t, livetv.EndOutranked, test.ends...)
			}
			h.wantNobodyEnded(t)
			h.wantPlaying(t, test.playing...)
			if _, open := h.feeder.stats(); open[h.source] > len(channels) {
				t.Fatalf("%d connections open at once, the source allows %d", open[h.source], len(channels))
			}
		})
	}
}

// TestTheTieRuleDecidesBetweenEqualChannels: the fewest viewers and then the
// oldest by default, or the oldest whatever its viewers.
func TestTheTieRuleDecidesBetweenEqualChannels(t *testing.T) {
	for name, test := range map[string]struct {
		tie     tv.LiveTieBreak
		movies  int
		playing []string
	}{
		"fewest viewers":             {tv.TieFewestViewers, 3, []string{"movies", "sports"}},
		"oldest of the same viewers": {tv.TieFewestViewers, 1, []string{"kids", "sports"}},
		"oldest":                     {tv.TieOldest, 3, []string{"kids", "sports"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHousehold(t, 2, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
			h.settings.LiveTieBreak = test.tie
			for i := range test.movies {
				h.mustWatch(t, dan, "movies-"+string(rune('0'+i)), "movies")
			}
			h.mustWatch(t, dan, "kids-0", "kids")
			h.mustWatch(t, bob, "bob", "sports")
			h.wantPlaying(t, test.playing...)
		})
	}
}

// TestTheOldestPlayersAreReserved: an account's reserved streams are those of its
// oldest players on all sources together, and when one ends its oldest
// conditional stream becomes reserved.
func TestTheOldestPlayersAreReserved(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{alice: {Reserved: 1, Priority: 50}, bob: {Reserved: 1, Priority: 50}})
	other := h.fixture.source(t, 1)
	if _, err := h.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "first", ChannelID: "elsewhere", SourceID: other, UserID: alice,
		Player: "first", Since: began}); err != nil {
		t.Fatal(err)
	}
	h.mustWatch(t, alice, "second", "news")
	if got := h.hub.Standings(t.Context()).Sessions; !got["first"].Reserved || got["second"].Reserved {
		t.Fatalf("standings %+v: want the first reserved and the second conditional", got)
	}
	if err := h.hub.Leave(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.watch(t, bob, "bob", "kids"); limitScope(err) != livetv.LimitSource {
		t.Fatalf("bob's start: %v, want the source full: alice's stream is reserved now", err)
	}
	h.wantNobodyEnded(t)
}

// TestAChangedAllowanceHoldsAtOnce: it is read when a source is full, not when
// its viewers began.
func TestAChangedAllowanceHoldsAtOnce(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{alice: {Reserved: 1, Priority: 50}, bob: {Reserved: 1, Priority: 50}})
	h.mustWatch(t, alice, "alice", "news")
	h.allowances[alice] = livetv.Allowance{Reserved: 1, Priority: 40}
	h.mustWatch(t, bob, "bob", "kids")
	h.wantEnded(t, livetv.EndOutranked, "alice")
}

// TestASwitchOffASharedChannel: a player that leaves a channel others watch does
// not hold it up with its own rank. Its old session ends as replaced and the
// others' as outranked.
func TestASwitchOffASharedChannel(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{alice: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	h.mustWatch(t, alice, "alice", "news")
	h.mustWatch(t, dan, "dan", "news")
	attached, err := h.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "alice-2", ChannelID: "kids", SourceID: h.source, UserID: alice,
		Player: "alice", Since: began.Add(time.Minute), ReplaceSessionID: "alice"})
	if err != nil || !attached.ReleasedFirst {
		t.Fatalf("switch: %+v, %v", attached, err)
	}
	h.wantEnded(t, livetv.EndReplaced, "alice")
	h.wantEnded(t, livetv.EndOutranked, "dan")
}

// TestExpiredSessionsGoBeforeAnybodyIsStopped: a source full of sessions whose
// players are gone is swept first.
func TestExpiredSessionsGoBeforeAnybodyIsStopped(t *testing.T) {
	h := newHousehold(t, 2, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	h.mustWatch(t, dan, "gone", "news")
	h.mustWatch(t, dan, "here", "movies")
	var swept atomic.Int32
	_, err := h.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "bob", ChannelID: "kids", SourceID: h.source, UserID: bob, Player: "bob",
		Sweep: func(ctx context.Context) { swept.Add(1); _ = h.hub.Abandon(ctx, "gone") }})
	if err != nil || swept.Load() != 1 {
		t.Fatalf("start: %v, swept %d times", err, swept.Load())
	}
	h.wantNobodyEnded(t)
	h.wantPlaying(t, "kids", "movies")
}

// TestTheFreedConnectionIsKept: every waiting start wakes when a claim is given
// back. The one that ended the channel gets it, and one that came meanwhile
// waits for that and is then refused.
func TestTheFreedConnectionIsKept(t *testing.T) {
	for range 20 {
		h := newHousehold(t, 1, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, carol: {Reserved: 0, Priority: 90}, dan: {Reserved: 0, Priority: 10}})
		h.feeder.holdFor = map[string]chan struct{}{"news": make(chan struct{})}
		h.mustWatch(t, dan, "dan", "news")
		results := make(chan error, 2)
		start := func(userID int, session, channel string) {
			_, err := h.hub.Join(context.WithoutCancel(t.Context()), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: h.source,
				UserID: userID, Player: session})
			results <- err
		}
		go start(bob, "bob", "kids")
		h.wantEnded(t, livetv.EndOutranked, "dan")
		go start(carol, "carol", "sports")
		waitFor(t, func() bool {
			h.hub.mu.Lock()
			defer h.hub.mu.Unlock()
			return len(h.hub.joining) == 2
		})
		close(h.feeder.holdFor["news"])
		first, second := <-results, <-results
		if (first == nil) == (second == nil) {
			t.Fatalf("starts answered %v and %v, want one of them refused", first, second)
		}
		h.wantPlaying(t, "kids")
		h.hub.mu.Lock()
		holds, joining := len(h.hub.holds), len(h.hub.joining)
		h.hub.mu.Unlock()
		if holds != 0 || joining != 0 {
			t.Fatalf("%d holds and %d starts left behind", holds, joining)
		}
	}
}

// TestAStartThatGivesUpKeepsNothing: one that ended a channel and is given up
// while the connection closes leaves the source to others.
func TestAStartThatGivesUpKeepsNothing(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	h.feeder.holdFor = map[string]chan struct{}{"news": make(chan struct{})}
	h.mustWatch(t, dan, "dan", "news")
	ctx, giveUp := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := h.hub.Join(ctx, livetv.JoinRequest{SessionID: "bob", ChannelID: "kids", SourceID: h.source, UserID: bob, Player: "bob"})
		done <- err
	}()
	h.wantEnded(t, livetv.EndOutranked, "dan")
	giveUp()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("given up start: %v", err)
	}
	close(h.feeder.holdFor["news"])
	h.mustWatch(t, dan, "dan-2", "sports")
	if err := h.hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.owners.releasedOnce(t)
}

// TestAWaitingViewerOfAStoppedStartIsRefused: a channel can be outranked before
// it is ready. Who waits on it is told that the source is full.
func TestAWaitingViewerOfAStoppedStartIsRefused(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	h.feeder.ready = make(chan struct{})
	waiting := make(chan error, 1)
	go func() {
		_, err := h.hub.Join(context.WithoutCancel(t.Context()), livetv.JoinRequest{SessionID: "dan", ChannelID: "news", SourceID: h.source, UserID: dan, Player: "dan"})
		waiting <- err
	}()
	waitFor(t, func() bool { return h.hub.IsAttached("dan") })
	started := make(chan error, 1)
	go func() {
		_, err := h.hub.Join(context.WithoutCancel(t.Context()), livetv.JoinRequest{SessionID: "bob", ChannelID: "kids", SourceID: h.source, UserID: bob, Player: "bob"})
		started <- err
	}()
	if err := <-waiting; limitScope(err) != livetv.LimitSource {
		t.Fatalf("waiting viewer: %v, want the source full", err)
	}
	close(h.feeder.ready)
	if err := <-started; err != nil {
		t.Fatalf("start: %v", err)
	}
	h.wantNobodyEnded(t)
}

// TestALoweredLimitEndsNobodyForNothing: with more channels playing than the
// source now allows, ending one makes no room.
func TestALoweredLimitEndsNobodyForNothing(t *testing.T) {
	h := newHousehold(t, 2, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	h.mustWatch(t, dan, "one", "news")
	h.mustWatch(t, dan, "two", "sports")
	limit := 1
	source, err := h.sources.GetPlaybackSource(t.Context(), h.source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.sources.UpdateSource(t.Context(), h.source, source.Revision, livetv.SourceEdit{StreamLimit: &limit}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.watch(t, bob, "bob", "kids"); limitScope(err) != livetv.LimitSource {
		t.Fatalf("start: %v, want the source full", err)
	}
	h.wantNobodyEnded(t)
}

// TestFirstToStop: what the administrator is shown is what would happen.
func TestFirstToStop(t *testing.T) {
	h := newHousehold(t, 3, map[int]livetv.Allowance{alice: {Reserved: 1, Priority: 90}, dan: {Reserved: 0, Priority: 10}})
	h.mustWatch(t, dan, "m1", "movies")
	h.mustWatch(t, dan, "m2", "movies")
	h.mustWatch(t, dan, "k1", "kids")
	h.mustWatch(t, alice, "a1", "news")
	h.hub.mu.Lock()
	movies, kids := h.hub.byChannel["movies"].id, h.hub.byChannel["kids"].id
	h.hub.mu.Unlock()
	got := h.hub.Standings(t.Context())
	if len(got.First) != 1 || got.First[0].FewestViewers != kids || got.First[0].Oldest != movies || len(got.First[0].Tied) != 2 ||
		got.First[0].Standing != (livetv.Standing{Priority: 10}) {
		t.Fatalf("first to stop %+v, want kids for the fewest viewers and movies for the oldest", got.First)
	}
}

// TestAStartThatEndedAChannelIsNotRefused: viewers of other accounts who keep
// joining while a start reads allowances may use up its patience, but never
// between the end of a channel and the claim it was ended for.
func TestAStartThatEndedAChannelIsNotRefused(t *testing.T) {
	for joining := range 14 {
		allowances := map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}}
		h := newHousehold(t, 1, allowances)
		h.mustWatch(t, dan, "dan", "news")
		joined := 0
		read := h.hub.cfg.Allowance
		h.hub.cfg.Allowance = func(ctx context.Context, userID int) (livetv.Allowance, error) {
			if joined < joining {
				joined++
				account := 100 + joined
				allowances[account] = livetv.Allowance{Priority: 10}
				h.mustWatch(t, account, fmt.Sprint("late-", joined), "news")
			}
			return read(ctx, userID)
		}
		_, err := h.watch(t, bob, "bob", "kids")
		select {
		case call := <-h.ended:
			if err != nil {
				t.Fatalf("%d joined: %v ended, and the start that ended them answered %v", joining, call.ids, err)
			}
		default:
			if limitScope(err) != livetv.LimitSource {
				t.Fatalf("%d joined: start answered %v with nobody ended", joining, err)
			}
		}
	}
}

// cutPackager fails its first channel once that is cut, as FFmpeg does when its
// input ends before it wrote a segment.
type cutPackager struct {
	livetv.Packager
	starting chan struct{}
	first    atomic.Bool
}

func (p *cutPackager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	if !p.first.CompareAndSwap(false, true) {
		return p.Packager.Start(ctx, req)
	}
	close(p.starting)
	<-ctx.Done()
	return nil, livetv.ErrPackagerFailed
}

// TestAChannelOutrankedWhileItStartsDoesNotRest: nothing of it failed, so its
// next start is not refused as one of a broken channel.
func TestAChannelOutrankedWhileItStartsDoesNotRest(t *testing.T) {
	h := newHousehold(t, 1, map[int]livetv.Allowance{bob: {Reserved: 1, Priority: 50}, dan: {Reserved: 0, Priority: 10}})
	cut := &cutPackager{Packager: h.parts.Packager, starting: make(chan struct{})}
	h.parts.Packager = cut
	waiting := make(chan error, 1)
	go func() {
		_, err := h.hub.Join(context.WithoutCancel(t.Context()), livetv.JoinRequest{SessionID: "dan", ChannelID: "news", SourceID: h.source, UserID: dan, Player: "dan"})
		waiting <- err
	}()
	<-cut.starting
	h.mustWatch(t, bob, "bob", "kids")
	if err := <-waiting; limitScope(err) != livetv.LimitSource {
		t.Fatalf("waiting viewer: %v, want the source full", err)
	}
	if resting := h.hub.Resting(t.Context()); len(resting) != 0 {
		t.Fatalf("the outranked channel rests: %+v", resting)
	}
}
