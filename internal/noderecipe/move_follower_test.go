package noderecipe

import (
	"context"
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
