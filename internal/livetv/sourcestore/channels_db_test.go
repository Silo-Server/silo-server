package sourcestore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// grouped is a lineup of n channels, channel k in group "G<k%groups>" but
// channel 0, which is in none.
func grouped(n, groups int) livetv.Lineup {
	var l livetv.Lineup
	for k := range n {
		l.Channels = append(l.Channels, livetv.LineupChannel{Key: fmt.Sprintf("loc:%04d", k), KeyMethod: livetv.KeyLocator,
			Name: fmt.Sprintf("Channel %d", k), Number: strconv.Itoa(k), Group: fmt.Sprintf("G%d", k%groups),
			Locator: livetv.NewSecret(fmt.Sprintf("http://media.example/acct/%d.ts", k))})
	}
	l.Channels[0].Group = ""
	return l
}

// readAll reads every page of a source's channels that query keeps.
func readAll(t *testing.T, f *storeFixture, sourceID string, query livetv.SourceChannelQuery) []livetv.SourceChannel {
	t.Helper()
	var out []livetv.SourceChannel
	for {
		page, err := f.store.ListSourceChannelPage(context.Background(), sourceID, query)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page.Channels...)
		if !page.More {
			return out
		}
		query.After = page.Channels[len(page.Channels)-1].ID
	}
}

