package handlers

import (
	"context"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestUpdateAdminAccountSignsOutOnlyForCredentialEnabledAndPromotionChanges(t *testing.T) {
	permissions := []string{"marker_edit"}
	quality := "720p"
	password := "a-new-long-password"
	disabled := false
	admin := models.RoleAdmin
	user := models.RoleUser
	tests := []struct {
		name        string
		currentRole string
		input       models.UpdateUserInput
		wantRevoke  bool
	}{
		// The v2 group move reads the group inside the account transaction, so
		// that case is covered by TestUpdateRequiresSessionRevocation.
		{name: "permissions", input: models.UpdateUserInput{Permissions: &permissions}},
		{name: "playback quality override", input: models.UpdateUserInput{MaxPlaybackQuality: models.SetValue(quality)}},
		{name: "playback quality cleared", input: models.UpdateUserInput{MaxPlaybackQuality: models.ClearValue[string]()}},
		{name: "password", input: models.UpdateUserInput{Password: &password}, wantRevoke: true},
		{name: "disable", input: models.UpdateUserInput{Enabled: &disabled}, wantRevoke: true},
		// Sessions opened for an ordinary account, such as every visitor's on
		// a public demo, must not become administrator sessions.
		{name: "promotion", currentRole: models.RoleUser, input: models.UpdateUserInput{Role: &admin}, wantRevoke: true},
		{name: "role unchanged", currentRole: models.RoleAdmin, input: models.UpdateUserInput{Role: &admin}},
		{name: "demotion", currentRole: models.RoleAdmin, input: models.UpdateUserInput{Role: &user}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			role := tt.currentRole
			if role == "" {
				role = models.RoleUser
			}
			h, repo := newScopedKeyAdminHandler(role)
			current := "1080p"
			repo.user.MaxPlaybackQuality = &current
			var notified []int
			h.OnUserSessionsRevoked = func(_ context.Context, userID int) { notified = append(notified, userID) }

			if _, err := h.UpdateAdminAccount(apimw.SetClaims(context.Background(), jwtAdminClaims()), repo.user.ID, -1, 0, tt.input); err != nil {
				t.Fatalf("UpdateAdminAccount() error = %v", err)
			}
			if repo.revoked != tt.wantRevoke {
				t.Fatalf("sign-ins revoked = %v, want %v", repo.revoked, tt.wantRevoke)
			}
			if got := len(notified) == 1 && notified[0] == repo.user.ID; got != tt.wantRevoke {
				t.Fatalf("compatibility sessions dropped for %v, want revocation %v", notified, tt.wantRevoke)
			}
		})
	}
}

// Deleting an account ends its sessions the way a disable does, so the hook
// that withdraws its direct-connection entries runs for it too, and not for a
// delete the owner rules refuse.
func TestDeleteAdminAccountNotifiesSessionRevocation(t *testing.T) {
	for _, tt := range []struct {
		name    string
		current models.User
		wantErr bool
	}{
		{name: "deleted", current: userAccount()},
		{name: "refused", current: adminAccount(), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var notified []int
			h := &AdminHandler{userRepo: &mutatingUserRepo{current: tt.current}}
			h.OnUserSessionsRevoked = func(_ context.Context, userID int) { notified = append(notified, userID) }

			err := h.DeleteAdminAccount(claimsCtx(7), testAdminID, -1, 0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("DeleteAdminAccount() error = %v, want error %v", err, tt.wantErr)
			}
			if got := len(notified) == 1 && notified[0] == testAdminID; got == tt.wantErr {
				t.Fatalf("notified = %v with error %v, want notice only for a delete", notified, err)
			}
		})
	}
}

func TestPinOnGroupChange(t *testing.T) {
	gold, copper := int64(3), int64(4)
	current := &models.User{AccessGroupID: &gold}
	unpin := false
	tests := []struct {
		name  string
		input models.UpdateUserInput
		want  *bool
	}{
		{"moved to another group", models.UpdateUserInput{AccessGroupID: models.SetValue(copper)}, new(true)},
		{"same group resent", models.UpdateUserInput{AccessGroupID: models.SetValue(gold)}, nil},
		{"group not in the request", models.UpdateUserInput{}, nil},
		{"explicit pin wins", models.UpdateUserInput{AccessGroupID: models.SetValue(copper), AccessGroupPinned: &unpin}, &unpin},
	}
	for _, tt := range tests {
		input := tt.input
		pinOnGroupChange(current, &input)
		if (input.AccessGroupPinned == nil) != (tt.want == nil) || (tt.want != nil && *input.AccessGroupPinned != *tt.want) {
			t.Errorf("%s: pinned = %v, want %v", tt.name, input.AccessGroupPinned, tt.want)
		}
	}
}
