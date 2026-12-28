package apiv2

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// tuneTV tunes ch-000 of viewer at now and returns the answer and its raw
// body.
func tuneTV(t *testing.T, viewer *fakeTVViewer, now time.Time) (TVTune, string) {
	t.Helper()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, viewer
	deps.Now = func() time.Time { return now }
	rec := do(t, newTestHandler(t, deps), http.MethodPost, Prefix+"/tv/channels/ch-000/tune", "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("tune: status %d: %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	var answer TVTune
	decodeBody(t, rec.Body, &answer)
	return answer, raw
}

// TestTVTuneAnswersTheSlotOnAir pins what a client needs to join a channel
// partway through: the file, how far into it the channel is at the instant
// the server answered for, and when the slot ends. The position and
// server_time are of one instant, the one the projection was asked about.
func TestTVTuneAnswersTheSlotOnAir(t *testing.T) {
	now := time.Date(2026, 1, 2, 18, 13, 32, int(400*time.Millisecond), time.UTC)
	file := 4217
	slot := tv.Program{ID: "prog-1", ChannelID: "ch-000", StartAt: now.Add(-812400 * time.Millisecond), EndAt: now.Add(30 * time.Minute),
		Title: "The Long Voyage", Origin: tv.ProgramOriginScheduled, FileID: &file}
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1),
		programs: map[string]tv.VisibleProgram{slot.ID: {Program: slot, MediaItemID: "movie:the-long-voyage"}},
		cells: func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			return []tv.GuideCell{{StartAt: from, EndAt: to, Program: &slot}}
		}}
	// What the catalog shows the profile of the slot's item: the tune takes
	// the program's year from it.
	viewer.summaries = map[string]tv.ProgramSummary{"movie:the-long-voyage": {MediaItemID: "movie:the-long-voyage", Type: "movie", Year: 1957}}
	got, _ := tuneTV(t, viewer, now)
	if got.Program == nil || got.Program.Year != 1957 {
		t.Errorf("tune's program = %+v; want the item's year, 1957", got.Program)
	}
	if len(viewer.summaryCalls) != 1 || len(viewer.summaryCalls[0].ItemIDs) != 1 || viewer.summaryCalls[0].ItemIDs[0] != "movie:the-long-voyage" {
		t.Errorf("the catalog was asked for %+v; want the one item on air", viewer.summaryCalls)
	}
	// An item the catalog shows the profile nothing of gives no year, and
	// the tune answers all the same.
	viewer.summaries = nil
	if bare, raw := tuneTV(t, viewer, now); bare.Status != tvTuneOnAir || bare.Program.Year != 0 || strings.Contains(raw, `"year"`) {
		t.Errorf("a tune of an item with no summary = %s; want it on air with no year", raw)
	}
	// The item is the one the program read answers for the slot on air.
	var program TVProgram
	decodeBody(t, do(t, tvTestHandler(t, viewer), http.MethodGet, Prefix+"/tv/programs/prog-1", "", tvTestViewer).Body, &program)
	if got.MediaItemID == nil || program.MediaItemID == nil || *got.MediaItemID != *program.MediaItemID || *got.MediaItemID != "movie:the-long-voyage" {
		t.Errorf("tune names item %v, the program read %v; want both the slot's movie", got.MediaItemID, program.MediaItemID)
	}
	if !viewer.tunedAt.Equal(now) || !got.ServerTime.Equal(now) {
		t.Errorf("the projection was asked about %s and server_time is %s; want both %s", viewer.tunedAt, got.ServerTime, now)
	}
	if got.Status != tvTuneOnAir || got.Mode != "scheduled" || got.LineupRevision != "r1" || got.FileID == nil || *got.FileID != "4217" ||
		got.StartPositionSeconds == nil || *got.StartPositionSeconds != 812.4 ||
		got.SlotEndAt == nil || !got.SlotEndAt.Equal(slot.EndAt) || got.Program == nil || got.Program.ID != "prog-1" ||
		got.Reason != "" || got.RetryAfterSeconds != nil {
		t.Errorf("tune = %+v; want file 4217 at 812.4 s until %s", got, slot.EndAt)
	}
}

