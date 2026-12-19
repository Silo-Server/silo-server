package pgstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// allowanceFixture is one account with a primary profile ("parent"), a
// PG-limited profile ("kid") and an unlimited one ("teen"), six R-rated titles
// in one library, an episode of each of the two series, and three collections: a manual
// one the parent created (live), a smart one the parent created, and a manual
// one the teen created.
type allowanceFixture struct {
	pool    *pgxpool.Pool
	store   *PostgresUserStore
	allow   *TitleAllowances
	userID  int
	library int
	prefix  string
	episode string
	live    string
	smart   string
	teens   string
}

func (f allowanceFixture) id(suffix string) string { return f.prefix + "-" + suffix }

// manager is the primary profile writing at the PIN revision it was created
// with.
func (f allowanceFixture) manager() userstore.AllowanceManager {
	return userstore.AllowanceManager{UserID: f.userID, ProfileID: "parent"}
}

var allowanceFixtureTitles = map[string]string{
	"movie-allowed":    "movie",
	"movie-collection": "movie",
	"movie-smart":      "movie",
	"movie-other":      "movie",
	"movie-hidden":     "movie",
	"series-allowed":   "series",
	"series-hidden":    "series",
	"audiobook-live":   "audiobook",
}

func seedAllowanceFixture(t *testing.T) allowanceFixture {
	t.Helper()
	pool := testPool(t)
	ctx := context.Background()
	f := allowanceFixture{pool: pool, prefix: fmt.Sprintf("allow-%d", time.Now().UnixNano())}
	f.userID = seedTestUser(t, pool, f.prefix)
	f.episode = f.id("episode")
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, f.prefix,
	).Scan(&f.library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM users WHERE id = $1`, f.userID)
		_, _ = pool.Exec(cleanup, `DELETE FROM episode_libraries WHERE episode_id LIKE $1`, f.prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM episodes WHERE content_id LIKE $1`, f.prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id LIKE $1`, f.prefix+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = $1`, f.library)
	})
	for suffix, kind := range allowanceFixtureTitles {
		mustExec(`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age)
			VALUES($1,$2,$1,'released','{}','R',18)`, f.id(suffix), kind)
		mustExec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.id(suffix), f.library)
	}
	for episode, series := range map[string]string{f.episode: f.id("series-allowed"), f.id("episode-hidden"): f.id("series-hidden")} {
		mustExec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number) VALUES($1,$2,1,1)`, episode, series)
		mustExec(`INSERT INTO episode_libraries(episode_id,media_folder_id) VALUES($1,$2)`, episode, f.library)
	}

	f.store = newStore(pool, f.userID)
	f.allow = NewTitleAllowances(pool)
	// The first profile created is the primary one.
	for _, p := range []userstore.Profile{
		{ID: "parent", Name: "Parent"},
		{ID: "kid", Name: "Kid", MaxContentRating: "PG"},
		{ID: "teen", Name: "Teen"},
	} {
		if err := f.store.CreateProfile(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	collection := func(creator, kind, member string) string {
		t.Helper()
		c, err := f.store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: creator, Name: creator + kind + member, CollectionType: kind})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.AddCollectionItem(ctx, c.ID, f.id(member), 0); err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	f.live = collection("parent", "manual", "movie-collection")
	// A live collection allows only the movies and series it holds.
	if err := f.store.AddCollectionItem(ctx, f.live, f.id("audiobook-live"), 1); err != nil {
		t.Fatal(err)
	}
	f.smart = collection("parent", "smart", "movie-smart")
	f.teens = collection("teen", "manual", "movie-other")
	return f
}

func (f allowanceFixture) policyRevision(t *testing.T) int64 {
	t.Helper()
	var r int64
	if err := f.pool.QueryRow(context.Background(), `SELECT access_policy_revision FROM users WHERE id = $1`, f.userID).Scan(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

// allowAll writes the kid's allowances: two titles and all three collections.
func (f allowanceFixture) allowAll(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, id := range []string{"movie-allowed", "series-allowed"} {
		if changed, err := f.allow.SetTitleAllowance(ctx, f.manager(), "kid", f.id(id), true); err != nil || !changed {
			t.Fatalf("SetTitleAllowance(%s) = %v, %v", id, changed, err)
		}
	}
	if changed, err := f.allow.SetTitleAllowance(ctx, f.manager(), "kid", f.id("movie-allowed"), true); err != nil || changed {
		t.Fatalf("repeating an allowance = %v, %v; want no change", changed, err)
	}
	for _, id := range []string{f.live, f.smart, f.teens} {
		if _, err := f.allow.SetCollectionAllowance(ctx, f.manager(), "kid", id, true); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTitleAllowancesLiftProfileLimitsDB follows an allowance from its rows
// to what a limited profile sees: the profile read gathers direct allowances
// and the titles of live-allowed collections (a manual collection the primary
// profile created) and nothing from any other collection, and the catalog
// filter then admits an allowed movie and the episodes of an allowed series
// above the profile's ceiling while still hiding every other title above it.
// Skips unless SILO_TEST_DATABASE_URL names a migrated database.
func TestTitleAllowancesLiftProfileLimitsDB(t *testing.T) {
	f := seedAllowanceFixture(t)
	ctx := context.Background()

	before := f.policyRevision(t)
	f.allowAll(t)
	if got := f.policyRevision(t); got != before+5 {
		t.Fatalf("access_policy_revision = %d, want %d: each changing write advances it once and a repeat does not", got, before+5)
	}

	kid, err := f.store.GetProfile(ctx, "kid")
	if err != nil || kid == nil {
		t.Fatalf("GetProfile(kid) = %v, %v", kid, err)
	}
	want := []string{f.id("movie-allowed"), f.id("movie-collection"), f.id("series-allowed")}
	slices.Sort(want)
	if !slices.Equal(kid.AllowedTitleIDs, want) {
		t.Fatalf("AllowedTitleIDs = %v, want %v (no smart collection, no collection another profile created)", kid.AllowedTitleIDs, want)
	}

	t.Run("only the parent's manual collection is live", func(t *testing.T) {
		collections, err := f.allow.ListCollectionAllowances(ctx, f.userID, "kid")
		if err != nil {
			t.Fatal(err)
		}
		live := map[string]bool{}
		for _, c := range collections {
			live[c.CollectionID] = c.Live
		}
		if !live[f.live] || live[f.smart] || live[f.teens] || len(live) != 3 {
			t.Fatalf("collection allowances live = %v", live)
		}
	})

	t.Run("the catalog admits allowed titles and episodes only", func(t *testing.T) {
		limits := access.MaturityLimits{MaxContentRating: kid.MaxContentRating}.WithAllowedTitles(kid.AllowedTitleIDs)
		requested := []string{f.episode}
		for suffix := range allowanceFixtureTitles {
			requested = append(requested, f.id(suffix))
		}
		visible, err := catalog.NewLibraryItemRepository(f.pool).FilterAccessibleContentIDs(ctx, requested, []int{f.library}, nil, limits)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{f.id("movie-allowed"), f.id("movie-collection"), f.id("series-allowed"), f.episode} {
			if !visible[id] {
				t.Errorf("%s is allowed and must pass the PG ceiling", id)
			}
		}
		for _, suffix := range []string{"movie-smart", "movie-other", "movie-hidden", "audiobook-live"} {
			if visible[f.id(suffix)] {
				t.Errorf("%s is not allowed and must stay hidden", suffix)
			}
		}
	})

	t.Run("the profile's own allowances page newest first", f.checkTitlePages)

	t.Run("a title held several times is read once", func(t *testing.T) { f.checkReadOnce(t, want) })

	t.Run("episode reads admit only an allowed series' episodes", func(t *testing.T) { f.checkEpisodeReads(t, kid) })

	t.Run("copying a collection allows its movies and series once and then continues", f.checkCollectionCopy)

	t.Run("server collections lift limits live and pause when hidden", f.checkServerCollections)

	t.Run("a write after the manager's PIN changed is refused", func(t *testing.T) {
		if _, err := f.pool.Exec(ctx, `UPDATE user_profiles SET pin_revision = pin_revision + 1 WHERE user_id = $1 AND id = 'parent'`, f.userID); err != nil {
			t.Fatal(err)
		}
		changed, err := f.allow.SetTitleAllowance(ctx, f.manager(), "kid", f.id("movie-hidden"), true)
		if !errors.Is(err, userstore.ErrAllowanceManagerChanged) || changed {
			t.Fatalf("SetTitleAllowance with a stale PIN revision = %v, %v; want ErrAllowanceManagerChanged", changed, err)
		}
		var rows int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM profile_title_allowances WHERE user_id = $1 AND content_id = $2`, f.userID, f.id("movie-hidden")).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("refused write left %d rows (%v)", rows, err)
		}
	})

	t.Run("deleting the profile removes its allowances", func(t *testing.T) {
		if _, err := f.store.DeleteProfile(ctx, "kid"); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := f.pool.QueryRow(ctx, `
			SELECT (SELECT count(*) FROM profile_title_allowances WHERE user_id = $1)
			     + (SELECT count(*) FROM profile_collection_allowances WHERE user_id = $1)
			     + (SELECT count(*) FROM profile_server_collection_allowances WHERE user_id = $1)`, f.userID).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Fatalf("%d allowance rows outlived their profile", left)
		}
	})
}

