package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// CreateAdminTVChannel creates one scheduled channel with no rule and no
// collection.
func (h *TVAdminHandler) CreateAdminTVChannel(ctx context.Context, in tv.Channel) (tv.AdminChannel, error) {
	out, err := h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{Channel: in}}, false)
	if err != nil {
		if batch, ok := err.(*tv.BatchError); ok { //nolint:errorlint // returned unwrapped above
			err = batch.Err
		}
		return tv.AdminChannel{}, err
	}
	return out[0].AdminChannel, nil
}

// libraryRule is a rule that plays a library's titles, in the shape of
// sources and a filter.
func libraryRule(folder int, ordering tv.RuleOrdering) *tv.RuleEdit {
	return &tv.RuleEdit{Content: &tv.Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{folder}}}, Ordering: ordering}
}

// tvRowCounts counts the rows a creation could write.
func (f *tvAdminFixture) tvRowCounts() [4]int {
	return [4]int{
		f.count(`SELECT count(*)::int FROM tv_channels`),
		f.count(`SELECT count(*)::int FROM tv_virtual_rules`),
		f.count(`SELECT count(*)::int FROM tv_collection_channels`),
		f.count(`SELECT count(*)::int FROM tv_epg_programs`),
	}
}

// TestTVAdminCreateInOneWriteDB pins a creation that carries a rule and
// collections: the channel, its rule and its place at the end of each
// collection are stored together and audited, its timeline is built before
// the answer, and a draft that cannot be stored whole stores nothing.
func TestTVAdminCreateInOneWriteDB(t *testing.T) {
	f := newTVAdminFixture(t)
	auditor := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPost, Pattern: "/api/v2/admin/tv/channels",
		Path: "/api/v2/admin/tv/channels", UserID: &auditor})
	folder, files := f.library("main", "Drama", 90, 60)
	first := f.channel("first")
	listed := f.collection("listed", first.ID)
	other := f.collection("other")

	out, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{
		Channel: tv.Channel{Name: f.prefix + "made", Enabled: true, GuideMinSeconds: tv.DefaultGuideMinSeconds},
		Rule:    libraryRule(folder, tv.RuleOrderingOldest), CollectionIDs: []string{other.ID, listed.ID},
	}}, false)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	made := out[0]
	if made.Rule == nil || made.Rule.Ordering != tv.RuleOrderingOldest || made.Rule.BuiltAt == nil || made.HorizonAt == nil ||
		!slices.Equal(made.CollectionIDs, slices.Sorted(slices.Values([]string{listed.ID, other.ID}))) || len(made.Warnings) != 0 {
		t.Fatalf("created channel = rule %+v, horizon %v, collections %v, warnings %v", made.Rule, made.HorizonAt, made.CollectionIDs, made.Warnings)
	}
	played := map[int]bool{}
	for _, slot := range f.slots(made.ID) {
		played[*slot.FileID] = true
	}
	if !played[files[0]] || !played[files[1]] {
		t.Fatalf("the new channel's timeline plays %v, want both files of the library", played)
	}
	after, err := f.h.GetAdminTVCollection(ctx, listed.ID)
	if err != nil || !slices.Equal(after.ChannelIDs, []string{first.ID, made.ID}) || after.Revision == listed.Revision {
		t.Fatalf("the collection lists %v at revision %d (was %d), %v; want the new channel at its end and a new revision",
			after.ChannelIDs, after.Revision, listed.Revision, err)
	}
	audittest.One(t, f.pool, auditmutation.ActionTVChannelCreated, auditmutation.TargetTVChannel, made.ID)
	if rule := audittest.One(t, f.pool, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel, made.ID); rule.Change(t, tvAuditFieldRule).After == nil {
		t.Error("the rule stored with the channel left no audit row of its own")
	}
	if rows := audittest.Rows(t, f.pool, auditmutation.ActionTVCollectionUpdated, auditmutation.TargetTVCollection, listed.ID); len(rows) == 0 {
		t.Error("joining a collection left no audit row on the collection")
	}

	// All or nothing: a collection that does not exist, a rule that names a
	// library that does not, and a rule on what a viewer watched.
	before := f.tvRowCounts()
	for name, draft := range map[string]tv.ChannelDraft{
		"an unknown collection": {Channel: tv.Channel{Name: f.prefix + "no"}, Rule: libraryRule(folder, tv.RuleOrderingShuffle), CollectionIDs: []string{listed.ID, f.prefix + "none"}},
		"an unknown library":    {Channel: tv.Channel{Name: f.prefix + "no"}, Rule: libraryRule(2147483000, tv.RuleOrderingShuffle)},
		"a per-viewer rule": {Channel: tv.Channel{Name: f.prefix + "no"}, Rule: &tv.RuleEdit{Ordering: tv.RuleOrderingShuffle, Content: &tv.Content{Filter: &catalog.QueryDefinition{
			LibraryIDs: []int{folder}, Groups: []catalog.QueryGroup{{Match: "all", Rules: []catalog.QueryRule{{Field: "favorited", Op: "is", Value: true}}}}}}}},
	} {
		_, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{draft}, false)
		if batch, ok := errors.AsType[*tv.BatchError](err); !ok || batch.Index != 0 || !errors.Is(err, tv.ErrInvalidInput) {
			t.Errorf("%s: %v, want the draft refused", name, err)
		}
	}
	if got := f.tvRowCounts(); got != before {
		t.Fatalf("refused creations changed the stored rows from %v to %v", before, got)
	}
}

