package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestAViewerSeesOnlyWhatIsAboutTheirOwnSession: the viewer's playback says
// what the server does with the stream and why, and counts restarts and
// reconnects from when this session joined. What is shared by the channel's
// viewers and its history (lifetime segments and epochs, replans before the
// session, when a copy was found unsafe) is the administrator's only.
func TestAViewerSeesOnlyWhatIsAboutTheirOwnSession(t *testing.T) {
	joined := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	report := &livetv.PlaybackReport{RenditionID: "r1", IngestID: "i1", At: joined.Add(time.Minute),
		Decision: livetv.Decision{Source: livetv.StreamInfo{VideoCodec: "h264", Width: 1280, Height: 720},
			Plan:      livetv.RenditionPlan{VideoCodec: "h264", Width: 1280, Height: 720},
			Reasons:   []livetv.PlanReason{{Code: livetv.ReasonCopyUnsafe, Value: livetv.CopyUnsafeOpenGOP, Since: joined.Add(-time.Hour)}},
			Replanned: &livetv.Replan{From: livetv.PlayMethodCopy, Reason: livetv.ReasonCopyUnsafe, Value: livetv.CopyUnsafeOpenGOP, At: joined.Add(-time.Minute)}},
		Stats:  livetv.RenditionStats{Epochs: 2, Segments: 450, FirstSegment: time.Second, Speed: 1, OutputBitrate: 3_000_000},
		Health: livetv.IngestHealth{Epochs: 5, Redials: 4, OutageSeconds: 30, Replans: 1}}
	session := livetv.Session{ID: "s1", State: livetv.SessionReady, CreatedAt: joined, ExpiresAt: joined.Add(time.Hour), Playback: report,
		Watch: livetv.WatchLog{JoinEpochs: 3, JoinRedials: 3}}

	viewer := asMap(t, tvLiveSessionOf(session))["playback"].(map[string]any)
	if _, ok := viewer["replanned"]; ok {
		t.Error("the viewer's playback has a replan from before the session")
	}
	health := viewer["health"].(map[string]any)
	for _, key := range []string{"segments", "epochs", "redials", "replans"} {
		if _, ok := health[key]; ok {
			t.Errorf("the viewer's health has %s", key)
		}
	}
	if health["restarts"] != 2.0 || health["reconnects"] != 1.0 {
		t.Errorf("the viewer's counts since joining: %v", health)
	}
	reason := viewer["reasons"].([]any)[0].(map[string]any)
	if _, ok := reason["since"]; ok || reason["value"] != "open_gop" {
		t.Errorf("the viewer's reason %v", reason)
	}

	// A replan while the session watched is about it.
	report.Decision.Replanned.At = joined.Add(time.Minute)
	if _, ok := asMap(t, tvLiveSessionOf(session))["playback"].(map[string]any)["replanned"]; !ok {
		t.Error("a replan during the session is not shown to its viewer")
	}

	admin := asMap(t, tvLivePlaybackOf(report))
	// The channel's epochs across its renditions, not the current one's.
	if epochs := admin["health"].(map[string]any)["epochs"]; epochs != 5.0 {
		t.Errorf("the administrator's epochs %v, want the ingest's 5", epochs)
	}
	if admin["health"].(map[string]any)["segments"] != 450.0 ||
		admin["reasons"].([]any)[0].(map[string]any)["since"] == nil {
		t.Errorf("the administrator's playback lost something: %v", admin)
	}
}

// periodHistory records the period the live history was asked for.
type periodHistory struct {
	insights livetv.LiveInsightsQuery
	page     livetv.LiveHistoryQuery
	next     *livetv.LiveHistoryKey
}

func (h *periodHistory) LiveInsights(_ context.Context, q livetv.LiveInsightsQuery) (livetv.LiveInsights, error) {
	h.insights = q
	return livetv.LiveInsights{}, nil
}

func (h *periodHistory) LiveHistoryPage(_ context.Context, q livetv.LiveHistoryQuery) ([]livetv.LiveHistoryRow, *livetv.LiveHistoryKey, error) {
	h.page = q
	return nil, h.next, nil
}

