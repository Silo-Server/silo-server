package apiv2

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeExternalSignIn answers the external sign-in seam from memory. The
// member account (1) has one identity; unlinking it is refused unless
// allowUnlink is set.
type fakeExternalSignIn struct {
	allowUnlink  bool
	unlinked     []int64
	linked       []handlers.AdminIdentityLinkInput
	staged       []plugins.StagedConfig
	callbackMode string
	// credentialLinks are the directory links made.
	credentialLinks []handlers.CredentialsLinkInput
	// networkLinks are the network identity links made.
	networkLinks []handlers.NetworkLinkInput
	// profiles is the household the real household-manager rule judges; nil
	// is an unlocked primary profile (p-primary) and a second profile
	// (p-owner).
	profiles []userstore.Profile
}

func fixtureIdentity() handlers.ExternalIdentityView {
	signedIn := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	checked := time.Date(2026, 1, 3, 16, 7, 8, 0, time.UTC)
	return handlers.ExternalIdentityView{
		ID: 4, InstallationID: 3, ProviderID: "plugin:3:oidc", ProviderName: "Company SSO",
		ExternalSubject: "https://id.example.test/realms/silo|8f14e45f", Issuer: "https://id.example.test",
		Username: "alice", Email: "alice@example.test", DisplayName: "Alice Example",
		LinkedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), LastSignInAt: &signedIn,
		LastCheckedAt: &checked, LastCheckStatus: "active",
	}
}

// ListLocalPasswordOffAccounts answers two ordinary accounts email
// auto-match links and one admin nothing links, one per page.
func (f *fakeExternalSignIn) ListLocalPasswordOffAccounts(_ context.Context, q auth.LocalPasswordOffQuery) (auth.LocalPasswordOffPage, error) {
	page := auth.LocalPasswordOffPage{EmailAutoMatch: true, EmailMatchTotal: 2, AdminLinkTotal: 1}
	all := []auth.LocalPasswordOffAccount{
		{ID: 12, Username: "alice", Email: "alice@example.test", Role: "user", Reason: auth.LocalPasswordOffReasonEmailMatch},
		{ID: 13, Username: "bob", Email: "bob@example.test", Role: "user", Reason: auth.LocalPasswordOffReasonEmailMatch},
	}
	for _, account := range all {
		if len(page.Accounts) == q.Limit {
			page.More = true
			break
		}
		page.Accounts = append(page.Accounts, account)
	}
	return page, nil
}

func (f *fakeExternalSignIn) IdentitiesAvailable() bool     { return true }
func (f *fakeExternalSignIn) ConnectionTestAvailable() bool { return true }
func (f *fakeExternalSignIn) ListIdentities(_ context.Context, userID int) ([]handlers.ExternalIdentityView, error) {
	return []handlers.ExternalIdentityView{fixtureIdentity()}, nil
}
func (f *fakeExternalSignIn) CanUnlinkAccountIdentity(_ context.Context, userID int) (bool, error) {
	return f.allowUnlink, nil
}
func (f *fakeExternalSignIn) MayUnlinkAccountIdentity(ctx context.Context, userID int, profileID string, verify func(*userstore.Profile) error) (bool, error) {
	profiles := f.profiles
	if profiles == nil {
		profiles = []userstore.Profile{{ID: "p-primary", IsPrimary: true}, {ID: "p-owner"}}
	}
	rule := &handlers.ExternalSignInHandler{Stores: householdStores{profiles: profiles}}
	return rule.MayUnlinkAccountIdentity(ctx, userID, profileID, verify)
}
func (f *fakeExternalSignIn) UnlinkAccountIdentity(_ context.Context, userID int, identityID int64) error {
	if identityID == 6 && userID == 1 {
		// A second identity: the account keeps another way to sign in.
		f.unlinked = append(f.unlinked, identityID)
		return nil
	}
	if identityID != 4 || userID != 1 {
		return &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "Identity not found"}
	}
	if !f.allowUnlink {
		return &handlers.APIError{Status: http.StatusConflict, Code: "last_sign_in_method", Message: "The account has no other way to sign in; ask an administrator to set a password for it first"}
	}
	f.unlinked = append(f.unlinked, identityID)
	return nil
}
func (f *fakeExternalSignIn) LinkAdminUserIdentity(_ context.Context, userID int, in handlers.AdminIdentityLinkInput) (handlers.ExternalIdentityView, error) {
	if strings.HasSuffix(in.ExternalSubject, "|taken") {
		return handlers.ExternalIdentityView{}, &handlers.APIError{Status: http.StatusConflict, Code: "identity_linked_elsewhere", Message: "This identity is already linked to another account"}
	}
	f.linked = append(f.linked, in)
	view := fixtureIdentity()
	view.ID, view.InstallationID, view.ExternalSubject, view.Username, view.Email, view.DisplayName = 9, in.InstallationID, in.ExternalSubject, in.Username, in.Email, in.DisplayName
	view.LastSignInAt, view.LastCheckedAt, view.LastCheckStatus = nil, nil, ""
	return view, nil
}
func (f *fakeExternalSignIn) UnlinkAdminUserIdentity(_ context.Context, userID int, identityID int64) error {
	f.unlinked = append(f.unlinked, identityID)
	return nil
}
func (f *fakeExternalSignIn) TestAuthBinding(_ context.Context, installationID int, capabilityID string, staged []plugins.StagedConfig) (plugins.AuthConnectionTestResult, error) {
	f.staged = staged
	// Capability "ldap" is a password provider; every other one is OAuth.
	modes := []string{"oauth2"}
	return plugins.AuthConnectionTestResult{OK: false, Steps: []plugins.AuthConnectionTestStep{
		{ID: "discovery", Label: "Discovery document reachable", OK: true, Message: "Loaded https://id.example.test/.well-known/openid-configuration"},
		{ID: "issuer", Label: "Issuer matches", OK: false, Message: "The discovery document names a different issuer"},
	}, AuthModes: modes, CallbackMode: f.callbackMode}, nil
}

