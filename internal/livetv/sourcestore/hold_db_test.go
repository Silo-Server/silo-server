package sourcestore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// keysOf is n channel keys, from on.
func keysOf(from, n int) []string {
	keys := make([]string, n)
	for i := range n {
		keys[i] = fmt.Sprintf("%03d", from+i)
	}
	return keys
}

// heldAs is what a held refresh is expected to say.
type heldAs struct {
	code                    string
	from, to, absent, added int
}

// heldTo applies lineup and expects it held as want says, with the source
// keeping its channels, and answers the hold.
func (f *storeFixture) heldTo(src livetv.Source, lineup livetv.Lineup, want heldAs) livetv.HeldError {
	f.t.Helper()
	_, err := f.store.ApplyLineup(context.Background(), src.ID, src.ConfigGeneration, lineup)
	held, ok := errors.AsType[*livetv.HeldError](err)
	if !ok || (heldAs{held.Code, held.From, held.To, held.Absent, held.New}) != want {
		f.t.Fatalf("refresh of %d channels: %v (%+v); want it held as %+v", len(lineup.Channels), err, held, want)
	}
	got, err := f.store.GetSource(context.Background(), src.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if got.Status != livetv.SourceHeld || got.StatusCode != want.code || got.Held == nil || got.Held.Listed != want.to ||
		got.Held.Absent != want.absent || got.Held.New != want.added || !got.Held.Since.Equal(held.Since) || got.PresentCount != want.from {
		f.t.Fatalf("held source: status %s/%s held %+v, %d present; want held as %+v", got.Status, got.StatusCode, got.Held,
			got.PresentCount, want)
	}
	return *held
}

// shrank is a hold of a lineup that is part of the source's: the rest goes
// absent, nothing is new.
func shrank(from, to int) heldAs {
	return heldAs{code: livetv.HeldShrank, from: from, to: to, absent: from - to}
}

// applied applies lineup, forced or not, and expects it applied, the source
// ok and its hold cleared.
func (f *storeFixture) applied(src livetv.Source, lineup livetv.Lineup, present int, force ...bool) {
	f.t.Helper()
	if _, _, err := f.store.ApplyLineupReturning(context.Background(), src.ID, src.ConfigGeneration, lineup, len(force) > 0 && force[0]); err != nil {
		f.t.Fatalf("refresh of %d channels: %v; want it applied", len(lineup.Channels), err)
	}
	got, err := f.store.GetSource(context.Background(), src.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if got.Status != livetv.SourceOK || got.Held != nil || got.PresentCount != present {
		f.t.Fatalf("after the refresh: status %s held %+v, %d present; want ok, %d present", got.Status, got.Held, got.PresentCount, present)
	}
}

// A refresh that would mark most of a large source's channels absent (a
// list that shrank by 90 %, an empty one) is held: nothing is applied and
// the source says so. A later refresh back within bounds is applied and
// clears the hold.
func TestARefreshThatShrinksALineupIsHeldUntilItRecoversDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("shrinks")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
	f.heldTo(src, livetv.Lineup{}, shrank(200, 0))
	// Back within bounds: a few gone, a few new.
	f.applied(src, lineupOf(keysOf(10, 200)...), 200)
}

// A small source is never held: a list of a few dozen channels may change
// whole.
func TestASmallSourceIsNeverHeldDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("small")
	f.applied(src, lineupOf(keysOf(0, 40)...), 40)
	f.applied(src, lineupOf(keysOf(0, 2)...), 2)
}