// A source's channels are read a page at a time with every filter, its
// groups with their counts, and turned on or off by group, by id or all at
// once, in one audited write that tells viewers of the channels it changed.
func TestSourceChannelsArePagedFilteredAndSwitchedDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("paged")
	if _, err := f.store.ApplyLineup(context.Background(), src.ID, src.ConfigGeneration, grouped(25, 3)); err != nil {
		t.Fatal(err)
	}
	all := readAll(t, f, src.ID, livetv.SourceChannelQuery{Limit: 4})
	if len(all) != 25 || !slices.IsSortedFunc(all, func(a, b livetv.SourceChannel) int { return cmp.Compare(a.ID, b.ID) }) {
		t.Fatalf("%d channels over pages of 4, want 25 in id order", len(all))
	}
	checkChannelFilters(t, f, src.ID)
	if got := readAll(t, f, src.ID, livetv.SourceChannelQuery{ChannelID: all[20].ID}); len(got) != 1 || got[0].ID != all[20].ID {
		t.Errorf("lookup by id found %d channels, want only the requested one", len(got))
	}
	// One channel with a guide, two its source said it cannot play.
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET guide_match = 'name' WHERE id = $1`, all[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET unsupported_reason = 'codec' WHERE id = ANY($1)`, []string{all[1].ID, all[2].ID}); err != nil {
		t.Fatal(err)
	}
	// And one found unplayable at open longer ago than a mark holds: it
	// is playable again.
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET unsupported_reason = 'codec', unsupported_at = $2 WHERE id = $1`,
		all[3].ID, time.Now().Add(-livetv.UnplayableFor-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.GetSource(context.Background(), src.ID); err != nil || got.MappedCount != 1 || got.UnmappedCount != 24 {
		t.Errorf("source counts %d mapped, %d listed and unmapped, %v; want 1 and 24", got.MappedCount, got.UnmappedCount, err)
	}
	yes, no := true, false
	for name, tc := range map[string]struct {
		query livetv.SourceChannelQuery
		want  int
	}{
		"with a guide":  {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Matched: &yes}}, 1},
		"with no guide": {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Matched: &no}}, 24},
		"playable":      {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Playable: &yes}}, 23},
		// all[3]'s lapsed mark counts as playable, as its row reads.
		"cannot be shown": {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Playable: &no}, Limit: 1}, 2},
	} {
		if got := readAll(t, f, src.ID, tc.query); len(got) != tc.want {
			t.Errorf("%s: %d channels, want %d", name, len(got), tc.want)
		}
	}
	checkFilteredSwitch(t, f, src.ID, all)
	checkChannelSwitches(t, f, src.ID, all)
	if _, err := f.store.ListSourceChannelPage(context.Background(), "no-such-source", livetv.SourceChannelQuery{}); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("unknown source: %v", err)
	}
}

func checkChannelFilters(t *testing.T, f *storeFixture, sourceID string) {
	t.Helper()
	g1, none := "G1", ""
	for name, tc := range map[string]struct {
		query livetv.SourceChannelQuery
		want  int
	}{
		"group G1":                {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Group: &g1}, Limit: 3}, 8},
		"no group":                {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Group: &none}}, 1},
		"search":                  {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Search: "channel 1"}}, 11},
		"search by group":         {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Search: "g1"}}, 8},
		"a wildcard taken as-is":  {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Search: "100%"}}, 0},
		"an underscore as-is too": {livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Search: "channel_1"}}, 0},
	} {
		if got := readAll(t, f, sourceID, tc.query); len(got) != tc.want {
			t.Errorf("%s: %d channels, want %d", name, len(got), tc.want)
		}
	}
}

// checkFilteredSwitch switches the channels one guide match keeps: the count
// the first page gives is the count the switch goes by, and another count
// switches nothing. all[0] is the one channel matched by name.
func checkFilteredSwitch(t *testing.T, f *storeFixture, sourceID string, all []livetv.SourceChannel) {
	t.Helper()
	ctx := context.Background()
	unmatched := livetv.SourceChannelFilter{Match: livetv.GuideMatchNone}
	page, err := f.store.ListSourceChannelPage(ctx, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: unmatched, Limit: 5})
	if err != nil || len(page.Channels) != 5 || page.Matching == nil || *page.Matching != 24 {
		t.Fatalf("unmatched: %d channels, matching %v, %v; want 5 of 24", len(page.Channels), page.Matching, err)
	}
	if next, err := f.store.ListSourceChannelPage(ctx, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: unmatched, After: page.Channels[4].ID}); err != nil || next.Matching != nil {
		t.Errorf("a later page counts %v, %v; want the count on the first alone", next.Matching, err)
	}
	contradicting := livetv.SourceChannelFilter{Match: livetv.GuideMatchName, Matched: new(false)}
	if got := readAll(t, f, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: contradicting}); len(got) != 0 {
		t.Errorf("a match beside a matched that contradicts it keeps %d channels", len(got))
	}
	change := livetv.ChannelSwitch{Enabled: true, Filter: &unmatched, Expected: new(23)}
	if _, err := f.store.SwitchSourceChannels(ctx, sourceID, change); !errors.Is(err, tv.ErrSwitchCountChanged) {
		t.Errorf("a switch of a list that changed: %v", err)
	}
	enabled := livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Enabled: new(true)}}
	if got := readAll(t, f, sourceID, enabled); len(got) != 0 {
		t.Errorf("it turned %d channels on", len(got))
	}
	change.Expected = page.Matching
	if result, err := f.store.SwitchSourceChannels(ctx, sourceID, change); err != nil || result.Matched != 24 || result.Changed != 24 {
		t.Errorf("a switch of the list shown: %+v, %v", result, err)
	}
	if got := readAll(t, f, sourceID, enabled); len(got) != 24 || slices.ContainsFunc(got, func(c livetv.SourceChannel) bool { return c.ID == all[0].ID }) {
		t.Errorf("%d channels on; want the 24 unmatched ones", len(got))
	}
	if _, err := f.store.SwitchSourceChannels(ctx, sourceID, livetv.ChannelSwitch{Enabled: false, Filter: &livetv.SourceChannelFilter{Present: new(true)}}); err != nil {
		t.Fatal(err)
	}
}

// TestARefreshBetweenTheCountAndTheSwitchDB pins what a count shown is worth:
// a refresh that adds channels after it makes a switch of the whole source,
// of a group or of a filter change nothing, also when the refresh is still
// writing as the switch is sent.
func TestARefreshBetweenTheCountAndTheSwitchDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("counted")
	src = f.edit(src, livetv.SourceEdit{NewChannels: new(livetv.NewChannelsOn)})
	f.apply(src, grouped(6, 2))
	on := livetv.SourceChannelFilter{Enabled: new(true)}
	page, err := f.store.ListSourceChannelPage(ctx, src.ID, livetv.SourceChannelQuery{SourceChannelFilter: on})
	if err != nil || *page.Matching != 6 {
		t.Fatalf("shown %v, %v; want 6", page.Matching, err)
	}
	// The refresh holds the source's row, as ApplyLineup does, while the
	// switch waits for it.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM tv_sources WHERE id = $1 FOR NO KEY UPDATE`, src.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		_, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{All: true, Expected: page.Matching})
		waited <- err
	}()
	for blocked := 0; blocked == 0; {
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, source_group)
		VALUES ($1 || '-late', $1, 'late', 'Late', 'G1')`, src.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; !errors.Is(err, tv.ErrSwitchCountChanged) {
		t.Errorf("the whole source, during the refresh: %v", err)
	}
	for name, change := range map[string]livetv.ChannelSwitch{
		"a group":  {Groups: []string{"G1"}, Expected: new(3)},
		"a filter": {Filter: &on, Expected: new(6)},
	} {
		if _, err := f.store.SwitchSourceChannels(ctx, src.ID, change); !errors.Is(err, tv.ErrSwitchCountChanged) {
			t.Errorf("%s, after it: %v", name, err)
		}
	}
	if got := readAll(t, f, src.ID, livetv.SourceChannelQuery{SourceChannelFilter: on}); len(got) != 7 {
		t.Errorf("%d channels are on; want all 7 left on", len(got))
	}
	var field *livetv.FieldError
	if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{ChannelIDs: []string{"x"}, Expected: new(1)}); !errors.As(err, &field) {
		t.Errorf("a count beside ids: %v; want it refused", err)
	}
}

func checkChannelSwitches(t *testing.T, f *storeFixture, sourceID string, all []livetv.SourceChannel) {
	t.Helper()
	ctx := context.Background()
	var audited []Write
	f.store.Audit = func(_ context.Context, _ pgx.Tx, w Write) (func(), error) {
		audited = append(audited, w)
		return nil, nil
	}
	var told []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { told = append(told, ids...) }

	result, err := f.store.SwitchSourceChannels(ctx, sourceID, livetv.ChannelSwitch{Enabled: true, Groups: []string{"G1", ""}})
	if err != nil || result.Matched != 9 || result.Changed != 9 || len(result.TurnedOn) != 9 || len(told) != 9 || len(audited) != 1 {
		t.Fatalf("on by group: %+v, %v; told %d, audited %d", result, err, len(told), len(audited))
	}
	if w := audited[0]; w.Action != auditActionUpdated || w.Before.EnabledCount != 0 || w.After.EnabledCount != 9 {
		t.Errorf("audited %s %d → %d, want one update of the enabled count 0 → 9", w.Action, w.Before.EnabledCount, w.After.EnabledCount)
	}
	on := true
	if got := readAll(t, f, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Enabled: &on}}); len(got) != 9 {
		t.Errorf("enabled filter: %d, want 9", len(got))
	}
	checkGroups(t, f, sourceID)

	// Again: nothing changes, no one is told and nothing is audited.
	told, audited = nil, nil
	if result, err = f.store.SwitchSourceChannels(ctx, sourceID, livetv.ChannelSwitch{Enabled: true, Groups: []string{"G1"}}); err != nil ||
		result.Matched != 8 || result.Changed != 0 || len(told) != 0 || len(audited) != 0 {
		t.Errorf("the same switch again: %+v, %v; told %d, audited %d", result, err, len(told), len(audited))
	}
	onNow := readAll(t, f, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Enabled: &on}})
	if result, err = f.store.SwitchSourceChannels(ctx, sourceID, livetv.ChannelSwitch{Enabled: false, ChannelIDs: []string{onNow[0].ID, "not-a-channel"}}); err != nil ||
		result.Matched != 1 || result.Changed != 1 {
		t.Errorf("off by id: %+v, %v", result, err)
	}
	if got := readAll(t, f, sourceID, livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Enabled: &on}}); len(got) != len(onNow)-1 || slices.ContainsFunc(got, func(c livetv.SourceChannel) bool { return c.ID == onNow[0].ID }) {
		t.Errorf("after off by id, %d on; want %d, without the one named", len(got), len(onNow)-1)
	}
	if result, err = f.store.SwitchSourceChannels(ctx, sourceID, livetv.ChannelSwitch{Enabled: false, All: true}); err != nil ||
		result.Matched != 25 || len(result.TurnedOn) != 0 {
		t.Errorf("all off: %+v, %v", result, err)
	}
	if got, _ := f.store.GetSource(ctx, sourceID); got.EnabledCount != 0 || got.ChannelCount != 25 {
		t.Errorf("source after all off: %d of %d on", got.EnabledCount, got.ChannelCount)
	}
	for name, change := range map[string]livetv.ChannelSwitch{
		"none":         {Enabled: true},
		"two ways":     {Enabled: true, All: true, Groups: []string{"G1"}},
		"empty groups": {Enabled: true, Groups: []string{}},
		"empty filter": {Enabled: true, Filter: &livetv.SourceChannelFilter{Search: " "}},
	} {
		var field *livetv.FieldError
		if _, err := f.store.SwitchSourceChannels(ctx, sourceID, change); !errors.As(err, &field) {
			t.Errorf("%s: %v, want a field error", name, err)
		}
	}
}

// checkGroups reads the groups two to a page, after G1 and the channels in
// no group were turned on.
func checkGroups(t *testing.T, f *storeFixture, sourceID string) {
	t.Helper()
	ctx := context.Background()
	page, err := f.store.ListSourceGroups(ctx, sourceID, livetv.SourceGroupQuery{Limit: 2})
	if err != nil || len(page.Groups) != 2 || !page.More || page.Groups[0] != (livetv.SourceGroup{Name: "", Channels: 1, Present: 1, Enabled: 1}) ||
		page.Groups[1] != (livetv.SourceGroup{Name: "G0", Channels: 8, Present: 8}) {
		t.Fatalf("groups: %+v, %v", page, err)
	}
	rest, err := f.store.ListSourceGroups(ctx, sourceID, livetv.SourceGroupQuery{After: &page.Groups[1].Name})
	if err != nil || len(rest.Groups) != 2 || rest.More || rest.Groups[0] != (livetv.SourceGroup{Name: "G1", Channels: 8, Present: 8, Enabled: 8}) {
		t.Errorf("groups after G0: %+v, %v", rest, err)
	}
	selected, err := f.store.ListSourceGroups(ctx, sourceID, livetv.SourceGroupQuery{Names: []string{"G1", "", "g2", "G1"}})
	if err != nil || len(selected.Groups) != 2 || selected.Groups[0].Name != "" || selected.Groups[1].Name != "G1" || selected.Groups[1].Enabled != 8 {
		t.Errorf("exact group lookup: %+v, %v", selected, err)
	}
	// A search keeps the groups whose name holds it, whatever the case.
	found, err := f.store.ListSourceGroups(ctx, sourceID, livetv.SourceGroupQuery{Search: "g1"})
	if err != nil || len(found.Groups) != 1 || found.Groups[0].Name != "G1" || found.More {
		t.Errorf("groups holding g1: %+v, %v", found, err)
	}
}

// A refresh takes its channels' rows without their key share, so a viewer
// adding a favorite (which takes it, through the foreign key) never waits
// for a refresh; an unchanged channel is not written, nor its stored address,
// while a changed one is.
func TestARefreshWaitsForNoFavoriteAndRewritesOnlyChangedAddressesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("keyshare")
	lineup := grouped(3, 1)
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil {
		t.Fatal(err)
	}
	before, unwritten := addressWrites(t, f, src.ID), rowVersions(t, f, src.ID)

	// A refresh that changes nothing writes no channel: a write would have
	// every viewer's lineup read again. Its channels were seen all the same.
	first := f.store.now()
	f.store.now = func() time.Time { return first.Add(time.Hour) }
	if result, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil || result.Unchanged != 3 {
		t.Fatalf("the same list again: %+v, %v", result, err)
	}
	if got := rowVersions(t, f, src.ID); got != unwritten {
		t.Errorf("the same list wrote channels: row versions %s then %s", unwritten, got)
	}
	seen := func(key string) time.Time {
		t.Helper()
		for _, c := range readAll(t, f, src.ID, livetv.SourceChannelQuery{}) {
			if c.SourceChannelID == key && c.LastSeenAt != nil {
				return *c.LastSeenAt
			}
		}
		t.Fatalf("no time %s was last seen", key)
		return time.Time{}
	}
	if got := seen("loc:0000"); got.Sub(first).Round(time.Second) != time.Hour {
		t.Errorf("last seen %v after the first refresh; want at the second, an hour after", got.Sub(first))
	}

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE source_id = $1 FOR KEY SHARE`, src.ID); err != nil {
		t.Fatal(err)
	}
	f.store.now = func() time.Time { return first.Add(2 * time.Hour) }
	lineup.Channels[1].Name = "Renamed"
	lineup.Channels[2].Locator = livetv.NewSecret("http://media.example/acct/moved.ts")
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result, err := f.store.ApplyLineup(bounded, src.ID, src.ConfigGeneration, lineup)
	if err != nil || result.Updated != 1 || result.Unchanged != 2 {
		t.Fatalf("refresh beside a key share: %+v, %v", result, err)
	}
	_ = tx.Rollback(ctx)
	after := addressWrites(t, f, src.ID)
	if !after["loc:0000"].Equal(before["loc:0000"]) || !after["loc:0001"].Equal(before["loc:0001"]) {
		t.Errorf("unchanged addresses written again: %v then %v", before, after)
	}
	if after["loc:0002"].Equal(before["loc:0002"]) {
		t.Errorf("a moved address was not written")
	}
	locator, _, err := f.store.Locator(ctx, channelOf(t, f, src.ID, "loc:0002"))
	if err != nil || locator.Reveal() != "http://media.example/acct/moved.ts" {
		t.Errorf("moved address read back as %v, %v", locator, err)
	}
	// One the source stops listing was last seen at the refresh before.
	f.store.now = func() time.Time { return first.Add(3 * time.Hour) }
	gone := livetv.Lineup{Channels: lineup.Channels[1:]}
	if result, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, gone); err != nil || result.Absent != 1 {
		t.Fatalf("a list without a channel: %+v, %v", result, err)
	}
	if got := seen("loc:0000"); got.Sub(first).Round(time.Second) != 2*time.Hour {
		t.Errorf("the channel gone was last seen %v after the first refresh; want two hours", got.Sub(first))
	}
}

