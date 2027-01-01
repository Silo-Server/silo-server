package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// relayHub is the realtime hub between two servers of one database, as far
// as TV cues go: what server A publishes is delivered to server B's watch
// (tv.WatchLineupCues) as the hub delivers another server's cue. A cue is
// delivered before PublishJSON returns, and settle waits until B has acted
// on every cue sent so far, so a test reads B only after the cue path has
// run, by the order of the path and not by waiting a while.
type relayHub struct {
	source    string
	envelopes chan evt.Envelope
	// hold keeps cues from B, as a hub that is slow would.
	hold bool
}

func (h *relayHub) SourceID() string { return h.source }

func (h *relayHub) SubscribeNotifyDrops(...evt.EventChannel) (<-chan evt.Envelope, <-chan struct{}, func()) {
	return h.envelopes, make(chan struct{}), func() {}
}

func (h *relayHub) PublishJSON(_ context.Context, channel evt.EventChannel, event string, data any, _ evt.PublishOptions) error {
	if h.hold {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	h.envelopes <- evt.Envelope{Channel: channel, Event: event, Data: raw, SourceID: "server-a"}
	return nil
}

// settle returns once B's watch has taken every cue sent before it: the
// watch takes one envelope at a time, so when it takes this one, which is
// about nothing, it has finished with the ones before.
func (h *relayHub) settle() {
	h.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: tv.EventSessionEnded, SourceID: "server-a"}
	h.envelopes <- evt.Envelope{Channel: evt.ChannelTV, Event: tv.EventSessionEnded, SourceID: "server-a"}
}

// twoTVServers is two API servers on one database: A, whose handler the
// fixture holds and whose writes publish cues, and B, which only reads and
// hears of A's writes through the hub. Each has its own index of the
// lineup, kept between reads.
type twoTVServers struct {
	*tvAdminFixture
	live   *liveSourcesFixture
	hub    *relayHub
	b      *TVAdminHandler
	events *tv.Events
}

func newTwoTVServers(t *testing.T) *twoTVServers {
	t.Helper()
	f := newTVAdminFixture(t)
	s := &twoTVServers{tvAdminFixture: f, hub: &relayHub{source: "server-b", envelopes: make(chan evt.Envelope)}}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	// Server A: its own cues drop its index before they are published.
	projectorA := tv.NewProjector(f.repo)
	s.events = tv.NewEvents(s.hub, tv.NewSettingsReader(&fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}))
	s.events.OnPublish(projectorA.Drop)
	s.events.OnSourceUpdated(projectorA.AdminChannels().Drop)
	projectorA.EnableLineupCache()
	f.h.SetEvents(s.events)
	f.h.SetAdminChannels(projectorA.AdminChannels())

	// Server B: the hub's cues drop its index.
	projectorB := tv.NewProjector(tv.NewRepository(f.pool))
	tv.WatchLineupCues(ctx, s.hub, projectorB)
	s.b = NewTVAdminHandler(f.pool, tv.NewMaterializer(f.repo, tv.NewCatalogCandidates(catalog.NewBrowseRepository(f.pool), f.pool), nil))
	s.b.SetAdminChannels(projectorB.AdminChannels())

	// The live sources' own store and admin, publishing through A's events,
	// and A's switch by filter going through them as the router wires it.
	s.live = newLiveSourcesFixture(t)
	s.live.admin = NewLiveSourceAdmin(s.live.store, s.live.parts, s.events)
	f.h.SetLiveChannelSwitch(func(ctx context.Context, sourceID string, all bool, ids []string, enabled bool) (int, error) {
		change := livetv.ChannelSwitch{Enabled: enabled, All: all}
		if !all {
			change.ChannelIDs = ids
		}
		switched, err := s.live.admin.SwitchSourceChannels(ctx, sourceID, change)
		return switched.Changed, err
	})
	return s
}

// audited is a request an administrator makes to switch channels, whose
// writes are recorded in the audit log under a node of the test's own.
func (s *twoTVServers) audited() (ctx context.Context, node string) {
	s.t.Helper()
	admin := s.account()
	ctx, lc := audittest.Context(s.t, s.pool, audittest.Request{Method: http.MethodPost, Pattern: "/api/v2/admin/tv/channels/switch",
		Path: "/api/v2/admin/tv/channels/switch", UserID: &admin})
	return ctx, lc.NodeID
}

