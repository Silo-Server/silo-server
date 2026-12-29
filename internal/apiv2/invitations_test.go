package apiv2

import (
	"context"
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/invitations"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeInvitations struct {
	profile                           bool
	row                               models.Invitation
	send                              *invitations.SendInput
	writes                            int
	lookupErr, errorAccept, errorSend error
	after                             *invitations.PageKey
	acceptEmail                       string
	emailDelivery                     bool
	resendDelivery                    *invitations.Delivery
	// appCode is the last IssueAppCode request; appCodeErr its answer.
	appCode *invitations.AppCodeRequest
	// localPasswordsOff reports local password sign-in off in Lookup.
	localPasswordsOff bool
}

func (f *fakeInvitations) IssueAppCode(_ context.Context, in invitations.AppCodeRequest) (auth.IssuedAppCode, error) {
	f.writes++
	f.appCode = &in
	issued := testIssuedAppCode()
	issued.LinkAllowed = f.row.Role == models.RoleUser
	return issued, nil
}

func fixtureInvitations() *fakeInvitations {
	return &fakeInvitations{profile: true, row: models.Invitation{ID: 7, Email: "invitee@example.invalid", Role: models.RoleUser, TokenHash: "private-token-hash", CreateProfile: true, ShowTour: true, InvitedBy: 2, InvitedByName: "Admin", CreatedAt: fixedTime(), ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)}}
}
func (f *fakeInvitations) SupportsDefaultProfile() bool { return f.profile }
func (f *fakeInvitations) EmailDeliveryAvailable(context.Context) bool {
	return f.emailDelivery
}
func (f *fakeInvitations) Lookup(_ context.Context, token string) (*invitations.LookupResult, error) {
	if token == "expired" || token == "revoked" || token == "consumed" {
		return nil, invitations.ErrNotFound
	}
	return &invitations.LookupResult{Email: f.row.Email, EmailRequired: f.row.Email == "", Note: f.row.Note, InviterName: f.row.InvitedByName, ServerName: "Server", ExpiresAt: f.row.ExpiresAt, ShowTour: true, CreateProfile: f.row.CreateProfile, LocalPasswords: !f.localPasswordsOff}, f.lookupErr
}
func (f *fakeInvitations) AcceptInvitation(_ context.Context, token, email, _, _, _ string) (handlers.InvitationAcceptanceView, error) {
	f.writes++
	f.acceptEmail = email
	v := handlers.InvitationAcceptanceView{Username: f.row.Email, Tokens: &handlers.TokenPairView{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresIn: 3600, User: handlers.UserView{ID: 3, Username: f.row.Email, Role: models.RoleUser, CreatedAt: fixtureAccountCreatedAt}}}
	if token == "sign-in-required" {
		return v, invitations.ErrSessionStart
	}
	return v, f.errorAccept
}
func (f *fakeInvitations) GetByID(context.Context, int64) (*models.Invitation, error) {
	r := f.row
	return &r, nil
}
func (f *fakeInvitations) ListPage(_ context.Context, after *invitations.PageKey, _ int) ([]*models.Invitation, bool, error) {
	f.after = after
	r := f.row
	return []*models.Invitation{&r}, after == nil, nil
}
func (f *fakeInvitations) Send(_ context.Context, in invitations.SendInput) (*invitations.SendResult, error) {
	f.send = &in
	f.writes++
	r := f.row
	r.CreateProfile = in.CreateProfile
	r.ShowTour = in.ShowTour
	r.LibraryIDs = in.LibraryIDs
	r.Email = in.Email
	// Mirror the service: an address is emailed when a sender is configured;
	// otherwise, or for delivery=link, the link is delivered manually.
	emailed := in.Email != "" && f.emailDelivery
	r.Delivery = models.InvitationDeliveryLink
	result := &invitations.SendResult{Invitation: &r, ClaimURL: "https://server.example.invalid/invite#synthetic-token", EmailSent: emailed, Delivery: in.Delivery}
	if in.Note == "smtp-failed" {
		return result, errors.New("private SMTP credential")
	}
	return result, f.errorSend
}
func (f *fakeInvitations) Resend(_ context.Context, _, _ int64, delivery invitations.Delivery) (*invitations.SendResult, error) {
	f.resendDelivery = &delivery
	f.writes++
	r := f.row
	r.ID = 8
	return &invitations.SendResult{Invitation: &r, ClaimURL: "https://server.example.invalid/invite#replacement-token", Delivery: delivery}, f.errorSend
}
func (f *fakeInvitations) Revoke(context.Context, int64) error { f.writes++; return nil }
