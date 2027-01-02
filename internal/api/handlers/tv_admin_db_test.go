package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvAdminFixture drives the admin TV handler against a real database and a
// small seeded catalog. Everything it creates carries prefix and is removed
// when the test ends.
type tvAdminFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	repo   *tv.Repository
	h      *TVAdminHandler
	prefix string
	// clock is the time the handler works at.
	clock time.Time
}

func newTVAdminFixture(t *testing.T) *tvAdminFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	return newTVAdminFixtureAt(t, dsn)
}

// newTVAdminFixtureAt is newTVAdminFixture in the database dsn names: one of
// the test's own (dbtest.Own) for a test that fills the scheduled-channel
// limit, which counts every scheduled channel of the database.
func newTVAdminFixtureAt(t *testing.T, dsn string) *tvAdminFixture {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	f := &tvAdminFixture{t: t, pool: pool, repo: tv.NewRepository(pool), prefix: fmt.Sprintf("tv-admin-%d-", time.Now().UnixNano()),
		clock: time.Now().UTC().Truncate(time.Second)}
	f.h = NewTVAdminHandler(pool, tv.NewMaterializer(f.repo, tv.NewCatalogCandidates(catalog.NewBrowseRepository(pool), pool), nil))
	f.h.now = func() time.Time { return f.clock }
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM tv_channels WHERE starts_with(name, $1)`, f.prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM tv_collections WHERE starts_with(name, $1)`, f.prefix)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE starts_with(content_id, $1)`, f.prefix)
	})
	return f
}

func (f *tvAdminFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *tvAdminFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// library seeds a library holding movies of the given lengths in minutes,
// all of one genre, and returns its id and the movies' file ids.
func (f *tvAdminFixture) library(name, genre string, minutes ...int) (int, []int) {
	f.t.Helper()
	var folder int
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, f.prefix+name).Scan(&folder); err != nil {
		f.t.Fatalf("seed library: %v", err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder) })
	var files []int
	for i, m := range minutes {
		item := fmt.Sprintf("%s%s-movie-%d", f.prefix, name, i)
		f.exec(`INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', $1, ARRAY[$2])`, item, genre)
		f.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, item, folder)
		var file int
		if err := f.pool.QueryRow(context.Background(), `
			INSERT INTO media_files (content_id, media_folder_id, file_path, duration)
			VALUES ($1, $2, $3 || nextval(pg_get_serial_sequence('media_files', 'id')), $4) RETURNING id`,
			item, folder, "/"+f.prefix, m*60).Scan(&file); err != nil {
			f.t.Fatalf("seed file: %v", err)
		}
		files = append(files, file)
	}
	return folder, files
}

