package apiv2

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// blockTVViewer is a lineup of one channel whose row is a film, then a block
// of twelve short programs that began before the film ended being shown,
// then a film: the block's own span reaches outside nothing, the first
// film's outside the window.
func blockTVViewer() *fakeTVViewer {
	start := time.Date(2026, 1, 2, 17, 30, 0, 0, time.UTC)
	film := tv.Program{ID: "prog-1", ChannelID: "ch-000", StartAt: start, EndAt: start.Add(time.Hour), Title: "The Glass Horizon",
		Origin: tv.ProgramOriginScheduled, FileID: new(4217)}
	late := tv.Program{ID: "prog-9", ChannelID: "ch-000", StartAt: start.Add(90 * time.Minute), EndAt: start.Add(3 * time.Hour), Title: "Velvet Meridian",
		Origin: tv.ProgramOriginScheduled, FileID: new(4218)}
	block := tv.GuideBlock{StartAt: film.EndAt, EndAt: late.StartAt, Programs: 12}
	channels := numberedTVChannels(1)
	channels[0].Name = "Short Cuts"
	return &fakeTVViewer{
		revision: "3f6c1d0a9b8e4c57a1d2e3f405162738", channels: channels, timezone: "Europe/Berlin",
		summaries: map[string]tv.ProgramSummary{"movie:the-glass-horizon": typicalTVSummary("movie:the-glass-horizon", false)},
		cells: func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			cells := []tv.GuideCell{
				{StartAt: from, EndAt: film.EndAt, Program: &film, MediaItemID: "movie:the-glass-horizon"},
				{StartAt: block.StartAt, EndAt: block.EndAt, Block: &block},
				{StartAt: late.StartAt, EndAt: to, Program: &late},
			}
			if from.After(film.EndAt) {
				// A window that starts inside the block: its cell is cut, the
				// block is not.
				cells = []tv.GuideCell{{StartAt: from, EndAt: block.EndAt, Block: &block}, {StartAt: late.StartAt, EndAt: to, Program: &late}}
			}
			return cells
		},
	}
}

// tvGuideBlockFixtureCases is the guide read of a row with a block of short
// programs. It comes last among the fixture cases.
func tvGuideBlockFixtureCases(viewer map[string]string) []fixtureCase {
	return []fixtureCase{{
		name: "tv_guide_block", operationID: "getTVGuide", method: http.MethodGet,
		path:    Prefix + "/tv/guide?start=2026-01-02T18:00:00Z&end=2026-01-02T20:00:00Z&include=summary",
		headers: viewer, status: http.StatusOK, schema: "#/components/schemas/TVGuide", assertHeaders: []string{"Content-Type"},
		scenario: "A guide row with a block: twelve consecutive programs, each shorter than the channel's minimum guide duration, as one cell with status block, the run's own start and end and its program count, and no title, program, item or summary.",
		deps: func(_ *testing.T, deps *Dependencies) {
			settings := tv.DefaultSettings()
			settings.Enabled = true
			deps.TV, deps.TVViewer = fakeTV{settings: settings}, blockTVViewer()
			deps.Now = func() time.Time { return tvOnNowTime }
		},
	}}
}

// TestTVGuideCarriesABlockAsOneCell pins the wire form of a block of short
// programs: one cell with status block and the run's own span and count,
// with no program, reason, item or summary, counted as one cell; a window
// that starts inside the run cuts the cell and leaves the block's span and
// count as they are, and utc_offsets reaches back to the block's start.
func TestTVGuideCarriesABlockAsOneCell(t *testing.T) {
	h := tvOnNowHandler(t, blockTVViewer())
	read := func(start string) (TVGuide, string) {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/tv/guide?include=summary&"+url.Values{"start": {start}, "end": {"2026-01-02T20:00:00Z"}}.Encode(), "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var page TVGuide
		decodeBody(t, rec.Body, &page)
		return page, rec.Body.String()
	}
	page, body := read("2026-01-02T18:00:00Z")
	cells := page.Items[0].Cells
	if len(cells) != 3 || cells[0].Status != tvGuideCellProgram || cells[2].Status != tvGuideCellProgram {
		t.Fatalf("cells = %s; want a program, the block, a program", body)
	}
	block := cells[1]
	if block.Status != tvGuideCellBlock || block.Program != nil || block.Reason != "" || block.Block == nil || block.Block.ProgramCount != 12 ||
		block.Block.StartAt.Format(time.RFC3339) != "2026-01-02T18:30:00Z" || block.Block.EndAt.Format(time.RFC3339) != "2026-01-02T19:00:00Z" ||
		!block.StartAt.Equal(block.Block.StartAt.Time) || !block.EndAt.Equal(block.Block.EndAt.Time) {
		t.Errorf("the block's cell = %+v block %+v; want status block, twelve programs from 18:30 to 19:00, and nothing of a program", block, block.Block)
	}
	if len(page.Summaries) != 1 || strings.Count(body, `"media_item_id"`) != 2 {
		t.Errorf("summaries = %v; want the film's alone: a block names no item", page.Summaries)
	}
	for _, word := range []string{"short", "programs\"", "title\":\"\""} {
		if strings.Contains(strings.ToLower(body[strings.Index(body, `"status":"block"`)-200:strings.Index(body, `"status":"block"`)+200]), word) {
			t.Errorf("the block's cell carries text (%q): %s", word, body)
		}
	}

	cut, _ := read("2026-01-02T18:45:00Z")
	first := cut.Items[0].Cells[0]
	if first.Status != tvGuideCellBlock || first.StartAt.Format(time.RFC3339) != "2026-01-02T18:45:00Z" || first.Block.ProgramCount != 12 ||
		first.Block.StartAt.Format(time.RFC3339) != "2026-01-02T18:30:00Z" {
		t.Errorf("a window from inside the run: cell %+v block %+v; want the cell cut and the block whole", first, first.Block)
	}
	if cut.UTCOffsets[0].From.Format(time.RFC3339) != "2026-01-02T18:30:00Z" {
		t.Errorf("utc_offsets starts at %s; want the block's start, which is before the window", cut.UTCOffsets[0].From.Time)
	}
}

