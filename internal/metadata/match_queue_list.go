package metadata

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// matchQueueDirectory is the part of a match queue that one scan works on: the
// jobs of one directory of a library that were not attempted since the scan
// began. K is the queue's key.
type matchQueueDirectory[K any] struct {
	folderID      int
	path          string
	attemptBefore time.Time
}

// matchQueueList holds the keys of a directory's due jobs in claim order.
//
// A queue's order index knows a job's library, but not its directory. A claim
// that looked for the directory's next job would read past the backlog of every
// other directory each time. So the jobs are listed once, and each is leased by
// its key.
//
// Listing reserves nothing. A job may be leased elsewhere, settled or changed
// before its turn, so its lease checks every condition again. One that becomes
// due later, or that a sync holds when its turn comes, waits for the next list.
type matchQueueList[K any] struct {
	mu    sync.Mutex // held while listing, so that workers wait for one read
	keys  []K
	reads int // of the queue
}

type matchQueueListsKey struct{}

// WithMatchQueueLists lets the match calls of one scan share their lists. Most
// calls settle one batch, and listing a large directory for each would read its
// whole backlog every time.
func WithMatchQueueLists(ctx context.Context) context.Context {
	return context.WithValue(ctx, matchQueueListsKey{}, new(sync.Map))
}

// keptList returns the list ctx keeps for the directory, or a new one.
func (d matchQueueDirectory[K]) keptList(ctx context.Context) *matchQueueList[K] {
	list := new(matchQueueList[K])
	if lists, ok := ctx.Value(matchQueueListsKey{}).(*sync.Map); ok {
		kept, _ := lists.LoadOrStore(d, list)
		list = kept.(*matchQueueList[K]) //nolint:errcheck,forcetypeassert // the key's type has the list's
	}
	return list
}

// args are the arguments of a queue's condition on the directory: the library,
// the directory, a pattern for what is in it, and attemptBefore.
func (d matchQueueDirectory[K]) args() ([]any, error) {
	if err := requirePositiveID("folder id", d.folderID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(d.path) == "" {
		return nil, errors.New("path prefix is required")
	}
	path := filepath.Clean(d.path)
	return []any{d.folderID, path, pathscope.PrefixLike(path), nullTime(d.attemptBefore)}, nil
}

// readDue runs a query for the keys of the directory's due jobs.
//
// Postgres plans it every time. Whether to start from the queue or from the
// directory depends on how much of the backlog is in the directory, which a
// kept plan doesn't know.
func (d matchQueueDirectory[K]) readDue(ctx context.Context, pool *pgxpool.Pool, query string) ([]K, error) {
	args, err := d.args()
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, query, database.PlanPerRunArgs(pool, args)...)
	if err != nil {
		return nil, fmt.Errorf("listing due match queue jobs: %w", err)
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[K])
	if err != nil {
		return nil, fmt.Errorf("reading due match queue jobs: %w", err)
	}
	return keys, nil
}

// matchQueueKeys is the scope of a claim for the first of some listed jobs. Its
// argument follows those of the directory.
//
// Several jobs are sorted by their place in keys. In claim order, Postgres would
// expect to meet one of them soon and read past the backlog of every other
// directory. One job has no order, for which Postgres keeps the plan.
func matchQueueKeys[K any](column, columnType string, keys []K) (scope string, arg any) {
	if len(keys) == 1 {
		return ` AND ` + column + ` = $5`, keys[0]
	}
	return ` AND ` + column + ` = ANY($5::` + columnType + `[])
			ORDER BY array_position($5, ` + column + `)`, keys
}

// matchQueueTries is how many jobs of a list a claim tries at once at most.
const matchQueueTries = 500

// matchQueueSource is how the claims of a list reach the queue.
type matchQueueSource[K comparable, J any] struct {
	list  func(context.Context) ([]K, error)      // the due jobs, also those another transaction has locked
	lease func(context.Context, []K) ([]J, error) // the first of these jobs that is still due and not locked
	key   func(J) K
}

// matchQueueClaims returns a claim that leases the jobs of a list one at a time.
// It lists the directory again once the list is used up, and comes back empty
// when that finds nothing to lease.
func matchQueueClaims[K comparable, J any](list *matchQueueList[K], queue matchQueueSource[K, J]) matchQueueClaim[J] {
	return func(ctx context.Context, _ int) ([]J, error) {
		list.mu.Lock()
		reads := list.reads
		due := func() (_ []K, err error) { // needs list.mu
			// One read since the claim began is enough, also one by another
			// worker: every job it found has been tried.
			if len(list.keys) == 0 && list.reads == reads {
				list.reads++
				list.keys, err = queue.list(ctx)
			}
			return list.keys, err
		}
		keys, err := due()
		if len(keys) > 0 {
			list.keys = keys[1:]
		}
		list.mu.Unlock()
		if err != nil || len(keys) == 0 {
			return nil, err
		}
		if jobs, err := queue.lease(ctx, keys[:1]); err != nil || len(jobs) > 0 {
			return jobs, err
		}

		// Others have that job and may have many after it: a server that is far
		// ahead, or a transaction such as a sync of the library. One claim looks
		// for the end of those, with ever more jobs at once.
		list.mu.Lock()
		defer list.mu.Unlock()
		for tries := 2; ; tries = min(2*tries, matchQueueTries) {
			keys, err := due()
			if err != nil || len(keys) == 0 {
				return nil, err
			}
			keys = keys[:min(tries, len(keys))]
			jobs, err := queue.lease(ctx, keys)
			if err != nil {
				return nil, err
			}
			if len(jobs) > 0 {
				list.keys = list.keys[slices.Index(keys, queue.key(jobs[0]))+1:]
				return jobs, nil
			}
			list.keys = list.keys[len(keys):]
		}
	}
}