// bulkDrafts seeds what a bulk creation's tests share: a library, an empty
// one, a collection and a channel that holds a number, and four drafts: two
// with rules and no number, one with the held number, one with neither.
func (f *tvAdminFixture) bulkDrafts() (drafts []tv.ChannelDraft, held tv.ChannelDraftResult, listed tv.AdminCollection) {
	f.t.Helper()
	folder, _ := f.library("main", "Drama", 90, 60, 30)
	empty, _ := f.library("empty", "Drama")
	listed = f.collection("listed")
	// A number no other test's channel has.
	number := strconv.Itoa(900000 + int(f.clock.Unix()%90000))
	made, err := f.h.CreateAdminTVChannels(f.t.Context(), []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "numbered", Number: number}}}, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return []tv.ChannelDraft{
		{Channel: tv.Channel{Name: f.prefix + "a", Enabled: true}, AutoNumber: true, Rule: libraryRule(folder, tv.RuleOrderingShuffleShows), CollectionIDs: []string{listed.ID}},
		{Channel: tv.Channel{Name: f.prefix + "b", Enabled: true}, AutoNumber: true, Rule: libraryRule(empty, tv.RuleOrderingShuffle)},
		{Channel: tv.Channel{Name: f.prefix + "c", Number: number}, CollectionIDs: []string{listed.ID}},
		{Channel: tv.Channel{Name: f.prefix + "d"}},
	}, made[0], listed
}

// TestTVAdminBulkCreateDryRunDB pins that a dry run writes nothing, not a
// channel, a rule, a membership, a slot or an audit row, and answers each
// draft's number and how many titles its rule selects.
func TestTVAdminBulkCreateDryRunDB(t *testing.T) {
	f := newTVAdminFixture(t)
	auditor := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPost, Pattern: "/api/v2/admin/tv/channels/bulk-create",
		Path: "/api/v2/admin/tv/channels/bulk-create", UserID: &auditor})
	drafts, held, _ := f.bulkDrafts()
	if numbers, err := f.h.AdminTVChannelNumbers(ctx, held.Number); err != nil || len(numbers.UsedBy) != 1 || numbers.UsedBy[0].ID != held.ID {
		t.Fatalf("channel numbers = %+v, %v; want the number held by the channel just made", numbers, err)
	}

	before := f.tvRowCounts()
	audited := f.count(`SELECT count(*)::int FROM activity_log`)
	dry, err := f.h.CreateAdminTVChannels(ctx, drafts, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if got := f.tvRowCounts(); got != before || f.count(`SELECT count(*)::int FROM activity_log`) != audited {
		t.Fatalf("a dry run changed the stored rows from %v to %v, or wrote an audit row", before, got)
	}
	if dry[0].ID != "" || !dry[0].Counted || dry[0].Movies != 3 || dry[0].Series != 0 || !dry[1].Counted || dry[1].Movies != 0 || dry[2].Counted {
		t.Fatalf("dry run counts = %+v", dry)
	}
	if dry[2].Number != held.Number || !dry[2].NumberInUse || dry[0].NumberInUse || len(dry[2].NumberUsedBy) != 1 ||
		dry[2].NumberUsedBy[0].ID != held.ID || dry[3].Number != "" || len(dry[0].Warnings) != 0 {
		t.Fatalf("dry run numbers = %+v", dry)
	}
	// The two drafts without a number count on from the largest in use, one
	// after the other. Another test's channel can raise where that starts.
	first, _ := strconv.Atoi(dry[0].Number)
	base, _ := strconv.Atoi(held.Number)
	if first <= base || dry[1].Number != strconv.Itoa(first+1) {
		t.Fatalf("dry run proposes numbers %q and %q; want consecutive numbers past %s", dry[0].Number, dry[1].Number, held.Number)
	}
}

