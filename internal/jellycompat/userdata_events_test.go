package jellycompat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
		"other account": userStateEnvelope(t, 4, "profile-1", userStateChangedPayload{ProfileID: "profile-1", ContentID: "movie-1", Change: userStateChangeWatched}),
		"other profile": userStateEnvelope(t, 3, "profile-2", userStateChangedPayload{ProfileID: "profile-2", ContentID: "movie-1", Change: userStateChangeWatched}),
		"no content":    userStateEnvelope(t, 3, "profile-1", userStateChangedPayload{ProfileID: "profile-1", Change: "progress"}),
		"no account":    userStateEnvelope(t, 0, "profile-1", userStateChangedPayload{ProfileID: "profile-1", ContentID: "movie-1", Change: userStateChangeWatched}),
	} {
		if msg, ok := userDataChangedFor(env, session, codec); ok {
			t.Errorf("%s: forwarded %+v", name, msg)
		}
	}
}

// Home skips a reload when the viewer's marker still matches, so a change made
// through a Jellyfin client has to replace it. A running play's position report
// must not, or every open Home would reload every few seconds.
func TestCompatChangesReplaceTheHomeMarker(t *testing.T) {
	hub := evt.NewHub("node", nil)
	session := &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}
	users := &directUserDataService{storeProvider: compatTestUserStoreProvider{store: newJellycompatUserStore(t)}, events: hub}
	play, _, item, source := newReportLivenessHandler("upstream-1", true)
	play.events = hub
	report := `{"PlaySessionId":"play-1","ItemId":"` + item + `","MediaSourceId":"` + source + `","PositionTicks":600000000}`
	for _, tc := range []struct {
		name    string
		change  func() error
		changes bool
	}{
		{"position report", func() error { postProgressReport(play, report); return nil }, false},
		{"favorite", func() error { return users.AddFavorite(t.Context(), session, "movie-1") }, true},
		{"favorite removed", func() error { return users.RemoveFavorite(t.Context(), session, "movie-1") }, true},
		{"stop", func() error {
			r := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(report))
			play.HandleSessionPlayingStopped(httptest.NewRecorder(), r.WithContext(context.WithValue(r.Context(), compatSessionKey, session)))
			return nil
		}, true},
	} {
		before, sibling := hub.UserStateMarker(1, "profile-1"), hub.UserStateMarker(1, "profile-2")
		if err := tc.change(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if changed := hub.UserStateMarker(1, "profile-1") != before; changed != tc.changes {
			t.Errorf("%s: marker changed = %v, want %v", tc.name, changed, tc.changes)
		}
		if hub.UserStateMarker(1, "profile-2") != sibling {
			t.Errorf("%s: another profile's marker changed", tc.name)
		}
	}
}