// refreshedSource is a live source that is on, with the two channels its
// first refresh brought.
func (s *twoTVServers) refreshedSource() livetv.Source {
	s.t.Helper()
	source := s.live.source("list", livetv.SourceEdit{Enabled: new(true)})
	if job := s.live.refresh(source.ID); job.State != livetv.JobSucceeded {
		s.t.Fatalf("the source's refresh: %+v", job)
	}
	return source
}

// names lists what the handler's list keeps of the filter, by name without
// the fixtures' prefixes, in name order, with the count the page gave.
func (s *twoTVServers) names(h *TVAdminHandler, filter tv.AdminChannelFilter) (string, int) {
	s.t.Helper()
	page, err := h.ListAdminTVChannels(context.Background(), tv.AdminChannelQuery{AdminChannelFilter: filter, Sort: tv.AdminChannelsByName, Limit: 200})
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, channel := range page.Channels {
		out = append(out, strings.TrimPrefix(channel.Name, s.prefix))
	}
	return strings.Join(out, " "), page.Counts.Matching
}

// TestAdminChannelListIsReadAfterWriteDB pins what an administrator sees on
// the next read after a write, on the server that took the write and on
// another: a channel created, renamed, turned off and deleted, a switch by
// filter, and a source's refresh. On the server that wrote, the cue drops
// its index before it is published, which is before the write's answer. On
// another, the hub's cue does, and the read here comes after the cue path
// has run, not after a wait.
func TestAdminChannelListIsReadAfterWriteDB(t *testing.T) {
	s := newTwoTVServers(t)
	ctx := context.Background()
	mine := tv.AdminChannelFilter{Search: s.prefix}
	expect := func(step, want string, filter tv.AdminChannelFilter) {
		t.Helper()
		// Server A at once: its own cue has already dropped its index.
		if got, count := s.names(s.h, filter); got != want || count != len(strings.Fields(want)) {
			t.Errorf("%s: the server that wrote lists %q (%d); want %q", step, got, count, want)
		}
		s.hub.settle()
		if got, count := s.names(s.b, filter); got != want || count != len(strings.Fields(want)) {
			t.Errorf("%s: the other server lists %q (%d); want %q", step, got, count, want)
		}
	}
	// Both lists are read, so both indexes are kept and warm.
	expect("at first", "", mine)

	alpha, bravo := s.channel("alpha"), s.channel("bravo")
	expect("two channels created", "alpha bravo", mine)

	edit := bravo.Channel
	edit.Name = s.prefix + "zulu"
	written, err := s.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit})
	if err != nil {
		t.Fatal(err)
	}
	expect("one renamed", "alpha zulu", mine)
	expect("found by its new name", "zulu", tv.AdminChannelFilter{Search: s.prefix + "zulu"})

	off := false
	edit = written[0].Channel
	edit.Enabled = false
	if _, err := s.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	expect("one turned off", "zulu", tv.AdminChannelFilter{Search: s.prefix, Enabled: &off})

	if result, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: s.prefix, Enabled: &off}, true, nil); err != nil || result.Changed != 1 {
		t.Fatalf("switch: %+v, %v", result, err)
	}
	expect("turned on by filter", "", tv.AdminChannelFilter{Search: s.prefix, Enabled: &off})

	current, err := s.h.GetAdminTVChannel(ctx, alpha.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.h.DeleteAdminTVChannel(ctx, alpha.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	expect("one deleted", "zulu", mine)

	// A live source's refresh brings its channels, off: no viewer's lineup
	// changes, and the administrator's list does. Its switch turns them on.
	source := s.refreshedSource()
	expect("a source refreshed", "One Two", tv.AdminChannelFilter{SourceID: source.ID, Enabled: &off})
	if result, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, true, nil); err != nil || result.Matched != 2 || result.Changed != 2 {
		t.Fatalf("switch of the source: %+v, %v", result, err)
	}
	on := true
	expect("the source's channels turned on", "One Two", tv.AdminChannelFilter{SourceID: source.ID, Enabled: &on})
	expect("and none of them off", "", tv.AdminChannelFilter{SourceID: source.ID, Enabled: &off})
}

