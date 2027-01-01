package progresssync

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

func TestUnlistedProgressReleasesSnapshotSlotDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	prefix := uuid.NewString()
	id := Identity{ProfileID: "owner"}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,role) VALUES ($1,'user') RETURNING id`, prefix).Scan(&id.UserID); err != nil {
		t.Fatal(err)
	}
	defer exec(`DELETE FROM users WHERE id=$1`, id.UserID)
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name) VALUES ('movies',$1) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	defer exec(`DELETE FROM media_folders WHERE id=$1`, folder)
	ids := []string{prefix + "-a", prefix + "-b", prefix + "-c"}
	defer exec(`DELETE FROM media_items WHERE content_id=ANY($1)`, ids)
	exec(`INSERT INTO media_items(content_id,type,title,status) SELECT id,'movie',id,'released' FROM unnest($1::text[]) id`, ids)
	exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) SELECT unnest($1::text[]),$2`, ids, folder)
	exec(`INSERT INTO user_watch_progress(user_id,profile_id,media_item_id,position_seconds) SELECT $1,$2,unnest($3::text[]),30`, id.UserID, id.ProfileID, ids)

	provider := pgstore.NewPostgresProvider(pool)
	store, err := provider.ForUser(ctx, id.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: id.ProfileID, Name: "owner"}); err != nil {
		t.Fatal(err)
	}
	engine, err := policy.NewEngine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(pool, provider, serversettings.NewServerSettingsRepo(pool), policy.NewViewerResolver(nil, provider, nil, policy.NewPDP(engine)))
	input := access.ResolveInput{UserID: id.UserID, ProfileID: id.ProfileID, SessionID: "session"}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := svc.resolveSnapshot(ctx, tx, input)
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{Input: input, Recheck: func(context.Context) (access.Scope, error) { return scope, nil }}
	repo, _, err := svc.repository(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	paged, err := repo.Create(ctx, id, uuid.NewString(), 1)
	if err != nil || paged.Next == nil {
		t.Fatalf("first page = %+v, %v", paged, err)
	}
	middle, err := repo.Read(ctx, id, *paged.Next)
	if err != nil || middle.Next == nil {
		t.Fatalf("middle page = %+v, %v", middle, err)
	}
	last, err := repo.Read(ctx, id, *middle.Next)
	if err != nil || last.Next != nil || len(last.Items) != 1 || last.Items[0].MediaItemID != ids[2] {
		t.Fatalf("terminal page = %+v, %v", last, err)
	}
	finish := func() error {
		return svc.finishActor(ctx, actor, last.Snapshot.AccessDigest, last.Snapshot, last.Items)
	}
	if err := finish(); err != nil {
		t.Fatalf("active page: %v", err)
	}
	replayID := uuid.NewString()
	if _, err := repo.Create(ctx, id, replayID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Create(ctx, id, uuid.NewString(), 2); !errors.Is(err, ErrQuota) {
		t.Fatalf("full account: %v", err)
	}

	exec(`DELETE FROM media_item_libraries WHERE content_id=$1`, ids[1])
	// Pin another node's view before the first reader commits the expiry.
	other, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if _, err := other.Exec(ctx, `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Read(ctx, id, *paged.Next); !errors.Is(err, ErrResetRequired) {
		t.Fatalf("continuation: %v", err)
	}
	s := paged.Snapshot
	if _, err := repo.readPage(ctx, other, s, id, s.Generation, s.AccessDigest, paged.Next.After); !errors.Is(err, ErrResetRequired) {
		t.Fatalf("competing expiry: %v", err)
	}
	// A different page retired the snapshot after the terminal page was read.
	if err := finish(); !errors.Is(err, ErrResetRequired) {
		t.Errorf("already read page after reset: %v", err)
	}
	replace := func() {
		t.Helper()
		page, err := repo.Create(ctx, id, uuid.NewString(), 2)
		if err != nil || len(page.Items) != 2 || page.Items[0].MediaItemID != ids[0] || page.Items[1].MediaItemID != ids[2] {
			t.Fatalf("replacement items = %+v, %v", page.Items, err)
		}
	}
	replace()
	if _, err := repo.Create(ctx, id, replayID, 2); !errors.Is(err, ErrResetRequired) {
		t.Fatalf("first-page replay: %v", err)
	}
	replace()
	// Retain the old intents even after cleanup so a retry cannot recapture state.
	if err := repo.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Create(ctx, id, paged.Snapshot.RequestID, 1); !errors.Is(err, ErrResetRequired) {
		t.Fatalf("retired intent: %v", err)
	}
}
