package notifications

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDeliveryRepositoryMarkReadBatchDB(t *testing.T) {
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

	prefix := fmt.Sprintf("notif-read-batch-%d", time.Now().UnixNano())
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM notification_deliveries WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = $1`, userID)
	})

	d1, d2, dRead, dOther := prefix+"-1", prefix+"-2", prefix+"-read", prefix+"-other"
	for _, row := range []struct {
		id, profile string
		read        bool
	}{
		{d1, "p-owner", false},
		{d2, "p-owner", false},
		{dRead, "p-owner", true},
		{dOther, "p-other", false},
	} {
		if row.read {
			if _, err := pool.Exec(ctx, `INSERT INTO notification_deliveries (id, user_id, profile_id, type, reason_flags, read_at) VALUES ($1,$2,$3,'episode_released','{}',now())`, row.id, userID, row.profile); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := pool.Exec(ctx, `INSERT INTO notification_deliveries (id, user_id, profile_id, type, reason_flags) VALUES ($1,$2,$3,'episode_released','{}')`, row.id, userID, row.profile); err != nil {
				t.Fatal(err)
			}
		}
	}

	repo := NewDeliveryRepository(pool)

	// Foreign profile's delivery fails atomically with ErrDeliveryNotFound; d1 remains unread.
	if _, err := repo.MarkReadBatch(ctx, userID, "p-owner", []string{d1, dOther}); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("foreign delivery err = %v, want ErrDeliveryNotFound", err)
	}
	if unread, _ := repo.UnreadCount(ctx, userID, "p-owner"); unread != 2 {
		t.Fatalf("unread after foreign 404 = %d, want 2", unread)
	}

	// Missing delivery fails atomically with ErrDeliveryNotFound; d1 remains unread.
	if _, err := repo.MarkReadBatch(ctx, userID, "p-owner", []string{d1, prefix + "-missing"}); !errors.Is(err, ErrDeliveryNotFound) {
		t.Fatalf("missing delivery err = %v, want ErrDeliveryNotFound", err)
	}

	// Valid mix of 2 unread + 1 already-read transitions only the 2 unread rows.
	marked, err := repo.MarkReadBatch(ctx, userID, "p-owner", []string{d2, dRead, d1})
	if err != nil {
		t.Fatalf("MarkReadBatch valid: %v", err)
	}
	if len(marked) != 2 {
		t.Fatalf("marked = %v, want 2 transitioned IDs", marked)
	}
	if unread, _ := repo.UnreadCount(ctx, userID, "p-owner"); unread != 0 {
		t.Fatalf("unread after mark = %d, want 0", unread)
	}

	// Replay succeeds with 0 transitioned IDs.
	marked, err = repo.MarkReadBatch(ctx, userID, "p-owner", []string{d1, d2})
	if err != nil || len(marked) != 0 {
		t.Fatalf("replay marked=%v err=%v; want empty, nil", marked, err)
	}
}
