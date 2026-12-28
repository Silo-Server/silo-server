package epg

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

var longID = strings.Repeat("long.", livetv.MaxKeyBytes/5+20) + "example"

// TestCollectorKeepsProgramsOfEveryDocumentShape pins what a refresh keeps
// while it reads: every program of a guide channel a lineup channel could
// map to, by id, by id without case, by name or by override, whether the
// document lists all channels first or each before its own programs or
// after them, and none of a guide channel no lineup channel could map to.
//
//nolint:misspell // the format names a program's element "programme"
func TestCollectorKeepsProgramsOfEveryDocumentShape(t *testing.T) {
	now := utc("2026-12-07T20:00:00Z")
	at := now.Format("20060102150405")
	end := now.Add(time.Hour).Format("20060102150405")
	channel := func(id, name string) string {
		return `<channel id="` + id + `"><display-name>` + name + `</display-name></channel>`
	}
	program := func(id string) string {
		return `<programme start="` + at + `" stop="` + end + `" channel="` + id + `"><title>` + id + `</title></programme>`
	}
	mappable := []livetv.MappableChannel{
		{ID: "1", GuideID: "byid.example", Enabled: true},
		{ID: "2", GuideID: "BYCASE.example", Enabled: true},
		{ID: "3", Name: "By Name", Enabled: true},
		{ID: "4", Current: livetv.GuideMapping{GuideSourceID: "g", ChannelKey: "pinned.example", Match: livetv.GuideMatchOverride}, Enabled: true},
		{ID: "5", GuideID: "elsewhere.example", Current: livetv.GuideMapping{GuideSourceID: "other", ChannelKey: "x", Match: livetv.GuideMatchID}, Enabled: true},
		{ID: "6", GuideID: "late.example", Enabled: true},
		// Longer than a key may be: both sides are bounded alike.
		{ID: "7", GuideID: longID, Enabled: true},
		// Turned off: matched, and nothing of it is kept.
		{ID: "8", GuideID: "off.example"},
	}
	ids := []string{"byid.example", "bycase.example", "named.example", "pinned.example", "elsewhere.example", "nobody.example", longID, "off.example"}
	names := map[string]string{"named.example": "By-Name"}
	nameOf := func(id string) string {
		if name, ok := names[id]; ok {
			return name
		}
		return "Channel " + id
	}
	var channelsFirst, interleaved strings.Builder
	for _, id := range ids {
		channelsFirst.WriteString(channel(id, nameOf(id)))
		interleaved.WriteString(channel(id, nameOf(id)) + program(id))
	}
	for _, id := range ids {
		channelsFirst.WriteString(program(id))
	}
	late := program("late.example") + channel("late.example", "Late")
	want := []string{"byid.example", "bycase.example", "named.example", "pinned.example", "late.example", livetv.BoundKey(longID)}
	for shape, body := range map[string]string{"channels first": channelsFirst.String() + late, "interleaved": interleaved.String() + late} {
		collect := newCollector("g", mappable, now)
		if _, _, err := (&Parser{}).ParseCounted(t.Context(), strings.NewReader(`<?xml version="1.0"?><tv>`+body+`</tv>`), collect); err != nil {
			t.Fatalf("%s: %v", shape, err)
		}
		var kept []string
		for p := range collect.drain {
			kept = append(kept, p.ChannelKey)
		}
		slices.Sort(kept)
		sorted := slices.Sorted(slices.Values(want))
		if !slices.Equal(kept, sorted) || collect.unmapped != 3 {
			t.Errorf("%s: kept %v, %d left out; want %v and the three no lineup channel that is on can map to", shape, kept, collect.unmapped, sorted)
		}
	}
}

// TestALateNameDoesNotPublishPartOfAChannel lists a channel, its first
// program, then the channel again with a name a lineup channel has, then
// its second program. The first program was dropped while reading, so
// matching by the late name would publish half the channel and delete the
// rest; the late name does not count for matching, and nothing of the
// channel is published by it.
//
//nolint:misspell // the format names a program's element "programme"
func TestALateNameDoesNotPublishPartOfAChannel(t *testing.T) {
	now := utc("2026-12-07T20:00:00Z")
	program := func(at time.Time) string {
		return `<programme start="` + at.Format("20060102150405") + `" stop="` + at.Add(time.Hour).Format("20060102150405") + `" channel="k.example"><title>t</title></programme>`
	}
	doc := `<?xml version="1.0"?><tv><channel id="k.example"><display-name>Nobody</display-name></channel>` + program(now) +
		`<channel id="k.example"><display-name>By Name</display-name></channel>` + program(now.Add(time.Hour)) + `</tv>`
	mappable := []livetv.MappableChannel{{ID: "1", Name: "By Name"}}
	collect := newCollector("g", mappable, now)
	if _, _, err := (&Parser{}).ParseCounted(t.Context(), strings.NewReader(doc), collect); err != nil {
		t.Fatal(err)
	}
	mapping := livetv.MatchGuide("g", mappable, collect.matchChannels(nil))["1"]
	kept := 0
	for range collect.drain {
		kept++
	}
	if mapping.Match != livetv.GuideMatchNone || kept != 0 {
		t.Errorf("mapped %+v with %d of the channel's 2 programs kept; want no mapping and none published", mapping, kept)
	}
}
