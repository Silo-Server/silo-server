package apiv2

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// A channel the server knows it cannot play is marked in every read that
// lists it, from its source's own word or while a finding holds, and is
// listed all the same.
func TestTVMarksAChannelNobodyCanPlay(t *testing.T) {
	channels := numberedTVChannels(4)
	now := time.Now()
	channels[1].Unsupported = math.MaxInt64
	channels[2].Unsupported = now.Add(time.Hour).Unix()
	channels[3].Unsupported = now.Add(-time.Hour).Unix()
	want := map[ID]string{"ch-000": "", "ch-001": "unsupported", "ch-002": "unsupported", "ch-003": ""}
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", cells: evenTVCells(2, "Clip")})
	read := func(path string, into any) {
		t.Helper()
		rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		decodeBody(t, rec.Body, into)
	}
	type marked struct {
		ID         ID     `json:"id"`
		Unplayable string `json:"unplayable"`
	}
	for _, path := range []string{Prefix + "/tv/channels", tvGuideQuery(url.Values{}), Prefix + "/tv/on-now"} {
		var body struct {
			Items []json.RawMessage `json:"items"`
		}
		read(path, &body)
		if len(body.Items) != len(want) {
			t.Errorf("%s lists %d channels; want all %d", path, len(body.Items), len(want))
		}
		for _, item := range body.Items {
			var row struct {
				marked
				Channel *marked `json:"channel"`
			}
			if err := json.Unmarshal(item, &row); err != nil {
				t.Fatal(err)
			}
			channel := row.marked
			if row.Channel != nil {
				channel = *row.Channel
			}
			if channel.Unplayable != want[channel.ID] {
				t.Errorf("%s: %s is %q; want %q", path, channel.ID, channel.Unplayable, want[channel.ID])
			}
		}
	}
	for id, mark := range want {
		var channel marked
		if read(Prefix+"/tv/channels/"+string(id), &channel); channel.Unplayable != mark {
			t.Errorf("%s by id is %q; want %q", id, channel.Unplayable, mark)
		}
	}
}

// A live channel whose session the profile would be refused now is not
// offered one: the answer is that of a channel with nothing on.
func TestTVTuneOffersNoSessionThatIsRefused(t *testing.T) {
	now := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	channels := numberedTVChannels(1)
	channels[0].SourceID = "source-antenna"
	got, raw := tuneTV(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC", refused: true, summaries: map[string]tv.ProgramSummary{},
		cells: func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
			return []tv.GuideCell{{StartAt: from, EndAt: to, Unavailable: tv.UnavailableNoProgram}}
		}}, now)
	if got.Status != "unavailable" || got.Mode != "live" || got.Reason != "no_program" || got.RetryAfterSeconds == nil || got.Program != nil {
		t.Errorf("tune = %s; want unavailable, no_program and when to try again", raw)
	}
}
