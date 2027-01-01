package metadata

import (
	"context"
	"sync"
)

type contentMovesKey struct{}

// ContentMoves collects the content IDs that metadata writes moved or merged
// items onto. A move commits on its own, so it is collected even when the
// write that made it fails later.
type ContentMoves struct {
	mu sync.Mutex
	to map[string]string
}

// WithContentMoves returns a context whose metadata writes report the items
// they move. An item refresh uses it to announce the item under its new ID
// too: its scan, not only its metadata step, can move the item.
func WithContentMoves(ctx context.Context) (context.Context, *ContentMoves) {
	moves := &ContentMoves{to: map[string]string{}}
	return context.WithValue(ctx, contentMovesKey{}, moves), moves
}

// recordContentMove tells ctx's collector, if it has one, that the item from
// now lives under to.
func recordContentMove(ctx context.Context, from, to string) {
	moves, _ := ctx.Value(contentMovesKey{}).(*ContentMoves)
	if moves == nil || from == "" || to == "" || from == to {
		return
	}
	moves.mu.Lock()
	defer moves.mu.Unlock()
	for id, target := range moves.to {
		if target == from {
			moves.to[id] = to
		}
	}
	moves.to[from] = to
}

// Current returns the content ID the item contentID lives under now, which is
// contentID itself when nothing moved it.
func (m *ContentMoves) Current(contentID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if to, ok := m.to[contentID]; ok {
		return to
	}
	return contentID
}
