package tunerfixture

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Large describes a large synthetic playlist and guide file, shaped like a
// big provider's: about 130 groups of very different sizes, event feeds with
// no guide id at the top of the document, guide ids several channels share
// (an HD, an SD and a backup feed of one station), guide ids the guide file
// does not have, guide ids written in another case or with spaces around
// them, channels matched only by their name, guide channels whose keys
// differ only in case, a guide channel listed twice, and streams listed
// twice. Nothing is random: entry n is the same in every call, so the
// playlist, the guide file and the answers (LargeEntry) always agree and a
// document of any size is written without holding it.
type Large struct {
	// Channels is how many channel entries the playlist has, before the
	// streams listed twice that LargeEntry adds (about one in a hundred).
	Channels int
	// GuideChannels is how many stations the guide file has; a few more
	// channel elements are written for the keys that differ only in case.
	GuideChannels int
	// Programs is about how many programs the guide file has, spread
	// evenly over its stations in slots of an hour from two hours before
	// Start.
	Programs int
	// Fields gives every program what a rich guide says beyond its titles:
	// a year, a star rating, a director and three actors, a language, an
	// id of another system, an image, and a premiere or a repeat flag on
	// some.
	Fields bool
	// Groups is how many groups the playlist has; 130 when zero.
	Groups int
	// Start is the guide's now; the programs begin two hours before it.
	Start time.Time
	// Changed and Gone, each in tenths of the playlist, make it a later
	// read of the same source: entries with n%10 below Changed are renamed
	// and given another group; those with n%10 in [Changed, Changed+Gone)
	// are left out.
	Changed, Gone int
}

// LargeKind is what LargeEntry made of an entry, and so how the guide
// matching must map it.
type LargeKind int

const (
	// LargeExactID has a guide id the guide file has as written.
	LargeExactID LargeKind = iota
	// LargeCaseID has a guide id in another case than the guide file's,
	// which only one guide channel has once case is ignored.
	LargeCaseID
	// LargeSpacedID has spaces around a guide id the guide file has.
	LargeSpacedID
	// LargeMissingID has a guide id the guide file does not have, and a
	// name no guide channel has.
	LargeMissingID
	// LargeEvent is an event feed: no guide id, a name no guide channel
	// has.
	LargeEvent
	// LargeNameOnly has no guide id and the display name of one guide
	// channel.
	LargeNameOnly
	// LargeAmbiguous has a guide id two guide channels have once case is
	// ignored, and none as written: it maps to nothing.
	LargeAmbiguous
	// LargeStamped has the guide id of one of a few stations, which other
	// entries are named after, and a name unrelated to it, as a playlist
	// that stamps one id onto many channels has: it is shared_id, naming
	// that station (Want), and has no programs.
	LargeStamped
)

// largeStampedStations is how many stations LargeStamped entries share.
const largeStampedStations = 5

// LargeEntryInfo is one playlist entry and what matching must make of it.
type LargeEntryInfo struct {
	Kind                   LargeKind
	Address, GuideID, Name string
	Group, Number          string
	// Want is the guide channel key the entry's channel must be mapped to,
	// empty for none.
	Want string
	// Gone reports an entry a later read (Large.Gone) leaves out.
	Gone bool
	// Duplicate reports an entry that lists an earlier entry's stream
	// again, with its kind, guide id and name: one channel, which the
	// server makes of the first of them it reads.
	Duplicate bool
}

// largeHost is the stream host of every large playlist entry.
const largeHost = "http://streams.large.example"