// TestTVAdminBulkCreateDB pins the bulk creation's write: every channel is
// created with its rule and its place in its collections, the ones that are
// on are built, and each says what its build and its number found.
func TestTVAdminBulkCreateDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	drafts, held, listed := f.bulkDrafts()
	made, err := f.h.CreateAdminTVChannels(ctx, drafts, false)
	if err != nil {
		t.Fatalf("bulk create: %v", err)
	}
	if made[0].ID == "" || made[0].Number != made[0].Channel.Number || made[0].Rule == nil || len(made[0].Warnings) != 0 || made[0].HorizonAt == nil ||
		!slices.Equal(made[1].Warnings, []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}) {
		t.Fatalf("bulk create = %+v", made)
	}
	if !made[2].NumberInUse || len(made[2].NumberUsedBy) != 1 || made[2].NumberUsedBy[0].ID != held.ID || made[2].Rule != nil || made[3].Number != "" {
		t.Fatalf("bulk create numbers = %+v", made)
	}
	// Two drafts that ask for one unused number are both told so.
	shared := strconv.Itoa(800000 + int(f.clock.Unix()%90000))
	pair, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{
		{Channel: tv.Channel{Name: f.prefix + "pair-1", Number: shared}}, {Channel: tv.Channel{Name: f.prefix + "pair-2", Number: shared}},
	}, false)
	if err != nil || !pair[0].NumberInUse || !pair[1].NumberInUse || len(pair[0].NumberUsedBy) != 1 || pair[0].NumberUsedBy[0].ID != pair[1].ID {
		t.Fatalf("two drafts on one number = %+v, %v; want each told of the other", pair, err)
	}
	if list, err := f.h.GetAdminTVCollection(ctx, listed.ID); err != nil || !slices.Equal(list.ChannelIDs, []string{made[0].ID, made[2].ID}) {
		t.Fatalf("the collection lists %v, %v; want the two drafts that named it, in draft order", list.ChannelIDs, err)
	}
}

// TestTVAdminBulkCreateIsAtomicDB pins that one draft that cannot be stored
// leaves none of its request's drafts created, and that a request is bounded.
func TestTVAdminBulkCreateIsAtomicDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 90)
	before := f.tvRowCounts()
	_, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{
		{Channel: tv.Channel{Name: f.prefix + "ok"}, Rule: libraryRule(folder, tv.RuleOrderingShuffle)},
		{Channel: tv.Channel{Name: f.prefix + "bad"}, CollectionIDs: []string{f.prefix + "none"}},
	}, false)
	if batch, ok := errors.AsType[*tv.BatchError](err); !ok || batch.Index != 1 {
		t.Fatalf("a batch with a bad second draft: %v, want it named", err)
	}
	if got := f.tvRowCounts(); got != before {
		t.Fatalf("a refused batch changed the stored rows from %v to %v", before, got)
	}
	// A dry run refuses what the write refuses: a collection that does not
	// exist, and one named twice.
	listed := f.collection("listed")
	for name, ids := range map[string][]string{"unknown": {f.prefix + "none"}, "twice": {listed.ID, listed.ID}} {
		_, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "dry"}, CollectionIDs: ids}}, true)
		if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != tvFieldCollectionIDs {
			t.Errorf("a dry run of a draft with a collection named %s: %v, want refused at %s", name, err, tvFieldCollectionIDs)
		}
	}
	if _, err := f.h.CreateAdminTVChannels(ctx, make([]tv.ChannelDraft, tv.MaxChannelDrafts+1), true); !errors.Is(err, tv.ErrInvalidInput) {
		t.Errorf("one draft past the limit: %v, want refused", err)
	}
}

// TestTVAdminDuplicateDB pins a channel's copy: the same rule, seed and
// anchor, the same collections, tags and guide minimum; turned off, with no
// timeline, its own number and a name that says what it is.
func TestTVAdminDuplicateDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 90)
	listed := f.collection("listed")
	out, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{
		Channel: tv.Channel{Name: f.prefix + "original", Enabled: true, Tags: []string{"films"}, Color: "teal", GuideMinSeconds: 120, Callsign: "ORIG"},
		Rule:    libraryRule(folder, tv.RuleOrderingNewest), CollectionIDs: []string{listed.ID},
	}}, false)
	if err != nil {
		t.Fatal(err)
	}
	original := out[0]

	copied, err := f.h.DuplicateAdminTVChannel(ctx, original.ID, "", "")
	if err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if copied.ID == original.ID || copied.Enabled || copied.Name != original.Name+" (copy)" || copied.Number == "" || copied.Callsign != "ORIG" ||
		!slices.Equal(copied.Tags, []string{"films"}) || copied.Color != "teal" || copied.GuideMinSeconds != 120 ||
		!slices.Equal(copied.CollectionIDs, []string{listed.ID}) || copied.Rule == nil ||
		string(copied.Rule.Selector) != string(original.Rule.Selector) || copied.Rule.Ordering != original.Rule.Ordering ||
		copied.Rule.Seed != original.Rule.Seed || !copied.Rule.AnchorAt.Equal(original.Rule.AnchorAt) {
		t.Fatalf("copy = %+v with rule %+v; original rule %+v", copied.Channel, copied.Rule, original.Rule)
	}
	if slots := f.slots(copied.ID); len(slots) != 0 {
		t.Errorf("a copy that is off has %d slots", len(slots))
	}
	named, err := f.h.DuplicateAdminTVChannel(ctx, original.ID, f.prefix+"second", copied.Number)
	if err != nil || named.Name != f.prefix+"second" || named.Number != copied.Number ||
		!named.NumberInUse || len(named.NumberUsedBy) != 1 || named.NumberUsedBy[0].ID != copied.ID {
		t.Fatalf("a named copy = %+v, warnings %v, used by %v, %v", named.Channel, named.Warnings, named.NumberUsedBy, err)
	}
	if _, err := f.h.DuplicateAdminTVChannel(ctx, f.prefix+"none", "", ""); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("a copy of a channel that does not exist: %v", err)
	}
	// An edit that gives a channel a number another has says which.
	edit := original.Channel
	edit.Number = copied.Number
	updated, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit})
	if err != nil || !updated[0].NumberInUse || len(updated[0].NumberUsedBy) != 2 {
		t.Fatalf("an edit to a number in use = warnings %v, used by %v, %v", updated[0].Warnings, updated[0].NumberUsedBy, err)
	}
}

