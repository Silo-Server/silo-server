package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/usercollections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// visibleItemsReader answers the requested titles that are in visible.
type visibleItemsReader struct{ visible map[string]bool }

func (r visibleItemsReader) GetByIDsWithAccess(context.Context, []string, catalog.AccessFilter) ([]*models.MediaItem, error) {
	return nil, errors.New("the admin write checks access by ID")
}

func (r visibleItemsReader) EnsureAccessibleIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		if r.visible[id] {
			out[id] = true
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
	t.Run("a stored poster is copied into the new collection", f.storedPosterCopied)
	t.Run("an image-URL poster is reused", f.urlPosterReused)
	t.Run("poster_from an unknown collection is refused", f.posterFromRefused)
	t.Run("a stored poster whose image is gone leaves the collage", f.missingPosterImage)
	t.Run("a legacy poster is stored anew under a content revision", f.legacyPosterRevisioned)
	t.Run("a poster for a collection that went away is not a permission error", f.posterTargetGone)
	t.Run("a replace that renames retitles the rows following the name", f.renameRetitlesRows)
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
	artwork, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.h.ArtworkStore = artwork
	return f
}

func (f *adminCollectionFixture) put(t *testing.T, profileID, ref string, req PersonalCollectionCreateRequest, items ...string) (AdminCollectionPutView, error) {
	return f.h.PutAdminCollection(t.Context(), AdminCollectionPutCommand{UserID: f.friendID, ProfileID: profileID, ExternalRef: ref, Request: req, ItemIDs: items})
}

// ownerCollection creates a manual collection on the owner's profile.
func (f *adminCollectionFixture) ownerCollection(t *testing.T, name string) string {
	t.Helper()
	c, err := f.owner.CreateCollection(t.Context(), userstore.CreateCollectionInput{CreatorProfileID: "owner-main", Name: name})
	if err != nil {
		t.Fatal(err)
	}
	return c.ID
}

func (f *adminCollectionFixture) putPosterFrom(t *testing.T, ref, sourceID string, req PersonalCollectionCreateRequest) (*userstore.Collection, error) {
	t.Helper()
	view, err := f.h.PutAdminCollection(t.Context(), AdminCollectionPutCommand{
		UserID: f.friendID, ProfileID: "friend-main", ExternalRef: ref, Request: req,
		PosterFrom: &AdminCollectionPosterFrom{UserID: f.ownerID, CollectionID: sourceID},
	})
	if err != nil {
		return nil, err
	}
	c, _ := f.stored(t, view.ID)
	return c, nil
}

