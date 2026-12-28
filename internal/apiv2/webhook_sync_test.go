package apiv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/webhooksync"
)

const webhookFixtureID = "00000000-0000-4000-8000-000000000001"

type fakeWebhookManagement struct {
	calls     int
	user      int
	before    *webhooksync.PageKey
	deleteErr error
}

func (f *fakeWebhookManagement) ListWebhookConnections(_ context.Context, user int, before *webhooksync.PageKey, limit int) ([]webhooksync.Connection, bool, error) {
	f.calls++
	f.user = user
	f.before = before
	if before != nil {
		return []webhooksync.Connection{}, false, nil
	}
	return []webhooksync.Connection{{ID: webhookFixtureID, Provider: "plex", ServerID: "external", ServerName: "Example", DefaultProfileID: "p-owner", WebhookSecret: "receiver-secret", AccessToken: "must-not-be-returned", CreatedAt: fixedTime(), UpdatedAt: fixedTime()}}, true, nil
}
func (f *fakeWebhookManagement) CreateWebhookConnection(context.Context, int, webhooksync.CreateConnectionInput) (*webhooksync.CreateConnectionResult, error) {
	f.calls++
	return &webhooksync.CreateConnectionResult{Connection: webhooksync.Connection{ID: webhookFixtureID, CreatedAt: fixedTime(), UpdatedAt: fixedTime()}}, nil
}
func (f *fakeWebhookManagement) UpdateWebhookConnection(context.Context, int, string, webhooksync.UpdateConnectionInput) (*webhooksync.Connection, error) {
	f.calls++
	return &webhooksync.Connection{ID: webhookFixtureID, CreatedAt: fixedTime(), UpdatedAt: fixedTime()}, nil
}
func (f *fakeWebhookManagement) DeleteWebhookConnection(_ context.Context, user int, id string) error {
	f.calls++
	f.user = user
	return f.deleteErr
}
func (f *fakeWebhookManagement) GetWebhookMappings(context.Context, int, string) (*webhooksync.ProfileMappingsResponse, error) {
	f.calls++
	return &webhooksync.ProfileMappingsResponse{}, nil
}
func (f *fakeWebhookManagement) UpdateWebhookMappings(context.Context, int, string, webhooksync.UpdateProfileMappingsInput) ([]webhooksync.ProfileMapping, error) {
	f.calls++
	return nil, nil
}
func (f *fakeWebhookManagement) ListWebhookEvents(context.Context, int, string, *webhooksync.PageKey, int) ([]webhooksync.WebhookEventLog, bool, error) {
	f.calls++
	return nil, false, nil
}

// webhookManagement is the real household-manager rule over fixed profiles.
func webhookManagement(profiles []userstore.Profile) *handlers.WebhookSyncHandler {
	return handlers.NewWebhookSyncHandler(nil, householdStores{profiles: profiles})
}

// webhookManager is the member account acting as its primary profile.
func webhookManager() map[string]string {
	return with(bearer(memberToken), "X-Profile-Id", "p-primary")
}

// TestWebhookSyncV2HouseholdAdmission: connections are account-wide, the list
// carries each receiver secret, and mappings write into any profile, so every
// operation, reads included, answers only the household manager.
func TestWebhookSyncV2HouseholdAdmission(t *testing.T) {
	f := new(fakeWebhookManagement)
	stores := &householdStores{}
	deps := pilotDeps(nil, nil)
	deps.WebhookSync = f
	deps.WebhookSyncManagement = handlers.NewWebhookSyncHandler(nil, stores)
	h := newTestHandler(t, deps)
	unrestricted := []userstore.Profile{{ID: "p-primary", IsPrimary: true}, {ID: "p-owner"}}
	restricted := []userstore.Profile{{ID: "p-primary", IsPrimary: true}, {ID: "p-owner", MaxContentRating: "PG"}}
	locked := []userstore.Profile{{ID: "p-primary-locked", IsPrimary: true, PINHash: "synthetic-hash"}, {ID: "p-owner"}}
	connection := "/connections/" + webhookFixtureID
	for _, tc := range []struct {
		name     string
		profiles []userstore.Profile
		headers  map[string]string
		want     ProblemType
	}{
		{"primary", unrestricted, webhookManager(), ProblemType{}},
		{"secondary", unrestricted, profileOwner(), TypePermissionDenied},
		{"restricted secondary", restricted, profileOwner(), TypePermissionDenied},
		{"profileless member", unrestricted, bearer(memberToken), TypePermissionDenied},
		// A session naming the locked primary without proof never gets this
		// far: the viewer gate refuses it. A key skips that gate's PIN check.
		{"key skipped PIN", locked, with(bearer(apiKeyToken), "X-Profile-Id", "p-primary-locked"), TypeProfileVerificationRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores.profiles = tc.profiles
			for _, op := range []struct {
				method, path, body string
				status             int
			}{
				{http.MethodGet, "/connections", "", 200},
				{http.MethodPost, "/connections", `{"provider":"plex","server_name":"Example","default_profile_id":"p-owner"}`, 201},
				{http.MethodPut, connection, `{"server_name":"Renamed"}`, 200},
				{http.MethodDelete, connection, "", 204},
				{http.MethodPost, connection + "/webhook/rotate", "", 200},
				{http.MethodGet, connection + "/profile-mappings", "", 200},
				{http.MethodPut, connection + "/profile-mappings", `{"mappings":[{"external_user_id":"7","external_user_name":"x","silo_profile_id":"p-primary"}]}`, 200},
				{http.MethodGet, connection + "/events", "", 200},
			} {
				*f = fakeWebhookManagement{}
				rec := do(t, h, op.method, Prefix+"/webhook-sync"+op.path, op.body, tc.headers)
				if tc.want != (ProblemType{}) {
					requireProblem(t, rec, tc.want)
					if f.calls != 0 {
						t.Fatalf("%s %s: refused request reached the service", op.method, op.path)
					}
				} else if rec.Code != op.status || f.calls != 1 {
					t.Fatalf("%s %s: status=%d calls=%d body=%s", op.method, op.path, rec.Code, f.calls, rec.Body.String())
				}
			}
		})
	}
}