// checkServerCollections verifies live allowances for stored, synced, and
// smart server collections: visible collections lift maturity limits for their
// movies and series, hiding a collection pauses it immediately, removing the
// last allowance on a smart collection prunes its materialized members, and a
// remaining row cascades with its profile.
func (f allowanceFixture) checkServerCollections(t *testing.T) {
	ctx := context.Background()
	repo := catalog.NewLibraryCollectionRepository(f.pool)
	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"srv-manual", "srv-synced", "srv-smart", "srv-hidden"} {
		mustExec(`INSERT INTO media_items(content_id,type,title,status,genres,content_rating,content_rating_age)
			VALUES($1,'movie',$1,'released','{}','R',18)`, f.id(suffix))
		mustExec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES($1,$2)`, f.id(suffix), f.library)
	}
	createServer := func(name, kind, visibility string) string {
		t.Helper()
		c, err := repo.Create(ctx, catalog.CreateLibraryCollectionInput{
			LibraryID: f.library, Slug: f.id("sc-" + name), Title: "Server " + name,
			CollectionType: kind, Visibility: visibility,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), c.ID) })
		return c.ID
	}
	manualID := createServer("manual", "manual", "visible")
	syncedID := createServer("synced", "mdblist", "visible")
	smartID := createServer("smart", "smart", "visible")
	hiddenID := createServer("hidden", "manual", "hidden")

	mustExec(`INSERT INTO library_collection_items(collection_id,media_item_id,position) VALUES($1,$2,0),($1,$3,1)`,
		manualID, f.id("srv-manual"), f.id("audiobook-live"))
	mustExec(`INSERT INTO library_collection_items(collection_id,media_item_id,position) VALUES($1,$2,0)`,
		syncedID, f.id("srv-synced"))
	mustExec(`INSERT INTO library_collection_items(collection_id,media_item_id,position) VALUES($1,$2,0)`,
		hiddenID, f.id("srv-hidden"))

	for _, id := range []string{manualID, syncedID, hiddenID, smartID} {
		if changed, err := f.allow.SetServerCollectionAllowance(ctx, f.manager(), "kid", id, true, nil); err != nil || !changed {
			t.Fatalf("SetServerCollectionAllowance(%s) = %v, %v", id, changed, err)
		}
	}
	mustExec(`INSERT INTO library_collection_smart_members(collection_id,media_item_id,rule_generation) VALUES($1,$2,0),($1,$3,0)`,
		smartID, f.id("srv-smart"), f.id("audiobook-live"))
	// Repeating an allowance is idempotent and changes no row.
	if changed, err := f.allow.SetServerCollectionAllowance(ctx, f.manager(), "kid", manualID, true, nil); err != nil || changed {
		t.Fatalf("repeating server collection allowance = %v, %v; want no change", changed, err)
	}

	kid, err := f.store.GetProfile(ctx, "kid")
	if err != nil || kid == nil {
		t.Fatalf("GetProfile(kid) = %v, %v", kid, err)
	}
	for _, suffix := range []string{"srv-manual", "srv-synced", "srv-smart"} {
		if !slices.Contains(kid.AllowedTitleIDs, f.id(suffix)) {
			t.Errorf("%s missing from AllowedTitleIDs %v", suffix, kid.AllowedTitleIDs)
		}
	}
	for _, suffix := range []string{"srv-hidden", "audiobook-live"} {
		if slices.Contains(kid.AllowedTitleIDs, f.id(suffix)) {
			t.Errorf("%s must not appear in AllowedTitleIDs %v", suffix, kid.AllowedTitleIDs)
		}
	}

	listed, err := f.allow.ListServerCollectionAllowances(ctx, f.userID, "kid")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]userstore.CollectionAllowance{}
	for _, row := range listed {
		byID[row.CollectionID] = row
	}
	if !byID[manualID].Live || !byID[syncedID].Live || !byID[smartID].Live || byID[hiddenID].Live {
		t.Fatalf("ListServerCollectionAllowances = %+v", byID)
	}

	f.checkServerCollectionAccountScope(t, manualID)

	// Hiding a previously visible server collection pauses it immediately.
	mustExec(`UPDATE library_collections SET visibility = 'hidden' WHERE id = $1`, syncedID)
	kid, err = f.store.GetProfile(ctx, "kid")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(kid.AllowedTitleIDs, f.id("srv-synced")) {
		t.Fatalf("hidden server collection %s still allowed srv-synced", syncedID)
	}

	// Removing the last allowance on a smart server collection prunes its materialized members.
	if changed, err := f.allow.SetServerCollectionAllowance(ctx, f.manager(), "kid", smartID, false, nil); err != nil || !changed {
		t.Fatalf("removing smart server collection = %v, %v", changed, err)
	}
	var smartLeft int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM library_collection_smart_members WHERE collection_id = $1`, smartID).Scan(&smartLeft); err != nil || smartLeft != 0 {
		t.Fatalf("smart members left after last allowance removed = %d (%v), want 0", smartLeft, err)
	}
}

