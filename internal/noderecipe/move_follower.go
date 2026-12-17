package noderecipe

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// A relay follows a store-backed transport with a MoveFollower: it reads the
// record to learn which node runs the transport, and when that node does not
// answer it publishes a MoveRequest and waits for the record to name another.
// A proxy that reads Redis follows for itself (internal/proxy); for a proxy
// that holds only its node key the core follows, when it issues the relay
// permit (internal/nodecontrol).
//
// Transports whose token carries the full recipe (native sessions) are not
// followed: a native client replans and gets a new token.

const (
	// MoveWait bounds how long one request waits for the API to move a
	// transport. A client retries a failed segment, so a request that gives up
	// costs one more retry, not the session.
	MoveWait = 8 * time.Second
	// MovePoll is how often the record is re-read while waiting.
	MovePoll = 200 * time.Millisecond
	// MoveRepublish re-sends the request while waiting, since pub/sub delivery
	// is at most once.
	MoveRepublish = 2 * time.Second
	// MovedRecheck is how often a store-backed transport's record is re-read
	// before a request, so a move, a later move, or a stop is noticed.
	MovedRecheck = 5 * time.Second
	// movedPruneEvery is how often expired entries are dropped.
	movedPruneEvery = time.Minute
)

// MoveRecords reads the shared node recipe store, keeping read errors apart
// from a missing record. *Store implements it.
type MoveRecords interface {
	Lookup(ctx context.Context, sessionID string) (*playback.RecipeCard, bool, error)
}

// MovePublisher publishes cluster events. cache.EventBus implements it.
type MovePublisher interface {
	Publish(ctx context.Context, channel string, event cache.Event) error
}

// movedTransport is where a follower last found a store-backed transport
// running: the node its record names, or the token's node.
type movedTransport struct {
	tokenNode string
	nodeURL   string
	checkedAt time.Time
}

// MoveFollower finds the node a store-backed transport runs on and asks for
// it to be moved off a node that does not answer. It is safe for concurrent
// use; concurrent waits for one transport off one node share a single wait.
type MoveFollower struct {
	records   MoveRecords
	publisher MovePublisher
	// component names the owner in the follower's log lines.
	component string
	now       func() time.Time
	// wait, poll and republish are MoveWait, MovePoll and MoveRepublish
	// unless SetTimings changed them.
	wait, poll, republish time.Duration

	mu         sync.Mutex
	moved      map[string]movedTransport
	lastPruned time.Time
	group      singleflight.Group
}

// NewMoveFollower returns a follower over the recipe store and the event bus,
// or nil when either is missing: a nil follower relays where the token says
// and follows nothing. component names the owner in its log lines.
func NewMoveFollower(records MoveRecords, publisher MovePublisher, component string) *MoveFollower {
	if records == nil || publisher == nil {
		return nil
	}
	return &MoveFollower{
		records:   records,
		publisher: publisher,
		component: component,
		now:       time.Now,
		wait:      MoveWait,
		poll:      MovePoll,
		republish: MoveRepublish,
		moved:     make(map[string]movedTransport),
	}
}

// SetTimings replaces how long Follow waits for a move, how often it re-reads
// the record, and how often it re-sends the request. Call it before the
// follower is used. A value of zero or less keeps the current one.
func (f *MoveFollower) SetTimings(wait, poll, republish time.Duration) {
	if f == nil {
		return
	}
	if wait > 0 {
		f.wait = wait
	}
	if poll > 0 {
		f.poll = poll
	}
	if republish > 0 {
		f.republish = republish
	}
}

