package epg

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// stampedNames are unrelated made-up channels a guide stamps one id onto.
var stampedNames = []string{"Toon Town", "Valley Sports", "Cine Norte", "Harbor City News", "Metro Weather", "Orbit Music",
	"Kiddo Land", "Alpha Drama", "Beta Comedy", "Gamma Docs", "Delta Shop", "Echo Faith", "Foxtrot Racing", "Golf Life",
	"Hotel Travel", "India Food", "Juliet Classics", "Kilo Auto", "Lima Garden", "Mike Retro"}

// A guide that declares one id once for each of twenty unrelated channels,
// one name each, and gives the id one schedule: a playlist that stamps the
// id onto ten of those channels and five others gets no schedule on any of
// them, by id or by name. A channel the guide declares and gives no program
// is matched to nothing.
//
//nolint:misspell // the format names a program's element "programme"
func TestAGuideThatStampsOneIDMatchesNoneOfItsChannelsDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for i, name := range stampedNames {
		fmt.Fprintf(&doc, `<channel id="stamped.example"><display-name>%s</display-name><icon src="http://img.example.test/%d.png"/></channel>`+"\n", name, i)
	}
	doc.WriteString(`<channel id="quiet.example"><display-name>Quiet Station</display-name></channel>` + "\n")
	for i := range 3 {
		start := hour.Add(time.Duration(i) * time.Hour)
		fmt.Fprintf(&doc, `<programme start="%s" stop="%s" channel="stamped.example"><title>Stamped %d</title></programme>`+"\n",
			xmltvTime(start, "+0000"), xmltvTime(start.Add(time.Hour), "+0000"), i)
	}
	doc.WriteString("</tv>\n")
	f.writeDoc("guide.xml", doc.String())
	source := f.guideSource("stamped", "guide.xml")
	var stamped []string
	for _, name := range append(append([]string(nil), stampedNames[:10]...), "Zulu News", "Yankee Movies", "X-Ray Kids", "Whiskey Talk", "Victor Weather") {
		stamped = append(stamped, f.channel(name, "stamped.example"))
	}
	quietByID := f.channel("Something Else", "quiet.example")
	quietByName := f.channel("Quiet Station", "")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range stamped {
		if got := mapped(f, id); got.Match != livetv.GuideMatchSharedID {
			t.Errorf("%s: %+v; want shared_id", id, got)
		}
		if rows := f.rows(id, hour); len(rows) > 0 && rows[0].Origin == "xmltv" {
			t.Errorf("%s got the stamped schedule: %v", id, rows)
		}
	}
	for _, id := range []string{quietByID, quietByName} {
		if got := mapped(f, id); got.Match != livetv.GuideMatchNone || got.ChannelKey != "" {
			t.Errorf("%s: %+v; want none, the guide channel having no program", id, got)
		}
	}
}

// The feeds of a channel whose name is a generic word and a number, each
// declared by the guide under one id with its own name: the guide channel
// is that channel, and each feed of the playlist keeps it.
//
//nolint:misspell // the format names a program's element "programme"
func TestFeedsOfAChannelNamedByANumberKeepTheirGuideDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for _, name := range []string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD", "UK: Channel 7 HEVC HB (1080p)",
		"UK: Channel 7 HEVC LB (1080p)", "UK: Channel 7 Capital SD"} {
		fmt.Fprintf(&doc, `<channel id="ch7.example"><display-name>%s</display-name></channel>`+"\n", name)
	}
	fmt.Fprintf(&doc, `<programme start="%s" stop="%s" channel="ch7.example"><title>Evening</title></programme>`+"\n",
		xmltvTime(hour, "+0000"), xmltvTime(hour.Add(time.Hour), "+0000"))
	doc.WriteString("</tv>\n")
	f.writeDoc("guide.xml", doc.String())
	source := f.guideSource("ch7", "guide.xml")
	var feeds []string
	for _, name := range []string{"UK: Channel 7 FHD", "UK: Channel 7 HD", "UK: Channel 7 SD"} {
		feeds = append(feeds, f.channel(name, "ch7.example"))
	}
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range feeds {
		if got := mapped(f, id); got.Match != livetv.GuideMatchID || titles(f.rows(id, hour))["Evening"].ID == "" {
			t.Errorf("%s: %+v; want the guide id kept, with the program", id, got)
		}
	}
}

// A guide that declares one channel's id four times and twice more for
// other channels (a partly stamped guide channel) keeps the channel's feeds
// on it; a channel named after one of the other two, stamped with the id,
// loses it.
func TestAPartlyStampedGuideChannelKeepsItsFamilyDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	var decls [][]string
	for _, name := range []string{"XXX: ZED CHANNEL EAST", "YYY: ZED CHANNEL", "XX ZED CHANNEL (B2)", "XX ZED CHANNEL (DTV)",
		"XX POKERZONE (D2)", "XX TOTS JR (H2)"} {
		decls = append(decls, []string{name})
	}
	f.writeDoc("guide.xml", guideOf(hour, "zed.example", true, decls...))
	source := f.guideSource("zed", "guide.xml")
	east, plain := f.channel("XXX: ZED CHANNEL EAST", "zed.example"), f.channel("YYY: ZED CHANNEL", "zed.example")
	stray := f.channel("XX: POKERZONE", "zed.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{east, plain} {
		if got := mapped(f, id); got.Match != livetv.GuideMatchID || titles(f.rows(id, hour))["On air"].ID == "" {
			t.Errorf("%s: %+v; want the guide id kept, with the program", id, got)
		}
	}
	if got := mapped(f, stray); got.Match != livetv.GuideMatchSharedID {
		t.Errorf("the stray's own channel: %+v; want shared_id", got)
	}
}

