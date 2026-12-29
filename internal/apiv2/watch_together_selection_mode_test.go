package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type fakeRoomSelectionMode struct {
}

func (f *fakeRoomSelectionMode) UpdateWatchTogetherSelectionMode(_ context.Context, room string, user int, profile string, mode watchtogether.RoomSelectionMode) (watchtogether.Snapshot, string, error) {
	panic("unused")
}
