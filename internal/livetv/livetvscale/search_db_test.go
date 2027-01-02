package livetvscale

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestViewerSearchDB measures channel search with as many enabled live
// channels as SILO_TV_SCALE_CHANNELS names, named from a small vocabulary as
// a large list's are: what building a lineup's search index costs in time
// and in memory kept, and a first page of 50 for searches of 1, 3 and 10
// characters and for opening a page around a channel, with 1 viewer and
// with 8 at once, each a profile of its own.
func TestViewerSearchDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			source, scopes := seedSearchLineup(t, h, n)
			projector := tv.NewProjector(tv.NewRepository(h.pool))
			projector.EnableLineupCache()
			read := func(scope access.Scope, query tv.ChannelQuery, at tv.ListPosition) error {
				_, _, _, _, err := projector.VisibleChannelPage(ctx, scope, query, at, 50)
				return err
			}

			// The index: a cached lineup, then its first search.
			heap := func() uint64 {
				var m runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&m)
				return m.HeapAlloc
			}
			if err := read(scopes[0], tv.ChannelQuery{}, tv.ListPosition{}); err != nil {
				t.Fatal(err)
			}
			before := heap()
			started := time.Now()
			if err := read(scopes[0], tv.ChannelQuery{Search: "zz"}, tv.ListPosition{}); err != nil {
				t.Fatal(err)
			}
			first := time.Since(started)
			kept := heap() - before
			started = time.Now()
			_ = read(scopes[0], tv.ChannelQuery{Search: "zz"}, tv.ListPosition{})
			again := time.Since(started)
			t.Logf("| %d | index: built in %v (first search %v, next %v), kept %.1f MiB |", n,
				(first - again).Round(time.Millisecond), first.Round(time.Millisecond), again.Round(time.Microsecond), float64(kept)/(1<<20))
			// What a snapshot of the programs on air costs to read: the
			// statement the projector reads it with (Repository.onAir).
			started = time.Now()
			var onAir int
			if err := h.pool.QueryRow(ctx, `
				SELECT count(*) FROM (SELECT id FROM tv_channels WHERE source_id = $1) AS c
				CROSS JOIN LATERAL (
					SELECT title, rating, origin, file_id, end_at FROM tv_epg_programs
					WHERE channel_id = c.id AND start_at <= now() ORDER BY start_at DESC LIMIT 1) p
				WHERE p.end_at > now() AND p.origin <> 'placeholder'`, source).Scan(&onAir); err != nil {
				t.Fatal(err)
			}
			t.Logf("| %d | programs on air: %d, read in %v |", n, onAir, time.Since(started).Round(time.Millisecond))
			// When a search on a new lineup finds channels by program: the
			// first search answers by names alone past a short wait, and the
			// snapshot of what is on air is read meanwhile.
			started = time.Now()
			for {
				channels, _, _, _, err := projector.VisibleChannelPage(ctx, scopes[0], tv.ChannelQuery{Search: "kitchen"}, tv.ListPosition{}, 50)
				if err != nil {
					t.Fatal(err)
				}
				if len(channels) > 0 && channels[0].Match != nil && channels[0].Match.Program {
					break
				}
				if time.Since(started) > time.Minute {
					t.Fatal("no channel found by program within a minute")
				}
				time.Sleep(10 * time.Millisecond) //nolint:forbidigo // a wait on observable state: the snapshot is read in the background
			}
			t.Logf("| %d | found by program %v after the first search |", n, time.Since(started).Round(time.Millisecond))

			steps := []struct {
				name  string
				query tv.ChannelQuery
				at    tv.ListPosition
			}{
				{"1 character", tv.ChannelQuery{Search: "s"}, tv.ListPosition{}},
				{"3 characters", tv.ChannelQuery{Search: "spo"}, tv.ListPosition{}},
				{"10 characters", tv.ChannelQuery{Search: "drama plus"}, tv.ListPosition{}},
				{"10 characters, a page far down", tv.ChannelQuery{Search: "drama plus"}, tv.ListPosition{Offset: 1000}},
				{"a program's title", tv.ChannelQuery{Search: "kitchen"}, tv.ListPosition{}},
				{"a program's title, two words", tv.ChannelQuery{Search: "great quiz"}, tv.ListPosition{}},
				{"names and titles", tv.ChannelQuery{Search: "news"}, tv.ListPosition{}},
				{"around a channel", tv.ChannelQuery{}, tv.ListPosition{Around: source + strconv.Itoa(n*3/4)}},
				{"around a channel, in a search", tv.ChannelQuery{Search: "uk"}, tv.ListPosition{Around: source + strconv.Itoa(n*3/4)}},
				{"at a number", tv.ChannelQuery{}, tv.ListPosition{FromNumber: strconv.Itoa(n / 2)}},
			}
			for _, viewers := range []int{1, 8} {
				for v := range viewers { // each viewer's lineup and index, built
					if err := read(scopes[v], tv.ChannelQuery{Search: "zz"}, tv.ListPosition{}); err != nil {
						t.Fatal(err)
					}
				}
				for _, step := range steps {
					const reads = 20
					var mu sync.Mutex
					var took, firsts []time.Duration
					var alloc runtime.MemStats
					runtime.ReadMemStats(&alloc)
					allocBefore := alloc.TotalAlloc
					var wg sync.WaitGroup
					for v := range viewers {
						wg.Go(func() {
							for r := range reads {
								started := time.Now()
								if err := read(scopes[v], step.query, step.at); err != nil {
									t.Error(err)
								}
								mu.Lock()
								if r == 0 {
									firsts = append(firsts, time.Since(started))
								} else {
									took = append(took, time.Since(started))
								}
								mu.Unlock()
							}
						})
					}
					wg.Wait()
					runtime.ReadMemStats(&alloc)
					slices.Sort(took)
					slices.Sort(firsts)
					t.Logf("| %d | %d viewers | %s | first read p50 %v, max %v | repeats p50 %v, max %v | %.1f KiB a request |", n, viewers, step.name,
						firsts[len(firsts)/2].Round(10*time.Microsecond), firsts[len(firsts)-1].Round(10*time.Microsecond),
						took[len(took)/2].Round(10*time.Microsecond), took[len(took)-1].Round(10*time.Microsecond),
						float64(alloc.TotalAlloc-allocBefore)/float64(len(took)+len(firsts))/1024)
				}
			}
		})
	}
}

