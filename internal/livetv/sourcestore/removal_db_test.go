package sourcestore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// removal is a source on a clock the test moves (pass), with the
// collections it told of.
type removal struct {
	f           *storeFixture
	src         livetv.Source
	now         time.Time
	collections []string
}

func newRemoval(t *testing.T, name string, edit livetv.SourceEdit) *removal {
	t.Helper()
	f := newStoreFixture(t)
	r := &removal{f: f, now: time.Now().UTC().Truncate(time.Second)}
	f.store.now = func() time.Time { return r.now }
	f.store.CollectionsChanged = func(_ context.Context, ids []string) { r.collections = append(r.collections, ids...) }
	r.src = f.playlist(name)
	on := true
	if edit.Enabled == nil {
		edit.Enabled = &on
	}
	if edit.RefreshInterval == nil {
		// Refreshed by hand: every gap between two successful refreshes
		// counts whole.
		never := time.Duration(0)
		edit.RefreshInterval = &never
	}
	r.src = f.edit(r.src, edit)
	return r
}

// refresh applies a lineup of keys and answers the refresh's result.
func (r *removal) refresh(keys ...string) livetv.RefreshResult {
	r.f.t.Helper()
	result, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keys...), false)
	if err != nil {
		r.f.t.Fatalf("refresh of %v: %v", keys, err)
	}
	return result
}

func (r *removal) exists(key string) bool {
	r.f.t.Helper()
	return r.f.count(`SELECT count(*) FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`, r.src.ID, "id:"+key) == 1
}

func (r *removal) channel(key string) livetv.SourceChannel {
	r.f.t.Helper()
	for _, c := range readAll(r.f.t, r.f, r.src.ID, livetv.SourceChannelQuery{}) {
		if c.SourceChannelID == "id:"+key {
			return c
		}
	}
	r.f.t.Fatalf("no channel %s", key)
	return livetv.SourceChannel{}
}

