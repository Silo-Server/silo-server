package handlers

import (
	"context"
	"errors"
	"slices"
	"testing"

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
	f.exec(`UPDATE users SET access_group_id = $1, role = 'user' WHERE id = $2`, closed, account)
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
	for _, step := range []struct {
		name           string
		write          func(context.Context) error
		profile        string
		added, removed []string
	}{
		{"the account moves to a group with the collection", move(picks), main.ProfileID, []string{channel.ID}, nil},
		{"the child's limit admits its channel", limit("R"), child.ProfileID, []string{channel.ID}, nil},
		{"the child's limit shuts it out", limit("PG"), child.ProfileID, nil, []string{channel.ID}},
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
		if i < 0 || !slices.Equal(refused.Review.Changes[i].Added, step.added) && len(step.added) > 0 || !slices.Equal(refused.Review.Changes[i].Removed, step.removed) && len(step.removed) > 0 {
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
