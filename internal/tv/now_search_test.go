package tv

import (
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestASearchFindsAChannelByWhatIsOnAir pins the search by program: a
// channel is found by the title of what it has on air, accents aside, after
// every channel found by its name, and says which it was found by; one whose
// program has ended since the snapshot is not found by it, nor one whose
// program the profile may not see (a live program rated above its ceiling, a
// scheduled file it may not play).
func TestASearchFindsAChannelByWhatIsOnAir(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	channels := []Channel{
		{ID: "cafe-tv", SourceID: "list", Number: "1", Name: "Cafe TV", ContentRating: "TV-PG"},
		{ID: "river", SourceID: "list", Number: "2", Name: "Riverside", ContentRating: "TV-PG"},
		{ID: "mountain", SourceID: "list", Number: "3", Name: "Mountain", ContentRating: "TV-PG"},
		{ID: "late", SourceID: "list", Number: "4", Name: "Late", ContentRating: "TV-PG"},
		{ID: "movies", SourceID: ScheduledSourceID, Number: "5", Name: "Movies"},
	}
	program := func(title, rating string, origin ProgramOrigin, file int64, ends time.Duration) nowEntry {
		end := at.Add(ends).Unix()
		return nowEntry{title: title, rating: rating, origin: origin, file: file, end: at.Add(ends).UnixMicro(), change: end}
	}
	ids := []string{"cafe-tv", "river", "mountain", "late", "movies"}
	snap := newNowSnapshot(nil, at, at, ids, []nowEntry{
		{},
		program("Caf\u00e9 de Flore", "PG", ProgramOriginXMLTV, 0, time.Hour),
		program("Caf\u00e9 Society", "TV-MA", ProgramOriginXMLTV, 0, time.Hour),
		program("Cafe Closing", "PG", ProgramOriginXMLTV, 0, 10*time.Second),
		program("Caf\u00e9 Noir", "", ProgramOriginScheduled, 7, time.Hour),
	})
	adult := viewer{profileID: "adult"}
	limited := viewer{profileID: "limited", limits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	playable := map[int]playableFile{7: {}}
	type found struct {
		id      string
		program string // the title it was found by; empty for its name
	}
	search := func(v viewer, query string, when time.Time, playable map[int]playableFile) []found {
		t.Helper()
		l := buildLineup(v, channels, nil, nil)
		s, _, err := readSearch(query)
		if err != nil {
			t.Fatal(err)
		}
		ranked, _ := snap.titleRanking(s, SearchKey(query), l.base.searchIndex())
		l.now = l.matchesNow(snap, ranked, when, playable)
		page, _, total, err := l.listedWindow(ChannelQuery{Search: query}, ListPosition{}, 10)
		if err != nil || total != len(page) {
			t.Fatalf("%q: %d of %d, %v", query, len(page), total, err)
		}
		var out []found
		for _, c := range page {
			if c.Match == nil {
				t.Fatalf("%q: %s found by nothing", query, c.ID)
			}
			out = append(out, found{c.ID, c.Match.ProgramTitle})
		}
		return out
	}
	for _, c := range []struct {
		name     string
		v        viewer
		query    string
		when     time.Time
		playable map[int]playableFile
		want     []found
	}{
		{"by name first, then by program, accents aside", adult, "cafe", at.Add(time.Second), playable, []found{
			{"cafe-tv", ""}, {"late", "Cafe Closing"}, {"river", "Caf\u00e9 de Flore"}, {"mountain", "Caf\u00e9 Society"}, {"movies", "Caf\u00e9 Noir"}}},
		{"a program that has ended", adult, "cafe", at.Add(20 * time.Second), playable, []found{
			{"cafe-tv", ""}, {"river", "Caf\u00e9 de Flore"}, {"mountain", "Caf\u00e9 Society"}, {"movies", "Caf\u00e9 Noir"}}},
		{"a program above the ceiling, a file it may not play", limited, "cafe", at.Add(time.Second), map[int]playableFile{}, []found{
			{"cafe-tv", ""}, {"late", "Cafe Closing"}, {"river", "Caf\u00e9 de Flore"}}},
		{"every word of the search in the title", adult, "society cafe", at.Add(time.Second), playable, []found{{"mountain", "Caf\u00e9 Society"}}},
		{"a word in no title", adult, "flore noir", at.Add(time.Second), playable, nil},
	} {
		if got := search(c.v, c.query, c.when, c.playable); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestASnapshotReadsAgainOnlyWhatIsDue pins what a snapshot of what is on
// air reads again: of the same base, only the channels whose program has
// ended or whose next has begun; of another base, by channel id, those too
// and the channels the old one did not hold; with none, every channel.
func TestASnapshotReadsAgainOnlyWhatIsDue(t *testing.T) {
	at := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	base := &lineupBase{}
	ids := []string{"a", "b", "c", "d"}
	prev := newNowSnapshot(base, at, at, ids, []nowEntry{
		{title: "On", origin: ProgramOriginXMLTV, end: at.Add(time.Hour).UnixMicro(), change: at.Add(time.Hour).Unix()},
		{title: "Ending", origin: ProgramOriginXMLTV, end: at.Add(time.Minute).UnixMicro(), change: at.Add(time.Minute).Unix()},
		{change: at.Add(2 * time.Minute).Unix()}, // nothing now, a program at 20:02
		{},                                       // nothing known: not before the next whole read
	})
	later := at.Add(90 * time.Second)
	entries, places := due(prev, ids, later)
	if !slices.Equal(places, []int32{1}) || entries[0].title != "On" || entries[2].change == 0 {
		t.Errorf("the same base at 20:01:30: read again %v, kept %+v", places, entries)
	}
	if _, places := due(prev, ids, at.Add(3*time.Minute)); !slices.Equal(places, []int32{1, 2}) {
		t.Errorf("the same base at 20:03: read again %v, want b and c", places)
	}
	// Another base: d is gone, e is new, the rest keep their places by id.
	other := []string{"e", "c", "a"}
	entries, places = due(prev, other, later)
	if !slices.Equal(places, []int32{0}) || entries[2].title != "On" {
		t.Errorf("another base: read again %v, kept %+v", places, entries)
	}
	if _, places := due(nil, other, later); !slices.Equal(places, []int32{0, 1, 2}) {
		t.Errorf("no snapshot: read again %v, want every channel", places)
	}
}
