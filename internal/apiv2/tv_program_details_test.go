package apiv2

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

func readTVProgram(t *testing.T, viewer *fakeTVViewer, path string) (TVProgram, string) {
	t.Helper()
	rec := do(t, tvTestHandler(t, viewer), http.MethodGet, Prefix+"/tv/programs/"+path, "", tvTestViewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	var program TVProgram
	decodeBody(t, rec.Body, &program)
	return program, raw
}

// A live and a scheduled program answer their details in the same members,
// the scheduled one's from the library, so a client draws both one way.
func TestTVProgramDetailsAreTheSameForBothKindsOfChannel(t *testing.T) {
	viewer := fixtureTVViewer()
	live, _ := readTVProgram(t, viewer, "prog-live")
	if live.Description == "" || live.Year != 2008 || live.AirDate != "2008-01-20" || live.ReleaseDate != "" || !live.IsRepeat || live.PosterURL == "" ||
		!reflect.DeepEqual(live.Credits, []TVProgramCredit{{Role: "director", Name: "Dee Rector"}, {Role: "actor", Name: "Ann Actor", Character: "Captain Rowe"}}) {
		t.Errorf("live program = %+v", live)
	}
	scheduled, _ := readTVProgram(t, viewer, "prog-1?backdrop_width=1280")
	if scheduled.Description != "The crew sights land." || scheduled.Year != 2024 || scheduled.AirDate != "2025-03-14" || scheduled.ReleaseDate != "" ||
		scheduled.StarRating != "8.1/10" || scheduled.Rating != "TV-14" || scheduled.Summary == nil || scheduled.Summary.Title != "Landfall" ||
		!reflect.DeepEqual(scheduled.Credits, []TVProgramCredit{{Role: "director", Name: "Dee Rector"}, {Role: "actor", Name: "Bo Sample", Character: "The Navigator"}}) {
		t.Errorf("scheduled program = %+v", scheduled)
	}
	if call := viewer.summaryCalls[len(viewer.summaryCalls)-1]; call.Art.Widths.Backdrop != 1280 {
		t.Errorf("the artwork was asked for at %+v; want the request's backdrop width", call.Art)
	}
}

// An item the catalog does not show the profile leaves every library detail
// out, and the slot is answered as it was.
func TestTVProgramLeavesOutDetailsTheProfileMayNotSee(t *testing.T) {
	viewer := fixtureTVViewer()
	viewer.summaries = nil
	program, raw := readTVProgram(t, viewer, "prog-1")
	if program.Title != "The Long Voyage" || program.MediaItemID == nil {
		t.Errorf("program = %+v; want the slot", program)
	}
	for _, member := range []string{"description", "year", "star_rating", "credits", "air_date", "release_date", "summary"} {
		if strings.Contains(raw, `"`+member+`"`) {
			t.Errorf("the program carries %s: %s", member, raw)
		}
	}
}

// Only an episode's date is called an air date: a guide's date for anything
// else does not say what happened on it.
func TestTVProgramDateIsAnAirDateOnlyForAnEpisode(t *testing.T) {
	for name, c := range map[string]struct {
		program      tv.Program
		air, release string
	}{
		"a numbered episode": {tv.Program{EpisodeNumber: new(3)}, "2008-01-20", ""},
		"a titled episode":   {tv.Program{Subtitle: "The Storm", Categories: []string{"Series"}}, "2008-01-20", ""},
		"a film":             {tv.Program{Subtitle: "Director's Cut", Categories: []string{"Movie"}}, "", "2008-01-20"},
		"a numbered film":    {tv.Program{EpisodeNumber: new(1), Categories: []string{"Movie"}}, "", "2008-01-20"},
		"nothing known":      {tv.Program{}, "", "2008-01-20"},
	} {
		p := c.program
		p.ID, p.Title, p.Origin, p.Date, p.StartAt, p.EndAt = "p", "A Program", tv.ProgramOriginXMLTV, "2008-01-20", fakeTVTime, fakeTVTime.Add(time.Hour)
		viewer := fixtureTVViewer()
		viewer.programs["p"] = tv.VisibleProgram{Program: p}
		got, _ := readTVProgram(t, viewer, "p")
		if got.AirDate != c.air || got.ReleaseDate != c.release {
			t.Errorf("%s: air_date %q, release_date %q; want %q, %q", name, got.AirDate, got.ReleaseDate, c.air, c.release)
		}
	}
}

// The guide and On Now list programs by the hundred and never carry what
// only an opened program shows, even for a slot that holds it.
func TestTVListsCarryNoProgramDetails(t *testing.T) {
	viewer := fixtureTVViewer()
	live := viewer.programs["prog-live"].Program
	for i := range viewer.channels {
		viewer.channels[i].SourceID = "source-live"
	}
	viewer.cells = func(_ tv.VisibleChannel, from, to time.Time) []tv.GuideCell {
		return []tv.GuideCell{{StartAt: from, EndAt: to, Program: &live}}
	}
	h := tvTestHandler(t, viewer)
	for _, path := range []string{tvGuideQuery(nil), Prefix + "/tv/on-now"} {
		rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Harbor Lights") {
			t.Fatalf("%s: status %d: %s", path, rec.Code, rec.Body.String())
		}
		for _, member := range []string{"credits", "description", "air_date", "is_repeat", "poster_url"} {
			if strings.Contains(rec.Body.String(), `"`+member+`"`) {
				t.Errorf("%s carries %s", path, member)
			}
		}
	}
}