// A held refresh changes nothing a viewer sees: no channel goes absent or
// is told of, no channel's last sighting moves (the absent-for-a-week clock
// of a shared guide id does not start), no number changes, and the source
// keeps its revision.
func TestAHeldRefreshChangesNothingViewersSeeDB(t *testing.T) {
	f := newStoreFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.store.now = func() time.Time { return now }
	src := f.playlist("untouched")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	if _, err := f.store.SwitchSourceChannels(context.Background(), src.ID, livetv.ChannelSwitch{Enabled: true, Groups: []string{"News"}}); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		rows, err := f.pool.Query(context.Background(), `SELECT id, present, enabled, number, last_seen_at, revision FROM tv_channels
			WHERE source_id = $1 ORDER BY id`, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []any
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		var revision int64
		if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM tv_sources WHERE id = $1`, src.ID).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(revision, out)
	}
	before := snapshot()
	told := 0
	f.store.ChannelsChanged = func(context.Context, []string) { told++ }
	f.store.SourceChanged = func(context.Context, string) { told++ }
	now = now.Add(time.Hour)
	f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
	if after := snapshot(); after != before || told != 0 {
		t.Errorf("a held refresh changed the channels (%t) or told viewers %d times", after != before, told)
	}
}

// An administrator applies a held refresh by forcing one: what that refresh
// reads is applied, and the gate is back for the next.
func TestAForcedRefreshIsAppliedOnceDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("forced")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
	f.applied(src, lineupOf(keysOf(0, 20)...), 20, true)
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
}

// Nothing applies a held refresh on its own: the same short list read
// twice a day for four days stays held, since the first. The hold is
// reported (logged) when it starts and on the first refresh of each day it
// lasts, not on every refresh.
func TestAHeldLineupStaysHeldDB(t *testing.T) {
	f := newStoreFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	f.store.now = func() time.Time { return now }
	src := f.playlist("stays")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	first := now
	var reported []bool
	for range 8 {
		held := f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
		if !held.Since.Equal(first) {
			t.Fatalf("held since %s; want %s, the first hold", held.Since, first)
		}
		reported = append(reported, held.Report)
		now = now.Add(12 * time.Hour)
	}
	if want := []bool{true, false, true, false, true, false, true, false}; fmt.Sprint(reported) != fmt.Sprint(want) {
		t.Errorf("reported %v; want %v: when the hold starts, then once a day", reported, want)
	}
	// A different short list is the same hold.
	if held := f.heldTo(src, lineupOf(keysOf(1000, 20)...), heldAs{livetv.HeldShrank, 200, 20, 200, 20}); !held.Since.Equal(first) {
		t.Errorf("a different short list held since %s; want %s", held.Since, first)
	}
}

// A list whose channels all changed identity (every present key gone, as
// many new ones or more: a provider that reissued its ids, another
// account's list) is held as rekeyed, with what would go and what would be
// new; one with fewer new channels than it drops is a shorter list.
func TestARekeyedLineupIsHeldAsSuchDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("rekeyed")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	f.heldTo(src, lineupOf(keysOf(1000, 250)...), heldAs{livetv.HeldRekeyed, 200, 250, 200, 250})
	f.heldTo(src, lineupOf(keysOf(1000, 200)...), heldAs{livetv.HeldRekeyed, 200, 200, 200, 200})
	f.heldTo(src, lineupOf(keysOf(1000, 199)...), heldAs{livetv.HeldShrank, 200, 199, 200, 199})
	// One kept channel is not a change of identity.
	f.heldTo(src, lineupOf(append(keysOf(0, 1), keysOf(1000, 300)...)...), heldAs{livetv.HeldShrank, 200, 301, 199, 300})
}

// auditedContext is an administrator's request to path, as the audit log
// reads it.
func auditedContext(path string) (context.Context, *auditmutation.LogContext) {
	r := httptest.NewRequest(http.MethodPost, path+"?force=true", nil)
	lc := &auditmutation.LogContext{Request: r, Started: time.Now()}
	var ctx context.Context
	clientip.Middleware(clientip.NewResolver(nil))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context() //nolint:fatcontext // captures the one request context the middleware builds
	})).ServeHTTP(httptest.NewRecorder(), r)
	return auditmutation.SetLogContext(ctx, lc), lc
}

// Every forced refresh an administrator asks for is in the audit log, and
// is published to the audit stream once written: the same request twice is
// two rows.
func TestAForcedRefreshIsAuditedEachTimeDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("audited")
	ctx, lc := auditedContext("/api/v2/admin/tv/sources/" + src.ID + "/refresh")
	for range 2 {
		if err := f.store.RecordForcedRefresh(ctx, src.ID); err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM activity_log WHERE action = $1 AND target_id = $2`,
		auditmutation.ActionTVSourceRefreshForced, src.ID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || len(lc.Committed) != 2 {
		t.Fatalf("%d audit rows, %d committed; want 2 of each", rows, len(lc.Committed))
	}
	if err := f.store.RecordForcedRefresh(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a source that is not there: %v; want ErrNotFound", err)
	}
}

// A source whose address an administrator changed expects a different list:
// its first refresh after the change is not held, and the gate is back
// under the new address. An edit that keeps the address keeps the gate.
func TestTheFirstRefreshAfterAnAddressChangeIsNotHeldDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("moved")
	f.applied(src, lineupOf(keysOf(0, 200)...), 200)
	src = f.edit(src, livetv.SourceEdit{Name: new(f.prefix + "moved again")})
	f.heldTo(src, lineupOf(keysOf(0, 20)...), shrank(200, 20))
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/other-account/list")}}}
	src = f.edit(src, livetv.SourceEdit{Config: &config})
	f.applied(src, lineupOf(keysOf(500, 200)...), 200)
	// Applied under the new address, the gate is back.
	f.heldTo(src, lineupOf(keysOf(500, 20)...), shrank(200, 20))
}
