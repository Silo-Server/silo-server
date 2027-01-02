package sourcestore

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestViewerGroupsFollowARefreshDB pins what a viewer is shown of a source's
// groups, from the stored rows through the lineup: a group of the channels
// that are on, counted for the profile; a refresh that moves a channel that
// is on to another group tells that one change, and the profile then sees
// the group as the viewer form of the source's text under a new lineup
// revision; and a group whose channels are turned off is gone.
func TestViewerGroupsFollowARefreshDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	src := f.playlist("groups")
	src, err := f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	// The groups are named for this run: the database may hold other
	// sources' channels, which the viewer sees too.
	news, sportsLive := f.prefix+"News", f.prefix+"Sports Live"
	first := lineupOf("1", "2", "3")
	for i := range first.Channels {
		first.Channels[i].Group = news
	}
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, first); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = source_channel_id <> 'id:3' WHERE source_id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	var one, two, three string
	if err := f.pool.QueryRow(ctx, `
		SELECT max(id) FILTER (WHERE source_channel_id = 'id:1'), max(id) FILTER (WHERE source_channel_id = 'id:2'),
			max(id) FILTER (WHERE source_channel_id = 'id:3')
		FROM tv_channels WHERE source_id = $1`, src.ID).Scan(&one, &two, &three); err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, f.prefix+"viewer").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	scope := access.Scope{UserID: userID, ProfileID: f.prefix + "profile"}
	if _, err := f.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, scope.ProfileID, userID); err != nil {
		t.Fatal(err)
	}
	// The lineup cache is on, and told of each change as the router tells
	// it: the change cues a refresh sends drop the cached lineups.
	projector := tv.NewProjector(tv.NewRepository(f.pool))
	projector.EnableLineupCache()
	groups := func() ([]tv.VisibleGroup, string) {
		t.Helper()
		groups, revision, err := projector.VisibleGroups(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(slices.Clone(groups), func(g tv.VisibleGroup) bool { return !strings.HasPrefix(g.Name, f.prefix) }), revision
	}

	before, revision := groups()
	if want := []tv.VisibleGroup{{Name: news, Channels: 2}}; !slices.Equal(before, want) {
		t.Fatalf("groups %v, want %v: the two channels that are on", before, want)
	}
	var told [][]string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) {
		told = append(told, ids)
		projector.Drop(tv.DropAll)
	}
	moved := lineupOf("1", "2", "3")
	moved.Channels[0].Group = news
	moved.Channels[1].Group = " " + f.prefix + "Sports\u202e\tLive "
	moved.Channels[2].Group = f.prefix + "Off Air"
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, moved); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{two}}; !slices.EqualFunc(told, want, slices.Equal) {
		t.Errorf("told of %v, want %v: one change, of the channel that is on", told, want)
	}
	after, movedRevision := groups()
	if want := []tv.VisibleGroup{{Name: news, Channels: 1}, {Name: sportsLive, Channels: 1}}; !slices.Equal(after, want) {
		t.Errorf("groups after the refresh %v, want %v", after, want)
	}
	if movedRevision == revision {
		t.Error("the lineup revision did not change with a channel's group")
	}
	sports, _, err := projector.VisibleChannels(ctx, scope, tv.ChannelQuery{Group: sportsLive})
	if err != nil || len(sports) != 1 || sports[0].ID != two || sports[0].Group != sportsLive {
		t.Errorf("the group's channels %+v, %v; want the moved channel", sports, err)
	}

	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = false WHERE id = $1`, one); err != nil {
		t.Fatal(err)
	}
	projector.InvalidateLineups() // what the edit's cue does
	if last, _ := groups(); !slices.Equal(last, []tv.VisibleGroup{{Name: sportsLive, Channels: 1}}) {
		t.Errorf("groups after its last channel is turned off %v, want News gone", last)
	}

	// Stored text is read as a viewer is shown it, whatever wrote it: two
	// spellings of one name are one group, and text that reads as nothing is
	// no group.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true,
			source_group = CASE source_channel_id WHEN 'id:1' THEN $2 ELSE $3 END
		WHERE source_id = $1 AND source_channel_id IN ('id:1', 'id:3')`, src.ID, "  "+f.prefix+"Sports\t\u200bLive ", "\x01\u200b\ufeff"); err != nil {
		t.Fatal(err)
	}
	projector.InvalidateLineups()
	if merged, _ := groups(); !slices.Equal(merged, []tv.VisibleGroup{{Name: sportsLive, Channels: 2}}) {
		t.Errorf("groups %v, want Sports Live of 2 alone", merged)
	}
	sports, _, err = projector.VisibleChannels(ctx, scope, tv.ChannelQuery{Group: sportsLive})
	if err != nil || len(sports) != 2 {
		t.Errorf("Sports Live lists %d channels, %v; want both spellings' channels", len(sports), err)
	}
	if channel, err := projector.VisibleChannel(ctx, scope, three); err != nil || channel.Group != "" {
		t.Errorf("the channel whose group reads as nothing: group %q, %v; want it listed in none", channel.Group, err)
	}
}

