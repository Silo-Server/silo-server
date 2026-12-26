package handlers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// countingGuideRefresher counts the refreshes the guide part runs, and the
// forced ones among them.
type countingGuideRefresher struct {
	inner  livetv.GuideRefresher
	runs   atomic.Int32
	forced atomic.Int32
}

func (c *countingGuideRefresher) Refresh(ctx context.Context, id string, force bool) (livetv.PublishResult, error) {
	c.runs.Add(1)
	if force {
		c.forced.Add(1)
	}
	return c.inner.Refresh(ctx, id, force)
}

// recordingJobs is the job runner, keeping the id of every job started so
// a test can wait for them.
type recordingJobs struct {
	livetv.Jobs
	mu  sync.Mutex
	ids []string
}

func (r *recordingJobs) Start(kind livetv.JobKind, target string, work func(context.Context) (livetv.JobOutcome, error)) livetv.Job {
	job := r.Jobs.Start(kind, target, work)
	r.mu.Lock()
	r.ids = append(r.ids, job.ID)
	r.mu.Unlock()
	return job
}

// guideRequestFixture is the guide part over a real database with one
// enabled guide source, its document, and live channels to map by hand.
// Its requests' clock and timer are the test's.
type guideRequestFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	prefix    string
	guide     *TVLiveGuide
	refreshes *countingGuideRefresher
	jobs      *recordingJobs
	source    livetv.GuideSource
	now       time.Time
	mu        sync.Mutex
	later     []func()
}

//nolint:misspell // the format names a program's element "programme"
func newGuideRequestFixture(t *testing.T) *guideRequestFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{9}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	f := &guideRequestFixture{t: t, pool: pool, prefix: fmt.Sprintf("guide-req-%d-", time.Now().UnixNano()), now: time.Now()}
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.prefix+"source")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, f.prefix+"source")
	})

	dir := t.TempDir()
	hour := time.Now().UTC().Truncate(time.Hour)
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0"?><tv>`)
	for _, key := range []string{"one", "two", "three"} {
		fmt.Fprintf(&doc, `<channel id="%s.example"><display-name>Guide %s</display-name></channel>`, key, key)
		for i := range 3 {
			at := hour.Add(time.Duration(i) * time.Hour)
			fmt.Fprintf(&doc, `<programme start="%s +0000" stop="%s +0000" channel="%s.example"><title>%s %d</title></programme>`,
				at.Format("20060102150405"), at.Add(time.Hour).Format("20060102150405"), key, key, i)
		}
	}
	doc.WriteString(`</tv>`)
	if err := os.WriteFile(filepath.Join(dir, "guide.xml"), []byte(doc.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	store, publisher := epg.NewStore(pool, cipher), epg.NewPublisher(pool)
	name, on := f.prefix+"guide", true
	if f.source, err = store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &on,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, f.source.ID)
	})
	f.refreshes = &countingGuideRefresher{inner: &epg.Refresher{Store: store, Publisher: publisher, Parser: &epg.Parser{}, Reader: &epg.Opener{ImportDir: dir}}}
	runner := livetv.NewMemoryJobs(ctx)
	t.Cleanup(func() { _ = runner.Close(context.Background()) })
	f.jobs = &recordingJobs{Jobs: runner}
	f.guide = &TVLiveGuide{Store: store, Refresher: f.refreshes, Jobs: f.jobs}
	f.guide.Requests = &livetv.GuideRequests{
		Admin: func() livetv.GuideAdmin { return f.guide },
		Now:   func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now },
		After: func(_ time.Duration, run func()) { f.mu.Lock(); defer f.mu.Unlock(); f.later = append(f.later, run) },
	}
	return f
}

func (f *guideRequestFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *guideRequestFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// channel adds a live channel no guide id matches.
func (f *guideRequestFixture) channel(name string) string {
	f.t.Helper()
	id := f.prefix + name
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $2, $1, $3)`, id, f.prefix+"source", name)
	return id
}

// mapTo sets a channel's mapping as an administrator does, at its current
// revision.
func (f *guideRequestFixture) mapTo(channelID string, mapping livetv.GuideMapping) {
	f.t.Helper()
	var revision int64
	if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM tv_channels WHERE id = $1`, channelID).Scan(&revision); err != nil {
		f.t.Fatal(err)
	}
	mapping.Placeholder = -1
	if _, err := f.guide.SetChannelGuide(context.Background(), channelID, revision, mapping); err != nil {
		f.t.Fatalf("map %s: %v", channelID, err)
	}
}