// TestAdminChannelListBeforeTheCueDB pins what the other server shows in
// the moment before a cue reaches it, which the cue path makes short and
// cannot make nothing: the rows it shows are the database's, so a channel
// turned off is not listed as on, and one renamed has its new name. What it
// cannot know yet is a channel that newly meets the filter.
func TestAdminChannelListBeforeTheCueDB(t *testing.T) {
	s := newTwoTVServers(t)
	ctx := context.Background()
	one, two := s.channel("one"), s.channel("two")
	on := true
	filter := tv.AdminChannelFilter{Search: s.prefix, Enabled: &on}
	s.hub.settle()
	if got, _ := s.names(s.b, filter); got != "one two" {
		t.Fatalf("at first the other server lists %q", got)
	}
	// The hub goes quiet: server B hears nothing of what follows.
	s.hub.hold = true
	edit := one.Channel
	edit.Enabled = false
	if _, err := s.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	edit = two.Channel
	edit.Name = s.prefix + "renamed"
	if _, err := s.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.names(s.b, filter); got != "renamed" {
		t.Errorf("before the cue the other server lists %q; want renamed alone: what is off is not listed as on, and a name is the one stored", got)
	}
	if got, _ := s.names(s.h, filter); got != "renamed" {
		t.Errorf("the server that wrote lists %q", got)
	}
}

// TestTVAdminSwitchThroughTheRealSourcesDB pins the switch by filter on the
// real live source store: a filter that keeps a whole source is one write
// and one audit row of the source, whatever its length; a filter that keeps
// part of it changes only that part; the source's enabled count follows;
// and the run's own audit row says what it did.
func TestTVAdminSwitchThroughTheRealSourcesDB(t *testing.T) {
	s := newTwoTVServers(t)
	ctx, node := s.audited()
	source := s.refreshedSource()
	audited := func(action string) int {
		return s.count(`SELECT count(*) FROM activity_log WHERE node_id = $1 AND action = $2 AND target_id = $3`, node, action, source.ID)
	}
	enabledCount := func() int {
		listed, err := s.live.admin.GetSource(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		return listed.EnabledCount
	}
	runCount := func() int {
		return s.count(`SELECT count(*) FROM activity_log WHERE node_id = $1 AND action = 'tv_channel.switched'`, node)
	}
	before, runs := audited("tv_source.updated"), runCount()
	if n := enabledCount(); n != 0 {
		t.Fatalf("the refreshed source has %d channels on; want its new channels off", n)
	}

	// The whole source, on: one write of the source.
	result, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, true, nil)
	if err != nil || result.Matched != 2 || result.Changed != 2 || result.Failed != 0 {
		t.Fatalf("the whole source on: %+v, %v", result, err)
	}
	if enabledCount() != 2 || audited("tv_source.updated") != before+1 {
		t.Errorf("after the whole source on: %d on, %d source audit rows more; want 2 and 1", enabledCount(), audited("tv_source.updated")-before)
	}
	// Part of it, off: the one the search keeps.
	result, err = s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID, Search: "Two"}, false, nil)
	if err != nil || result.Matched != 1 || result.Changed != 1 {
		t.Fatalf("one channel off: %+v, %v", result, err)
	}
	if enabledCount() != 1 {
		t.Errorf("after one channel off: %d on; want 1", enabledCount())
	}
	// The caller was shown another number: nothing is switched.
	wrong := 5
	if _, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, false, &wrong); err != tv.ErrSwitchCountChanged || enabledCount() != 1 { //nolint:errorlint // returned unwrapped
		t.Errorf("a switch of a list that is not the one shown: %v, %d on; want it refused and 1 on", err, enabledCount())
	}
	// Each run that changed something left its own audit row, which says what it did.
	if got := runCount() - runs; got != 2 {
		t.Errorf("%d audit rows of the runs; want 2", got)
	}
	var changes string
	if err := s.pool.QueryRow(ctx, `SELECT changes::text FROM activity_log WHERE node_id = $1 AND action = 'tv_channel.switched' ORDER BY timestamp DESC LIMIT 1`, node).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	// Each count is a field of its own, as the log shows every change.
	for _, want := range []string{`{"after": "1", "field": "matched"}`, `{"after": "1", "field": "changed"}`, `{"after": "0", "field": "failed"}`,
		`{"after": "0", "field": "already"}`, `{"after": "false", "field": "enabled"}`, `Two`} {
		if !strings.Contains(changes, want) {
			t.Errorf("the run's audit row %s does not say %s", changes, want)
		}
	}
}

