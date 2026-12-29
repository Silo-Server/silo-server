package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVAdminSwitchByFilterDB pins the switch by filter: scheduled channels
// are edited as a bulk edit edits them, a live source's channels go to that
// source's own switch with only the ids that are not already as asked, and
// the answer counts both.
func TestTVAdminSwitchByFilterDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	on := f.channel("stays on")
	off := f.channel("turned on")
	// f.channel creates channels on; turn one off, as an administrator would.
	edit := off.Channel
	edit.Enabled = false
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	source := f.prefix + "src"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	for i, enabled := range []bool{true, false, false} {
		id := f.prefix + "live-" + string(rune('a'+i))
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled) VALUES ($1, $2, $1, $1, $3)`, id, source, enabled)
	}
	filter := tv.AdminChannelFilter{Search: f.prefix}

	type call struct {
		source  string
		ids     []string
		enabled bool
	}
	var calls []call
	f.h.SetLiveChannelSwitch(func(_ context.Context, sourceID string, _ bool, ids []string, enabled bool) (int, error) {
		calls = append(calls, call{sourceID, slices.Clone(ids), enabled})
		return len(ids), nil
	})
	result, err := f.h.SwitchAdminTVChannels(ctx, filter, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two scheduled and three live are kept; one scheduled and two live were off.
	if result.Matched != 5 || result.Changed != 3 || result.Failed != 0 || len(result.Failures) != 0 {
		t.Errorf("switch on: matched %d, changed %d; want 5 and 3", result.Matched, result.Changed)
	}
	if len(calls) != 1 || calls[0].source != source || !calls[0].enabled ||
		!slices.Equal(calls[0].ids, []string{f.prefix + "live-b", f.prefix + "live-c"}) {
		t.Errorf("the live source was switched as %+v; want its two channels that were off, once", calls)
	}
	for _, id := range []string{on.ID, off.ID} {
		if got, err := f.h.GetAdminTVChannel(ctx, id); err != nil || !got.Enabled {
			t.Errorf("scheduled channel %s after the switch: on=%v, %v", strings.TrimPrefix(id, f.prefix), got.Enabled, err)
		}
	}
	// The scheduled channel that was turned on moved on a revision, as any edit moves it.
	if got, _ := f.h.GetAdminTVChannel(ctx, off.ID); got.Revision <= off.Revision+1 {
		t.Errorf("the channel turned on has revision %d; want past %d", got.Revision, off.Revision+1)
	}

	// Only what the filter keeps: the scheduled channels that are on, turned off.
	calls = nil
	yes := true
	result, err = f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix, Kind: tv.AdminChannelsScheduled, Enabled: &yes}, false, nil)
	if err != nil || result.Matched != 2 || result.Changed != 2 || len(calls) != 0 {
		t.Errorf("switch the scheduled ones off: %+v, %v, live calls %v; want 2 matched, 2 changed, none", result, err, calls)
	}
	// Nothing left to change: matched, and no write.
	result, err = f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix, Kind: tv.AdminChannelsScheduled}, false, nil)
	if err != nil || result.Matched != 2 || result.Changed != 0 {
		t.Errorf("switch off what is off: %+v, %v; want 2 matched, 0 changed", result, err)
	}
}

// TestTVAdminSwitchCountsWhatItCouldNotDoDB pins a run that cannot do all of
// it: with no live part, and with a source whose switch fails, the answer is
// not an error and not a success. It counts what was left, with the reason,
// and what could be switched was.
func TestTVAdminSwitchCountsWhatItCouldNotDoDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	f.channel("stays on")
	off := f.channel("turned on")
	edit := off.Channel
	edit.Enabled = false
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	source := f.prefix + "src"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	for i, enabled := range []bool{true, false, false} {
		id := f.prefix + "live-" + string(rune('a'+i))
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled) VALUES ($1, $2, $1, $1, $3)`, id, source, enabled)
	}
	filter := tv.AdminChannelFilter{Search: f.prefix}

	// Without the live part the live channels cannot be switched. That is
	// not an error and not a success: the answer counts them as not done.
	result, err := f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix, Kind: tv.AdminChannelsLive}, true, nil)
	wantFailed := []tv.ChannelSwitchFailure{{SourceID: source, Count: 2, Reason: tv.SwitchFailedLiveUnavailable}}
	if err != nil || result.Matched != 3 || result.Changed != 0 || result.Failed != 2 || !slices.Equal(result.Failures, wantFailed) {
		t.Fatalf("live channels with no live switch: %+v, %v; want 3 matched, none changed, 2 failed as %+v", result, err, wantFailed)
	}

	// A source whose switch fails does not stop the scheduled channels, and
	// the answer says both: one changed, two not, and why.
	f.h.SetLiveChannelSwitch(func(context.Context, string, bool, []string, bool) (int, error) { return 0, livetv.ErrNotFound })
	result, err = f.h.SwitchAdminTVChannels(ctx, filter, true, nil)
	wantFailed[0].Reason = tv.SwitchFailedSourceGone
	if err != nil || result.Matched != 5 || result.Changed != 1 || result.Failed != 2 || !slices.Equal(result.Failures, wantFailed) {
		t.Fatalf("a source that fails: %+v, %v; want 5 matched, 1 changed, 2 failed as %+v", result, err, wantFailed)
	}
	if got, err := f.h.GetAdminTVChannel(ctx, off.ID); err != nil || !got.Enabled {
		t.Errorf("the scheduled channel was not turned on beside the failure: %v, %v", got.Enabled, err)
	}
}

