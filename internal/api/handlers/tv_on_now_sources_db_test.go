package handlers

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestAnOnNowRowsChannelsAreSeenAsTVSeesThemDB pins TVOnNowSources against
// the TV projection: a profile has live TV only while it is on and it may
// watch it, and then sees the channels of a collection or group it is shown;
// favorites need live TV alone.
func TestAnOnNowRowsChannelsAreSeenAsTVSeesThemDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := context.Background()
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	store := &fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}
	settings := NewTVSettingsHandler(store)
	projector := tv.NewProjector(f.repo)
	settings.SetProjector(projector)
	sources := TVOnNowSources{Settings: settings, Projector: projector}

	account := f.account()
	adult := f.profile(account, "adult", false)
	child := f.profile(account, "child", true)
	shown := f.collection("shown", f.channel("shown").ID)
	unshown, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "unshown", DefaultVisible: false})
	if err != nil {
		t.Fatal(err)
	}
	source := f.prefix + "groups-source"
	f.exec(`INSERT INTO tv_sources (id, kind, name, number_mode) VALUES ($1, 'playlist', $1, 'list_order')`, source)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, source_group, enabled, present)
		VALUES ($1, $2, $1, $3, '7', 'Newsroom', true, true)`, f.prefix+"live", source, f.prefix+"Live")

	check := func(name string, got, want bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s: seen %v, want %v", name, got, want)
		}
	}
	visible := func(source tv.HomeRowSource) bool {
		t.Helper()
		ok, err := sources.OnNowSourceVisible(ctx, adult, source)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	check("an adult's favorites", visible(tv.HomeRowSource{Source: "favorites"}), true)
	check("a collection the adult is shown", visible(tv.HomeRowSource{Source: "collection", CollectionID: shown.ID}), true)
	check("a collection the adult is not shown", visible(tv.HomeRowSource{Source: "collection", CollectionID: unshown.ID}), false)
	check("a group of the adult's channels", visible(tv.HomeRowSource{Source: "group", Group: "Newsroom"}), true)
	check("a group no channel is in", visible(tv.HomeRowSource{Source: "group", Group: "Nowhere"}), false)

	// The administrator can leave the groups out of what viewers pick from. A
	// row made from one still plays it.
	viewer := NewTVViewerHandler(projector, nil)
	viewer.SetGroupsShown(func(ctx context.Context) (bool, error) {
		settings, err := tv.NewSettingsReader(store).Settings(ctx)
		return settings.ShowSourceGroups, err
	})
	offered := func() bool {
		t.Helper()
		groups, revision, err := viewer.TVGroups(ctx, adult)
		if err != nil || revision == "" {
			t.Fatalf("groups: revision %q, %v", revision, err)
		}
		return slices.ContainsFunc(groups, func(g tv.VisibleGroup) bool { return g.Name == "Newsroom" })
	}
	check("the group among those offered, by default", offered(), true)
	store.values[tv.SettingShowSourceGroups] = "false"
	check("the group among those offered, once they are hidden", offered(), false)
	check("a row of a group no longer offered", visible(tv.HomeRowSource{Source: "group", Group: "Newsroom"}), true)

	allowed := func(scope access.Scope) bool {
		t.Helper()
		ok, err := sources.LiveTVAllowed(ctx, scope)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	check("an adult, live TV", allowed(adult), true)
	check("a child granted nothing, live TV", allowed(child), false)
	store.values[tv.SettingEnabled] = "false"
	check("live TV turned off", allowed(adult), false)
}
