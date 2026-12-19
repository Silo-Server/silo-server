package noderecipe

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// scriptedMoves is the recipe store with an API server behind it: a published
// move request rewrites the record to name movedTo.
type scriptedMoves struct {
	mu        sync.Mutex
	cards     map[string]playback.RecipeCard
	movedTo   string
	lookupErr error
	requests  []MoveRequest
	reads     atomic.Int32
}

func (s *scriptedMoves) Lookup(_ context.Context, id string) (*playback.RecipeCard, bool, error) {
	s.reads.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lookupErr != nil {
		return nil, false, s.lookupErr
	}
	card, ok := s.cards[id]
	if !ok {
		return nil, false, nil
	}
	return &card, true, nil
}

func (s *scriptedMoves) Publish(_ context.Context, channel string, event cache.Event) error {
	request, ok := DecodeMoveRequest(event.Payload)
	if channel != cache.ChannelTranscodeMove || event.Type != cache.EventTranscodeMoveRequested || !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
	if s.movedTo != "" {
		card := s.cards[request.TransportID]
		card.TranscodeNodeURL = s.movedTo
		s.cards[request.TransportID] = card
	}
	return nil
}

func (s *scriptedMoves) sent() []MoveRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]MoveRequest(nil), s.requests...)
}

func newTestFollower(store *scriptedMoves) *MoveFollower {
	follower := NewMoveFollower(store, store, "test")
	follower.SetTimings(time.Second, 2*time.Millisecond, 500*time.Millisecond)
	return follower
}

func TestMoveFollowerNeedsStoreAndBus(t *testing.T) {
	store := &scriptedMoves{}
	if NewMoveFollower(nil, store, "test") != nil || NewMoveFollower(store, nil, "test") != nil {
		t.Fatal("a follower without a store or a bus must be nil")
	}
	var none *MoveFollower
	if got := none.Current(t.Context(), "t", "http://token"); got != "http://token" {
		t.Fatalf("nil follower relays to %q, want the token's node", got)
	}
	if _, ok := none.Follow(t.Context(), "t", "http://token", "http://token", nil); ok {
		t.Fatal("nil follower followed a move")
	}
}

func TestMoveFollowerCurrentReadsTheRecordOncePerRecheck(t *testing.T) {
	store := &scriptedMoves{cards: map[string]playback.RecipeCard{"t": {TranscodeNodeURL: "http://moved/"}}}
	follower := newTestFollower(store)
	now := time.Now()
	follower.now = func() time.Time { return now }

	for range 3 {
		if got := follower.Current(t.Context(), "t", "http://token"); got != "http://moved/" {
			t.Fatalf("current = %q, want the node the record names", got)
		}
	}
	if got := store.reads.Load(); got != 1 {
		t.Fatalf("record reads = %d, want 1 within the recheck interval", got)
	}

	// Past the interval the record is read again; an unreadable store keeps
	// the node the transport last ran on.
	now = now.Add(MovedRecheck)
	store.mu.Lock()
	store.lookupErr = errors.New("redis down")
	store.mu.Unlock()
	if got := follower.Current(t.Context(), "t", "http://token"); got != "http://moved/" {
		t.Fatalf("current with an unreadable store = %q, want the last node", got)
	}
	if got := store.reads.Load(); got != 2 {
		t.Fatalf("record reads = %d, want 2", got)
	}
}

func TestMoveFollowerFollowAsksOnceAndSharesTheWait(t *testing.T) {
	store := &scriptedMoves{
		cards:   map[string]playback.RecipeCard{"t": {TranscodeNodeURL: "http://dead"}},
		movedTo: "http://alive",
	}
	follower := newTestFollower(store)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			next, ok := follower.Follow(t.Context(), "t", "http://dead", "http://dead/", []string{"http://earlier"})
			if !ok || next != "http://alive" {
				t.Errorf("follow = %q, %v, want the new node", next, ok)
			}
		})
	}
	wg.Wait()
	sent := store.sent()
	if len(sent) != 1 || sent[0].TransportID != "t" || sent[0].NodeURL != "http://dead/" ||
		len(sent[0].FailedNodes) != 1 || sent[0].FailedNodes[0] != "http://earlier" {
		t.Fatalf("move requests = %+v, want one off the dead node naming the earlier failure", sent)
	}
	if got := follower.Current(t.Context(), "t", "http://dead"); got != "http://alive" {
		t.Fatalf("current after a move = %q, want the new node", got)
	}
}

func TestMoveFollowerFollowGivesUpAfterTheWait(t *testing.T) {
	store := &scriptedMoves{cards: map[string]playback.RecipeCard{"t": {TranscodeNodeURL: "http://dead"}}}
	follower := NewMoveFollower(store, store, "test")
	follower.SetTimings(40*time.Millisecond, 2*time.Millisecond, 10*time.Millisecond)

	if next, ok := follower.Follow(t.Context(), "t", "http://dead", "http://dead", nil); ok {
		t.Fatalf("followed to %q although nothing moved the transport", next)
	}
	if got := len(store.sent()); got < 2 {
		t.Fatalf("move requests = %d, want the request re-sent while waiting", got)
	}
}

func TestMoveFollowerNeverAsksToMoveAMissingRecord(t *testing.T) {
	store := &scriptedMoves{cards: map[string]playback.RecipeCard{}}
	follower := NewMoveFollower(store, store, "test")
	follower.SetTimings(30*time.Millisecond, 2*time.Millisecond, 5*time.Millisecond)

	if _, ok := follower.Follow(t.Context(), "t", "http://dead", "http://dead", nil); ok {
		t.Fatal("followed a transport with no record")
	}
	if got := len(store.sent()); got != 0 {
		t.Fatalf("move requests = %d, want none for an absent record", got)
	}
}
