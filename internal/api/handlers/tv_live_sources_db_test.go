package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// liveSourcesFixture is the admin source service over the real store and a
// fake adapter, with a stub hub that records which channels it was told to
// end.
type liveSourcesFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *sourcestore.Store
	adapter *livetvfake.Adapter
	parts   *livetv.Parts
	admin   *LiveSourceAdmin
	hub     *recordingHub
	live    bool
	prefix  string
}

func newLiveSourcesFixture(t *testing.T) *liveSourcesFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New([]byte(strings.Repeat("s", 32)))
	if err != nil {
		t.Fatal(err)
	}
	f := &liveSourcesFixture{t: t, pool: pool, store: sourcestore.New(pool, cipher), hub: &recordingHub{}, live: true,
		prefix: fmt.Sprintf("live-sources-%d-", time.Now().UnixNano())}
	f.adapter = &livetvfake.Adapter{SourceKind: tv.SourceKindPlaylist, Channels: []livetv.LineupChannel{
		{Key: "id:1", KeyMethod: livetv.KeyChannelID, Name: "One", Locator: livetv.NewSecret("http://h.example/1.ts")},
		{Key: "id:2", KeyMethod: livetv.KeyChannelID, Name: "Two", Locator: livetv.NewSecret("http://h.example/2.ts")},
	}}
	jobs := livetv.NewMemoryJobs(context.Background())
	t.Cleanup(func() { _ = jobs.Close(context.Background()) })
	f.parts = &livetv.Parts{Adapters: ingest.Adapters{tv.SourceKindPlaylist: f.adapter, tv.SourceKindTuner: f.adapter}, Discoverer: f.adapter,
		Jobs: jobs, Hub: f.hub, LiveEnabled: func(context.Context) (bool, error) { return f.live, nil }}
	f.admin = NewLiveSourceAdmin(f.store, f.parts, nil)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE starts_with(name, $1)`, f.prefix)
	})
	return f
}

func (f *liveSourcesFixture) source(name string, edit livetv.SourceEdit) livetv.Source {
	f.t.Helper()
	edit.Name = new(f.prefix + name)
	if edit.Config == nil {
		edit.Config = &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: name + ".txt"}}}
	}
	src, err := f.admin.CreateSource(context.Background(), tv.SourceKindPlaylist, edit)
	if err != nil {
		f.t.Fatalf("create %s: %v", name, err)
	}
	return src
}

func (f *liveSourcesFixture) refresh(id string) livetv.Job {
	f.t.Helper()
	job, err := f.admin.RefreshSource(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.wait(job)
}

// A channel found unplayable stays closed for a day. An administrator who
// refreshes its source by hand has it tried again, also when the source cannot
// be read just then, and viewers' lists are told; the scheduled refresh leaves
// the finding. The source's own word on a channel stays.
func TestARefreshByHandLiftsTheMarksDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	src := f.source("marks", livetv.SourceEdit{Enabled: new(true)})
	f.adapter.Channels[1].Unsupported = livetv.UnsupportedSource
	f.refresh(src.ID)
	channels, err := f.store.ListSourceChannels(ctx, src.ID)
	if err != nil || len(channels) != 2 {
		t.Fatalf("%d channels, %v", len(channels), err)
	}
	slices.SortFunc(channels, func(a, b livetv.SourceChannel) int { return strings.Compare(a.Name, b.Name) })
	marked := func(c livetv.SourceChannel) bool {
		_, ok, err := f.store.Unplayable(ctx, c.ID, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	found, declared := channels[0], channels[1]
	mark := livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", Since: time.Now()}
	task := NewLiveSourceRefreshTask(f.admin)
	for name, refresh := range map[string]func(context.Context, string) (livetv.Job, error){
		"plain": f.admin.RefreshSource, "forced": f.admin.ForceRefreshSource} {
		if err := f.store.MarkUnplayable(ctx, found.ID, mark); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET last_refresh_at = now() - interval '40 days' WHERE id = $1`, src.ID); err != nil {
			t.Fatal(err)
		}
		if due, err := task.Due(ctx, true); err != nil || !slices.Contains(due, src.ID) {
			t.Fatalf("the source is not due: %v, %v", due, err)
		}
		if err := task.Execute(ctx, &resultData{}); err != nil || !marked(found) {
			t.Fatalf("%s: after a scheduled refresh: %v, marked %v", name, err, marked(found))
		}
		f.adapter.LineupErr = livetv.ErrUpstreamUnavailable
		var cued []string
		f.store.ChannelsChanged = func(_ context.Context, ids []string) { cued = append(cued, ids...) }
		job, err := refresh(ctx, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.wait(job)
		f.adapter.LineupErr = nil
		if marked(found) || !slices.Contains(cued, found.ID) || !marked(declared) {
			t.Errorf("%s refresh by hand: marked %v, told of %v; the source's own word holds %v", name, marked(found), cued, marked(declared))
		}
	}
}

