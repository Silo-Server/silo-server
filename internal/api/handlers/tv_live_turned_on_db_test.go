package handlers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// refreshProbe is a guide admin that records the guide sources a refresh
// is asked for.
type refreshProbe struct {
	livetv.GuideAdmin
	sources []string
}

func (r *refreshProbe) RefreshGuideSource(_ context.Context, id string) (livetv.Job, error) {
	r.sources = append(r.sources, id)
	return livetv.Job{ID: "job", State: livetv.JobQueued}, nil
}

// TestChannelsTurnedOnAskForTheirGuideDB pins the work for channels turned
// on: the refresh of the guide source they are mapped to is arranged, once.
func TestChannelsTurnedOnAskForTheirGuideDB(t *testing.T) {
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
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("turned-on-%d-", time.Now().UnixNano())
	source, channel := prefix+"source", prefix+"channel"
	store := epg.NewStore(pool, cipher)
	guideSource, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(prefix + "guide"), Enabled: new(true),
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, guideSource.ID)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_source_id, guide_channel_key, guide_match)
		VALUES ($1, $2, $1, 'On', $3, 'k', 'guide_id')`, channel, source, guideSource.ID); err != nil {
		t.Fatal(err)
	}
	guide := &TVLiveGuide{Store: store}
	probe := &refreshProbe{GuideAdmin: guide}
	var (
		later []func()
		now   = time.Now()
	)
	guide.Requests = &livetv.GuideRequests{
		Admin: func() livetv.GuideAdmin { return probe },
		Now:   func() time.Time { return now },
		After: func(_ time.Duration, run func()) { later = append(later, run) },
	}
	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{channel}})
	if len(later) != 1 {
		t.Fatalf("%d refreshes arranged; want one", len(later))
	}
	now = now.Add(livetv.GuideSettleMost)
	later[0]()
	if !slices.Equal(probe.sources, []string{guideSource.ID}) {
		t.Errorf("refreshes asked for %v; want the channel's guide source", probe.sources)
	}
}

// carryFixture is a live source and guide sources over a real database,
// for which guide sources channels turned on ask.
type carryFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *epg.Store
	prefix string
	source string
}

func newCarryFixture(t *testing.T) *carryFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	f := &carryFixture{t: t, pool: pool, store: epg.NewStore(pool, cipher), prefix: fmt.Sprintf("could-carry-%d-", time.Now().UnixNano())}
	f.source = f.prefix + "source"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.source)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, f.source) })
	return f
}

func (f *carryFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// guideSource adds a guide source; with keys, read once and listing them.
func (f *carryFixture) guideSource(name string, enabled bool, keys ...string) string {
	f.t.Helper()
	source, err := f.store.CreateGuideSource(context.Background(), livetv.GuideSourceEdit{Name: new(f.prefix + name), Enabled: new(enabled),
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, source.ID)
	})
	if keys != nil {
		f.exec(`UPDATE tv_epg_sources SET status = 'ok', last_refresh_at = now(), published_generation = config_generation WHERE id = $1`, source.ID)
		for _, key := range keys {
			f.exec(`INSERT INTO tv_epg_source_channels (epg_source_id, channel_key) VALUES ($1, $2)`, source.ID, key)
		}
	}
	return source.ID
}

// channel adds a live channel, mapped by guide id to guideSource or to none.
func (f *carryFixture) channel(name, guideID, guideSource string, enabled bool) string {
	f.t.Helper()
	id, match := f.prefix+name, "none"
	if guideSource != "" {
		match = "guide_id"
	}
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_id, guide_source_id, guide_channel_key, guide_match, enabled)
		VALUES ($1, $2, $1, $1, $3, NULLIF($4, ''), $3, $5, $6)`, id, f.source, guideID, guideSource, match, enabled)
	return id
}