// TestTVAdminSwitchPassesOverWhatChangedMeanwhileDB pins a run against a
// lineup that moved under it: a scheduled channel deleted since the run
// read the list is passed over and costs nothing else, and the channels
// about it are switched.
func TestTVAdminSwitchPassesOverWhatChangedMeanwhileDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	var made []tv.AdminChannel
	for _, name := range []string{"one", "two", "three"} {
		made = append(made, f.channel(name))
	}
	// The handler's list is kept and read, then the database changes behind
	// it with no cue: what the run reads of the list is a moment old.
	f.h.channels.Keep()
	if _, err := f.h.ListAdminTVChannels(ctx, tv.AdminChannelQuery{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM tv_channels WHERE id = $1`, made[1].ID)

	result, err := f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix}, false, nil)
	if err != nil || result.Matched != 3 || result.Changed != 2 || result.Failed != 0 {
		t.Fatalf("a run over a channel deleted meanwhile: %+v, %v; want 3 matched, 2 changed, none failed", result, err)
	}
	for _, i := range []int{0, 2} {
		if got, err := f.h.GetAdminTVChannel(ctx, made[i].ID); err != nil || got.Enabled {
			t.Errorf("channel %d: on=%v, %v; want it turned off", i, got.Enabled, err)
		}
	}
}

// TestTVAdminSwitchInBatchesDB pins the sizes a run works in: scheduled
// channels 200 an edit, a live source's channels 10,000 a switch when the
// filter keeps part of the source, and the whole source in one switch,
// with no ids, when it keeps all of it.
func TestTVAdminSwitchInBatchesDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	source := f.prefix + "src"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled)
		SELECT $1 || 'sched-' || g, 'scheduled', $1 || 'sched-' || g, $1 || 'sched ' || g, false FROM generate_series(1, 201) g`, f.prefix)
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled)
		SELECT $1 || 'live-' || g, $2, 'c' || g, $1 || 'live ' || g, false FROM generate_series(1, 10001) g`, f.prefix, source)
	type call struct {
		all bool
		ids int
	}
	var calls []call
	f.h.SetLiveChannelSwitch(func(_ context.Context, _ string, all bool, ids []string, _ bool) (int, error) {
		calls = append(calls, call{all, len(ids)})
		if all {
			return 10001, nil
		}
		return len(ids), nil
	})

	// Part of the source (a search keeps it all, but it is a search): by id.
	result, err := f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix + "live", SourceID: source}, true, nil)
	if err != nil || result.Matched != 10001 || result.Changed != 10001 || !slices.Equal(calls, []call{{false, 10000}, {false, 1}}) {
		t.Errorf("part of a source: %+v, %v, in switches of %+v; want 10001 changed in 10000 and 1", result, err, calls)
	}
	// The whole source: one switch, no ids.
	calls = nil
	result, err = f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source}, true, nil)
	if err != nil || result.Changed != 10001 || !slices.Equal(calls, []call{{true, 0}}) {
		t.Errorf("a whole source: %+v, %v, in switches of %+v; want one switch of all", result, err, calls)
	}
	// 201 scheduled channels: two edits, all of them turned on.
	result, err = f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix, Kind: tv.AdminChannelsScheduled}, true, nil)
	if err != nil || result.Matched != 201 || result.Changed != 201 || result.Failed != 0 {
		t.Errorf("201 scheduled channels: %+v, %v; want all 201 turned on", result, err)
	}
	if on := f.count(`SELECT count(*) FROM tv_channels WHERE starts_with(id, $1) AND source_id = 'scheduled' AND enabled`, f.prefix+"sched-"); on != 201 {
		t.Errorf("%d of the 201 scheduled channels are on", on)
	}
}

// TestTVAdminSwitchLeavesSchedulesToTheBackgroundDB pins a run that has no
// time left to rebuild: the scheduled channel is turned on, its schedule is
// left to the background build, and the answer says so, as a count and as
// the warning.
func TestTVAdminSwitchLeavesSchedulesToTheBackgroundDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	asked := f.backgroundBuilds()
	folder, _ := f.library("main", "Drama", 60)
	channel := f.channel("ruled")
	written, _ := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}})
	edit := written.Channel
	edit.Enabled = false
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	*asked = 0
	f.h.bulkRebuildBudget = 0

	result, err := f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix}, true, nil)
	if err != nil || result.Changed != 1 || result.Failed != 0 || result.Unbuilt != 1 || !slices.Contains(result.Warnings, tv.WarningScheduleNotBuilt) {
		t.Fatalf("a run with no time to rebuild: %+v, %v; want 1 changed, 1 left to the background, with the warning", result, err)
	}
	if got, err := f.h.GetAdminTVChannel(ctx, channel.ID); err != nil || !got.Enabled {
		t.Errorf("the channel: on=%v, %v; want it on", got.Enabled, err)
	}
	if *asked == 0 {
		t.Error("no background build was asked for")
	}
}

// TestTVAdminSwitchTriesAFailedBatchAChannelAtATimeDB pins what a batch that
// cannot be written costs: its channels are tried one by one, so the one
// that cannot be written fails alone, with a reason, and the others of its
// batch are switched.
func TestTVAdminSwitchTriesAFailedBatchAChannelAtATimeDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	good := []tv.AdminChannel{f.channel("one"), f.channel("two")}
	// A channel no edit can store: stored with a name longer than a channel
	// may have, as a row from before the bound would be.
	bad := f.prefix + "bad"
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled) VALUES ($1, 'scheduled', $1, $2, true)`,
		bad, f.prefix+strings.Repeat("x", 400))
	result, err := f.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: f.prefix}, false, nil)
	want := []tv.ChannelSwitchFailure{{Count: 1, Reason: tv.SwitchFailedError}}
	if err != nil || result.Matched != 3 || result.Changed != 2 || result.Failed != 1 || !slices.Equal(result.Failures, want) {
		t.Fatalf("a batch with one channel that cannot be written: %+v, %v; want 2 changed and 1 failed", result, err)
	}
	for _, channel := range good {
		if got, err := f.h.GetAdminTVChannel(ctx, channel.ID); err != nil || got.Enabled {
			t.Errorf("%s: on=%v, %v; want it off", channel.Name, got.Enabled, err)
		}
	}
}

