package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

type fakeAdminAccessGroups struct {
	g       access.Group
	writes  int
	last    access.UpdateGroupInput
	created access.CreateGroupInput
	guard   access.GroupPrecondition
}

func fixtureAdminAccessGroups() *fakeAdminAccessGroups {
	return &fakeAdminAccessGroups{g: access.Group{ID: 7, Revision: 11, Name: "Group", MaxPlaybackQuality: "original", MaxProfiles: 5, MemberCount: 3, CreatedAt: fixedTime(), UpdatedAt: fixedTime()}}
}
func (f *fakeAdminAccessGroups) GetAdminAccessGroup(context.Context, int64) (*access.Group, error) {
	g := f.g
	return &g, nil
}
func (f *fakeAdminAccessGroups) ListAdminAccessGroupsPage(_ context.Context, after *access.GroupPageKey, _ int) ([]access.Group, bool, error) {
	g := f.g
	return []access.Group{g}, after == nil, nil
}
func (f *fakeAdminAccessGroups) CreateAdminAccessGroup(_ context.Context, in access.CreateGroupInput) (*access.Group, error) {
	f.created = in
	f.writes++
	g := f.g
	return &g, nil
}
func (f *fakeAdminAccessGroups) UpdateAdminAccessGroup(_ context.Context, _ int64, in access.UpdateGroupInput, guard access.GroupPrecondition) (*access.Group, error) {
	f.guard = guard
	f.writes++
	f.last = in
	f.g.Revision++
	g := f.g
	return &g, nil
}
func (f *fakeAdminAccessGroups) DeleteAdminAccessGroup(_ context.Context, _ int64, guard access.GroupPrecondition) error {
	f.guard = guard
	f.writes++
	return nil
}

// The group body has its own schema. Without its maximum the database would
// refuse the number, and the administrator would read a server error.
func TestAdminAccessGroupRefusesTooManyLiveStreams(t *testing.T) {
	f := fixtureAdminAccessGroups()
	deps := requestDeps(fixtureRequests())
	deps.AdminAccessGroups = f
	reply := do(t, NewHandler(deps), http.MethodPut, Prefix+"/admin/access-groups/7", `{"conditional_live_streams":2147483648}`, with(actingRequestAdmin, "If-Match", "*"))
	requireProblem(t, reply, TypeValidationFailed)
	if f.writes != 0 {
		t.Fatal("the count reached the store")
	}
}

func TestInvitationAccessGroupProblems(t *testing.T) {
	if p := groupProblem(t.Context(), &access.GroupUsedByInvitationsError{Count: 1}); p.Status != http.StatusConflict {
		t.Errorf("deleting a group with a pending invitation = %+v; want 409", p)
	}
	p := invitationProblem(access.ErrGroupNotFound, false)
	if p.Status != http.StatusUnprocessableEntity || len(p.Errors) != 1 || p.Errors[0].Location != "body.access_group_id" {
		t.Errorf("inviting into an unknown group = %+v; want 422 at body.access_group_id", p)
	}
}
