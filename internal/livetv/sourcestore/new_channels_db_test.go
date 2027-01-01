package sourcestore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// inGroups is a lineup of keys, in that order, each "<group>-<n>" in its
// group.
func inGroups(keys ...string) livetv.Lineup {
	l := lineupOf(keys...)
	for i, k := range keys {
		l.Channels[i].Group, _, _ = strings.Cut(k, "-")
	}
	return l
}

// switches reads which channels of a source are on, by key.
func switches(t *testing.T, f *storeFixture, sourceID string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for _, c := range readAll(t, f, sourceID, livetv.SourceChannelQuery{}) {
		got[strings.TrimPrefix(c.SourceChannelID, "id:")] = c.Enabled
	}
	return got
}

// TestNewChannelsArriveAsTheSourceSaysDB pins the new channels setting: off
// adds a channel turned off; on adds it turned on; groups adds it on in a
// followed group and off in another. Following a group turns on the
// channels it has, once; no longer following it turns nothing off. Viewers
// are told of every channel turned on; the guide work is handed those a
// follow turned on (a refresh's own are its caller's).
func TestNewChannelsArriveAsTheSourceSaysDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("new-channels")
	on := true
	src = f.edit(src, livetv.SourceEdit{Enabled: &on})
	if src.NewChannels != livetv.NewChannelsOff {
		t.Fatalf("a new source's new channels setting is %q, want off", src.NewChannels)
	}
	var told, handed []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { told = append(told, ids...) }
	f.store.TurnedOn = func(_ context.Context, sourceID string, ids []string) {
		if sourceID == src.ID {
			handed = append(handed, ids...)
		}
	}
	idOf := func(key string) string {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`,
			src.ID, "id:"+key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	expect := func(step string, want map[string]bool, wantHanded ...string) {
		t.Helper()
		if got := switches(t, f, src.ID); !maps.Equal(got, want) {
			t.Errorf("%s: switches %v, want %v", step, got, want)
		}
		var ids []string
		for _, k := range wantHanded {
			ids = append(ids, idOf(k))
		}
		slices.Sort(ids)
		slices.Sort(handed)
		if !slices.Equal(handed, ids) {
			t.Errorf("%s: handed %v to the guide work, want the channels of %v", step, handed, wantHanded)
		}
		for _, id := range ids {
			if !slices.Contains(told, id) {
				t.Errorf("%s: viewers were not told of %s", step, id)
			}
		}
		told, handed = nil, nil
	}

	f.apply(src, inGroups("News-1", "Sports-1"))
	expect("off", map[string]bool{"News-1": false, "Sports-1": false})

	mode := livetv.NewChannelsOn
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode})
	f.apply(src, inGroups("News-1", "Sports-1", "News-2"))
	expect("on", map[string]bool{"News-1": false, "Sports-1": false, "News-2": true})

	mode, followed := livetv.NewChannelsGroups, []string{"Sports"}
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode, FollowedGroups: &followed})
	if !slices.Equal(src.FollowedGroups, followed) {
		t.Errorf("followed groups %v, want %v", src.FollowedGroups, followed)
	}
	expect("Sports followed", map[string]bool{"News-1": false, "Sports-1": true, "News-2": true}, "Sports-1")

	f.apply(src, inGroups("News-1", "Sports-1", "News-2", "Sports-2", "News-3"))
	expect("groups", map[string]bool{"News-1": false, "Sports-1": true, "News-2": true, "Sports-2": true, "News-3": false})

	followed = []string{}
	src = f.edit(src, livetv.SourceEdit{FollowedGroups: &followed})
	f.apply(src, inGroups("News-1", "Sports-1", "News-2", "Sports-2", "News-3", "Sports-3"))
	expect("Sports no longer followed", map[string]bool{"News-1": false, "Sports-1": true, "News-2": true, "Sports-2": true,
		"News-3": false, "Sports-3": false})
}

// TestNewChannelsSettingsAreBoundedDB pins the refusals of the setting.
func TestNewChannelsSettingsAreBoundedDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("new-channels-bounds")
	tooMany := make([]string, livetv.MaxFollowedGroups+1)
	for i := range tooMany {
		tooMany[i] = strings.Repeat("g", i%7+1) + string(rune('a'+i%26))
	}
	bogus := livetv.NewChannels("sometimes")
	for name, edit := range map[string]livetv.SourceEdit{
		"an unknown setting":    {NewChannels: &bogus},
		"too many groups":       {FollowedGroups: &tooMany},
		"a group of no text":    {FollowedGroups: &[]string{"news\x00"}},
		"a group past its size": {FollowedGroups: &[]string{strings.Repeat("g", livetv.MaxGroupBytes+1)}},
	} {
		current, err := f.store.GetSource(context.Background(), src.ID)
		if err != nil {
			t.Fatal(err)
		}
		var field *livetv.FieldError
		if _, err := f.store.UpdateSource(context.Background(), src.ID, current.Revision, edit); !errors.As(err, &field) {
			t.Errorf("%s: %v, want a field error", name, err)
		}
	}
}

// TestAChannelGoneAndBackKeepsItsSwitchDB pins what a channel that comes and
// goes does, as event channels do: the refresh that no longer lists it takes
// it out of the lineup and tells viewers; the one that lists it again
// brings it back still on, with the number list order gave it, and tells
// viewers again.
func TestAChannelGoneAndBackKeepsItsSwitchDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("gone-and-back")
	on, mode := true, livetv.NumberModeListOrder
	src = f.edit(src, livetv.SourceEdit{Enabled: &on, NumberMode: &mode})
	f.apply(src, inGroups("Events-1", "Events-2", "News-1"))
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET enabled = true WHERE source_id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	var told []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { told = append(told, ids...) }
	repo := tv.NewRepository(f.pool)
	lineup := func() map[string]string {
		t.Helper()
		channels, err := repo.ListChannels(context.Background(), tv.ChannelFilter{SourceID: src.ID, EnabledOnly: true, All: true})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, c := range channels {
			got[strings.TrimPrefix(c.SourceChannelID, "id:")] = c.Number
		}
		return got
	}
	if got := lineup(); !maps.Equal(got, map[string]string{"Events-1": "1", "Events-2": "2", "News-1": "3"}) {
		t.Fatalf("before: %v", got)
	}
	f.apply(src, inGroups("Events-2", "News-1"))
	if got := lineup(); !maps.Equal(got, map[string]string{"Events-2": "2", "News-1": "3"}) || len(told) != 1 {
		t.Errorf("gone: lineup %v, told %v; want Events-1 out of it, and told once", got, told)
	}
	told = nil
	f.apply(src, inGroups("Events-1", "Events-2", "News-1"))
	if got := lineup(); !maps.Equal(got, map[string]string{"Events-1": "1", "Events-2": "2", "News-1": "3"}) || len(told) != 1 {
		t.Errorf("back: lineup %v, told %v; want Events-1 back, on, numbered 1, and told once", got, told)
	}
}

// TestDailyChurnIsNeverHeldDB runs two weeks of refreshes of made-up sources
// whose lists change by 5 to 10 % a day, as event channels do: some go,
// some that went come back, some are new. The shrink gate holds none of
// them. It still holds what it is for, a list down to a third.
func TestDailyChurnIsNeverHeldDB(t *testing.T) {
	f := newStoreFixture(t)
	for _, size := range []int{120, 2000} {
		src := f.playlist(fmt.Sprintf("churn-%d", size))
		mode := livetv.NewChannelsOn
		src = f.edit(src, livetv.SourceEdit{NewChannels: &mode})
		r := rand.New(rand.NewPCG(uint64(size), 21))
		listed := keysOf(0, size)
		var gone []string
		next := size
		f.applied(src, lineupOf(listed...), size)
		for day := 1; day <= 14; day++ {
			churn := size * (5 + r.IntN(6)) / 100
			r.Shuffle(len(listed), func(i, j int) { listed[i], listed[j] = listed[j], listed[i] })
			goneToday := slices.Clone(listed[:churn])
			listed = listed[churn:]
			back := min(len(gone), churn/2)
			listed = append(listed, gone[:back]...)
			gone = append(gone[back:], goneToday...)
			listed = append(listed, keysOf(next, churn-back)...)
			next += churn - back
			slices.Sort(listed)
			f.applied(src, lineupOf(listed...), len(listed))
		}
		f.heldTo(src, lineupOf(listed[:len(listed)/3]...), shrank(len(listed), len(listed)/3))
	}
}
