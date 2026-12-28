package apiv2

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// TestFilePathsFollowTheGrantedAppPermissionRule: handlers.CanViewFilePaths
// answers false for every session another app's key opened, because
// metadata_curation counts for such a session only while an operation it
// gates is open to it (permittedPermissions), and none is. The handlers
// package cannot read the decision table, so the two are kept in step here:
// opening a metadata curation operation to such a session lists the
// permission and fails this test until CanViewFilePaths follows.
func TestFilePathsFollowTheGrantedAppPermissionRule(t *testing.T) {
	deps := appKeyDeps(&fakeAppKeys{enabled: true})
	view := deps.Accounts.(fakeAccounts).users[1]
	view.PolicyPermissions = []string{string(auth.PermissionMetadataCuration)}
	deps.Accounts = fakeAccounts{users: map[int]handlers.UserView{1: view}}
	rec := do(t, newTestHandler(t, deps), http.MethodGet, Prefix+"/account/me", "", bearer(grantedAppToken))
	var me Account
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &me) != nil {
		t.Fatalf("current user: %d %s", rec.Code, rec.Body.String())
	}
	if slices.Contains(me.Permissions, Permission(auth.PermissionMetadataCuration)) {
		t.Fatal("metadata_curation now counts for another app's session: make handlers.CanViewFilePaths follow the same rule")
	}
}