// seedSearchLineup writes n enabled live channels of one source, named
// from a small vocabulary, and 8 profiles to read them; it returns the
// source and the profiles' scopes.
func seedSearchLineup(t *testing.T, h *harness, n int) (string, []access.Scope) {
	t.Helper()
	ctx := context.Background()
	source := h.prefix + "search"
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'playlist', $1, true)`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, enabled, present, source_group)
		SELECT $1 || n, $1, 'loc:' || n,
			(ARRAY['UK','US','DE','FR','ES','IT'])[1 + n % 6] || ' | ' ||
			(ARRAY['News','Sport','Movies','Kids','Music','Docs','Drama','Comedy'])[1 + n / 7 % 8] || ' ' ||
			(ARRAY['One','Two','Plus','Max','Live','HD','Extra'])[1 + n / 3 % 7] || ' ' || n,
			n::text, true, true, 'Group ' || (n % 1999)
		FROM generate_series(1, $2) AS n`, source, n); err != nil {
		t.Fatal(err)
	}
	// Three programs a channel, the one on air between one that has ended
	// and the next, with titles from a vocabulary of their own: a search of
	// a title's words finds channels by program alone, one of "news" by
	// both.
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin)
		SELECT $1 || n || '-' || k, $1 || n, now() + (k * 60 - 80) * interval '1 minute', now() + (k * 60 - 20) * interval '1 minute',
			(ARRAY['Evening','Morning','World','Local','Great'])[1 + (n + k) % 5] || ' ' ||
			(ARRAY['News','Kitchen','Match','Journey','Report','Quiz'])[1 + (n / 5 + k) % 6] || ' ' || (n % 97),
			'xmltv'
		FROM generate_series(1, $2) AS n, generate_series(0, 2) AS k`, source, n); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	var userID int
	if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"search").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	scopes := make([]access.Scope, 8)
	for i := range scopes {
		scopes[i] = access.Scope{UserID: userID, ProfileID: fmt.Sprintf("%ssearch-%d", h.prefix, i)}
		if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, scopes[i].ProfileID, userID); err != nil {
			t.Fatal(err)
		}
	}
	return source, scopes
}
