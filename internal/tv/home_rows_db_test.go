package tv

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
)

// homeRowsFixture is a database of the test's own with one account of two
// profiles and two of the administrator's Home sections.
type homeRowsFixture struct {
	pool     *pgxpool.Pool
	repo     *Repository
	userID   int
	news     string // an admin Home section
	films    string // another
	profiles [2]string
}

func newHomeRowsFixture(t *testing.T) homeRowsFixture {
	t.Helper()
	pool := ownPool(t)
	f := homeRowsFixture{pool: pool, repo: NewRepository(pool), profiles: [2]string{"p-one", "p-two"}}
	ctx := t.Context()
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ('home-rows', 'user') RETURNING id`).Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	for _, p := range f.profiles {
		mustExecTV(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1)`, p, f.userID)
	}
	for title, id := range map[string]*string{"News today": &f.news, "Films tonight": &f.films} {
		if err := pool.QueryRow(ctx, `INSERT INTO page_sections (id, scope, section_type, title, position, enabled)
			VALUES ($1, 'home', 'recently_added', $2, 0, true) RETURNING id`, "sec-"+title[:4], title).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func mustExecTV(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec (%s): %v", sql, err)
	}
}

func favoritesRow(title string, after *string) HomeRow {
	return HomeRow{Title: title, Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 12, After: after, Enabled: true}
}

// The administrator's rows are replaced whole if still as read, keep their
// ids, and take every profile's choice about a dropped row with them; a
// profile's rows and choices are replaced whole, a choice names one of the
// administrator's rows only, and the bounds hold.
func TestHomeRowsStoreDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), []HomeRow{favoritesRow("Mine now", &f.news), favoritesRow("Second", nil)}); err != nil {
		t.Fatal(err)
	}
	admin, err := f.repo.AdminHomeRows(ctx)
	if err != nil || len(admin) != 2 {
		t.Fatalf("admin rows = %v, %v", admin, err)
	}
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), admin); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("a replace of a list that moved on: %v, want ErrStaleRevision", err)
	}

	own := []HomeRow{{Title: "Sport", Source: HomeRowSource{Source: HomeRowGroup, Group: "Sport"}, ItemLimit: 8, After: &f.films, Enabled: true}}
	choice := HomeRowChoice{RowID: admin[1].ID, Hidden: true}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", own, []HomeRowChoice{choice}); err != nil {
		t.Fatal(err)
	}
	mine, choices, err := f.repo.ProfileHomeRows(ctx, f.userID, f.profiles[0])
	if err != nil || len(mine) != 1 || len(choices) != 1 || !choices[0].Hidden || *mine[0].After != f.films {
		t.Fatalf("the profile's rows = %+v, %+v, %v", mine, choices, err)
	}
	// Saved again with its id, a row keeps it.
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", mine, choices); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := f.repo.ProfileHomeRows(ctx, f.userID, f.profiles[0]); len(again) != 1 || again[0].ID != mine[0].ID {
		t.Errorf("a row saved again with its id: %+v, want id %s", again, mine[0].ID)
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[1], "", nil, []HomeRowChoice{{RowID: mine[0].ID}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a choice about another profile's row: %v, want ErrNotFound", err)
	}
	var field *FieldError
	for _, bad := range []HomeRow{
		{Source: HomeRowSource{Source: HomeRowCollection}, ItemLimit: 5},
		{Source: HomeRowSource{Source: HomeRowFavorites, Group: "x"}, ItemLimit: 5},
		{Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 51},
		{Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 5, After: new("")},
	} {
		if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[1], "", []HomeRow{bad}, nil); !errors.As(err, &field) {
			t.Errorf("row %+v: %v, want a field error", bad, err)
		}
	}

	// The administrator drops the row the profile hid: the choice goes too.
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(admin), admin[:1]); err != nil {
		t.Fatal(err)
	}
	if _, choices, _ := f.repo.ProfileHomeRows(ctx, f.userID, f.profiles[0]); len(choices) != 0 {
		t.Errorf("a choice about a deleted row stayed: %+v", choices)
	}
	// A reset leaves the profile nothing of its own; an empty list leaves
	// the administrator none.
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if mine, choices, _ := f.repo.ProfileHomeRows(ctx, f.userID, f.profiles[0]); len(mine)+len(choices) != 0 {
		t.Errorf("after a reset the profile has %+v, %+v", mine, choices)
	}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", own, nil); err != nil {
		t.Fatal(err)
	}
	now, _ := f.repo.AdminHomeRows(ctx)
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(now), nil); err != nil {
		t.Fatal(err)
	}
	if left, _ := f.repo.AdminHomeRows(ctx); len(left) != 0 {
		t.Errorf("an empty list left the administrator %+v", left)
	}
	// A deleted profile takes its rows with it.
	mustExecTV(t, f.pool, `DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, f.userID, f.profiles[0])
	var left int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_home_rows WHERE profile_id = $1`, f.profiles[0]).Scan(&left); err != nil || left != 0 {
		t.Errorf("a deleted profile left %d rows (%v)", left, err)
	}
}

