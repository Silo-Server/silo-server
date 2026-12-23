package playback

import (
	"testing"
)

func TestSubtitleTranslationBindingRejectsForeignViewer(t *testing.T) {
	sessions := NewSessionManager(0, 0)
	session, err := sessions.StartSession(7, "viewer", 42, PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	notifier := NewSubtitleReadyNotifier(sessions, NewRealtimeHub(), nil)
	for _, input := range []struct {
		account          int
		profile, session string
		file             int
	}{
		{8, "viewer", session.ID, 42}, {7, "other", session.ID, 42}, {7, "", session.ID, 42}, {7, "viewer", "missing", 42}, {7, "viewer", session.ID, 99},
	} {
		if _, err := notifier.BindTranslation(input.account, input.profile, input.session, input.file); err == nil {
			t.Fatal("foreign or missing session bound", input)
		}
	}
}
