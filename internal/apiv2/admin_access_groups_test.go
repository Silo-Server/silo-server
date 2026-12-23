package apiv2

import (
	"context"
	"net/http"
	"strings"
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

func TestInvitationAccessGroupProblems(t *testing.T) {
	for name, tc := range map[string]struct {
		problem  *Problem
		status   int
		detail   string
		location string
	}{
		"one invitation":  {problem: groupProblem(t.Context(), &access.GroupUsedByInvitationsError{Count: 1}), status: http.StatusConflict, detail: "1 pending invitation uses"},
		"two invitations": {problem: groupProblem(t.Context(), &access.GroupUsedByInvitationsError{Count: 2}), status: http.StatusConflict, detail: "2 pending invitations use"},
		"unknown group":   {problem: invitationProblem(access.ErrGroupNotFound, false), status: http.StatusUnprocessableEntity, location: "body.access_group_id"},
	} {
		t.Run(name, func(t *testing.T) {
			var location string
			if len(tc.problem.Errors) == 1 {
				location = tc.problem.Errors[0].Location
			}
			if tc.problem.Status != tc.status || !strings.HasPrefix(tc.problem.Detail, tc.detail) || location != tc.location {
				t.Fatalf("problem = %+v; want %d %q at %q", tc.problem, tc.status, tc.detail, tc.location)
			}
		})
	}
}
