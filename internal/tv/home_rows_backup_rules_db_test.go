package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// A server's backup carries every profile's rows and choices whatever is on
// or off when it is taken, and a restore of one asks no one outside its own
// transaction: a profile the restore has just created, and not committed,
// gets its rows and choices back.
func TestHomeRowsBackupCarriesEverythingAndRestoresInItsTransactionDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), []HomeRow{favoritesRow("Off for now", nil)}); err != nil {
		t.Fatal(err)
	}
	admin, _ := f.repo.AdminHomeRows(ctx)
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", []HomeRow{favoritesRow("Mine", &f.news)},
		[]HomeRowChoice{{RowID: admin[0].ID, Hidden: true}}); err != nil {
		t.Fatal(err)
	}
	// Live TV is off: the profile is shown nothing, and the backup is taken.
	t.Cleanup(SetHomeRowsAccess(func(context.Context, int, string) (HomeRowsAccess, error) {
		return HomeRowsAccess{}, errors.New("a backup or a restore asked what a profile is shown")
	}))
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exp, err := HomeRowsBackupData{}.Export(ctx, tx, userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]}, userdata.Keep{})
	if err != nil {
		t.Fatal(err)
	}
	if !containsText(exp.Data, admin[0].ID) || !containsText(exp.Data, "Mine") {
		t.Fatalf("the backup left out a row or a choice: %s", exp.Data)
	}
	// Restored onto a profile the restore creates in its transaction.
	if _, err := tx.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ('p-restored', $1, 'Restored')`, f.userID); err != nil {
		t.Fatal(err)
	}
	target := userdata.Target{Owner: userdata.Owner{UserID: f.userID, ProfileID: "p-restored"}, SameServer: true, Now: time.Now()}
	if _, err := (HomeRowsBackupData{}).Import(ctx, tx, target, exp.Data); err != nil {
		t.Fatalf("restoring onto a profile created in the restore: %v", err)
	}
	own, choices, err := (&Repository{db: tx}).ProfileHomeRows(ctx, f.userID, "p-restored")
	if err != nil || len(own) != 1 || len(choices) != 1 || !choices[0].Hidden {
		t.Fatalf("restored %+v and %+v (%v), want the row and the choice", own, choices, err)
	}
}

// One set of bounds holds for the write, the export and the import: a row at
// every bound is written, exported and taken back; one past a bound is
// refused by each alike; a document naming one administrator's row twice is
// refused before it is applied.
func TestHomeRowsBoundsAreOneSetDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	title := strings.Repeat("語", MaxHomeRowTitle)
	group := strings.Repeat("あ", MaxHomeRowGroup)
	collection := strings.Repeat("c", MaxHomeRowCollectionID)
	mustExecTV(t, f.pool, `INSERT INTO tv_collections (id, name, default_visible, sort_order) VALUES ($1, 'Long', true, 0)`, collection)
	// One of the profile's own sections with a large config, as the user store keeps one.
	config := `{"genre":"` + strings.Repeat("w", 4000) + `"}`
	value, _ := json.Marshal([]map[string]any{{"ID": "own-big", "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Big", "UserConfig": config, "IsUserAdded": true}})
	mustExecTV(t, f.pool, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, 'section_overrides:home:', $2)`, f.userID, string(value))
	rows := []HomeRow{
		{Title: title, Source: HomeRowSource{Source: HomeRowGroup, Group: group}, ItemLimit: MaxHomeRowItems, After: new("own-big"), Enabled: true},
		{Title: "Long id", Source: HomeRowSource{Source: HomeRowCollection, CollectionID: collection}, ItemLimit: 1, After: &f.news, SortOrder: 1, Enabled: true},
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", rows, nil); err != nil {
		t.Fatalf("a row at every bound was refused: %v", err)
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	data := HomeRowsBackupData{}
	exp, err := data.Export(ctx, tx, userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]}, userdata.Keep{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := data.Validate(exp.Data); err != nil {
		t.Fatalf("the export of a row at every bound does not validate: %v", err)
	}
	target := userdata.Target{Owner: userdata.Owner{UserID: f.userID, ProfileID: f.profiles[1]}, SameServer: true, Now: time.Now()}
	if res, err := data.Import(ctx, tx, target, exp.Data); err != nil || res.Added != 2 {
		t.Fatalf("the import of a row at every bound: %+v (%v), want both added", res, err)
	}

	past := map[string]HomeRow{
		"title":         {Title: title + "語", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1},
		"group":         {Source: HomeRowSource{Source: HomeRowGroup, Group: group + "あ"}, ItemLimit: 1},
		"collection_id": {Source: HomeRowSource{Source: HomeRowCollection, CollectionID: collection + "c"}, ItemLimit: 1},
		"NUL in title":  {Title: "a\x00b", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1},
	}
	for name, row := range past {
		var field *FieldError
		if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", []HomeRow{row}, nil); !errors.As(err, &field) {
			t.Errorf("a write past the %s bound: %v, want a field error", name, err)
		}
		doc := fmt.Sprintf(`{"rows":[{"title":%q,"source":%q,"collection_id":%q,"group":%q,"item_limit":1,"after":null,"order":0,"hidden":false}],"choices":[]}`,
			row.Title, row.Source.Source, row.Source.CollectionID, row.Source.Group)
		if _, err := data.Validate(json.RawMessage(doc)); err == nil {
			t.Errorf("a document past the %s bound validates", name)
		}
	}
	// The database holds the same bounds.
	for name, insert := range map[string]string{
		"collection_id": `INSERT INTO tv_home_rows (id, title, source, collection_id, item_limit) VALUES ('db-long-id', '', 'collection', '` + collection + `c', 1)`,
		"group":         `INSERT INTO tv_home_rows (id, title, source, group_name, item_limit) VALUES ('db-long-group', '', 'group', '` + group + `あ', 1)`,
	} {
		if _, err := f.pool.Exec(ctx, insert); err == nil {
			t.Errorf("the database took a row past the %s bound", name)
		}
	}
	twice := `{"rows":[],"choices":[{"row":"r1","hidden":true,"placed":false,"after":null,"order":0},{"row":"r1","hidden":false,"placed":false,"after":null,"order":1}]}`
	if _, err := data.Validate(json.RawMessage(twice)); err == nil {
		t.Error("a document naming one administrator's row twice validates")
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", []HomeRow{{ID: "x", Title: "a", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1},
		{ID: "x", Title: "b", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1}}, nil); err == nil {
		t.Error("a write naming one of its rows twice was taken")
	}
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), []HomeRow{{ID: "y", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1},
		{ID: "y", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 1}}); err == nil {
		t.Error("an administrator's write naming one row twice was taken")
	}
}

