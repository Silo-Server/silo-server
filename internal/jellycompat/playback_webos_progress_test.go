package jellycompat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// webOS direct play reports item/source IDs but an empty PlaySessionId.
// Dropping these reports freezes both the resume point and session liveness.
func TestWebOSProgressPersistsResumeWithoutPlaySessionID(t *testing.T) {
	h, mgr, item, source := newReportLivenessHandler("upstream-1", true)
	store := newJellycompatUserStore(t)
	h.storeProvider = compatTestUserStoreProvider{store: store}
	for _, sample := range []struct {
		ticks  int64
		paused bool
		want   float64
	}{
		{15377280000, false, 1537.728},
		{15523810000, true, 1552.381},
		{14000000000, true, 1400}, // A deliberate backward seek must also persist.
	} {
		body := fmt.Sprintf(`{"PlaySessionId":"","ItemId":%q,"MediaSourceId":%q,"PositionTicks":%d,"IsPaused":%t}`, item, source, sample.ticks, sample.paused)
		rec := postProgressReport(h, body)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
		}
		progress, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
		if err != nil || progress == nil || progress.PositionSeconds != sample.want {
			t.Fatalf("saved progress=%+v err=%v, want %v", progress, err, sample.want)
		}
		if len(mgr.progressUpdates) == 0 || mgr.progressUpdates[len(mgr.progressUpdates)-1].position != sample.want {
			t.Fatalf("native progress=%+v, want %v", mgr.progressUpdates, sample.want)
		}
	}
}

func TestWebOSProgressRejectsUnidentifiablePlayback(t *testing.T) {
	for _, kind := range []string{"foreign token", "mixed source", "missing route", "ambiguous active sessions"} {
		t.Run(kind, func(t *testing.T) {
			h, mgr, item, source := newReportLivenessHandler("upstream-1", true)
			auth := &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}
			switch kind {
			case "foreign token":
				auth.Token = "other-token"
			case "mixed source":
				source = "other-source"
			case "missing route":
				item = ""
				source = ""
			case "ambiguous active sessions":
				sibling, _ := h.playbackStore.Get("play-1")
				sibling.ID = "play-2"
				sibling.UpstreamSessionID = "upstream-2"
				h.playbackStore.Put(*sibling)
				mgr.sessions["upstream-2"] = &playback.Session{ID: "upstream-2"}
			}
			rec := httptest.NewRecorder()
			h.HandleSessionPlayingProgress(rec, viewerRequest("POST", "/Sessions/Playing/Progress", fmt.Sprintf(`{"PlaySessionId":"","ItemId":%q,"MediaSourceId":%q,"PositionTicks":15523810000}`, item, source), "", "", auth))
			if len(mgr.progressUpdates) != 0 {
				t.Fatalf("unsafe progress write: %+v", mgr.progressUpdates)
			}
		})
	}
}

// Issue #1454: an ID-less stop can't end the play and may be a stale stop
// from an earlier play of the same item, so it keeps the session's pause
// state (and with it the paused idle grace) and only marks it stopped, which
// hides it from the live admin view until its next progress report.
func TestWebOSUnidentifiedStopMarksSessionWithoutUnpausing(t *testing.T) {
	h, mgr, item, source := newReportLivenessHandler("upstream-1", true)
	store := newJellycompatUserStore(t)
	h.storeProvider = compatTestUserStoreProvider{store: store}
	auth := &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}
	postProgressReport(h, fmt.Sprintf(`{"PlaySessionId":"","ItemId":%q,"MediaSourceId":%q,"PositionTicks":14000000000,"IsPaused":true}`, item, source))

	rec := httptest.NewRecorder()
	h.HandleSessionPlayingStopped(rec, viewerRequest("POST", "/Sessions/Playing/Stopped", fmt.Sprintf(`{"PlaySessionId":"","ItemId":%q,"MediaSourceId":%q,"PositionTicks":15523810000,"IsPaused":true,"AudioStreamIndex":1}`, item, source), "", "", auth))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
	}
	native := mgr.sessions["upstream-1"]
	if !native.IsPaused {
		t.Fatal("unidentified stop unpaused the session; a stale stop would shorten a paused play's grace")
	}
	if !native.StopReported {
		t.Fatal("unidentified stop was not marked; the admin view keeps showing the stopped play")
	}
	if len(mgr.stopCalls) != 0 {
		t.Fatalf("unidentified stop tore down playback: %v", mgr.stopCalls)
	}
	progress, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
	if err != nil || progress == nil || progress.PositionSeconds != 1552.381 {
		t.Fatalf("stop progress=%+v err=%v, want 1552.381", progress, err)
	}
	current, _ := h.playbackStore.Get("play-1")
	if len(mgr.audioTrackCalls) != 0 || *current.MediaSources[0].SelectedAudioStreamIndex != 2 {
		t.Fatalf("unidentified stop changed audio: calls=%v source=%+v", mgr.audioTrackCalls, current.MediaSources[0])
	}

	// A play that is still running reports again, which clears the mark.
	postProgressReport(h, fmt.Sprintf(`{"PlaySessionId":"","ItemId":%q,"MediaSourceId":%q,"PositionTicks":15623810000,"IsPaused":true}`, item, source))
	if native.StopReported {
		t.Fatal("a later progress report must clear the stop mark")
	}
}
