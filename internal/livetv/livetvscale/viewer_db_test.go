package livetvscale

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestViewerLineupDB times one viewer's lineup read with as many enabled
// live channels as SILO_TV_SCALE_CHANNELS names, the channels written
// straight into the tables: what every page of the channel list, the guide
// and On Now pays before it cuts its page. Run it with -cpuprofile to see
// where the time goes.
func TestViewerLineupDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			source := h.prefix + "viewer-source"
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'playlist', $1, true)`, source); err != nil {
				t.Fatal(err)
			}
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, enabled, present)
				SELECT $1 || n, $1, 'loc:' || n, 'Channel ' || n, n::text, true, true FROM generate_series(1, $2) AS n`, source, n); err != nil {
				t.Fatal(err)
			}
			restore := tv.SetLiveChannelsOffered(func(context.Context) bool { return true })
			t.Cleanup(restore)
			var userID int
			if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"viewer").Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
			scope := access.Scope{UserID: userID, ProfileID: h.prefix + "profile"}
			if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, scope.ProfileID, userID); err != nil {
				t.Fatal(err)
			}
			projector := tv.NewProjector(tv.NewRepository(h.pool))
			const reads = 10
			started := time.Now()
			for range reads {
				channels, _, err := projector.VisibleChannels(ctx, scope, tv.ChannelQuery{})
				if err != nil || len(channels) < n {
					t.Fatalf("%d channels, %v", len(channels), err)
				}
			}
			t.Logf("%d enabled channels: %v a lineup read", n, time.Since(started)/reads)
		})
	}
}

// scaleGroups is how many groups the page-load measurement spreads its
// channels over: a large provider's list has a few thousand.
const scaleGroups = 2000

// TestViewerPageLoadsDB measures what viewers' page loads cost with as many
// enabled live channels as SILO_TV_SCALE_CHANNELS names, in 2,000 groups,
// with the lineup cache off and on: each viewer, a profile of its own, reads
// every page of the channel list (500 a page), four guide pages and an On
// Now page, with 1 and 8 viewers at once. Then, timed apart, it browses one
// group: the group list, the group's channel list and a guide page of it.
func TestViewerPageLoadsDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			source := h.prefix + "loads-source"
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'playlist', $1, true)`, source); err != nil {
				t.Fatal(err)
			}
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, enabled, present, source_group)
				SELECT $1 || n, $1, 'loc:' || n, 'Channel ' || n, n::text, true, true, 'Group ' || (n % $3)
				FROM generate_series(1, $2) AS n`, source, n, scaleGroups); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
			var userID int
			if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"loads").Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
			scopes := make([]access.Scope, 8)
			for i := range scopes {
				scopes[i] = access.Scope{UserID: userID, ProfileID: fmt.Sprintf("%sprofile-%d", h.prefix, i)}
				if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, scopes[i].ProfileID, userID); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			modes := []bool{false, true}
			if os.Getenv("SILO_TV_SCALE_CACHED_ONLY") != "" {
				// The uncached reads take minutes at 100,000 channels.
				modes = []bool{true}
			}
			for _, cached := range modes {
				for _, viewers := range []int{1, 8} {
					projector := tv.NewProjector(tv.NewRepository(h.pool))
					if cached {
						projector.EnableLineupCache()
					}
					var mu sync.Mutex
					var latencies, browse []time.Duration
					timedInto := func(into *[]time.Duration, f func() error) {
						started := time.Now()
						if err := f(); err != nil {
							t.Error(err)
						}
						mu.Lock()
						*into = append(*into, time.Since(started))
						mu.Unlock()
					}
					timed := func(f func() error) { timedInto(&latencies, f) }
					runtime.GC()
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					started := time.Now()
					var wg sync.WaitGroup
					for v := range viewers {
						scope := scopes[v]
						wg.Go(func() {
							for page := 0; page*500 < n; page++ {
								timed(func() error { _, _, err := projector.VisibleChannels(ctx, scope, tv.ChannelQuery{}); return err })
							}
							for page := range 4 {
								timed(func() error {
									_, err := projector.GuidePage(ctx, scope, tv.GuideQuery{Offset: page * 25, Limit: 25, From: now, To: now.Add(3 * time.Hour)})
									return err
								})
							}
							timed(func() error { _, err := projector.OnNow(ctx, scope, tv.OnNowQuery{Limit: 50, At: now}); return err })
						})
					}
					wg.Wait()
					wall := time.Since(started)
					runtime.ReadMemStats(&after)
					// One group, as a viewer browses it after the page load.
					var browseWG sync.WaitGroup
					for v := range viewers {
						scope := scopes[v]
						browseWG.Go(func() {
							var group string
							timedInto(&browse, func() error {
								groups, _, err := projector.VisibleGroups(ctx, scope)
								if err == nil && len(groups) != min(n, scaleGroups) {
									err = fmt.Errorf("%d groups, want %d", len(groups), min(n, scaleGroups))
								}
								if err == nil {
									group = groups[len(groups)/2].Name
								}
								return err
							})
							query := tv.ChannelQuery{Group: group}
							timedInto(&browse, func() error { _, _, err := projector.VisibleChannels(ctx, scope, query); return err })
							timedInto(&browse, func() error {
								_, err := projector.GuidePage(ctx, scope, tv.GuideQuery{ChannelQuery: query, Limit: 25, From: now, To: now.Add(3 * time.Hour)})
								return err
							})
						})
					}
					browseWG.Wait()
					slices.Sort(browse)
					slices.Sort(latencies)
					pct := func(p float64) time.Duration { return latencies[int(float64(len(latencies)-1)*p)] }
					t.Logf("| %d | cache %t | %d viewers | %d requests | wall %.2f s | p50 %v | p95 %v | max %v | allocated %.0f MiB |",
						n, cached, viewers, len(latencies), wall.Seconds(), pct(0.5).Round(time.Millisecond), pct(0.95).Round(time.Millisecond),
						latencies[len(latencies)-1].Round(time.Millisecond), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
					t.Logf("| %d | cache %t | %d viewers | browse one group: %d requests | p50 %v | max %v |", n, cached, viewers, len(browse),
						browse[len(browse)/2].Round(time.Millisecond), browse[len(browse)-1].Round(time.Millisecond))
				}
			}
		})
	}
}