// TestTVTuneNamesNoFileItCannotPlay pins the answers that carry no file.
// Time with nothing the profile may play, which is how the projection hands
// over a denied slot, a gap and a slot whose file is gone, is unavailable
// with a wait that ends where that time does and is never more than five
// minutes. A slot that is not a scheduled channel's is unavailable too, even
// when its row points at a library file: the route offers a file only for a
// slot whose file the projection checked.
func TestTVTuneNamesNoFileItCannotPlay(t *testing.T) {
	now := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	file := 4217
	broadcast := tv.Program{ID: "prog-live", ChannelID: "ch-000", StartAt: now.Add(-time.Minute), EndAt: now.Add(90 * time.Second),
		Title: "Evening News", Origin: tv.ProgramOriginXMLTV, FileID: &file}
	for name, c := range map[string]struct {
		cell       func(from time.Time) tv.GuideCell
		wantReason string
		wantRetry  int
	}{
		"nothing to play for forty seconds": {func(from time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: from.Add(40*time.Second + 200*time.Millisecond), Unavailable: tv.UnavailableNoProgram}
		}, "no_program", 41},
		"nothing to play for an hour": {func(from time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: from.Add(time.Hour), Unavailable: tv.UnavailableNoProgram}
		}, "no_program", 300},
		"nothing to play, ending now": {func(from time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: from, Unavailable: tv.UnavailableNoProgram}
		}, "no_program", 1},
		"a broadcast slot with a file on its row": {func(from time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: broadcast.EndAt, Program: &broadcast}
		}, "no_program", 90},
	} {
		t.Run(name, func(t *testing.T) {
			viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(1),
				cells: func(_ tv.VisibleChannel, from, _ time.Time) []tv.GuideCell { return []tv.GuideCell{c.cell(from)} }}
			// A service that named an item for a slot it does not offer
			// would still not see it answered.
			viewer.programs = map[string]tv.VisibleProgram{broadcast.ID: {Program: broadcast, MediaItemID: "movie:evening-news"}}
			got, raw := tuneTV(t, viewer, now)
			if got.Status != tvTuneUnavailable || got.Reason != c.wantReason || got.RetryAfterSeconds == nil || *got.RetryAfterSeconds != c.wantRetry {
				t.Errorf("tune = %s; want unavailable, %s, retry after %d", raw, c.wantReason, c.wantRetry)
			}
			var members map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &members); err != nil {
				t.Fatal(err)
			}
			for _, member := range []string{"file_id", "media_item_id", "start_position_seconds", "slot_end_at", "program"} {
				if _, ok := members[member]; ok {
					t.Errorf("an unavailable tune carries %s: %s", member, raw)
				}
			}
			if strings.Contains(raw, "4217") || strings.Contains(raw, "Evening News") || strings.Contains(raw, "evening-news") {
				t.Errorf("an unavailable tune names the file or the title: %s", raw)
			}
		})
	}
}

// TestTVTuneOfALiveChannelAsksForASession pins what tune answers for a live
// channel: session_required, the program on air when the guide has one, and
// nothing a scheduled channel's answer carries; and that On Now shows the
// same program as what is on.
func TestTVTuneOfALiveChannelAsksForASession(t *testing.T) {
	now := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	news := tv.Program{ID: "prog-live", ChannelID: "ch-000", StartAt: now.Add(-time.Minute), EndAt: now.Add(29 * time.Minute),
		Title: "Evening News", Origin: tv.ProgramOriginXMLTV}
	channels := numberedTVChannels(1)
	channels[0].SourceID = "source-antenna"
	for name, cell := range map[string]func(from, to time.Time) tv.GuideCell{
		"with a program": func(from, _ time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: news.EndAt, Program: &news}
		},
		"with no guide data": func(from, to time.Time) tv.GuideCell {
			return tv.GuideCell{StartAt: from, EndAt: to, Unavailable: tv.UnavailableNoProgram}
		},
	} {
		viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", summaries: map[string]tv.ProgramSummary{},
			cells: func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell { return []tv.GuideCell{cell(from, to)} }}
		got, raw := tuneTV(t, viewer, now)
		if got.Status != tvTuneSessionRequired || got.Mode != "live" || got.FileID != nil || got.Reason != "" || got.RetryAfterSeconds != nil ||
			got.StartPositionSeconds != nil || (got.Program != nil) != (name == "with a program") {
			t.Errorf("%s: tune = %s; want session_required and no file", name, raw)
		}
		if len(viewer.summaryCalls) != 0 {
			t.Errorf("%s: a live channel's tune read the catalog: %+v", name, viewer.summaryCalls)
		}
	}
}