// A profile's rows go out and come back whole: an import of its own export
// changes nothing, an anchor on one of its own sections is found again after
// the sections were imported under new ids, every choice is exported, and a
// document of a row whose collection is not here leaves it out.
func TestHomeRowsExportImportDB(t *testing.T) {
	f := newHomeRowsFixture(t)
	ctx := t.Context()
	if err := f.repo.ReplaceAdminHomeRows(ctx, HomeRowsRevision(nil), []HomeRow{favoritesRow("Shown", nil), favoritesRow("Kept from you", nil)}); err != nil {
		t.Fatal(err)
	}
	admin, _ := f.repo.AdminHomeRows(ctx)
	shown, kept := admin[0], admin[1]
	t.Cleanup(SetHomeRowsAccess(func(context.Context, int, string) (HomeRowsAccess, error) {
		return HomeRowsAccess{LiveTV: true, Sees: func(HomeRowSource) (bool, error) { return true, nil }, Shown: map[string]bool{shown.ID: true}}, nil
	}))
	// One of the profile's own sections, as the user store keeps it.
	writeOwnSections := func(id string) {
		value, _ := json.Marshal([]map[string]any{{"ID": id, "ProfileID": f.profiles[0], "UserSectionType": "genre", "UserTitle": "Westerns", "UserConfig": `{"genre":"Western"}`, "IsUserAdded": true}})
		mustExecTV(t, f.pool, `INSERT INTO user_settings (user_id, key, value) VALUES ($1, 'section_overrides:home:', $2)
			ON CONFLICT (user_id, key) DO UPDATE SET value = excluded.value`, f.userID, string(value))
	}
	writeOwnSections("own-westerns")
	own := []HomeRow{
		{Title: "After my westerns", Source: HomeRowSource{Source: HomeRowFavorites}, ItemLimit: 6, After: new("own-westerns"), SortOrder: 0},
		{Title: "After the news", Source: HomeRowSource{Source: HomeRowGroup, Group: "News"}, ItemLimit: 9, After: &f.news, SortOrder: 1},
	}
	choices := []HomeRowChoice{{RowID: shown.ID, Hidden: true}, {RowID: kept.ID, Placed: true, After: &f.films}}
	if err := f.repo.ReplaceProfileHomeRows(ctx, f.userID, f.profiles[0], "", own, choices); err != nil {
		t.Fatal(err)
	}

	data := HomeRowsBackupData{}
	owner := userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]}
	target := userdata.Target{Owner: owner, SameServer: true, Now: time.Now()}
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	exp, err := data.Export(ctx, tx, owner, userdata.Keep{})
	if err != nil {
		t.Fatal(err)
	}
	// A backup carries every choice, one about a row the profile is not
	// shown now included: what it is shown is for an import to judge.
	if !containsText(exp.Data, kept.ID) || !containsText(exp.Data, shown.ID) {
		t.Errorf("the export left out a choice: %s", exp.Data)
	}
	if _, err := data.Validate(exp.Data); err != nil {
		t.Fatalf("the export does not validate: %v", err)
	}
	pending, err := data.Pending(ctx, tx, target, exp.Data)
	if err != nil || pending.Changed() {
		t.Errorf("an import of the profile's own export would change %+v (%v), want nothing", pending, err)
	}
	imported, err := data.Import(ctx, tx, target, exp.Data)
	if err != nil || imported.Changed() {
		t.Errorf("an import of the profile's own export changed %+v (%v), want nothing", imported, err)
	}

	// The sections come back under new ids, then the rows on top of them.
	writeOwnSections("own-westerns-new")
	other := userdata.Target{Owner: userdata.Owner{UserID: f.userID, ProfileID: f.profiles[0]}, SameServer: true, Now: time.Now()}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_home_rows WHERE profile_id = $1`, f.profiles[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := data.Import(ctx, tx, other, exp.Data); err != nil {
		t.Fatal(err)
	}
	back, _, err := (&Repository{db: tx}).ProfileHomeRows(ctx, f.userID, f.profiles[0])
	if err != nil || len(back) != 2 || back[0].After == nil || *back[0].After != "own-westerns-new" || *back[1].After != f.news {
		t.Fatalf("imported rows = %+v (%v), want the westerns row after the westerns' new id and the news row after the news", back, err)
	}

	// A row of a collection this server does not hold is left out.
	doc := []byte(`{"rows":[{"title":"Gone","source":"collection","collection_id":"col-elsewhere","group":"","item_limit":5,"after":null,"order":0}],"choices":[]}`)
	if res, err := data.Pending(ctx, tx, target, doc); err != nil || res.LeftOut != 1 {
		t.Errorf("a row of a collection not here: %+v (%v), want it left out", res, err)
	}
}

func containsText(data []byte, s string) bool { return strings.Contains(string(data), s) }