func (f *tvAdminFixture) account() int {
	f.t.Helper()
	var id int
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`,
		fmt.Sprintf("%saccount-%d", f.prefix, time.Now().UnixNano())).Scan(&id); err != nil {
		f.t.Fatalf("seed account: %v", err)
	}
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

func (f *tvAdminFixture) profile(userID int, name string, child bool) access.Scope {
	f.t.Helper()
	id := fmt.Sprintf("%s%s-%d", f.prefix, name, userID)
	f.exec(`INSERT INTO user_profiles (id, user_id, name, is_child) VALUES ($1, $2, $3, $4)`, id, userID, name, child)
	return access.Scope{UserID: userID, ProfileID: id}
}

// grant makes collectionIDs the whole set of allowances of profile, which
// for collections are its grants.
func (f *tvAdminFixture) grant(profile access.Scope, by int, collectionIDs ...string) {
	f.t.Helper()
	if _, err := f.h.ReplaceAdminTVAllowances(f.t.Context(), profileSubject(profile.UserID, profile.ProfileID), collectionTargets(collectionIDs...), by, nil); err != nil {
		f.t.Fatal(err)
	}
}

func profileSubject(userID int, profileID string) tv.AccessSubject {
	return tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: userID, ProfileID: profileID}
}

func collectionTargets(ids ...string) []tv.AccessTarget {
	targets := make([]tv.AccessTarget, len(ids))
	for i, id := range ids {
		targets[i] = tv.AccessTarget{Kind: tv.AccessTargetCollection, CollectionID: id}
	}
	return targets
}

func (f *tvAdminFixture) channel(name string) tv.AdminChannel {
	f.t.Helper()
	channel, err := f.h.CreateAdminTVChannel(f.t.Context(), tv.Channel{Name: f.prefix + name, Enabled: true})
	if err != nil {
		f.t.Fatalf("create channel %s: %v", name, err)
	}
	return channel
}

// rule puts a shuffle rule over libraries on a channel at its current
// revision and returns the channel and the write's warnings.
func (f *tvAdminFixture) rule(channelID string, selector tv.Selector) (tv.AdminChannel, []tv.ScheduleWarning) {
	f.t.Helper()
	current, err := f.h.GetAdminTVChannel(f.t.Context(), channelID)
	if err != nil {
		f.t.Fatalf("read channel: %v", err)
	}
	channel, warnings, err := f.h.PutAdminTVScheduleRule(f.t.Context(), channelID, current.Revision, tv.RuleEdit{Selector: selector, Ordering: tv.RuleOrderingShuffle})
	if err != nil {
		f.t.Fatalf("put rule %+v: %v", selector, err)
	}
	return channel, warnings
}

func (f *tvAdminFixture) collection(name string, channelIDs ...string) tv.AdminCollection {
	f.t.Helper()
	collection, err := f.h.CreateAdminTVCollection(f.t.Context(), tv.Collection{Name: f.prefix + name, DefaultVisible: true})
	if err != nil {
		f.t.Fatalf("create collection %s: %v", name, err)
	}
	if collection, err = f.h.ReplaceAdminTVCollectionChannels(f.t.Context(), collection.ID, collection.Revision, channelIDs); err != nil {
		f.t.Fatalf("fill collection %s: %v", name, err)
	}
	return collection
}

func (f *tvAdminFixture) slots(channelID string) []tv.Program {
	f.t.Helper()
	programs, err := f.repo.ListPrograms(f.t.Context(), tv.ProgramFilter{ChannelIDs: []string{channelID}})
	if err != nil {
		f.t.Fatalf("list slots: %v", err)
	}
	return programs
}

// onAir is the slot of a channel's timeline that is on air at at.
func (f *tvAdminFixture) onAir(channelID string, at time.Time) (tv.Program, error) {
	f.t.Helper()
	for _, slot := range f.slots(channelID) {
		if slot.Slot().OnAir(at) {
			return slot, nil
		}
	}
	return tv.Program{}, tv.ErrNotFound
}

// TestTVAdminChannelDeleteCascadesDB pins what deleting a channel removes: its
// rule, its slots, its place in a collection and a profile's favorite mark,
// and nothing of another channel's. A delete at a revision the channel no
// longer has removes nothing.
func TestTVAdminChannelDeleteCascadesDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 60, 60)
	gone, kept := f.channel("gone"), f.channel("kept")
	for _, id := range []string{gone.ID, kept.ID} {
		if _, warnings := f.rule(id, tv.Selector{LibraryIDs: []int{folder}}); len(warnings) != 0 {
			t.Fatalf("rule warnings: %v", warnings)
		}
	}
	collection := f.collection("both", gone.ID, kept.ID)
	viewer := f.profile(f.account(), "viewer", false)
	for _, id := range []string{gone.ID, kept.ID} {
		if err := f.repo.AddFavorite(ctx, viewer.UserID, viewer.ProfileID, id); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(channelID string) [4]int {
		return [4]int{
			f.count(`SELECT count(*) FROM tv_virtual_rules WHERE channel_id = $1`, channelID),
			min(f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1`, channelID), 1),
			f.count(`SELECT count(*) FROM tv_collection_channels WHERE channel_id = $1`, channelID),
			f.count(`SELECT count(*) FROM tv_profile_favorites WHERE channel_id = $1`, channelID),
		}
	}
	if got := rows(gone.ID); got != [4]int{1, 1, 1, 1} {
		t.Fatalf("before the delete the channel has rule, slots, membership, favorite = %v", got)
	}

	current, err := f.h.GetAdminTVChannel(ctx, gone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.DeleteAdminTVChannel(ctx, gone.ID, current.Revision-1); !errors.Is(err, tv.ErrStaleRevision) || rows(gone.ID) != [4]int{1, 1, 1, 1} {
		t.Fatalf("delete at a stale revision: %v, rows %v; want refused and nothing removed", err, rows(gone.ID))
	}
	if err := f.h.DeleteAdminTVChannel(ctx, gone.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	if got := rows(gone.ID); got != [4]int{} {
		t.Errorf("after the delete the channel still has rule, slots, membership, favorite = %v", got)
	}
	if got := rows(kept.ID); got != [4]int{1, 1, 1, 1} {
		t.Errorf("the other channel lost rows: %v", got)
	}
	if _, err := f.h.GetAdminTVChannel(ctx, gone.ID); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("deleted channel reads as %v", err)
	}
	if after, err := f.h.GetAdminTVCollection(ctx, collection.ID); err != nil || !slices.Equal(after.ChannelIDs, []string{kept.ID}) {
		t.Errorf("collection after the delete = %v, %v; want only the kept channel", after.ChannelIDs, err)
	}
	if err := f.h.DeleteAdminTVChannel(ctx, gone.ID, current.Revision); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("deleting it again: %v, want not found", err)
	}
}

