package playback

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback/playbacktest"
)

func streamWasCut(cut <-chan struct{}) bool {
	select {
	case <-cut:
		return true
	default:
		return false
	}
}

// A cut reaches every response registered under the id, by either of its two
// ids, and nothing else. A response that registers just after the cut is
// ended too: its request passed the entry check before the revocation landed.
func TestOpenStreamsCutEndsTheResponsesOfAnID(t *testing.T) {
	clock := &streamDenyTestClock{now: time.Unix(1_700_000_000, 0)}
	streams := newOpenStreams(clock.Now)

	bySession, releaseBySession := streams.Watch(OpenStream{SessionID: "session-1"})
	byTransport, releaseByTransport := streams.Watch(OpenStream{SessionID: "session-2", TransportID: "transport-2"})
	other, releaseOther := streams.Watch(OpenStream{SessionID: "session-3"})
	defer releaseBySession()
	defer releaseByTransport()
	defer releaseOther()

	if ended := streams.Cut("session-1") + streams.Cut("transport-2"); ended != 2 {
		t.Fatalf("cut ended %d responses, want 2", ended)
	}
	if !streamWasCut(bySession) || !streamWasCut(byTransport) {
		t.Fatal("a cut left a response of its id open")
	}
	if streamWasCut(other) {
		t.Fatal("a cut ended a response of another session")
	}
	if ids := streams.IDs(); !slices.Equal(ids, []string{"session-3"}) {
		t.Fatalf("ids with an open response = %v, want only session-3", ids)
	}

	late, releaseLate := streams.Watch(OpenStream{SessionID: "session-1"})
	defer releaseLate()
	if !streamWasCut(late) {
		t.Fatal("a response registered just after its session was cut stayed open")
	}
	clock.Advance(openStreamCutMemory)
	later, releaseLater := streams.Watch(OpenStream{SessionID: "session-1"})
	if streamWasCut(later) {
		t.Fatal("a cut was remembered past its window")
	}
	releaseLater()
	releaseOther()
	if ids := streams.IDs(); len(ids) != 0 {
		t.Fatalf("released responses left ids behind: %v", ids)
	}
}

// A revocation notice names an account, not its sessions. Only the responses
// of login sessions that are gone end: a session that stays signed in, one
// that could not be checked, and another account's keep theirs.
func TestOpenStreamsCutEndedLoginsKeepsSessionsStillSignedIn(t *testing.T) {
	streams := NewOpenStreams()
	watch := func(userID int, login string) <-chan struct{} {
		cut, release := streams.Watch(OpenStream{SessionID: "play-" + login, UserID: userID, LoginSessionID: login})
		t.Cleanup(release)
		return cut
	}
	revoked, kept, unchecked, otherAccount := watch(7, "revoked"), watch(7, "kept"), watch(7, "unchecked"), watch(8, "revoked")
	tokenOnly, release := streams.Watch(OpenStream{SessionID: "play-token"})
	defer release()

	ended := streams.CutEndedLogins(t.Context(), 7, func(_ context.Context, login string, userID int) (bool, error) {
		if userID != 7 {
			t.Errorf("checked account %d, want only 7", userID)
		}
		switch login {
		case "kept":
			return true, nil
		case "unchecked":
			return false, errors.New("database unavailable")
		}
		return false, nil
	})
	if ended != 1 || !streamWasCut(revoked) {
		t.Fatalf("ended %d responses (revoked session cut: %v), want the revoked session's one", ended, streamWasCut(revoked))
	}
	for name, cut := range map[string]<-chan struct{}{"kept": kept, "unchecked": unchecked, "other account": otherAccount, "token": tokenOnly} {
		if streamWasCut(cut) {
			t.Errorf("the %s response was ended", name)
		}
	}
}

// A direct-play response can be one request for the rest of the file, so a
// revocation has to break the write itself. The client here stops reading,
// which leaves the server blocked in the write, as a paused player does.
func TestServeDirectPlayAbortEndsAnOpenResponse(t *testing.T) {
	const size = 256 << 20
	path := playbacktest.SparseMedia(t, "movie.mkv", size)
	abort := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = ServeDirectPlayWithOptions(w, r, path, DirectPlayOptions{Abort: abort})
	}))
	// After the response's own cleanup: Close waits for the handler, and a
	// handler whose client stopped reading waits for its client.
	t.Cleanup(server.Close)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	brokenShort := playbacktest.OpenStalled(t, server.Client(), req, size)
	close(abort)
	if !brokenShort() {
		t.Fatal("the response ran to its declared length after its abort")
	}
}
