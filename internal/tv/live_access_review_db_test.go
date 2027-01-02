package tv

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// liveAccessFixture is a playlist with a Kids group that a collection follows,
// and a child that does not have it yet, on an account with every channel.
type liveAccessFixture struct {
	*liveFixture
	child       AccessSubject
	toons, late string
	kids        string
}

func newLiveAccessFixture(t *testing.T) *liveAccessFixture {
	t.Helper()
	f := &liveAccessFixture{liveFixture: newLiveFixture(t, true)}
	scope := f.addProfile(t, "child", true)
	f.child = AccessSubject{Kind: AccessSubjectProfile, UserID: scope.UserID, ProfileID: scope.ProfileID}
	f.exec(t, `UPDATE users SET live_access = 'all', role = 'user' WHERE id = $1`, f.userID)
	f.toons, f.late = f.addLive(t, "Toons", ""), f.addLive(t, "Late", "TV-MA")
	f.exec(t, `UPDATE tv_channels SET source_group = 'Kids' WHERE source_id = $1`, f.sourceID)
	collection, err := f.repo.CreateCollection(t.Context(), Collection{Name: f.prefix + "kids", Groups: []CollectionGroup{{SourceID: f.sourceID, Group: "Kids"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.kids = collection.ID
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, f.kids) })
	return f
}

// save runs write as a reviewed write in a transaction of its own.
func (f *liveAccessFixture) save(t *testing.T, token string, write func(tx *Repository) error) (*AccessReview, error) {
	t.Helper()
	err := f.repo.inTx(t.Context(), func(tx *Repository) error {
		return tx.Reviewed(t.Context(), AccessFacts{LiveOffered: true}, token, false, func() error { return write(tx) })
	})
	if refused, ok := errors.AsType[*AccessReviewError](err); ok {
		return refused.Review, nil
	}
	return nil, err
}

func (f *liveAccessFixture) add(targets ...liveaccess.Target) func(*Repository) error {
	return func(tx *Repository) error {
		_, _, err := tx.ReplaceLiveAccessSetting(context.Background(), f.child, AccessSettingWrite{Targets: targets}, f.userID, nil)
		return err
	}
}

func (f *liveAccessFixture) targets(t *testing.T) []liveaccess.ProfileTarget {
	t.Helper()
	setting, err := f.repo.LiveAccessSetting(t.Context(), f.child)
	if err != nil {
		t.Fatal(err)
	}
	return setting.Targets
}

// change is what a review says of the child.
func (f *liveAccessFixture) change(review *AccessReview) liveaccess.ProfileChange {
	if review == nil {
		return liveaccess.ProfileChange{}
	}
	i := slices.IndexFunc(review.Changes, func(c liveaccess.ProfileChange) bool { return c.Profile.ProfileID == f.child.ProfileID })
	if i < 0 {
		return liveaccess.ProfileChange{}
	}
	return review.Changes[i]
}

// TestALiveAccessChangeIsSavedAsReviewedDB follows one change: without a
// review nothing is stored; a channel the playlist adds meanwhile makes the
// review another one; with that review's token exactly what it lists is saved
// and allowed; and a later channel waits.
func TestALiveAccessChangeIsSavedAsReviewedDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	kids := f.add(liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: f.kids})
	first, err := f.save(t, "", kids)
	if err != nil || first == nil || !slices.Equal(f.change(first).Added.IDs, []string{f.toons}) {
		t.Fatalf("the first try: review %+v, %v; want one that adds the channel within the limit", first, err)
	}
	if first.Names.Channels[f.toons].Name != "Toons" || first.Names.Profiles[f.change(first).Profile] == "" {
		t.Errorf("the review does not name the channel and the profile")
	}
	if got := f.targets(t); len(got) != 0 {
		t.Fatalf("a refused change stored %v", got)
	}

	second := f.addLive(t, "More", "")
	f.exec(t, `UPDATE tv_channels SET source_group = 'Kids' WHERE id = $1`, second)
	again, err := f.save(t, first.Token, kids)
	if err != nil || again == nil || again.Token == first.Token || len(f.change(again).Added.IDs) != 2 {
		t.Fatalf("with the token of an older result: review %+v, %v; want a new review of two channels", again, err)
	}
	if review, err := f.save(t, again.Token, kids); review != nil || err != nil {
		t.Fatalf("with the review's token: %+v, %v", review, err)
	}
	if got := f.targets(t); len(got) != 1 || got[0].Strict {
		t.Errorf("stored %v", got)
	}

	late := f.addLive(t, "Later", "")
	f.exec(t, `UPDATE tv_channels SET source_group = 'Kids' WHERE id = $1`, late)
	state, err := f.repo.LoadAccessState(t.Context(), AccessFacts{LiveOffered: true})
	if err != nil {
		t.Fatal(err)
	}
	x := liveaccess.NewIndex(state.Channels, state.Collections)
	key := liveaccess.ProfileKey{UserID: f.child.UserID, ProfileID: f.child.ProfileID}
	got := x.Profile(x.Reach(state.AccountSetting(key.UserID)), state.Profiles[key])
	has, waits := x.IDs(got.Channels), x.IDs(got.Waiting)
	if !slices.Contains(has, f.toons) || !slices.Contains(has, second) || slices.Contains(has, late) || slices.Contains(has, f.late) || !slices.Equal(waits, []string{late}) {
		t.Errorf("the child has %v and waits for %v", has, waits)
	}

	// Renaming changes nobody's access and needs no review.
	if review, err := f.save(t, "", func(tx *Repository) error {
		return exec(t.Context(), tx.db, `UPDATE tv_collections SET name = name || '!' WHERE id = $1`, f.kids)
	}); review != nil || err != nil {
		t.Errorf("a rename: %+v, %v", review, err)
	}
	// Copying what it follows into its own channels would let the waiting one
	// in, as unlinking a collection does.
	review, err := f.save(t, "", func(tx *Repository) error {
		collection, err := tx.GetCollection(t.Context(), f.kids)
		if err != nil {
			return err
		}
		_, err = tx.ReplaceCollectionContents(t.Context(), f.kids, collection.Revision, CollectionContents{ChannelIDs: []string{f.toons, second, late}})
		return err
	})
	if err != nil || !slices.Equal(f.change(review).Added.IDs, []string{late}) {
		t.Errorf("unlinking: review %+v, %v; want one that adds the waiting channel", review, err)
	}
}