// rowVersions names the version of each of a source's channel rows: it
// changes with any write to one.
func rowVersions(t *testing.T, f *storeFixture, sourceID string) string {
	t.Helper()
	var versions string
	if err := f.pool.QueryRow(context.Background(), `SELECT string_agg(xmin::text, ',' ORDER BY id) FROM tv_channels WHERE source_id = $1`,
		sourceID).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	return versions
}

// addressWrites is when each channel's stored address was last written, by
// key.
func addressWrites(t *testing.T, f *storeFixture, sourceID string) map[string]time.Time {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT c.source_channel_id, l.updated_at FROM tv_channel_locators l
		JOIN tv_channels c ON c.id = l.channel_id WHERE c.source_id = $1`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	type written struct {
		Key string
		At  time.Time
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[written])
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]time.Time{}
	for _, w := range list {
		out[w.Key] = w.At
	}
	return out
}

func channelOf(t *testing.T, f *storeFixture, sourceID, key string) string {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`, sourceID, key).
		Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A write that changes more of a source's channels than one cue names tells
// viewers of the source once, not of each channel; a smaller one names its
// channels.
func TestALargeChangeIsToldAsItsSourceDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("cues")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, grouped(300, 2)); err != nil {
		t.Fatal(err)
	}
	var channels [][]string
	var sources []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { channels = append(channels, ids) }
	f.store.SourceChanged = func(_ context.Context, id string) { sources = append(sources, id) }
	if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: true, All: true}); err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0] != src.ID || len(channels) != 0 {
		t.Fatalf("300 channels turned on: told sources %v and %d channel lists; want the source once", sources, len(channels))
	}
	sources = nil
	if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: false, Groups: []string{"G1"}}); err != nil {
		t.Fatal(err)
	}
	if len(sources) != 0 || len(channels) != 1 || len(channels[0]) != 150 {
		t.Errorf("150 channels turned off: told sources %v and channel lists %d; want the 150 channels", sources, len(channels))
	}
}