// TestTVAdminSwitchOutOfTimeCountsOnceDB pins scheduled channels the run's
// time did not reach, when the time ends in the middle of a batch: after
// the batch's channels were read, as it is written. They are counted as
// out of time once and stay as they were, and none of them is tried again a
// channel at a time, with no time left to do it in and a warning for each.
func TestTVAdminSwitchOutOfTimeCountsOnceDB(t *testing.T) {
	f := newTVAdminFixture(t)
	var ids []string
	for _, name := range []string{"one", "two", "three"} {
		ids = append(ids, f.channel(name).ID)
	}
	// The run's time ends where a batch asks the clock how long its write
	// may rebuild: its channels are read by then and nothing is written.
	running, expire := context.WithCancel(context.Background())
	defer expire()
	asked := 0
	f.h.now = func() time.Time { asked++; expire(); return f.clock }
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	var result tv.ChannelSwitchResult
	tvSwitchRun{h: f.h, enabled: false, result: &result, rebuildUntil: f.clock}.scheduled(running, ids)
	if asked != 1 {
		t.Fatalf("the clock was asked %d times; want once, by the one batch", asked)
	}
	want := []tv.ChannelSwitchFailure{{Count: 3, Reason: tv.SwitchFailedOutOfTime}}
	if result.Changed != 0 || result.Failed != 3 || !slices.Equal(result.Failures, want) {
		t.Errorf("a run out of time mid-batch: %+v; want its 3 channels failed once as out of time", result)
	}
	if on := f.count(`SELECT count(*) FROM tv_channels WHERE id = ANY($1) AND enabled`, ids); on != 3 {
		t.Errorf("%d of the 3 channels are still on; want all 3 left as they were", on)
	}
	// Counted once is warned of once, for all three.
	warned := strings.Count(logs.String(), "TV channel switch by filter left channels unchanged")
	if warned != 1 || !strings.Contains(logs.String(), "channels=3 reason="+tv.SwitchFailedOutOfTime) {
		t.Errorf("%d warnings of channels left unchanged; want one, of 3 channels out of time:\n%s", warned, logs.String())
	}
}