// recordingHub is a hub with ingests to end and nothing else.
type recordingHub struct {
	livetv.Hub
	mu      sync.Mutex
	ingests []livetv.IngestStatus
	ended   []string
}

func (h *recordingHub) Ingests() []livetv.IngestStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ingests)
}

func (h *recordingHub) EndChannel(_ context.Context, channelID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = append(h.ended, channelID)
	return nil
}

type resultData struct{ data json.RawMessage }

func (r *resultData) Report(float64, string)          {}
func (r *resultData) SetResultData(d json.RawMessage) { r.data = d }

// The scheduled refresh runs the sources whose interval has passed and the
// ones whose channels lost their addresses, as at start after a restore,
// and nothing while live channels are off.
func TestLiveSourceRefreshTaskPicksItsSourcesDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	never := f.source("never", livetv.SourceEdit{Enabled: new(true)})
	recent := f.source("recent", livetv.SourceEdit{Enabled: new(true)})
	restored := f.source("restored", livetv.SourceEdit{Enabled: new(true), RefreshInterval: new(time.Duration(0))})
	manual := f.source("manual", livetv.SourceEdit{Enabled: new(true), RefreshInterval: new(time.Duration(0))})
	off := f.source("off", livetv.SourceEdit{})
	for _, src := range []livetv.Source{recent, restored, manual} {
		if job := f.refresh(src.ID); job.State != livetv.JobSucceeded {
			t.Fatalf("refresh %+v", job)
		}
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, restored.ID); err != nil {
		t.Fatal(err)
	}
	task := NewLiveSourceRefreshTask(f.admin)
	mineOf := func(due []string) []string {
		out := slices.DeleteFunc(due, func(id string) bool {
			return !slices.Contains([]string{never.ID, recent.ID, restored.ID, manual.ID, off.ID}, id)
		})
		slices.Sort(out)
		return out
	}
	due, err := task.Due(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{never.ID, restored.ID}
	slices.Sort(want)
	if got := mineOf(due); !slices.Equal(got, want) {
		t.Errorf("due with live channels on %v, want the never-refreshed and the restored source", got)
	}

	// With live channels off, a restored source's addresses come back all
	// the same, so turning them on later finds every channel playable; no
	// scheduled refresh runs.
	f.live = false
	if run, _ := task.ShouldRun(ctx); !run {
		t.Errorf("a firing with a restored source waiting does not run while live channels are off")
	}
	progress := &resultData{}
	if err := task.Execute(ctx, progress); err != nil {
		t.Fatal(err)
	}
	if missing, _ := f.store.MissingLocators(ctx); slices.Contains(missing, restored.ID) {
		t.Errorf("the restored source's addresses are back after a run: %v", missing)
	}
	if src, _ := f.store.GetSource(ctx, never.ID); src.Status != livetv.SourceNeverRefreshed {
		t.Errorf("a scheduled refresh ran while live channels were off: %+v", src)
	}
	if run, _ := task.ShouldRun(ctx); run {
		t.Errorf("a firing runs while live channels are off and nothing waits for a restore")
	}

	f.live = true
	if err := task.Execute(ctx, progress); err != nil {
		t.Fatal(err)
	}
	if src, _ := f.store.GetSource(ctx, never.ID); src.Status != livetv.SourceOK {
		t.Errorf("the due source was refreshed: %+v", src)
	}
	var counts map[string]int
	if json.Unmarshal(progress.data, &counts) != nil || counts["sources_refreshed"] < 1 {
		t.Errorf("result data %s", progress.data)
	}

	// At shutdown the job runner takes no more work: nothing was refreshed.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET last_refresh_at = NULL WHERE id = $1`, never.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.parts.Jobs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	clear(counts)
	if err := task.Execute(ctx, progress); err != nil || json.Unmarshal(progress.data, &counts) != nil ||
		counts["sources_refreshed"] != 0 || counts["sources_failed"] < 1 {
		t.Errorf("a run once the job runner is closed: %v, %s", err, progress.data)
	}
}