func (f *adminCollectionFixture) storedPosterCopied(t *testing.T) {
	ctx := t.Context()
	source := f.ownerCollection(t, "Uploaded poster")
	if _, err := f.h.UploadPersonalCollectionPoster(ctx, f.ownerID, "owner-main", source, testCollectionSolidJPEG(t)); err != nil {
		t.Fatal(err)
	}
	src, err := f.owner.GetCollection(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	if got := posterSourceOf(src.ID, src.PosterURL); got != CollectionPosterStored {
		t.Fatalf("source poster_source = %q, want stored", got)
	}
	c, err := f.putPosterFrom(t, "ref-stored-poster", source, PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil {
		t.Fatal(err)
	}
	// The copy is the source's bytes in the copy's own directory: not a
	// re-encode, so a repeat or a chain of copies keeps the same image.
	if !usercollections.OwnsPosterKey(c.ID, c.PosterURL) || c.PosterThumbhash != src.PosterThumbhash || !bytes.Equal(f.object(t, c.PosterURL), f.object(t, src.PosterURL)) {
		t.Fatalf("copy poster %q (thumbhash %q) is not the source's image in the copy's storage", c.PosterURL, c.PosterThumbhash)
	}
	again, err := f.putPosterFrom(t, "ref-stored-poster", source, PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil || again.ID != c.ID || again.PosterURL != c.PosterURL {
		t.Fatalf("repeat copy = %+v, %v; want poster %q kept", again, err, c.PosterURL)
	}

	// Replacing the copied poster removes the copy's files, never the source's.
	replaced, err := f.put(t, "friend-main", "ref-stored-poster", PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil || replaced.ID != c.ID {
		t.Fatalf("replace = %+v, %v", replaced, err)
	}
	if _, err := f.h.ArtworkStore.Stat(ctx, c.PosterURL); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("replaced copy poster still stored: %v", err)
	}
	if _, err := f.h.ArtworkStore.Stat(ctx, src.PosterURL); err != nil {
		t.Fatalf("source poster after the copy's replace: %v", err)
	}
}

func (f *adminCollectionFixture) renameRetitlesRows(t *testing.T) {
	ctx := t.Context()
	written, err := f.put(t, "friend-main", "ref-rename", PersonalCollectionCreateRequest{Name: "Before"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.friend.SaveSectionOverrides(ctx, "friend-main", "home", "", nil, []userstore.SectionOverride{{
		ID: "row", IsUserAdded: true, UserSectionType: "collection", UserTitle: "Before",
		UserConfig: `{"user_collection_id":"` + written.ID + `"}`,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.put(t, "friend-main", "ref-rename", PersonalCollectionCreateRequest{Name: "After"}); err != nil {
		t.Fatal(err)
	}
	rows, err := f.friend.ListSectionOverrides(ctx, "friend-main", "home", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].UserTitle != "After" {
		t.Fatalf("rows after the rename = %+v, want the row titled After", rows)
	}
}

func (f *adminCollectionFixture) missingPosterImage(t *testing.T) {
	ctx := t.Context()
	source := f.ownerCollection(t, "Lost poster")
	if _, err := f.h.UploadPersonalCollectionPoster(ctx, f.ownerID, "owner-main", source, testCollectionSolidJPEG(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.ArtworkStore.DeletePrefix(ctx, userCollectionImagePrefix+"/"+source+"/"); err != nil {
		t.Fatal(err)
	}
	c, err := f.putPosterFrom(t, "ref-lost-poster", source, PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil || c.PosterURL != "" {
		t.Fatalf("copy of a lost poster = %+v, %v; want written with no poster", c, err)
	}
}

func (f *adminCollectionFixture) legacyPosterRevisioned(t *testing.T) {
	ctx := t.Context()
	source := f.ownerCollection(t, "Legacy poster")
	legacy := userCollectionImagePrefix + "/" + source + "/poster/original.jpg"
	if err := f.h.ArtworkStore.Put(ctx, legacy, testCollectionSolidJPEG(t)); err != nil {
		t.Fatal(err)
	}
	if err := f.owner.UpdateCollection(ctx, userstore.UpdateCollectionInput{ID: source, RequestProfileID: "owner-main", PosterURL: &legacy}); err != nil {
		t.Fatal(err)
	}
	c, err := f.putPosterFrom(t, "ref-legacy-poster", source, PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil {
		t.Fatal(err)
	}
	if !usercollections.OwnsPosterKey(c.ID, c.PosterURL) || artworkkey.Revision(c.PosterURL) == "" {
		t.Fatalf("copy of a legacy poster = %q, want a revisioned key of its own", c.PosterURL)
	}
}

func (f *adminCollectionFixture) posterTargetGone(t *testing.T) {
	err := f.h.pointCollectionAtPoster(t.Context(), f.friend, "gone", "friend-main", "", userCollectionImagePrefix+"/gone/poster/original.0a.webp", "")
	if apiErr, ok := errors.AsType[*APIError](err); err == nil || (ok && apiErr.Status == http.StatusForbidden) {
		t.Fatalf("poster for a missing collection = %v, want a server error, not 403", err)
	}
}

// object reads one stored artwork object.
func (f *adminCollectionFixture) object(t *testing.T, key string) []byte {
	t.Helper()
	body, _, err := f.h.ArtworkStore.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("reading %s: %v", key, err)
	}
	defer body.Close() //nolint:errcheck // a test read
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f *adminCollectionFixture) urlPosterReused(t *testing.T) {
	ctx := t.Context()
	source := f.ownerCollection(t, "Imported poster")
	poster := "https://img.example.test/poster.jpg"
	if err := f.owner.UpdateCollection(ctx, userstore.UpdateCollectionInput{ID: source, RequestProfileID: "owner-main", PosterURL: &poster}); err != nil {
		t.Fatal(err)
	}
	src, err := f.h.GetAdminOwnedCollection(ctx, f.ownerID, source)
	if err != nil {
		t.Fatal(err)
	}
	if src.PosterSource != CollectionPosterURL {
		t.Fatalf("source poster_source = %q, want url", src.PosterSource)
	}
	c, err := f.putPosterFrom(t, "ref-url-poster", source, PersonalCollectionCreateRequest{Name: "Copy"})
	if err != nil {
		t.Fatal(err)
	}
	if c.PosterURL != poster {
		t.Fatalf("copy poster = %q, want %q", c.PosterURL, poster)
	}
}

func (f *adminCollectionFixture) posterFromRefused(t *testing.T) {
	if _, err := f.putPosterFrom(t, "ref-missing", "no-such-collection", PersonalCollectionCreateRequest{Name: "X"}); fieldOf(err) != "poster_from" {
		t.Fatalf("poster_from an unknown collection = %v", err)
	}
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
