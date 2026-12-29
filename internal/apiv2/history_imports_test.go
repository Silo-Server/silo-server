package apiv2

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/historyimport"
)

// fakeHistoryImports answers the history-imports seams from memory.
type fakeHistoryImports struct {
	sources    []historyimport.Source
	runs       []historyimport.Run // newest first, every account
	lastCreate *historyimport.CreateRunInput
}

func (f *fakeHistoryImports) ListImportSources(context.Context) ([]historyimport.Source, error) {
	panic("unused")
}

func (f *fakeHistoryImports) ListImportRunsPage(_ context.Context, userID int, after *historyimport.RunKey, limit int) ([]historyimport.Run, bool, error) {
	var page []historyimport.Run
	for _, r := range f.runs {
		if r.UserID != userID {
			continue
		}
		page = append(page, r)
	}
	return page, false, nil
}

func (f *fakeHistoryImports) CreateImportRun(_ context.Context, userID int, input historyimport.CreateRunInput) (*historyimport.Run, error) {
	f.lastCreate = &input
	return &historyimport.Run{ID: "run-new", UserID: userID, ProfileID: input.ProfileID, SourceType: input.Source, ConnectionMode: "plex_oauth", Status: "queued", CreatedAt: fixedTime()}, nil
}

func (f *fakeHistoryImports) GetImportRun(_ context.Context, userID int, runID string) (*historyimport.Run, error) {
	for i := range f.runs {
		if f.runs[i].ID == runID && f.runs[i].UserID == userID {
			return &f.runs[i], nil
		}
	}
	return nil, &handlers.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "run not found"}
}

func (f *fakeHistoryImports) CreatePlexPin(context.Context, int) (*historyimport.PlexPinResponse, error) {
	panic("unused")
}

func (f *fakeHistoryImports) CheckPlexPin(_ context.Context, _ int, sessionID string) (*historyimport.PlexCheckResponse, error) {
	panic("unused")
}

func (f *fakeHistoryImports) LoginEmbyConnect(_ context.Context, _ int, input historyimport.LoginConnectInput) (*historyimport.ConnectSessionLoginResult, error) {
	panic("unused")
}

func fixtureHistoryImports() *fakeHistoryImports {
	started := fixedTime().Add(time.Second)
	mapping := 3
	return &fakeHistoryImports{
		sources: []historyimport.Source{{ID: 1, Name: "Family Plex", SourceType: "plex", Enabled: true, HasAdminToken: true, CreatedAt: fixedTime(), UpdatedAt: fixedTime()}},
		runs: []historyimport.Run{
			{ID: "run-3", UserID: 1, ProfileID: "p-owner", SourceType: "plex", ConnectionMode: "plex_oauth", Status: "running", CreatedAt: fixedTime().Add(2 * time.Hour), StartedAt: &started},
			{ID: "run-2", UserID: 1, ProfileID: "p-owner", SourceType: "emby", ConnectionMode: "connect", Status: "completed", MappingID: &mapping, Fetched: 4, Matched: 3, Unmatched: 1,
				Warnings: []string{"one title skipped"}, UnmatchedSamples: []historyimport.UnmatchedSample{{Kind: "movie", Title: "Example", Year: 2021, Reason: "no catalog match"}},
				CreatedAt: fixedTime().Add(time.Hour), StartedAt: &started, CompletedAt: &started},
			{ID: "run-1", UserID: 1, ProfileID: "p-owner", SourceType: "jellyfin", ConnectionMode: "custom", Status: "failed", ErrorMessage: "boom", CreatedAt: fixedTime()},
			{ID: "run-other", UserID: 2, ProfileID: "p-primary", SourceType: "plex", ConnectionMode: "predefined", Status: "queued", CreatedAt: fixedTime()},
		},
	}
}

func historyImportDeps(fake *fakeHistoryImports) Dependencies {
	deps := pilotDeps(nil, nil)
	deps.CursorSecret = []byte("history-import-cursor-key")
	deps.HistoryImports = fake
	return deps
}

// profileScopedFakeHistoryImports records the acting profile the v2 routes
// pass to the profile-aware seam and applies the #1336 rule: p-owner may act
// for every profile, any other profile only for itself.
type profileScopedFakeHistoryImports struct {
	*fakeHistoryImports
	actors []handlers.HistoryImportActor
}

func (f *profileScopedFakeHistoryImports) mayActForAll(actor handlers.HistoryImportActor) bool {
	return actor.ProfileID == "p-owner"
}

func (f *profileScopedFakeHistoryImports) ListImportRunsPageAs(ctx context.Context, actor handlers.HistoryImportActor, after *historyimport.RunKey, limit int) ([]historyimport.Run, bool, error) {
	f.actors = append(f.actors, actor)
	runs, more, err := f.ListImportRunsPage(ctx, actor.UserID, after, limit)
	if err != nil || f.mayActForAll(actor) {
		return runs, more, err
	}
	var own []historyimport.Run
	return own, more, nil
}

func (f *profileScopedFakeHistoryImports) CreateImportRunAs(ctx context.Context, actor handlers.HistoryImportActor, input historyimport.CreateRunInput) (*historyimport.Run, error) {
	f.actors = append(f.actors, actor)
	return f.CreateImportRun(ctx, actor.UserID, input)
}

func (f *profileScopedFakeHistoryImports) GetImportRunAs(ctx context.Context, actor handlers.HistoryImportActor, runID string) (*historyimport.Run, error) {
	f.actors = append(f.actors, actor)
	run, err := f.GetImportRun(ctx, actor.UserID, runID)
	if err != nil {
		return nil, err
	}
	return run, nil
}

func profileScopedHistoryImportDeps(fake *profileScopedFakeHistoryImports) Dependencies {
	deps := historyImportDeps(fake.fakeHistoryImports)
	deps.HistoryImports = fake
	return deps
}

func TestHistoryImportRoutesActForTheRequestProfile(t *testing.T) {
	fake := &profileScopedFakeHistoryImports{fakeHistoryImports: fixtureHistoryImports()}
	h := newTestHandler(t, profileScopedHistoryImportDeps(fake))
	asOwner := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	body := `{"profile_id":"p-owner","source":"plex","plex_session_id":"plex-sess","plex_server_id":"abc123","source_id":"1"}`
	if rec := do(t, h, http.MethodPost, "/api/v2/history-imports/runs", body, asOwner); rec.Code != http.StatusAccepted {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(fake.actors) != 1 || fake.actors[0].UserID != 1 || fake.actors[0].ProfileID != "p-owner" || fake.actors[0].VerifyProfile == nil {
		t.Fatalf("actors = %+v, want the account and the request's profile", fake.actors)
	}

	if rec := do(t, h, http.MethodGet, "/api/v2/history-imports/runs", "", asOwner); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodGet, "/api/v2/history-imports/runs/run-2", "", asOwner); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(fake.actors) != 3 {
		t.Fatalf("list and get did not go through the profile-aware seam: %+v", fake.actors)
	}
}