// Replacing a source's address or turning it off ends its streams; a
// rename does not.
func TestLiveSourceAdminEndsStreamsDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	src := f.source("streams", livetv.SourceEdit{Enabled: new(true)})
	f.refresh(src.ID)
	f.hub.ingests = []livetv.IngestStatus{{SourceID: src.ID, ChannelID: "c-1"}, {SourceID: "another", ChannelID: "c-9"}}

	src, err := f.admin.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Name: new(f.prefix + "renamed")})
	if err != nil || len(f.hub.ended) != 0 {
		t.Fatalf("a rename ended %v (%v)", f.hub.ended, err)
	}
	// Viewers' lineups and guides follow a source turned off or deleted.
	var cued, sources []string
	f.admin.channelsChanged = func(_ context.Context, ids ...string) { cued = append(cued, ids...) }
	f.admin.sourceChanged = func(_ context.Context, ids ...string) { sources = append(sources, ids...) }
	// Guides follow what a source infers of their programs, off and on again.
	for _, infer := range []bool{false, true} {
		src, err = f.admin.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{InferProgramKinds: new(infer)})
		if err != nil || src.InferProgramKinds != infer || !slices.Equal(sources, []string{src.ID}) || len(f.hub.ended) != 0 {
			t.Errorf("inferring kinds set to %v: %v, cued %v, ended %v (%v); want the source cued and no stream ended", infer, src.InferProgramKinds, sources, f.hub.ended, err)
		}
		sources = nil
	}
	src, err = f.admin.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: new(false)})
	if err != nil || !slices.Equal(f.hub.ended, []string{"c-1"}) {
		t.Fatalf("turning the source off ended %v (%v)", f.hub.ended, err)
	}
	// One cue names the source, however many channels it has.
	if !slices.Equal(sources, []string{src.ID}) || len(cued) != 0 {
		t.Errorf("turning the source off cued sources %v and %d channels; want the source once", sources, len(cued))
	}
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "other.txt"}}}
	if src, err = f.admin.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Config: &config}); err != nil || len(f.hub.ended) != 2 {
		t.Fatalf("a new address ended %v (%v)", f.hub.ended, err)
	}
	cued = nil
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	if err := f.admin.DeleteSource(ctx, src.ID, src.Revision); err != nil || len(f.hub.ended) != 3 {
		t.Fatalf("a delete ended %v (%v)", f.hub.ended, err)
	}
	if len(cued) != len(channels) {
		t.Errorf("a delete cued %d of the source's %d channels to viewers", len(cued), len(channels))
	}

	if _, err := f.admin.RefreshSource(ctx, "no-such-source"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a refresh of no source: %v", err)
	}
}

// A tuner added by its discovered id gets the address discovery found it
// at; a device another source has is refused, and discovery marks it.
func TestLiveSourceAdminResolvesTunersDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	device := fmt.Sprintf("D%d", time.Now().UnixNano()%1e8)
	f.adapter.Tuners = []livetv.DiscoveredTuner{{DeviceID: device, Model: "TUNER-2", TunerCount: 2, BaseURL: livetv.NewSecret("http://192.168.1.40")}}
	f.adapter.Capacity = 2
	src, err := f.admin.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + "tuner"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{DeviceID: device}}})
	if err != nil {
		t.Fatal(err)
	}
	config, _, err := f.store.Config(ctx, src.ID)
	if err != nil || config.Tuner.BaseURL.Reveal() != "http://192.168.1.40" {
		t.Fatalf("the tuner's address %v (%v)", config.Tuner, err)
	}
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, livetv.Lineup{DeviceID: device, Capacity: 2,
		Channels: []livetv.LineupChannel{{Key: "2.1", KeyMethod: livetv.KeyTuner, Name: "KTWO", Locator: livetv.NewSecret("http://192.168.1.40/auto/v2.1")}}}); err != nil {
		t.Fatal(err)
	}
	_, err = f.admin.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + "again"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{DeviceID: device}}})
	if !errors.Is(err, livetv.ErrDeviceInUse) {
		t.Errorf("a second source for the device: %v", err)
	}
	var field *livetv.FieldError
	found, err := f.admin.DiscoverTuners(ctx)
	if err != nil || len(found) != 1 || found[0].AlreadyAdded != src.ID {
		t.Errorf("discovery %+v (%v)", found, err)
	}
	if _, err := f.admin.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + "unknown"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{DeviceID: "NOSUCH"}}}); !errors.As(err, &field) {
		t.Errorf("a device discovery did not find: %v", err)
	}
}