func (f *guideRequestFixture) override(channelID, key string) {
	f.mapTo(channelID, livetv.GuideMapping{GuideSourceID: f.source.ID, ChannelKey: key, Match: livetv.GuideMatchOverride})
}

// settle waits until every job started so far has finished.
func (f *guideRequestFixture) settle() {
	f.t.Helper()
	f.jobs.mu.Lock()
	ids := append([]string(nil), f.jobs.ids...)
	f.jobs.mu.Unlock()
	deadline := time.After(20 * time.Second)
	for _, id := range ids {
		for {
			job, err := f.jobs.Get(id)
			if err != nil || job.FinishedAt != nil {
				break
			}
			select {
			case <-deadline:
				f.t.Fatalf("job %s is still %s", id, job.State)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func (f *guideRequestFixture) guideRows(channelID string) int {
	return f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv' AND end_at > now()`, channelID)
}

// The guide was published before a playlist imported this station without
// a guide id. Turning its source on must give it a chance to match by name.
func TestSourceActivationMatchesNewChannelsByNameDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	ctx := t.Context()
	if _, err := f.guide.RefreshGuideSource(ctx, f.source.ID); err != nil {
		t.Fatal(err)
	}
	f.settle()
	station := f.channel("Guide two")
	f.guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{Sources: []string{f.prefix + "source"}})
	f.mu.Lock()
	later := f.later
	f.now = f.now.Add(livetv.GuideSettleMost)
	f.mu.Unlock()
	for _, run := range later {
		run()
	}
	f.settle()
	if f.guideRows(station) == 0 {
		t.Error("new station has no programs after its source was turned on")
	}
}

// TestAHandMappingRefreshesItsGuideSourceDB maps a channel by hand: the
// guide source it names is refreshed, and the channel has its programs.
func TestAHandMappingRefreshesItsGuideSourceDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	channel := f.channel("by-hand")
	f.override(channel, "one.example")
	f.settle()
	if runs := f.refreshes.runs.Load(); runs != 1 {
		t.Errorf("%d refreshes after one hand mapping; want one", runs)
	}
	if n := f.guideRows(channel); n == 0 {
		t.Error("the channel mapped by hand has no programs after the refresh")
	}
}

// TestHandMappingsKeepTheRequestFloorDB maps three channels by hand in a
// row: one refresh runs at once, the other mappings wait for one more when
// the floor ends, and that one gives the later channels their programs.
func TestHandMappingsKeepTheRequestFloorDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	first, second, third := f.channel("first"), f.channel("second"), f.channel("third")
	f.override(first, "one.example")
	f.settle()
	f.override(second, "two.example")
	f.override(third, "three.example")
	f.settle()
	if runs := f.refreshes.runs.Load(); runs != 1 {
		t.Fatalf("%d refreshes for three hand mappings inside the floor; want one now", runs)
	}
	f.mu.Lock()
	later := f.later
	f.now = f.now.Add(livetv.GuideRequestFloor)
	f.mu.Unlock()
	if len(later) != 1 {
		t.Fatalf("%d refreshes kept for when the floor ends; want one for both later mappings", len(later))
	}
	later[0]()
	f.settle()
	if runs := f.refreshes.runs.Load(); runs != 2 {
		t.Errorf("%d refreshes once the floor ended; want two in all", runs)
	}
	for name, channel := range map[string]string{"second": second, "third": third} {
		if f.guideRows(channel) == 0 {
			t.Errorf("the %s channel has no programs after the refresh the floor kept", name)
		}
	}
}