// TestLiveInsightsReadTheInsightsWindow: the live history is read for the
// window every Insights tab reads, in the page's timezone: a custom range is
// whole local days, a day that loses an hour to daylight saving included.
func TestLiveInsightsReadTheInsightsWindow(t *testing.T) {
	history := &periodHistory{}
	deps := fixtureDeps()
	deps.AdminTVLiveHistory = history
	h := newTestHandler(t, deps)
	query := "?range=custom&from_date=2026-03-08&to_date=2026-03-08&tz=America/New_York&user_id=7"
	for _, path := range []string{"/live/insights", "/live/history"} {
		if rec := do(t, h, http.MethodGet, adminTV+path+query, "", actingRequestAdmin); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	from := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC) // midnight, standard time
	to := time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC)   // the next midnight, daylight time: 23 hours on
	if !history.insights.From.Equal(from) || !history.insights.To.Equal(to) || history.insights.UserID != 7 {
		t.Errorf("insights read for %+v, want %v to %v for account 7", history.insights, from, to)
	}
	if !history.page.From.Equal(from) || !history.page.To.Equal(to) {
		t.Errorf("history read for %+v", history.page)
	}
	for query, location := range map[string]string{
		"?user_id=007":                       "query.user_id",
		"?user_id=%2B7":                      "query.user_id",
		"?tz=Nope/Zone":                      "query.tz",
		"?range=custom&from_date=2026-03-08": "query.range",
	} {
		problem := requireProblem(t, do(t, h, http.MethodGet, adminTV+"/live/insights"+query, "", actingRequestAdmin), TypeValidationFailed)
		if len(problem.Errors) != 1 || problem.Errors[0].Location != location {
			t.Errorf("%s refused at %+v, want %s", query, problem.Errors, location)
		}
	}
}

// TestLiveHistoryCursorContinuesOnlyItsOwnList: a cursor hands the store the
// place the page before ended at, and is refused where it was not made for:
// another account, another window, or no cursor of the server's.
func TestLiveHistoryCursorContinuesOnlyItsOwnList(t *testing.T) {
	at := livetv.LiveHistoryKey{StartedAt: time.Date(2026, 12, 20, 18, 0, 0, 123456000, time.UTC), SessionID: "s-9"}
	history := &periodHistory{next: &at}
	deps := fixtureDeps()
	deps.AdminTVLiveHistory = history
	h := newTestHandler(t, deps)
	read := func(query string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodGet, adminTV+"/live/history"+query, "", actingRequestAdmin)
	}
	var first Collection[AdminTVLiveHistoryEntry]
	decodeBody(t, read("?user_id=7").Body, &first)
	if first.Page == nil || !first.Page.HasMore {
		t.Fatalf("a page with more after it reads %+v", first.Page)
	}
	cursor := "&cursor=" + first.Page.NextCursor
	if rec := read("?user_id=7" + cursor); rec.Code != http.StatusOK || history.page.After == nil || !history.page.After.StartedAt.Equal(at.StartedAt) || history.page.After.SessionID != at.SessionID {
		t.Fatalf("the next page = %d, read after %+v; want after %+v", rec.Code, history.page.After, at)
	}
	for _, query := range []string{"?user_id=8" + cursor, "?user_id=7&range=7d" + cursor, "?cursor=garbage"} {
		requireProblem(t, read(query), TypeInvalidCursor)
	}
}