// checkServerCollectionAccountScope verifies that revoking the account's
// library access to an allowed server collection pauses it immediately and
// stops its titles from passing.
func (f allowanceFixture) checkServerCollectionAccountScope(t *testing.T, manualID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE users SET library_ids = '{}'::integer[] WHERE id = $1`, f.userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = f.pool.Exec(context.Background(), `UPDATE users SET library_ids = NULL WHERE id = $1`, f.userID)
	}()
	kid, err := f.store.GetProfile(ctx, "kid")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(kid.AllowedTitleIDs, f.id("srv-manual")) {
		t.Fatalf("out-of-scope server collection %s still allowed srv-manual", manualID)
	}
	listedOut, err := f.allow.ListServerCollectionAllowances(ctx, f.userID, "kid")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range listedOut {
		if row.Live {
			t.Fatalf("out-of-scope server collection %s still reported live=true", row.CollectionID)
		}
	}
}

// checkCollectionCopy copies the live collection's titles: only movies and
// series not yet allowed are candidates, and allowed ones drop out so a
// repeated copy continues where the last stopped.
func (f allowanceFixture) checkCollectionCopy(t *testing.T) {
	ctx := context.Background()
	// movie-collection is allowed through the collection but not as a
	// title; the audiobook is never a candidate.
	page, err := f.allow.UnallowedCollectionTitles(ctx, f.userID, "kid", f.live, userstore.CollectionPosition{}, 10)
	if err != nil || len(page) != 1 || page[0].MediaItemID != f.id("movie-collection") {
		t.Fatalf("UnallowedCollectionTitles = %v, %v; want only the movie", page, err)
	}
	// Keyset paging: nothing comes after the last entry.
	if rest, err := f.allow.UnallowedCollectionTitles(ctx, f.userID, "kid", f.live, page[0], 10); err != nil || len(rest) != 0 {
		t.Fatalf("UnallowedCollectionTitles after the last entry = %v, %v; want none", rest, err)
	}
	ids := []string{page[0].MediaItemID, f.id("movie-smart")}
	for pass, want := range []int{2, 0} {
		added, err := f.allow.AllowTitles(ctx, f.manager(), "kid", ids)
		if err != nil || added != want {
			t.Fatalf("AllowTitles pass %d = %d, %v; want %d", pass, added, err, want)
		}
	}
	// Allowed titles drop out of the candidates, so a repeated copy of a
	// collection longer than one copy's cap reaches the rest.
	if left, err := f.allow.UnallowedCollectionTitles(ctx, f.userID, "kid", f.live, userstore.CollectionPosition{}, 10); err != nil || len(left) != 0 {
		t.Fatalf("UnallowedCollectionTitles after the copy = %v, %v; want none", left, err)
	}
}

// checkReadOnce adds a second live collection holding a title the first one
// holds and two the profile is allowed directly. The read's row bound counts
// distinct titles only when each title comes back once, however many live
// collections or direct allowances hold it.
func (f allowanceFixture) checkReadOnce(t *testing.T, want []string) {
	ctx := context.Background()
	overlap, err := f.store.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "parent", Name: "Overlap", CollectionType: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	for i, suffix := range []string{"movie-collection", "movie-allowed", "series-allowed"} {
		if err := f.store.AddCollectionItem(ctx, overlap.ID, f.id(suffix), i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.allow.SetCollectionAllowance(ctx, f.manager(), "kid", overlap.ID, true); err != nil {
		t.Fatal(err)
	}
	var raw []string
	if err := f.pool.QueryRow(ctx, `SELECT ARRAY(`+ProfileAllowedTitleIDsSQL("$1::integer", "$2::text")+`)`, f.userID, "kid").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	slices.Sort(raw)
	if !slices.Equal(raw, want) {
		t.Fatalf("allowed-title read = %v, want each of %v once", raw, want)
	}
}

// checkEpisodeReads reads episodes through the episode relation, which keys
// each row by the episode and rates it by its series: mixed search hydration
// and an episode-scope query both admit the allowed series' episode and hide
// the other R-rated series' one.
func (f allowanceFixture) checkEpisodeReads(t *testing.T, kid *userstore.Profile) {
	ctx := context.Background()
	filter := catalog.AccessFilter{
		AllowedLibraryIDs: []int{f.library},
		MaturityLimits:    access.MaturityLimits{MaxContentRating: kid.MaxContentRating}.WithAllowedTitles(kid.AllowedTitleIDs),
	}
	want := []string{f.episode}
	ids := func(items []*models.MediaItem) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.ContentID)
		}
		return out
	}

	candidates := []string{f.episode, f.id("episode-hidden")}
	hydrated, err := catalog.NewItemRepository(f.pool).GetSearchItemsByIDsWithAccess(ctx, candidates, filter)
	if err != nil || !slices.Equal(ids(hydrated), want) {
		t.Errorf("search hydration = %v, %v; want %v", ids(hydrated), err, want)
	}
	// A source predicate keeps the query on the episode relation, as an
	// episode-scope search does, rather than the episode_catalog_entries one.
	queried, _, err := (&catalog.QueryExecutor{Pool: f.pool, Scope: "episode",
		SourceWhere: "mi.content_id = ANY($1)", SourceArgs: []any{candidates}}).Preview(ctx,
		catalog.QueryDefinition{MediaScope: "episode", LibraryIDs: []int{f.library}}, filter, 10)
	if err != nil || !slices.Equal(ids(queried), want) {
		t.Errorf("episode-scope query = %v, %v; want %v", ids(queried), err, want)
	}
}

// checkTitlePages pages the kid's two direct allowances one at a time:
// newest first, each once, then an empty page; and the point lookup sees
// a direct allowance but not a title allowed only through a collection.
func (f allowanceFixture) checkTitlePages(t *testing.T) {
	ctx := context.Background()
	var got []string
	var after *userstore.ListKey
	for range 3 {
		page, err := f.allow.ListTitleAllowances(ctx, f.userID, "kid", after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		got = append(got, page[0].ContentID)
		after = &userstore.ListKey{AddedAt: page[0].CreatedAt, MediaItemID: page[0].ContentID}
	}
	if want := []string{f.id("series-allowed"), f.id("movie-allowed")}; !slices.Equal(got, want) {
		t.Fatalf("paged allowances = %v, want %v (newest first, each once)", got, want)
	}
	for id, want := range map[string]bool{f.id("movie-allowed"): true, f.id("movie-collection"): false} {
		if has, err := f.allow.HasTitleAllowance(ctx, f.userID, "kid", id); err != nil || has != want {
			t.Errorf("HasTitleAllowance(%s) = %v, %v; want %v", id, has, err, want)
		}
	}
}

// TestAdminAllowanceWriteQueuesBehindOwnershipTransferDB writes an allowance
// on an account as an administrator whose id is higher than the account's,
// while another transaction holds the account the way an ownership transfer
// between the two locks it first. The write must wait for the account before
// locking the administrator's, or the two deadlock when the transfer locks
// the administrator next.
func TestAdminAllowanceWriteQueuesBehindOwnershipTransferDB(t *testing.T) {
	f := seedAllowanceFixture(t)
	admin := seedTestUser(t, f.pool, f.prefix+"-admin")
	if admin < f.userID {
		t.Fatalf("admin id %d sorts before the account %d; the case needs it after", admin, f.userID)
	}
	// The audit row names the administrator, not the account it changes, as
	// on an admin allowance route (#5873). The household routes on main name
	// the account itself, which LockActors already took in id order.
	path := "/api/v2/admin/users/" + strconv.Itoa(f.userID) + "/profiles/kid/allowed-titles/" + f.id("movie-hidden")
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut,
		Pattern: "/api/v2/admin/users/{id}/profiles/{profile_id}/allowed-titles/{item_id}", Path: path, UserID: &admin})

	transfer, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transfer.Rollback(context.WithoutCancel(t.Context())) }()
	var holder int
	if err := transfer.QueryRow(t.Context(), `SELECT pg_backend_pid() FROM users WHERE id = $1 FOR UPDATE`, f.userID).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.allow.SetTitleAllowance(ctx, f.manager(), "kid", f.id("movie-hidden"), true)
		done <- err
	}()
	f.waitForAllowanceWrite(t, holder, done)
	// The transfer locks the administrator's account next.
	if _, err := transfer.Exec(t.Context(), `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, admin); err != nil {
		t.Fatalf("ownership transfer behind an allowance write: %v", err)
	}
	if err := transfer.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("allowance write behind an ownership transfer: %v", err)
	}
}

