package apiv2

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type fakeSuggestionCreate struct{ err error }

func (fakeSuggestionCreate) CheckSuggestionRoomProof(string, int, string, string) error { return nil }
func (f fakeSuggestionCreate) CreateRoomSuggestion(_ context.Context, _, id string, _ int, _ string, _ watchtogether.CreateSuggestionInput) (string, error) {
	return id, f.err
}

// A title the room already lists is a documented 409 that says why, not a
// server error.
func TestWatchTogetherSuggestionCreateAlreadyInRoom(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.WatchTogetherSuggestionCreate = fakeSuggestionCreate{err: watchtogether.ErrSuggestionAlreadyInRoom}
	rec := do(t, NewHandler(deps), http.MethodPost, Prefix+"/watch-together/rooms/room/suggestions",
		`{"suggestion_id":"0b9f8a4e-6f43-4d55-9d0c-4f3c1d2b7a10","content_id":"movie","content_type":"movie","title":"Title"}`, profileOwner())
	requireProblem(t, rec, TypeConflict)
	if !strings.Contains(rec.Body.String(), "already suggested") {
		t.Fatalf("detail: %s", rec.Body.String())
	}
}