// The original keeps a film that left the list mid-program. An untouched
// copy must join that film in progress and continue with the same next
// program. An edit made before activation must take effect immediately.
func TestTVAdminActivateDuplicateDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, files := f.library("main", "Drama", 60, 60, 60)
	collection := f.prefix + "play"
	f.exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type)
		VALUES ($1, $2, $1, $1, 'manual')`, collection, folder)
	f.exec(`INSERT INTO library_collection_items (collection_id, media_item_id, position)
		VALUES ($1, $2, 0), ($1, $3, 1)`, collection, f.prefix+"main-movie-0", f.prefix+"main-movie-1")
	rule := tv.RuleEdit{Content: &tv.Content{Sources: tv.ContentSources{LibraryCollectionIDs: []string{collection}}}, Ordering: tv.RuleOrderingCollection}
	original := f.channel("original")
	if _, _, err := f.h.PutAdminTVScheduleRule(ctx, original.ID, original.Revision, rule); err != nil {
		t.Fatal(err)
	}
	start := f.clock
	f.clock = start.Add(15 * time.Minute)
	f.exec(`DELETE FROM library_collection_items WHERE collection_id = $1 AND position = 0`, collection)
	f.exec(`INSERT INTO library_collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 2)`, collection, f.prefix+"main-movie-2")
	if _, err := f.h.materializer.Materialize(ctx, original.ID, f.clock); err != nil {
		t.Fatal(err)
	}
	for _, edited := range []bool{false, true} {
		duplicate, err := f.h.DuplicateAdminTVChannel(ctx, original.ID, "", "")
		if err != nil {
			t.Fatal(err)
		}
		channel := duplicate.Channel
		if edited {
			if _, _, err := f.h.PutAdminTVScheduleRule(ctx, duplicate.ID, duplicate.Revision, tv.RuleEdit{}); !errors.Is(err, tv.ErrInvalidInput) {
				t.Fatalf("invalid rule: %v", err)
			}
			if rejected, err := f.h.GetAdminTVChannel(ctx, duplicate.ID); err != nil || rejected.Enabled || rejected.HorizonAt != nil {
				t.Fatalf("rejected edit activated a channel: %+v, %v", rejected, err)
			}
			// Two edits while the channel is off. No viewer has tuned
			// the first edit, even when its timeline was already built.
			other, _ := f.library("other", "Comedy", 15)
			first, _ := f.rule(duplicate.ID, tv.Selector{LibraryIDs: []int{other}})
			changed, _, err := f.h.PutAdminTVScheduleRule(ctx, duplicate.ID, first.Revision, rule)
			if err != nil {
				t.Fatal(err)
			}
			channel = changed.Channel
		}
		channel.Enabled = true
		if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{channel}); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			at := f.clock.Add(time.Duration(i) * time.Hour)
			slot, err := f.onAir(duplicate.ID, at)
			want := files[i]
			if edited {
				want = files[1+i%2]
			}
			wantStart := start.Add(time.Duration(i) * time.Hour)
			if err != nil || *slot.FileID != want || !slot.StartAt.Equal(wantStart) {
				t.Errorf("edited %t, hour %d: %+v, %v, want file %d starting at %v", edited, i, slot, err, want, wantStart)
			}
		}
	}
}

// TestTVAdminChannelCollectionsDB pins memberships set from the channel: it
// leaves and joins, a collection it stays in keeps its order and revision,
// and a set that cannot be stored changes nothing.
func TestTVAdminChannelCollectionsDB(t *testing.T) {
	f := newTVAdminFixture(t)
	auditor := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/channels/{channel_id}/collections",
		Path: "/api/v2/admin/tv/channels/{channel_id}/collections", UserID: &auditor})
	one, two, three := f.channel("one"), f.channel("two"), f.channel("three")
	stays := f.collection("stays", one.ID, two.ID)
	leaves := f.collection("leaves", two.ID, one.ID, three.ID)
	joins := f.collection("joins", three.ID)

	channel, err := f.h.ReplaceAdminTVChannelCollections(ctx, one.ID, []string{joins.ID, stays.ID})
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if want := slices.Sorted(slices.Values([]string{joins.ID, stays.ID})); !slices.Equal(channel.CollectionIDs, want) || channel.Revision != one.Revision {
		t.Fatalf("the channel is listed by %v at revision %d; want %v and its revision unchanged (%d)", channel.CollectionIDs, channel.Revision, want, one.Revision)
	}
	for name, tc := range map[string]struct {
		before  tv.AdminCollection
		want    []string
		changed bool
	}{
		"stays":  {stays, []string{one.ID, two.ID}, false},
		"leaves": {leaves, []string{two.ID, three.ID}, true},
		"joins":  {joins, []string{three.ID, one.ID}, true},
	} {
		got, err := f.h.GetAdminTVCollection(ctx, tc.before.ID)
		if err != nil || !slices.Equal(got.ChannelIDs, tc.want) || (got.Revision != tc.before.Revision) != tc.changed {
			t.Errorf("%s lists %v at revision %d (was %d), %v; want %v, changed %t", name, got.ChannelIDs, got.Revision, tc.before.Revision, err, tc.want, tc.changed)
		}
		if rows := audittest.Rows(t, f.pool, auditmutation.ActionTVCollectionUpdated, auditmutation.TargetTVCollection, tc.before.ID); (len(rows) > 0) != tc.changed {
			t.Errorf("%s has %d audit rows; changed %t", name, len(rows), tc.changed)
		}
	}
	for name, ids := range map[string][]string{"twice": {stays.ID, stays.ID}, "unknown": {stays.ID, f.prefix + "none"}} {
		if _, err := f.h.ReplaceAdminTVChannelCollections(ctx, one.ID, ids); !errors.Is(err, tv.ErrInvalidInput) {
			t.Errorf("a collection named %s: %v, want refused", name, err)
		}
	}
	if got, _ := f.h.GetAdminTVChannel(ctx, one.ID); !slices.Equal(got.CollectionIDs, channel.CollectionIDs) {
		t.Errorf("a refused replacement left the channel listed by %v", got.CollectionIDs)
	}
	if _, err := f.h.ReplaceAdminTVChannelCollections(ctx, f.prefix+"none", nil); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("a channel that does not exist: %v", err)
	}
	if cleared, err := f.h.ReplaceAdminTVChannelCollections(ctx, one.ID, nil); err != nil || len(cleared.CollectionIDs) != 0 {
		t.Errorf("an empty set = %v, %v", cleared.CollectionIDs, err)
	}
}

// TestTVAdminCollectionProfilesDB pins grants made from the collection: the
// set of profiles is replaced whole, each profile keeps its other grants,
// the change is audited on each profile it changed and on no other, and the
// list names each profile's account, itself and whether it is a child.
func TestTVAdminCollectionProfilesDB(t *testing.T) {
	f := newTVAdminFixture(t)
	auditor := f.account()
	ctx, _ := audittest.Context(t, f.pool, audittest.Request{Method: http.MethodPut, Pattern: "/api/v2/admin/tv/collections/{collection_id}/profiles",
		Path: "/api/v2/admin/tv/collections/{collection_id}/profiles", UserID: &auditor})
	admin, account := f.account(), f.account()
	kid, grown, third := f.profile(account, "kid", true), f.profile(account, "grown", false), f.profile(admin, "third", false)
	kids, films := f.collection("kids"), f.collection("films")
	// The kid already holds both; the grown-up holds films.
	f.grant(kid, admin, kids.ID, films.ID)
	f.grant(grown, admin, films.ID)

	profiles, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, kids.ID, []tv.ProfileRef{
		{UserID: grown.UserID, ProfileID: grown.ProfileID}, {UserID: third.UserID, ProfileID: third.ProfileID},
	}, admin)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if len(profiles) != 2 || slices.ContainsFunc(profiles, func(p tv.GrantedProfile) bool { return p.IsChild || p.UserName == "" || p.ProfileName == "" }) {
		t.Fatalf("the collection's profiles = %+v; want the two named, neither a child", profiles)
	}
	holds := func(scope tv.ProfileRef) []string {
		grants, err := f.repo.ListCollectionGrants(t.Context(), scope.UserID, scope.ProfileID)
		if err != nil {
			t.Fatal(err)
		}
		return grantedTVCollectionIDs(grants)
	}
	if got := holds(tv.ProfileRef{UserID: kid.UserID, ProfileID: kid.ProfileID}); !slices.Equal(got, []string{films.ID}) {
		t.Errorf("the profile left out holds %v, want only its other grant", got)
	}
	if got, want := holds(tv.ProfileRef{UserID: grown.UserID, ProfileID: grown.ProfileID}), slices.Sorted(slices.Values([]string{kids.ID, films.ID})); !slices.Equal(got, want) {
		t.Errorf("the profile added holds %v, want %v", got, want)
	}
	// One row on each profile whose grants changed.
	for _, profileID := range []string{kid.ProfileID, grown.ProfileID, third.ProfileID} {
		audittest.One(t, f.pool, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, profileID).Change(t, tvAuditFieldGrants)
	}

	// The same set again changes and records nothing; a child is listed as one.
	if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, kids.ID, []tv.ProfileRef{
		{UserID: third.UserID, ProfileID: third.ProfileID}, {UserID: grown.UserID, ProfileID: grown.ProfileID},
	}, admin); err != nil {
		t.Fatal(err)
	}
	if rows := audittest.Rows(t, f.pool, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, grown.ProfileID); len(rows) != 1 {
		t.Errorf("replacing with the same set left %d audit rows on a profile, want the one from before", len(rows))
	}
	listed, err := f.h.AdminTVCollectionProfiles(ctx, films.ID)
	if err != nil || len(listed) != 2 || !slices.ContainsFunc(listed, func(p tv.GrantedProfile) bool { return p.IsChild && p.ProfileID == kid.ProfileID }) {
		t.Fatalf("the other collection's profiles = %+v, %v; want the child and the grown-up", listed, err)
	}
	if read, err := f.h.GetAdminTVCollection(ctx, films.ID); err != nil || read.GrantedProfileCount != 2 {
		t.Errorf("the collection counts %d profiles, %v; want 2", read.GrantedProfileCount, err)
	}

	for name, refs := range map[string][]tv.ProfileRef{
		"twice":   {{UserID: grown.UserID, ProfileID: grown.ProfileID}, {UserID: grown.UserID, ProfileID: grown.ProfileID}},
		"unknown": {{UserID: grown.UserID, ProfileID: f.prefix + "nobody"}},
	} {
		if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, kids.ID, refs, admin); !errors.Is(err, tv.ErrInvalidInput) {
			t.Errorf("a profile named %s: %v, want refused", name, err)
		}
	}
	if after, _ := f.h.AdminTVCollectionProfiles(ctx, kids.ID); len(after) != 2 {
		t.Errorf("a refused replacement left %d profiles, want 2", len(after))
	}
	if _, err := f.h.AdminTVCollectionProfiles(ctx, f.prefix+"none"); !errors.Is(err, tv.ErrNotFound) {
		t.Errorf("a collection that does not exist: %v", err)
	}
}

// TestTVAdminSetReplacementsDoNotMergeDB pins that two replacements of one
// set made at once leave one of the two sets asked for, never their union:
// a channel's collections, and a collection's profiles.
func TestTVAdminSetReplacementsDoNotMergeDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	channel := f.channel("raced")
	account := f.account()
	for round := range 8 {
		a, b := f.collection("a"+strconv.Itoa(round)), f.collection("b"+strconv.Itoa(round))
		pa, pb := f.profile(account, "a"+strconv.Itoa(round), false), f.profile(account, "b"+strconv.Itoa(round), false)
		target := f.collection("granted" + strconv.Itoa(round))
		var wg sync.WaitGroup
		for _, id := range []string{a.ID, b.ID} {
			wg.Go(func() {
				if _, err := f.h.ReplaceAdminTVChannelCollections(ctx, channel.ID, []string{id}); err != nil {
					t.Errorf("replace collections: %v", err)
				}
			})
		}
		for _, p := range []tv.ProfileRef{{UserID: pa.UserID, ProfileID: pa.ProfileID}, {UserID: pb.UserID, ProfileID: pb.ProfileID}} {
			wg.Go(func() {
				if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, target.ID, []tv.ProfileRef{p}, account); err != nil {
					t.Errorf("replace profiles: %v", err)
				}
			})
		}
		wg.Wait()
		if got, err := f.h.GetAdminTVChannel(ctx, channel.ID); err != nil || len(got.CollectionIDs) != 1 {
			t.Fatalf("round %d: the channel is listed by %v, %v; want one of the two sets asked for", round, got.CollectionIDs, err)
		}
		if got, err := f.h.AdminTVCollectionProfiles(ctx, target.ID); err != nil || len(got) != 1 {
			t.Fatalf("round %d: the collection is granted to %d profiles, %v; want one of the two sets asked for", round, len(got), err)
		}
	}
}

// TestTVAdminAutomaticNumbersDoNotCollideDB pins that creations made at once
// each get a number of their own: a creation numbers its channels under the
// lock every creation holds, so it counts on from the one it waited for.
func TestTVAdminAutomaticNumbersDoNotCollideDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	const creations = 6
	numbers := make([]string, creations)
	var wg sync.WaitGroup
	for i := range creations {
		wg.Go(func() {
			out, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "auto-" + strconv.Itoa(i)}, AutoNumber: true}}, false)
			if err != nil || out[0].NumberInUse {
				t.Errorf("creation %d: %v, number in use %t", i, err, err == nil && out[0].NumberInUse)
				return
			}
			numbers[i] = out[0].Number
		})
	}
	wg.Wait()
	slices.Sort(numbers)
	if len(slices.Compact(slices.Clone(numbers))) != creations || numbers[0] == "" {
		t.Fatalf("creations made at once got the numbers %v; want %d different ones", numbers, creations)
	}
}

// TestTVAdminBulkDryRunChecksTheLimitDB pins that a dry run refuses what the
// write would for want of room: drafts that would take the server past the
// channels it holds answer the limit, naming the first draft past it.
func TestTVAdminBulkDryRunChecksTheLimitDB(t *testing.T) {
	// It fills the scheduled-channel limit, which counts every scheduled
	// channel of the database: in a database of its own, the count is the
	// test's, and no other test finds the lineup full.
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	ctx := t.Context()
	// There is room for one more channel in this collection. The
	// unrelated draft between the additions does not count towards it.
	list := f.collection("almost full")
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'tuner', $1)`, f.prefix)
	f.exec(`WITH seeded AS (
			INSERT INTO tv_channels (id, source_id, source_channel_id, name)
			SELECT $1 || i, $1, i::text, $1 || i FROM generate_series(1, $3::int) i
			RETURNING id
		)
		INSERT INTO tv_collection_channels (collection_id, channel_id, position)
		SELECT $2, id, row_number() OVER () FROM seeded`, f.prefix, list.ID, tv.MaxCollectionChannels-1)
	additions := []tv.ChannelDraft{
		{Channel: tv.Channel{Name: "first"}, CollectionIDs: []string{list.ID}},
		{Channel: tv.Channel{Name: "unrelated"}},
		{Channel: tv.Channel{Name: "last"}, CollectionIDs: []string{list.ID}},
	}
	if _, err := f.h.CreateAdminTVChannels(ctx, additions[:2], true); err != nil {
		t.Fatalf("a dry run with room for the only addition: %v", err)
	}
	for _, dry := range []bool{true, false} {
		_, err := f.h.CreateAdminTVChannels(ctx, additions, dry)
		batch, ok := errors.AsType[*tv.BatchError](err)
		field, refused := errors.AsType[*tv.FieldError](err)
		if !ok || !refused || batch.Index != 2 || field.Field != tvFieldCollectionIDs {
			t.Errorf("collection with room for one, dry run %t: %v, want a refusal on the last draft's collections", dry, err)
		}
	}
	// Fill the server to 20 short of its limit.
	held := f.count(`SELECT count(*)::int FROM tv_channels WHERE source_id = $1`, tv.ScheduledSourceID)
	for i := held; i < tv.MaxScheduledChannels-20; i++ {
		if _, err := f.repo.CreateChannel(ctx, tv.Channel{SourceID: tv.ScheduledSourceID, Name: f.prefix + "fill-" + strconv.Itoa(i), Present: true}); err != nil {
			t.Fatal(err)
		}
	}
	drafts := func(n int) []tv.ChannelDraft {
		out := make([]tv.ChannelDraft, n)
		for i := range out {
			out[i] = tv.ChannelDraft{Channel: tv.Channel{Name: f.prefix + "draft-" + strconv.Itoa(i)}}
		}
		return out
	}
	if _, err := f.h.CreateAdminTVChannels(ctx, drafts(20), true); err != nil {
		t.Fatalf("a dry run of the 20 channels there is room for: %v", err)
	}
	before := f.tvRowCounts()
	for _, dry := range []bool{true, false} {
		_, err := f.h.CreateAdminTVChannels(ctx, drafts(21), dry)
		if batch, ok := errors.AsType[*tv.BatchError](err); !ok || batch.Index != 20 || !errors.Is(err, tv.ErrLimitReached) {
			t.Errorf("21 drafts with room for 20, dry run %t: %v; want the limit, at draft 20", dry, err)
		}
	}
	// The write passed every check and stored twenty channels before the
	// twenty-first found no room: none of them is kept.
	if got := f.tvRowCounts(); got != before {
		t.Fatalf("a batch refused at its last draft changed the stored rows from %v to %v", before, got)
	}
}