// TestTVAdminCollectionDeleteCascadesDB pins what deleting a collection
// removes: its channel list and every profile's grant and hidden mark for it.
// Its channels stay, and a child that was granted only it sees no channel.
func TestTVAdminCollectionDeleteCascadesDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	channel := f.channel("one")
	gone, kept := f.collection("gone", channel.ID), f.collection("kept", channel.ID)
	account := f.account()
	child, adult := f.profile(account, "child", true), f.profile(account, "adult", false)
	f.grant(child, account, gone.ID)
	for _, id := range []string{gone.ID, kept.ID} {
		if err := f.repo.HideCollection(ctx, adult.UserID, adult.ProfileID, id); err != nil {
			t.Fatal(err)
		}
	}
	projector := tv.NewProjector(f.repo)
	if seen, _, err := projector.VisibleChannels(ctx, child, tv.ChannelQuery{}); err != nil || len(seen) != 1 {
		t.Fatalf("the granted child sees %d channels, %v; want 1", len(seen), err)
	}

	if err := f.h.DeleteAdminTVCollection(ctx, gone.ID, gone.Revision-1); !errors.Is(err, tv.ErrStaleRevision) {
		t.Fatalf("delete at a stale revision: %v", err)
	}
	if err := f.h.DeleteAdminTVCollection(ctx, gone.ID, gone.Revision); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"tv_collection_channels": 0, "tv_access_allowances": 0, "tv_profile_hidden_collections": 0} {
		if got := f.count(`SELECT count(*) FROM `+table+` WHERE collection_id = $1`, gone.ID); got != want {
			t.Errorf("%s still has %d rows of the deleted collection", table, got)
		}
	}
	if got := f.count(`SELECT count(*) FROM tv_profile_hidden_collections WHERE collection_id = $1`, kept.ID); got != 1 {
		t.Errorf("the other collection's hidden mark: %d rows, want 1", got)
	}
	if _, err := f.h.GetAdminTVChannel(ctx, channel.ID); err != nil {
		t.Errorf("the collection's channel went with it: %v", err)
	}
	if seen, _, err := projector.VisibleChannels(ctx, child, tv.ChannelQuery{}); err != nil || len(seen) != 0 {
		t.Errorf("after its only granted collection was deleted the child sees %d channels, %v; want none", len(seen), err)
	}
}

// TestTVAdminBulkEditIsAllOrNothingDB pins the bulk edit's atomicity in the
// store: when one edit of a batch is stale, names no channel, or does not
// validate, no channel of the batch changes, its revision included, and the
// error names the failing edit. A batch that is whole applies every edit.
func TestTVAdminBulkEditIsAllOrNothingDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	channels := []tv.AdminChannel{f.channel("a"), f.channel("b"), f.channel("c")}
	edit := func(i int, name string) tv.Channel {
		out := channels[i].Channel
		out.Name, out.Number = f.prefix+name, "7"
		return out
	}
	state := func() string {
		var out []tv.Channel
		for _, channel := range channels {
			current, err := f.h.GetAdminTVChannel(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, current.Channel)
		}
		raw, _ := json.Marshal(out)
		return string(raw)
	}
	before := state()

	stale := edit(1, "b2")
	stale.Revision--
	missing := edit(1, "b2")
	missing.ID = "no-such-channel"
	invalid := edit(1, "b2")
	invalid.Tags = []string{"x", "x"}
	for name, c := range map[string]struct {
		second tv.Channel
		want   error
	}{
		"stale":   {stale, tv.ErrStaleRevision},
		"missing": {missing, tv.ErrNotFound},
		"invalid": {invalid, tv.ErrInvalidInput},
	} {
		_, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit(0, "a2"), c.second, edit(2, "c2")})
		batch, ok := errors.AsType[*tv.BatchError](err)
		if !ok || batch.Index != 1 || !errors.Is(err, c.want) {
			t.Errorf("%s edit in the middle: %v; want a batch error at 1 wrapping %v", name, err, c.want)
		}
		if after := state(); after != before {
			t.Fatalf("%s edit in the middle changed the batch:\n%s\nwas\n%s", name, after, before)
		}
	}

	// Edits arrive in an order other than id order and answer in theirs.
	updated, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit(2, "c2"), edit(0, "a2"), edit(1, "b2")})
	if err != nil || len(updated) != 3 || updated[0].ID != channels[2].ID || updated[1].ID != channels[0].ID {
		t.Fatalf("whole batch: %v, %+v", err, updated)
	}
	for i, channel := range updated {
		if channel.Number != "7" || channel.Revision != 2 || channel.Name != f.prefix+[]string{"c2", "a2", "b2"}[i] {
			t.Errorf("edit %d applied as %+v", i, channel.Channel)
		}
	}
}