func (f *fakeExternalSignIn) CredentialsLinkingAvailable() bool { return true }

// LinkAccountIdentityCredentials links directory installation 4 for the
// local password "right password": the directory knows alice with
// "directory password", and bob belongs to another account.
func (f *fakeExternalSignIn) LinkAccountIdentityCredentials(_ context.Context, userID int, in handlers.CredentialsLinkInput) (handlers.ExternalIdentityView, error) {
	switch {
	case in.InstallationID != 4:
		return handlers.ExternalIdentityView{}, auth.ErrUnknownAuthInstallation
	case in.Password != "right password":
		return handlers.ExternalIdentityView{}, auth.ErrLinkTicketPassword
	case in.DirectoryUsername == "bob":
		return handlers.ExternalIdentityView{}, auth.ErrIdentityLinkedElsewhere
	case in.DirectoryUsername != "alice" || in.DirectoryPassword != "directory password":
		return handlers.ExternalIdentityView{}, auth.ErrInvalidCredentials
	}
	f.credentialLinks = append(f.credentialLinks, in)
	view := fixtureIdentity()
	view.ID, view.InstallationID, view.ProviderID, view.ProviderName = 7, 4, "plugin:4:ldap", "Company directory"
	view.ExternalSubject, view.Issuer = "4f1c8a52-3b1d-4d7e-9c2a-6b8f0e1d2c3a", "ldaps://ldap.example.test"
	view.LastSignInAt = nil
	return view, nil
}

func (f *fakeExternalSignIn) NetworkLinkingAvailable() bool { return true }

// LinkAccountIdentityNetwork links network installation 5 for the local
// password "right password" when the request came through its overlay
// (password "off overlay" stands in for one that did not).
func (f *fakeExternalSignIn) LinkAccountIdentityNetwork(_ context.Context, userID int, in handlers.NetworkLinkInput) (handlers.ExternalIdentityView, error) {
	switch {
	case in.InstallationID != 5:
		return handlers.ExternalIdentityView{}, auth.ErrUnknownAuthInstallation
	case in.Password == "off overlay":
		return handlers.ExternalIdentityView{}, auth.ErrNetworkIdentityRequired
	case in.Password != "right password":
		return handlers.ExternalIdentityView{}, auth.ErrLinkTicketPassword
	}
	f.networkLinks = append(f.networkLinks, in)
	view := fixtureIdentity()
	view.ID, view.InstallationID, view.ProviderID, view.ProviderName = 8, 5, "plugin:5:tailscale", "Tailscale"
	view.ExternalSubject, view.Issuer = "controlplane.tailscale.com|123456789", "https://controlplane.tailscale.com"
	view.Username, view.Email = "alice@example.test", "alice@example.test"
	view.LastSignInAt = nil
	return view, nil
}

func externalSignInDeps(f *fakeExternalSignIn) Dependencies {
	deps := pilotDeps(nil, nil)
	deps.ExternalSignIn = f
	return deps
}
