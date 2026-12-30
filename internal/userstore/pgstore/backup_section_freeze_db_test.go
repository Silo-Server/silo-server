package pgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// sectionBackupFixture has two profiles on one account and a server row of
// Home, next to the rows a freeze or a lock alone still holds.
type sectionBackupFixture struct {
	pool     *pgxpool.Pool
	store    *PostgresUserStore
	src, dst string
	row      string
}

func newSectionBackupFixture(t *testing.T) *sectionBackupFixture {
	pool := testPool(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role) VALUES ($1::text, $1::text || '@example.invalid', 'x', 'user') RETURNING id`, "sb-"+suffix).Scan(&user); err != nil {
		t.Fatal(err)
	}
	store, err := NewPostgresProvider(pool).ForUser(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	f := &sectionBackupFixture{pool: pool, store: store.(*PostgresUserStore), src: "src-" + suffix, dst: "dst-" + suffix, row: "row-" + suffix}
	if _, err := pool.Exec(t.Context(), `INSERT INTO page_sections (id, scope, section_type, title) VALUES ($1, 'home', 'recently_added', 'Same title')`, f.row); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user)
		_, _ = pool.Exec(context.Background(), `DELETE FROM page_sections WHERE id = $1`, f.row)
	})
	for _, id := range []string{f.src, f.dst} {
		if err := f.store.CreateProfile(t.Context(), userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *sectionBackupFixture) export(t *testing.T, keep userdata.Keep) json.RawMessage {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	out, err := PreferencesBackupData{}.Export(t.Context(), tx, userdata.Owner{UserID: f.store.userID, ProfileID: f.src}, keep)
	if err != nil {
		t.Fatal(err)
	}
	return out.Data
}

// restore imports data into dst. Library 7 is 8 here, and any other is gone.
func (f *sectionBackupFixture) restore(t *testing.T, data json.RawMessage, change func(*userdata.Target)) userdata.Result {
	t.Helper()
	target := userdata.Target{Owner: userdata.Owner{UserID: f.store.userID, ProfileID: f.dst}, SameServer: true, Now: time.Now(),
		Library: func(id int) (int, bool) { return 8, id == 7 }}
	if change != nil {
		change(&target)
	}
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	res, err := PreferencesBackupData{}.Import(t.Context(), tx, target, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *sectionBackupFixture) home(t *testing.T, profile string) userstore.SectionPage {
	t.Helper()
	page, err := f.store.ReadSectionPage(t.Context(), profile, "home", "")
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func (f *sectionBackupFixture) save(t *testing.T, profile string, overrides ...userstore.SectionOverride) {
	t.Helper()
	if err := f.store.UpdateSectionOverrides(t.Context(), profile, "home", "", func(userstore.SectionPage) ([]userstore.SectionOverride, error) {
		return overrides, nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *sectionBackupFixture) freeze(t *testing.T, record string) {
	t.Helper()
	if err := f.store.UpdateSectionFreeze(t.Context(), f.src, func(string) (string, error) { return record, nil }); err != nil {
		t.Fatal(err)
	}
}

func freezeOf(t *testing.T, pages map[string][]userstore.FrozenSection) string {
	t.Helper()
	record, err := json.Marshal(userstore.SectionFreeze{Version: 1, FrozenAt: time.Unix(1700000000, 0).UTC(), Pages: pages})
	if err != nil {
		t.Fatal(err)
	}
	return string(record)
}

func frozenRow(id, config string) userstore.FrozenSection {
	return userstore.FrozenSection{ID: id, SectionDefinition: userstore.SectionDefinition{SectionType: "recently_added", Title: "Same title", ItemLimit: 20, Config: json.RawMessage(config)}}
}

func lockOn(config string) *userstore.SectionLock {
	base := frozenRow("", config).SectionDefinition
	return &userstore.SectionLock{Version: 1, Base: &base}
}

// A server backup restores a profile's frozen pages and locks on its own
// server: libraries are mapped, what has no counterpart is dropped and counted,
// and a frozen row keeps its id though the server has a new row like it. A lock
// that cannot be mapped goes, and the change to a row that is there stays.
func TestBackupKeepsSectionLocksAndFreezeDB(t *testing.T) {
	f := newSectionBackupFixture(t)
	f.freeze(t, freezeOf(t, map[string][]userstore.FrozenSection{
		"home":      {frozenRow("old-row", `{"library_ids":[7]}`), frozenRow("lost-row", `{"library_ids":[9]}`)},
		"library:7": {frozenRow("in-seven", `{}`)},
		"library:9": {frozenRow("in-nine", `{}`)},
	}))
	f.save(t, f.src,
		userstore.SectionOverride{ID: "a", SectionID: "old-row", Title: "Mine", Lock: lockOn(`{"filter_library_ids":[7,9]}`)},
		userstore.SectionOverride{ID: "b", SectionID: f.row, Hidden: true, Lock: lockOn(`{"filter_library_ids":[9]}`)},
		userstore.SectionOverride{ID: "d", SectionID: "lost-row", Hidden: true, Lock: lockOn(`{"library_ids":[9]}`)},
		userstore.SectionOverride{ID: "c", SectionID: "generated-row", Position: new(4), Lock: &userstore.SectionLock{Version: 1}})

	data := f.export(t, userdata.Keep{})
	res := f.restore(t, data, nil)
	if res.LeftOut != 3 || len(res.Notes) != 2 {
		t.Errorf("result = %+v; want the row and page of library 9 and the change to that row left out, in two notes", res)
	}
	home := f.home(t, f.dst)
	got := map[string]string{}
	for _, o := range home.Overrides {
		switch {
		case o.Lock == nil:
			got[o.SectionID] = fmt.Sprintf("not compared, hidden %v", o.Hidden)
		case o.Lock.Base == nil:
			got[o.SectionID] = "moved"
		default:
			got[o.SectionID] = o.Title + " over " + string(o.Lock.Base.Config)
		}
	}
	if want := map[string]string{"old-row": `Mine over {"filter_library_ids":[8]}`, "generated-row": "moved", f.row: "not compared, hidden true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("overrides = %v, want %v", got, want)
	}
	var freeze userstore.SectionFreeze
	if err := json.Unmarshal([]byte(home.Freeze), &freeze); err != nil {
		t.Fatal(err)
	}
	if rows := freeze.Pages["home"]; len(freeze.Pages) != 2 || len(freeze.Pages["library:8"]) != 1 || len(rows) != 1 || rows[0].ID != "old-row" ||
		string(rows[0].Config) != `{"library_ids":[8]}` || !freeze.FrozenAt.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("freeze = %+v", freeze)
	}
	if again := f.restore(t, data, nil); again.Changed() {
		t.Errorf("a second restore changed %+v", again)
	}
	if after := f.home(t, f.dst); !reflect.DeepEqual(after, home) {
		t.Errorf("a second restore left %+v, want %+v", after, home)
	}
}

// A locked row whose copy names a collection that is gone stays hidden after a
// restore, and restoring over the profile it came from changes nothing.
func TestBackupKeepsAHiddenRowOfAGoneCollectionDB(t *testing.T) {
	f := newSectionBackupFixture(t)
	f.save(t, f.src, userstore.SectionOverride{ID: "a", SectionID: f.row, Hidden: true, Lock: lockOn(`{"library_collection_id":"gone"}`)})
	data := f.export(t, userdata.Keep{})
	res := f.restore(t, data, nil)
	if got := f.home(t, f.dst).Overrides; len(got) != 1 || got[0].SectionID != f.row || !got[0].Hidden || got[0].Lock != nil || res.LeftOut != 0 {
		t.Errorf("restored %+v, %+v; want the row hidden and not compared", got, res)
	}
	if res := f.restore(t, data, func(target *userdata.Target) { target.ProfileID = f.src }); res.Changed() || f.home(t, f.src).Overrides[0].Lock == nil {
		t.Errorf("restoring over the same layout: %+v, %+v; want no change", res, f.home(t, f.src))
	}
}

// A profile with a freeze and no overrides keeps it. A backup from another
// server, and a file the profile could have edited, bring no pages, and the
// profile's own export holds none.
func TestFreezeTravelsOnlyInAServerBackupDB(t *testing.T) {
	f := newSectionBackupFixture(t)
	f.freeze(t, freezeOf(t, map[string][]userstore.FrozenSection{"home": {frozenRow("secret-row", `{}`)}}))
	data := f.export(t, userdata.Keep{})
	for name, tc := range map[string]struct {
		change  func(*userdata.Target)
		leftOut int
	}{
		"another server": {func(target *userdata.Target) { target.SameServer = false }, 1},
		"untrusted file": {func(target *userdata.Target) { target.Untrusted = true }, 0},
	} {
		if res := f.restore(t, data, tc.change); f.home(t, f.dst).Freeze != "" || res.LeftOut != tc.leftOut {
			t.Errorf("%s: %+v, freeze %q; want no freeze and %d left out", name, res, f.home(t, f.dst).Freeze, tc.leftOut)
		}
	}
	if own := string(f.export(t, userdata.Keep{OwnExport: true})); strings.Contains(own, "secret-row") || strings.Contains(own, "section_freeze") {
		t.Errorf("the profile's own export holds its frozen pages: %s", own)
	}
	f.restore(t, data, nil)
	if got, want := f.home(t, f.dst).Freeze, f.home(t, f.src).Freeze; got == "" || canonicalJSON(got) != canonicalJSON(want) {
		t.Errorf("restored freeze = %q, want %q", got, want)
	}

}

// A freeze record an import could not read must not make the backup unreadable.
// It is left out, and the log says for whom without what it held.
func TestBackupWarnsOfAnUnreadableFreezeDB(t *testing.T) {
	f := newSectionBackupFixture(t)
	var logged bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	f.export(t, userdata.Keep{})
	f.freeze(t, freezeOf(t, map[string][]userstore.FrozenSection{"home": {frozenRow("secret-row", `{}`)}}))
	f.export(t, userdata.Keep{})
	if logged.Len() != 0 {
		t.Errorf("warned about no freeze or a good one: %s", logged.String())
	}
	for _, record := range []string{`{"version":99,"pages":{"home":[{"id":"secret-row"}]}}`, `{"secret-row`} {
		logged.Reset()
		f.freeze(t, record)
		if doc := string(f.export(t, userdata.Keep{})); strings.Contains(doc, "section_freeze") {
			t.Errorf("exported an unreadable freeze: %s", doc)
		}
		if line := logged.String(); !strings.Contains(line, "level=WARN") || !strings.Contains(line, f.src) || strings.Contains(line, "secret-row") {
			t.Errorf("record %s logged %q, want a warning that names only the profile", record, line)
		}
	}
}

// Importing a layout that carries no locks keeps the lock of every row it
// repeats, and leaves the others to be compared with the server's page.
func TestLayoutWithoutLocksKeepsMatchingOnesDB(t *testing.T) {
	f := newSectionBackupFixture(t)
	override := func(title string) userstore.SectionOverride {
		return userstore.SectionOverride{ID: "a", SectionID: f.row, Title: title, Lock: lockOn(`{}`)}
	}
	f.save(t, f.src, override("Mine"))
	data := f.export(t, userdata.Keep{OwnExport: true})
	if strings.Contains(string(data), `"lock"`) {
		t.Fatalf("the profile's own export holds a lock: %s", data)
	}
	for title, kept := range map[string]bool{"Mine": true, "Other": false} {
		f.save(t, f.dst, override(title))
		res := f.restore(t, data, func(target *userdata.Target) { target.Untrusted = true })
		page := f.home(t, f.dst)
		if len(page.Overrides) != 1 || page.Overrides[0].Title != "Mine" || (page.Overrides[0].Lock != nil) != kept || (res.Updated == 0) != kept {
			t.Errorf("import over %q left %s, %+v; want the lock kept: %v", title, fmt.Sprint(page.Overrides), res, kept)
		}
	}
}
