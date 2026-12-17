package watchtogether

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// The same episode may be open in solo playback, in another room or in an
// interrupted countdown for this room. Only this preparation can be ready.
func TestCountdownAttachesOnlyItsPreparedSession(t *testing.T) {
	s, live, host, _, _ := countdownFixture(t, false)
	s.files = &stubFiles{file: &models.MediaFile{ID: 10, ContentID: "next"}}
	rev, transition := live.room.SelectionRevision, live.UpNext.TransitionID
	attach := func(id, roomID, transitionID string, revision int64) error {
		record := &playback.AttemptRecordV3{
			SessionID: id, UserID: 7, ProfileID: "host", EffectiveMediaFileID: 10,
			PartyPreparationRevision: revision,
		}
		if roomID != "" {
			record.NormalizedRequest.WatchPartyPreparation = &playback.WatchPartyPreparationV3{RoomID: roomID, TransitionID: transitionID}
		}
		s.SetPlaybackAttemptStore(attemptLookup{record: record})
		_, err := s.AttachSessionForConnection(t.Context(), host, 7, "host", id)
		return err
	}
	if err := attach("prepared", live.room.ID, transition, rev); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, room, transition string
		revision               int64
	}{
		{"ordinary", "", "", 0},
		{"different room", "other", transition, rev},
		{"previous selection", live.room.ID, transition, rev - 1},
		{"previous transition", live.room.ID, "stale", rev},
		{"already playing", live.room.ID, transition, 0},
	} {
		if err := attach(tc.name, tc.room, tc.transition, tc.revision); !errors.Is(err, ErrSessionMismatch) {
			t.Errorf("%s attachment returned %v", tc.name, err)
		}
	}
	if got := live.members[host.memberKey].sessionID; got != "prepared" {
		t.Fatalf("invalid replacement displaced prepared session: %s", got)
	}
	// A late player may attach after Play has been scheduled. A viewer who
	// joins afterwards starts an ordinary attempt for this selection.
	live.ReleasedTransition = transition
	live.clearAdvance()
	if err := attach("late", live.room.ID, transition, rev); err != nil {
		t.Fatal(err)
	}
	if err := attach("late join", "", "", 0); err != nil {
		t.Fatal(err)
	}
}
