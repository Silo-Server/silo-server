package jellycompat

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	evt "github.com/Silo-Server/silo-server/internal/events"
)

func userStateEnvelope(t *testing.T, userID int, profileID string, payload userStateChangedPayload) evt.Envelope {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return evt.Envelope{
		Channel:   evt.ChannelUserState,
		Event:     userStateChangedEvent,
		Data:      data,
		UserID:    userID,
		ProfileID: profileID,
	}
}

func TestUserDataChangedForTranslatesOnlyTheSessionsOwnChanges(t *testing.T) {
	codec := NewResourceIDCodec()
	session := &Session{StreamAppUserID: 3, ProfileID: "profile-1", PseudoUserID: uuid.New()}
	played := true

	msg, ok := userDataChangedFor(userStateEnvelope(t, 3, "profile-1", userStateChangedPayload{
		ProfileID: "profile-1", ContentID: "movie-1", Change: userStateChangeWatched, Played: &played,
	}), session, codec)
	if !ok || msg.MessageType != wsUserDataChanged {
		t.Fatalf("message %+v ok=%v", msg, ok)
	}
	var data userDataChangedMessage
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		t.Fatal(err)
	}
	wantItem := codec.EncodeStringID(EncodedIDItem, "movie-1")
	if data.UserID != compatUserID(session.PseudoUserID) || len(data.UserDataList) != 1 ||
		data.UserDataList[0].ItemID != wantItem || data.UserDataList[0].Played == nil || !*data.UserDataList[0].Played {
		t.Fatalf("data %+v", data)
	}

	for name, env := range map[string]evt.Envelope{
		"other account":   userStateEnvelope(t, 4, "profile-1", userStateChangedPayload{ProfileID: "profile-1", ContentID: "movie-1", Change: userStateChangeWatched}),
		"other profile":   userStateEnvelope(t, 3, "profile-2", userStateChangedPayload{ProfileID: "profile-2", ContentID: "movie-1", Change: userStateChangeWatched}),
		"no content":      userStateEnvelope(t, 3, "profile-1", userStateChangedPayload{ProfileID: "profile-1", Change: "progress"}),
		"no account":      userStateEnvelope(t, 0, "profile-1", userStateChangedPayload{ProfileID: "profile-1", ContentID: "movie-1", Change: userStateChangeWatched}),
		"another channel": {Channel: evt.ChannelCatalog, UserID: 3, ProfileID: "profile-1"},
	} {
		if msg, ok := userDataChangedFor(env, session, codec); ok {
			t.Errorf("%s: forwarded %+v", name, msg)
		}
	}
}