// A lineup the source gave and the store could not keep is store_failed,
// recorded on the source, not unreachable.
func TestLiveSourceRefreshThatCannotBeStoredDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	src := f.source("unstorable", livetv.SourceEdit{})
	// A name PostgreSQL refuses: not UTF-8.
	f.adapter.Channels = []livetv.LineupChannel{{Key: "id:1", KeyMethod: livetv.KeyChannelID, Name: "\xff\xfe", Locator: livetv.NewSecret("http://h.example/1.ts")}}
	job := f.refresh(src.ID)
	if job.State != livetv.JobFailed || job.FailureCode != livetv.FailureStoreFailed {
		t.Errorf("job %+v, want failed with %s", job, livetv.FailureStoreFailed)
	}
	if got, _ := f.store.GetSource(context.Background(), src.ID); got.Status != livetv.SourceFailed || got.StatusCode != livetv.FailureStoreFailed {
		t.Errorf("source %s %s", got.Status, got.StatusCode)
	}
}

// guideStub is a guide service with one guide source turned on, which
// counts the refreshes asked of it.
type guideStub struct {
	livetv.GuideAdmin
	mu        sync.Mutex
	refreshes int
	scope     livetv.GuideScope
}

func (g *guideStub) ListGuideSources(context.Context) ([]livetv.GuideSource, error) {
	return []livetv.GuideSource{{ID: "guide-1", Enabled: true, Scope: g.scope}}, nil
}

func (g *guideStub) GetGuideSource(context.Context, string) (livetv.GuideSource, error) {
	return livetv.GuideSource{ID: "guide-1", Enabled: true}, nil
}

func (g *guideStub) RefreshGuideSource(context.Context, string) (livetv.Job, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refreshes++
	return livetv.Job{}, nil
}

func (g *guideStub) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refreshes
}

