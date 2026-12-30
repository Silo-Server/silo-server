package sections

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// onNowFixture is a database of the test's own whose Home holds only the
// sections a to e, in that order, d turned off.
type onNowFixture struct {
	pool *pgxpool.Pool
	repo *Repository
	tv   *tv.Repository
}

func newOnNowFixture(t *testing.T) onNowFixture {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := onNowFixture{pool: pool, repo: NewRepository(pool), tv: tv.NewRepository(pool)}
	f.exec(t, `DELETE FROM page_sections`)
	for i, id := range []string{"a", "b", "c", "d", "e"} {
		f.exec(t, `INSERT INTO page_sections (id, scope, section_type, title, position, enabled)
			VALUES ($1, 'home', 'recently_added', $1, $2, $3)`, id, i, id != "d")
	}
	return f
}

func (f onNowFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("exec (%s): %v", sql, err)
	}
}

// save stores the administrator's On Now rows, each a title and the section it is after
// ("" for the top), as the editor would.
func (f onNowFixture) save(t *testing.T, places ...[2]string) {
	t.Helper()
	rows := make([]tv.HomeRow, len(places))
	for i, place := range places {
		rows[i] = tv.HomeRow{Title: place[0], Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 10, Enabled: true}
		if place[1] != "" {
			rows[i].After = &place[1]
		}
	}
	if err := f.tv.ReplaceAdminHomeRows(t.Context(), f.revision(t), rows); err != nil {
		t.Fatal(err)
	}
}

func (f onNowFixture) rows(t *testing.T) []tv.HomeRow {
	t.Helper()
	rows, err := f.tv.AdminHomeRows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f onNowFixture) revision(t *testing.T) string { return tv.HomeRowsRevision(f.rows(t)) }

// expect compares the titles of the rows after section ("" for the top), in order.
func (f onNowFixture) expect(t *testing.T, section string, want ...string) {
	t.Helper()
	var got []string
	for _, row := range f.rows(t) {
		if row.After == nil && section == "" || row.After != nil && *row.After == section {
			got = append(got, row.Title)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("On Now rows after %q = %v, want %v", section, got, want)
	}
}

// Deleting Home sections keeps the administrator's On Now rows where they
// stood; it used to send them to the top. What a profile placed stays put.
func TestDeletingHomeSectionsKeepsOnNowRowsInPlaceDB(t *testing.T) {
	f := newOnNowFixture(t)
	ctx := t.Context()
	// Saved out of page order, as a drag leaves them: the page shows top,
	// under-a, under-b, under-c, under-e.
	f.save(t, [2]string{"under-e", "e"}, [2]string{"under-c", "c"}, [2]string{"top", ""}, [2]string{"under-b", "b"}, [2]string{"under-a", "a"})
	var user int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ('on-now', 'user') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO user_profiles (id, user_id, name) VALUES ('p', $1, 'p')`, user)
	b := "b"
	own := tv.HomeRow{Title: "own", Source: tv.HomeRowSource{Source: tv.HomeRowFavorites}, ItemLimit: 10, After: &b, Enabled: true}
	choice := tv.HomeRowChoice{RowID: f.rows(t)[0].ID, Placed: true, After: &b}
	if err := f.tv.ReplaceProfileHomeRows(ctx, user, "p", "", []tv.HomeRow{own}, []tv.HomeRowChoice{choice}); err != nil {
		t.Fatal(err)
	}
	mine, choices, err := f.tv.ProfileHomeRows(ctx, user, "p")
	if err != nil {
		t.Fatal(err)
	}
	personal := tv.ProfileHomeRowsRevision(mine, choices)
	read, stale := f.rows(t), f.revision(t)

	// A delete that is rolled back leaves the rows as they were.
	failed := errors.New("later failure")
	if err := f.repo.mutate(ctx, rowMutation("c"), func(ctx context.Context) error {
		return errors.Join(f.repo.delete(ctx, "c"), failed)
	}); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if f.revision(t) != stale {
		t.Error("a delete that was rolled back moved On Now rows")
	}

	for _, id := range []string{"c", "b"} {
		if err := f.repo.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	f.expect(t, "a", "under-a", "under-b", "under-c")
	// d is turned off, so Home would put a row after it at the top.
	if err := f.repo.Delete(ctx, "e"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "d")
	f.expect(t, "a", "under-a", "under-b", "under-c", "under-e")
	if err := f.tv.ReplaceAdminHomeRows(ctx, stale, read); !errors.Is(err, tv.ErrStaleRevision) {
		t.Errorf("saving rows read before the delete: %v, want ErrStaleRevision", err)
	}

	// Nothing is left before a.
	if err := f.repo.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "", "top", "under-a", "under-b", "under-c", "under-e")

	mine, choices, err = f.tv.ProfileHomeRows(ctx, user, "p")
	if err != nil || tv.ProfileHomeRowsRevision(mine, choices) != personal {
		t.Errorf("the profile's own places changed: %+v, %+v, %v", mine, choices, err)
	}

	// Only d, turned off, is before f: its row goes to the top, not after d.
	f.exec(t, `INSERT INTO page_sections (id, scope, section_type, title, position) VALUES ('f', 'home', 'recently_added', 'f', 9)`)
	f.save(t, [2]string{"under-f", "f"}, [2]string{"top", ""}, [2]string{"under-d", "d"}, [2]string{"under-d-too", "d"})
	if err := f.repo.Delete(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "", "top", "under-f")
	// Home shows the rows under d at the top too, by sort order, and they came first.
	if rows := f.rows(t); rows[len(rows)-1].Title != "under-f" {
		t.Errorf("last On Now row at the top is %q, want under-f", rows[len(rows)-1].Title)
	}
}

// Restoring Home's defaults keeps On Now rows at the top there and puts the
// others after the last default row. Restoring a library page moves none.
func TestRestoringHomeDefaultsKeepsOnNowRowsDB(t *testing.T) {
	f := newOnNowFixture(t)
	ctx := t.Context()
	f.save(t, [2]string{"under-c", "c"}, [2]string{"gone", "deleted-before"}, [2]string{"top", ""}, [2]string{"under-a", "a"})
	before := f.revision(t)
	var library int
	if err := f.pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', 'Films', true) RETURNING id`).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if _, err := f.repo.RestoreDefaults(ctx, "library", &library, DefaultLibrarySectionsForType(&library, "movies")); err != nil {
		t.Fatal(err)
	}
	if f.revision(t) != before {
		t.Error("restoring a library page moved On Now rows")
	}

	created, err := f.repo.RestoreDefaults(ctx, "home", nil, DefaultHomeSections(nil))
	if err != nil {
		t.Fatal(err)
	}
	f.expect(t, "", "top")
	f.expect(t, "deleted-before", "gone")
	f.expect(t, created[len(created)-1].ID, "under-a", "under-c")
}