// TestTVAdminSwitchRunsOneAtATimeDB pins that two switches never interleave:
// while one runs, on this server or another, a second is refused, with
// nothing switched, and runs when the first is done.
func TestTVAdminSwitchRunsOneAtATimeDB(t *testing.T) {
	s := newTwoTVServers(t)
	ctx := context.Background()
	source := s.refreshedSource()
	inside, release := make(chan struct{}), make(chan struct{})
	s.h.SetLiveChannelSwitch(func(context.Context, string, bool, []string, bool) (int, error) {
		close(inside)
		<-release
		return 2, nil
	})
	first := make(chan error, 1)
	go func() {
		_, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, true, nil)
		first <- err
	}()
	select {
	case <-inside:
	case <-time.After(30 * time.Second):
		t.Fatal("the first switch never reached its source")
	}
	// The other server, the same database: refused, not queued behind it.
	if _, err := s.b.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, false, nil); err != tv.ErrSwitchRunning { //nolint:errorlint // returned unwrapped
		t.Errorf("a second switch while one runs: %v; want tv.ErrSwitchRunning", err)
	}
	if _, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: s.prefix}, true, nil); err != tv.ErrSwitchRunning { //nolint:errorlint // returned unwrapped
		t.Errorf("a second switch on the same server: %v; want tv.ErrSwitchRunning", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if _, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{Search: s.prefix + "none"}, true, nil); err != nil {
		t.Errorf("a switch after the first is done: %v", err)
	}
}

// TestTVAdminSwitchOutlivesItsRequestDB pins a run whose request ends: it
// goes on, finishes, and leaves its outcome in the audit log, where it can
// be found; and a run that spends its time says what it did not reach.
func TestTVAdminSwitchOutlivesItsRequestDB(t *testing.T) {
	s := newTwoTVServers(t)
	source := s.refreshedSource()
	audited, node := s.audited()
	runs := func() int {
		return s.count(`SELECT count(*) FROM activity_log WHERE node_id = $1 AND action = 'tv_channel.switched'`, node)
	}
	before := runs()

	// The request is canceled before the run begins to write.
	request, cancel := context.WithCancel(audited)
	cancel()
	result, err := s.h.SwitchAdminTVChannels(request, tv.AdminChannelFilter{SourceID: source.ID}, true, nil)
	if err != nil || result.Changed != 2 || result.Failed != 0 {
		t.Fatalf("a run whose request was canceled: %+v, %v; want it finished: 2 changed", result, err)
	}
	if runs() != before+1 {
		t.Errorf("the run left %d audit rows; want 1", runs()-before)
	}

	// A run out of time: what it did not reach is counted, with the reason.
	s.h.switchBudget = 300 * time.Millisecond
	s.h.SetLiveChannelSwitch(func(ctx context.Context, _ string, _ bool, _ []string, _ bool) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	})
	result, err = s.h.SwitchAdminTVChannels(audited, tv.AdminChannelFilter{SourceID: source.ID}, false, nil)
	want := []tv.ChannelSwitchFailure{{SourceID: source.ID, Count: 2, Reason: tv.SwitchFailedOutOfTime}}
	if err != nil || result.Changed != 0 || result.Failed != 2 || !slices.Equal(result.Failures, want) {
		t.Errorf("a run out of time: %+v, %v; want 2 failed as out of time", result, err)
	}
	if runs() != before+2 {
		t.Errorf("the run that ran out of time left %d audit rows; want 1", runs()-before-1)
	}
}