// An anchor is found again only when it names one section: two sections
// that both answer it put the row at the top rather than after a guess; an
// id is trusted only from this server and for a section of the same kind;
// one of the profile's own sections is told apart by its config when its
// kind and title are shared; and a malformed anchor is refused.
func TestHomeRowsAnchorsAreFoundOnlyWhenOneSectionAnswersDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	// A second admin section of the news' kind and title.
	mustExecTV(t, f.pool, `INSERT INTO page_sections (id, scope, section_type, title, position, enabled)
		VALUES ('sec-twin', 'home', 'recently_added', 'News today', 1, true)`)
	value, _ := json.Marshal([]map[string]any{
		{"ID": "own-a", "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Mine", "UserConfig": `{"genre":"A"}`, "IsUserAdded": true},
		{"ID": "own-b", "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Mine", "UserConfig": `{"genre": "B"}`, "IsUserAdded": true},
		{"ID": "own-c", "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Same", "UserConfig": `{}`, "IsUserAdded": true},
		{"ID": "own-d", "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Same", "UserConfig": `{}`, "IsUserAdded": true},
	})
	mustExecTV(t, f.pool, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, 'section_overrides:home:', $2)`, f.userID, string(value))
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	page, err := readHomePage(ctx, tx, userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]})
	if err != nil {
		t.Fatal(err)
	}
	str := func(s *string) string {
		if s == nil {
			return "top"
		}
		return *s
	}
	for _, c := range []struct {
		name       string
		anchor     homeAnchor
		sameServer bool
		want       string
	}{
		{"this server's id", homeAnchor{Section: &homeAdminSection{ID: f.news, Type: "recently_added", Title: "News today"}}, true, f.news},
		{"another server's id that is here too", homeAnchor{Section: &homeAdminSection{ID: f.news, Type: "recently_added", Title: "News today"}}, false, "top"},
		{"an id of another kind", homeAnchor{Section: &homeAdminSection{ID: f.news, Type: "genre", Title: "News today"}}, true, "top"},
		{"a kind and title two sections share", homeAnchor{Section: &homeAdminSection{ID: "elsewhere", Type: "recently_added", Title: "News today"}}, true, "top"},
		{"a kind and title one section has", homeAnchor{Section: &homeAdminSection{ID: "elsewhere", Type: "recently_added", Title: "Films tonight"}}, false, f.films},
		{"an own section told apart by config, written another way", homeAnchor{Own: &homeOwnSection{Type: "genre", Title: "Mine", Config: `{ "genre" : "B" }`}}, true, "own-b"},
		{"two own sections alike", homeAnchor{Own: &homeOwnSection{Type: "genre", Title: "Same", Config: `{}`}}, true, "top"},
	} {
		if got := str(page.sectionOf(&c.anchor, c.sameServer, func(config string) string { return config })); got != c.want {
			t.Errorf("%s: after %s, want %s", c.name, got, c.want)
		}
	}
	for _, bad := range []string{
		`{"section":{"id":"a","type":"t","title":""},"own":{"type":"t","title":"","config":"{}"}}`,
		`{}`,
		`{"section":{"id":"","type":"t","title":""}}`,
		`{"own":{"type":"","title":"x","config":"{}"}}`,
	} {
		doc := `{"rows":[{"title":"x","source":"favorites","collection_id":"","group":"","item_limit":1,"after":` + bad + `,"order":0,"hidden":false}],"choices":[]}`
		if _, err := (HomeRowsBackupData{}).Validate(json.RawMessage(doc)); err == nil {
			t.Errorf("a malformed anchor %s validates", bad)
		}
	}
}

// An import takes the rows lock before any row is written (userdata.Preparer).
func TestHomeRowsImportTakesItsLockFirstDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	var preparer userdata.Preparer
	if p, ok := any(HomeRowsBackupData{}).(userdata.Preparer); ok {
		preparer = p
	} else {
		t.Fatal("HomeRowsBackupData takes no lock up front")
	}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := preparer.Prepare(ctx, tx, []userdata.Prepared{{Owner: userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]}}}); err != nil {
		t.Fatal(err)
	}
	var free bool
	if err := f.pool.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, homeRowsLockClass, int32(f.userID)).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free {
		_, _ = f.pool.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, homeRowsLockClass, int32(f.userID))
		t.Error("the rows lock was free while an import had prepared")
	}
}

// A document's text fields hold what the store does: each bound in bytes
// covers the store's bound in characters, four bytes to a character at most.
func TestHomeRowsDocumentBoundsCoverTheStores(t *testing.T) {
	bound := func(typ reflect.Type, field string) int {
		f, _ := typ.FieldByName(field)
		if n, err := strconv.Atoi(f.Tag.Get("bound")); err == nil {
			return n
		}
		return 1024 // userdata's default
	}
	entry := reflect.TypeFor[homeRowEntry]()
	for field, chars := range map[string]int{"Title": MaxHomeRowTitle, "Group": MaxHomeRowGroup, "CollectionID": MaxHomeRowCollectionID} {
		if got := bound(entry, field); got < 4*chars {
			t.Errorf("homeRowEntry.%s holds %d bytes, less than %d characters may take", field, got, chars)
		}
	}
	if got := bound(reflect.TypeFor[homeOwnSection](), "Config"); got != 65536 {
		t.Errorf("an own section's config holds %d bytes, want the user store's 65536", got)
	}
}

// A profile may have On Now rows while the administrator has an enabled one
// or it has one of its own, enabled; otherwise it has none.
func TestHomeRowsAreKnownToExistCheaplyDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	has := func() bool {
		t.Helper()
		ok, err := f.repo.HasHomeRows(ctx, f.userID, f.profiles[0])
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if has() {
		t.Error("a profile with no rows anywhere has some")
	}
	off := favoritesRow("Off", nil)
	off.Enabled = false
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), []HomeRow{off}); err != nil {
		t.Fatal(err)
	}
	if has() {
		t.Error("the administrator's disabled row counts")
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[1], "", []HomeRow{favoritesRow("Theirs", nil)}, nil); err != nil {
		t.Fatal(err)
	}
	if has() {
		t.Error("another profile's row counts")
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", []HomeRow{favoritesRow("Mine", nil)}, nil); err != nil {
		t.Fatal(err)
	}
	if !has() {
		t.Error("the profile's own row does not count")
	}
	// Both branches probe the (user_id, profile_id) index on its leading column.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	rows, err := tx.Query(ctx, "EXPLAIN "+hasHomeRowsQuery, f.userID, f.profiles[0])
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "Index Cond: ((user_id IS NULL) AND (profile_id IS NULL))") {
		t.Errorf("the administrator's branch is no index probe:\n%s", plan.String())
	}
}

// Two of the profile's own sections of one kind and title are told apart by
// their configs as the section import stored them: with the libraries and
// collections they name mapped to this server's, as that import maps them.
func TestHomeRowsAnchorsAreFoundOnRemappedSectionsDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	value, _ := json.Marshal([]map[string]any{
		{"ID": "own-a", "ProfileID": f.profiles[0], "UserSectionType": "collection", "UserTitle": "Picks", "UserConfig": `{"library_collection_id":"local-1"}`, "IsUserAdded": true},
		{"ID": "own-b", "ProfileID": f.profiles[0], "UserSectionType": "collection", "UserTitle": "Picks", "UserConfig": `{"library_collection_id":"local-2"}`, "IsUserAdded": true},
	})
	mustExecTV(t, f.pool, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, 'section_overrides:home:', $2)`, f.userID, string(value))
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	page, err := readHomePage(ctx, tx, userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]})
	if err != nil {
		t.Fatal(err)
	}
	// Another server's collection remote-2 is this server's local-2.
	target := userdata.Target{Owner: userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]},
		Collections: func(_ context.Context, _ string, ids []string) (map[string]string, error) {
			out := map[string]string{}
			for _, id := range ids {
				if id == "remote-2" {
					out[id] = "local-2"
				}
			}
			return out, nil
		}}
	anchor := homeAnchor{Own: &homeOwnSection{Type: "collection", Title: "Picks", Config: `{"library_collection_id":"remote-2"}`}}
	got := page.sectionOf(&anchor, false, func(config string) string { return mappedConfig(ctx, target, config) })
	if got == nil || *got != "own-b" {
		t.Errorf("the row stands after %v, want own-b, the section remote-2 became", got)
	}
}