// TestOffAndAutomaticClearAChannelAtOnceDB maps a channel by hand, then
// turns its guide off and later back to automatic: each time its programs
// from now on go at once, with no refresh needed; automatic asks every guide source for one, within the floor.
func TestOffAndAutomaticClearAChannelAtOnceDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	channel := f.channel("cleared")
	f.override(channel, "one.example")
	f.settle()
	if f.guideRows(channel) == 0 {
		t.Fatal("no programs to clear")
	}
	cleared := func(when string) {
		t.Helper()
		future := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'xmltv' AND start_at > now()`, channel)
		if future != 0 {
			t.Errorf("%s: %d guide programs ahead; want none", when, future)
		}
	}
	f.mapTo(channel, livetv.GuideMapping{Match: livetv.GuideMatchOff})
	cleared("off")
	runs := f.refreshes.runs.Load()
	f.settle()
	if f.refreshes.runs.Load() != runs {
		t.Error("turning a channel's guide off refreshed a guide source")
	}
	f.mu.Lock()
	f.now = f.now.Add(livetv.GuideRequestFloor)
	f.mu.Unlock()
	f.mapTo(channel, livetv.GuideMapping{Match: livetv.GuideMatchNone})
	cleared("automatic")
	f.settle()
	if f.refreshes.runs.Load() != runs+1 {
		t.Errorf("%d refreshes after setting the channel back to automatic; want one more", f.refreshes.runs.Load()-runs)
	}
}

// TestAutomaticMatchesAChannelAtOnceDB turns a channel's guide off and back
// to automatic: it is matched by its guide id, or else by its name, in the
// answer itself, from what the guide listed when it was last read; and a
// guide id unrelated channels share is refused as a refresh refuses it.
func TestAutomaticMatchesAChannelAtOnceDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	withID := func(name, guideID string) string {
		id := f.channel(name)
		f.exec(`UPDATE tv_channels SET guide_id = $2 WHERE id = $1`, id, guideID)
		return id
	}
	reader := f.channel("reader")
	byID, byName := withID("Anything", "ONE.example"), f.channel("Guide two")
	alpha, beta := withID("Harbor Weather", "three.example"), withID("Meadow Films", "three.example")
	// One refresh stores what the guide lists. No other runs within the floor.
	f.override(reader, "one.example")
	f.settle()
	runs := f.refreshes.runs.Load()
	for _, tc := range []struct {
		channel, key string
		match        livetv.GuideMatch
	}{
		{byID, "one.example", livetv.GuideMatchID},
		{byName, "two.example", livetv.GuideMatchName},
		{alpha, "three.example", livetv.GuideMatchSharedID},
		{beta, "three.example", livetv.GuideMatchSharedID},
		{f.channel("Nowhere"), "", livetv.GuideMatchNone},
	} {
		f.mapTo(tc.channel, livetv.GuideMapping{Match: livetv.GuideMatchOff})
		var revision int64
		if err := f.pool.QueryRow(context.Background(), `SELECT revision FROM tv_channels WHERE id = $1`, tc.channel).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		got, err := f.guide.SetChannelGuide(context.Background(), tc.channel, revision, livetv.GuideMapping{Match: livetv.GuideMatchNone, Placeholder: -1})
		if err != nil || got.Guide.Match != tc.match || got.Guide.ChannelKey != tc.key || tc.match != livetv.GuideMatchNone && got.Revision <= revision+1 {
			t.Errorf("%s back to automatic = %+v at revision %d, %v; want %s on %q", got.Name, got.Guide, got.Revision, err, tc.match, tc.key)
		}
	}
	if now := f.refreshes.runs.Load(); now != runs {
		t.Errorf("matching took %d guide refreshes; want none", now-runs)
	}
}

// Whether a channel shows time without a listing is part of the lineup every
// server keeps in memory: a change of it lets that lineup go everywhere, and
// a mapping that leaves it alone does not.
func TestShowingTimeWithoutAListingDropsCachedLineupsDB(t *testing.T) {
	f := newGuideRequestFixture(t)
	f.guide.Events = tv.NewEvents(evt.NewHub("guide-test", nil), tv.NewSettingsReader(&fakeServerSettingsStore{}))
	var drops []tv.CueDrop
	f.guide.Events.OnPublish(func(drop tv.CueDrop) { drops = append(drops, drop) })
	channel := f.channel("Guide one")
	for i, step := range []struct {
		placeholder time.Duration
		all         bool
	}{{0, true}, {-1, false}, {0, false}, {time.Hour, true}} {
		drops = nil
		revision := int64(f.count(`SELECT revision FROM tv_channels WHERE id = $1`, channel))
		if _, err := f.guide.SetChannelGuide(t.Context(), channel, revision, livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: step.placeholder}); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(drops, tv.DropAll) != step.all || !slices.Contains(drops, tv.DropAnswers) {
			t.Errorf("step %d, placeholder %v: drops %v; want the lineups dropped %t", i, step.placeholder, drops, step.all)
		}
	}
}