func (f *storeFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *storeFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// hang gives a channel what hangs off it: a place in a collection, a
// program and an administrator's name and number.
func (r *removal) hang(id string) (collection string) {
	r.f.t.Helper()
	collection = r.f.prefix + "col-" + id
	r.f.exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, collection)
	r.f.t.Cleanup(func() {
		_, _ = r.f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection)
	})
	r.f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, collection, id)
	r.f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, origin, title) VALUES ($1, $2, now(), now() + interval '1 hour', 'placeholder', 'x')`,
		r.f.prefix+"prog-"+id, id)
	r.f.exec(`UPDATE tv_channels SET name = 'Mine', name_overridden = true, number = '77', number_overridden = true WHERE id = $1`, id)
	return collection
}

// TestAnUnlistedChannelIsRemovedAfterItsWindowDB pins removal on the
// default window: a channel its source stops listing is kept, as it was,
// for seven days from the first refresh that did not list it; listed again
// within them it is exactly as it was; past them, the first applied refresh
// deletes it with everything that hangs off it, says how many, and tells
// of the collection that listed it.
func TestAnUnlistedChannelIsRemovedAfterItsWindowDB(t *testing.T) {
	r := newRemoval(t, "window", livetv.SourceEdit{})
	if r.src.RemoveUnlistedAfterDays != livetv.DefaultRemoveUnlistedAfterDays || r.src.ChangesHeavily {
		t.Fatalf("a new source: window %d, changes heavily %v; want %d and false", r.src.RemoveUnlistedAfterDays, r.src.ChangesHeavily,
			livetv.DefaultRemoveUnlistedAfterDays)
	}
	r.refresh("1", "2", "3")
	id := r.f.idOf(r.src.ID, "2")
	collection := r.hang(id)
	before := r.channel("2")

	r.refresh("1", "3")
	// The test's own time between refreshes counts too: a few seconds.
	near := func(in *time.Duration, want time.Duration) bool {
		return in != nil && *in <= want && *in > want-10*time.Second
	}
	if c := r.channel("2"); c.Present || !near(c.RemovalIn, 7*24*time.Hour) {
		t.Fatalf("left: present %v, removal in %v; want seven days", c.Present, c.RemovalIn)
	}
	r.days(5, "1", "3")
	r.pass(24 * time.Hour)
	if got := r.refresh("1", "3"); got.Removed != 0 || !r.exists("2") {
		t.Fatalf("after six days: removed %d, kept %v; want it kept", got.Removed, r.exists("2"))
	}
	if c := r.channel("2"); !near(c.RemovalIn, 24*time.Hour) {
		t.Fatalf("after six days: removal in %v; want a day", c.RemovalIn)
	}
	r.refresh("1", "2", "3")
	back := r.channel("2")
	if !back.Present || back.RemovalIn != nil || back.Name != before.Name || back.Number != before.Number || !back.NameOverridden ||
		r.f.count(`SELECT count(*) FROM tv_collection_channels WHERE channel_id = $1`, id) != 1 {
		t.Fatalf("back within the window: %+v; want it as it was", back)
	}

	r.refresh("1", "3")
	r.days(6, "1", "3")
	r.pass(24*time.Hour - time.Minute)
	if got := r.refresh("1", "3"); got.Removed != 0 {
		t.Fatalf("a minute short of seven days: removed %d", got.Removed)
	}
	if src, _ := r.f.store.GetSource(context.Background(), r.src.ID); src.RemovalDue != 0 {
		t.Fatalf("a minute short of seven days: %d due", src.RemovalDue)
	}
	r.pass(time.Minute)
	revision := r.f.count(`SELECT revision FROM tv_collections WHERE id = $1`, collection)
	if got := r.refresh("1", "3"); got.Removed != 1 || r.exists("2") {
		t.Fatalf("seven days on: removed %d, kept %v; want it removed", got.Removed, r.exists("2"))
	}
	for table, query := range map[string]string{
		"collection places": `SELECT count(*) FROM tv_collection_channels WHERE channel_id = $1`,
		"programs":          `SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1`,
		"addresses":         `SELECT count(*) FROM tv_channel_locators WHERE channel_id = $1`,
		"favorites":         `SELECT count(*) FROM tv_profile_favorites WHERE channel_id = $1`,
	} {
		if n := r.f.count(query, id); n != 0 {
			t.Errorf("%d %s of the removed channel left", n, table)
		}
	}
	if got := r.f.count(`SELECT revision FROM tv_collections WHERE id = $1`, collection); got != revision+1 {
		t.Errorf("the collection that listed it: revision %d, want %d", got, revision+1)
	}
	if !slices.Equal(r.collections, []string{collection}) {
		t.Errorf("told of collections %v, want %s", r.collections, collection)
	}
}

// TestAWindowOfZeroRemovesAtTheRefreshDB pins a window of 0: the refresh
// that stops listing a channel deletes it.
func TestAWindowOfZeroRemovesAtTheRefreshDB(t *testing.T) {
	zero := 0
	r := newRemoval(t, "zero", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
	r.refresh("1", "2", "3")
	if got := r.refresh("1", "3"); got.Removed != 1 || got.Absent != 1 || r.exists("2") {
		t.Fatalf("removed %d, absent %d, kept %v; want it gone at once", got.Removed, got.Absent, r.exists("2"))
	}
}

// TestNothingIsRemovedWithoutAnAppliedRefreshOfASourceThatIsOnDB pins that
// a held refresh marks nothing absent and removes nothing, and that a
// source that is off removes nothing: its count is stopped, and starts
// again at its first refresh once it is on, which removes nothing; the
// next one removes the channel whose days (0) are up.
func TestNothingIsRemovedWithoutAnAppliedRefreshOfASourceThatIsOnDB(t *testing.T) {
	zero := 0
	r := newRemoval(t, "held", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero})
	keys := keysOf(0, 60)
	r.refresh(keys...)
	_, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keys[:10]...), false)
	var held *livetv.HeldError
	if !errors.As(err, &held) || held.Code != livetv.HeldShrank {
		t.Fatalf("a refresh listing 10 of 60: %v; want it held", err)
	}
	if n := r.f.count(`SELECT count(*) FROM tv_channels WHERE source_id = $1 AND (NOT present OR absent_clock IS NOT NULL)`, r.src.ID); n != 0 {
		t.Fatalf("a held refresh marked %d channels absent", n)
	}

	off := false
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &off})
	if got := r.refresh(keys[1:]...); got.Removed != 0 || !r.exists(keys[0]) || r.channel(keys[0]).RemovalIn == nil {
		t.Fatalf("a source that is off: removed %d; want the channel kept, absent", got.Removed)
	}
	on := true
	r.src = r.f.edit(r.src, livetv.SourceEdit{Enabled: &on})
	if src, _ := r.f.store.GetSource(context.Background(), r.src.ID); src.RemovalDue != 1 {
		t.Fatalf("turned on: %d due, want 1", src.RemovalDue)
	}
	if got := r.refresh(keys[1:]...); got.Removed != 0 || !r.exists(keys[0]) {
		t.Fatalf("the first refresh once on: removed %d; want nothing", got.Removed)
	}
	if got := r.refresh(keys[1:]...); got.Removed != 1 || r.exists(keys[0]) {
		t.Fatalf("the next refresh: removed %d; want the channel past its window removed", got.Removed)
	}
}

// TestRemovingRenumbersNothingDB pins numbers in list order across a
// removal: the channels left keep theirs; the next new channel takes the
// next number after the highest left, so a removed channel's number below
// it is not given again, and the highest's may be.
func TestRemovingRenumbersNothingDB(t *testing.T) {
	zero, mode := 0, livetv.NumberModeListOrder
	r := newRemoval(t, "numbers", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, NumberMode: &mode})
	r.refresh("a", "b", "c", "d", "e")
	numbers := func() map[string]string {
		out := map[string]string{}
		for _, c := range readAll(t, r.f, r.src.ID, livetv.SourceChannelQuery{}) {
			out[c.SourceChannelID[len("id:"):]] = c.Number
		}
		return out
	}
	if got := numbers(); fmt.Sprint(got) != "map[a:1 b:2 c:3 d:4 e:5]" {
		t.Fatalf("numbers %v", got)
	}
	if got := r.refresh("a", "c", "d"); got.Removed != 2 {
		t.Fatalf("removed %d, want 2", got.Removed)
	}
	if got := numbers(); fmt.Sprint(got) != "map[a:1 c:3 d:4]" {
		t.Fatalf("after removing b and e: %v; want the rest as they were", got)
	}
	r.refresh("a", "c", "d", "f")
	if got := numbers(); fmt.Sprint(got) != "map[a:1 c:3 d:4 f:5]" {
		t.Fatalf("a new channel: %v; want it numbered after the highest left", got)
	}
}

// TestRemovalGoesInBatchesDB pins that a removal larger than one batch
// removes every channel past its window.
func TestRemovalGoesInBatchesDB(t *testing.T) {
	zero := 0
	r := newRemoval(t, "batches", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, ChangesHeavily: new(true)})
	n := 2*removeChunk + 3
	keys := keysOf(0, n+10)
	r.refresh(keys...)
	if got := r.refresh(keys[n:]...); got.Removed != n {
		t.Fatalf("removed %d, want %d", got.Removed, n)
	}
	if left := r.f.count(`SELECT count(*) FROM tv_channels WHERE source_id = $1`, r.src.ID); left != 10 {
		t.Fatalf("%d channels left, want 10", left)
	}

}

// TestASourceThatChangesHeavilyIsNotHeldForShrinkingDB pins the switch: a
// refresh that marks most channels absent is applied, but a list whose
// channels all changed identity is still held. And what it costs with a
// window of 0: one bad but well-formed refresh that lists a third of the
// channels deletes the other two thirds, with their favorites, places in
// collections, hand-set names and numbers and guide mappings.
func TestASourceThatChangesHeavilyIsNotHeldForShrinkingDB(t *testing.T) {
	zero, heavy := 0, true
	r := newRemoval(t, "heavy", livetv.SourceEdit{RemoveUnlistedAfterDays: &zero, ChangesHeavily: &heavy})
	keys := keysOf(0, 90)
	r.refresh(keys...)
	for _, k := range keys[30:] {
		r.hang(r.f.idOf(r.src.ID, k))
	}
	got := r.refresh(keys[:30]...)
	if got.Absent != 60 || got.Removed != 60 {
		t.Fatalf("a third of the list: absent %d, removed %d; want 60 and 60", got.Absent, got.Removed)
	}
	if n := r.f.count(`SELECT count(*) FROM tv_collection_channels cc JOIN tv_collections c ON c.id = cc.collection_id
		WHERE c.id LIKE $1`, r.f.prefix+"col-%"); n != 0 {
		t.Fatalf("%d collection places left of the removed channels", n)
	}
	// Listed again, the removed ones come back as new channels; a list of
	// none of the 90 is still held.
	r.refresh(keys...)
	_, _, err := r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keysOf(1000, 90)...), false)
	var held *livetv.HeldError
	if !errors.As(err, &held) || held.Code != livetv.HeldRekeyed {
		t.Fatalf("a list of none of its channels: %v; want it held as rekeyed", err)
	}
	if !r.exists(keys[0]) {
		t.Fatal("a held rekeyed list removed a channel")
	}
	// Nor is a short one, though it is too short to be rekeyed: applied
	// at a window of 0 it would delete all 90.
	_, _, err = r.f.store.ApplyLineupReturning(context.Background(), r.src.ID, r.src.ConfigGeneration, lineupOf(keysOf(2000, 5)...), false)
	if !errors.As(err, &held) || held.Code != livetv.HeldShrank {
		t.Fatalf("a short list of none of its channels: %v; want it held as shrank", err)
	}
	if !r.exists(keys[0]) {
		t.Fatal("a held short list removed a channel")
	}
}

// TestTheRemovalWindowIsBoundedDB pins the setting's bounds.
func TestTheRemovalWindowIsBoundedDB(t *testing.T) {
	r := newRemoval(t, "bounds", livetv.SourceEdit{})
	for _, days := range []int{-1, livetv.MaxRemoveUnlistedAfterDays + 1} {
		current, _ := r.f.store.GetSource(context.Background(), r.src.ID)
		_, err := r.f.store.UpdateSource(context.Background(), r.src.ID, current.Revision, livetv.SourceEdit{RemoveUnlistedAfterDays: &days})
		var field *livetv.FieldError
		if !errors.As(err, &field) || field.Field != "remove_unlisted_after_days" {
			t.Errorf("%d days: %v, want refused", days, err)
		}
	}
	days := livetv.MaxRemoveUnlistedAfterDays
	if updated := r.f.edit(r.src, livetv.SourceEdit{RemoveUnlistedAfterDays: &days}); updated.RemoveUnlistedAfterDays != days {
		t.Errorf("%d days stored as %d", days, updated.RemoveUnlistedAfterDays)
	}
}