// TestTVAdminBulkDryRunWaitsForACountDB pins that a dry run's counts wait
// their turn among the counts admin forms ask for, within the dry run's own
// budget, and answer busy only once that is spent.
func TestTVAdminBulkDryRunWaitsForACountDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 90, 60)
	draft := []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "waits"}, Rule: libraryRule(folder, tv.RuleOrderingShuffle)}}
	for range cap(f.h.counts) {
		f.h.counts <- struct{}{}
	}
	// Every place is taken, and one comes free a moment later.
	go func() {
		// The place must come free after the dry run began to wait, and a
		// wait on a full channel shows nothing to watch for.
		time.Sleep(200 * time.Millisecond) //nolint:forbidigo // see above: no observable state marks the moment
		<-f.h.counts
	}()
	out, err := f.h.CreateAdminTVChannels(ctx, draft, true)
	if err != nil || !out[0].Counted || out[0].Movies != 2 {
		t.Fatalf("a dry run that had to wait for a count: %+v, %v; want its count", out, err)
	}
	// None comes free within the budget.
	f.h.counts <- struct{}{}
	f.h.bulkRebuildBudget = 100 * time.Millisecond
	if _, err := f.h.CreateAdminTVChannels(ctx, draft, true); !errors.Is(err, tv.ErrBusy) {
		t.Fatalf("a dry run with no count free in its budget: %v, want busy", err)
	}
}

