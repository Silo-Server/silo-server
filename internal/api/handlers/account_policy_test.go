package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

type accountPolicyTestGroups struct {
	policy *access.GroupPolicy
	err    error
}

func (g accountPolicyTestGroups) GetPolicyForUser(context.Context, int) (*access.GroupPolicy, error) {
	return g.policy, g.err
}

// File-path visibility follows the same masked metadata_curation grant as the
// curation gate.
func TestHasMaskedMetadataCuration(t *testing.T) {
	groupID := int64(4)
	curator := &models.User{ID: 9, Role: models.RoleUser, Enabled: true, Permissions: []string{"metadata_curation"}, AccessGroupID: &groupID}
	masking := access.NoGroupPolicy()
	masking.AllowedPermissions = []string{"marker_edit"}
	open := access.NoGroupPolicy()

	tests := []struct {
		name   string
		user   *models.User
		groups access.GroupPolicyProvider
		want   bool
	}{
		{name: "group allows", user: curator, groups: accountPolicyTestGroups{policy: &open}, want: true},
		{name: "group masks", user: curator, groups: accountPolicyTestGroups{policy: &masking}},
		{name: "lookup fails", user: curator, groups: accountPolicyTestGroups{err: errors.New("db down")}},
		{name: "disabled", user: &models.User{ID: 5, Role: models.RoleUser, Permissions: []string{"metadata_curation"}}, groups: accountPolicyTestGroups{policy: &open}},
		{name: "not assigned", user: &models.User{ID: 3, Role: models.RoleUser, Enabled: true}, groups: accountPolicyTestGroups{policy: &open}},
		{name: "nil user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasMaskedMetadataCuration(context.Background(), tt.user, tt.groups); got != tt.want {
				t.Fatalf("hasMaskedMetadataCuration = %t, want %t", got, tt.want)
			}
			if tt.user == nil {
				return
			}
			// A request whose viewer gate resolved the account answers the
			// same without reading it again.
			policy, err := access.EffectivePolicyForUser(context.Background(), tt.user, tt.groups)
			if err != nil {
				return // The gate refuses the request.
			}
			ctx := access.SetResolvedUserPolicy(context.Background(), access.ResolvedUserPolicy{
				UserID: tt.user.ID, Policy: policy, Resolved: true, Enabled: tt.user.Enabled, Permissions: tt.user.Permissions,
			})
			h := &ItemsHandler{UserRepo: auth.NewUserRepository(nil), AccessGroups: tt.groups}
			if got := h.accountCuratesMetadata(ctx, tt.user.ID); got != tt.want {
				t.Fatalf("resolved account curates = %t, want %t", got, tt.want)
			}
		})
	}
}
