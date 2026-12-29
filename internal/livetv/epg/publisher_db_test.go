package epg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

func titles(rows []stored) map[string]stored {
	out := map[string]stored{}
	for _, r := range rows {
		out[r.Title] = r
	}
	return out
}

// sameIDs reports a program whose id is not the one it had.
func sameIDs(t *testing.T, before, after map[string]stored) {
	t.Helper()
	for title, row := range after {
		if before[title].ID != row.ID {
			t.Errorf("%s changed id on a republication", title)
		}
	}
}

func (f *guideFixture) mapTo(channelID string, source livetv.GuideSource, key string) {
	f.t.Helper()
	if err := f.store.SetMappings(context.Background(), map[string]livetv.GuideMapping{
		channelID: {GuideSourceID: source.ID, ChannelKey: key, Match: livetv.GuideMatchID}}); err != nil {
		f.t.Fatal(err)
	}
}

// TestPublishKeepsProgramIDsDB pins a publication: programs are cut so none
// overlap, and a republication keeps every program's id, writes nothing when
// nothing changed, updates a changed program in place, deletes a future
// program the document dropped, keeps what aired and what is on air, and
// clears the rows an older server stored between programs.
func TestPublishKeepsProgramIDsDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	channel := f.channel("News", "news.example")
	source := f.guideSource("pub", "guide.xml")
	f.mapTo(channel, source, "news.example")
	hour := f.now.Truncate(time.Hour)
	aired := keyed("news.example", "aired", hour.Add(-2*time.Hour), 60)
	onAir := keyed("news.example", "on air", hour, 60)
	next := keyed("news.example", "next", hour.Add(time.Hour), 60)
	later := keyed("news.example", "later", hour.Add(150*time.Minute), 60)
	overlap := keyed("news.example", "overlap", hour.Add(180*time.Minute), 60)
	other := keyed("other.example", "not mapped", hour, 60)
	publish := func(programs ...livetv.GuideProgram) livetv.PublishResult {
		t.Helper()
		result, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(programs...))
		if err != nil {
			t.Fatalf("publish: %v", err)
		}
		return result
	}
	result := publish(aired, onAir, next, later, overlap, other)
	rows := f.rows(channel, hour.Add(-3*time.Hour))
	first := titles(rows)
	if result.Channels != 1 || result.Programs != 5 {
		t.Errorf("result = %+v", result)
	}
	if _, ok := first["not mapped"]; ok {
		t.Error("a program of an unmapped guide channel was published")
	}
	if got := first["later"]; !got.End.Equal(overlap.StartAt) {
		t.Errorf("later = %v; want it cut at the overlapping program's start", got)
	}

	calls := len(f.changed)
	again := publish(aired, onAir, next, later, overlap)
	if rerows := f.rows(channel, hour.Add(-3*time.Hour)); fmt.Sprint(rerows) != fmt.Sprint(rows) || again.Programs != 5 {
		t.Errorf("a republication of the same document changed rows:\n%v\n%v", rerows, rows)
	}
	sameIDs(t, first, titles(f.rows(channel, hour.Add(-3*time.Hour))))
	if len(f.changed) != calls {
		t.Errorf("a republication that changed nothing announced %v", f.changed[calls:])
	}

	renamed := next
	renamed.Title = "next, renamed"
	publish(renamed, overlap)
	now := titles(f.rows(channel, hour.Add(-3*time.Hour)))
	switch {
	case now["next, renamed"].ID != first["next"].ID:
		t.Error("a renamed program got a new id")
	case now["aired"].ID != first["aired"].ID || now["on air"].ID != first["on air"].ID:
		t.Error("a program that aired or is on air went when the document dropped it")
	case now["later"].ID != "":
		t.Error("a future program the document dropped is still there")
	case now["overlap"].ID != first["overlap"].ID:
		t.Error("the program after the dropped one changed id")
	}
	if len(f.changed) == calls || !strings.Contains(fmt.Sprint(f.changed[len(f.changed)-1]), channel) {
		t.Error("a publication that changed the channel did not announce it")
	}
	f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin) VALUES
		($1 || 'p1', $1, $2, $3, 'stored', 'placeholder'), ($1 || 'p2', $1, $3, $4, 'stored', 'placeholder')`,
		channel, next.EndAt, next.EndAt.Add(30*time.Minute), overlap.StartAt)
	publish(renamed, keyed("news.example", "filler", next.EndAt, 30), overlap)
	if got := f.rows(channel, next.EndAt); len(got) != 2 || got[0].Origin != "xmltv" || got[0].Title != "filler" || got[1].Title != "overlap" {
		t.Errorf("a program over stored placeholders: %v; want it and the next program alone", got)
	}
	f.noOverlaps(channel)
}

// TestPublishOverExpiredProgramsDB pins that rows past retention that the
// clean-up has not deleted yet never fail a publication: neither when a
// newer guide moves the end of one into the window, nor when an unchanged
// guide's overlap was cut there.
func TestPublishOverExpiredProgramsDB(t *testing.T) {
	const key = "news.example"
	start := time.Now().UTC().Truncate(time.Hour)
	next := keyed(key, "next", start.Add(2*time.Hour), 60)
	for name, c := range map[string]struct {
		before, after []livetv.GuideProgram
		want          string
		cues          int
	}{
		"a later end": {
			before: []livetv.GuideProgram{keyed(key, "long", start, 30), keyed(key, "dropped", start.Add(30*time.Minute), 30), next},
			after:  []livetv.GuideProgram{keyed(key, "long", start, 120), next},
			want:   "[long next]",
			cues:   1,
		},
		"an overlap": {
			before: []livetv.GuideProgram{keyed(key, "long", start, 120), keyed(key, "over", start.Add(time.Hour), 60), next},
			after:  []livetv.GuideProgram{keyed(key, "long", start, 120), keyed(key, "over", start.Add(time.Hour), 60), next},
			want:   "[over next]",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuideFixture(t)
			channel := f.channel("News", key)
			source := f.guideSource("expired", "guide.xml")
			f.mapTo(channel, source, key)
			publish := func(programs []livetv.GuideProgram) {
				t.Helper()
				if _, err := f.publisher.Publish(context.Background(), source.ID, source.ConfigGeneration, programsOf(programs...)); err != nil {
					t.Fatalf("publish: %v", err)
				}
			}
			f.now = start
			publish(c.before)
			// The rows to clear end exactly where the window starts.
			from := start.Add(time.Hour)
			f.now = from.Add(livetv.GuidePast)
			calls := len(f.changed)
			publish(c.after)
			if got := len(f.changed) - calls; got != c.cues {
				t.Errorf("the publication announced %d changes; want %d", got, c.cues)
			}
			var got []string
			for _, row := range f.rows(channel, from) {
				got = append(got, row.Title)
			}
			if fmt.Sprint(got) != c.want {
				t.Errorf("the window has %v; want %s", got, c.want)
			}
			f.noOverlaps(channel)
			calls = len(f.changed)
			publish(c.after)
			if len(f.changed) != calls {
				t.Errorf("a republication that changed nothing announced %v", f.changed[calls:])
			}
		})
	}
}

// noOverlaps reports rows of a channel that share a start or overlap.
func (f *guideFixture) noOverlaps(channel string) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM tv_epg_programs a JOIN tv_epg_programs b ON a.channel_id = b.channel_id AND a.id < b.id
		AND a.start_at < b.end_at AND b.start_at < a.end_at WHERE a.channel_id = $1`, channel); n != 0 {
		f.t.Errorf("%d pairs of rows overlap", n)
	}
}

