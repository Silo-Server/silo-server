package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type fakeRoomStage struct {
}

func (f *fakeRoomStage) StageWatchTogetherItem(_ context.Context, room string, user int, profile string, input watchtogether.SelectItemInput) (watchtogether.Snapshot, string, error) {
	panic("unused")
}