// TestViewerGroupsFollowEachRefreshDB pins, with nothing but the cues a
// refresh and a switch send, that a viewer's groups follow the source: a
// group a refresh brings is shown once one of its channels is switched on,
// and not before; a group whose channels a refresh drops from the source is
// gone at once; and a group the source renames is shown under its new name.
// The viewer's lineup is cached throughout and only the cues drop it.
func TestViewerGroupsFollowEachRefreshDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	src := f.playlist("follow")
	src, err := f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	var userID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, f.prefix+"follower").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	scope := access.Scope{UserID: userID, ProfileID: f.prefix + "follower"}
	if _, err := f.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Follower')`, scope.ProfileID, userID); err != nil {
		t.Fatal(err)
	}
	projector := tv.NewProjector(tv.NewRepository(f.pool))
	projector.EnableLineupCache()
	f.store.ChannelsChanged = func(context.Context, []string) { projector.Drop(tv.DropAll) }
	f.store.SourceChanged = func(context.Context, string) { projector.Drop(tv.DropAll) }
	groups := func() []tv.VisibleGroup {
		t.Helper()
		groups, _, err := projector.VisibleGroups(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(slices.Clone(groups), func(g tv.VisibleGroup) bool { return !strings.HasPrefix(g.Name, f.prefix) })
	}
	refresh := func(groups map[string]string) {
		t.Helper()
		keys := slices.Sorted(maps.Keys(groups))
		lineup := lineupOf(keys...)
		for i := range lineup.Channels {
			lineup.Channels[i].Group = groups[keys[i]]
		}
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil {
			t.Fatal(err)
		}
	}
	channelID := func(key string) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`, src.ID, "id:"+key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	news, film, cinema := f.prefix+"News", f.prefix+"Film", f.prefix+"Cinema"

	refresh(map[string]string{"1": news, "2": news})
	if got := groups(); len(got) != 0 {
		t.Fatalf("groups %v before any channel is switched on, want none", got)
	}
	if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: true, All: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := groups(), []tv.VisibleGroup{{Name: news, Channels: 2}}; !slices.Equal(got, want) {
		t.Fatalf("groups %v after the switch, want %v", got, want)
	}

	// A refresh brings a channel in a new group; it arrives switched off.
	refresh(map[string]string{"1": news, "2": news, "3": film})
	if got, want := groups(), []tv.VisibleGroup{{Name: news, Channels: 2}}; !slices.Equal(got, want) {
		t.Errorf("groups %v after a refresh brought a channel that is off, want %v", got, want)
	}
	if _, err := f.store.SwitchSourceChannels(ctx, src.ID, livetv.ChannelSwitch{Enabled: true, ChannelIDs: []string{channelID("3")}}); err != nil {
		t.Fatal(err)
	}
	if got, want := groups(), []tv.VisibleGroup{{Name: film, Channels: 1}, {Name: news, Channels: 2}}; !slices.Equal(got, want) {
		t.Errorf("groups %v once the new group's channel is on, want %v", got, want)
	}

	// A refresh drops both channels of News from the source.
	refresh(map[string]string{"3": film})
	if got, want := groups(), []tv.VisibleGroup{{Name: film, Channels: 1}}; !slices.Equal(got, want) {
		t.Errorf("groups %v after the source dropped News, want %v", got, want)
	}

	// The source renames Film.
	refresh(map[string]string{"3": cinema})
	if got, want := groups(), []tv.VisibleGroup{{Name: cinema, Channels: 1}}; !slices.Equal(got, want) {
		t.Errorf("groups %v after the source renamed Film, want %v", got, want)
	}
}