// TestTVAdminRuleEditKeepsTheSlotOnAirDB pins what a rule edit does to a
// channel's timeline: the slot on air stays as it was, id, times and file,
// so a viewer mid-film is not moved; every slot that starts after it follows
// the new rule at once, without waiting for the hourly run. The write bumps
// the channel's revision, and one made at the old revision changes nothing.
func TestTVAdminRuleEditKeepsTheSlotOnAirDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	first, firstFiles := f.library("first", "Drama", 60, 60, 60)
	second, secondFiles := f.library("second", "Comedy", 30, 30)
	created := f.channel("movies")

	withRule, warnings := f.rule(created.ID, tv.Selector{LibraryIDs: []int{first}})
	if len(warnings) != 0 || withRule.Revision != created.Revision+1 || withRule.Rule == nil || !withRule.Rule.AnchorAt.Equal(f.clock) {
		t.Fatalf("first rule: warnings %v, channel %+v, rule %+v", warnings, withRule.Channel, withRule.Rule)
	}
	// Twenty minutes into the first hour-long film.
	f.clock = f.clock.Add(20 * time.Minute)
	onAir, err := f.onAir(created.ID, f.clock)
	if err != nil || onAir.FileID == nil || !slices.Contains(firstFiles, *onAir.FileID) {
		t.Fatalf("slot on air before the edit = %+v, %v", onAir, err)
	}

	if _, _, err := f.h.PutAdminTVScheduleRule(ctx, created.ID, created.Revision, tv.RuleEdit{
		Selector: tv.Selector{LibraryIDs: []int{second}}, Ordering: tv.RuleOrderingShuffle,
	}); !errors.Is(err, tv.ErrStaleRevision) {
		t.Fatalf("rule write at the revision before the first rule: %v, want stale", err)
	}
	if stored, err := f.repo.GetRule(ctx, created.ID); err != nil || string(stored.Selector) != string(withRule.Rule.Selector) {
		t.Fatalf("a stale rule write changed the rule: %s, %v", stored.Selector, err)
	}

	edited, warnings := f.rule(created.ID, tv.Selector{LibraryIDs: []int{second}})
	if len(warnings) != 0 || edited.Revision != withRule.Revision+1 || edited.Rule.Revision != withRule.Rule.Revision+1 ||
		edited.Rule.Seed != withRule.Rule.Seed || !edited.Rule.AnchorAt.Equal(withRule.Rule.AnchorAt) {
		t.Fatalf("edited rule: warnings %v, channel revision %d, rule %+v; want both revisions bumped, seed and anchor kept", warnings, edited.Revision, edited.Rule)
	}
	still, err := f.onAir(created.ID, f.clock)
	if err != nil || still.ID != onAir.ID || !still.StartAt.Equal(onAir.StartAt) || !still.EndAt.Equal(onAir.EndAt) || *still.FileID != *onAir.FileID {
		t.Fatalf("slot on air after the edit = %+v, %v; want %+v untouched", still, err, onAir)
	}
	later := 0
	for _, slot := range f.slots(created.ID) {
		if !slot.StartAt.After(f.clock) {
			continue
		}
		later++
		if !slices.Contains(secondFiles, *slot.FileID) {
			t.Fatalf("slot starting %s plays file %d of the old rule; want only the new rule's files", slot.StartAt, *slot.FileID)
		}
	}
	if later == 0 {
		t.Fatal("no slot after the one on air")
	}
}

// TestTVAdminRuleRefusesWhatTheCatalogLacksDB pins a rule write's checks
// against the catalog: a selector that sets no field, or names a library,
// series or library collection that does not exist (a movie's id is not a
// series), is refused naming the field and stores nothing. One that is well
// formed and matches no file is stored and answers the warning.
func TestTVAdminRuleRefusesWhatTheCatalogLacksDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 60)
	movie := f.prefix + "main-movie-0"
	channel := f.channel("movies")

	for field, selector := range map[string]tv.Selector{
		"selector":                       {},
		"selector.library_ids":           {LibraryIDs: []int{folder, 2147480000}},
		"selector.series_id":             {SeriesID: movie},
		"selector.library_collection_id": {LibraryIDs: []int{folder}, LibraryCollectionID: f.prefix + "no-such-collection"},
	} {
		_, _, err := f.h.PutAdminTVScheduleRule(ctx, channel.ID, channel.Revision, tv.RuleEdit{Selector: selector, Ordering: tv.RuleOrderingOldest})
		if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != field {
			t.Errorf("selector %+v: %v; want refused at %s", selector, err, field)
		}
	}
	if _, _, err := f.h.PutAdminTVScheduleRule(ctx, channel.ID, channel.Revision, tv.RuleEdit{
		Selector: tv.Selector{Genres: []string{"Drama", "Drama"}}, Ordering: tv.RuleOrderingOldest,
	}); !errors.Is(err, tv.ErrInvalidInput) || !strings.Contains(err.Error(), "genres must be distinct") {
		t.Errorf("a genre named twice: %v; want refused by the selector's own rule for genres", err)
	}
	if _, _, err := f.h.PutAdminTVScheduleRule(ctx, channel.ID, channel.Revision, tv.RuleEdit{
		Selector: tv.Selector{LibraryIDs: []int{folder}}, Ordering: "random",
	}); !errors.Is(err, tv.ErrInvalidInput) {
		t.Errorf("an unknown ordering: %v; want refused", err)
	}
	if _, err := f.repo.GetRule(ctx, channel.ID); !errors.Is(err, tv.ErrNotFound) {
		t.Fatalf("a refused rule was stored: %v", err)
	}
	// Only a scheduled channel has a rule: a channel of another source kind,
	// which no admin route creates yet, is refused one.
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'tuner', $1)`, f.prefix+"tuner")
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, f.prefix+"tuner")
	})
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $1, '5.1', $1)`, f.prefix+"tuner")
	if _, _, err := f.h.PutAdminTVScheduleRule(ctx, f.prefix+"tuner", 1, tv.RuleEdit{
		Selector: tv.Selector{LibraryIDs: []int{folder}}, Ordering: tv.RuleOrderingOldest,
	}); !errors.Is(err, tv.ErrInvalidInput) || f.count(`SELECT count(*) FROM tv_virtual_rules WHERE channel_id = $1`, f.prefix+"tuner") != 0 {
		t.Errorf("a rule for a channel that is not scheduled: %v; want refused and not stored", err)
	}
	if current, _ := f.h.GetAdminTVChannel(ctx, channel.ID); current.Revision != channel.Revision {
		t.Fatalf("a refused rule moved the channel's revision to %d", current.Revision)
	}

	stored, warnings := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}, Genres: []string{f.prefix + "no-such-genre"}})
	if !slices.Equal(warnings, []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}) || stored.Rule == nil || len(f.slots(channel.ID)) != 0 {
		t.Fatalf("a rule that matches nothing: warnings %v, rule %+v, %d slots; want stored, warned, no slots", warnings, stored.Rule, len(f.slots(channel.ID)))
	}
	if _, warnings := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}, Genres: []string{"Drama"}}); len(warnings) != 0 || len(f.slots(channel.ID)) == 0 {
		t.Fatalf("a rule that matches a film: warnings %v, %d slots; want none and a timeline", warnings, len(f.slots(channel.ID)))
	}
}