// Current returns the node to relay a transport to: the node its record
// names, or the token's node when the record names none. The record is read
// on the first request the follower sees for the transport, so a transport
// moved before this process started is followed even when the token's node
// answers again, and re-read every MovedRecheck after that.
func (f *MoveFollower) Current(ctx context.Context, transportID, tokenNode string) string {
	if f == nil {
		return tokenNode
	}
	now := f.now()
	f.mu.Lock()
	entry, ok := f.moved[transportID]
	f.mu.Unlock()
	if ok && SameNode(entry.tokenNode, tokenNode) && now.Sub(entry.checkedAt) < MovedRecheck {
		return entry.nodeURL
	}
	nodeURL := tokenNode
	card, found, err := f.records.Lookup(ctx, transportID)
	switch {
	case err != nil:
		// The store is unreadable, which says nothing about where the
		// transport runs: keep relaying where it last ran.
		if ok && SameNode(entry.tokenNode, tokenNode) {
			nodeURL = entry.nodeURL
		}
	case found && card != nil && card.TranscodeNodeURL != "":
		nodeURL = card.TranscodeNodeURL
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruneLocked()
	f.moved[transportID] = movedTransport{tokenNode: tokenNode, nodeURL: nodeURL, checkedAt: now}
	return nodeURL
}

// Follow finds where a transport runs after deadNode stopped answering. It
// returns another node once the store names one, asking the API to move the
// transport while the record still names deadNode. failedNodes are nodes the
// same request already could not reach, which the move must not pick either.
// ok is false when no record named another node within the wait.
func (f *MoveFollower) Follow(ctx context.Context, transportID, tokenNode, deadNode string, failedNodes []string) (string, bool) {
	if f == nil {
		return "", false
	}
	key := transportID + "\x00" + nodepool.NormalizeNodeURL(deadNode)
	results := f.group.DoChan(key, func() (any, error) {
		waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.wait)
		defer cancel()
		return f.awaitMove(waitCtx, transportID, deadNode, failedNodes), nil
	})
	select {
	case result := <-results:
		nodeURL, _ := result.Val.(string)
		if nodeURL == "" {
			return "", false
		}
		f.mu.Lock()
		f.pruneLocked()
		f.moved[transportID] = movedTransport{tokenNode: tokenNode, nodeURL: nodeURL, checkedAt: f.now()}
		f.mu.Unlock()
		return nodeURL, true
	case <-ctx.Done():
		return "", false
	}
}

func (f *MoveFollower) awaitMove(ctx context.Context, transportID, deadNode string, failedNodes []string) string {
	var requestedAt time.Time
	ticker := time.NewTicker(f.poll)
	defer ticker.Stop()
	for {
		// A missing record is not final: it can be briefly absent while a move
		// is committed (an old node binary deletes it on stop before central
		// writes it again), so keep polling until the deadline. A transport
		// that really stopped is denied before it reaches this relay, or costs
		// one request the wait.
		card, found, _ := f.records.Lookup(ctx, transportID)
		if found && card != nil && card.TranscodeNodeURL != "" && !SameNode(card.TranscodeNodeURL, deadNode) {
			return card.TranscodeNodeURL
		}
		if now := f.now(); found && card != nil && (requestedAt.IsZero() || now.Sub(requestedAt) >= f.republish) {
			requestedAt = now
			f.requestMove(ctx, transportID, deadNode, failedNodes)
		}
		select {
		case <-ctx.Done():
			return ""
		case <-ticker.C:
		}
	}
}

func (f *MoveFollower) requestMove(ctx context.Context, transportID, deadNode string, failedNodes []string) {
	payload, err := EncodeMoveRequest(MoveRequest{TransportID: transportID, NodeURL: deadNode, FailedNodes: failedNodes})
	if err != nil {
		return
	}
	if err := f.publisher.Publish(ctx, cache.ChannelTranscodeMove, cache.Event{Type: cache.EventTranscodeMoveRequested, Payload: payload}); err != nil {
		slog.WarnContext(ctx, "request a transcode move", "component", f.component,
			"node", logredact.SanitizeURL(deadNode), "playback_session_id", transportID, "error", logredact.SanitizeText(err.Error()))
	}
}

// pruneLocked drops transports not checked for longer than any token that
// could still name them. It walks the map at most every movedPruneEvery.
func (f *MoveFollower) pruneLocked() {
	now := f.now()
	if now.Sub(f.lastPruned) < movedPruneEvery {
		return
	}
	f.lastPruned = now
	cutoff := now.Add(-playback.MaxTokenTTL)
	for id, entry := range f.moved {
		if entry.checkedAt.Before(cutoff) {
			delete(f.moved, id)
		}
	}
}

// SameNode reports whether two node URLs name one node, as the move protocol
// compares them.
func SameNode(a, b string) bool {
	return nodepool.NormalizeNodeURL(a) == nodepool.NormalizeNodeURL(b)
}