// TestAdminTVChannelGuideMinimum pins the setting through the admin routes:
// a new channel has five minutes unless it says otherwise, zero is a value
// (merging off), a patch changes it and an omitted member keeps it, and a
// value outside 0 to 3600, or null, is a validation failure naming the
// member that stores nothing.
func TestAdminTVChannelGuideMinimum(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")
	create := func(body string) AdminTVChannel {
		t.Helper()
		rec := do(t, h, http.MethodPost, adminTV+"/channels", body, actingRequestAdmin)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s: status %d: %s", body, rec.Code, rec.Body.String())
		}
		var channel AdminTVChannel
		decodeBody(t, rec.Body, &channel)
		lineup.channels = lineup.channels[:len(lineup.channels)-1] // the fake names every new channel ch-new
		return channel
	}
	if got := create(`{"name":"Films"}`).GuideMinDurationSeconds; got != 300 {
		t.Errorf("a channel created without the setting has %d seconds, want 300", got)
	}
	if got := create(`{"name":"Clips","guide_min_duration_seconds":0}`).GuideMinDurationSeconds; got != 0 {
		t.Errorf("a channel created with 0 has %d seconds, want merging off", got)
	}
	path := adminTV + "/channels/ch-1"
	patch := func(body string) int {
		t.Helper()
		rec := do(t, h, http.MethodPatch, path, body, star)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch %s: status %d: %s", body, rec.Code, rec.Body.String())
		}
		var out AdminTVChannelWritten
		decodeBody(t, rec.Body, &out)
		return out.GuideMinDurationSeconds
	}
	if got := patch(`{"guide_min_duration_seconds":900}`); got != 900 {
		t.Errorf("a patch to 900 left %d", got)
	}
	if got := patch(`{"name":"Renamed"}`); got != 900 {
		t.Errorf("a patch without the setting left %d, want 900", got)
	}
	if got := patch(`{"guide_min_duration_seconds":3600}`); got != 3600 {
		t.Errorf("a patch to the maximum left %d", got)
	}
	writes := len(lineup.writes)
	for _, body := range []string{`{"guide_min_duration_seconds":3601}`, `{"guide_min_duration_seconds":-1}`, `{"guide_min_duration_seconds":null}`, `{"guide_min_duration_seconds":"300"}`} {
		rec := do(t, h, http.MethodPatch, path, body, star)
		if doc := requireProblem(t, rec, TypeValidationFailed); len(doc.Errors) != 1 || doc.Errors[0].Location != "body.guide_min_duration_seconds" {
			t.Errorf("patch %s: errors %+v; want one at body.guide_min_duration_seconds", body, doc.Errors)
		}
	}
	rec := do(t, h, http.MethodPost, adminTV+"/channels", `{"name":"Other","guide_min_duration_seconds":7200}`, actingRequestAdmin)
	if doc := requireProblem(t, rec, TypeValidationFailed); len(doc.Errors) != 1 || doc.Errors[0].Location != "body.guide_min_duration_seconds" {
		t.Errorf("a created channel with two hours: errors %+v", doc.Errors)
	}
	if len(lineup.writes) != writes {
		t.Errorf("a refused value reached the lineup: %q", lineup.writes[writes:])
	}
}
