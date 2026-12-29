package epg

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestPruneAndAPublicationLoseNoProgramDB runs the clean-up of the rows an
// older server stored for time without a listing beside a publication that
// puts a program at such a row's start, each holding its writes open while
// the other runs: the program is there afterwards either way.
func TestPruneAndAPublicationLoseNoProgramDB(t *testing.T) {
	setup := func(t *testing.T) (f *guideFixture, channel, last string, source livetv.GuideSource, next time.Time) {
		f = newGuideFixture(t)
		channel, last = f.channel("Alpha", "a.example"), f.channel("Beta", "b.example")
		source = f.guideSource("race", "guide.xml")
		f.mapTo(channel, source, "a.example")
		f.mapTo(last, source, "b.example")
		next = f.now.Truncate(time.Hour).Add(time.Hour)
		f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin) VALUES ($1 || 'stored', $1, $2, $3, 'Alpha', 'placeholder')`,
			channel, next, next.Add(time.Hour))
		return f, channel, last, source, next
	}
	check := func(t *testing.T, f *guideFixture, channel string) {
		t.Helper()
		if rows := f.rows(channel, f.now); len(rows) != 1 || rows[0].Origin != "xmltv" || rows[0].Title != "real" {
			t.Errorf("the channel has %v; want the program alone", rows)
		}
	}
	publish := func(f *guideFixture, source livetv.GuideSource, next time.Time) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := f.publisher.Publish(context.Background(), source.ID, source.ConfigGeneration,
				programsOf(keyed("a.example", "real", next, 60), keyed("b.example", "real", next, 60)))
			done <- err
		}()
		return done
	}
	t.Run("the publication first", func(t *testing.T) {
		f, channel, last, source, next := setup(t)
		ctx := context.Background()
		// The publication stops on its last insert, its other writes made,
		// until the lock is let go.
		conn, err := f.pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		key := time.Now().UnixNano()
		name := fmt.Sprintf("epg_test_stop_%d", key)
		f.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF NEW.channel_id = '%s' THEN PERFORM pg_advisory_xact_lock(%d); END IF; RETURN NEW; END $$`, name, last, key))
		f.exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE INSERT ON tv_epg_programs FOR EACH ROW EXECUTE FUNCTION %s()`, name, name))
		t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), fmt.Sprintf(`DROP FUNCTION %s() CASCADE`, name)) })
		var pid int
		if err := conn.QueryRow(ctx, `SELECT pg_backend_pid() FROM (SELECT pg_advisory_lock($1)) held`, key).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		published := publish(f, source, next)
		if !f.waitBlockedBy(pid, published) {
			t.Fatal("the publication did not stop on its last insert")
		}
		pruned := make(chan error, 1)
		go func() { _, err := f.publisher.Prune(ctx, f.now); pruned <- err }()
		// The clean-up passes over what the publication holds, or waits.
		var pruneErr error
		waited := false
		select {
		case pruneErr = <-pruned:
		case <-time.After(300 * time.Millisecond):
			waited = true
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key); err != nil {
			t.Fatal(err)
		}
		if waited {
			pruneErr = <-pruned
		}
		if err := <-published; err != nil || pruneErr != nil {
			t.Fatalf("publish %v, prune %v", err, pruneErr)
		}
		check(t, f, channel)
	})
	t.Run("the clean-up first", func(t *testing.T) {
		f, channel, _, source, next := setup(t)
		ctx := context.Background()
		tx, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		var pid int
		if err := tx.QueryRow(ctx, `WITH gone AS (DELETE FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'placeholder') SELECT pg_backend_pid()`,
			channel).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		published := publish(f, source, next)
		if !f.waitBlockedBy(pid, published) {
			t.Fatal("the publication did not wait for the row being deleted")
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-published; err != nil {
			t.Fatal(err)
		}
		check(t, f, channel)
	})
}

// TestAReplacedGuideKeepsNothingOfTheOldDB: a guide read from another
// address, or another file, says what it says: a channel it does not have
// keeps no listing of the guide before it. A new name or interval is the
// same guide.
func TestAReplacedGuideKeepsNothingOfTheOldDB(t *testing.T) {
	m := newMissingFixture(t)
	ctx := context.Background()
	source, err := m.store.GetGuideSource(ctx, m.source.ID)
	if err != nil {
		t.Fatal(err)
	}
	interval := 6 * time.Hour
	if _, err := m.store.UpdateGuideSource(ctx, source.ID, source.Revision, livetv.GuideSourceEdit{Name: new(m.prefix + "renamed"), RefreshInterval: &interval}); err != nil {
		t.Fatal(err)
	}
	m.refresh(1, 48, leftOut...)
	if got := m.ahead("id"); got != 46 {
		t.Errorf("after a new name and interval the missing channel has %d listings ahead; want the 46 it had", got)
	}
	m.resave(m.source.ID, "new.xml")
	m.writeDoc("new.xml", hourlyDoc(m.now.Truncate(time.Hour), 48, map[string]string{"always.example": "Always"}))
	if _, err := m.refresher.RefreshReport(ctx, m.source.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, channel := range []string{"id", "name", "pin"} {
		if got := m.ahead(channel); got != 0 {
			t.Errorf("%s keeps %d listings of the guide that was replaced", channel, got)
		}
	}
	if got := m.ahead("always"); got != 47 {
		t.Errorf("the channel of the new guide has %d listings ahead; want 47", got)
	}
}

// TestAMissingGuideIDIsNotANamesakesDB: while a guide id is only missing
// from a file, another guide channel of the same name, another country's most
// often, is not taken for it; one the file lists for the first time is the
// id renamed (TestGuideChannelRenamedInTheFileDB).
func TestAMissingGuideIDIsNotANamesakesDB(t *testing.T) {
	f := newGuideFixture(t)
	channel, pinned := f.channel("QX Movies", "QxMovies.us"), f.channel("Zephyr", "")
	source := f.guideSource("namesake", "guide.xml")
	f.exec(`UPDATE tv_channels SET guide_match = 'override', guide_source_id = $2, guide_channel_key = 'QxMovies.us' WHERE id = $1`, pinned, source.ID)
	read := func(channels map[string]string) {
		t.Helper()
		f.writeDoc("guide.xml", hourlyDoc(f.now.Truncate(time.Hour), 48, channels))
		if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	full := map[string]string{"QxMovies.us": "QX Movies US", "QxMovies.ca": "QX Movies", "x.example": "X"}
	short := map[string]string{"QxMovies.ca": "QX Movies", "x.example": "X"}
	read(full)
	for step, want := range []string{"QxMovies.us", "QxMovies.us", "QxMovies.ca"} {
		f.now = f.now.Add(12 * time.Hour)
		read(short)
		if got := mapped(f, channel); got.ChannelKey != want {
			t.Errorf("missing %d times: mapped to %q; want %q", step+1, got.ChannelKey, want)
		}
	}
	if got := mapped(f, pinned); got.ChannelKey != "QxMovies.us" || got.Match != livetv.GuideMatchOverride {
		t.Errorf("an administrator's match became %+v", got)
	}
	f.now = f.now.Add(12 * time.Hour)
	read(full)
	if got := mapped(f, channel); got.ChannelKey != "QxMovies.us" {
		t.Errorf("listed again: mapped to %q", got.ChannelKey)
	}
}

// twoGuides reads documents of two guide sources in turn.
type twoGuides struct {
	*guideFixture
	source map[string]livetv.GuideSource
}

func newTwoGuides(t *testing.T) twoGuides {
	f := newGuideFixture(t)
	return twoGuides{f, map[string]livetv.GuideSource{"one": f.guideSource("one", "one.xml"), "two": f.guideSource("two", "two.xml")}}
}

// read refreshes a guide with two days of listings of channels (key to name).
func (f twoGuides) read(name string, channels map[string]string) {
	f.t.Helper()
	f.writeDoc(name+".xml", hourlyDoc(f.now.Truncate(time.Hour), 48, channels))
	if _, err := f.refresher().RefreshReport(context.Background(), f.source[name].ID, false); err != nil {
		f.t.Fatal(err)
	}
}

// has checks which guide a channel is mapped to, and that every listing it
// has ahead is that guide's.
func (f twoGuides) has(when, channel, name, key string) {
	f.t.Helper()
	got := mapped(f.guideFixture, channel)
	own := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at >= $2 AND epg_source_id = $3`, channel, f.now, f.source[name].ID)
	other := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at >= $2 AND epg_source_id <> $3`, channel, f.now, f.source[name].ID)
	if got.GuideSourceID != f.source[name].ID || got.ChannelKey != key || own == 0 || other != 0 {
		f.t.Errorf("%s: mapped %+v with %d listings of guide %s and %d of the other ahead; want %q of guide %s", when, got, own, name, other, key, name)
	}
}

// TestASecondGuideTakesAChannelTheFirstOnlyKeepsDB: a channel one guide has
// lost and another really has gets the other's programs at its next refresh,
// not once the first has given up on it. The first has it back as soon as
// it lists it again, however often it was short; not from an administrator.
func TestASecondGuideTakesAChannelTheFirstOnlyKeepsDB(t *testing.T) {
	f := newTwoGuides(t)
	channel, chosen := f.channel("Quill", "id.example"), f.channel("Marrow", "chosen.example")
	f.channel("Always", "always.example")
	both := map[string]string{"id.example": "Quill", "chosen.example": "Marrow"}
	always := map[string]string{"always.example": "Always"}
	full := map[string]string{"id.example": "Quill", "chosen.example": "Marrow", "always.example": "Always"}
	f.read("one", full)
	f.read("two", both)
	f.has("both have it", channel, "one", "id.example")
	f.now = f.now.Add(12 * time.Hour)
	f.read("one", always)
	f.has("no other guide has been read", channel, "one", "id.example")
	f.read("two", map[string]string{"other.example": "Other"})
	f.has("the second guide does not have it", channel, "one", "id.example")
	f.read("two", both)
	f.has("the second guide has it", channel, "two", "id.example")
	f.exec(`UPDATE tv_channels SET guide_match = 'override' WHERE id = $1`, chosen)
	for range 4 {
		f.now = f.now.Add(12 * time.Hour)
		f.read("one", always)
		f.read("two", both)
	}
	f.has("the first guide is still short", channel, "two", "id.example")
	f.read("one", full)
	f.has("the first guide has it again", channel, "one", "id.example")
	f.has("chosen by an administrator", chosen, "two", "chosen.example")
	f.read("two", both)
	f.has("the second guide is read after it", channel, "one", "id.example")
	f.noOverlaps(channel)
}

// TestASecondGuidesNamesakeTakesNothingDB: a channel the first guide only
// keeps is not matched by name in another, where the name is another
// country's station as often as not, until the first has given up on it.
func TestASecondGuidesNamesakeTakesNothingDB(t *testing.T) {
	f := newTwoGuides(t)
	channel := f.channel("QX Movies", "QxMovies.us")
	f.channel("Always", "always.example")
	full := map[string]string{"QxMovies.us": "QX Movies", "always.example": "Always"}
	short, namesake := map[string]string{"always.example": "Always"}, map[string]string{"QxMovies.ca": "QX Movies"}
	f.read("one", full)
	f.read("two", namesake)
	f.now = f.now.Add(12 * time.Hour)
	f.read("one", short)
	f.read("two", namesake)
	f.has("one short file", channel, "one", "QxMovies.us")
	f.now = f.now.Add(12 * time.Hour)
	f.read("one", full)
	f.read("two", namesake)
	f.has("listed again", channel, "one", "QxMovies.us")
	for range 3 {
		f.now = f.now.Add(12 * time.Hour)
		f.read("one", short)
		f.read("two", namesake)
	}
	f.has("given up on", channel, "two", "QxMovies.ca")
}

// TestAnUnchangedGuideIsReadEarlyOnceDB: a guide file that is the same when
// it is read early, a sixth of its channels having run out meanwhile, is
// read as planned from then on.
func TestAnUnchangedGuideIsReadEarlyOnceDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx, start := context.Background(), f.now
	short, long := map[string]string{}, map[string]string{}
	for i := range 24 {
		key, name := fmt.Sprintf("k%d.example", i), fmt.Sprintf("Station %d", i)
		f.channel(name, key)
		if i < 4 {
			short[key] = name
		} else {
			long[key] = name
		}
	}
	// The hour on air is the last that four of them have.
	hour := start.Truncate(time.Hour)
	_, rest, _ := strings.Cut(hourlyDoc(hour, 72, long), "<tv>\n")
	f.writeDoc("same.xml", strings.TrimSuffix(hourlyDoc(hour, 1, short), "</tv>\n")+rest)
	source := f.guideSource("same", "same.xml")
	var early []time.Duration
	for f.now.Before(start.Add(4 * 24 * time.Hour)) {
		if _, err := f.refresher().RefreshReport(ctx, source.ID, true); err != nil {
			t.Fatal(err)
		}
		// The store stamps a refresh with the database's clock.
		f.exec(`UPDATE tv_epg_sources SET last_refresh_at = $2 WHERE id = $1`, source.ID, f.now)
		s, err := f.store.GetGuideSource(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		next := f.now.Add(s.RefreshInterval)
		if s.EarlyRefreshAt != nil && s.EarlyRefreshAt.Before(next) {
			next = *s.EarlyRefreshAt
			early = append(early, next.Sub(start))
		}
		f.now = next
	}
	if len(early) != 1 || early[0] != source.RefreshInterval/2 {
		t.Errorf("read early at %v; want once, half an interval after the first read", early)
	}
}

// TestStoredTitlesLoseTheirRaisedMarksDB: programs an older server stored
// with a raised mark in their titles are put right by the next refresh, of a
// file that has not changed.
func TestStoredTitlesLoseTheirRaisedMarksDB(t *testing.T) {
	f := newTwoGuides(t)
	channel := f.channel("Quill", "id.example")
	doc := strings.ReplaceAll(hourlyDoc(f.now.Truncate(time.Hour), 4, map[string]string{"id.example": "Quill"}), "</title>", " ᴸᶦᵛᵉ</title>")
	f.writeDoc("one.xml", doc)
	read := func() {
		t.Helper()
		if _, err := f.refresher().RefreshReport(context.Background(), f.source["one"].ID, false); err != nil {
			t.Fatal(err)
		}
		if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND is_live AND title LIKE 'id.example __ __h'`, channel); n != 4 {
			t.Errorf("%d of 4 programs are marked live, with a title without the mark", n)
		}
	}
	read()
	f.exec(`UPDATE tv_epg_programs SET title = title || ' ᴸᶦᵛᵉ', is_live = false WHERE channel_id = $1`, channel)
	read()
}
