package invitations

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The name and email a join's account takes. A username that looks like an
// address must be the address given with it: otherwise an invitee could
// hold someone else's address as a name and block that person's own
// invitation.
func TestJoinAccountName(t *testing.T) {
	link := &models.Invitation{}
	for _, tc := range []struct {
		name            string
		inv             *models.Invitation
		in              AppCodeRequest
		username, email string
		err             error
	}{
		{name: "emailed invitation", inv: &models.Invitation{Email: "sam@example.test"}, in: AppCodeRequest{Username: "other"},
			username: "sam@example.test", email: "sam@example.test"},
		{name: "username and email", inv: link, in: AppCodeRequest{Username: "sam", Email: "sam@example.test"}, username: "sam", email: "sam@example.test"},
		{name: "no username", inv: link, in: AppCodeRequest{Email: "sam@example.test"}, err: ErrUsernameRequired},
		{name: "someone else's address as a username", inv: link, in: AppCodeRequest{Username: "bob@corp.example"}, err: ErrUsernameIsAddress},
		{name: "the address given as both", inv: link, in: AppCodeRequest{Username: "Sam@Example.test", Email: "sam@example.test"},
			username: "Sam@Example.test", email: "sam@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			username, email, err := joinAccountName(tc.inv, tc.in)
			if !errors.Is(err, tc.err) || username != tc.username || email != tc.email {
				t.Fatalf("joinAccountName = %q, %q, %v; want %q, %q, %v", username, email, err, tc.username, tc.email, tc.err)
			}
		})
	}
}

// A join code may travel in a link only when the account it creates has no
// administrative power: a link can reach an app other than Silo, which would
// redeem the code first. One row per field an invitation carries.
func TestJoinLinkAllowed(t *testing.T) {
	group := int64(3)
	for _, tc := range []struct {
		name string
		inv  models.Invitation
		edit func(*auth.CreateAccountInput)
		want bool
	}{
		{name: "an ordinary invitation", inv: models.Invitation{Role: models.RoleUser}, want: true},
		{name: "the administrator role", inv: models.Invitation{Role: models.RoleAdmin}},
		{name: "a role this server doesn't know", inv: models.Invitation{Role: "owner"}},
		{name: "an access group, which only narrows", inv: models.Invitation{Role: models.RoleUser, AccessGroupID: &group}, want: true},
		{name: "catalog curation, were an account to start with it", inv: models.Invitation{Role: models.RoleUser},
			edit: func(in *auth.CreateAccountInput) {
				in.User.Permissions = []string{string(auth.PermissionMetadataCuration)}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := joinAccountInput(&tc.inv, "sam", tc.inv.Email)
			if tc.edit != nil {
				tc.edit(&input)
			}
			if got := linkAllowed(input); got != tc.want {
				t.Fatalf("linkAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}