// TestTVAdminTurningAChannelOnBuildsItsTimelineDB pins that a channel turned
// on has programs at once: the hourly run skips a channel that is off, so an
// edit that turns it on rebuilds it. An edit that leaves it off builds
// nothing.
func TestTVAdminTurningAChannelOnBuildsItsTimelineDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 60)
	channel, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "off", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	// The rule as an import or an earlier server version would have left it:
	// stored, with no timeline built.
	if _, err := f.repo.CreateRule(ctx, tv.Rule{ChannelID: channel.ID, Selector: json.RawMessage(fmt.Sprintf(`{"library_ids":[%d]}`, folder)),
		Ordering: tv.RuleOrderingShuffle, Seed: 1, AnchorAt: f.clock}); err != nil {
		t.Fatal(err)
	}
	renamed := channel.Channel
	renamed.Name = f.prefix + "still off"
	updated, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{renamed})
	if err != nil || len(f.slots(channel.ID)) != 0 {
		t.Fatalf("an edit that leaves the channel off: %v, %d slots; want none built", err, len(f.slots(channel.ID)))
	}
	on := updated[0].Channel
	on.Enabled = true
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{on}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.onAir(channel.ID, f.clock); err != nil {
		t.Fatalf("after the channel was turned on nothing is on air: %v", err)
	}
}

