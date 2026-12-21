package intromarkers

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// rowQuerier is the one query SkipMarkerPresence runs; *pgxpool.Pool has it.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// skipPresenceTTL is how long one answer of SkipMarkerPresence is reused.
// Markers appear as scans and providers fill them in, so a server that had
// none is asked again after this long.
const skipPresenceTTL = 10 * time.Minute

// SkipMarkerPresence answers whether any media file has intro or recap
// markers, so the introduction offers to skip them only where there is
// something to skip. On a server with no markers the query reads the whole
// media_files table, so one answer is shared for skipPresenceTTL.
type SkipMarkerPresence struct {
	pool rowQuerier
	now  func() time.Time

	mu       sync.Mutex
	checked  time.Time
	intro    bool
	recap    bool
	hasValue bool
}

// NewSkipMarkerPresence returns a SkipMarkerPresence reading pool.
func NewSkipMarkerPresence(pool rowQuerier) *SkipMarkerPresence {
	return &SkipMarkerPresence{pool: pool, now: time.Now}
}

// SkipMarkersPresent reports whether any file has an intro, and any has a
// recap, with both bounds set. A failed read is returned, not cached.
func (p *SkipMarkerPresence) SkipMarkersPresent(ctx context.Context) (intro, recap bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hasValue && p.now().Sub(p.checked) < skipPresenceTTL {
		return p.intro, p.recap, nil
	}
	err = p.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_files WHERE intro_start IS NOT NULL AND intro_end IS NOT NULL),
		       EXISTS (SELECT 1 FROM media_files WHERE recap_start IS NOT NULL AND recap_end IS NOT NULL)`,
	).Scan(&intro, &recap)
	if err != nil {
		return false, false, err
	}
	p.intro, p.recap, p.checked, p.hasValue = intro, recap, p.now(), true
	return intro, recap, nil
}
