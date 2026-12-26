package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// plainScopes resolves a profile to its ids alone: the projection reads the
// rest (a child's grants) from the database.
type plainScopes struct{}

func (plainScopes) Resolve(_ context.Context, in access.ResolveInput) (access.Scope, error) {
	return access.Scope{UserID: in.UserID, ProfileID: in.ProfileID}, nil
}

// TestEveryWayToStoreAnOnNowRowChecksWhatTheProfileIsShownDB tries every
// path that stores a profile's On Now rows (the replace route's own rows and
// choices, and the import of a profile's own export, which whoever holds the
// file could have edited) as profiles that may not have what they ask for: a
// profile without live TV (a child granted nothing), a child granted one
// collection, and an adult; against a collection one is not shown, a group
// one is not shown, and the administrator's disabled row. Nothing any of them
// is not shown is stored, and an import reports it as left out, as it
// reports a collection or row that does not exist. What each may have is
// stored, so the test is not passing by storing nothing at all.
func TestEveryWayToStoreAnOnNowRowChecksWhatTheProfileIsShownDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	ctx := context.Background()
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	store := &fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}
	settings := NewTVSettingsHandler(store)
	projector := tv.NewProjector(f.repo)
	settings.SetProjector(projector)
	h := &TVHomeRowsHandler{Store: f.repo, Sources: TVOnNowSources{Settings: settings, Projector: projector}, Scopes: plainScopes{}}
	t.Cleanup(tv.SetHomeRowsAccess(h.HomeRowsAccess))

	shown := f.collection("shown", f.channel("shown").ID)
	unshown, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "unshown", DefaultVisible: false})
	if err != nil {
		t.Fatal(err)
	}
	// Newsroom is a group of a channel adults list; Backroom's one channel is off.
	source := f.prefix + "access-source"
	f.exec(`INSERT INTO tv_sources (id, kind, name, number_mode) VALUES ($1, 'playlist', $1, 'list_order')`, source)
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, source_group, enabled, present)
		VALUES ($1, $2, $1, $3, '7', 'Newsroom', true, true), ($4, $2, $4, $5, '8', 'Backroom', false, true)`,
		f.prefix+"news", source, f.prefix+"News", f.prefix+"back", f.prefix+"Back")
	// The administrator's rows: one on, one off.
	open, off := f.prefix+"admin-open", f.prefix+"admin-off"
	f.exec(`INSERT INTO tv_home_rows (id, title, source, item_limit, enabled) VALUES ($1, 'Open', 'favorites', 10, true), ($2, 'Off', 'favorites', 10, false)`, open, off)

	account := f.account()
	adult := f.profile(account, "adult", false)
	child := f.profile(account, "child", true)
	f.grant(child, account, shown.ID)
	noLiveTV := f.profile(account, "nolive", true)

	attempts := accessAttempts(map[string]access.Scope{"nolive": noLiveTV, "child": child, "adult": adult},
		map[string]tv.HomeRowSource{
			"unshown collection": {Source: tv.HomeRowCollection, CollectionID: unshown.ID},
			"missing collection": {Source: tv.HomeRowCollection, CollectionID: f.prefix + "no-such"},
			"shown collection":   {Source: tv.HomeRowCollection, CollectionID: shown.ID},
			"Newsroom":           {Source: tv.HomeRowGroup, Group: "Newsroom"},
			"Backroom":           {Source: tv.HomeRowGroup, Group: "Backroom"},
			"favorites":          {Source: tv.HomeRowFavorites},
		}, map[string]string{"open admin row": open, "disabled admin row": off, "missing admin row": f.prefix + "no-row"})

	for _, a := range attempts {
		t.Run(a.name, func(t *testing.T) {
			stored, leftOut := tryToStore(t, f, h, a)
			if want := map[bool]int{true: 1, false: 0}[a.stored]; stored != want {
				t.Errorf("stored %d rows and choices, want %d", stored, want)
			}
			// An import says left out alike for what is not there and what
			// the profile is not shown.
			if a.doc != nil && !a.stored && leftOut != 1 {
				t.Errorf("an import of what it may not have left out %d, want 1", leftOut)
			}
		})
	}

	t.Run("save while the last channel is hidden", func(t *testing.T) {
		profile := f.profile(account, "editor", false)
		channel := f.prefix + "news"
		collection := f.collection("news", channel)
		f.exec(`INSERT INTO tv_home_rows (id, source, collection_id, group_name) VALUES
			('collection-row', 'collection', $1, ''), ('group-row', 'group', '', 'Newsroom')`, collection.ID)
		h.Sections = fakeSectionOrder{{ID: "a", Shown: true}}
		save := func(rows ...TVHomeRowWrite) {
			t.Helper()
			rev, _, err := h.ProfileHomeRowsRevision(ctx, account, profile.ProfileID)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.SaveProfileHomeRows(ctx, account, profile.ProfileID, rev, rows); err != nil {
				t.Fatal(err)
			}
		}
		edit := func() []TVHomeRowView {
			t.Helper()
			rows, _, err := h.ProfileHomeRows(ctx, account, profile.ProfileID, true)
			if err != nil {
				t.Fatal(err)
			}
			return rows
		}
		mine := TVHomeRowWrite{Own: true, Title: "Mine", Source: tv.HomeRowSource{Source: tv.HomeRowGroup, Group: "Newsroom"}, ItemLimit: 10}
		save(TVHomeRowWrite{ID: open}, mine, TVHomeRowWrite{ID: "group-row", After: new("a")},
			TVHomeRowWrite{ID: "collection-row", After: new("a"), Hidden: true})
		if _, err := projector.SetChannelHidden(ctx, profile, channel, true, nil, ""); err != nil {
			t.Fatal(err)
		}
		rows := edit()
		if len(rows) != 2 || rows[0].ID != open || !rows[1].Own || rows[1].Available {
			t.Fatalf("editor while hidden: %+v", rows)
		}
		mine.ID = rows[1].ID
		save(TVHomeRowWrite{ID: open, Hidden: true}, mine)
		if _, err := projector.SetChannelHidden(ctx, profile, channel, false, nil, ""); err != nil {
			t.Fatal(err)
		}
		want := []string{open + "@top/hidden", mine.ID + "@top", "group-row@a", "collection-row@a/hidden"}
		if got := describeRows(edit()); !slices.Equal(got, want) {
			t.Errorf("editor after restoring the channel: %v, want %v", got, want)
		}
	})
}

// accessAttempts is every profile trying every source and every row of the
// administrator's, by writing it and by importing it.
func accessAttempts(profiles map[string]access.Scope, sources map[string]tv.HomeRowSource, adminRows map[string]string) []storeAttempt {
	ownRow := func(source tv.HomeRowSource) []TVHomeRowWrite {
		return []TVHomeRowWrite{{Own: true, Title: "Mine", Source: source, ItemLimit: 10}}
	}
	importRow := func(source tv.HomeRowSource) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"rows":[{"title":"Mine","source":%q,"collection_id":%q,"group":%q,"item_limit":10,"after":null,"order":0,"hidden":false}],"choices":[]}`,
			source.Source, source.CollectionID, source.Group))
	}
	importChoice := func(row string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"rows":[],"choices":[{"row":%q,"hidden":true,"placed":false,"after":null,"order":0}]}`, row))
	}
	var attempts []storeAttempt
	for _, p := range []struct {
		name, key string
		mayHave   map[string]bool
	}{
		{"a profile without live TV", "nolive", map[string]bool{}},
		{"a child granted one collection", "child", map[string]bool{"shown collection": true, "favorites": true, "open admin row": true}},
		{"an adult", "adult", map[string]bool{"shown collection": true, "favorites": true, "Newsroom": true, "open admin row": true}},
	} {
		scope := profiles[p.key]
		for what, source := range sources {
			attempts = append(attempts,
				storeAttempt{p.name + " writes a row of the " + what, scope, ownRow(source), nil, p.mayHave[what]},
				storeAttempt{p.name + " imports a row of the " + what, scope, nil, importRow(source), p.mayHave[what]})
		}
		for what, id := range adminRows {
			attempts = append(attempts,
				storeAttempt{p.name + " hides the " + what, scope, []TVHomeRowWrite{{ID: id, Hidden: true}}, nil, p.mayHave[what]},
				storeAttempt{p.name + " imports a choice about the " + what, scope, nil, importChoice(id), p.mayHave[what]})
		}
	}
	return attempts
}

// storeAttempt is one try at storing an On Now row or choice: a write (the
// replace route's) or a document (an import of the profile's own export).
type storeAttempt struct {
	name    string
	profile access.Scope
	write   []TVHomeRowWrite
	doc     json.RawMessage
	// stored is whether the profile may have it: one row or choice stored.
	stored bool
}

// tryToStore makes the attempt from nothing stored and answers how many rows
// and choices the profile then has, and what an import left out.
func tryToStore(t *testing.T, f *tvAdminFixture, h *TVHomeRowsHandler, a storeAttempt) (stored, leftOut int) {
	t.Helper()
	ctx := context.Background()
	user, profile := a.profile.UserID, a.profile.ProfileID
	f.exec(`DELETE FROM tv_home_rows WHERE user_id = $1 AND profile_id = $2`, user, profile)
	f.exec(`DELETE FROM tv_home_row_choices WHERE user_id = $1 AND profile_id = $2`, user, profile)
	count := func() int {
		return f.count(`SELECT count(*) FROM tv_home_rows WHERE user_id = $1 AND profile_id = $2`, user, profile) +
			f.count(`SELECT count(*) FROM tv_home_row_choices WHERE user_id = $1 AND profile_id = $2`, user, profile)
	}
	if a.write != nil {
		revision, _, err := h.ProfileHomeRowsRevision(ctx, user, profile)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.SaveProfileHomeRows(access.SetScope(ctx, a.profile), user, profile, revision, a.write); err != nil && a.stored {
			t.Fatalf("a write it may make was refused: %v", err)
		}
		return count(), 0
	}
	// As a profile import does: vetted before its transaction, then imported in it.
	owner := userdata.Owner{UserID: user, ProfileID: profile}
	vetted, err := (tv.HomeRowsBackupData{}).Vet(ctx, owner, a.doc)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, err := (tv.HomeRowsBackupData{}).Import(ctx, tx, userdata.Target{Owner: owner,
		SameServer: true, Untrusted: true, Vetted: map[string]any{"tv_home_rows": vetted}}, a.doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return count(), res.LeftOut
}
