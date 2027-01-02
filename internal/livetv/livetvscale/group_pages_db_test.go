package livetvscale

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestViewerGroupPagesDB measures what browsing one large group costs a
// viewer, with as many enabled live channels as SILO_TV_SCALE_CHANNELS
// names: two in five in one group, the rest spread over 1,999 more. With
// the lineup cache warm, one viewer reads each kind of request in turn, and
// the test reports each kind's median time and the bytes it allocated per
// request: the group list, a page of 500 of the large group's channel list,
// a guide page of 25 of it far down, and an On Now page of 50.
func TestViewerGroupPagesDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			source := h.prefix + "group-pages"
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'playlist', $1, true)`, source); err != nil {
				t.Fatal(err)
			}
			big := n * 2 / 5
			if _, err := h.pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, enabled, present, source_group)
				SELECT $1 || n, $1, 'loc:' || n, 'Channel ' || n, n::text, true, true,
					CASE WHEN n % 5 < 2 THEN 'Big group' ELSE 'Group ' || (n % 1999) END
				FROM generate_series(1, $2) AS n`, source, n); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
			var userID int
			if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"pages").Scan(&userID); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
			scope := access.Scope{UserID: userID, ProfileID: h.prefix + "pages-profile"}
			if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, scope.ProfileID, userID); err != nil {
				t.Fatal(err)
			}
			projector := tv.NewProjector(tv.NewRepository(h.pool))
			projector.EnableLineupCache()
			now := time.Now().UTC()
			query := tv.ChannelQuery{Group: "Big group"}
			deep := big - 100
			steps := []struct {
				name string
				read func() error
			}{
				{"group list", func() error {
					groups, _, err := projector.VisibleGroups(ctx, scope)
					if err == nil && (len(groups) != 2000 || !slices.ContainsFunc(groups, func(g tv.VisibleGroup) bool { return g.Name == "Big group" && g.Channels == big })) {
						err = fmt.Errorf("%d groups, want 2,000 with Big group of %d", len(groups), big)
					}
					return err
				}},
				{"channel list page of 500", func() error { return readChannelPage(ctx, projector, scope, query, 500, 500) }},
				{"guide page of 25, far down", func() error {
					page, err := projector.GuidePage(ctx, scope, tv.GuideQuery{ChannelQuery: query, Offset: deep, Limit: 25, From: now, To: now.Add(3 * time.Hour)})
					if err == nil && (page.Channels != big || len(page.Rows) != 25) {
						err = fmt.Errorf("guide page: %d rows of %d", len(page.Rows), page.Channels)
					}
					return err
				}},
				{"On Now page of 50", func() error {
					_, err := projector.OnNow(ctx, scope, tv.OnNowQuery{ChannelQuery: query, Limit: 50, At: now})
					return err
				}},
			}
			// What the cached lineup keeps: the heap after a collection, with
			// the lineup cached and then with its group index built too.
			retained := func() uint64 {
				var m runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&m)
				return m.HeapAlloc
			}
			empty := retained()
			if _, _, err := projector.VisibleChannels(ctx, scope, tv.ChannelQuery{}); err != nil { // warm the cache
				t.Fatal(err)
			}
			cached := retained()
			if _, _, err := projector.VisibleGroups(ctx, scope); err != nil {
				t.Fatal(err)
			}
			indexed := retained()
			t.Logf("| %d | retained: cached lineup %.1f MiB, with its groups %.1f MiB |", n,
				float64(cached-empty)/(1<<20), float64(indexed-empty)/(1<<20))
			const reads = 20
			for _, step := range steps {
				if err := step.read(); err != nil { // the first may build an index
					t.Fatal(err)
				}
				var took []time.Duration
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range reads {
					started := time.Now()
					if err := step.read(); err != nil {
						t.Fatal(err)
					}
					took = append(took, time.Since(started))
				}
				runtime.ReadMemStats(&after)
				slices.Sort(took)
				t.Logf("| %d | %d in the group | %s | p50 %v | %.1f KiB a request |", n, big, step.name,
					took[len(took)/2].Round(10*time.Microsecond), float64(after.TotalAlloc-before.TotalAlloc)/reads/1024)
			}
		})
	}
}