// TestACarriedTargetStaysStrictDB keeps programs without a rating shut on what
// the conversion carried over until a write says to open them, which the
// review reports though no channel is added.
func TestACarriedTargetStaysStrictDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, channel_id, strict) VALUES ($1, $2, 'channel', $3, true)`,
		f.child.UserID, f.child.ProfileID, f.toons)
	toons := liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: f.toons}
	if review, err := f.save(t, "", f.add(toons)); review != nil || err != nil || !f.targets(t)[0].Strict {
		t.Fatalf("saving the same: %+v, %v, %v", review, err, f.targets(t))
	}
	open := func(tx *Repository) error {
		_, _, err := tx.ReplaceLiveAccessSetting(context.Background(), f.child, AccessSettingWrite{Targets: []liveaccess.Target{toons}, OpenUnrated: true}, f.userID, nil)
		return err
	}
	review, err := f.save(t, "", open)
	if err != nil || !slices.Equal(f.change(review).Opened.IDs, []string{f.toons}) {
		t.Fatalf("opening: review %+v, %v", review, err)
	}
	if review, err := f.save(t, review.Token, open); review != nil || err != nil || f.targets(t)[0].Strict {
		t.Errorf("opened: %+v, %v, %v", review, err, f.targets(t))
	}
}

// TestATokenSavesTheRequestReviewedDB refuses a token on another request that
// does the same to everyone today: one that also adds a playlist group without
// a channel would give what the group gets later, which nobody reviewed.
func TestATokenSavesTheRequestReviewedDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	toons := liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: f.toons}
	save := func(request, token string) *AccessReview {
		t.Helper()
		ctx := HoldAccessReview(t.Context(), &AccessReviewHolder{Request: request})
		err := f.repo.inTx(ctx, func(tx *Repository) error {
			return tx.Reviewed(ctx, AccessFacts{LiveOffered: true}, token, false, func() error { return f.add(toons)(tx) })
		})
		if refused, ok := errors.AsType[*AccessReviewError](err); ok {
			return refused.Review
		}
		if err != nil {
			t.Fatal(err)
		}
		return nil
	}
	first := save("one", "")
	if first == nil {
		t.Fatal("saved without a review")
	}
	if again := save("another", first.Token); again == nil || again.Token == first.Token {
		t.Errorf("another request with the first one's token: %+v, want a review of its own", again)
	}
	if review := save("one", first.Token); review != nil {
		t.Errorf("the reviewed request: %+v, want it saved", review)
	}
}

// TestAnAnswerIsForThePlaylistGroupReviewedDB moves a waiting channel to
// another group of the same collection between its review and the save, which
// then needs a new review though it lists the same channel.
func TestAnAnswerIsForThePlaylistGroupReviewedDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	f.exec(t, `INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, 'Films', 2)`, f.kids, f.sourceID)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, f.child.UserID, f.child.ProfileID, f.kids)
	allow := func(tx *Repository) error { return tx.AllowCollectionChannels(t.Context(), f.kids, []string{f.toons}) }
	first, err := f.save(t, "", allow)
	if err != nil || first == nil {
		t.Fatalf("allowing: review %+v, %v", first, err)
	}
	f.exec(t, `UPDATE tv_channels SET source_group = 'Films' WHERE id = $1`, f.toons)
	again, err := f.save(t, first.Token, allow)
	if err != nil || again == nil || !slices.Equal(f.change(again).Added.IDs, []string{f.toons}) {
		t.Fatalf("after the move: review %+v, %v; want a new one for the same channel", again, err)
	}
	if review, err := f.save(t, again.Token, allow); review != nil || err != nil {
		t.Errorf("with the new review's token: %+v, %v", review, err)
	}
}

// TestASourceDeleteIsJudgedAsItIsDoneDB holds what a source's delete is
// reviewed by, worked out before it runs, to what the delete then leaves; and
// an answer for a waiting channel to the group it was given for.
func TestASourceDeleteIsJudgedAsItIsDoneDB(t *testing.T) {
	f := newLiveAccessFixture(t)
	ctx, facts := t.Context(), AccessFacts{LiveOffered: true}
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, f.child.UserID, f.child.ProfileID, f.kids)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, channel_id) VALUES ($1, $2, 'channel', $3)`, f.child.UserID, f.child.ProfileID, f.late)
	f.exec(t, `UPDATE users SET live_access = 'chosen' WHERE id = $1`, f.userID)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, target, source_id) VALUES ($1, 'source', $2)`, f.userID, f.sourceID)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, target, source_id, source_group) VALUES ($1, 'source_group', $2, 'Kids')`, f.userID, f.sourceID)

	allow := func(tx *Repository) error { return tx.AllowCollectionChannels(ctx, f.kids, []string{f.toons}) }
	review, err := f.save(t, "", allow)
	if err != nil || !slices.Equal(f.change(review).Added.IDs, []string{f.toons}) {
		t.Fatalf("allowing: review %+v, %v", review, err)
	}
	if review, err := f.save(t, review.Token, allow); review != nil || err != nil {
		t.Fatalf("allowed: %+v, %v", review, err)
	}

	before, err := f.repo.AccessSnapshot(ctx, facts)
	if err != nil {
		t.Fatal(err)
	}
	expected := before.withoutSource(f.sourceID)
	remove := func(token string) error {
		return f.repo.inTx(ctx, func(tx *Repository) error {
			return tx.ReviewedSourceDelete(ctx, facts, token, false, f.sourceID, func() error {
				return exec(ctx, tx.db, `DELETE FROM tv_sources WHERE id = $1`, f.sourceID)
			})
		})
	}
	refused, ok := errors.AsType[*AccessReviewError](remove(""))
	if !ok || !slices.Contains(f.change(refused.Review).Removed.IDs, f.toons) {
		t.Fatalf("deleting without a review: %+v", refused)
	}
	if err := remove(refused.Review.Token); err != nil {
		t.Fatal(err)
	}
	after, err := f.repo.AccessSnapshot(ctx, facts)
	if err != nil {
		t.Fatal(err)
	}
	if changes := liveaccess.Diff(&expected.State, &after.State); len(changes) != 0 {
		t.Errorf("the delete did something else than its review: %+v", changes)
	}
	for id, a := range after.Accounts {
		if a.Own != nil && !slices.Equal(a.Own.Targets, expected.Accounts[id].Own.Targets) {
			t.Errorf("account %d has %v, expected %v", id, a.Own.Targets, expected.Accounts[id].Own.Targets)
		}
	}
}
