package handlers

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestWritesElsewhereAreReviewedForLiveAccessDB has the writes that are not
// about TV and still change who has which channels: an access group deleted,
// an account moved, a profile's limits changed, a collection deleted. Without
// the review's token each changes nothing and answers what it would do; with
// it, it is stored. A preview stores nothing even with the token.
func TestWritesElsewhereAreReviewedForLiveAccessDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	ctx := t.Context()
	f.h.SetLiveAccess(func(context.Context) tv.AccessFacts { return tv.AccessFacts{LiveOffered: true} })
	channel := f.channel("films")
	f.exec(`UPDATE tv_channels SET content_rating = 'R' WHERE id = $1`, channel.ID)
	collection := f.collection("picks", channel.ID)
	group := func(name, mode string) (id int64) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `INSERT INTO access_groups (name, live_access) VALUES ($1, $2) RETURNING id`, f.prefix+name, mode).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.exec(`UPDATE access_groups SET live_access = 'all' WHERE is_default`)
	closed, picks := group("closed", "none"), group("picks", "chosen")
	f.exec(`INSERT INTO tv_access_targets (access_group_id, target, collection_id) VALUES ($1, 'collection', $2)`, picks, collection.ID)
	account := f.account()
	f.exec(`UPDATE users SET access_group_id = $1, live_access = NULL WHERE id = $2`, closed, account)
	main, child := f.profile(account, "main", false), f.profile(account, "child", true)
	f.exec(`INSERT INTO tv_access_targets (user_id, profile_id, target, channel_id) VALUES ($1, $2, 'channel', $3)`, account, child.ProfileID, channel.ID)

	groups, users := access.NewGroupStore(f.pool), auth.NewUserRepository(f.pool)
	store, err := pgstore.NewPostgresProvider(f.pool).ForUser(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	profiles, ok := store.(userstore.PreferenceSettingsTransactioner)
	if !ok {
		t.Fatal("the profile store has no settings transaction")
	}
	move := func(to int64) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := users.MutateAdminAccount(ctx, account, -1, &models.UpdateUserInput{AccessGroupID: models.Optional[int64]{Set: true, Value: &to}},
				func(*models.User, pgx.Tx) (bool, error) { return false, nil })
			return err
		}
	}
	limit := func(rating string) func(context.Context) error {
		return func(ctx context.Context) error {
			return profiles.WithPreferenceSettingsTransaction(ctx, func(tx userstore.PreferenceSettingsWriter) error {
				return tx.UpdateProfile(ctx, child.ProfileID, userstore.UpdateProfileInput{MaxContentRating: &rating})
			})
		}
	}
	// The account is pinned, and its sign-in provider's rules would put it in
	// the group with the collection.
	var provider int
	if err := f.pool.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled) VALUES ($1, '1', '', true) RETURNING id`, f.prefix+"sso").Scan(&provider); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id, enabled) VALUES ($1, 'sign-in', true)`, provider)
	f.exec(`INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source) VALUES ($1, 'on', $2, 'test')`, provider, closed)
	f.exec(`INSERT INTO plugin_auth_group_rules (plugin_installation_id, position, provider_group_id, access_group_id) VALUES ($1, 0, 'tv', $2)`, provider, picks)
	f.exec(`INSERT INTO plugin_auth_identities (plugin_installation_id, external_subject, user_id, group_membership, group_membership_source, group_membership_seen_at)
		VALUES ($1, 'x', $2, '[{"id":"tv"}]', 'test', now())`, provider, account)
	f.exec(`UPDATE users SET access_group_pinned = true WHERE id = $1`, account)
	pin := func(ctx context.Context, pinned bool) error {
		_, err := auth.NewAccountResolver(f.pool, nil, nil).SetAccessGroupPinned(ctx, account, pinned)
		return err
	}
	placed := func() (pinned bool, group int64) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT access_group_pinned, access_group_id FROM users WHERE id = $1`, account).Scan(&pinned, &group); err != nil {
			t.Fatal(err)
		}
		return pinned, group
	}
	// By its rules, and by the group it falls back to while they are turned off.
	for _, state := range []string{"on", "releasing"} {
		f.exec(`UPDATE users SET access_group_pinned = true, access_group_id = $2 WHERE id = $1`, account, closed)
		if state == "releasing" {
			f.exec(`UPDATE plugin_auth_group_mappings SET state = 'releasing', fallback_access_group_id = $2 WHERE plugin_installation_id = $1`, provider, picks)
		}
		refused, ok := errors.AsType[*tv.AccessReviewError](pin(f.h.ReviewLiveAccess(ctx, "", false), false))
		if !ok || len(refused.Review.Changes) == 0 {
			t.Fatalf("%s: handed to the provider's rules without a review: %+v", state, refused)
		}
		if pinned, group := placed(); !pinned || group != int64(closed) {
			t.Fatalf("%s: a refused handover is stored: pinned %t, group %d", state, pinned, group)
		}
		if err := pin(f.h.ReviewLiveAccess(ctx, refused.Review.Token, false), false); err != nil {
			t.Fatalf("%s: with the review's token: %v", state, err)
		}
		if pinned, group := placed(); pinned || group != int64(picks) {
			t.Errorf("%s: handed over: pinned %t, group %d, want the reviewed group %d", state, pinned, group, picks)
		}
	}
	// Unlinked, it moves to the group its provider's rules fall back to.
	f.exec(`UPDATE plugin_auth_group_mappings SET state = 'on' WHERE plugin_installation_id = $1`, provider)
	f.exec(`UPDATE users SET access_group_id = $2 WHERE id = $1`, account, closed)
	var identity int64
	if err := f.pool.QueryRow(ctx, `SELECT id FROM plugin_auth_identities WHERE user_id = $1`, account).Scan(&identity); err != nil {
		t.Fatal(err)
	}
	unlink := func(token string) error {
		return auth.NewIdentityService(f.pool).AdminUnlink(f.h.ReviewLiveAccess(ctx, token, false), account, identity, 0, false)
	}
	refused, ok := errors.AsType[*tv.AccessReviewError](unlink(""))
	if !ok || len(refused.Review.Changes) == 0 {
		t.Fatalf("unlinked without a review (%t)", ok)
	}
	if _, group := placed(); group != int64(closed) {
		t.Fatalf("a refused unlink moved the account to group %d", group)
	}
	// What it moves the account from is read once nobody else is moving it: it
	// is in the fallback group here until the provider's rules take it out.
	f.exec(`UPDATE users SET access_group_id = $2 WHERE id = $1`, account, picks)
	sweep, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sweep.Rollback(context.Background()) }()
	if _, err := sweep.Exec(ctx, `UPDATE users SET access_group_id = $2 WHERE id = $1`, account, closed); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- unlink("") }()
	for waiting, deadline := false, time.Now().Add(30*time.Second); !waiting; {
		if err := f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')
			FROM pg_sleep(0.005)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the unlink never waited for the account")
		}
	}
	if err := sweep.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := errors.AsType[*tv.AccessReviewError](<-done); !ok {
		t.Error("unlinked without a review after the account was moved meanwhile")
	}
	if err := unlink(refused.Review.Token); err != nil {
		t.Fatalf("unlinking with the review's token: %v", err)
	}
	if _, group := placed(); group != int64(picks) {
		t.Errorf("unlinked into group %d, want %d", group, picks)
	}
	if err := pin(f.h.ReviewLiveAccess(ctx, "", true), true); err == nil {
		t.Error("a preview of a pin has no review")
	}
	if pinned, _ := placed(); pinned {
		t.Error("a preview pinned the account")
	}
	f.exec(`UPDATE users SET access_group_pinned = true, access_group_id = $2 WHERE id = $1`, account, closed)
	f.exec(`DELETE FROM plugin_installations WHERE id = $1`, provider)
	// What a profile set of the person's app holds, put back by an
	// administrator: the profile's update is within the set's write.
	sets, ok := store.(userstore.ProfileSetStore)
	if !ok {
		t.Fatal("the profile store has no profile set transaction")
	}
	restore := func(rating string) func(context.Context) error {
		return func(ctx context.Context) error {
			return sets.WithProfileSetTransaction(ctx, nil, func(w userstore.ProfileSetWriter) error {
				return w.UpdateProfile(ctx, child.ProfileID, userstore.UpdateProfileInput{MaxContentRating: &rating})
			})
		}
	}

	for _, step := range []struct {
		name           string
		write          func(context.Context) error
		profile        string
		added, removed []string
	}{
		{"the account moves to a group with the collection", move(picks), main.ProfileID, []string{channel.ID}, nil},
		{"the child's limit admits its channel", limit("R"), child.ProfileID, []string{channel.ID}, nil},
		{"the child's limit shuts it out", limit("PG"), child.ProfileID, nil, []string{channel.ID}},
		{"a cleared override puts the child's limit back", restore("R"), child.ProfileID, []string{channel.ID}, nil},
		{"the collection is deleted", func(ctx context.Context) error {
			current, err := f.h.GetAdminTVCollection(ctx, collection.ID)
			if err != nil {
				return err
			}
			return f.h.DeleteAdminTVCollection(ctx, collection.ID, current.Revision)
		}, main.ProfileID, nil, []string{channel.ID}},
		{"its group is deleted, and it moves to the default one", func(ctx context.Context) error {
			return groups.DeleteMovingMembers(ctx, picks, access.GroupPrecondition{Any: true})
		}, main.ProfileID, []string{channel.ID}, nil},
	} {
		refused, ok := errors.AsType[*tv.AccessReviewError](step.write(f.h.ReviewLiveAccess(ctx, "", false)))
		if !ok {
			t.Fatalf("%s: went through without a review", step.name)
		}
		i := slices.IndexFunc(refused.Review.Changes, func(c liveaccess.ProfileChange) bool {
			return c.Profile == liveaccess.ProfileKey{UserID: account, ProfileID: step.profile}
		})
		if i < 0 || !slices.Equal(refused.Review.Changes[i].Added.IDs, step.added) && len(step.added) > 0 || !slices.Equal(refused.Review.Changes[i].Removed.IDs, step.removed) && len(step.removed) > 0 {
			t.Fatalf("%s: review %+v; want %v added, %v removed", step.name, refused.Review.Changes, step.added, step.removed)
		}
		if err := step.write(f.h.ReviewLiveAccess(ctx, refused.Review.Token, true)); err == nil {
			t.Fatalf("%s: a preview was stored", step.name)
		}
		if err := step.write(f.h.ReviewLiveAccess(ctx, refused.Review.Token, false)); err != nil {
			t.Fatalf("%s: as reviewed: %v", step.name, err)
		}
	}
	// A household's own edit is not an administrator's: no review.
	if err := limit("R")(ctx); err != nil {
		t.Errorf("a household's edit: %v", err)
	}
}
