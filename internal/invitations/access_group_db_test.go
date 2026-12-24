package invitations

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/models"
)

// groupInvite creates a group and an invitation into it that expires after ttl.
func (e *joinEnv) groupInvite(t *testing.T, label string, ttl time.Duration) (int64, *models.Invitation) {
	t.Helper()
	group, err := access.NewGroupStore(e.pool).Create(t.Context(), access.CreateGroupInput{Name: e.name(label), MaxPlaybackQuality: "original"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM access_groups WHERE id = $1`, group.ID)
	})
	inv, err := e.svc.repo.Create(t.Context(), e.groupInput(group.ID, ttl), HashToken(e.name(label)))
	if err != nil {
		t.Fatal(err)
	}
	return group.ID, inv
}

func (e *joinEnv) groupInput(groupID int64, ttl time.Duration) models.CreateInvitationInput {
	return models.CreateInvitationInput{Role: roleUser, AccessGroupID: &groupID, InvitedBy: int64(e.inviter),
		ExpiresAt: time.Now().Add(ttl), Delivery: string(DeliveryLink)}
}

// refusedForInvitations reports a refusal for want live invitations.
func refusedForInvitations(err error, want int) bool {
	used, ok := errors.AsType[*access.GroupUsedByInvitationsError](err)
	return ok && errors.Is(err, access.ErrGroupUsedByInvitations) && used.Count == want
}

func TestAccessGroupDeleteKeepsLiveInvitationGroupDB(t *testing.T) {
	e := newJoinEnv(t)
	groups := access.NewGroupStore(e.pool)
	groupID, inv := e.groupInvite(t, "live", time.Hour)

	err := groups.DeleteMovingMembers(t.Context(), groupID, access.GroupPrecondition{Any: true})
	stored, getErr := e.svc.repo.GetByID(t.Context(), inv.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if !refusedForInvitations(err, 1) || stored.AccessGroupID == nil || *stored.AccessGroupID != groupID || stored.RevokedAt != nil {
		t.Fatalf("delete with a live invitation: err=%v, group=%v, revoked=%v; want a refusal that leaves the invitation alone", err, stored.AccessGroupID, stored.RevokedAt)
	}

	// Accepted and revoked invitations are history and do not block.
	if err := e.svc.repo.Revoke(t.Context(), inv.ID); err != nil {
		t.Fatal(err)
	}
	accepted, err := e.svc.repo.Create(t.Context(), e.groupInput(groupID, time.Hour), HashToken(e.name("accepted")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(t.Context(), `UPDATE invitations SET accepted_at = now() WHERE id = $1`, accepted.ID); err != nil {
		t.Fatal(err)
	}
	if err := groups.DeleteMovingMembers(t.Context(), groupID, access.GroupPrecondition{Any: true}); err != nil {
		t.Fatalf("delete with only accepted and revoked invitations: %v", err)
	}
}

func TestAccessGroupDeleteRevokesExpiredInvitationDB(t *testing.T) {
	e := newJoinEnv(t)
	groupID, inv := e.groupInvite(t, "expired", -time.Hour)
	target := strconv.FormatInt(groupID, 10)
	ctx, _ := audittest.Context(t, e.pool, audittest.Request{Method: http.MethodDelete, Pattern: "/api/v2/admin/access-groups/{id}",
		Path: "/api/v2/admin/access-groups/" + target, UserID: &e.inviter, OptIn: true})
	if err := access.NewGroupStore(e.pool).DeleteMovingMembers(ctx, groupID, access.GroupPrecondition{Any: true}); err != nil {
		t.Fatal(err)
	}
	if resent, err := e.svc.repo.Resend(t.Context(), inv.ID, e.groupInput(groupID, time.Hour), HashToken(e.name("resent"))); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("resend after the group's delete = %+v, %v; want ErrNotClaimable", resent, err)
	}
	stored, err := e.svc.repo.GetByID(t.Context(), inv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RevokedAt == nil {
		t.Fatal("expired invitation was not revoked with its group")
	}
	revoked := audittest.One(t, e.pool, "access_group.deleted", "access_group", target).Change(t, "expired_invitations_revoked")
	if got := audittest.Value(revoked.After); got != "1" {
		t.Fatalf("audited revoked invitations = %s, want 1", got)
	}
	if _, err := e.svc.repo.Create(t.Context(), e.groupInput(groupID, time.Hour), HashToken(e.name("gone"))); !errors.Is(err, access.ErrGroupNotFound) {
		t.Fatalf("create into the deleted group = %v; want ErrGroupNotFound", err)
	}
}

// A resend that has locked the group finishes before the delete, which then
// refuses. Locking the invitation first would deadlock the two.
func TestAccessGroupDeleteWaitsForResendDB(t *testing.T) {
	e := newJoinEnv(t)
	groupID, inv := e.groupInvite(t, "race", -time.Hour)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	resendPool, deletePool := e.namedPool(t, "resend"), e.namedPool(t, "delete")

	// Hold the invitation row so the resend stops between its two locks.
	gate, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := gate.Exec(ctx, `SELECT id FROM invitations WHERE id = $1 FOR UPDATE`, inv.ID); err != nil {
		t.Fatal(err)
	}

	var resent *models.Invitation
	resendDone, deleteDone := make(chan error, 1), make(chan error, 1)
	go func() {
		var err error
		resent, err = NewRepository(resendPool).Resend(ctx, inv.ID, e.groupInput(groupID, time.Hour), HashToken(e.name("resent")))
		resendDone <- err
	}()
	waitForLock(t, e.pool, "resend-"+e.suffix)
	go func() {
		deleteDone <- access.NewGroupStore(deletePool).DeleteMovingMembers(ctx, groupID, access.GroupPrecondition{Any: true})
	}()
	waitForLock(t, e.pool, "delete-"+e.suffix)
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	resendErr, deleteErr := <-resendDone, <-deleteDone
	if resendErr != nil {
		t.Fatalf("resend = %v", resendErr)
	}
	if !refusedForInvitations(deleteErr, 1) || resent.AccessGroupID == nil || *resent.AccessGroupID != groupID {
		t.Fatalf("delete = %v, resent invitation's group = %v; want a refusal and group %d", deleteErr, resent.AccessGroupID, groupID)
	}
	stored, err := e.svc.repo.GetByID(ctx, resent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.AccessGroupID == nil || *stored.AccessGroupID != groupID {
		t.Fatalf("resent invitation's group after the delete = %v, want %d", stored.AccessGroupID, groupID)
	}
}

// A create waiting for a library that is being deleted must not hold its
// group: the library delete goes on to write access_groups, which a group
// write blocks, so the three would deadlock.
func TestInvitationCreateWaitsForLibraryBeforeGroupDB(t *testing.T) {
	e := newJoinEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	group, err := access.NewGroupStore(e.pool).Create(ctx, access.CreateGroupInput{Name: e.name("library"), MaxPlaybackQuality: "original"})
	if err != nil {
		t.Fatal(err)
	}
	var libraryID int
	if err := e.pool.QueryRow(ctx, `INSERT INTO media_folders (name, type) VALUES ($1, 'movies') RETURNING id`, e.name("library")).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM access_groups WHERE id = $1`, group.ID)
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, libraryID)
	})
	library, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = library.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := library.Exec(ctx, `SELECT id FROM media_folders WHERE id = $1 FOR UPDATE`, libraryID); err != nil {
		t.Fatal(err)
	}

	createPool, created := e.namedPool(t, "create"), make(chan error, 1)
	go func() {
		input := e.groupInput(group.ID, time.Hour)
		input.LibraryIDs = []int{libraryID}
		_, err := NewRepository(createPool).Create(ctx, input, HashToken(e.name("library")))
		created <- err
	}()
	waitForLock(t, e.pool, "create-"+e.suffix)
	if _, err := e.pool.Exec(ctx, `SELECT id FROM access_groups WHERE id = $1 FOR UPDATE NOWAIT`, group.ID); err != nil {
		t.Fatalf("group is locked while the create waits for its library: %v", err)
	}
	if err := library.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-created; err != nil {
		t.Fatal(err)
	}
}

// namedPool is a pool whose sessions waitForLock can find.
func (e *joinEnv) namedPool(t *testing.T, label string) *pgxpool.Pool {
	t.Helper()
	cfg := e.pool.Config()
	cfg.ConnConfig.RuntimeParams["application_name"] = label + "-" + e.suffix
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
