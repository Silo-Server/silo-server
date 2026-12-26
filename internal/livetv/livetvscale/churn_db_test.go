package livetvscale

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestDailyChurnWritesNoGuideRowsForAbsentChannelsDB runs two weeks of
// made-up daily churn (5 to 10 % of a source's channels leave a day, some
// come back, new ones arrive turned on) through the real store and guide
// refresh, with a guide that has programs for every channel there ever was,
// and prints the rows of tv_channels and tv_epg_programs each day. A channel
// its source no longer lists gets no row written after it left.
//
// It runs for the default removal window, 7 days, and for 0, and checks that
// every channel absent past its window is gone. It takes a few seconds: two
// weeks of refreshes, each with its guide's, twice.
func TestDailyChurnWritesNoGuideRowsForAbsentChannelsDB(t *testing.T) {
	for _, window := range []int{livetv.DefaultRemoveUnlistedAfterDays, 0} {
		t.Run(fmt.Sprintf("window %d days", window), func(t *testing.T) { churnFor(t, window) })
	}
}

func churnFor(t *testing.T, window int) {
	h := newHarness(t)
	ctx := context.Background()
	store := sourcestore.New(h.pool, h.cipher)
	publisher := h.publisher()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	publisher.Now = func() time.Time { return day }
	store.SetClock(func() time.Time { return day })
	const size = 400
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/list")}}}
	daily := 24 * time.Hour
	src, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(h.prefix + "churn"), Config: &config,
		RemoveUnlistedAfterDays: &window, RefreshInterval: &daily})
	if err != nil {
		t.Fatal(err)
	}
	on, mode := true, livetv.NewChannelsOn
	if src, err = store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: &on, NewChannels: &mode}); err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if len(args) == 0 {
			args = []any{src.ID}
		}
		if err := h.pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	absentRows := func() int {
		return count(`SELECT count(*) FROM tv_epg_programs p JOIN tv_channels c ON c.id = p.channel_id WHERE c.source_id = $1 AND NOT c.present`)
	}
	r := rand.New(rand.NewPCG(size, 26))
	listed, next := churnKeys(0, size), size
	guides := epg.NewStore(h.pool, h.cipher)
	guides.Now = publisher.Now
	guide, err := guides.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(h.prefix + "churn-guide"), Enabled: &on,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "churn.xml"}}})
	if err != nil {
		t.Fatal(err)
	}
	refresher := &epg.Refresher{Store: guides, Publisher: publisher, Parser: &epg.Parser{}, Reader: &epg.Opener{ImportDir: h.dir}, Now: publisher.Now}
	publishGuide := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.dir, "churn.xml"), churnGuide(churnKeys(0, next), day), 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := refresher.RefreshReport(ctx, guide.ID, false)
		if err != nil || report.Published.Channels != len(listed) {
			t.Fatalf("the guide fed %d channels of the %d listed, %v", report.Published.Channels, len(listed), err)
		}
	}
	// refresh answers how many guide rows the guide's refresh after it wrote
	// for channels absent by then.
	refresh := func() int {
		t.Helper()
		_, _, err := store.ApplyLineupReturning(ctx, src.ID, src.ConfigGeneration, churnLineup(listed), false)
		if err != nil {
			t.Fatal(err)
		}
		before := absentRows()
		publishGuide()
		written := absentRows() - before
		// The scheduled pass lets go of what ended before GuidePast.
		if _, err := publisher.Prune(ctx, day); err != nil {
			t.Fatal(err)
		}
		return written
	}
	var gone []string
	refresh()
	t.Logf("| day | channels | absent | absent and on | guide rows | rows written that day for channels absent by then |")
	for d := 1; d <= 14; d++ {
		day = day.Add(24 * time.Hour)
		// A day passes for the removal window too, which counts on the
		// database's clock: the last refresh ran a day ago.
		if _, err := h.pool.Exec(ctx, `UPDATE tv_sources SET removal_clock_at = removal_clock_at - interval '1 day' WHERE id = $1`,
			src.ID); err != nil {
			t.Fatal(err)
		}
		churn := size * (5 + r.IntN(6)) / 100
		r.Shuffle(len(listed), func(i, j int) { listed[i], listed[j] = listed[j], listed[i] })
		goneToday := slices.Clone(listed[:churn])
		listed = listed[churn:]
		back := min(len(gone), churn/2)
		listed = append(listed, gone[:back]...)
		gone = append(gone[back:], goneToday...)
		listed = append(listed, churnKeys(next, churn-back)...)
		next += churn - back
		late := refresh()
		t.Logf("| %d | %d | %d | %d | %d | %d |", d,
			count(`SELECT count(*) FROM tv_channels WHERE source_id = $1`),
			count(`SELECT count(*) FROM tv_channels WHERE source_id = $1 AND NOT present`),
			count(`SELECT count(*) FROM tv_channels WHERE source_id = $1 AND NOT present AND enabled`),
			count(`SELECT count(*) FROM tv_epg_programs p JOIN tv_channels c ON c.id = p.channel_id WHERE c.source_id = $1`),
			late)
		if late != 0 {
			t.Errorf("day %d: %d guide rows written for channels after their source stopped listing them", d, late)
		}
		if past := count(`SELECT count(*) FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id
			WHERE c.source_id = $1 AND NOT c.present AND COALESCE(c.absent_clock, 0) <= s.removal_clock - $2::bigint * 86400`,
			src.ID, window); past != 0 {
			t.Errorf("day %d: %d channels kept past the %d-day window", d, past, window)
		}
	}
}

// churnKeys are n made-up channel keys from from on.
func churnKeys(from, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("ch-%05d", from+i)
	}
	return out
}

// churnGuide is a guide that names each of keys and gives it a program all day.
//
//nolint:misspell // the format names a program's element "programme"
func churnGuide(keys []string, day time.Time) []byte {
	const format = "20060102150405 +0000"
	doc := []byte("<tv>")
	for _, k := range keys {
		doc = fmt.Appendf(doc, `<channel id="%s.example"><display-name>%s</display-name></channel>`+
			`<programme channel="%s.example" start="%s" stop="%s"><title>Show</title></programme>`,
			k, k, k, day.Format(format), day.Add(24*time.Hour).Format(format))
	}
	return append(doc, "</tv>"...)
}

// churnLineup lists keys as channels of a made-up playlist source.
func churnLineup(listed []string) livetv.Lineup {
	var l livetv.Lineup
	for _, k := range listed {
		l.Channels = append(l.Channels, livetv.LineupChannel{Key: "id:" + k, KeyMethod: livetv.KeyChannelID, Name: k,
			Locator: livetv.NewSecret("http://media.example/" + k + ".ts")})
	}
	return l
}