// A refresh that added a channel, or brought an absent one back, asks the
// guide to read its documents again; one that only
// updated or found nothing new does not. A guide limited to other live sources
// is asked only for a channel an administrator gave it.
func TestARefreshThatAddsChannelsAsksForTheGuideDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	guide := &guideStub{}
	now := time.Now()
	f.parts.GuideRequests = &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return guide }, Now: func() time.Time { return now },
		After: func(time.Duration, func()) {}}
	off := f.source("guide-off", livetv.SourceEdit{})
	f.refresh(off.ID)
	if guide.count() != 0 {
		t.Fatalf("a refresh of a source that is off asked %d guide refreshes, want none", guide.count())
	}
	src := f.source("guide", livetv.SourceEdit{Enabled: new(true)})
	f.refresh(src.ID)
	if guide.count() != 1 {
		t.Fatalf("a refresh that added channels asked %d guide refreshes, want 1", guide.count())
	}
	now = now.Add(livetv.GuideRequestFloor + time.Minute)
	f.refresh(src.ID)
	if guide.count() != 1 {
		t.Errorf("a refresh that found nothing new asked a guide refresh")
	}
	one := f.adapter.Channels
	leaveAndReturn := func() {
		f.adapter.Channels = one[1:]
		f.refresh(src.ID)
		now = now.Add(livetv.GuideRequestFloor + time.Minute)
		f.adapter.Channels = one
		f.refresh(src.ID)
	}
	leaveAndReturn()
	if guide.count() != 2 {
		t.Errorf("a refresh that brought a channel back: %d guide refreshes, want 2", guide.count())
	}
	guide.scope = livetv.GuideScope{Limited: true, SourceIDs: []string{off.ID}}
	leaveAndReturn()
	if guide.count() != 2 {
		t.Errorf("a channel that came back asked a guide limited to another source")
	}
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO tv_epg_sources (id, name) VALUES ('guide-1', $1)`, f.prefix+"guide"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = 'guide-1'`) })
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true, guide_match = 'override', guide_source_id = 'guide-1', guide_channel_key = 'one'
		WHERE source_id = $1 AND source_channel_id = 'id:1'`, src.ID); err != nil {
		t.Fatal(err)
	}
	leaveAndReturn()
	if guide.count() != 3 {
		t.Errorf("a channel that came back with that guide chosen by hand: %d guide refreshes, want 3", guide.count())
	}
}

// A held refresh is a job that succeeded and says what it held: what the
// source has, what it read, what would go and what would be new. A forced
// refresh is a forced job that applies it.
func TestAHeldRefreshIsAJobThatSaysSoDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	src := f.source("held", livetv.SourceEdit{})
	f.adapter.Channels = numberedChannels(200)
	if job := f.refresh(src.ID); job.State != livetv.JobSucceeded {
		t.Fatalf("first refresh %+v", job)
	}
	f.adapter.Channels = numberedChannels(20)
	job := f.refresh(src.ID)
	if job.State != livetv.JobSucceeded || job.Held == nil || job.Held.Code != livetv.HeldShrank || job.Held.From != 200 || job.Held.To != 20 ||
		job.Held.Absent != 180 || job.Held.New != 0 || job.Refresh != nil || job.Forced {
		t.Fatalf("shrunk refresh %+v held %+v; want it succeeded and held from 200 to 20", job, job.Held)
	}
	if got, _ := f.store.GetSource(context.Background(), src.ID); got.Status != livetv.SourceHeld || got.PresentCount != 200 {
		t.Fatalf("source %s with %d present; want held with 200", got.Status, got.PresentCount)
	}
	forced, err := f.admin.ForceRefreshSource(context.Background(), src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if forced = f.wait(forced); forced.State != livetv.JobSucceeded || !forced.Forced || forced.Held != nil || forced.Refresh == nil ||
		forced.Refresh.Absent != 180 {
		t.Fatalf("forced refresh %+v; want it applied, 180 absent", forced)
	}
}

// An edit to an enabled source must replace obsolete locators even on a
// manual schedule, and even when its previous generation is still loading.
func TestSourceConfigEditQueuesANewGenerationDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := t.Context()
	src := f.source("generation", livetv.SourceEdit{Enabled: new(true), RefreshInterval: new(time.Duration(0))})
	f.refresh(src.ID)
	id := f.channelID(src.ID, "id:1")
	input := f.gated()
	input.started, input.gate = make(chan int64, 2), make(chan struct{})
	release := sync.OnceFunc(func() { close(input.gate) })
	defer release()
	await := func(want int64) {
		t.Helper()
		select {
		case gen := <-input.started:
			if gen != want {
				t.Fatalf("adapter loaded generation %d, want %d", gen, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no refresh of generation %d", want)
		}
	}
	old, err := f.admin.RefreshSource(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	await(src.ConfigGeneration)
	config := &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "replacement.m3u"}}}
	edited, err := f.admin.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Config: config})
	if err != nil {
		t.Fatal(err)
	}
	if edited.Status != livetv.SourceNeverRefreshed || edited.LastRefreshAt != nil {
		t.Errorf("new configuration still reports the old status: %s, %v", edited.Status, edited.LastRefreshAt)
	}
	if missing, err := f.store.MissingLocators(ctx); err != nil || !slices.Contains(missing, src.ID) {
		t.Errorf("a restart would skip stale addresses: %v (%v)", missing, err)
	}
	await(edited.ConfigGeneration)
	job, err := f.admin.RefreshSource(ctx, src.ID)
	if err != nil || job.ID == old.ID || job.TargetID != src.ID {
		t.Fatalf("manual refresh joined an obsolete job: %+v, %v", job, err)
	}
	release()
	if f.wait(old).State != livetv.JobFailed || f.wait(job).State != livetv.JobSucceeded {
		t.Fatal("only the job for the new configuration should have succeeded")
	}
	if _, generation, err := f.store.Locator(ctx, id); err != nil || generation != edited.ConfigGeneration {
		t.Fatalf("saved channel still points to generation %d (%v)", generation, err)
	}
}
