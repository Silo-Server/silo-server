package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// visibleItemsReader answers the requested titles that are in visible.
type visibleItemsReader struct{ visible map[string]bool }

func (r visibleItemsReader) GetByIDsWithAccess(_ context.Context, ids []string, _ catalog.AccessFilter) ([]*models.MediaItem, error) {
	var out []*models.MediaItem
	for _, id := range ids {
		if r.visible[id] {
			out = append(out, &models.MediaItem{ContentID: id})
		}
	}
	return out, nil
}

type recordingCollectionOwners struct{ calls []string }

func (o *recordingCollectionOwners) OwnerFilter(_ context.Context, userID int, profileID string) (catalog.AccessFilter, error) {
	o.calls = append(o.calls, fmt.Sprintf("%d/%s", userID, profileID))
	return catalog.AccessFilter{}, nil
}

// TestAdminCollectionWriteDB pins what an administrator reads from one account
// and writes into a profile of another: the source's titles in order, and in
// the write only the titles the target profile can see, a validated smart
// definition, and nothing at all for a profile of another account.
func TestAdminCollectionWriteDB(t *testing.T) {
	f := newAdminCollectionFixture(t)
	t.Run("a source reads with its titles in order", f.sourceReadsInOrder)
	t.Run("manual skips titles the target cannot see", f.manualSkipsHiddenTitles)
	t.Run("smart stores its validated definition", f.smartStoresDefinition)
	t.Run("a profile of another account is refused", f.foreignProfileRefused)
}

type adminCollectionFixture struct {
	h                 *CollectionHandler
	owners            *recordingCollectionOwners
	ownerID, friendID int
	owner, friend     userstore.UserStore
}

func newAdminCollectionFixture(t *testing.T) *adminCollectionFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	provider := pgstore.NewPostgresProvider(pool)
	account := func(name string) (int, userstore.UserStore) {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("%s-%d", name, time.Now().UnixNano())).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM users WHERE id = $1`, id) })
		store, err := provider.ForUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateProfile(ctx, userstore.Profile{ID: name + "-main", Name: "Main"}); err != nil {
			t.Fatal(err)
		}
		return id, store
	}
	f := &adminCollectionFixture{owners: &recordingCollectionOwners{}}
	f.ownerID, f.owner = account("owner")
	f.friendID, f.friend = account("friend")
	account("stranger")
	f.h = NewCollectionHandler(provider)
	f.h.ItemReader = visibleItemsReader{visible: map[string]bool{"a": true, "c": true}}
	f.h.CollectionOwners = f.owners
	return f
}

func (f *adminCollectionFixture) put(t *testing.T, profileID, ref string, req PersonalCollectionCreateRequest, items ...string) (AdminCollectionPutView, error) {
	return f.h.PutAdminCollection(t.Context(), AdminCollectionPutCommand{UserID: f.friendID, ProfileID: profileID, ExternalRef: ref, Request: req, ItemIDs: items})
}

func (f *adminCollectionFixture) stored(t *testing.T, id string) (*userstore.Collection, []string) {
	t.Helper()
	c, err := f.friend.GetCollection(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	items, err := f.friend.ListCollectionItems(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.MediaItemID)
	}
	return c, ids
}

func (f *adminCollectionFixture) sourceReadsInOrder(t *testing.T) {
	ctx := t.Context()
	c, err := f.owner.CreateCollection(ctx, userstore.CreateCollectionInput{CreatorProfileID: "owner-main", Name: "Imported", CollectionType: "mdblist", SourceURL: "https://example.test/list"})
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range []string{"c", "b", "a"} {
		if err := f.owner.AddCollectionItem(ctx, c.ID, item, i); err != nil {
			t.Fatal(err)
		}
	}
	view, err := f.h.GetAdminOwnedCollection(ctx, f.ownerID, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.ProfileName != "Main" || view.CollectionType != "mdblist" || !slices.Equal(view.ItemIDs, []string{"c", "b", "a"}) || view.ItemCount == nil || *view.ItemCount != 3 {
		t.Fatalf("source = %+v", view)
	}
}

func (f *adminCollectionFixture) manualSkipsHiddenTitles(t *testing.T) {
	f.owners.calls = nil
	view, err := f.put(t, "friend-main", "ref-manual", PersonalCollectionCreateRequest{Name: "Rainy", Description: "Wet"}, "c", "b", "a")
	if err != nil {
		t.Fatal(err)
	}
	if !view.Created || view.ItemsAdded != 2 || !slices.Equal(view.Skipped, []AdminCollectionItemSkip{{ItemID: "b", Reason: CollectionItemSkipNotVisible}}) {
		t.Fatalf("write = %+v", view)
	}
	if want := []string{fmt.Sprintf("%d/friend-main", f.friendID)}; !slices.Equal(f.owners.calls, want) {
		t.Fatalf("resolved access of %v, want %v", f.owners.calls, want)
	}
	c, items := f.stored(t, view.ID)
	if c.CollectionType != "manual" || c.Description != "Wet" || c.CreatorProfileID != "friend-main" || !slices.Equal(items, []string{"c", "a"}) {
		t.Fatalf("stored %+v with %v", c, items)
	}
}

func (f *adminCollectionFixture) smartStoresDefinition(t *testing.T) {
	smart := PersonalCollectionCreateRequest{Name: "Dramas", CollectionType: "smart", QueryDefinition: json.RawMessage(`{"media_scope":"movie","match":"all","groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"Drama"}]}]}`)}
	view, err := f.put(t, "friend-main", "ref-smart", smart)
	if err != nil {
		t.Fatal(err)
	}
	c, items := f.stored(t, view.ID)
	if c.CollectionType != "smart" || c.QueryDefinition == "{}" || len(items) != 0 {
		t.Fatalf("smart %+v with %v", c, items)
	}
	if _, err := f.put(t, "friend-main", "ref-smart", smart, "a"); fieldOf(err) != "item_ids" {
		t.Fatalf("smart with titles = %v", err)
	}
}

func (f *adminCollectionFixture) foreignProfileRefused(t *testing.T) {
	if _, err := f.put(t, "stranger-main", "ref-stranger", PersonalCollectionCreateRequest{Name: "X"}, "a"); fieldOf(err) != "profile_id" {
		t.Fatalf("write to a foreign profile = %v", err)
	}
	ids, err := f.friend.(userstore.CollectionAdminStore).CollectionIDsByExternalRef(t.Context(), "", "ref-stranger")
	if err != nil || len(ids) != 0 {
		t.Fatalf("foreign profile write left %v (%v)", ids, err)
	}
}

func fieldOf(err error) string {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.Field
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
