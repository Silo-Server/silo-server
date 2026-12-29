package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakePermissionUserLoader struct {
	user *models.User
	err  error
}

func (f fakePermissionUserLoader) GetByID(context.Context, int) (*models.User, error) {
	return f.user, f.err
}

type fakeTargetLibraryResolver struct {
	ids []int
	err error
}

func (f fakeTargetLibraryResolver) ResolveMetadataTargetLibraryIDs(context.Context, string) ([]int, error) {
	return f.ids, f.err
}

func requestWithItemID(role string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/admin/items/item-1/refresh-metadata", nil)
	ctx := SetClaims(req.Context(), &auth.Claims{UserID: 7, Role: role, TokenType: auth.TokenTypeAccess})
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", "item-1")
	ctx = context.WithValue(ctx, chi.RouteCtxKey, routeCtx)
	return req.WithContext(ctx)
}

// runMetadataCurationMiddlewareWithGroup exercises the legacy gate with an
// access-group provider wired, which is how an inherited (NULL) library list
// resolves to the group's list.
func runMetadataCurationMiddlewareWithGroup(user *models.User, targetIDs []int, groups access.GroupPolicyProvider) int {
	mw := NewPermissionMiddleware(
		fakePermissionUserLoader{user: user},
		fakeTargetLibraryResolver{ids: targetIDs},
		nil,
		nil,
		groups,
	)
	next := mw.RequireMetadataCurationForItem(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	rec := httptest.NewRecorder()
	next.ServeHTTP(rec, requestWithItemID("user"))
	return rec.Code
}

// The legacy gates apply the access group's permission mask, as the
// PDP-backed gates and the account payload do.
func TestLegacyPermissionGatesApplyGroupPermissionMask(t *testing.T) {
	groupID := int64(3)
	user := &models.User{
		ID:            7,
		Role:          "user",
		Enabled:       true,
		AccessGroupID: &groupID,
		Permissions:   []string{string(auth.PermissionMarkerEdit), string(auth.PermissionMetadataCuration)},
	}
	masked := middlewareGroupProvider{group: &access.GroupPolicy{AllowedPermissions: []string{}}}
	unmasked := middlewareGroupProvider{group: &access.GroupPolicy{}}

	if code := runMetadataCurationMiddlewareWithGroup(user, []int{1}, masked); code != http.StatusForbidden {
		t.Fatalf("curation status = %d, want %d when the group masks metadata_curation", code, http.StatusForbidden)
	}
	if code := runMetadataCurationMiddlewareWithGroup(user, []int{1}, unmasked); code != http.StatusNoContent {
		t.Fatalf("curation status = %d, want %d when the group does not mask", code, http.StatusNoContent)
	}

	runMarker := func(groups access.GroupPolicyProvider) int {
		mw := NewPermissionMiddleware(fakePermissionUserLoader{user: user}, nil, nil, nil, groups)
		next := mw.RequireMarkerEdit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, requestWithItemID("user"))
		return rec.Code
	}
	if code := runMarker(masked); code != http.StatusForbidden {
		t.Fatalf("marker status = %d, want %d when the group masks marker_edit", code, http.StatusForbidden)
	}
	if code := runMarker(unmasked); code != http.StatusNoContent {
		t.Fatalf("marker status = %d, want %d when the group does not mask", code, http.StatusNoContent)
	}
	if code := runMarker(middlewareGroupProvider{err: errors.New("group store down")}); code != http.StatusForbidden {
		t.Fatalf("marker status = %d, want %d when the group policy cannot be resolved", code, http.StatusForbidden)
	}
}
