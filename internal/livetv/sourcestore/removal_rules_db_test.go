package sourcestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// clockStopped reports whether the source's removal clock is stopped.
func (r *removal) clockStopped() bool {
	r.f.t.Helper()
	return r.f.count(`SELECT count(*) FROM tv_sources WHERE id = $1 AND removal_clock_at IS NULL`, r.src.ID) == 1
}

// clock is the source's removal clock, in seconds.
func (r *removal) clock() int64 {
	r.f.t.Helper()
	var clock int64
	if err := r.f.pool.QueryRow(context.Background(), `SELECT removal_clock FROM tv_sources WHERE id = $1`, r.src.ID).Scan(&clock); err != nil {
		r.f.t.Fatal(err)
	}
	return clock
}

// restore leaves the source as a backup restore does (backup.InterruptWork
// and the backup leaving out every address): no addresses, its removal
// clock stopped, and its absent channels' count started again.
func (r *removal) restore() {
	r.f.t.Helper()
	r.f.exec(`DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, r.src.ID)
	r.f.exec(`UPDATE tv_sources SET removal_clock_at = NULL WHERE id = $1`, r.src.ID)
	r.f.exec(`UPDATE tv_channels c SET absent_clock = s.removal_clock, absent_from_refresh = s.counted_refreshes + 1 FROM tv_sources s
		WHERE s.id = c.source_id AND s.id = $1 AND NOT c.present`, r.src.ID)
}

// TestChangingHowTheSourceIsCountedStopsTheClockDB pins that an edit of
// what the count depends on (the refresh interval, the window, whether the
// source changes heavily) stops the clock, as an address change does: time
// before the edit is never counted under the edited settings.
func TestChangingHowTheSourceIsCountedStopsTheClockDB(t *testing.T) {
	daily, manual, two := 24*time.Hour, time.Duration(0), 2
	for name, edit := range map[string]livetv.SourceEdit{
		"interval raised": {RefreshInterval: &daily},
		"interval manual": {RefreshInterval: &manual},
		"window":          {RemoveUnlistedAfterDays: &two},
		"changes heavily": {ChangesHeavily: new(true)},
	} {
		t.Run(name, func(t *testing.T) {
			one, quarter := 1, 15*time.Minute
			r := newRemoval(t, "edited", livetv.SourceEdit{RemoveUnlistedAfterDays: &one, RefreshInterval: &quarter})
			r.refresh("1", "2")
			r.refresh("1")
			r.pass(3 * 24 * time.Hour)
			r.src = r.f.edit(r.src, edit)
			if !r.clockStopped() {
				t.Fatal("the clock runs on after the edit")
			}
			if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
				t.Fatalf("the first refresh after the edit: removed %d; want the outage before it not counted", got.Removed)
			}
		})
	}
	t.Run("same settings", func(t *testing.T) {
		one, quarter := 1, 15*time.Minute
		r := newRemoval(t, "unedited", livetv.SourceEdit{RemoveUnlistedAfterDays: &one, RefreshInterval: &quarter})
		r.refresh("1")
		r.src = r.f.edit(r.src, livetv.SourceEdit{RemoveUnlistedAfterDays: &one, RefreshInterval: &quarter, Name: new(r.src.Name + " renamed")})
		if r.clockStopped() {
			t.Fatal("an edit that changes none of them stopped the clock")
		}
	})
}

// TestAGapCountsAtMostADayDB pins the bound on what one gap between two
// successful refreshes adds: the lesser of two refresh intervals and a
// day, and a day for a source refreshed by hand, by the interval in force
// when the gap began. A server that was down, or had live TV turned off,
// for longer counts that much and no more.
func TestAGapCountsAtMostADayDB(t *testing.T) {
	week, seven, two := 7*24*time.Hour, 7, 2
	t.Run("weekly", func(t *testing.T) {
		r := newRemoval(t, "weekly", livetv.SourceEdit{RemoveUnlistedAfterDays: &seven, RefreshInterval: &week})
		r.refresh("1", "2")
		r.refresh("1")
		before := r.clock()
		r.pass(8 * 24 * time.Hour)
		if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
			t.Fatalf("eight days down on a weekly source: removed %d; want a day counted", got.Removed)
		}
		if counted := r.clock() - before; counted != 24*60*60 {
			t.Fatalf("counted %d s, want a day", counted)
		}
	})
	t.Run("by hand", func(t *testing.T) {
		r := newRemoval(t, "by-hand", livetv.SourceEdit{RemoveUnlistedAfterDays: &two})
		r.refresh("1", "2")
		r.refresh("1")
		before := r.clock()
		r.pass(3 * 24 * time.Hour)
		if got := r.refresh("1"); got.Removed != 0 {
			t.Fatalf("three days between refreshes by hand: removed %d; want a day counted", got.Removed)
		}
		if counted := r.clock() - before; counted != 24*60*60 {
			t.Fatalf("counted %d s, want a day", counted)
		}
	})
	t.Run("interval when the gap began", func(t *testing.T) {
		quarter := 15 * time.Minute
		r := newRemoval(t, "began", livetv.SourceEdit{RemoveUnlistedAfterDays: &two, RefreshInterval: &quarter})
		r.refresh("1")
		before := r.clock()
		// Written past the store, which stops the clock on such an edit.
		r.f.exec(`UPDATE tv_sources SET refresh_interval_seconds = 86400 WHERE id = $1`, r.src.ID)
		r.pass(3 * 24 * time.Hour)
		r.refresh("1")
		if counted := r.clock() - before; counted != 30*60 {
			t.Fatalf("counted %d s, want two intervals of fifteen minutes", counted)
		}
	})
}

// TestAChannelGoesOnlyOnceTwoRefreshesMissedItDB pins that, past its
// window, a channel is removed only once two refreshes that counted have
// not listed it: one refresh that came after the clock stopped does not
// remove it on its own.
func TestAChannelGoesOnlyOnceTwoRefreshesMissedItDB(t *testing.T) {
	one := 1
	r := newRemoval(t, "twice", livetv.SourceEdit{RemoveUnlistedAfterDays: &one})
	r.refresh("1", "2")
	if err := r.f.store.RecordFailureAt(context.Background(), r.src.ID, r.src.ConfigGeneration, "unavailable"); err != nil {
		t.Fatal(err)
	}
	// The first refresh after the failure marks 2 absent and counts
	// nothing.
	r.refresh("1")
	r.pass(24 * time.Hour)
	if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
		t.Fatalf("a day counted, one counting refresh without it: removed %d; want it kept", got.Removed)
	}
	r.pass(time.Minute)
	if got := r.refresh("1"); got.Removed != 1 {
		t.Fatalf("the second counting refresh without it: removed %d, want 1", got.Removed)
	}
}

// TestARestoredSourceIsJudgedAndStartsItsCountAgainDB pins the refreshes
// after a backup restore, which brings back no addresses: the shrink gate
// judges them by the channels' keys, so a list cut short is held even at a
// window of 0; the first applied one removes nothing and is not one of the
// two that must miss a channel; and a channel's count starts again.
func TestARestoredSourceIsJudgedAndStartsItsCountAgainDB(t *testing.T) {
	t.Run("cut short", func(t *testing.T) {
		zero := 0
		keys := keysOf(0, 100)
		r := newRemoval(t, "restored-short", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
		r.refresh(keys...)
		r.restore()
		for i := range 2 {
			_, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keys[:10]...), false)
			var held *livetv.HeldError
			if !errors.As(err, &held) || held.Code != livetv.HeldShrank {
				t.Fatalf("refresh %d after the restore listing 10 of 100: %v; want it held", i+1, err)
			}
		}
		if n := r.f.count(`SELECT count(*) FROM tv_channels WHERE source_id = $1`, r.src.ID); n != 100 {
			t.Fatalf("%d channels left, want 100", n)
		}
	})
	t.Run("cut short, changes heavily", func(t *testing.T) {
		zero := 0
		keys := keysOf(0, 100)
		r := newRemoval(t, "restored-heavy", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, ChangesHeavily: new(true)})
		r.refresh(keys...)
		r.restore()
		if got := r.refresh(keys[:10]...); got.Removed != 0 || got.Absent != 90 {
			t.Fatalf("the first refresh after the restore: removed %d, absent %d; want 0 and 90", got.Removed, got.Absent)
		}
		if got := r.refresh(keys[:10]...); got.Removed != 90 {
			t.Fatalf("the second: removed %d, want 90", got.Removed)
		}
	})
	t.Run("window 0", func(t *testing.T) {
		zero := 0
		keys := keysOf(0, 10)
		r := newRemoval(t, "restored-zero", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
		r.refresh(keys...)
		r.restore()
		if got := r.refresh(keys[:5]...); got.Removed != 0 || got.Absent != 5 {
			t.Fatalf("the first refresh after the restore: removed %d, absent %d; want 0 and 5", got.Removed, got.Absent)
		}
		if got := r.refresh(keys[:5]...); got.Removed != 5 {
			t.Fatalf("the next refresh: removed %d, want 5", got.Removed)
		}
	})
	// An address that changed since the channels were read, after the
	// restore or on the live server before it, is a different list: it is
	// applied, unjudged, as after any address change, and removes nothing.
	readdressed := func(t *testing.T, name string, readdress func(r *removal)) {
		zero := 0
		r := newRemoval(t, name, livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
		r.refresh(keysOf(0, 100)...)
		r.restore()
		readdress(r)
		got, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keysOf(1000, 100)...), false)
		if err != nil || got.Absent != 100 || got.Removed != 0 {
			t.Fatalf("another list under the new address: %v, absent %d, removed %d; want it applied, 100 absent, none removed",
				err, got.Absent, got.Removed)
		}
	}
	t.Run("readdressed after the restore", func(t *testing.T) {
		readdressed(t, "restored-readdressed", func(r *removal) {
			_, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keysOf(1000, 100)...), false)
			var held *livetv.HeldError
			if !errors.As(err, &held) || held.Code != livetv.HeldRekeyed {
				t.Fatalf("another list at the restored address: %v; want it held as rekeyed", err)
			}
			config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "lists/other.txt"}}}
			r.src = r.f.edit(r.src, livetv.SourceEdit{Config: &config})
		})
	})
	t.Run("readdressed on the live server", func(t *testing.T) {
		readdressed(t, "restored-carried", func(r *removal) {
			// The restore carries the live server's newer address and its
			// generation onto the restored row.
			r.f.exec(`UPDATE tv_sources SET config_generation = config_generation + 1 WHERE id = $1`, r.src.ID)
			r.src.ConfigGeneration++
		})
	})
	t.Run("count again", func(t *testing.T) {
		one := 1
		r := newRemoval(t, "restored-count", livetv.SourceEdit{RemoveUnlistedAfterDays: &one})
		r.refresh("1", "2")
		r.refresh("1")
		r.pass(23 * time.Hour)
		r.refresh("1")
		r.restore()
		r.pass(2 * 24 * time.Hour)
		if got := r.refresh("1"); got.Removed != 0 {
			t.Fatalf("the first refresh after the restore: removed %d", got.Removed)
		}
		r.pass(24 * time.Hour)
		if got := r.refresh("1"); got.Removed != 0 || !r.exists("2") {
			t.Fatalf("a day counted since the restore, one counting refresh: removed %d; want it kept", got.Removed)
		}
		r.pass(time.Minute)
		if got := r.refresh("1"); got.Removed != 1 {
			t.Fatalf("the second counting refresh since the restore: removed %d, want 1", got.Removed)
		}
	})
}

// TestLoweringTheWindowSaysWhatBecomesDueDB pins the count an
// administrator is shown before saving a lower window: the absent channels
// the source removes under it once it has refreshed twice more.
func TestLoweringTheWindowSaysWhatBecomesDueDB(t *testing.T) {
	thirty := 30
	r := newRemoval(t, "lowered", livetv.SourceEdit{RemoveUnlistedAfterDays: &thirty})
	r.refresh("1", "2", "3", "4")
	r.refresh("1", "2", "3")
	for range 3 {
		r.pass(24 * time.Hour)
		r.refresh("1", "2")
	}
	// 4 has been missed for three days, 3 for two.
	for days, want := range map[int]int{30: 0, 3: 1, 2: 2, 0: 2} {
		if got, err := r.f.store.RemovalDueAt(context.Background(), r.src.ID, days); err != nil || got != want {
			t.Errorf("a window of %d: %d due (%v), want %d", days, got, err, want)
		}
	}
	if _, err := r.f.store.RemovalDueAt(context.Background(), "no-such-source", 0); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("an unknown source: %v, want not found", err)
	}
}

// TestRefreshesUnderASecondApartStillCountDB pins that what a gap of less
// than a second leaves over is counted with the next: refreshes in quick
// succession move the clock.
func TestRefreshesUnderASecondApartStillCountDB(t *testing.T) {
	one := 1
	r := newRemoval(t, "quick", livetv.SourceEdit{RemoveUnlistedAfterDays: &one})
	r.refresh("1", "2")
	r.refresh("1")
	before := r.clock()
	for range 5 {
		r.pass(800 * time.Millisecond)
		r.refresh("1")
	}
	if counted := r.clock() - before; counted < 3 {
		t.Fatalf("five refreshes 0.8 s apart counted %d s, want 4", counted)
	}
}

// TestARemovalKeptFromCountingIsToldDB pins what a source says when its
// refreshes keep failing or being held, so that its removal clock never
// moves and nothing it no longer lists is removed: RemovalStalled, once
// livetv.RemovalStalledAfter refreshes since the clock last moved were
// interrupted, while it is on and has such channels, until a refresh
// moves the clock again.
func TestARemovalKeptFromCountingIsToldDB(t *testing.T) {
	seven := 7
	keys := keysOf(0, 100)
	r := newRemoval(t, "stalled", livetv.SourceEdit{RemoveUnlistedAfterDays: &seven})
	stalled := func() bool {
		t.Helper()
		src, err := r.f.store.GetSource(context.Background(), r.src.ID)
		if err != nil {
			t.Fatal(err)
		}
		return src.RemovalStalled
	}
	r.refresh(keys...)
	r.refresh(keys[:99]...)
	for i := range livetv.RemovalStalledAfter {
		if stalled() {
			t.Fatalf("stalled after %d interrupted refreshes, want %d", i, livetv.RemovalStalledAfter)
		}
		if i%2 == 0 {
			if err := r.f.store.RecordFailureAt(context.Background(), r.src.ID, r.src.ConfigGeneration, "unreachable"); err != nil {
				t.Fatal(err)
			}
		} else {
			_, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keys[:10]...), false)
			var held *livetv.HeldError
			if !errors.As(err, &held) {
				t.Fatalf("a list of 10 of 99: %v, want it held", err)
			}
		}
		r.pass(time.Hour)
		r.refresh(keys[:99]...)
	}
	if !stalled() {
		t.Fatalf("not stalled after %d interrupted refreshes", livetv.RemovalStalledAfter)
	}
	off, on := false, true
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &off})
	if stalled() {
		t.Fatal("stalled while the source is off")
	}
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &on})
	r.refresh(keys[:99]...)
	r.pass(time.Hour)
	r.refresh(keys[:99]...)
	if stalled() {
		t.Fatal("stalled after a refresh that moved the clock")
	}
}