func (f allowanceFixture) waitForAllowanceWrite(t *testing.T, holder int, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for waiting := false; !waiting; {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, holder).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("allowance write finished while blocked: %v", err)
		case <-ctx.Done():
			t.Fatal("allowance write never waited for the other transaction")
		case <-tick.C:
		}
	}
}

// The household update checks the parent's PIN before changing the child's
// limits. Start the allowance write while that check holds the parent row.
// Both writes must be able to advance the account's policy revision.
func TestAllowanceWriteDuringProfilePolicyUpdateDB(t *testing.T) {
	f := seedAllowanceFixture(t)
	before := f.policyRevision(t)
	ctx := t.Context()
	done := make(chan error, 1)
	err := f.store.WithPreferenceSettingsTransaction(ctx, func(tx userstore.PreferenceSettingsWriter) error {
		ok, err := tx.CheckProfilePINRevision(ctx, "parent", 0)
		if err != nil || !ok {
			t.Fatalf("checking parent PIN revision: %t, %v", ok, err)
		}
		holder := tx.(userstore.AuditedProfileWriter).AuditTx().Conn().PgConn().PID()
		go func() {
			_, err := f.allow.SetTitleAllowance(ctx, f.manager(), "kid", f.id("movie-hidden"), true)
			done <- err
		}()
		f.waitForAllowanceWrite(t, int(holder), done)
		rating := "PG-13"
		return tx.UpdateProfile(ctx, "kid", userstore.UpdateProfileInput{MaxContentRating: &rating})
	})
	if err != nil {
		t.Fatalf("updating the profile during an allowance write: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("writing an allowance during a profile update: %v", err)
	}
	if got := f.policyRevision(t); got != before+2 {
		t.Fatalf("policy revision = %d, want %d after both writes", got, before+2)
	}
}