// mix spreads n over 64 bits (SplitMix64), so that the kinds and groups do
// not line up with the address shapes.
func mix(n int) uint64 {
	z := uint64(n) + 0x9e3779b97f4a7c15 //nolint:gosec // n is an entry number, from 1: a wrap would only mix it differently
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// fields is what a rich guide says of station i's program k beyond its
// titles, when Fields is set.
func (l Large) fields(i, k int) string {
	if !l.Fields {
		return ""
	}
	flag := ""
	switch k % 10 {
	case 0:
		flag = "<premiere/>"
	case 1, 2, 3:
		flag = "<previously-shown/>"
	}
	return fmt.Sprintf(`<credits><director>Dee Rector</director><actor>Ann Actor</actor><actor>Ben Player</actor><actor>Cy Third</actor></credits>`+
		`<date>%d</date><language>en</language><episode-num system="dd_progid">EP%04d%04d</episode-num>`+
		`<icon src="http://img.example.test/programs/%d/%d.jpg"/>%s<star-rating><value>%d.5/10</value></star-rating>`,
		1950+(i+k)%70, i, k, i, k, flag, 5+(i+k)%4)
}

// largeStations is how many of the guide's stations take part in the
// ordinary kinds: the rest are only in the guide, as a larger package's are.
func (l Large) largeStations() int { return max(1, l.GuideChannels*9/10) }

// stationKey is guide station g's key. One station in fifty is written in
// capitals, so lower-case ids in the playlist reach it only by ignoring
// case.
func stationKey(g int) string {
	if g%50 == 7 {
		return fmt.Sprintf("GK%05d.Guide.Test", g)
	}
	return fmt.Sprintf("gk%05d.guide.test", g)
}

func stationName(g int) string { return fmt.Sprintf("Guide Station %05d", g) }

// ambiguousKeys are the two guide channels, differing only in case, that a
// LargeAmbiguous entry's id names once case is ignored.
func ambiguousKeys(a int) (string, string) {
	return fmt.Sprintf("amb%04d.guide.test", a), fmt.Sprintf("AMB%04d.guide.test", a)
}

const largeAmbiguousPairs = 20

func (l Large) groups() int {
	if l.Groups > 0 {
		return l.Groups
	}
	return 130
}

// group is entry n's group: the first twentieth of the document are event
// groups; the rest are spread so that a few groups are large and most are
// small.
func (l Large) group(n int, h uint64) string {
	if n <= l.Channels/20 {
		return fmt.Sprintf("Events %d", 1+(n-1)%3)
	}
	g := l.groups() - 3
	r := float64(h>>11) / float64(1<<53)
	// r³ puts most entries in the first groups.
	return fmt.Sprintf("Group %03d", 1+int(r*r*r*float64(g)))
}

// LargeEntry is entry n (from 1) of the playlist. An entry Large.Gone
// leaves out is answered all the same, with Gone set.
func (l Large) LargeEntry(n int) LargeEntryInfo {
	h := mix(n)
	stations := l.largeStations()
	e := LargeEntryInfo{Number: strconv.Itoa(n), Group: l.group(n, h)}
	shape := shapes[(n-1)%len(shapes)]
	e.Address = largeHost + shape("large-account", "large-secret", n)
	station := int((h >> 20) % uint64(stations)) //nolint:gosec // below stations, which is an int
	switch r := h % 1000; {
	case n <= l.Channels/20:
		e.Kind, e.Name = LargeEvent, fmt.Sprintf("Event Feed %d", n)
	case r < 10 && n > 1:
		// The stream of an earlier entry, listed again in another group:
		// one channel, which keeps the earlier entry's name unless that
		// entry is gone from a later read.
		e = l.LargeEntry(int((h>>24)%uint64(n-1)) + 1) //nolint:gosec // below n, which is an int
		e.Duplicate, e.Group, e.Number = true, "Favorites", strconv.Itoa(n)
		e.Gone = n%10 >= l.Changed && n%10 < l.Changed+l.Gone
		return e
	case r < 40:
		e.Kind, e.GuideID, e.Want = LargeCaseID, strings.ToUpper(stationKey(station)), stationKey(station)
		if stationKey(station) == e.GuideID {
			e.GuideID = strings.ToLower(e.GuideID)
		}
		e.Name = fmt.Sprintf("%s %d", stationName(station), n)
	case r < 60:
		e.Kind, e.GuideID, e.Want = LargeSpacedID, "  "+stationKey(station)+" ", stationKey(station)
		e.Name = fmt.Sprintf("%s HD %d", stationName(station), n)
	case r < 70:
		stamped := station % largeStampedStations
		e.Kind, e.GuideID, e.Want = LargeStamped, stationKey(stamped), stationKey(stamped)
		e.Name = fmt.Sprintf("Unrelated Channel %d", n)
	case r < 160:
		e.Kind, e.GuideID = LargeMissingID, fmt.Sprintf("missing%06d.guide.test", n)
		e.Name = fmt.Sprintf("Unlisted Channel %d", n)
	case r < 300:
		e.Kind, e.Name = LargeEvent, fmt.Sprintf("Event Feed %d", n)
	case r < 330:
		e.Kind, e.Name, e.Want = LargeNameOnly, stationName(station), stationKey(station)
	case r < 340:
		a, _ := ambiguousKeys(station % largeAmbiguousPairs)
		e.Kind, e.GuideID = LargeAmbiguous, strings.ToUpper(a[:1])+a[1:]
		e.Name = fmt.Sprintf("Ambiguous Channel %d", n)
	default:
		e.Kind, e.GuideID, e.Want = LargeExactID, stationKey(station), stationKey(station)
		e.Name = fmt.Sprintf("%s %d", stationName(station), n)
	}
	switch d := n % 10; {
	case d < l.Changed:
		e.Name += " (renamed)"
		e.Group = "Renamed " + e.Group
		if e.Kind == LargeNameOnly {
			// Its name is no guide channel's any more.
			e.Want = ""
		}
	case d < l.Changed+l.Gone:
		e.Gone = true
	}
	return e
}

// Entries is how many entries LargeEntry answers for: Channels.
func (l Large) Entries() int { return l.Channels }

// WritePlaylist writes the playlist: every entry LargeEntry answers that is
// not Gone.
func (l Large) WritePlaylist(w io.Writer) error {
	out := bufio.NewWriterSize(w, 1<<16)
	_, _ = out.WriteString("#EXTM3U x-tvg-url=\"http://guide.large.example/guide.xml\"\n")
	for n := 1; n <= l.Channels; n++ {
		e := l.LargeEntry(n)
		if e.Gone {
			continue
		}
		var attrs strings.Builder
		if e.GuideID != "" {
			fmt.Fprintf(&attrs, ` tvg-id="%s"`, e.GuideID)
		}
		fmt.Fprintf(&attrs, ` tvg-name="%s" tvg-chno="%s" tvg-logo="http://logos.large.example/%d.png" group-title="%s"`,
			e.Name, e.Number, n, e.Group)
		if _, err := fmt.Fprintf(out, "#EXTINF:-1%s,%s\n%s\n", attrs.String(), e.Name, e.Address); err != nil {
			return err
		}
	}
	return out.Flush()
}

// LargeGuideChannel is a channel of the guide file: its key and display
// names, as the file lists them (the station listed twice with all of its
// names).
type LargeGuideChannel struct {
	Key   string
	Names []string
}

// Guide lists every channel the guide file has, each once.
func (l Large) Guide() []LargeGuideChannel {
	out := make([]LargeGuideChannel, 0, l.GuideChannels+2*largeAmbiguousPairs)
	add := func(key, name string) {
		i := len(out)
		out = append(out, LargeGuideChannel{Key: key, Names: []string{name, strconv.Itoa(i + 1)}})
		if i == 3 {
			// The same station listed again, with one more name.
			out[i].Names = append(out[i].Names, name+" East")
		}
	}
	for g := range l.GuideChannels {
		add(stationKey(g), stationName(g))
	}
	for a := range largeAmbiguousPairs {
		lower, upper := ambiguousKeys(a)
		add(lower, fmt.Sprintf("Ambiguous Station %d", 2*a))
		add(upper, fmt.Sprintf("Ambiguous Station %d", 2*a+1))
	}
	return out
}

// WriteGuide writes the guide file: every channel Guide lists, one
// of them twice, and about Programs programs of an hour, the programs of
// each station right after its channel element as real guide files have
// them.
func (l Large) WriteGuide(w io.Writer) error {
	out := bufio.NewWriterSize(w, 1<<16)
	_, _ = out.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tv generator-info-name=\"tv-tuner-fixture large\">\n")
	channels := l.Guide()
	perChannel := max(1, l.Programs/max(1, len(channels)))
	start := l.Start.UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	for i, c := range channels {
		names := c.Names
		if len(names) > 2 {
			// The station's second element carries its last name.
			names = names[:2]
		}
		_, _ = fmt.Fprintf(out, "  <channel id=\"%s\">", c.Key)
		for _, name := range names {
			_, _ = fmt.Fprintf(out, "<display-name>%s</display-name>", name)
		}
		_, _ = out.WriteString("</channel>\n")
		for _, name := range c.Names[2:] {
			_, _ = fmt.Fprintf(out, "  <channel id=\"%s\"><display-name>%s</display-name></channel>\n", c.Key, name)
		}
		for k := range perChannel {
			from := start.Add(time.Duration(k) * time.Hour)
			title := programTitles[(i+k)%len(programTitles)]
			if _, err := fmt.Fprintf(out, "  <%s start=\"%s\" stop=\"%s\" channel=\"%s\"><title>%s</title><desc>A synthetic program.</desc><category>Test</category>%s</%s>\n",
				elementProgram, from.Format(guideTime), from.Add(time.Hour).Format(guideTime), c.Key, title, l.fields(i, k), elementProgram); err != nil {
				return err
			}
		}
	}
	_, _ = out.WriteString("</tv>\n")
	return out.Flush()
}
