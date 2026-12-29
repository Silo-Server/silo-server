package scanbench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// PoolCost is how much a pass filled Silo's connection pool, and what a viewer
// noticed. A request that finds the pool full waits for a scan's connection.
type PoolCost struct {
	Connections int32   `json:"connections"` // the pool's size
	Busiest     int32   `json:"busiest"`     // most connections in use at once
	FullPercent float64 `json:"full_percent"`
	Waits       int64   `json:"waits"` // requests for a connection that found none free
	WaitMS      float64 `json:"wait_ms"`
	// PagesMS are stand-in pages read through Silo's pool, OwnPagesMS the same
	// pages through a pool the scan doesn't use. What the two have in common is
	// the database being busy, the rest is waiting for a connection. Empty
	// without -browse.
	PagesMS    []float64 `json:"pages_ms,omitempty"`
	OwnPagesMS []float64 `json:"own_pages_ms,omitempty"`
}

const (
	poolSampleEvery = 5 * time.Millisecond
	lockSampleEvery = 20 * time.Millisecond
	memoryEvery     = 100 * time.Millisecond
	pageEvery       = 100 * time.Millisecond
	phaseBrowse     = "browse" // the tracer leaves these statements out
)

// poolWatch samples the pool until stop.
type poolWatch struct {
	pool          *pgxpool.Pool
	own           *pgxpool.Pool // nil without viewers
	cancel        context.CancelFunc
	scanning      sync.RWMutex // held to read a page or take a sample
	wg            sync.WaitGroup
	waits         int64
	waited        time.Duration
	samples, full int
	lockWait      time.Duration // of all sessions
	postgresPeak  int64
	cost          PoolCost
	errs          [3]error
}

func (b *bench) watchPool(ctx context.Context, folderID int) (*poolWatch, error) {
	stat := b.pool.Stat()
	w := &poolWatch{pool: b.pool, waits: stat.EmptyAcquireCount(), waited: stat.EmptyAcquireWaitTime(),
		cost: PoolCost{Connections: stat.MaxConns()}}
	if b.cfg.Browse {
		cfg := b.dbCfg.Copy()
		cfg.MaxConns = 2
		var err error
		if w.own, err = openBenchPool(ctx, cfg); err != nil {
			return nil, err
		}
	}
	ctx, w.cancel = context.WithCancel(ctx)
	w.wg.Go(func() { w.sample(ctx) })
	if b.cfg.PostgresCPUStat != "" {
		w.wg.Go(func() { w.samplePostgres(ctx, b.cfg.PostgresCPUStat) })
	}
	if b.second != nil {
		w.wg.Go(func() { w.lockWait, w.errs[2] = sampleLocks(ctx, b.control) })
	}
	if w.own != nil {
		w.wg.Go(func() { w.cost.PagesMS, w.errs[0] = w.readPages(ctx, w.pool, folderID) })
		w.wg.Go(func() { w.cost.OwnPagesMS, w.errs[1] = w.readPages(ctx, w.own, folderID) })
	}
	return w, nil
}

// add counts another server's pool as well: its waits, and the fuller one.
func (c *PoolCost) add(other *PoolCost) {
	c.Busiest, c.FullPercent = max(c.Busiest, other.Busiest), max(c.FullPercent, other.FullPercent)
	c.Waits, c.WaitMS = c.Waits+other.Waits, c.WaitMS+other.WaitMS
}

func (w *poolWatch) sample(ctx context.Context) {
	ticker := time.NewTicker(poolSampleEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.scanning.RLock()
			used := w.pool.Stat().AcquiredConns()
			w.scanning.RUnlock()
			w.samples++
			w.cost.Busiest = max(w.cost.Busiest, used)
			if used >= w.cost.Connections {
				w.full++
			}
		}
	}
}

// samplePostgres keeps the most memory PostgreSQL held at any look.
func (w *poolWatch) samplePostgres(ctx context.Context, cpuStat string) {
	for {
		w.scanning.RLock()
		w.postgresPeak = max(w.postgresPeak, cgroupMemory(cpuStat))
		w.scanning.RUnlock()
		if sleepContext(ctx, memoryEvery) != nil {
			return
		}
	}
}

// between runs what happens between two scans of a pass. It starts when no page
// is being read any more, and nothing is read or sampled until it ends.
func (w *poolWatch) between(run func() error) error {
	w.scanning.Lock()
	defer w.scanning.Unlock()
	return run()
}

func (w *poolWatch) stop() (*PoolCost, error) {
	w.cancel()
	w.wg.Wait()
	if w.own != nil {
		w.own.Close()
	}
	stat := w.pool.Stat()
	w.cost.Waits, w.cost.WaitMS = stat.EmptyAcquireCount()-w.waits, (stat.EmptyAcquireWaitTime()-w.waited).Seconds()*1000
	w.cost.FullPercent = 100 * float64(w.full) / float64(max(w.samples, 1))
	for _, err := range w.errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("watch the database during the scan: %w", err)
		}
	}
	return &w.cost, nil
}

// sampleLocks adds up how long the sessions of this database wait for locks,
// from how many wait at each look.
func sampleLocks(ctx context.Context, pool *pgxpool.Pool) (time.Duration, error) {
	var waited time.Duration
	for before := time.Now(); ; {
		if err := sleepContext(ctx, lockSampleEvery); err != nil {
			return waited, err
		}
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			return waited, cmp.Or(ctx.Err(), err)
		}
		now := time.Now()
		waited += time.Duration(waiting) * now.Sub(before)
		before = now
	}
}

// readPages reads one page after another while a scan runs and returns how long
// each took, and why it stopped: the end of ctx, or a page that failed.
func (w *poolWatch) readPages(ctx context.Context, pool *pgxpool.Pool, folderID int) ([]float64, error) {
	ctx = context.WithValue(ctx, phaseKey{}, phaseBrowse)
	browse, items := catalog.NewBrowseRepository(pool), catalog.NewItemRepository(pool)
	var took []float64
	for {
		w.scanning.RLock()
		start := time.Now()
		err := readPage(ctx, browse, items, folderID)
		elapsed := time.Since(start)
		w.scanning.RUnlock()
		if err != nil {
			return took, cmp.Or(ctx.Err(), err)
		}
		took = append(took, float64(elapsed.Microseconds())/1000)
		if err := sleepContext(ctx, pageEvery); err != nil {
			return took, err
		}
	}
}

// readPage reads what a library page and six title pages read: the newest
// titles with their count, those titles in full, then six by themselves.
func readPage(ctx context.Context, browse *catalog.BrowseRepository, items *catalog.ItemRepository, folderID int) error {
	page, err := browse.Browse(ctx, catalog.BrowseFilters{LibraryID: folderID, Sort: "recently_added", Order: "desc", Limit: 30})
	if err != nil || len(page.Items) == 0 {
		return err
	}
	ids := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.ContentID)
	}
	if _, err := items.GetByIDs(ctx, ids); err != nil {
		return err
	}
	for _, id := range ids[:min(6, len(ids))] {
		// Matching can replace a title between two reads.
		if _, err := items.GetByID(ctx, id); err != nil && !errors.Is(err, catalog.ErrItemNotFound) {
			return err
		}
	}
	return nil
}

// slowest returns the value that share of the values stay below.
func slowest(values []float64, share float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(values))
	return sorted[min(int(share*float64(len(sorted))), len(sorted)-1)]
}