// guideOf writes a guide of decls (each a <channel> of id with its names)
// and, unless empty, one program on air at hour for id.
//
//nolint:misspell // the format names a program's element "programme"
func guideOf(hour time.Time, id string, programs bool, decls ...[]string) string {
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for i, names := range decls {
		fmt.Fprintf(&doc, `<channel id="%s">`, id)
		for _, name := range names {
			fmt.Fprintf(&doc, `<display-name>%s</display-name>`, name)
		}
		doc.WriteString("</channel>\n")
		if i == 0 && programs {
			fmt.Fprintf(&doc, `<programme start="%s" stop="%s" channel="%s"><title>On air</title></programme>`+"\n",
				xmltvTime(hour, "+0000"), xmltvTime(hour.Add(time.Hour), "+0000"), id)
		}
	}
	doc.WriteString("</tv>\n")
	return doc.String()
}

// A guide that declares an id, gives it a program, and only then declares it
// again for other channels is still known to: a channel turned off, whose
// programs the refresh does not keep, is shared_id, not matched.
func TestDeclarationsAfterAProgramStillCountDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	decls := [][]string{{"Toon Town"}}
	for _, name := range stampedNames[1:16] {
		decls = append(decls, []string{name})
	}
	f.writeDoc("guide.xml", guideOf(hour, "stamped.example", true, decls...))
	source := f.guideSource("interleaved", "guide.xml")
	off := f.channel("Toon Town", "stamped.example")
	f.exec(`UPDATE tv_channels SET enabled = false WHERE id = $1`, off)
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, off); got.Match != livetv.GuideMatchSharedID {
		t.Errorf("%+v; want shared_id", got)
	}
}

// A guide channel that becomes ambiguous takes its channels' programs away
// at that refresh, and gives them back when the guide is mended, one cue
// each time.
func TestAGuideChannelThatBecomesAmbiguousAndIsMendedDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	source := f.guideSource("mended", "guide.xml")
	toon, hd := f.channel("Toon Town", "stamped.example"), f.channel("Toon Town HD", "stamped.example")
	refresh := func(decls ...[]string) {
		t.Helper()
		f.writeDoc("guide.xml", guideOf(hour, "stamped.example", true, decls...))
		f.changed = nil
		if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want livetv.GuideMatch, programs bool) {
		t.Helper()
		for _, id := range []string{toon, hd} {
			got := mapped(f, id)
			if has := len(f.rows(id, f.now)) > 0; got.Match != want || has != programs {
				t.Errorf("%s: %s %+v, programs %v; want %s, programs %v", when, id, got, has, want, programs)
			}
		}
		if len(f.changed) != 1 {
			t.Errorf("%s: cues %v; want one", when, f.changed)
		}
	}
	refresh([]string{"Toon Town", "Toon Town HD"})
	check("clean", livetv.GuideMatchID, true)
	refresh([]string{"Toon Town"}, []string{"Valley Sports"}, []string{"Cine Norte"}, []string{"Harbor City News"})
	check("stamped", livetv.GuideMatchSharedID, false)
	refresh([]string{"Toon Town", "Toon Town HD"})
	check("mended", livetv.GuideMatchID, true)
}

// A guide channel that is dark at one refresh keeps the channels mapped to
// it, and a channel turned on that only its id could match asks no refresh
// of its guide source.
func TestADarkGuideChannelKeepsItsChannelsAndAsksNoRefreshDB(t *testing.T) {
	// GuideSourcesFor answers, for a channel no guide maps, every enabled
	// guide source of the database that has not published: in a database
	// of its own, those are the test's.
	f := newGuideFixtureAt(t, dbtest.Own(t))
	hour := f.now.Truncate(time.Hour)
	source := f.guideSource("dark", "guide.xml")
	f.exec(`UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, source.ID)
	f.writeDoc("guide.xml", guideOf(hour, "dark.example", true, []string{"Dark Station"}))
	mappedBefore := f.channel("Dark Station", "dark.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	f.writeDoc("guide.xml", guideOf(hour, "dark.example", false, []string{"Dark Station"}))
	newcomer := f.channel("Something Else", "dark.example")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := mapped(f, mappedBefore); got.Match != livetv.GuideMatchID || got.ChannelKey != "dark.example" {
		t.Errorf("mapped before the guide went dark: %+v; want kept", got)
	}
	if got := mapped(f, newcomer); got.Match != livetv.GuideMatchNone {
		t.Errorf("a channel new to a dark guide channel: %+v; want none", got)
	}
	f.exec(`UPDATE tv_epg_sources SET published_generation = config_generation WHERE id = $1`, source.ID)
	if got, err := f.store.GuideSourcesFor(context.Background(), []string{newcomer}, false); err != nil || len(got) != 0 {
		t.Errorf("guide sources asked for: %v, %v; want none", got, err)
	}
}
