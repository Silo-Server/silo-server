package requests

import (
	"errors"
	"testing"
)

func TestRequestChoicesDatabase(t *testing.T) {
	repo, _ := lifecycleTestRepository(t)
	ctx := t.Context()
	in, err := repo.CreateIntegration(ctx, Integration{ID: "router", Name: "Router", CapabilityID: "arr", Enabled: true, InstallationID: new(7), ProfilePolicies: map[string]ProfilePolicy{"movie:standard": {Allowed: []string{"7"}, Default: "7", Source: "west"}}, RequestOptions: map[string]string{"folder": "approver"}})
	if err != nil || in.RequestOptions["folder"] != "approver" || in.ProfilePolicies["movie:standard"].Default != "7" {
		t.Fatalf("saved policy: %v %v", in, err)
	}
	in.ProfilePolicies = nil
	in.RequestOptions = nil
	in, err = repo.UpdateIntegration(ctx, *in)
	if err != nil || in.RequestOptions["folder"] != "approver" || in.ProfilePolicies["movie:standard"].Default != "7" {
		t.Fatalf("old editor reset policy: %v %v", in, err)
	}
	in.ProfilePolicies = map[string]ProfilePolicy{}
	in.RequestOptions = map[string]string{}
	in, err = repo.UpdateIntegration(ctx, *in)
	if err != nil || len(in.RequestOptions) > 0 || len(in.ProfilePolicies) > 0 {
		t.Fatalf("relock: %v %v", in, err)
	}
	picks := RequesterChoices{Version: 1, Choices: []RequesterChoice{{Key: "profile", Value: "7", ValueLabel: "Normal", ActorID: 1}}}
	req, err := repo.CreateRequest(ctx, CreateRequestRecord{ID: "pending", Input: CreateRequestInput{MediaType: MediaTypeMovie, TMDBID: 100, Title: "Movie"}, Status: StatusPending, Outcome: OutcomeActive, Requester: Viewer{UserID: 1, ProfileID: "profile"}, RequesterChoices: picks})
	if err != nil || len(req.RequesterChoices.Choices) != 1 {
		t.Fatalf("create choices: %v %v", req, err)
	}
	picks.Choices = append(picks.Choices, RequesterChoice{Key: "folder", Value: "/private", ValueLabel: "Folder 1", ActorID: 2, ByAdmin: true})
	actor := Viewer{UserID: 2, IsAdmin: true}
	if _, err = repo.SavePending(ctx, *req, StatusApproved, actor, picks, false); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.SavePending(ctx, *req, StatusApproved, actor, RequesterChoices{}, false); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("second approval: %v", err)
	}
	got, err := repo.GetRequest(ctx, req.ID)
	if err != nil || len(got.RequesterChoices.Choices) != 2 || got.RequesterChoices.Choices[1].ActorID != 2 {
		t.Fatalf("approval choices: %v %v", got, err)
	}

	// Current routing now requires both copies. Keep the approved selection
	// independent of an existing 4K request from a different account.
	automatic := newSelectionRecord("original", "", 1, 200)
	automatic.RequesterChoices.AutomaticVersion = legacyStandardSlot
	first, err := repo.CreateRequest(ctx, automatic)
	if err != nil {
		t.Fatal(err)
	}
	second, err := repo.CreateRequest(ctx, newSelectionRecord("upgrade", versionUHD, 2, 200))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.SavePending(ctx, *first, StatusApproved, actor, RequesterChoices{}, false); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("approved overlapping copies: %v", err)
	}
	if _, err := repo.SavePending(ctx, *second, StatusApproved, actor, RequesterChoices{}, false); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("changed explicit version: %v", err)
	}
	if _, err := repo.SetOutcome(ctx, second.ID, guardPending, OutcomeCancelled, actor, ""); err != nil {
		t.Fatal(err)
	}
	approved, err := repo.SavePending(ctx, *first, StatusApproved, actor, RequesterChoices{}, false)
	if err != nil || approved.RequesterChoices.AutomaticVersion != "" || approved.Status != StatusApproved {
		t.Fatalf("approval did not release obsolete reservation: %+v %v", approved, err)
	}
}