// TestChannelsTurnedOnAskOnlyGuidesThatCouldCarryThemDB pins which guide
// sources channels turned on ask to refresh: a mapped channel asks its own;
// one no guide maps asks those that have not published their current
// address (never read, failed, or changed since), and, when it has a guide
// id, those whose last document listed it, in any case; one turned off
// again asks none; and a burst of channels turned on one after another is
// one request a source, once they stop coming.
func TestChannelsTurnedOnAskOnlyGuidesThatCouldCarryThemDB(t *testing.T) {
	f := newCarryFixture(t)
	ctx := context.Background()
	a := f.guideSource("a", true, "a.example")
	b := f.guideSource("b", true, "b.example")
	unread := f.guideSource("unread", true)
	off := f.guideSource("off", false, "b.example", "nowhere")
	// Read, but never published: its one refresh failed.
	failed := f.guideSource("failed", true)
	f.exec(`UPDATE tv_epg_sources SET status = 'failed', last_refresh_at = now() WHERE id = $1`, failed)
	// Read, but its address changed since: what it listed may be gone.
	moved := f.guideSource("moved", true, "elsewhere.example")
	f.exec(`UPDATE tv_epg_sources SET config_generation = published_generation + 1 WHERE id = $1`, moved)
	ours := []string{a, b, unread, off, failed, moved}
	notPublished := []string{unread, failed, moved}
	slices.Sort(notPublished)
	channel := f.channel
	store := f.store
	mappedA := channel("mapped-a", "a.example", a, true)
	wantsB := channel("wants-b", " B.Example ", "", true)
	plain := channel("plain", "", "", true)
	unknown := channel("unknown", "nowhere", "", true)
	offAgain := channel("off-again", "b.example", b, false)

	var (
		now   = time.Now()
		later []func()
	)
	guide := &TVLiveGuide{Store: store}
	probe := &refreshProbe{GuideAdmin: guide}
	guide.Requests = &livetv.GuideRequests{
		Admin: func() livetv.GuideAdmin { return probe },
		Now:   func() time.Time { return now },
		After: func(_ time.Duration, run func()) { later = append(later, run) },
	}
	settle := func() []string {
		t.Helper()
		for len(later) > 0 {
			now = now.Add(time.Minute)
			run := later[0]
			later = later[1:]
			run()
		}
		// Other tests' guide sources never read may be asked for too.
		var asked []string
		for _, id := range probe.sources {
			if slices.Contains(ours, id) {
				asked = append(asked, id)
			}
		}
		probe.sources = nil
		slices.Sort(asked)
		return asked
	}

	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{offAgain}})
	if asked := settle(); len(asked) != 0 {
		t.Errorf("a channel turned off again asked for %v; want none", asked)
	}
	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{plain}})
	if asked := settle(); !slices.Equal(asked, notPublished) {
		t.Errorf("a channel with no guide id asked for %v; want the guide sources not published as configured %v", asked, notPublished)
	}
	now = now.Add(livetv.GuideRequestFloor)
	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{mappedA}})
	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{wantsB, plain}})
	guide.ChannelsTurnedOn(ctx, livetv.TurnedOn{ChannelIDs: []string{unknown, mappedA}})
	if len(probe.sources) != 0 {
		t.Errorf("refreshes asked for while channels were still being turned on: %v", probe.sources)
	}
	want := []string{a, b, unread, failed, moved}
	slices.Sort(want)
	if asked := settle(); !slices.Equal(asked, want) {
		t.Errorf("a burst of channels turned on asked for %v; want %v, each once", asked, want)
	}
}

