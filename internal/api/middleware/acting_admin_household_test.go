package middleware

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

func householdRequirement(required bool, err error) HouseholdProfileRequirement {
	return func(context.Context, int) (bool, error) { return required, err }
}

// TestMarkerEditHouseholdRule: the marker gate's admin grant is an
// acting-admin decision (#1911), so a profile-less admin session on a
// restricted household needs an assigned marker_edit like any other caller.
// The legacy and the policy-backed gate answer every case identically.
func TestMarkerEditHouseholdRule(t *testing.T) {
	pdp := newMiddlewarePolicyPDP(t)
	admin := &models.User{ID: 7, Role: "admin", Enabled: true, Permissions: []string{}}
	granted := &models.User{ID: 7, Role: "admin", Enabled: true, Permissions: []string{string(auth.PermissionMarkerEdit)}}
	for _, tc := range []struct {
		name      string
		user      *models.User
		household HouseholdProfileRequirement
		want      int
	}{
		{"restricted household", admin, householdRequirement(true, nil), http.StatusForbidden},
		{"restricted household, assigned grant", granted, householdRequirement(true, nil), http.StatusNoContent},
		{"unrestricted household", admin, householdRequirement(false, nil), http.StatusNoContent},
		{"lookup error", admin, householdRequirement(false, errors.New("store down")), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := captureMarkerEditResponse(
				NewPermissionMiddleware(fakePermissionUserLoader{user: tc.user}, nil, primaryChecker(true, true, nil), tc.household),
				adminClaims())
			if legacy.code != tc.want {
				t.Fatalf("legacy status = %d, want %d: %s", legacy.code, tc.want, legacy.body)
			}
			policyBacked := captureMarkerEditResponse(
				NewPolicyPermissionMiddleware(fakePermissionUserLoader{user: tc.user}, nil, primaryChecker(true, true, nil), tc.household, pdp),
				adminClaims())
			assertMiddlewareResponsesEqual(t, policyBacked, legacy)
		})
	}
}

func primaryChecker(isPrimary, found bool, err error) PrimaryProfileChecker {
	return func(_ context.Context, _ int, _ string) (bool, bool, error) {
		return isPrimary, found, err
	}
}
