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