// TestTVAdminSwitchOfAWholeSourceCountsWhatARefreshAddedDB pins a switch of
// a whole source against a refresh that lands between the run reading the
// list and taking the source. Sent with the count shown, it switches those
// channels and never the added one. Sent without, the added one is switched
// with the rest, as "every channel of this source" says, and is counted as
// kept, so the answer never changed more than it kept and the audit row has
// no negative count.
func TestTVAdminSwitchOfAWholeSourceCountsWhatARefreshAddedDB(t *testing.T) {
	s := newTwoTVServers(t)
	ctx, node := s.audited()
	source := s.refreshedSource()
	whole := s.h.liveSwitch
	s.h.SetLiveChannelSwitch(func(ctx context.Context, sourceID string, all bool, ids []string, enabled bool) (int, error) {
		// A refresh adds a channel, off, just before the source is taken.
		s.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, enabled) VALUES ($1, $2, $1, 'Three', false)
			ON CONFLICT (id) DO UPDATE SET enabled = false`, s.prefix+"extra-live", sourceID)
		return whole(ctx, sourceID, all, ids, enabled)
	})
	result, err := s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, true, new(2))
	if err != nil || result.Changed != 2 || result.Matched != 2 {
		t.Fatalf("with the count shown: %+v, %v; want the 2 shown and no more", result, err)
	}
	s.exec(`UPDATE tv_channels SET enabled = false WHERE source_id = $1`, source.ID)
	s.exec(`DELETE FROM tv_channels WHERE id = $1`, s.prefix+"extra-live")
	s.h.channels.Drop()
	result, err = s.h.SwitchAdminTVChannels(ctx, tv.AdminChannelFilter{SourceID: source.ID}, true, nil)
	if err != nil || result.Changed != 3 || result.Matched != 3 || result.Failed != 0 {
		t.Fatalf("a whole source a refresh added to: %+v, %v; want 3 kept and 3 changed", result, err)
	}
	var changes string
	if err := s.pool.QueryRow(ctx, `SELECT changes::text FROM activity_log WHERE node_id = $1 AND action = 'tv_channel.switched' ORDER BY timestamp DESC LIMIT 1`, node).Scan(&changes); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(changes, `{"after": "0", "field": "already"}`) || !strings.Contains(changes, `{"after": "3", "field": "matched"}`) {
		t.Errorf("the run's audit row: %s; want 3 matched and 0 already", changes)
	}
}

// TestTVAdminSwitchOfWhatIsOffInASourceIsOneWriteDB pins the common case of
// the page: a source narrowed to its channels that are off, all turned on.
// That is the whole source turned on, and is written as that: one switch
// with no ids, whatever the source's length.
func TestTVAdminSwitchOfWhatIsOffInASourceIsOneWriteDB(t *testing.T) {
	s := newTwoTVServers(t)
	source := s.refreshedSource()
	sources := s.h.liveSwitch
	var calls []bool
	s.h.SetLiveChannelSwitch(func(ctx context.Context, sourceID string, all bool, ids []string, enabled bool) (int, error) {
		calls = append(calls, all)
		return sources(ctx, sourceID, all, ids, enabled)
	})
	off, on := false, true
	result, err := s.h.SwitchAdminTVChannels(context.Background(), tv.AdminChannelFilter{SourceID: source.ID, Enabled: &off}, true, nil)
	if err != nil || result.Matched != 2 || result.Changed != 2 || !slices.Equal(calls, []bool{true}) {
		t.Fatalf("what is off in a source, turned on: %+v, %v, switches %v; want one switch of the whole source", result, err, calls)
	}
	// Narrowed to what is on and turned on is nothing to do, and no write.
	calls = nil
	result, err = s.h.SwitchAdminTVChannels(context.Background(), tv.AdminChannelFilter{SourceID: source.ID, Enabled: &on}, true, nil)
	if err != nil || result.Matched != 2 || result.Changed != 0 || len(calls) != 0 {
		t.Errorf("what is on, turned on: %+v, %v, switches %v; want nothing changed", result, err, calls)
	}
}

// TestAdminChannelListIsToldWhileTVIsOffDB pins the other servers' lists
// while TV channels are turned off, which is when an administrator builds
// the lineup: no viewer is told of a change then, and the other servers
// still are, so their next read of the list has it.
func TestAdminChannelListIsToldWhileTVIsOffDB(t *testing.T) {
	f := newTVAdminFixture(t)
	hub := &relayHub{source: "server-b", envelopes: make(chan evt.Envelope)}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	projectorA := tv.NewProjector(f.repo)
	events := tv.NewEvents(hub, tv.NewSettingsReader(&fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "false"}}))
	events.OnPublish(projectorA.Drop)
	events.OnSourceUpdated(projectorA.AdminChannels().Drop)
	f.h.SetEvents(events)
	f.h.SetAdminChannels(projectorA.AdminChannels())
	projectorB := tv.NewProjector(tv.NewRepository(f.pool))
	tv.WatchLineupCues(ctx, hub, projectorB)
	serverB := NewTVAdminHandler(f.pool, tv.NewMaterializer(f.repo, tv.NewCatalogCandidates(catalog.NewBrowseRepository(f.pool), f.pool), nil))
	serverB.SetAdminChannels(projectorB.AdminChannels())

	query := tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Search: f.prefix}, Limit: 50}
	if page, err := serverB.ListAdminTVChannels(ctx, query); err != nil || page.Counts.Matching != 0 {
		t.Fatalf("at first: %+v, %v", page.Counts, err)
	}
	f.channel("alpha")
	hub.settle()
	if page, err := serverB.ListAdminTVChannels(ctx, query); err != nil || page.Counts.Matching != 1 {
		t.Errorf("with TV channels off, the other server lists %d of the channel just created, %v; want 1", page.Counts.Matching, err)
	}
}
