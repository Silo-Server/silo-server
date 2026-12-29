package epg

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// hourlyDoc is a guide document that gives each channel (key to name) a
// program an hour, for hours from from.
//
//nolint:misspell // the format names a program's element "programme"
func hourlyDoc(from time.Time, hours int, channels map[string]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for key, name := range channels {
		fmt.Fprintf(&b, `<channel id="%s"><display-name>%s</display-name></channel>`+"\n", key, name)
	}
	for key := range channels {
		for i := range hours {
			start := from.Add(time.Duration(i) * time.Hour)
			fmt.Fprintf(&b, `<programme start="%s" stop="%s" channel="%s"><title>%s %s</title></programme>`+"\n",
				xmltvTime(start, "+0000"), xmltvTime(start.Add(time.Hour), "+0000"), key, key, start.Format("02 15h"))
		}
	}
	b.WriteString("</tv>\n")
	return b.String()
}

// missingFixture is a lineup matched every way a guide channel can be, with
// two days of listings, whose guide then leaves some of its channels out.
type missingFixture struct {
	*guideFixture
	hour      time.Time
	source    livetv.GuideSource
	refresher *Refresher
	channels  map[string]string
	document  map[string]string
}

func newMissingFixture(t *testing.T) *missingFixture {
	t.Helper()
	f := newGuideFixture(t)
	m := &missingFixture{guideFixture: f, hour: f.now.Truncate(time.Hour), refresher: f.refresher(),
		document: map[string]string{"always.example": "Always", "id.example": "Quill", "name.example": "Marrow", "pin.example": "Pinned one"}}
	m.source = f.guideSource("missing", "guide.xml")
	m.channels = map[string]string{
		"always": f.channel("Always", "always.example"), "id": f.channel("Quill", "id.example"),
		"name": f.channel("Marrow", ""), "pin": f.channel("Zephyr", ""),
	}
	f.exec(`UPDATE tv_channels SET guide_match = 'override', guide_source_id = $2, guide_channel_key = 'pin.example' WHERE id = $1`,
		m.channels["pin"], m.source.ID)
	m.refresh(0, 48)
	return m
}

// refresh publishes a document of hours of listings, without the keys left
// out, after hours of the clock.
func (m *missingFixture) refresh(after, hours int, without ...string) {
	m.t.Helper()
	m.now = m.now.Add(time.Duration(after) * time.Hour)
	document := map[string]string{}
	for key, name := range m.document {
		if !slices.Contains(without, key) {
			document[key] = name
		}
	}
	m.writeDoc("guide.xml", hourlyDoc(m.now.Truncate(time.Hour), hours, document))
	if _, err := m.refresher.RefreshReport(context.Background(), m.source.ID, false); err != nil {
		m.t.Fatalf("refresh: %v", err)
	}
}

// ahead is how many listings of the guide a channel has from now on.
func (m *missingFixture) ahead(channel string) int {
	return m.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv' AND start_at >= $2`, m.channels[channel], m.now)
}

var leftOut = []string{"id.example", "name.example", "pin.example"}

// TestGuideChannelMissingFromAFileKeepsListingsDB: a guide file that leaves
// a channel's guide channel out takes nothing from the channel, however it
// was matched, until three refreshes in a row over a day have left it out.
func TestGuideChannelMissingFromAFileKeepsListingsDB(t *testing.T) {
	m := newMissingFixture(t)
	for _, step := range []struct{ after, want int }{{12, 35}, {12, 23}, {12, 0}} {
		m.refresh(step.after, 48, leftOut...)
		for _, channel := range []string{"id", "name", "pin"} {
			if got := m.ahead(channel); got != step.want {
				t.Errorf("%s has %d listings ahead at %s; want %d", channel, got, m.now.Sub(m.hour), step.want)
			}
		}
		if got := m.ahead("always"); got != 47 {
			t.Errorf("the channel the file kept has %d listings ahead; want 47", got)
		}
	}
	if got := mapped(m.guideFixture, m.channels["pin"]).Match; got != livetv.GuideMatchOverride {
		t.Errorf("the override became %q", got)
	}
	if got := mapped(m.guideFixture, m.channels["id"]).Match; got != livetv.GuideMatchNone {
		t.Errorf("the channel matched by id is still %q after its listings were dropped", got)
	}
}

