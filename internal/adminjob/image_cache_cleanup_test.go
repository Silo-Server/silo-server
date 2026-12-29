package adminjob

import (
	"context"
	"fmt"
	"sync"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// cleanupStore records DeletePrefix calls. Only DeletePrefix is implemented;
// the executor uses nothing else.
type cleanupStore struct {
	blobstore.Store
	deleteFn func(ctx context.Context, call int, prefix string) (int, error)

	mu    sync.Mutex
	calls []string
}

func (s *cleanupStore) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	s.mu.Lock()
	call := len(s.calls)
	s.calls = append(s.calls, prefix)
	s.mu.Unlock()
	if s.deleteFn != nil {
		return s.deleteFn(ctx, call, prefix)
	}
	return 1, nil
}

func (s *cleanupStore) attempted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func cleanupPrefixes(n int) []string {
	prefixes := make([]string, n)
	for i := range prefixes {
		prefixes[i] = fmt.Sprintf("local/ebooks/%d/", i)
	}
	return prefixes
}
