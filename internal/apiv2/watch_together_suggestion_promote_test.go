package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type fakePromotion struct {
}

func (f *fakePromotion) CheckSuggestionRoomProof(room string, user int, profile, proof string) error {
	panic("unused")
}
func (f *fakePromotion) PromoteRoomSuggestion(_ context.Context, room, id string, user int, profile string) (watchtogether.Snapshot, string, error) {
	panic("unused")
}