// TestTVAdminGrantShowsAChildExactlyThatCollectionDB pins the grant through
// the projection every viewer route reads: a child profile sees no channel
// until a collection is granted, then exactly that collection's channels. A
// grant is refused for a profile of another account and for a collection
// that does not exist or is named twice, and a refused write grants
// nothing. Deleting the profile removes its grants.
func TestTVAdminGrantShowsAChildExactlyThatCollectionDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	one, two, three := f.channel("one"), f.channel("two"), f.channel("three")
	kids, grown := f.collection("kids", one.ID, two.ID), f.collection("grown", three.ID)
	admin, family, other := f.account(), f.account(), f.account()
	child := f.profile(family, "child", true)
	projector := tv.NewProjector(f.repo)
	sees := func() []string {
		t.Helper()
		channels, _, err := projector.VisibleChannels(ctx, child, tv.ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(channels))
		for i, channel := range channels {
			ids[i] = channel.ID
		}
		slices.Sort(ids)
		return ids
	}
	grant := func(userID int, ids ...string) error {
		_, err := f.h.ReplaceAdminTVAllowances(ctx, profileSubject(userID, child.ProfileID), collectionTargets(ids...), admin, nil)
		return err
	}
	if got := sees(); len(got) != 0 {
		t.Fatalf("a child granted nothing sees %v", got)
	}

	// The profile is the family account's; under another account's id, or an
	// account that does not exist, there is no such profile.
	for _, userID := range []int{other, 2147480000} {
		if err := grant(userID, kids.ID); !errors.Is(err, tv.ErrNotFound) {
			t.Errorf("grant under account %d: %v; want not found", userID, err)
		}
		if _, err := f.h.AdminTVAllowances(ctx, profileSubject(userID, child.ProfileID)); !errors.Is(err, tv.ErrNotFound) {
			t.Errorf("reading grants under account %d: %v; want not found", userID, err)
		}
	}
	for name, ids := range map[string][]string{
		"a collection that does not exist": {kids.ID, f.prefix + "no-such-collection"},
		"a collection twice":               {kids.ID, kids.ID},
	} {
		err := grant(family, ids...)
		if refused, ok := errors.AsType[*tv.AllowanceError](err); !ok || refused.Index != 1 {
			t.Errorf("grant naming %s: %v; want refused at the second", name, err)
		}
	}
	if rows := f.count(`SELECT count(*) FROM tv_access_allowances WHERE profile_id = $1`, child.ProfileID); rows != 0 || len(sees()) != 0 {
		t.Fatalf("refused grants left %d rows and the child sees %v", rows, sees())
	}

	if err := grant(family, kids.ID); err != nil {
		t.Fatal(err)
	}
	want := []string{one.ID, two.ID}
	slices.Sort(want)
	if got := sees(); !slices.Equal(got, want) {
		t.Fatalf("the child granted the kids collection sees %v, want exactly %v", got, want)
	}

	// A guard that refuses, as a stale If-Match does, leaves the set alone.
	refused := errors.New("stale")
	if _, err := f.h.ReplaceAdminTVAllowances(ctx, profileSubject(family, child.ProfileID), collectionTargets(grown.ID), admin, func(current []tv.Allowance) error {
		if len(current) != 1 || current[0].Target.CollectionID != kids.ID || current[0].GrantedByUserID == nil || *current[0].GrantedByUserID != admin {
			t.Errorf("the guard saw %+v, want the stored grant", current)
		}
		return refused
	}); !errors.Is(err, refused) || !slices.Equal(sees(), want) {
		t.Fatalf("guarded replacement: %v, child sees %v; want refused and unchanged", err, sees())
	}
	if err := grant(family, grown.ID); err != nil {
		t.Fatal(err)
	}
	if got := sees(); !slices.Equal(got, []string{three.ID}) {
		t.Fatalf("after the grant was replaced the child sees %v, want only %s", got, three.ID)
	}

	f.exec(`DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, child.UserID, child.ProfileID)
	if rows := f.count(`SELECT count(*) FROM tv_access_allowances WHERE profile_id = $1`, child.ProfileID); rows != 0 {
		t.Errorf("a deleted profile left %d grants", rows)
	}
}

// TestTVAdminChannelWritesAreAuditedDB pins the audit row each channel write
// leaves, in the write's own transaction: who, which channel, and the fields
// that changed. A write that is refused leaves none.
func TestTVAdminChannelWritesAreAuditedDB(t *testing.T) {
	f := newTVAdminFixture(t)
	admin := f.account()
	folder, _ := f.library("main", "Drama", 60)
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPost, Pattern: "/api/v2/admin/tv/channels",
		Path: "/api/v2/admin/tv/channels", UserID: &admin})
	changed := tvAuditedFields

	channel, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "audited", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	created := audittest.One(t, f.pool, auditmutation.ActionTVChannelCreated, auditmutation.TargetTVChannel, channel.ID)
	if created.UserID == nil || *created.UserID != admin || created.StatusCode != http.StatusCreated ||
		audittest.Value(created.Change(t, "name").After) != `"`+f.prefix+`audited"` || created.Change(t, "name").Before != nil {
		t.Errorf("created row = %s", created.Raw)
	}

	edit := channel.Channel
	edit.Number = "12"
	stale := edit
	stale.Revision--
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{stale}); !errors.Is(err, tv.ErrStaleRevision) {
		t.Fatalf("stale edit: %v", err)
	}
	if rows := audittest.Rows(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, channel.ID); len(rows) != 0 {
		t.Fatalf("a refused edit left audit rows: %+v", rows)
	}
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
		t.Fatal(err)
	}
	updated := audittest.One(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, channel.ID)
	if !slices.Equal(changed(updated), []string{"number"}) || audittest.Value(updated.Change(t, "number").Before) != `""` ||
		audittest.Value(updated.Change(t, "number").After) != `"12"` {
		t.Errorf("updated row lists %v: %s; want the number alone, before and after", changed(updated), updated.Raw)
	}

	for _, selector := range []tv.Selector{{LibraryIDs: []int{folder}}, {LibraryIDs: []int{folder}, Genres: []string{"Drama"}}} {
		current, _ := f.h.GetAdminTVChannel(ctx, channel.ID)
		if _, _, err := f.h.PutAdminTVScheduleRule(ctx, channel.ID, current.Revision, tv.RuleEdit{Selector: selector, Ordering: tv.RuleOrderingOldest}); err != nil {
			t.Fatal(err)
		}
	}
	rows := audittest.Rows(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, channel.ID)
	if len(rows) != 3 || !slices.Equal(changed(rows[1]), []string{tvAuditFieldRule}) || rows[1].Change(t, tvAuditFieldRule).Before != nil ||
		!slices.Equal(changed(rows[2]), []string{tvAuditFieldRule}) || rows[2].Change(t, tvAuditFieldRule).Before == nil {
		t.Fatalf("rule write rows = %+v; want one row for the first rule and one changing it", rows)
	}

	current, _ := f.h.GetAdminTVChannel(ctx, channel.ID)
	if err := f.h.DeleteAdminTVChannel(ctx, channel.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	deleted := audittest.One(t, f.pool, auditmutation.ActionTVChannelDeleted, auditmutation.TargetTVChannel, channel.ID)
	if deleted.StatusCode != http.StatusNoContent || deleted.Change(t, "name").After != nil {
		t.Errorf("deleted row = %s", deleted.Raw)
	}
}

// TestTVAdminCollectionAndGrantWritesAreAuditedDB pins the audit rows of the
// collection writes and of a grant, which is recorded on the profile it is
// for; a grant write that changes nothing records nothing.
func TestTVAdminCollectionAndGrantWritesAreAuditedDB(t *testing.T) {
	f := newTVAdminFixture(t)
	admin, family := f.account(), f.account()
	child := f.profile(family, "child", true)
	channel := f.channel("member")
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPost, Pattern: "/api/v2/admin/tv/collections",
		Path: "/api/v2/admin/tv/collections", UserID: &admin})
	changed := tvAuditedFields

	collection, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "audited", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVCollectionCreated, auditmutation.TargetTVCollection, collection.ID)
	if _, err := f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, collection.Revision, []string{channel.ID}); err != nil {
		t.Fatal(err)
	}
	listed := audittest.One(t, f.pool, auditmutation.ActionTVCollectionUpdated, auditmutation.TargetTVCollection, collection.ID)
	if !slices.Equal(changed(listed), []string{tvAuditFieldChannels}) || audittest.Value(listed.Change(t, tvAuditFieldChannels).After) != `["`+channel.ID+`"]` {
		t.Errorf("channel list row = %s", listed.Raw)
	}

	profiles := []tv.ProfileRef{{UserID: family, ProfileID: child.ProfileID}}
	if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, collection.ID, profiles, admin); err != nil {
		t.Fatal(err)
	}
	granted := audittest.One(t, f.pool, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, child.ProfileID)
	if got := granted.Change(t, tvAuditFieldGrants); audittest.Value(got.Before) != `[]` || audittest.Value(got.After) != `["`+collection.ID+`"]` {
		t.Errorf("grant row = %s", granted.Raw)
	}
	// Granting what is already granted changes nothing and records nothing.
	if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, collection.ID, profiles, admin); err != nil {
		t.Fatal(err)
	}
	audittest.One(t, f.pool, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, child.ProfileID)

	current, err := f.h.GetAdminTVCollection(ctx, collection.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.h.DeleteAdminTVCollection(ctx, collection.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	deleted := audittest.One(t, f.pool, auditmutation.ActionTVCollectionDeleted, auditmutation.TargetTVCollection, collection.ID)
	if deleted.StatusCode != http.StatusNoContent || deleted.Change(t, "name").After != nil {
		t.Errorf("deleted row = %s", deleted.Raw)
	}
}

// tvAuditedFields lists the fields an audit row says changed.
func tvAuditedFields(row audittest.Row) []string {
	fields := make([]string, len(row.Changes))
	for i, change := range row.Changes {
		fields[i] = change.Field
	}
	return fields
}

// TestTVAdminWritesValidateAndTakeOnlyAuthoredFieldsDB pins two things about
// what a write stores. A channel or collection that does not validate is
// refused naming the field, on create and on edit, and stores nothing. And an
// edit changes only what an administrator authors: whatever else the edit
// carries (the source's presence flag, the artwork reference) is left as
// stored.
func TestTVAdminWritesValidateAndTakeOnlyAuthoredFieldsDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	refusedAt := func(err error, field string) bool {
		refused, ok := errors.AsType[*tv.FieldError](err)
		return ok && refused.Field == field
	}
	if _, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: " " + f.prefix + "padded", Enabled: true}); !refusedAt(err, "name") {
		t.Errorf("channel with a padded name: %v; want refused at name", err)
	}
	if _, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "far", SortOrder: tv.MaxSortOrder + 1}); !refusedAt(err, "sort_order") {
		t.Errorf("collection past the sort order range: %v; want refused at sort_order", err)
	}
	if n := f.count(`SELECT (SELECT count(*) FROM tv_channels WHERE name LIKE '%' || $1 || '%') + (SELECT count(*) FROM tv_collections WHERE starts_with(name, $1))`, f.prefix); n != 0 {
		t.Fatalf("refused creations stored %d rows", n)
	}

	collection := f.collection("listed")
	moved := collection.Collection
	moved.SortOrder = -tv.MaxSortOrder - 1
	if _, err := f.h.UpdateAdminTVCollection(ctx, moved); !refusedAt(err, "sort_order") {
		t.Errorf("collection edit past the sort order range: %v; want refused at sort_order", err)
	}
	if current, _ := f.h.GetAdminTVCollection(ctx, collection.ID); current.SortOrder != 0 || current.Revision != collection.Revision {
		t.Errorf("a refused collection edit stored sort order %d at revision %d", current.SortOrder, current.Revision)
	}

	channel := f.channel("authored")
	edit := channel.Channel
	edit.Callsign, edit.Present, edit.ArtworkRef, edit.SourceChannelID = "AUTH", false, "artwork/elsewhere", "other"
	updated, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit})
	if err != nil {
		t.Fatal(err)
	}
	if got := updated[0]; got.Callsign != "AUTH" || !got.Present || got.ArtworkRef != "" || got.SourceChannelID != channel.SourceChannelID {
		t.Errorf("edit stored %+v; want the callsign alone changed", got.Channel)
	}
}

// The order covers the entire database, including collections made by other tests.
func TestTVAdminCollectionOrderDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	a, b, c := f.collection("A"), f.collection("B"), f.collection("C")
	admin := f.account()
	const path = "/api/v2/admin/tv/collection-order"
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: path, Path: path, UserID: &admin})
	before := []string{a.ID, b.ID, c.ID}
	after := []string{c.ID, a.ID, b.ID}
	// A concurrent permission save takes a foreign-key lock per grant, in
	// arbitrary order. It must be able to take them even mid-reorder.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := f.repo.WithTx(tx).ReplaceCollectionOrder(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `SELECT id FROM tv_collections FOR KEY SHARE NOWAIT`); err != nil {
		t.Fatalf("reorder blocked a grant: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	save := f.h.ReplaceAdminTVCollectionOrder
	if err := save(ctx, before, []string{a.ID, b.ID, b.ID}); err == nil {
		t.Fatal("accepted duplicate collection")
	}
	if err := save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	if err := save(ctx, before, before); !errors.Is(err, tv.ErrStaleRevision) {
		t.Fatalf("stale order: %v", err)
	}
	if err := save(ctx, after, after); err != nil {
		t.Fatal(err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVCollectionUpdated, auditmutation.TargetTVCollection, "order")
	if err := f.h.DeleteAdminTVCollection(ctx, c.ID, c.Revision); !errors.Is(err, tv.ErrStaleRevision) {
		t.Fatalf("old collection validator after move: %v", err)
	}
	d := f.collection("D")
	if got, err := f.h.AdminTVCollectionOrder(ctx); err != nil || !slices.Equal(got, append(after, d.ID)) {
		t.Fatalf("order after creation: %v, %v", got, err)
	}
}

// TestTVAdminCollectionChannelsDB pins the channel list write: the list is
// stored whole in the order given, a later write in another order replaces
// it, and a list naming a channel twice or one that does not exist is
// refused at channel_ids and leaves the stored list and revision alone.
func TestTVAdminCollectionChannelsDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	one, two, three := f.channel("one"), f.channel("two"), f.channel("three")
	collection := f.collection("ordered", one.ID, two.ID, three.ID)
	reordered, err := f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, collection.Revision, []string{three.ID, one.ID})
	if err != nil || !slices.Equal(reordered.ChannelIDs, []string{three.ID, one.ID}) || reordered.Revision != collection.Revision+1 {
		t.Fatalf("reordered list = %v at revision %d, %v", reordered.ChannelIDs, reordered.Revision, err)
	}
	for name, ids := range map[string][]string{
		"a channel twice":               {one.ID, one.ID},
		"a channel that does not exist": {one.ID, f.prefix + "no-such-channel"},
	} {
		_, err := f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, reordered.Revision, ids)
		if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != "channel_ids" {
			t.Errorf("list naming %s: %v; want refused at channel_ids", name, err)
		}
	}
	if _, err := f.h.ReplaceAdminTVCollectionChannels(ctx, collection.ID, collection.Revision, []string{two.ID}); !errors.Is(err, tv.ErrStaleRevision) {
		t.Errorf("list write at a stale revision: %v", err)
	}
	if current, _ := f.h.GetAdminTVCollection(ctx, collection.ID); !slices.Equal(current.ChannelIDs, reordered.ChannelIDs) || current.Revision != reordered.Revision {
		t.Errorf("refused writes left %v at revision %d; want %v at %d", current.ChannelIDs, current.Revision, reordered.ChannelIDs, reordered.Revision)
	}
}

// TestTVAdminLineupLimitsDB pins the ceilings on what a server holds: the
// channel and the collection past the limit are refused, and one fits again
// once another is deleted.
func TestTVAdminLineupLimitsDB(t *testing.T) {
	// It fills the scheduled-channel limit, which counts every scheduled
	// channel of the database: in a database of its own, the count is the
	// test's, and no other test finds the lineup full.
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	ctx := t.Context()
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name)
		SELECT $1 || n, 'scheduled', $1 || n, $1 || n
		FROM generate_series(1, $2 - (SELECT count(*) FROM tv_channels WHERE source_id = 'scheduled')) AS n`, f.prefix+"fill-", tv.MaxScheduledChannels)
	if _, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "one too many", Enabled: true}); !errors.Is(err, tv.ErrLimitReached) {
		t.Fatalf("channel past the limit: %v, want the limit", err)
	}
	f.exec(`DELETE FROM tv_channels WHERE id = $1`, f.prefix+"fill-1")
	if _, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "fits", Enabled: true}); err != nil {
		t.Fatalf("channel after one was deleted: %v", err)
	}

	f.exec(`INSERT INTO tv_collections (id, name)
		SELECT $1 || n, $1 || n FROM generate_series(1, $2 - (SELECT count(*) FROM tv_collections)) AS n`, f.prefix+"fill-", tv.MaxCollections)
	if _, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "one too many", DefaultVisible: true}); !errors.Is(err, tv.ErrLimitReached) {
		t.Fatalf("collection past the limit: %v, want the limit", err)
	}
	f.exec(`DELETE FROM tv_collections WHERE id = $1`, f.prefix+"fill-1")
	if _, err := f.h.CreateAdminTVCollection(ctx, tv.Collection{Name: f.prefix + "fits", DefaultVisible: true}); err != nil {
		t.Fatalf("collection after one was deleted: %v", err)
	}
}