// TestTVAdminDeleteByFilterDB deletes a filtered list: every channel it keeps
// goes with its place in a collection, whose revision moves; the others stay;
// and another number than the caller was shown deletes nothing.
func TestTVAdminDeleteByFilterDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	scheduled := f.channel("kept")
	source, collection := f.prefix+"src", f.prefix+"col"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	f.exec(`INSERT INTO tv_collections (id, name, sort_order) VALUES ($1, $1, 3000000)`, collection)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_collections WHERE id = $1`, collection) })
	const many = tvDeleteChunk + 5
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name)
		SELECT $1 || 'live-' || g, $2, 'c' || g, $1 || g FROM generate_series(1, $3::int) g`, f.prefix, source, many)
	f.exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0), ($1, $3, 1)`,
		collection, f.prefix+"live-1", scheduled.ID)
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	filter := tv.AdminChannelFilter{SourceID: source}
	if _, err := f.h.DeleteAdminTVChannels(ctx, filter, many-1); !errors.Is(err, tv.ErrSwitchCountChanged) {
		t.Fatalf("another count = %v; want it refused", err)
	}
	if n := count(`SELECT count(*) FROM tv_channels WHERE source_id = $1`, source); n != many {
		t.Fatalf("a refused delete left %d channels; want %d", n, many)
	}
	revision := count(`SELECT revision FROM tv_collections WHERE id = $1`, collection)
	result, err := f.h.DeleteAdminTVChannels(ctx, filter, many)
	if err != nil || result != (tv.ChannelsDeleteResult{Matched: many, Deleted: many}) {
		t.Fatalf("delete = %+v, %v", result, err)
	}
	if n := count(`SELECT count(*) FROM tv_channels WHERE source_id = $1`, source); n != 0 {
		t.Errorf("%d channels left of the source", n)
	}
	if n := count(`SELECT count(*) FROM tv_collection_channels WHERE collection_id = $1`, collection); n != 1 {
		t.Errorf("the collection lists %d channels; want the one kept", n)
	}
	if count(`SELECT revision FROM tv_collections WHERE id = $1`, collection) <= revision {
		t.Error("the collection that lost a channel kept its revision")
	}
}

// TestTVAdminNumberingDB places a scheduled channel among live ones: they make
// room and keep their numbers through refreshes, one turned off stays, a plan
// that no longer holds writes nothing, and what was changed can be given back.
func TestTVAdminNumberingDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	scheduled := f.channel("placed")
	source := f.prefix + "numbers"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	// Far from any other test's numbers.
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, source_number, enabled)
		SELECT $1 || n, $2, n, $1 || n, n, n, n <> '70000003' FROM unnest(ARRAY['70000001', '70000002', '70000003', '70000005']) AS n`, f.prefix, source)
	state := func() string {
		t.Helper()
		var out string
		if err := f.pool.QueryRow(ctx, `SELECT string_agg(source_number || '=' || number || CASE WHEN number_overridden THEN '!' ELSE '' END, ' ' ORDER BY source_number)
			FROM tv_channels WHERE source_id = $1`, source).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	was := state()
	place := tv.NumberPlacement{Before: f.prefix + "70000001"}
	plan, err := f.h.PlanAdminTVChannelNumbers(ctx, []string{scheduled.ID}, place)
	if err != nil || len(plan.Changes) != 3 || state() != was {
		t.Fatalf("plan = %+v, %v; it left %s", plan.Changes, err, state())
	}
	if _, err := f.h.PlaceAdminTVChannels(ctx, []string{scheduled.ID}, place, "another"); !errors.Is(err, tv.ErrNumbersChanged) || state() != was {
		t.Fatalf("a plan that does not hold = %v; it left %s", err, state())
	}
	done, err := f.h.PlaceAdminTVChannels(ctx, []string{scheduled.ID}, place, plan.Revision)
	if want := "70000001=70000002! 70000002=70000003! 70000003=70000003 70000005=70000005"; err != nil || state() != want {
		t.Fatalf("placed: %s, %v; want %s", state(), err, want)
	}
	if c, err := f.repo.GetChannel(ctx, scheduled.ID); err != nil || c.Number != "70000001" {
		t.Errorf("the channel placed has %q, %v", c.Number, err)
	}
	var undo []tv.NumberChange
	for _, c := range done.Changes {
		undo = append(undo, tv.NumberChange{ID: c.ID, Before: c.After, After: c.Before, Follows: c.Followed})
	}
	restored, err := f.h.RestoreAdminTVChannelNumbers(ctx, undo)
	if err != nil || state() != was {
		t.Errorf("undone: %s, %v; want %s", state(), err, was)
	}
	for _, c := range restored {
		if c.Name == "" || c.Followed {
			t.Errorf("undone answered %+v; want each channel's name, and none following its source before", c)
		}
	}
	if _, err := f.h.RestoreAdminTVChannelNumbers(ctx, undo); !errors.Is(err, tv.ErrNumbersChanged) || state() != was {
		t.Errorf("undone twice: %s, %v", state(), err)
	}

	// A source may number a channel as no administrator can; it is given
	// back all the same, and only to the channel it is the number of.
	odd := f.prefix + "70000005"
	f.exec(`UPDATE tv_channels SET source_number = 'A5', number = '70000009', number_overridden = true WHERE id = $1`, odd)
	var field *tv.FieldError
	if _, err := f.h.RestoreAdminTVChannelNumbers(ctx, []tv.NumberChange{{ID: odd, Before: "70000009", After: "B5"}}); !errors.As(err, &field) {
		t.Errorf("a number neither may give = %v; want it refused", err)
	}
	if _, err := f.h.RestoreAdminTVChannelNumbers(ctx, []tv.NumberChange{{ID: odd, Before: "70000009", After: "A5", Follows: true}}); err != nil {
		t.Errorf("its source's number given back = %v", err)
	}

	// The channel they were to go before is deleted after the plan was shown.
	if plan, err = f.h.PlanAdminTVChannelNumbers(ctx, []string{scheduled.ID}, place); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM tv_channels WHERE id = $1`, place.Before)
	if _, err := f.h.PlaceAdminTVChannels(ctx, []string{scheduled.ID}, place, plan.Revision); !errors.Is(err, tv.ErrNumbersChanged) {
		t.Errorf("placed before a channel deleted since = %v; want the plan refused", err)
	}
}

// TestTVAdminDeleteByFilterKeepsWhatChangedDB deletes the channels that are
// on while another write turns one of them off: that one stays.
func TestTVAdminDeleteByFilterKeepsWhatChangedDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	source := f.prefix + "src"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	f.t.Cleanup(func() { f.exec(`DELETE FROM tv_sources WHERE id = $1`, source) })
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled)
		SELECT $1 || 'live-' || g, $2, 'c' || g, $1 || g, true FROM generate_series(1, 3) g`, f.prefix, source)
	other, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	var holder int
	if err := other.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.prefix+"live-2"); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		result tv.ChannelsDeleteResult
		err    error
	}
	done, on := make(chan answer, 1), true
	go func() {
		result, err := f.h.DeleteAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source, Enabled: &on}, 3)
		done <- answer{result, err}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for f.count(`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the delete never waited for the channel being changed")
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval; the wait is on pg_blocking_pids, an observable lock wait
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || got.result != (tv.ChannelsDeleteResult{Matched: 3, Deleted: 2, Failed: 1}) {
		t.Errorf("delete = %+v, %v; want the channel turned off meanwhile left", got.result, got.err)
	}
	if n := f.count(`SELECT count(*) FROM tv_channels WHERE source_id = $1 AND NOT enabled`, source); n != 1 {
		t.Errorf("%d channels left that are off; want the one", n)
	}
}