// The reasons are answered by code and, where the stream did not tell or
// the audio may be HE-AAC, by that value too: "not stated" is a line of its
// own beside "more than two channels".
func TestLiveReasonCountsSayWhenTheStreamDidNotTell(t *testing.T) {
	got := liveReasonCounts(map[string]int{"audio_channels": 3, "audio_channels=unknown": 2, "audio_profile=may_be_he": 1})
	want := []AdminTVLiveCount{{Code: "audio_channels", Count: 3}, {Code: "audio_channels", Value: "unknown", Count: 2},
		{Code: "audio_profile", Value: "may_be_he", Count: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("counts %+v, want %+v", got, want)
	}
}

// A viewer on the stream list carries its channel's color and logo, so the
// administrator's card shows the channel as the viewer's lists do.
func TestAStreamListViewerCarriesItsChannelsLogo(t *testing.T) {
	got := adminTVLiveViewerOf(livetv.Session{ID: "s1", ChannelID: "c1", ChannelName: "News One", ChannelNumber: "101",
		ChannelColor: "teal", ChannelLogoURL: "/api/v2/artwork/signed"}, time.Now())
	if got.ChannelColor != "teal" || got.ChannelLogoURL != "/api/v2/artwork/signed" || got.ChannelName != "News One" {
		t.Errorf("viewer %+v", got)
	}
}

// A start refused after its player was told it was starting: the session
// reads as ended with a reason every client knows, and with the problem the
// start would have answered. Its Retry-After counts down from the refusal.
func TestALateRefusalReadsAsTheProblemItWas(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		refusal   livetv.Refusal
		retry     livetv.Retry
		endReason string
		want      map[string]any
	}{
		{livetv.RefusedUnavailable, livetv.Retry{}, "upstream_lost", map[string]any{"type": "dependency_unavailable", "retry_after_seconds": 5.0}},
		{livetv.RefusedDenied, livetv.Retry{At: now.Add(30 * time.Second)}, "upstream_lost", map[string]any{"type": "dependency_unavailable", "retry_after_seconds": 30.0}},
		{livetv.RefusedUnavailable, livetv.Retry{At: now.Add(-time.Minute)}, "upstream_lost", map[string]any{"type": "dependency_unavailable", "retry_after_seconds": 0.0}},
		{livetv.RefusedConversionOff, livetv.Retry{}, "unsupported_source", map[string]any{"type": "tv_stream_limit_reached", "code": "conversion_off"}},
		{livetv.RefusedConversions, livetv.Retry{}, "ingest_ended", map[string]any{"type": "tv_stream_limit_reached", "code": "conversion_limit"}},
		{livetv.RefusedPolicy, livetv.Retry{}, "access_changed", map[string]any{"type": "permission_denied"}},
		{livetv.RefusedUnsupported, livetv.Retry{}, "unsupported_source", map[string]any{"type": "tv_unsupported_source"}},
		{livetv.RefusedTooLarge, livetv.Retry{}, "unsupported_source", map[string]any{"type": "tv_unsupported_source"}},
		{livetv.RefusedTooSlow, livetv.Retry{At: now.Add(20 * time.Second), Rest: livetv.RestTooSlow}, "ingest_ended", map[string]any{"type": "tv_stream_limit_reached", "code": "conversion_too_slow", "retry_after_seconds": 20.0}},
		{livetv.RefusedStopped, livetv.Retry{}, "stopped_by_admin", map[string]any{"type": "tv_stream_stopped"}},
	} {
		got := asMap(t, tvLiveSessionOf(livetv.Session{ID: "s", State: livetv.SessionEnded, EndReason: livetv.EndRefused,
			Refusal: c.refusal, Retry: c.retry, EndedAt: now, ExpiresAt: now.Add(livetv.SessionExpiry)}))
		if !reflect.DeepEqual(got["refusal"], any(c.want)) || got["end_reason"] != c.endReason {
			t.Errorf("%s reads as %v with %v; want %s with %v", c.refusal, got["end_reason"], got["refusal"], c.endReason, c.want)
		}
	}
	if got := asMap(t, tvLiveSessionOf(livetv.Session{ID: "s", State: livetv.SessionEnded, EndReason: livetv.EndStopped, ExpiresAt: now})); got["refusal"] != nil {
		t.Errorf("an ordinary end carries a refusal: %v", got["refusal"])
	}
}

// A player that is told to start a fraction of a second further back than whole seconds say
// would begin after the only keyframe there is.
func TestALiveOffsetIsNeverLessThanThePlaylists(t *testing.T) {
	for offset, want := range map[time.Duration]any{0: nil, 6 * time.Second: 6.0, 6500 * time.Millisecond: 7.0} {
		if got := asMap(t, tvLiveSessionOf(livetv.Session{ID: "s", State: livetv.SessionReady, StartOffset: offset, ExpiresAt: time.Now()}))["live_offset_seconds"]; got != want {
			t.Errorf("%v is said to be %v, want %v", offset, got, want)
		}
	}
}

// Each viewer on the stream list has what they themselves are given, how soon the
// channel was ready and how far ahead a direct player got.
func TestAStreamListViewerHasTheirOwnPlayback(t *testing.T) {
	at := time.Now()
	report := &livetv.PlaybackReport{At: at, Lead: 7300 * time.Millisecond, Decision: livetv.Decision{
		Source: livetv.StreamInfo{VideoCodec: "hevc", AudioCodec: "aac"}, Plan: livetv.RenditionPlan{VideoCopy: true, AudioCopy: true, VideoCodec: "hevc", AudioCodec: "aac"}}}
	session := livetv.Session{ID: "s1", CreatedAt: at, Playback: report}
	if got := adminTVLiveViewerOf(session, at); got.Delivery != "" || got.StartupMS != nil {
		t.Errorf("before it is ready: %+v", got)
	}
	session.ReadyAt = at.Add(300 * time.Microsecond)
	if got := adminTVLiveViewerOf(session, at); got.StartupMS == nil || *got.StartupMS != 0 {
		t.Errorf("ready at once: %+v", got)
	}
	session.ReadyAt, session.Direct = at.Add(620*time.Millisecond), true
	got := adminTVLiveViewerOf(session, at)
	if got.Delivery != "direct" || got.StartupMS == nil || *got.StartupMS != 620 || got.StartBufferMS != 7300 || got.Playback == nil || got.Playback.Method != "copy" {
		t.Errorf("direct: %+v", got)
	}
	session.Direct, session.NotGivenHEVC = false, livetv.NotDeclared
	got = adminTVLiveViewerOf(session, at)
	if got.Delivery != "hls" || got.StartBufferMS != 0 || len(got.Playback.Reasons) != 1 || got.Playback.Reasons[0].Code != "hevc_not_given" {
		t.Errorf("packaged: %+v", got)
	}
}
