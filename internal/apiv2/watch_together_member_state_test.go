package apiv2

import (
	"context"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type fakeMemberState struct {
}

func (f *fakeMemberState) CheckSuggestionRoomProof(room string, user int, profile, token string) error {
	panic("unused")
}

func (f *fakeMemberState) RoomMemberState(_ context.Context, room string, user int, profile string, ids []string, filter catalogpkg.AccessFilter) ([]watchtogether.MemberSummary, []watchtogether.ItemMemberState, error) {
	panic("unused")
}
