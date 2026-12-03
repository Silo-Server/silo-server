package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// insertTestBook adds an audiobook media item and removes it after the test.
func insertTestBook(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	id := "abs-h2-" + uuid.NewString()
	if _, err := pool.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title) VALUES($1,'audiobook','Book')`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, id) })
	return id
}

// TestABSRSSFeedStoreDB covers the feed store: feeds for a book, a
// collection and a series; a taken slug is ErrSlugInUse; the per-entity
// lookup returns each entity's oldest feed; closing deletes the feed so its
// slug can be used again; and deleting the book or collection removes its
// feed. Catches a feed outliving its entity, and the slug staying blocked
// after a close.
func TestABSRSSFeedStoreDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	feeds := &ABSRSSFeedStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	book := insertTestBook(t, pool)
	coll := abs.Collection{ID: "c-" + uuid.NewString(), UserID: uid, Name: "Coll", IsPublic: true}
	if err := (&ABSCollectionStore{Pool: pool}).CreateCollection(ctx, coll); err != nil {
		t.Fatal(err)
	}
	desc := "about"
	slug := func(s string) string { return fmt.Sprintf("%s-%d", s, time.Now().UnixNano()) }
	itemFeed := abs.RSSFeed{ID: uuid.NewString(), UserID: uid, EntityType: abs.FeedEntityLibraryItem, EntityID: book,
		Slug: slug("item"), ServerAddress: "http://x", Title: "Book", Description: &desc, PreventIndexing: true}
	collFeed := abs.RSSFeed{ID: uuid.NewString(), UserID: uid, EntityType: abs.FeedEntityCollection, EntityID: coll.ID,
		CollectionUserID: uid, Slug: slug("coll"), Title: "Coll"}
	seriesFeed := abs.RSSFeed{ID: uuid.NewString(), UserID: uid, EntityType: abs.FeedEntitySeries, EntityID: "dune", Slug: slug("series")}
	for _, f := range []abs.RSSFeed{itemFeed, collFeed, seriesFeed} {
		if err := feeds.CreateFeed(ctx, f); err != nil {
			t.Fatalf("CreateFeed %s: %v", f.EntityType, err)
		}
	}
	dup := seriesFeed
	dup.ID = uuid.NewString()
	if err := feeds.CreateFeed(ctx, dup); !errors.Is(err, abs.ErrSlugInUse) {
		t.Fatalf("duplicate slug: %v, want ErrSlugInUse", err)
	}

	got, err := feeds.GetFeedBySlug(ctx, itemFeed.Slug)
	if err != nil || got.EntityID != book || got.Description == nil || *got.Description != desc || !got.PreventIndexing || got.ServerAddress != "http://x" {
		t.Fatalf("GetFeedBySlug = %+v, %v", got, err)
	}
	byEntity, err := feeds.FeedsForEntities(ctx, abs.FeedEntitySeries, []string{"dune", "other"})
	if err != nil || len(byEntity) != 1 || byEntity["dune"].ID != seriesFeed.ID {
		t.Fatalf("FeedsForEntities = %+v, %v", byEntity, err)
	}

	if ok, err := feeds.DeleteFeed(ctx, seriesFeed.ID); err != nil || !ok {
		t.Fatalf("DeleteFeed = %v, %v", ok, err)
	}
	if ok, _ := feeds.DeleteFeed(ctx, seriesFeed.ID); ok {
		t.Fatal("second DeleteFeed reported a feed")
	}
	if err := feeds.CreateFeed(ctx, dup); err != nil {
		t.Fatalf("reusing a closed feed's slug: %v", err)
	}
	t.Cleanup(func() { _, _ = feeds.DeleteFeed(context.Background(), dup.ID) })

	if err := (&ABSCollectionStore{Pool: pool}).DeleteCollection(ctx, coll.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, book); err != nil {
		t.Fatal(err)
	}
	for _, f := range []abs.RSSFeed{itemFeed, collFeed} {
		if _, err := feeds.GetFeed(ctx, f.ID); !errors.Is(err, abs.ErrNotFound) {
			t.Errorf("%s feed after its entity was deleted: %v, want ErrNotFound", f.EntityType, err)
		}
	}
}

// TestABSShareStoreDB covers media item shares: one share per book and per
// slug, an expired share is gone (and blocks neither), a session follows
// its cookie to another share and records the position, an idle session is
// gone, and deleting a share removes its sessions. Catches an expired link
// still playing, and a listener's session surviving its share.
func TestABSShareStoreDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	shares := &ABSShareStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	book, other := insertTestBook(t, pool), insertTestBook(t, pool)
	now := time.Now()
	slug := fmt.Sprintf("share-%d", now.UnixNano())
	s := abs.MediaItemShare{ID: uuid.NewString(), Slug: slug, MediaItemID: book, MediaItemType: "book", UserID: uid,
		IsDownloadable: true, CreatedAt: now, UpdatedAt: now}
	if err := shares.CreateShare(ctx, s); err != nil {
		t.Fatal(err)
	}
	sameBook := s
	sameBook.ID, sameBook.Slug = uuid.NewString(), slug+"-b"
	if err := shares.CreateShare(ctx, sameBook); !errors.Is(err, abs.ErrItemAlreadyShared) {
		t.Fatalf("second share of a book: %v, want ErrItemAlreadyShared", err)
	}
	sameSlug := s
	sameSlug.ID, sameSlug.MediaItemID = uuid.NewString(), other
	if err := shares.CreateShare(ctx, sameSlug); !errors.Is(err, abs.ErrSlugInUse) {
		t.Fatalf("taken slug: %v, want ErrSlugInUse", err)
	}
	if got, err := shares.GetShareBySlug(ctx, slug); err != nil || got.ID != s.ID || !got.IsDownloadable || got.ExpiresAt != nil {
		t.Fatalf("GetShareBySlug = %+v, %v", got, err)
	}

	past := now.Add(-time.Minute)
	expired := abs.MediaItemShare{ID: uuid.NewString(), Slug: slug + "-old", MediaItemID: other, MediaItemType: "book",
		UserID: uid, ExpiresAt: &past, CreatedAt: now, UpdatedAt: now}
	if _, err := pool.Exec(ctx, `INSERT INTO abs_media_item_shares (id, slug, media_item_id, user_id, expires_at) VALUES ($1,$2,$3,$4,$5)`,
		expired.ID, expired.Slug, other, user.ID, past); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.GetShareBySlug(ctx, expired.Slug); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("expired share by slug: %v, want ErrNotFound", err)
	}
	if got, _ := shares.SharesForItems(ctx, []string{book, other}); len(got) != 1 || got[book].ID != s.ID {
		t.Fatalf("SharesForItems = %+v, want only the live share", got)
	}
	again := expired
	again.ID, again.ExpiresAt = uuid.NewString(), nil
	if err := shares.CreateShare(ctx, again); err != nil {
		t.Fatalf("sharing a book whose share expired: %v", err)
	}

	sess := abs.ShareSession{ID: uuid.NewString(), ShareID: s.ID, Duration: 100, CreatedAt: now, UpdatedAt: now}
	if err := shares.PutShareSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := shares.UpdateShareSessionTime(ctx, sess.ID, 42); err != nil {
		t.Fatal(err)
	}
	if got, err := shares.GetShareSession(ctx, sess.ID); err != nil || got.CurrentTime != 42 || got.ShareID != s.ID || got.Duration != 100 {
		t.Fatalf("GetShareSession = %+v, %v", got, err)
	}
	// A colliding session ID never overwrites an existing session row on another share.
	moved := sess
	moved.ShareID = again.ID
	if err := shares.PutShareSession(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if got, _ := shares.GetShareSession(ctx, sess.ID); got.ShareID != s.ID || got.CurrentTime != 42 {
		t.Fatalf("session after colliding insert = %+v, want original share and progress intact", got)
	}
	if _, err := pool.Exec(ctx, `UPDATE abs_media_item_share_sessions SET updated_at = now() - interval '25 hours' WHERE id = $1`, sess.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.GetShareSession(ctx, sess.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("idle session: %v, want ErrNotFound", err)
	}

	live := abs.ShareSession{ID: uuid.NewString(), ShareID: s.ID, CreatedAt: now, UpdatedAt: now}
	if err := shares.PutShareSession(ctx, live); err != nil {
		t.Fatal(err)
	}
	if ok, err := shares.DeleteShare(ctx, s.ID); err != nil || !ok {
		t.Fatalf("DeleteShare = %v, %v", ok, err)
	}
	if _, err := shares.GetShareSession(ctx, live.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("session of a deleted share: %v, want ErrNotFound", err)
	}
	if ok, _ := shares.DeleteShare(ctx, s.ID); ok {
		t.Fatal("second DeleteShare reported a share")
	}
}

// TestABSEreaderDeviceStoreDB: each profile keeps its own device list, and a
// save replaces the whole list. Catches one household member's devices
// showing up for another.
func TestABSEreaderDeviceStoreDB(t *testing.T) {
	pool, _, user := absTestAccount(t)
	ctx := t.Context()
	store := &ABSEreaderDeviceStore{Pool: pool}
	uid := strconv.Itoa(user.ID)
	profile := uuid.NewString()
	kindle := abs.EreaderDevice{Name: "Kindle", Email: "k@example.test", AvailabilityOption: "specificUsers", Users: []string{uid}}
	kobo := abs.EreaderDevice{Name: "Kobo", Email: "o@example.test", AvailabilityOption: "specificUsers", Users: []string{uid}}
	if err := store.ReplaceDevices(ctx, uid, profile, []abs.EreaderDevice{kindle, kobo}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ListDevices(ctx, uid, ""); err != nil || len(got) != 0 {
		t.Fatalf("no-profile devices = %+v, %v, want none", got, err)
	}
	if err := store.ReplaceDevices(ctx, uid, profile, []abs.EreaderDevice{kobo}); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListDevices(ctx, uid, profile)
	if err != nil || len(got) != 1 || got[0].Name != "Kobo" || got[0].Users[0] != uid {
		t.Fatalf("profile devices = %+v, %v, want only Kobo", got, err)
	}
}