// TestDeletingABigGuideSourceIsOneCueDB pins the cue a guide source's
// deletion publishes: its channels' schedules changed, named one by one
// for a few, and as their live source in one cue when there are more than
// a cue names.
func TestDeletingABigGuideSourceIsOneCueDB(t *testing.T) {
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
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("guide-delete-%d-", time.Now().UnixNano())
	source := prefix + "source"
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	store := epg.NewStore(pool, cipher)
	hub := &recordingTVHub{}
	guide := &TVLiveGuide{Store: store,
		Events: tv.NewEvents(hub, tv.NewSettingsReader(&fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}))}
	deleteWith := func(name string, channels int) []publishedTVCue {
		t.Helper()
		created, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(prefix + name), Enabled: new(true),
			Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, created.ID) })
		if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_source_id, guide_channel_key, guide_match)
			SELECT $1 || n, $2, $1 || n, 'Channel', $3, 'k' || n, 'guide_id' FROM generate_series(1, $4) n`,
			prefix+name+"-", source, created.ID, channels); err != nil {
			t.Fatal(err)
		}
		hub.take()
		if err := guide.DeleteGuideSource(ctx, created.ID, created.Revision); err != nil {
			t.Fatal(err)
		}
		var cues []publishedTVCue
		for _, cue := range hub.take() {
			if cue.Event == tv.EventGuideChanged {
				cues = append(cues, cue)
			}
		}
		return cues
	}
	if cues := deleteWith("small", 2); len(cues) != 1 || len(cues[0].Schedule) != 2 || cues[0].ScheduleSources != nil {
		t.Errorf("deleting a guide source of two channels published %+v; want one cue naming both", cues)
	}
	if cues := deleteWith("big", tv.MaxCueIDs+1); len(cues) != 1 || !slices.Equal(cues[0].ScheduleSources, []string{source}) || cues[0].Schedule != nil {
		t.Errorf("deleting a guide source of %d channels published %d cues; want one naming their source", tv.MaxCueIDs+1, len(cues))
	}
}

// TestAChannelSetBackToAutomaticIsMatchedInEachGuideDB gives one guide more
// channels of the channel's very name than a match reads, and another guide
// one alone: the second still matches it.
func TestAChannelSetBackToAutomaticIsMatchedInEachGuideDB(t *testing.T) {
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
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("back-to-automatic-%d-", time.Now().UnixNano())
	source, channel, name := prefix+"source", prefix+"channel", prefix+"Harbor One"
	store := epg.NewStore(pool, cipher)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE starts_with(name, $1)`, prefix)
	})
	var alone string
	for _, guide := range []struct {
		name  string
		named int
	}{{"a", sameNameReads + 5}, {"b", 1}} {
		created, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(prefix + guide.name), Enabled: new(true),
			Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: guide.name + ".xml"}}})
		if err != nil {
			t.Fatal(err)
		}
		var channels []livetv.GuideChannel
		for i := range guide.named {
			channels = append(channels, livetv.GuideChannel{Key: fmt.Sprintf("%s-%d", guide.name, i), DisplayNames: []string{name}, Declarations: 1, Declared: []string{name}})
		}
		if err := store.ReplaceGuideChannels(ctx, created.ID, created.ConfigGeneration, channels); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordPublished(ctx, created.ID, created.ConfigGeneration, livetv.GuideStats{Channels: len(channels)}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); err != nil {
			t.Fatal(err)
		}
		alone = created.ID
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, source_name) VALUES ($1, $2, $1, $3, $3)`, channel, source, name); err != nil {
		t.Fatal(err)
	}
	matched, err := (&TVLiveGuide{Store: store}).matchNow(ctx, channel)
	if err != nil || matched == nil || matched.Guide.GuideSourceID != alone || matched.Guide.ChannelKey != "b-0" {
		t.Fatalf("matched = %+v, %v; want the one channel of its name in the second guide", matched, err)
	}
}

// TestAGuideWithNothingForTheChannelCostsNoLineupPassDB sets a channel back to
// automatic among many guides that know neither its id nor its name: none of
// them walks the lineup, which a server with hundreds of guides would do
// hundreds of times for one click.
func TestAGuideWithNothingForTheChannelCostsNoLineupPassDB(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dbtest.Own(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	store := epg.NewStore(pool, cipher)
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ('lineup', 'playlist', 'lineup')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, source_name, guide_id)
		SELECT 'ch-' || n, 'lineup', n, 'Harbor ' || n, 'Harbor ' || n, 'harbor.' || n FROM generate_series(1, 5000) n`); err != nil {
		t.Fatal(err)
	}
	guides := func(count int) {
		t.Helper()
		for i := range count {
			source, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(fmt.Sprintf("guide %d", i)), Enabled: new(true),
				Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, []livetv.GuideChannel{
				{Key: "meadow", DisplayNames: []string{"Meadow"}, Declarations: 1, Declared: []string{"Meadow"}}}); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordPublished(ctx, source.ID, source.ConfigGeneration, livetv.GuideStats{Channels: 1}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	allocated := func(work func()) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		work()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	match := func() uint64 {
		t.Helper()
		return allocated(func() {
			if matched, err := (&TVLiveGuide{Store: store}).matchNow(ctx, "ch-1"); err != nil || matched != nil {
				t.Fatalf("matched = %+v, %v; want nothing", matched, err)
			}
		})
	}
	lineup, err := store.Mappable(ctx)
	if err != nil || len(lineup) != 5000 {
		t.Fatalf("%d channels, %v", len(lineup), err)
	}
	pass := allocated(func() { livetv.MatchGuide("guide", lineup, nil) })
	guides(1)
	one := match()
	guides(8)
	nine := match()
	if more := max(nine, one) - one; more > 2*pass {
		t.Errorf("8 more guides without the channel allocated %d KiB more, and one pass over the lineup %d KiB", more>>10, pass>>10)
	}
}
