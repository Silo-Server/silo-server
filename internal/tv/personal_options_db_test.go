package tv

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// Each option, even a name used only as a filter, must come from the
// viewer's catalog. Hidden rows must not occupy a page or imply another one.
func TestPersonalChannelOptionsDB(t *testing.T) {
	ctx := t.Context()
	f := newContentFixture(t)
	profiles := newProjectionFixtureOn(t, f.scheduleFixture)
	owner, sibling := profiles.addProfile(t, "owner", false), profiles.addProfile(t, "sibling", false)
	owner.AllowedLibraryIDs = []int{f.folderID}
	owner.MaxPlaybackQuality = "1080p"
	owner.MaxAdvisoryAge = 12

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO server_settings (key, value)
		VALUES ('tv.enabled','true'), ('tv.personal_channels_enabled','true'), ('tv.access_mode','everyone')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatal(err)
	}
	s := &PersonalService{repo: f.repo.WithTx(tx), stores: pgstore.NewPostgresProvider(f.pool), candidates: f.source}
	check := func(q PersonalOptionsQuery, more bool, want ...PersonalOption) {
		t.Helper()
		if q.Limit == 0 {
			q.Limit = 1
		}
		got, next, err := s.Options(ctx, owner, q)
		if err != nil || more != next || !slices.Equal(got, want) {
			t.Errorf("%+v returned %+v, more=%t, err=%v, want %+v, more=%t", q, got, next, err, want, more)
		}
	}
	if _, _, err := s.Options(ctx, profiles.addProfile(t, "child", true), PersonalOptionsQuery{Kind: "series"}); !errors.Is(err, ErrPersonalForbidden) {
		t.Errorf("child discovered options: %v", err)
	}
	series, hidden := f.prefix+"show-drama", f.prefix+"show-comedy"
	f.exec(t, `UPDATE media_items SET advisory_age=18 WHERE content_id IN ($1,$2)`, hidden, f.prefix+"horror-05")
	f.exec(t, `UPDATE episodes SET season_number=0 WHERE content_id=$1`, series+"-e1")
	f.exec(t, `UPDATE media_files SET resolution='2160p' WHERE episode_id=$1`, series+"-e2")
	check(PersonalOptionsQuery{Kind: "series", Search: series}, false, PersonalOption{Kind: "series", ID: series, Label: "show-drama"})
	check(PersonalOptionsQuery{Kind: "series", Search: f.prefix}, false)
	check(PersonalOptionsQuery{Kind: "series", Search: "SHOW-"}, false, PersonalOption{Kind: "series", ID: series, Label: "show-drama"})
	check(PersonalOptionsQuery{Kind: "season", SeriesID: series}, false, PersonalOption{Kind: "season", Label: "0", Value: 0})
	if _, _, err := s.Options(ctx, owner, PersonalOptionsQuery{Kind: "season", SeriesID: hidden, Limit: 1}); !errors.Is(err, ErrNotFound) {
		t.Errorf("seasons of inaccessible series: %v", err)
	}
	check(PersonalOptionsQuery{Kind: "genre"}, true, PersonalOption{Kind: "genre", Label: f.genre("Comedy"), Value: f.genre("Comedy")})
	check(PersonalOptionsQuery{Kind: "genre", Offset: 1}, false, PersonalOption{Kind: "genre", Label: f.genre("Drama"), Value: f.genre("Drama")})
	check(PersonalOptionsQuery{Kind: "genre", Search: "%"}, false)
	check(PersonalOptionsQuery{Kind: "decade", Search: "199"}, false, PersonalOption{Kind: "decade", Label: "1990", Value: 1990})
	check(PersonalOptionsQuery{Kind: "decade", Search: "200"}, false)
	check(PersonalOptionsQuery{Kind: "library"}, false, PersonalOption{Kind: "library", ID: strconv.Itoa(f.folderID), Label: f.prefix + "main"})
	person := time.Now().UnixNano()
	if _, err := tx.Exec(ctx, `INSERT INTO people(id,name) VALUES ($1,'Mira')`, person); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO item_people (id, person_id, content_id, kind) VALUES ($1,$1,$2,1),($4,$1,$3,3)`, person, series, hidden, person+1); err != nil {
		t.Fatal(err)
	}
	check(PersonalOptionsQuery{Kind: "actor"}, false, PersonalOption{Kind: "actor", Label: "Mira", Value: "Mira"})
	check(PersonalOptionsQuery{Kind: "writer"}, false)
	f.exec(t, `UPDATE media_items SET studios = ARRAY['A studio'] WHERE content_id = $1`, hidden)
	check(PersonalOptionsQuery{Kind: "studio"}, false)
	owner.AllowedTitleIDs = []string{hidden}
	check(PersonalOptionsQuery{Kind: "studio"}, false, PersonalOption{Kind: "studio", Label: "A studio", Value: "A studio"})
	owner.AllowedTitleIDs = nil

	const byYear = `{"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"year","op":"is","value":1985}]}]}`
	const personalized = `{"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":true}]}]}`
	visible := f.collection(t, "visible", "tmdb", "show-drama")
	concealed := f.collection(t, "concealed", "manual", "show-drama")
	f.exec(t, `UPDATE library_collections SET visibility='hidden' WHERE id=$1`, concealed)
	f.collection(t, "restricted", "manual", "show-comedy")
	otherLibrary := f.addLibrary(t, "other")
	wrongLibrary := f.collection(t, "elsewhere", "manual", "show-drama")
	f.exec(t, `INSERT INTO library_collection_libraries (collection_id, library_id) VALUES ($1,$2)`, wrongLibrary, otherLibrary)
	smartID := f.collection(t, "smart", "smart")
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, smartID, byYear)
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, f.collection(t, "watched", "smart"), personalized)
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, f.collection(t, "blocked", "smart"),
		`{"media_scope":"movie","groups":[{"rules":[{"field":"year","op":"is","value":2005}]}]}`)
	check(PersonalOptionsQuery{Kind: "library_collection"}, true, PersonalOption{Kind: "library_collection", ID: smartID, Label: smartID, CollectionType: "smart"})
	// A preceding Smart result can disappear between pages. Continuing
	// from its position still has to return the next source.
	f.exec(t, `UPDATE library_collections SET query_definition = $2 WHERE id = $1`, smartID, personalized)
	check(PersonalOptionsQuery{Kind: "library_collection", After: userstore.CollectionSourcePosition{ID: smartID, Name: smartID}}, false, PersonalOption{Kind: "library_collection", ID: visible, Label: visible, CollectionType: "synced"})

	sqlite := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
	defer func() { _ = sqlite.Close() }()
	for _, provider := range []userstore.UserStoreProvider{s.stores, sqlite} {
		// Production wraps both stores. A hidden paging capability here
		// would make every owner's collection picker unavailable.
		s.stores = notifications.WrapUserStoreProvider(provider, &notifications.System{})
		store, err := provider.ForUser(ctx, owner.UserID)
		if err != nil {
			t.Fatal(err)
		}
		add := func(profile, name, kind, definition string) string {
			t.Helper()
			c, err := store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: profile, Name: name, CollectionType: kind, QueryDefinition: definition, IsShared: true})
			if err != nil {
				t.Fatal(err)
			}
			return c.ID
		}
		foreign := add(sibling.ProfileID, "Foreign", "manual", "")
		add(owner.ProfileID, "Personalized", "smart", personalized)
		manual := add(owner.ProfileID, "Manual", "manual", "")
		smart := add(owner.ProfileID, "Smart", "smart", byYear)
		synced := add(owner.ProfileID, "Synced", "mdblist", "")
		check(PersonalOptionsQuery{Kind: "personal_collection", Limit: 3}, false,
			PersonalOption{Kind: "personal_collection", ID: manual, Label: "Manual", CollectionType: "manual"},
			PersonalOption{Kind: "personal_collection", ID: smart, Label: "Smart", CollectionType: "smart"},
			PersonalOption{Kind: "personal_collection", ID: synced, Label: "Synced", CollectionType: "synced"})
		check(PersonalOptionsQuery{Kind: "personal_collection", Search: synced}, false, PersonalOption{Kind: "personal_collection", ID: synced, Label: "Synced", CollectionType: "synced"})
		check(PersonalOptionsQuery{Kind: "personal_collection", Search: foreign}, false)
		if err := store.DeleteCollection(ctx, manual); err != nil {
			t.Fatal(err)
		}
		check(PersonalOptionsQuery{Kind: "personal_collection", After: userstore.CollectionSourcePosition{ID: manual, Name: "Manual"}}, true, PersonalOption{Kind: "personal_collection", ID: smart, Label: "Smart", CollectionType: "smart"})
	}
}
