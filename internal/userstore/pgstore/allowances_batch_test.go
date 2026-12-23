package pgstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestTitleAllowancesPatchBatchDB(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	userID := seedTestUser(t, pool, "batch-allowances")
	store := newStore(pool, userID)

	prefix := fmt.Sprintf("allow-batch-%d", time.Now().UnixNano())
	m1, m2, m3 := prefix+"-1", prefix+"-2", prefix+"-3"
	for _, id := range []string{m1, m2, m3} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres,default_metadata_language) VALUES($1,'movie','Title','{}','en')`, id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM profile_title_allowances WHERE user_id = $1`, userID)
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})

	const primaryID = "p-primary"
	const childID = "p-child"
	if err := store.CreateProfile(ctx, userstore.Profile{ID: primaryID, Name: "Parent", IsPrimary: true}); err != nil {
		t.Fatalf("CreateProfile primary: %v", err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: childID, Name: "Child", IsChild: true, MaxContentRating: "PG"}); err != nil {
		t.Fatalf("CreateProfile child: %v", err)
	}

	var pinRev int64
	if err := pool.QueryRow(ctx, `SELECT pin_revision FROM user_profiles WHERE user_id = $1 AND id = $2`, userID, primaryID).Scan(&pinRev); err != nil {
		t.Fatal(err)
	}
	var revBefore int64
	if err := pool.QueryRow(ctx, `SELECT access_policy_revision FROM users WHERE id = $1`, userID).Scan(&revBefore); err != nil {
		t.Fatal(err)
	}

	allowances := NewTitleAllowances(pool)
	manager := userstore.AllowanceManager{UserID: userID, ProfileID: primaryID, PINRevision: pinRev}

	// Wrong PIN revision fails with ErrAllowanceManagerChanged before writing.
	stale := manager
	stale.PINRevision = pinRev + 99
	if _, err := allowances.PatchTitleAllowances(ctx, stale, childID, []string{m1}, nil); !errors.Is(err, userstore.ErrAllowanceManagerChanged) {
		t.Fatalf("stale PIN err = %v, want ErrAllowanceManagerChanged", err)
	}

	// Valid batch add increments access_policy_revision once.
	changed, err := allowances.PatchTitleAllowances(ctx, manager, childID, []string{m1, m2}, []string{prefix + "-absent"})
	if err != nil || !changed {
		t.Fatalf("PatchTitleAllowances add: changed=%v err=%v", changed, err)
	}
	var revAfterAdd int64
	if err := pool.QueryRow(ctx, `SELECT access_policy_revision FROM users WHERE id = $1`, userID).Scan(&revAfterAdd); err != nil {
		t.Fatal(err)
	}
	if revAfterAdd != revBefore+1 {
		t.Fatalf("access_policy_revision = %d, want %d", revAfterAdd, revBefore+1)
	}

	// Idempotent replay reports changed=false and does not bump revision.
	changed, err = allowances.PatchTitleAllowances(ctx, manager, childID, []string{m1, m2}, []string{prefix + "-absent"})
	if err != nil || changed {
		t.Fatalf("replay changed=%v err=%v; want false, nil", changed, err)
	}
	var revAfterReplay int64
	if err := pool.QueryRow(ctx, `SELECT access_policy_revision FROM users WHERE id = $1`, userID).Scan(&revAfterReplay); err != nil {
		t.Fatal(err)
	}
	if revAfterReplay != revAfterAdd {
		t.Fatalf("replay bumped access_policy_revision from %d to %d", revAfterAdd, revAfterReplay)
	}

	// Mixed add + remove transitions both atomically and bumps revision once.
	changed, err = allowances.PatchTitleAllowances(ctx, manager, childID, []string{m3}, []string{m1})
	if err != nil || !changed {
		t.Fatalf("PatchTitleAllowances mixed: changed=%v err=%v", changed, err)
	}
	has1, _ := allowances.HasTitleAllowance(ctx, userID, childID, m1)
	has2, _ := allowances.HasTitleAllowance(ctx, userID, childID, m2)
	has3, _ := allowances.HasTitleAllowance(ctx, userID, childID, m3)
	if has1 || !has2 || !has3 {
		t.Fatalf("allowances after mixed = m1:%v m2:%v m3:%v; want false true true", has1, has2, has3)
	}
}