// TestTVAdminNoAutomaticNumberPastTheLargestDB pins the one case with no
// next number: when a channel has the largest number that fits, there is
// none to give, and a channel that asked for one is created without.
func TestTVAdminNoAutomaticNumberPastTheLargestDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	if _, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "last", Number: "9999999999999999"}}}, false); err != nil {
		t.Fatal(err)
	}
	if numbers, err := f.h.AdminTVChannelNumbers(ctx, ""); err != nil || numbers.Next != "" {
		t.Fatalf("channel numbers = %+v, %v; want no next number", numbers, err)
	}
	for _, dry := range []bool{true, false} {
		out, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{
			{Channel: tv.Channel{Name: f.prefix + "auto-1"}, AutoNumber: true}, {Channel: tv.Channel{Name: f.prefix + "auto-2"}, AutoNumber: true},
		}, dry)
		if err != nil || out[0].Number != "" || out[1].Number != "" || out[0].NumberInUse || out[1].NumberInUse {
			t.Fatalf("dry run %t: %+v, %v; want both drafts without a number and no clash", dry, out, err)
		}
	}
}

// TestTVAdminNumbersStayBesideALiveLineupDB pins which numbers new channels
// get on a server with a live lineup numbered above its own channels: they
// count on from the server's own, or from where a request says, past every
// number in use and past those the request itself names.
func TestTVAdminNumbersStayBesideALiveLineupDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	ctx := t.Context()
	create := func(dry bool, drafts ...tv.ChannelDraft) (numbers []string) {
		t.Helper()
		for i := range drafts {
			drafts[i].Channel.Name = f.prefix + strconv.Itoa(i)
		}
		out, err := f.h.CreateAdminTVChannels(ctx, drafts, dry)
		if err != nil {
			t.Fatal(err)
		}
		for i, made := range out {
			numbers = append(numbers, made.Number)
			if made.NumberInUse {
				t.Errorf("draft %d: number %s is in use", i, made.Number)
			}
		}
		return numbers
	}
	named := func(number string) tv.ChannelDraft { return tv.ChannelDraft{Channel: tv.Channel{Number: number}} }
	auto := func(from int) tv.ChannelDraft { return tv.ChannelDraft{AutoNumber: true, NumberFrom: from} }
	create(false, named("1"), named("9"))
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.prefix+"live")
	for _, number := range []string{"10.1", "100", "102", "8000"} {
		f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, $1, $1, $3)`, f.prefix+"live-"+number, f.prefix+"live", number)
	}
	if numbers, err := f.h.AdminTVChannelNumbers(ctx, ""); err != nil || numbers.Next != "11" {
		t.Errorf("next number %q, %v; want 11", numbers.Next, err)
	}
	for _, dry := range []bool{true, false} {
		if got, want := create(dry, auto(100), auto(100), named("104"), auto(100)), []string{"101", "103", "104", "105"}; !slices.Equal(got, want) {
			t.Errorf("dry run %t: from 100 the drafts get %v, want %v", dry, got, want)
		}
	}
}

// TestTVAdminNumbersCanBeEnteredDB pins that an administrator gives a channel
// only a number a viewer can enter, and that one with other text keeps it
// through an edit of anything else.
func TestTVAdminNumbersCanBeEnteredDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	refused := func(what string, err error) {
		t.Helper()
		batch, _ := errors.AsType[*tv.BatchError](err)
		if batch == nil {
			t.Fatalf("%s: %v, want it refused", what, err)
		}
		if field, ok := errors.AsType[*tv.FieldError](batch.Err); !ok || field.Field != "number" {
			t.Errorf("%s: %v, want it refused at number", what, err)
		}
	}
	_, err := f.h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{{Channel: tv.Channel{Name: f.prefix + "new", Number: "HD1"}}}, true)
	refused("a new channel numbered HD1", err)
	channel := f.channel("old").Channel
	f.exec(`UPDATE tv_channels SET number = 'HD1' WHERE id = $1`, channel.ID)
	edit := func(name, number string) error {
		current, err := f.h.GetAdminTVChannel(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		next := current.Channel
		next.Name, next.Number = f.prefix+name, number
		_, err = f.h.UpdateAdminTVChannels(ctx, []tv.Channel{next})
		return err
	}
	if err := edit("renamed", "HD1"); err != nil {
		t.Errorf("an edit of the name of a channel numbered HD1: %v", err)
	}
	refused("HD1 changed to HD2", edit("renamed", "HD2"))
	for _, number := range []string{"5-2", ""} {
		if err := edit("renamed", number); err != nil {
			t.Errorf("a change to %q: %v", number, err)
		}
	}
}