// Text no column can hold, a NUL byte or bytes that are not UTF-8, and text
// past its bound, is refused as a field error, not sent to the database.
func TestChannelReadsAndSwitchesRefuseUnusableTextDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("text")
	for name, bad := range map[string]string{"nul": "news\x00x", "not utf-8": "news\xff", "too long": strings.Repeat("g", livetv.MaxGroupBytes+1)} {
		var field *livetv.FieldError
		if _, err := f.store.ListSourceChannelPage(ctx, src.ID, livetv.SourceChannelQuery{SourceChannelFilter: livetv.SourceChannelFilter{Group: &bad}}); !errors.As(err, &field) {
			t.Errorf("group %s: %v, want a field error", name, err)
		}
		if _, err := f.store.ListSourceChannelPage(ctx, src.ID, livetv.SourceChannelQuery{After: bad}); !errors.As(err, &field) {
			t.Errorf("position %s: %v, want a field error", name, err)
		}
		if _, err := f.store.ListSourceGroups(ctx, src.ID, livetv.SourceGroupQuery{After: &bad}); !errors.As(err, &field) {
			t.Errorf("group position %s: %v, want a field error", name, err)
		}
		if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: true, Groups: []string{"news", bad}}); !errors.As(err, &field) {
			t.Errorf("switched group %s: %v, want a field error", name, err)
		}
		if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: true, ChannelIDs: []string{bad}}); !errors.As(err, &field) {
			t.Errorf("switched id %s: %v, want a field error", name, err)
		}
	}
}

// TestASwitchAuditsTheCountItFoundDB pins the enabled count a switch audits
// as the one it found: the count once it holds the source, not as the database
// stood when it began to wait for it behind another switch.
func TestASwitchAuditsTheCountItFoundDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("audit-wait")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, grouped(10, 1)); err != nil {
		t.Fatal(err)
	}
	var audited []Write
	f.store.Audit = func(_ context.Context, _ pgx.Tx, w Write) (func(), error) {
		audited = append(audited, w)
		return nil, nil
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var holder int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM tv_sources WHERE id = $1 FOR UPDATE`, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE source_id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: false, All: true})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		// The switch's own connection, blocked by this transaction alone:
		// another test's waiter does not count.
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the switch never waited for the source")
		}
		runtime.Gosched()
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(audited) != 1 || audited[0].Before.EnabledCount != 10 || audited[0].After.EnabledCount != 0 {
		var before, after int
		if len(audited) > 0 {
			before, after = audited[0].Before.EnabledCount, audited[0].After.EnabledCount
		}
		t.Errorf("%d audited, enabled %d → %d; want one, 10 → 0", len(audited), before, after)
	}
}