// TestGuideChannelThatReturnsReplacesKeptListingsDB: what a guide says once
// it lists the channel again is all there is, with nothing kept beside or
// under it, and the next time it is missing counts from the start.
func TestGuideChannelThatReturnsReplacesKeptListingsDB(t *testing.T) {
	m := newMissingFixture(t)
	m.refresh(12, 48, leftOut...)
	m.refresh(12, 5)
	for _, channel := range []string{"id", "name", "pin"} {
		if got := m.ahead(channel); got != 4 {
			t.Errorf("%s has %d listings ahead; want the returned file's 4", channel, got)
		}
	}
	m.refresh(1, 48, leftOut...)
	m.refresh(24, 48, leftOut...)
	if got := m.count(`SELECT misses FROM tv_channel_guide_misses WHERE channel_id = $1`, m.channels["id"]); got != 2 {
		t.Errorf("counted %d refreshes in a row; want the 2 since it returned", got)
	}
}

// TestAFailedPublicationCountsNoMissDB: a refresh that read its guide and
// could not publish it is tried again within minutes: the channels missing
// from that one document are not a step nearer to losing their listings.
func TestAFailedPublicationCountsNoMissDB(t *testing.T) {
	m := newMissingFixture(t)
	closed, err := pgxpool.New(context.Background(), m.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	m.document = map[string]string{"always.example": "Always"}
	m.writeDoc("guide.xml", hourlyDoc(m.hour, 48, m.document))
	m.refresher.Publisher = NewPublisher(closed)
	if _, err := m.refresher.RefreshReport(context.Background(), m.source.ID, false); FailureCode(err) != livetv.FailureStoreFailed {
		t.Fatalf("a publication that fails: %v", err)
	}
	if got := m.count(`SELECT count(*) FROM tv_channel_guide_misses WHERE channel_id = $1`, m.channels["id"]); got != 0 {
		t.Error("a refresh that published nothing counted as a miss")
	}
}

// TestCountingMissesWaitsForADeleteDB: a refresh that counts misses of
// channels being deleted, one of which it has counted before, waits for the
// delete. It must not hold that count, which the delete takes too.
func TestCountingMissesWaitsForADeleteDB(t *testing.T) {
	m := newMissingFixture(t)
	ctx := context.Background()
	m.refresh(1, 48, "id.example")
	source, err := m.store.GetGuideSource(ctx, m.source.ID)
	if err != nil {
		t.Fatal(err)
	}
	missing := []string{m.channels["id"], m.channels["name"]}
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = ANY($1) ORDER BY id FOR UPDATE`, missing); err != nil {
		t.Fatal(err)
	}
	recorded := make(chan error, 1)
	go func() {
		recorded <- m.store.RecordPublished(ctx, source.ID, source.ConfigGeneration, livetv.GuideStats{}, livetv.PublishResult{}, livetv.GuideEarly{}, missing)
	}()
	if !m.waitBlockedBy(pid, recorded) {
		t.Fatal("the count did not wait for the delete")
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_channels WHERE id = ANY($1)`, missing); err != nil {
		t.Fatalf("the delete: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-recorded; err != nil {
		t.Errorf("the count: %v", err)
	}
}

// movingLineup changes the lineup while each read of the guide is under way.
type movingLineup struct {
	GuideReader
	moves []func()
	reads int
}

func (l *movingLineup) Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	if l.reads < len(l.moves) {
		l.moves[l.reads]()
	}
	l.reads++
	return l.GuideReader.Open(ctx, cfg)
}