// TestRepublishingNeverShowsAHoleDB reads a channel while its document is
// published again and again in two versions that move a program's start: at
// no moment does a reader see the time without a row, or with two.
func TestRepublishingNeverShowsAHoleDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	channel := f.channel("Sport", "sport.example")
	source := f.guideSource("swap", "guide.xml")
	f.mapTo(channel, source, "sport.example")
	f.publisher.Changed = nil
	hour := f.now.Truncate(time.Hour)
	versions := [][]livetv.GuideProgram{
		{keyed("sport.example", "a", hour, 60), keyed("sport.example", "x", hour.Add(time.Hour), 60)},
		{keyed("sport.example", "a", hour, 65), keyed("sport.example", "y", hour.Add(65*time.Minute), 55)},
	}
	probes := []time.Time{hour.Add(62 * time.Minute), hour.Add(90 * time.Minute)}
	// The channel has its guide before anyone reads it: a hole before the
	// first publication is no republication's.
	if _, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(versions[1]...)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var (
		wg   sync.WaitGroup
		bad  []string
		mu   sync.Mutex
		read int
	)
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			for _, at := range probes {
				var n int
				if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at <= $2 AND end_at > $2`, channel, at).Scan(&n); err != nil {
					return
				}
				mu.Lock()
				read++
				if n != 1 {
					bad = append(bad, fmt.Sprintf("%d rows at %s", n, at.Format("15:04")))
				}
				mu.Unlock()
			}
		}
	})
	for i := range 40 {
		if _, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(versions[i%2]...)); err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	wg.Wait()
	if len(bad) > 0 || read == 0 {
		t.Errorf("%d reads, of which these were wrong: %v", read, bad)
	}
}

// TestPublishFollowsTheMappingDB pins what a publication writes for whom: a
// generation the source no longer has writes nothing, two channels sharing
// a guide channel both get its programs, and a channel no longer mapped
// loses the source's programs from now on, keeping the one on air.
func TestPublishFollowsTheMappingDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	east, west := f.channel("East", "shared.example"), f.channel("West", "shared.example")
	source := f.guideSource("shared", "guide.xml")
	f.mapTo(east, source, "shared.example")
	f.mapTo(west, source, "shared.example")
	hour := f.now.Truncate(time.Hour)
	programs := []livetv.GuideProgram{keyed("shared.example", "now", hour, 60), keyed("shared.example", "soon", hour.Add(time.Hour), 60)}
	if _, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration+1, programsOf(programs...)); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a publication of another generation: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE epg_source_id = $1`, source.ID); n != 0 {
		t.Errorf("it wrote %d rows", n)
	}
	result, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(programs...))
	if err != nil || result.Channels != 2 {
		t.Fatalf("publish = %+v, %v", result, err)
	}
	for _, channel := range []string{east, west} {
		if got := titles(f.rows(channel, hour)); got["now"].Origin != "xmltv" || got["soon"].Origin != "xmltv" {
			t.Errorf("channel %s rows %v; want both programs of the shared guide channel", channel, got)
		}
	}
	// The document no longer names west's guide channel: the refresh's
	// matching unmaps it, from the mapping it read.
	if _, err := f.store.SetMatched(ctx, []livetv.MappableChannel{{ID: west, Current: mapped(f, west)}},
		map[string]livetv.GuideMapping{west: {Match: livetv.GuideMatchNone}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.publisher.Publish(ctx, source.ID, source.ConfigGeneration, programsOf(programs...)); err != nil {
		t.Fatal(err)
	}
	got := titles(f.rows(west, hour))
	if got["now"].Origin != "xmltv" || got["soon"].ID != "" {
		t.Errorf("unmapped channel rows %v; want the program on air kept and the next gone", f.rows(west, hour))
	}
}

// progress keeps a task's result.
type progress struct{ data json.RawMessage }

func (p *progress) Report(float64, string)             {}
func (p *progress) SetResultData(data json.RawMessage) { p.data = data }

var _ taskmanager.ProgressReporter = (*progress)(nil)

// TestPruneDB pins retention: rows that ended over 48 hours ago go and
// nothing newer, and every row an older server stored for time without a
// listing goes, whenever it ends; the task does nothing while live channels
// are off.
func TestPruneDB(t *testing.T) {
	// The sweep looks for such rows in the whole table.
	f := newGuideFixtureAt(t, dbtest.Own(t))
	ctx := context.Background()
	channel := f.channel("Weather", "")
	f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin)
		SELECT $1 || o.title || h, $1, $2::timestamptz + h * interval '1 hour' + o.late, $2::timestamptz + (h + 1) * interval '1 hour', o.title, o.title
		FROM generate_series(-50, 47) h, (VALUES ('xmltv', interval '0'), ('placeholder', interval '30 minutes')) o (title, late)`, channel, f.now.Truncate(time.Hour))
	left := func(origin string) int {
		return f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND origin = $2`, channel, origin)
	}
	task := &PruneTask{Publisher: f.publisher, Now: func() time.Time { return f.now }}
	if err := task.Execute(ctx, &progress{}); err != nil || left("xmltv") != 98 || left("placeholder") != 98 {
		t.Fatalf("the task with live channels off: %v, %d and %d rows left; want all of them", err, left("xmltv"), left("placeholder"))
	}
	task.Enabled = func(context.Context) (bool, error) { return true, nil }
	report := &progress{}
	if err := task.Execute(ctx, report); err != nil {
		t.Fatal(err)
	}
	if left("xmltv") != 96 || left("placeholder") != 0 || string(report.data) != `{"pruned":100}` {
		t.Errorf("%d programs and %d stored placeholders left, result %s; want 96, none and 100 pruned", left("xmltv"), left("placeholder"), report.data)
	}
}

// TestALargePublicationIsToldAsItsSourceDB pins that a publication changing
// more channels than one cue names tells viewers of their source once.
func TestALargePublicationIsToldAsItsSourceDB(t *testing.T) {
	f := newGuideFixture(t)
	source := f.guideSource("many", "guide.xml")
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_source_id, guide_channel_key, guide_match)
		SELECT $1 || n, $1, n, 'Many ' || n, $2, 'k', 'guide_id' FROM generate_series(1, 300) n`, f.sourceID, source.ID)
	var sources [][]string
	f.publisher.SourcesChanged = func(_ context.Context, ids []string) { sources = append(sources, ids) }
	if _, err := f.publisher.Publish(context.Background(), source.ID, source.ConfigGeneration, programsOf(keyed("k", "Show", f.now, 60))); err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || !slices.Equal(sources[0], []string{f.sourceID}) || len(f.changed) != 0 {
		t.Errorf("300 channels written: told sources %v and %d channel lists; want their source once", sources, len(f.changed))
	}
}
