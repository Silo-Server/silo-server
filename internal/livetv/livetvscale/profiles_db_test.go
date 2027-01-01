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

// TestLineupProfilesDB measures what many profiles' lineups cost with as many
// enabled live channels as SILO_TV_SCALE_CHANNELS names, a tenth of them
// rated above PG-13: one profile's first read on a cold server and the heap
// its lineup keeps; then 8 and 50 profiles (every fourth with a PG-13
// ceiling) reading their first page at once, twice, with the heap the cache
// keeps after.
func TestLineupProfilesDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			scopes := seedProfilesLineup(t, h, n, 50)
			heap := func() uint64 {
				var m runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&m)
				return m.HeapAlloc
			}
			read := func(projector *tv.Projector, scope access.Scope) (time.Duration, error) {
				started := time.Now()
				_, _, _, _, err := projector.VisibleChannelPage(ctx, scope, tv.ChannelQuery{}, tv.ListPosition{}, 50)
				return time.Since(started), err
			}

			before := heap()
			one := tv.NewProjector(tv.NewRepository(h.pool))
			one.EnableLineupCache()
			took, err := read(one, scopes[0])
			if err != nil {
				t.Fatal(err)
			}
			kept := heap() - before
			again, _ := read(one, scopes[0])
			t.Logf("| %d | 1 profile | first read %v | next read %v | heap kept %.1f MiB |", n, took.Round(time.Millisecond),
				again.Round(time.Microsecond), float64(kept)/(1<<20))
			// Another profile, and one with a ceiling, once the server has
			// read the first: what a profile's first read costs on a warm
			// server, and what each keeps.
			for _, scope := range []access.Scope{scopes[1], scopes[3]} {
				before := heap()
				took, err := read(one, scope)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("| %d | next profile (ceiling %q) | first read %v | heap kept %.2f MiB |", n, scope.MaxContentRating,
					took.Round(time.Microsecond), float64(int64(heap())-int64(before))/(1<<20))
			}
			one = nil
			_ = one

			for _, profiles := range []int{8, 50} {
				before := heap()
				projector := tv.NewProjector(tv.NewRepository(h.pool))
				projector.EnableLineupCache()
				for round := range 2 {
					var mu sync.Mutex
					var took []time.Duration
					var wg sync.WaitGroup
					started := time.Now()
					for _, scope := range scopes[:profiles] {
						wg.Go(func() {
							d, err := read(projector, scope)
							if err != nil {
								t.Error(err)
							}
							mu.Lock()
							took = append(took, d)
							mu.Unlock()
						})
					}
					wg.Wait()
					wall := time.Since(started)
					slices.Sort(took)
					t.Logf("| %d | %d profiles | round %d | wall %v | p50 %v | max %v |", n, profiles, round+1, wall.Round(time.Millisecond),
						took[len(took)/2].Round(time.Microsecond), took[len(took)-1].Round(time.Millisecond))
				}
				t.Logf("| %d | %d profiles | heap kept %.1f MiB |", n, profiles, float64(heap()-before)/(1<<20))
				runtime.KeepAlive(projector)
			}
		})
	}
}

// seedProfilesLineup writes n enabled live channels of one source, a tenth
// rated TV-MA, and the profiles to read them: every fourth with a PG-13
// ceiling.
func seedProfilesLineup(t *testing.T, h *harness, n, profiles int) []access.Scope {
	t.Helper()
	ctx := context.Background()
	source := h.prefix + "profiles"
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name, enabled) VALUES ($1, 'playlist', $1, true)`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, enabled, present, source_group, content_rating)
		SELECT $1 || n, $1, 'loc:' || n,
			(ARRAY['UK','US','DE','FR'])[1 + n % 4] || ' | ' || (ARRAY['News','Sport','Movies','Kids','Music'])[1 + n / 5 % 5] || ' ' || n,
			n::text, true, true, 'Group ' || (n % 1999), CASE WHEN n % 10 = 0 THEN 'TV-MA' ELSE '' END
		FROM generate_series(1, $2) AS n`, source, n); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	var userID int
	if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"profiles").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	scopes := make([]access.Scope, profiles)
	for i := range scopes {
		scopes[i] = access.Scope{UserID: userID, ProfileID: fmt.Sprintf("%sprofile-%d", h.prefix, i)}
		if i%4 == 3 {
			scopes[i].MaturityLimits = access.MaturityLimits{MaxContentRating: "PG-13"}
		}
		if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, scopes[i].ProfileID, userID); err != nil {
			t.Fatal(err)
		}
	}
	return scopes
}