// A delete that meets a save of the On Now rows on its way waits for it and
// moves the rows as that save left them.
func TestDeletingAHomeSectionKeepsAConcurrentOnNowEditDB(t *testing.T) {
	f := newOnNowFixture(t)
	ctx := t.Context()
	f.save(t, [2]string{"before", "b"})
	edit, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edit.Rollback(context.WithoutCancel(ctx)) }()
	// ReplaceAdminHomeRows's lock and write, held open.
	if _, err := edit.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, 0x484f4d45); err != nil {
		t.Fatal(err)
	}
	if _, err := edit.Exec(ctx, `UPDATE tv_home_rows SET title = 'edited', after_section = 'c', updated_at = now()`); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- f.repo.Delete(ctx, "c") }()
	for waiting := false; !waiting; {
		select {
		case err := <-deleted:
			t.Fatalf("the delete did not wait for the save: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	f.expect(t, "b", "edited")
}

// The first On Now row, saved while a delete or restore of the section it is
// after is already under way, is moved too: no row was there for the two to
// meet on, so it used to keep a section that is gone and stand at the top.
func TestChangingHomeSectionsMovesAFirstOnNowRowSavedMeanwhileDB(t *testing.T) {
	for name, change := range map[string]func(context.Context, *Repository) (string, error){
		"delete": func(ctx context.Context, r *Repository) (string, error) { return "b", r.Delete(ctx, "c") },
		"restore": func(ctx context.Context, r *Repository) (string, error) {
			created, err := r.RestoreDefaults(ctx, "home", nil, DefaultHomeSections(nil))
			if err != nil {
				return "", err
			}
			return created[len(created)-1].ID, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOnNowFixture(t)
			ctx := t.Context()
			// Holding c stops the change after it has read the page, before it
			// comes to the On Now rows.
			hold, err := f.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback(context.WithoutCancel(ctx)) }()
			if _, err := hold.Exec(ctx, `SELECT 1 FROM page_sections WHERE id = 'c' FOR UPDATE`); err != nil {
				t.Fatal(err)
			}
			type result struct {
				after string
				err   error
			}
			changed := make(chan result, 1)
			go func() {
				after, err := change(ctx, f.repo)
				changed <- result{after, err}
			}()
			for waiting := false; !waiting; {
				select {
				case r := <-changed:
					t.Fatalf("the change did not wait for the section: %v", r.err)
				case <-time.After(5 * time.Millisecond):
				}
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
			}
			f.save(t, [2]string{"first", "c"})
			if err := hold.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			r := <-changed
			if r.err != nil {
				t.Fatal(r.err)
			}
			f.expect(t, r.after, "first")
		})
	}
}