// TestALineupThatMovesDuringTheReadDB: a channel given another guide id
// while the guide is being read, whose programs were left out for it, gets
// them from a second read at once. When that one misses it as well, it keeps
// the listings it has rather than lose them.
func TestALineupThatMovesDuringTheReadDB(t *testing.T) {
	m := newMissingFixture(t)
	for _, key := range []string{"first.example", "second.example", "third.example"} {
		m.document[key] = "Other " + key
	}
	m.writeDoc("guide.xml", hourlyDoc(m.hour, 48, m.document))
	moveTo := func(key string) func() {
		return func() { m.exec(`UPDATE tv_channels SET guide_id = $2 WHERE id = $1`, m.channels["id"], key) }
	}
	for _, step := range []struct {
		to    []string
		shown string
	}{{[]string{"first.example"}, "first.example"}, {[]string{"second.example", "third.example"}, "first.example"}} {
		reader := &movingLineup{GuideReader: m.refresher.Reader}
		for _, key := range step.to {
			reader.moves = append(reader.moves, moveTo(key))
		}
		refresher := m.guideFixture.refresher()
		refresher.Reader = reader
		if _, err := refresher.RefreshReport(context.Background(), m.source.ID, false); err != nil {
			t.Fatal(err)
		}
		shown := m.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at >= $2 AND starts_with(title, $3)`,
			m.channels["id"], m.now, step.shown)
		if got := mapped(m.guideFixture, m.channels["id"]).ChannelKey; got != step.to[len(step.to)-1] || shown != 47 || reader.reads != 2 {
			t.Errorf("moved to %v: mapped to %q with %d listings of %s after %d reads", step.to, got, shown, step.shown, reader.reads)
		}
	}
}

// TestGuideChannelRenamedInTheFileDB: a guide channel under a new id is
// found by its name at once; one whose name changed a little keeps what the
// channel had and gives it nothing new.
func TestGuideChannelRenamedInTheFileDB(t *testing.T) {
	m := newMissingFixture(t)
	m.document = map[string]string{"always.example": "Always", "quill.new": "Quill", "name.example": "Marrow Two Hundred", "pin.example": "Pinned one"}
	m.refresh(12, 48)
	if got := mapped(m.guideFixture, m.channels["id"]); got.ChannelKey != "quill.new" || m.ahead("id") != 47 {
		t.Errorf("the renamed id: mapped %+v with %d ahead; want the new id's 47", got, m.ahead("id"))
	}
	if got := m.ahead("name"); got != 35 {
		t.Errorf("the renamed channel has %d ahead; want the 35 it had", got)
	}
}

// TestAdministratorsMatchDropsKeptListingsDB: kept listings go the moment
// an administrator maps the channel to another guide channel, one of the
// same guide included.
func TestAdministratorsMatchDropsKeptListingsDB(t *testing.T) {
	m := newMissingFixture(t)
	m.refresh(12, 48, leftOut...)
	m.exec(`UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, m.source.ID)
	revision := int64(m.count(`SELECT revision FROM tv_channels WHERE id = $1`, m.channels["id"]))
	_, err := m.store.SetChannelMapping(context.Background(), m.channels["id"], revision,
		livetv.GuideMapping{Match: livetv.GuideMatchOverride, GuideSourceID: m.source.ID, ChannelKey: "always.example", Placeholder: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.ahead("id"); got != 0 {
		t.Errorf("%d listings of the old match are left", got)
	}
}

// TestCoverageBeforeAPublicationDB: a guide source's coverage is the end of
// the last listing it gave each shown channel, one mapped elsewhere since
// included, whatever another guide gave the channel.
func TestCoverageBeforeAPublicationDB(t *testing.T) {
	f := newGuideFixture(t)
	guide, other := f.guideSource("covered", "guide.xml").ID, f.guideSource("other", "other.xml").ID
	hour := f.now.Truncate(time.Hour)
	list := func(channel, source string, startsIn ...int) {
		for _, in := range startsIn {
			start := hour.Add(time.Duration(in) * time.Hour)
			f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, epg_source_id)
				VALUES ($1, $2, $3, $4, 'Listing', 'xmltv', $5)`, fmt.Sprintf("%s-%d", channel, in), channel, start, start.Add(time.Hour), source)
		}
	}
	past := -int(livetv.GuidePast / time.Hour)
	want := map[string]time.Time{}
	for _, c := range []struct {
		name, mappedTo, set string
		guide, other        []int
		// ends is in how many hours the guide's coverage ends; 0 for none.
		ends int
	}{
		{name: "Mapped", mappedTo: guide, guide: []int{1, 5, 3}, ends: 6},
		{name: "Mapped beside another", mappedTo: guide, guide: []int{1}, other: []int{4}, ends: 2},
		{name: "Moved to another", mappedTo: other, guide: []int{1, 2}, other: []int{4}, ends: 3},
		{name: "Unmapped", guide: []int{1}, ends: 2},
		{name: "Past retention", mappedTo: guide, guide: []int{past - 1}},
		{name: "Moved past retention", mappedTo: other, guide: []int{past - 1}},
		{name: "Off", mappedTo: guide, set: "enabled = false", guide: []int{1}},
		{name: "Moved and absent", mappedTo: other, set: "present = false", guide: []int{1}},
	} {
		id := f.channel(c.name, "")
		if c.mappedTo != "" {
			f.exec(`UPDATE tv_channels SET guide_match = 'override', guide_source_id = $2, guide_channel_key = 'key' WHERE id = $1`, id, c.mappedTo)
		}
		if c.set != "" {
			f.exec(`UPDATE tv_channels SET `+c.set+` WHERE id = $1`, id)
		}
		list(id, guide, c.guide...)
		list(id, other, c.other...)
		if c.ends != 0 {
			want[id] = hour.Add(time.Duration(c.ends) * time.Hour)
		}
	}
	got, err := f.publisher.coveredBefore(context.Background(), guide, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.EqualFunc(got, want, time.Time.Equal) {
		t.Errorf("covered %v; want %v", got, want)
	}
}
