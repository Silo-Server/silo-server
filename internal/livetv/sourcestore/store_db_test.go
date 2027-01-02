package sourcestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// storeFixture is a Store on the test database. Every source it makes is
// deleted when the test ends.
type storeFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	prefix string
}

func newStoreFixture(t *testing.T) *storeFixture {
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
	cipher, err := secret.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	f := &storeFixture{t: t, pool: pool, store: New(pool, cipher), prefix: fmt.Sprintf("sourcestore-%d-", time.Now().UnixNano())}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE starts_with(name, $1)`, f.prefix)
	})
	return f
}

func (f *storeFixture) playlist(name string) livetv.Source {
	f.t.Helper()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/acct-name/acct-pass/list")},
		Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("header-secret")}, AllowPrivate: true}}
	src, err := f.store.CreateSource(context.Background(), tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(f.prefix + name), Config: &config})
	if err != nil {
		f.t.Fatalf("create: %v", err)
	}
	return src
}

func lineupOf(keys ...string) livetv.Lineup {
	var l livetv.Lineup
	for _, k := range keys {
		l.Channels = append(l.Channels, livetv.LineupChannel{Key: "id:" + k, KeyMethod: livetv.KeyChannelID, Name: "Channel " + k, Number: k,
			Group: "News", GuideID: "g" + k, Locator: livetv.NewSecret("http://media.example/acct-name/acct-pass/" + k + ".ts"),
			Logo: livetv.NewSecret("http://img.example/" + k + ".png")})
	}
	return l
}

func TestSourceStoreKeepsSourcesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("one")
	if src.Enabled || !src.ConfigPresent || src.ConfigGeneration != 1 || src.StreamLimit != 1 || src.NumberMode != livetv.NumberModeSource ||
		src.RefreshInterval != livetv.DefaultRefreshInterval || src.Status != livetv.SourceNeverRefreshed {
		t.Errorf("created %+v: off, with its config, and the defaults", src)
	}
	if listed, err := f.store.ListSources(ctx); err != nil || src.AddressOrigin != "http://lists.example" ||
		!slices.ContainsFunc(listed, func(s livetv.Source) bool { return s.ID == src.ID && s.AddressOrigin == src.AddressOrigin }) {
		t.Errorf("created with origin %q, listed %v, %v: want the address's origin on both", src.AddressOrigin, listed, err)
	}
	config, generation, err := f.store.Config(ctx, src.ID)
	if err != nil || generation != 1 || config.Playlist.Location.URL.Reveal() != "http://lists.example/acct-name/acct-pass/list" ||
		config.Playlist.Headers["X-Token"].Reveal() != "header-secret" || !config.Playlist.AllowPrivate {
		t.Fatalf("config %+v, %d, %v", config, generation, err)
	}
	var stored string
	if err := f.pool.QueryRow(ctx, `SELECT config_ciphertext FROM tv_sources WHERE id = $1`, src.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"lists.example", "acct-name", "acct-pass", "header-secret"} {
		if strings.Contains(stored, part) {
			t.Errorf("the stored config holds %q in the clear", part)
		}
	}

	updated, err := f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: new(true), StreamLimit: new(4),
		RefreshInterval: new(time.Duration(0))})
	if err != nil || !updated.Enabled || updated.AddressOrigin != src.AddressOrigin || updated.StreamLimit != 4 || updated.RefreshInterval != 0 || updated.ConfigGeneration != 1 {
		t.Fatalf("update %+v, %v", updated, err)
	}
	if _, err := f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Enabled: new(false)}); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("an edit at an old revision: %v", err)
	}
	newConfig := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "lists/one.txt"}}}
	replaced, err := f.store.UpdateSource(ctx, src.ID, updated.Revision, livetv.SourceEdit{Config: &newConfig})
	if err != nil || replaced.ConfigGeneration != 2 || replaced.AddressFile != "lists/one.txt" || replaced.AddressOrigin != "" {
		t.Fatalf("replace the config: %+v, %v", replaced, err)
	}
	if config, _, _ := f.store.Config(ctx, src.ID); config.Playlist.Location.File != "lists/one.txt" || len(config.Playlist.Headers) != 0 ||
		config.Playlist.AllowPrivate {
		t.Errorf("a new address replaces the headers and allow_private with it: %+v", config.Playlist)
	}

	list, err := f.store.ListSources(ctx)
	if err != nil || !slices.ContainsFunc(list, func(s livetv.Source) bool { return s.ID == src.ID }) ||
		slices.ContainsFunc(list, func(s livetv.Source) bool { return s.Kind == tv.SourceKindScheduled }) {
		t.Errorf("list %v, %v", list, err)
	}
}

// An edit the store refuses names its field and never repeats its value.
func TestSourceStoreRefusesBadEditsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("refused")
	for name, edit := range map[string]livetv.SourceEdit{
		"name":             {Name: new("  ")},
		"stream limit":     {StreamLimit: new(livetv.MaxStreamLimit + 1)},
		"refresh interval": {RefreshInterval: new(time.Minute)},
		"number mode":      {NumberMode: new(livetv.NumberMode("random"))},
		"address":          {Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("ftp://h.example/x")}}}},
		"credentials":      {Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://u:p@h.example/x")}}}},
		"header": {Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"},
			Headers: map[string]livetv.Secret{"X-A": livetv.NewSecret("v\r\nHost: evil")}}}},
		"kind": {Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://10.0.0.2")}}},
	} {
		_, err := f.store.UpdateSource(ctx, src.ID, src.Revision, edit)
		var field *livetv.FieldError
		if !errors.As(err, &field) {
			t.Errorf("%s: %v, want a field error", name, err)
			continue
		}
		if strings.Contains(field.Detail, "evil") || strings.Contains(field.Detail, "h.example") {
			t.Errorf("%s: the detail %q repeats the value", name, field.Detail)
		}
	}
}

// A tuner's limit is not set, and the scheduled source is not a live one.
func TestSourceStoreRefusesWhatIsNotItsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	tuner, err := f.store.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + "tuner"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://192.168.1.20")}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.UpdateSource(ctx, tuner.ID, tuner.Revision, livetv.SourceEdit{StreamLimit: new(2)}); err == nil {
		t.Errorf("a tuner's limit is read from the device, not set")
	}
	if _, err := f.store.GetSource(ctx, "scheduled"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("the scheduled source is not a live source: %v", err)
	}
	if _, err := f.store.DeleteSourceChannels(ctx, "scheduled", 1); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("the scheduled source cannot be deleted here: %v", err)
	}
}

func TestSourceStoreHoldsTwentySourcesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	// Other packages' tests add and remove sources in the same database, so
	// the limit may refuse sooner; it must refuse by this test's own 21st,
	// since no one else removes this test's sources.
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	for i := range livetv.MaxSources + 1 {
		_, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(fmt.Sprintf("%sn%d", f.prefix, i)), Config: &config})
		if errors.Is(err, livetv.ErrLimitReached) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Errorf("%d sources were created, past the limit of %d", livetv.MaxSources+1, livetv.MaxSources)
}

// checkToldOfChannelsThatAreOn: viewers are told of a change to a channel
// that is on, and of one that is on leaving; not of channels that are off.
// It leaves the lineup as lineupOf("1", "2", "3") with channel on turned on.
func checkToldOfChannelsThatAreOn(t *testing.T, f *storeFixture, src livetv.Source, on string, changed *[]string) {
	t.Helper()
	ctx := context.Background()
	// Of a source that is on: one that is off is in no lineup, and its
	// refreshes tell no one.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE id = $1`, on); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET enabled = true WHERE id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	renamed := lineupOf("1", "2")
	renamed.Channels[0].Name, renamed.Channels[1].Name = "One again", "Two again"
	*changed = nil
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed); err != nil || !slices.Equal(*changed, []string{on}) {
		t.Errorf("told of %v, %v; want the channel that is on alone", *changed, err)
	}
	*changed = nil
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("2", "3")); err != nil || !slices.Equal(*changed, []string{on}) {
		t.Errorf("told of %v, %v; want the channel that is on and left", *changed, err)
	}
	if source, err := f.store.GetSource(ctx, src.ID); err != nil || source.EnabledCount != 1 || source.PresentEnabledCount != 0 {
		t.Errorf("the only enabled channel is absent: %+v (%v)", source, err)
	}
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3")); err != nil {
		t.Fatal(err)
	}
	if source, err := f.store.GetSource(ctx, src.ID); err != nil || source.PresentEnabledCount != 1 {
		t.Errorf("the enabled channel returned: %+v (%v)", source, err)
	}
}

func TestApplyLineupDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("lineup")
	var changed []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { changed = append(changed, ids...) }

	result, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3"))
	if err != nil || result.Added != 3 || len(changed) != 0 {
		// A new channel is off, in no viewer's lineup: no one is told.
		t.Fatalf("first refresh %+v, %v, %d changed", result, err, len(changed))
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	byKey := map[string]livetv.SourceChannel{}
	for _, c := range channels {
		byKey[c.SourceChannelID] = c
	}
	one := byKey["id:1"]
	if one.Enabled || !one.Present || one.Name != "Channel 1" || one.Number != "1" || one.SourceGroup != "News" || one.GuideID != "g1" ||
		one.KeyMethod != livetv.KeyChannelID || one.Guide.Match != livetv.GuideMatchNone || one.LastSeenAt == nil {
		t.Errorf("channel %+v", one)
	}
	locator, generation, err := f.store.Locator(ctx, one.ID)
	if err != nil || generation != src.ConfigGeneration || locator.Reveal() != "http://media.example/acct-name/acct-pass/1.ts" {
		t.Errorf("locator %v %d %v", locator, generation, err)
	}
	var inClear int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_channel_locators l JOIN tv_channels c ON c.id = l.channel_id
		WHERE c.source_id = $1 AND (l.locator_ciphertext LIKE '%acct%' OR l.logo_ciphertext LIKE '%img.example%')`, src.ID).Scan(&inClear); err != nil || inClear != 0 {
		t.Errorf("%d addresses stored in the clear, %v", inClear, err)
	}

	src, _ = f.store.GetSource(ctx, src.ID)
	if src.Status != livetv.SourceOK || src.ChannelCount != 3 || src.PresentCount != 3 || src.EnabledCount != 0 || src.LastRefreshAt == nil {
		t.Errorf("source after refresh %+v", src)
	}
	checkToldOfChannelsThatAreOn(t, f, src, one.ID, &changed)
	if err := f.store.RecordFailureAt(ctx, src.ID, src.ConfigGeneration, livetv.FailureDenied); err != nil {
		t.Fatal(err)
	}
	if src, _ = f.store.GetSource(ctx, src.ID); src.Status != livetv.SourceFailed || src.StatusCode != livetv.FailureDenied {
		t.Errorf("failure recorded as %s %s", src.Status, src.StatusCode)
	}
	ignore := livetv.NumberModeIgnore
	src, _ = f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{NumberMode: &ignore})
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3", "4")); err != nil {
		t.Fatal(err)
	}
	channels, _ = f.store.ListSourceChannels(ctx, src.ID)
	for _, c := range channels {
		if c.SourceChannelID == "id:4" && c.Number != "" {
			t.Errorf("number mode ignore leaves imported channels unnumbered: %+v", c)
		}
	}
}

// A refresh keeps what an administrator set, marks what the source stopped
// listing absent, and changes nothing when nothing changed.
// A failure of a refresh that read an older config is not the current
// config's, and is not recorded on it.
func TestRecordFailureKeepsToItsConfigDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("stale")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordFailureAt(ctx, src.ID, src.ConfigGeneration-1, livetv.FailureDenied); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetSource(ctx, src.ID); got.Status != livetv.SourceOK {
		t.Errorf("a stale failure was recorded: %s %s", got.Status, got.StatusCode)
	}
	if err := f.store.RecordFailureAt(ctx, src.ID, src.ConfigGeneration, livetv.FailureDenied); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetSource(ctx, src.ID); got.Status != livetv.SourceFailed || got.StatusCode != livetv.FailureDenied {
		t.Errorf("the current config's failure: %s %s", got.Status, got.StatusCode)
	}
	if err := f.store.RecordFailureAt(ctx, "no-such-source", 1, livetv.FailureDenied); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("no source: %v", err)
	}
}

// TestARenamedChannelLosesItsMatchByNameDB: a guide matched by a channel's
// name goes when the source gives the channel another name, not when it only
// writes the name another way; a match by guide id or by hand stays.
func TestARenamedChannelLosesItsMatchByNameDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	src := f.playlist("renamed")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3", "4")); err != nil {
		t.Fatal(err)
	}
	guide := f.prefix + "guide"
	if _, err := f.pool.Exec(ctx, `INSERT INTO tv_epg_sources (id, name) VALUES ($1, $1)`, guide); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, guide) })
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET guide_source_id = $2, guide_channel_key = source_channel_id,
		guide_match = CASE source_channel_id WHEN 'id:3' THEN 'guide_id' WHEN 'id:4' THEN 'override' ELSE 'name' END WHERE source_id = $1`, src.ID, guide); err != nil {
		t.Fatal(err)
	}
	renamed := lineupOf("1", "2", "3", "4")
	renamed.Channels[0].Name = "Another Station"
	renamed.Channels[1].Name = strings.ToUpper(renamed.Channels[1].Name) + "!"
	renamed.Channels[2].Name, renamed.Channels[3].Name = "Third Station", "Fourth Station"
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"id:1": "none//", "id:2": "name/" + guide + "/id:2", "id:3": "guide_id/" + guide + "/id:3", "id:4": "override/" + guide + "/id:4"} {
		var got string
		if err := f.pool.QueryRow(ctx, `SELECT guide_match || '/' || COALESCE(guide_source_id, '') || '/' || guide_channel_key
			FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`, src.ID, key).Scan(&got); err != nil || got != want {
			t.Errorf("%s has the match %q, %v; want %q", key, got, err, want)
		}
	}
}

func TestApplyLineupKeepsOverridesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("overrides")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2", "3")); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	byKey := map[string]livetv.SourceChannel{}
	for _, c := range channels {
		byKey[c.SourceChannelID] = c
	}
	one := byKey["id:1"]
	// An administrator renames channel 1 and renumbers channel 2 through
	// the lineup routes, which write the flags with the fields
	// (tv.Repository.UpdateChannel).
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My news', name_overridden = true WHERE id = $1`, one.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET number = '200', number_overridden = true WHERE id = $1`, byKey["id:2"].ID); err != nil {
		t.Fatal(err)
	}
	renamed := lineupOf("1", "2", "4")
	renamed.Channels[0].Name = "Channel One"
	result, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed)
	if err != nil || result.Added != 1 || result.Updated != 1 || result.Absent != 1 || result.Unchanged != 1 {
		t.Fatalf("second refresh %+v, %v", result, err)
	}
	channels, _ = f.store.ListSourceChannels(ctx, src.ID)
	for _, c := range channels {
		byKey[c.SourceChannelID] = c
	}
	if c := byKey["id:1"]; c.ID != one.ID || c.Name != "My news" || !c.NameOverridden || c.SourceName != "Channel One" {
		t.Errorf("an administrator's name stays and the source's is recorded: %+v", c)
	}
	if c := byKey["id:2"]; c.Number != "200" || !c.NumberOverridden {
		t.Errorf("an administrator's number stays: %+v", c)
	}
	if c := byKey["id:3"]; c.Present {
		t.Errorf("a channel no longer listed is marked absent and kept: %+v", c)
	}
	result, _ = f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed)
	if result.Unchanged != 3 || result.Updated != 0 {
		t.Errorf("the same lineup again changes nothing: %+v", result)
	}
	// The refresh reads the flags as stored and never writes them: a name
	// that differs without its flag is the source's to set again, and a
	// flag set on a number equal to the source's stays set.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'Stray' WHERE id = $1`, byKey["id:4"].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET number_overridden = true WHERE id = $1`, byKey["id:4"].ID); err != nil {
		t.Fatal(err)
	}
	ignore := livetv.NumberModeIgnore
	src, _ = f.store.GetSource(ctx, src.ID)
	src, _ = f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{NumberMode: &ignore})
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed); err != nil {
		t.Fatal(err)
	}
	channels, _ = f.store.ListSourceChannels(ctx, src.ID)
	for _, c := range channels {
		byKey[c.SourceChannelID] = c
	}
	if c := byKey["id:4"]; c.Name != "Channel 4" || c.NameOverridden || c.Number != "4" || !c.NumberOverridden {
		t.Errorf("flags as stored: %+v", c)
	}
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration+1, renamed); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a lineup read under another generation: %v", err)
	}
	if _, err := f.store.ApplyLineup(ctx, "scheduled", 0, renamed); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("the scheduled source takes no lineup: %v", err)
	}
}

// A refresh that meets an administrator's edit in progress waits for it and
// does not write over it.
func TestRefreshWaitsForAnAdminEditDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("race")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `UPDATE tv_channels SET name = 'Edited', name_overridden = true WHERE id = $1`, channels[0].ID); err != nil {
		t.Fatal(err)
	}
	renamed := lineupOf("1")
	renamed.Channels[0].Name = "Renamed upstream"
	done := make(chan error, 1)
	go func() {
		_, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, renamed)
		done <- err
	}()
	// The refresh is waiting on the edit's row lock, as PostgreSQL itself
	// reports, before the edit commits.
	waitBlockedBy(t, f.pool, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	channels, _ = f.store.ListSourceChannels(ctx, src.ID)
	if c := channels[0]; c.Name != "Edited" || !c.NameOverridden || c.SourceName != "Renamed upstream" {
		t.Errorf("after the edit and the refresh: %+v", c)
	}
}

func TestTunerLineupRecordsTheDeviceDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	create := func(name string) livetv.Source {
		src, err := f.store.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + name),
			Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://192.168.1.20")}}})
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	device := fmt.Sprintf("DEV%d", time.Now().UnixNano())
	first, second := create("first"), create("second")
	lineup := lineupOf("2.1")
	lineup.Capacity, lineup.DeviceID = 4, device
	if _, err := f.store.ApplyLineup(ctx, first.ID, first.ConfigGeneration, lineup); err != nil {
		t.Fatal(err)
	}
	if src, _ := f.store.GetSource(ctx, first.ID); src.StreamLimit != 4 || src.DeviceID != device {
		t.Errorf("a tuner's tuner count is its limit and its id is kept: %+v", src)
	}
	if _, err := f.store.ApplyLineup(ctx, second.ID, second.ConfigGeneration, lineup); !errors.Is(err, livetv.ErrDeviceInUse) {
		t.Errorf("a second source for one device: %v", err)
	}
	if channels, _ := f.store.ListSourceChannels(ctx, second.ID); len(channels) != 0 {
		t.Errorf("the refused refresh wrote %d channels", len(channels))
	}
}

// After a restore the channels are there and their addresses are not; the
// sources to refresh are the enabled ones with an address of their own.
func TestMissingLocatorsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	on, off := f.playlist("on"), f.playlist("off")
	on, _ = f.store.UpdateSource(ctx, on.ID, on.Revision, livetv.SourceEdit{Enabled: new(true)})
	for _, src := range []livetv.Source{on, off} {
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
			t.Fatal(err)
		}
	}
	missing, err := f.store.MissingLocators(ctx)
	if err != nil || slices.Contains(missing, on.ID) {
		t.Fatalf("with every address stored: %v %v", missing, err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id IN ($1, $2))`,
		on.ID, off.ID); err != nil {
		t.Fatal(err)
	}
	missing, _ = f.store.MissingLocators(ctx)
	if !slices.Contains(missing, on.ID) || slices.Contains(missing, off.ID) {
		t.Errorf("missing %v: the enabled source only", missing)
	}
	channels, _ := f.store.ListSourceChannels(ctx, on.ID)
	if _, _, err := f.store.Locator(ctx, channels[0].ID); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("a channel whose address is coming: %v", err)
	}
	if _, _, err := f.store.Locator(ctx, "no-such-channel"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("no channel: %v", err)
	}
	// A source restored without its own address is not refreshed.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET config_ciphertext = '' WHERE id = $1`, on.ID); err != nil {
		t.Fatal(err)
	}
	if missing, _ = f.store.MissingLocators(ctx); slices.Contains(missing, on.ID) {
		t.Errorf("a source without an address is not refreshed: %v", missing)
	}
	if _, _, err := f.store.Config(ctx, on.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("config of a source without one: %v", err)
	}
}

// Deleting a source takes its channels with it, and with them every row
// that names one: addresses, programs, favorites, collection places.
func TestDeleteSourceTakesItsChannelsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("doomed")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2")); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	ids := []string{channels[0].ID, channels[1].ID}
	var userID int
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, f.prefix+"user").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'p')`, f.prefix+"profile", userID)
	exec(`INSERT INTO tv_profile_favorites (user_id, profile_id, channel_id) VALUES ($1, $2, $3)`, userID, f.prefix+"profile", ids[0])
	exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1)`, f.prefix+"coll")
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, f.prefix+"coll")
	})
	exec(`INSERT INTO tv_collection_channels (collection_id, channel_id, position) VALUES ($1, $2, 0)`, f.prefix+"coll", ids[1])
	exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin) VALUES ($1, $2, now(), now() + interval '1 hour', 'x', 'placeholder')`,
		f.prefix+"prog", ids[0])

	var collectionRevision int64
	if err := f.pool.QueryRow(ctx, `SELECT revision FROM tv_collections WHERE id = $1`, f.prefix+"coll").Scan(&collectionRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.DeleteSourceChannels(ctx, src.ID, src.Revision+1); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a delete at another revision: %v", err)
	}
	if _, err := f.store.DeleteSourceChannels(ctx, src.ID, src.Revision); err != nil {
		t.Fatal(err)
	}
	for table, column := range map[string]string{"tv_channels": "id", "tv_channel_locators": "channel_id", "tv_profile_favorites": "channel_id",
		"tv_collection_channels": "channel_id", "tv_epg_programs": "channel_id"} {
		var n int
		if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` WHERE `+column+` = ANY($1)`, ids).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s keeps %d rows of the deleted source's channels (%v)", table, n, err)
		}
	}
	var after int64
	if err := f.pool.QueryRow(ctx, `SELECT revision FROM tv_collections WHERE id = $1`, f.prefix+"coll").Scan(&after); err != nil || after != collectionRevision+1 {
		t.Errorf("a collection that listed a deleted channel has revision %d, want %d: its channel list changed (%v)", after, collectionRevision+1, err)
	}
	var scheduled int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_sources WHERE id = 'scheduled'`).Scan(&scheduled); err != nil || scheduled != 1 {
		t.Errorf("the scheduled source is untouched: %d %v", scheduled, err)
	}
	if _, err := f.store.GetSource(ctx, src.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("the deleted source: %v", err)
	}
}

// The record of a channel the server cannot play (livetv.Playability): a
// mark made at open holds for a day, survives a refresh that finds the entry
// as it was, and is cleared by one that finds another address; the source's
// own verdict replaces it and never lapses. The address itself stays
// readable: sessions read the mark, not the locator.
func TestPlayabilityDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// The store's clock is the test's: a mark's lapse is judged by it.
	f.store.now = func() time.Time { return now }
	src := f.playlist("playability")
	apply := func(l livetv.Lineup) livetv.SourceChannel {
		t.Helper()
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, l); err != nil {
			t.Fatal(err)
		}
		channels, _ := f.store.ListSourceChannels(ctx, src.ID)
		return channels[0]
	}
	channel := apply(lineupOf("1"))
	if _, ok, err := f.store.Unplayable(ctx, channel.ID, now); ok || err != nil {
		t.Fatalf("a channel with no mark: %v %v", ok, err)
	}
	if err := f.store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", AudioCodec: "ac4", Since: now}); err != nil {
		t.Fatal(err)
	}
	mark, ok, err := f.store.Unplayable(ctx, channel.ID, now.Add(time.Hour))
	if err != nil || !ok || mark.VideoCodec != "hevc" || mark.AudioCodec != "ac4" || !mark.Since.Equal(now) {
		t.Fatalf("the mark: %+v %v %v", mark, ok, err)
	}
	if _, _, err := f.store.Locator(ctx, channel.ID); err != nil {
		t.Errorf("a marked channel's address: %v", err)
	}
	// A viewer's lists say the same as an open does, until the same instant.
	unplayable := func(at time.Time) bool {
		t.Helper()
		seen, err := tv.NewRepository(f.pool).GetChannel(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		return seen.UnplayableAt(at)
	}
	if lapse := now.Add(livetv.UnplayableFor); !unplayable(lapse.Add(-time.Second)) || unplayable(lapse) {
		t.Errorf("a viewer sees the mark lapse at another time than %v", lapse)
	}
	listed := apply(lineupOf("1"))
	if listed.Unsupported != livetv.UnsupportedSource || listed.VideoCodec != "hevc" || listed.UnsupportedAt == nil {
		t.Errorf("after a refresh that found the entry unchanged: %+v", listed)
	}
	if _, ok, _ := f.store.Unplayable(ctx, channel.ID, now.Add(livetv.UnplayableFor+time.Minute)); ok {
		t.Errorf("a mark made at open holds past %v", livetv.UnplayableFor)
	}

	moved := lineupOf("1")
	moved.Channels[0].Locator = livetv.NewSecret("http://media.example/acct-name/acct-pass/moved/1.ts")
	if cleared := apply(moved); cleared.Unsupported != "" || cleared.UnsupportedAt != nil || cleared.VideoCodec != "" {
		t.Errorf("after a refresh that found another address: %+v", cleared)
	}

	if err := f.store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: now}); err != nil {
		t.Fatal(err)
	}
	verdict := moved
	verdict.Channels[0].Unsupported, verdict.Channels[0].VideoCodec = livetv.UnsupportedSource, "hevc"
	if marked := apply(verdict); marked.Unsupported != livetv.UnsupportedSource || marked.UnsupportedAt != nil {
		t.Errorf("the source's own verdict: %+v", marked)
	}
	if _, ok, _ := f.store.Unplayable(ctx, channel.ID, now.Add(30*livetv.UnplayableFor)); !ok {
		t.Errorf("the source's own verdict lapsed")
	}
	if !unplayable(now.Add(30 * livetv.UnplayableFor)) {
		t.Error("a viewer sees the source's own verdict lapse")
	}
	if err := f.store.MarkUnplayable(ctx, "no-such-channel", livetv.Unplayable{Reason: livetv.UnsupportedSource}); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("no channel: %v", err)
	}
}

// Viewers' lists are cached: what playback finds out about a channel must
// be told, or the lists show it only when the cache runs out.
func TestAFindingAboutAChannelsStreamIsToldDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	src := f.playlist("told")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	channels, err := f.store.ListSourceChannels(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	id := channels[0].ID
	_, _, current, err := f.store.LocatorVersion(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { told = append(told, ids...) }
	mark := livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: now}
	plays := func(version time.Time) error { return f.store.ClearUnplayable(ctx, id, "h264", "aac", version) }
	for _, step := range []struct {
		name string
		do   func() error
		want []string
	}{
		{"a channel without a mark plays", func() error { return plays(current) }, nil},
		{"a late mark of an old address", func() error { return f.store.MarkUnplayableIf(ctx, id, mark, current.Add(-time.Hour)) }, nil},
		{"a mark by the open", func() error { return f.store.MarkUnplayableIf(ctx, id, mark, current) }, []string{id}},
		{"the channel plays again", func() error { return plays(current) }, []string{id}},
		{"a mark by a running stream", func() error { return f.store.MarkUnplayable(ctx, id, mark) }, []string{id}},
	} {
		told = nil
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if !slices.Equal(told, step.want) {
			t.Errorf("%s told of %v, want %v", step.name, told, step.want)
		}
	}
}

// The races and gaps of the unplayable record: a late mark from an open of
// an address a refresh has since replaced is dropped; a timed mark never
// replaces the source's own verdict; a lapsed mark is shown as none, is
// cleared by an unchanged refresh, and by an open that plays; a mark with
// no codecs keeps the codecs the lineup declared.
func TestPlayabilityRacesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	src := f.playlist("races")
	// Two refreshes can share a wall clock value. They must still give
	// different locator versions to different addresses.
	f.store.SetClock(func() time.Time { return now })
	apply := func(l livetv.Lineup) livetv.SourceChannel {
		t.Helper()
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, l); err != nil {
			t.Fatal(err)
		}
		channels, _ := f.store.ListSourceChannels(ctx, src.ID)
		return channels[0]
	}
	channel := apply(lineupOf("1"))
	mark := livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", Since: now}

	// (a) The open read the old address; a refresh moved the channel.
	_, _, opened, err := f.store.LocatorVersion(ctx, channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	moved := lineupOf("1")
	moved.Channels[0].Locator = livetv.NewSecret("http://media.example/acct-name/acct-pass/working/1.ts")
	apply(moved)
	if err := f.store.MarkUnplayableIf(ctx, channel.ID, mark, opened); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, channel.ID, now); marked {
		t.Errorf("a late mark of the old address locked out the new one")
	}
	_, _, current, _ := f.store.LocatorVersion(ctx, channel.ID)
	if err := f.store.MarkUnplayableIf(ctx, channel.ID, mark, current); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ClearUnplayable(ctx, channel.ID, "h264", "aac", opened); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, channel.ID, now); !marked {
		t.Errorf("a late open cleared the current address's mark")
	}

	// (c) A lapsed mark is shown as none and cleared by an unchanged
	// refresh; a mark is cleared by an open that plays.
	if err := f.store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: now.Add(-livetv.UnplayableFor - time.Hour)}); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	if c := channels[0]; c.Unsupported != "" || c.UnsupportedAt != nil {
		t.Errorf("a lapsed mark is listed: %+v", c)
	}
	if c := apply(moved); c.Unsupported != "" || c.UnsupportedAt != nil {
		t.Errorf("an unchanged refresh after the lapse kept the mark: %+v", c)
	}
	if err := f.store.MarkUnplayable(ctx, channel.ID, mark); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ClearUnplayable(ctx, channel.ID, "h264", "aac", current); err != nil {
		t.Fatal(err)
	}
	channels, _ = f.store.ListSourceChannels(ctx, src.ID)
	if c := channels[0]; c.Unsupported != "" || c.UnsupportedAt != nil || c.VideoCodec != "h264" {
		t.Errorf("after an open that played: %+v", c)
	}

	// (b) and (d): a tuner-style entry that declares its codecs and that
	// its source marks.
	declared := moved
	declared.Channels[0].VideoCodec, declared.Channels[0].AudioCodec = "h264", "ac3"
	apply(declared)
	if err := f.store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: now}); err != nil {
		t.Fatal(err)
	}
	if c := apply(declared); c.Unsupported != livetv.UnsupportedSource || c.VideoCodec != "h264" || c.AudioCodec != "ac3" {
		t.Errorf("a mark with no codecs, after an unchanged refresh: %+v", c)
	}
	verdict := declared
	verdict.Channels[0].Unsupported = livetv.UnsupportedSource
	apply(verdict)
	if err := f.store.MarkUnplayable(ctx, channel.ID, mark); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, channel.ID, now.Add(30*livetv.UnplayableFor)); !marked {
		t.Errorf("a timed mark replaced the source's verdict, which then lapsed")
	}
	if err := f.store.ClearUnplayable(ctx, channel.ID, "", "", current); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, channel.ID, now); !marked {
		t.Errorf("an open cleared the source's own verdict")
	}
}

// A tuner added by its discovered id holds that id from its creation, so a
// second create for it is refused before either refreshes; a delete names
// the channels it removed.
func TestTunerCreateReservesItsDeviceDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	device := fmt.Sprintf("RES%d", time.Now().UnixNano())
	create := func(name string) (livetv.Source, error) {
		return f.store.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + name),
			Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://192.168.1.20"), DeviceID: device}}})
	}
	first, err := create("first")
	if err != nil || first.DeviceID != device {
		t.Fatalf("first: %+v %v", first, err)
	}
	if _, err := create("second"); !errors.Is(err, livetv.ErrDeviceInUse) {
		t.Errorf("a second create for the device: %v", err)
	}
	if _, err := f.store.ApplyLineup(ctx, first.ID, first.ConfigGeneration, lineupOf("1", "2")); err != nil {
		t.Fatal(err)
	}
	first, _ = f.store.GetSource(ctx, first.ID)
	removed, err := f.store.DeleteSourceChannels(ctx, first.ID, first.Revision)
	if err != nil || len(removed) != 2 {
		t.Errorf("a delete named %v, %v", removed, err)
	}
}

// A mark made at open belongs to the config it was made under: an
// administrator who replaces the config (new headers, the same addresses)
// gets the channel tried again at the next refresh.
func TestATimedMarkEndsWithItsConfigDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("generation")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	if err := f.store.MarkUnplayable(ctx, channels[0].ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/acct-name/acct-pass/list")},
		Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("another")}}}
	src, err := f.store.UpdateSource(ctx, src.ID, src.Revision, livetv.SourceEdit{Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, channels[0].ID, time.Now()); marked {
		t.Errorf("a mark made under the old config survived its replacement")
	}
}

// An edit that names a discovered tuner holds its id, as a create does.
func TestTunerEditReservesItsDeviceDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	held := fmt.Sprintf("HELD%d", time.Now().UnixNano())
	free := held + "F"
	tuner := func(name, device string) livetv.Source {
		src, err := f.store.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + name),
			Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://192.168.1.20"), DeviceID: device}}})
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	tuner("holder", held)
	moving := tuner("moving", "")
	edit := func(device string) (livetv.Source, error) {
		return f.store.UpdateSource(ctx, moving.ID, moving.Revision, livetv.SourceEdit{
			Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://192.168.1.21"), DeviceID: device}}})
	}
	if _, err := edit(held); !errors.Is(err, livetv.ErrDeviceInUse) {
		t.Errorf("an edit to a device another source holds: %v", err)
	}
	updated, err := edit(free)
	if err != nil || updated.DeviceID != free {
		t.Errorf("an edit to a free discovered device: %+v %v", updated, err)
	}
}

// An address the server may never reach is refused at save when it is an
// address literal: a private one without allow_private, and loopback for
// any source. A name is judged only when it is resolved, at test, refresh
// and open. The refusal names the field and never the address.
func TestSaveRefusesALiteralTheServerMayNotReachDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	playlist := func(url string, allowPrivate bool) livetv.SourceEdit {
		return livetv.SourceEdit{Name: new(f.prefix + "literal"), Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{
			Location: livetv.Location{URL: livetv.NewSecret(url)}, AllowPrivate: allowPrivate}}}
	}
	for name, edit := range map[string]livetv.SourceEdit{
		"private without the switch": playlist("http://10.20.30.40/acct/list", false),
		"loopback":                   playlist("http://127.0.0.1:8080/acct/list", true),
		"link-local":                 playlist("http://169.254.169.254/latest", true),
	} {
		_, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, edit)
		var field *livetv.FieldError
		if !errors.As(err, &field) || field.Field != "playlist.url" || strings.Contains(field.Detail, "10.20") || strings.Contains(field.Detail, "127.0") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.store.CreateSource(ctx, tv.SourceKindTuner, livetv.SourceEdit{Name: new(f.prefix + "tuner"),
		Config: &livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://127.0.0.1")}}}); err == nil {
		t.Errorf("a tuner at a loopback address was saved")
	}
	for name, edit := range map[string]livetv.SourceEdit{
		"private with the switch": playlist("http://10.20.30.40/acct/list", true),
		"a name":                  playlist("http://lists.internal.example/acct/list", false),
	} {
		if _, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, edit); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A channel a refresh adds starts turned off; one an administrator turned
// on stays on; one that comes back after being absent keeps the state it
// had.
func TestRefreshKeepsEachChannelsSwitchDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("switches")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1", "2")); err != nil {
		t.Fatal(err)
	}
	state := func() map[string]bool {
		channels, _ := f.store.ListSourceChannels(ctx, src.ID)
		out := map[string]bool{}
		for _, c := range channels {
			out[c.SourceChannelID] = c.Enabled
		}
		return out
	}
	if got := state(); got["id:1"] || got["id:2"] {
		t.Fatalf("new channels: %v, want both off", got)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE source_id = $1 AND source_channel_id = 'id:1'`, src.ID); err != nil {
		t.Fatal(err)
	}
	for _, keys := range [][]string{{"2"}, {"1", "2", "3"}} {
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf(keys...)); err != nil {
			t.Fatal(err)
		}
	}
	if got := state(); !got["id:1"] || got["id:2"] || got["id:3"] {
		t.Errorf("after channel 1 went absent and came back: %v; want it on as it was, 2 off as it was, 3 off as new", got)
	}
}

// A playlist file must be a path inside the import directory, and a header
// value one the HTTP transport can send; both are refused at save, naming
// the field and not the value.
func TestSaveRefusesUnusableFilesAndHeadersDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	for name, config := range map[string]livetv.PlaylistConfig{
		"absolute file":      {Location: livetv.Location{File: "/tmp/list.txt"}},
		"climbing file":      {Location: livetv.Location{File: "../list.txt"}},
		"delete in a header": {Location: livetv.Location{File: "list.txt"}, Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("a\x7fb")}},
	} {
		_, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(f.prefix + "bad"), Config: &livetv.SourceConfig{Playlist: &config}})
		var field *livetv.FieldError
		if !errors.As(err, &field) || strings.Contains(field.Detail, "tmp") {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := livetv.PlaylistConfig{Location: livetv.Location{File: "lists/one.txt"}, Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("a\tb")}}
	if _, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(f.prefix + "good"), Config: &livetv.SourceConfig{Playlist: &ok}}); err != nil {
		t.Errorf("a nested file and a tab in a header: %v", err)
	}
}

// waitBlockedBy waits until PostgreSQL reports a session blocked by tx's
// backend, failing if done (the waiting work) answers first or it never
// happens.
func waitBlockedBy(t *testing.T, pool *pgxpool.Pool, tx pgx.Tx, done <-chan error) {
	t.Helper()
	ctx := context.Background()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var blocked int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY (pg_blocking_pids(pid))`, pid).
			Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked > 0 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("the work did not wait on the transaction's lock: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("nothing waited on the transaction's lock")
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // polls PostgreSQL's lock state, the observable state
	}
}

// A mark that starts while a refresh holds the channel and is moving it to
// another address waits for the refresh, then sees the new address and is
// dropped.
func TestALateMarkWaitsForTheRefreshDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("late-mark")
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineupOf("1")); err != nil {
		t.Fatal(err)
	}
	channels, _ := f.store.ListSourceChannels(ctx, src.ID)
	id := channels[0].ID
	_, _, opened, err := f.store.LocatorVersion(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// A refresh in progress, as ApplyLineup does it: the channel locked,
	// its address replaced.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tv_channels WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE tv_channel_locators SET updated_at = updated_at + interval '1 second' WHERE channel_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	done := make(chan error, 1)
	go func() {
		done <- f.store.MarkUnplayableIf(ctx, id, livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", Since: now}, opened)
	}()
	waitBlockedBy(t, f.pool, tx, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, marked, _ := f.store.Unplayable(ctx, id, now); marked {
		t.Errorf("a mark of the old address applied after the refresh moved the channel")
	}
}

// Older refreshes used the same query-only key for both folders. Adopt
// the old row only for the stream its encrypted address actually names.
func TestPlaylistRefreshKeepsTheStationOfALegacyKeyDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	src := f.playlist("legacy")
	station := func(n int, token string) livetv.PlaylistEntry {
		return livetv.PlaylistEntry{Name: fmt.Sprintf("Station %d", n), GuideID: fmt.Sprintf("station%d", n),
			Address: livetv.NewSecret(fmt.Sprintf("https://example.test/live/%d/index.m3u8?quality=hd&token=%s", n, token))}
	}
	first := station(101, "old")
	legacy := livetv.LineupChannel{Key: "loc:658c1f13092c3913", KeyMethod: livetv.KeyLocator, Name: first.Name,
		GuideID: first.GuideID, Locator: first.Address}
	apply := func(channels []livetv.LineupChannel) []livetv.SourceChannel {
		t.Helper()
		if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, livetv.Lineup{Channels: channels}); err != nil {
			t.Fatal(err)
		}
		return readAll(t, f, src.ID, livetv.SourceChannelQuery{})
	}
	id := apply([]livetv.LineupChannel{legacy})[0].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My news', name_overridden = true, enabled = true WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	lineup, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{station(102, "new"), station(101, "new")})
	rows := apply(lineup)
	if len(rows) != 2 || rows[0].ID != id || rows[0].Name != "My news" || !rows[0].Enabled || rows[0].GuideID != first.GuideID ||
		rows[1].Enabled || rows[1].SourceName != "Station 102" {
		t.Fatalf("legacy station changed or was replaced: %+v", rows)
	}
	slices.Reverse(lineup)
	again := apply(lineup)
	locator, _, err := f.store.Locator(ctx, id)
	if err != nil || locator.Reveal() != station(101, "new").Address.Reveal() || len(again) != 2 || again[1].ID != rows[1].ID {
		t.Fatalf("reordering moved a saved channel: %v, %v", again, err)
	}

	// During an upgrade an older server can reinsert the old key beside
	// the corrected one. A third station with a genuinely query-only
	// address must not take either row.
	apply(append(slices.Clone(lineup), legacy))
	conflict, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{station(101, "new"), station(102, "new"),
		{Name: "Other", Address: livetv.NewSecret("https://example.test/index.m3u8?quality=hd")}})
	if _, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, livetv.Lineup{Channels: conflict}); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Errorf("ambiguous old key reused for another station: %v", err)
	}
}

// Adding, reordering, removing, and returning a second station on another host
// with the same stream path keeps every saved channel's ID, overrides, and
// locator assignment intact.
func TestPlaylistRefreshKeepsChannelWhenDifferentHostCollidesDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := t.Context()
	src := f.playlist("host-collision")

	one := func(prefix, token string) livetv.PlaylistEntry {
		return livetv.PlaylistEntry{
			Name:    "Station One",
			GuideID: "one.example",
			Address: livetv.NewSecret(fmt.Sprintf("https://one.example/%s/hls/livestream/index.m3u8?token=%s", prefix, token)),
		}
	}
	two := func(token string) livetv.PlaylistEntry {
		return livetv.PlaylistEntry{
			Name:    "Station Two",
			GuideID: "two.example",
			Address: livetv.NewSecret(fmt.Sprintf("https://two.example/hls/livestream/index.m3u8?token=%s", token)),
		}
	}
	apply := func(entries ...livetv.PlaylistEntry) (livetv.RefreshResult, map[string]livetv.SourceChannel) {
		t.Helper()
		channels, rejected := livetv.ChannelKeys(entries)
		if rejected[livetv.RejectConflictingID] > 0 {
			t.Fatalf("unexpected conflicting_id: %v", rejected)
		}
		beforeKeys := make([]string, len(channels))
		for i, c := range channels {
			beforeKeys[i] = c.Key
		}
		res, err := f.store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, livetv.Lineup{Channels: channels, Rejected: rejected})
		if err != nil {
			t.Fatalf("ApplyLineup: %v", err)
		}
		for i, c := range channels {
			if c.Key != beforeKeys[i] {
				t.Fatalf("ApplyLineup mutated caller slice at %d: %q -> %q", i, beforeKeys[i], c.Key)
			}
		}
		byName := map[string]livetv.SourceChannel{}
		for _, c := range readAll(t, f, src.ID, livetv.SourceChannelQuery{}) {
			byName[c.SourceName] = c
		}
		return res, byName
	}

	// 1. Initial import: only Station One exists (stored under base key).
	_, rows := apply(one("acct1", "tok1"))
	idOne := rows["Station One"].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Station One', name_overridden = true, enabled = true WHERE id = $1`, idOne); err != nil {
		t.Fatal(err)
	}

	// 2. Refresh adds Station Two on another host BEFORE Station One while
	// rewriting Station One's account path and token. Station One keeps its row.
	_, rows = apply(two("tok2"), one("acct2", "tok2"))
	if len(rows) != 2 {
		t.Fatalf("after adding colliding host: %d rows, want 2: %+v", len(rows), rows)
	}
	if r := rows["Station One"]; r.ID != idOne || r.Name != "My Station One" || !r.Enabled || !r.Present || r.GuideID != "one.example" {
		t.Fatalf("Station One lost its identity or overrides: %+v", r)
	}
	idTwo := rows["Station Two"].ID
	if idTwo == "" || idTwo == idOne || rows["Station Two"].Enabled || !rows["Station Two"].Present {
		t.Fatalf("Station Two was not added as its own channel: %+v", rows["Station Two"])
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Station Two', name_overridden = true, enabled = true WHERE id = $1`, idTwo); err != nil {
		t.Fatal(err)
	}

	// 3. Reordering keeps both IDs, overrides, and locators.
	_, rows = apply(one("acct2", "tok2"), two("tok2"))
	locOne, _, err := f.store.Locator(ctx, idOne)
	if err != nil || locOne.Reveal() != one("acct2", "tok2").Address.Reveal() {
		t.Fatalf("Station One locator after reorder: %q, %v", locOne.Reveal(), err)
	}
	locTwo, _, err := f.store.Locator(ctx, idTwo)
	if err != nil || locTwo.Reveal() != two("tok2").Address.Reveal() {
		t.Fatalf("Station Two locator after reorder: %q, %v", locTwo.Reveal(), err)
	}
	if rows["Station One"].ID != idOne || rows["Station Two"].ID != idTwo {
		t.Fatalf("reordering swapped channel IDs: %+v", rows)
	}

	// 4. Removing Station Two leaves Station One on its existing host-qualified
	// row without rewriting it.
	res, rows := apply(one("acct2", "tok2"))
	if res.Unchanged != 1 || res.Absent != 1 {
		t.Fatalf("removing peer: result %+v, want 1 unchanged and 1 absent", res)
	}
	if r := rows["Station One"]; r.ID != idOne || r.Name != "My Station One" || !r.Present || !r.Enabled {
		t.Fatalf("Station One changed when peer left: %+v", r)
	}
	if r := rows["Station Two"]; r.ID != idTwo || r.Name != "My Station Two" || r.Present || !r.Enabled {
		t.Fatalf("Station Two not marked absent cleanly: %+v", r)
	}

	// 5. Swapping to ONLY Station Two must return Station Two to its own row
	// and never hijack Station One's row.
	_, rows = apply(two("tok3"))
	if r := rows["Station Two"]; r.ID != idTwo || r.Name != "My Station Two" || !r.Present || !r.Enabled {
		t.Fatalf("Station Two did not return to its own row: %+v", r)
	}
	if r := rows["Station One"]; r.ID != idOne || r.Name != "My Station One" || r.Present {
		t.Fatalf("Station One was hijacked or lost: %+v", r)
	}

	// 6. Both return together: both present with original IDs and overrides.
	_, rows = apply(two("tok3"), one("acct2", "tok3"))
	if rows["Station One"].ID != idOne || !rows["Station One"].Present || rows["Station Two"].ID != idTwo || !rows["Station Two"].Present {
		t.Fatalf("both returning did not keep rows: %+v", rows)
	}

	// 7. After a restore (no stored locator), migrating a base-keyed row into a
	// multi-host collision must not guess which host owns the old row, and must
	// retire the ambiguous base key so a later single-host refresh for another
	// station cannot inherit the restored row's ID, enabled flag, or overrides.
	restored := f.playlist("host-collision-restored")
	baseOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{one("acct1", "tok1")})
	if _, err := f.store.ApplyLineup(ctx, restored.ID, restored.ConfigGeneration, livetv.Lineup{Channels: baseOnly}); err != nil {
		t.Fatal(err)
	}
	restoredID := readAll(t, f, restored.ID, livetv.SourceChannelQuery{})[0].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Restored One', name_overridden = true, enabled = true WHERE id = $1`, restoredID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, restoredID); err != nil {
		t.Fatal(err)
	}
	both, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{two("tok2"), one("acct2", "tok2")})
	if _, err := f.store.ApplyLineup(ctx, restored.ID, restored.ConfigGeneration, livetv.Lineup{Channels: both}); err != nil {
		t.Fatal(err)
	}
	for _, c := range readAll(t, f, restored.ID, livetv.SourceChannelQuery{}) {
		if c.ID == restoredID && c.Present {
			t.Fatalf("restored row without locator was guessed onto a host: %+v", c)
		}
	}
	three := livetv.PlaylistEntry{
		Name:    "Station Three",
		GuideID: "three.example",
		Address: livetv.NewSecret("https://three.example/hls/livestream/index.m3u8?token=tok3"),
	}
	thirdOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{three})
	if _, err := f.store.ApplyLineup(ctx, restored.ID, restored.ConfigGeneration, livetv.Lineup{Channels: thirdOnly}); err != nil {
		t.Fatal(err)
	}
	var sawThree, sawRestored bool
	for _, c := range readAll(t, f, restored.ID, livetv.SourceChannelQuery{}) {
		switch {
		case c.ID == restoredID:
			sawRestored = true
			if c.Present || !c.Enabled || c.Name != "My Restored One" {
				t.Fatalf("restored row was reused or altered by third host: %+v", c)
			}
		case c.SourceName == "Station Three":
			sawThree = true
			if c.ID == restoredID || !c.Present || c.Enabled || c.Name != "Station Three" {
				t.Fatalf("third host inherited restored channel state: %+v", c)
			}
		}
	}
	if !sawRestored || !sawThree {
		t.Fatalf("expected both retired restored row (%t) and new third host (%t)", sawRestored, sawThree)
	}

	// Control A: A restored base-keyed channel refreshed without a collision
	// (including a single-host domain move) keeps its ID, override, and enabled
	// switch normally.
	normalRestore := f.playlist("host-collision-normal-restore")
	if _, err := f.store.ApplyLineup(ctx, normalRestore.ID, normalRestore.ConfigGeneration, livetv.Lineup{Channels: baseOnly}); err != nil {
		t.Fatal(err)
	}
	normalID := readAll(t, f, normalRestore.ID, livetv.SourceChannelQuery{})[0].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Normal Restored', name_overridden = true, enabled = true WHERE id = $1`, normalID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, normalID); err != nil {
		t.Fatal(err)
	}
	migratedHost, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{{
		Name:    "Station One",
		GuideID: "one.example",
		Address: livetv.NewSecret("https://one-migrated.example/acct2/hls/livestream/index.m3u8?token=tok2"),
	}})
	if _, err := f.store.ApplyLineup(ctx, normalRestore.ID, normalRestore.ConfigGeneration, livetv.Lineup{Channels: migratedHost}); err != nil {
		t.Fatal(err)
	}
	normalRows := readAll(t, f, normalRestore.ID, livetv.SourceChannelQuery{})
	if len(normalRows) != 1 || normalRows[0].ID != normalID || normalRows[0].Name != "My Normal Restored" || !normalRows[0].Enabled || !normalRows[0].Present {
		t.Fatalf("legitimate non-colliding restore lost channel assignment: %+v", normalRows)
	}

	// Control B: Already host-qualified rows survive a restore even when a
	// colliding peer is absent on the first refresh back.
	hostRestore := f.playlist("host-collision-host-restore")
	if _, err := f.store.ApplyLineup(ctx, hostRestore.ID, hostRestore.ConfigGeneration, livetv.Lineup{Channels: both}); err != nil {
		t.Fatal(err)
	}
	hostByName := map[string]livetv.SourceChannel{}
	for _, c := range readAll(t, f, hostRestore.ID, livetv.SourceChannelQuery{}) {
		hostByName[c.SourceName] = c
	}
	hostOneID, hostTwoID := hostByName["Station One"].ID, hostByName["Station Two"].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Host One', name_overridden = true, enabled = true WHERE id = $1`, hostOneID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = ANY($1)`, []string{hostOneID, hostTwoID}); err != nil {
		t.Fatal(err)
	}
	oneOnlyAfterRestore, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{one("acct3", "tok4")})
	if _, err := f.store.ApplyLineup(ctx, hostRestore.ID, hostRestore.ConfigGeneration, livetv.Lineup{Channels: oneOnlyAfterRestore}); err != nil {
		t.Fatal(err)
	}
	for _, c := range readAll(t, f, hostRestore.ID, livetv.SourceChannelQuery{}) {
		switch c.ID {
		case hostOneID:
			if !c.Present || !c.Enabled || c.Name != "My Host One" {
				t.Fatalf("restored host-qualified Station One lost assignment: %+v", c)
			}
		case hostTwoID:
			if c.Present {
				t.Fatalf("absent host-qualified Station Two should remain absent: %+v", c)
			}
		default:
			t.Fatalf("unexpected channel created after host-qualified restore: %+v", c)
		}
	}

	// Control C: A held refresh on a restored source must not retire the
	// restored base key before a refresh is actually applied.
	heldSrc := f.playlist("host-collision-held-restore")
	fullEntries := make([]livetv.PlaylistEntry, 0, livetv.HoldMinAbsent+10)
	fullEntries = append(fullEntries, one("acct1", "tok1"))
	for i := range livetv.HoldMinAbsent + 9 {
		fullEntries = append(fullEntries, livetv.PlaylistEntry{
			Name:    fmt.Sprintf("Other %d", i),
			GuideID: fmt.Sprintf("other-%d.example", i),
			Address: livetv.NewSecret(fmt.Sprintf("https://other.example/live/ch-%d/index.m3u8", i)),
		})
	}
	fullLineup, _ := livetv.ChannelKeys(fullEntries)
	if _, err := f.store.ApplyLineup(ctx, heldSrc.ID, heldSrc.ConfigGeneration, livetv.Lineup{Channels: fullLineup}); err != nil {
		t.Fatal(err)
	}
	var heldOneID string
	for _, c := range readAll(t, f, heldSrc.ID, livetv.SourceChannelQuery{}) {
		if c.SourceName == "Station One" {
			heldOneID = c.ID
			break
		}
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Held One', name_overridden = true, enabled = true WHERE id = $1`, heldOneID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, heldSrc.ID); err != nil {
		t.Fatal(err)
	}
	var heldErr *livetv.HeldError
	if _, err := f.store.ApplyLineup(ctx, heldSrc.ID, heldSrc.ConfigGeneration, livetv.Lineup{Channels: both}); !errors.As(err, &heldErr) || heldErr.Code != livetv.HeldShrank {
		t.Fatalf("degraded colliding refresh was not held: %v", err)
	}
	if _, err := f.store.ApplyLineup(ctx, heldSrc.ID, heldSrc.ConfigGeneration, livetv.Lineup{Channels: fullLineup}); err != nil {
		t.Fatal(err)
	}
	var recoveredHeld bool
	for _, c := range readAll(t, f, heldSrc.ID, livetv.SourceChannelQuery{}) {
		if c.ID == heldOneID {
			recoveredHeld = true
			if !c.Present || !c.Enabled || c.Name != "My Held One" {
				t.Fatalf("held refresh prematurely retired restored base key: %+v", c)
			}
		}
	}
	if !recoveredHeld {
		t.Fatalf("restored channel %s missing after recovery from hold", heldOneID)
	}

	// 8. Legacy query-only row upgrades directly to a host-qualified key when
	// another host collides on the same folder+query stream id.
	legacySrc := f.playlist("host-collision-legacy")
	legacyOne := livetv.PlaylistEntry{
		Name:    "Legacy One",
		GuideID: "legacy-one.example",
		Address: livetv.NewSecret("https://one.example/live/101/index.m3u8?quality=hd&token=old"),
	}
	legacyTwo := livetv.PlaylistEntry{
		Name:    "Legacy Two",
		GuideID: "legacy-two.example",
		Address: livetv.NewSecret("https://two.example/live/101/index.m3u8?quality=hd&token=new"),
	}
	oldRow := livetv.LineupChannel{
		Key:       "loc:658c1f13092c3913",
		KeyMethod: livetv.KeyLocator,
		Name:      legacyOne.Name,
		GuideID:   legacyOne.GuideID,
		Locator:   legacyOne.Address,
	}
	if _, err := f.store.ApplyLineup(ctx, legacySrc.ID, legacySrc.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{oldRow}}); err != nil {
		t.Fatal(err)
	}
	legacyID := readAll(t, f, legacySrc.ID, livetv.SourceChannelQuery{})[0].ID
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Legacy One', name_overridden = true, enabled = true WHERE id = $1`, legacyID); err != nil {
		t.Fatal(err)
	}
	upgraded, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{
		legacyTwo,
		{Name: legacyOne.Name, GuideID: legacyOne.GuideID, Address: livetv.NewSecret("https://one.example/live/101/index.m3u8?quality=hd&token=new")},
	})
	if _, err := f.store.ApplyLineup(ctx, legacySrc.ID, legacySrc.ConfigGeneration, livetv.Lineup{Channels: upgraded}); err != nil {
		t.Fatal(err)
	}
	legacyRows := readAll(t, f, legacySrc.ID, livetv.SourceChannelQuery{})
	if len(legacyRows) != 2 || legacyRows[0].ID != legacyID || legacyRows[0].Name != "My Legacy One" || !legacyRows[0].Enabled {
		t.Fatalf("legacy query-only row did not upgrade cleanly across colliding hosts: %+v", legacyRows)
	}

	sampleA := livetv.PlaylistEntry{
		Name:    "Sample A",
		GuideID: "sample-a.example",
		Address: livetv.NewSecret("https://one.example/hls/sample/index.m3u8?quality=hd"),
	}
	sampleB := livetv.PlaylistEntry{
		Name:    "Sample B",
		GuideID: "sample-b.example",
		Address: livetv.NewSecret("https://two.example/hls/sample/index.m3u8?quality=hd"),
	}
	sampleC := livetv.PlaylistEntry{
		Name:    "Sample C",
		GuideID: "sample-c.example",
		Address: livetv.NewSecret("https://three.example/hls/sample/index.m3u8?quality=hd"),
	}
	queryOnlyX := livetv.PlaylistEntry{
		Name:    "Station X",
		GuideID: "station-x.example",
		Address: livetv.NewSecret("https://other.example/index.m3u8?quality=hd"),
	}
	legacySampleRow := livetv.LineupChannel{
		Key:       "loc:658c1f13092c3913",
		KeyMethod: livetv.KeyLocator,
		Name:      sampleA.Name,
		GuideID:   sampleA.GuideID,
		Locator:   sampleA.Address,
	}

	// 9. Occupied legacy query-only duplicate (with locator intact) reinserted
	// by an older server must not be reused by a later third host C alone.
	t.Run("occupied_legacy_row_not_reused", func(t *testing.T) {
		s := f.playlist("occupied-legacy")
		aOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA})
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: aOnly}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: append(slices.Clone(aOnly), legacySampleRow)}); err != nil {
			t.Fatal(err)
		}
		var legacyRowID string
		for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
			if c.SourceChannelID == legacySampleRow.Key {
				legacyRowID = c.ID
				break
			}
		}
		if legacyRowID == "" {
			t.Fatal("missing reinserted legacy row")
		}
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Occupied Legacy A', name_overridden = true, enabled = true WHERE id = $1`, legacyRowID); err != nil {
			t.Fatal(err)
		}
		ab, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA, sampleB})
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: ab}); err != nil {
			t.Fatal(err)
		}
		cOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleC})
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: cOnly}); err != nil {
			t.Fatal(err)
		}
		var sawLegacy, sawC bool
		for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
			switch {
			case c.ID == legacyRowID:
				sawLegacy = true
				if c.Present || !c.Enabled || c.Name != "My Occupied Legacy A" {
					t.Fatalf("occupied legacy row was reused by C: %+v", c)
				}
			case c.SourceName == "Sample C":
				sawC = true
				if c.ID == legacyRowID || !c.Present || c.Enabled || c.Name != "Sample C" {
					t.Fatalf("Sample C inherited occupied legacy row: %+v", c)
				}
			}
		}
		if !sawLegacy || !sawC {
			t.Fatalf("expected both retired legacy row (%t) and new Sample C (%t)", sawLegacy, sawC)
		}
	})

	// 10. Restored legacy query-only row without locator must not be inherited
	// by a root query-only station X after an A+B collision, in the same
	// initial A+B+X refresh, or alongside a non-colliding folder channel.
	assertRestoredLegacyProtected := func(t *testing.T, name string, refreshes ...[]livetv.PlaylistEntry) {
		t.Helper()
		s := f.playlist(name)
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{legacySampleRow}}); err != nil {
			t.Fatal(err)
		}
		id := readAll(t, f, s.ID, livetv.SourceChannelQuery{})[0].ID
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Restored Legacy A', name_overridden = true, enabled = true WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, id); err != nil {
			t.Fatal(err)
		}
		for _, entries := range refreshes {
			lineup, _ := livetv.ChannelKeys(entries)
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: lineup}); err != nil {
				t.Fatal(err)
			}
		}
		var sawLegacy, sawX bool
		for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
			switch {
			case c.ID == id:
				sawLegacy = true
				if c.Present || !c.Enabled || c.Name != "My Restored Legacy A" {
					t.Fatalf("restored legacy row was reused by X: %+v", c)
				}
			case c.SourceName == "Station X":
				sawX = true
				if c.ID == id || !c.Present || c.Enabled || c.Name != "Station X" {
					t.Fatalf("Station X inherited restored legacy row: %+v", c)
				}
			}
		}
		if !sawLegacy || !sawX {
			t.Fatalf("expected both retired legacy row (%t) and new Station X (%t)", sawLegacy, sawX)
		}
	}
	t.Run("restored_legacy_after_collision_then_query_only", func(t *testing.T) {
		assertRestoredLegacyProtected(t, "restored-legacy-after-collision",
			[]livetv.PlaylistEntry{sampleA, sampleB},
			[]livetv.PlaylistEntry{queryOnlyX},
		)
	})
	t.Run("restored_legacy_with_query_only_in_initial_refresh", func(t *testing.T) {
		assertRestoredLegacyProtected(t, "restored-legacy-initial-x",
			[]livetv.PlaylistEntry{sampleA, sampleB, queryOnlyX},
		)
	})
	t.Run("restored_legacy_non_colliding_folder_with_query_only", func(t *testing.T) {
		assertRestoredLegacyProtected(t, "restored-legacy-noncolliding-x",
			[]livetv.PlaylistEntry{sampleA, queryOnlyX},
		)
	})

	// Controls D & E: Legitimate genuinely query-only stations keep their
	// identity both on a non-ambiguous restore (X alone) and when their stored
	// locator is intact alongside folder-scoped stations.
	t.Run("legitimate_query_only_controls", func(t *testing.T) {
		// Control D: restored X alone.
		sRestore := f.playlist("legit-query-restore")
		xOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{queryOnlyX})
		if _, err := f.store.ApplyLineup(ctx, sRestore.ID, sRestore.ConfigGeneration, livetv.Lineup{Channels: xOnly}); err != nil {
			t.Fatal(err)
		}
		xID := readAll(t, f, sRestore.ID, livetv.SourceChannelQuery{})[0].ID
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Restored Query X', name_overridden = true, enabled = true WHERE id = $1`, xID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, xID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.ApplyLineup(ctx, sRestore.ID, sRestore.ConfigGeneration, livetv.Lineup{Channels: xOnly}); err != nil {
			t.Fatal(err)
		}
		rowsD := readAll(t, f, sRestore.ID, livetv.SourceChannelQuery{})
		if len(rowsD) != 1 || rowsD[0].ID != xID || rowsD[0].Name != "My Restored Query X" || !rowsD[0].Enabled || !rowsD[0].Present {
			t.Fatalf("Control D (restored query-only X alone) lost assignment: %+v", rowsD)
		}

		// Control E: intact X alongside folder-scoped station A.
		sIntact := f.playlist("legit-query-intact")
		if _, err := f.store.ApplyLineup(ctx, sIntact.ID, sIntact.ConfigGeneration, livetv.Lineup{Channels: xOnly}); err != nil {
			t.Fatal(err)
		}
		xIntactID := readAll(t, f, sIntact.ID, livetv.SourceChannelQuery{})[0].ID
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Intact Query X', name_overridden = true, enabled = true WHERE id = $1`, xIntactID); err != nil {
			t.Fatal(err)
		}
		withFolder, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA, queryOnlyX})
		if _, err := f.store.ApplyLineup(ctx, sIntact.ID, sIntact.ConfigGeneration, livetv.Lineup{Channels: withFolder}); err != nil {
			t.Fatal(err)
		}
		var sawIntactX bool
		for _, c := range readAll(t, f, sIntact.ID, livetv.SourceChannelQuery{}) {
			if c.ID == xIntactID {
				sawIntactX = true
				if !c.Present || !c.Enabled || c.Name != "My Intact Query X" {
					t.Fatalf("Control E (intact query-only X with folder station) lost assignment: %+v", c)
				}
			}
		}
		if !sawIntactX {
			t.Fatalf("Control E missing original query-only row %s", xIntactID)
		}
	})

	// 11. When both a current folder base row and a stale legacy query-only row
	// exist for A, refreshing [X, Y, B, A] where X/Y collide on the root
	// query-only key must still award A its confirmed current base row
	// independent of document order.
	t.Run("current_base_wins_over_stale_legacy_any_order", func(t *testing.T) {
		queryOnlyY := livetv.PlaylistEntry{
			Name:    "Station Y",
			GuideID: "station-y.example",
			Address: livetv.NewSecret("https://second.example/index.m3u8?quality=hd"),
		}
		for _, tc := range []struct {
			name    string
			entries []livetv.PlaylistEntry
		}{
			{name: "xy_before_ba", entries: []livetv.PlaylistEntry{queryOnlyX, queryOnlyY, sampleB, sampleA}},
			{name: "ab_before_xy", entries: []livetv.PlaylistEntry{sampleA, sampleB, queryOnlyX, queryOnlyY}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := f.playlist("base-over-legacy-" + tc.name)
				aOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA})
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: aOnly}); err != nil {
					t.Fatal(err)
				}
				baseID := readAll(t, f, s.ID, livetv.SourceChannelQuery{})[0].ID
				if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Current Base A', name_overridden = true, enabled = true WHERE id = $1`, baseID); err != nil {
					t.Fatal(err)
				}
				// Older server reinserts A under the legacy query-only key.
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: append(slices.Clone(aOnly), legacySampleRow)}); err != nil {
					t.Fatal(err)
				}
				var staleLegacyID string
				for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
					if c.SourceChannelID == legacySampleRow.Key {
						staleLegacyID = c.ID
						break
					}
				}
				if staleLegacyID == "" || staleLegacyID == baseID {
					t.Fatalf("missing distinct stale legacy row: base=%s legacy=%s", baseID, staleLegacyID)
				}
				if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Stale Legacy A', name_overridden = true, enabled = true WHERE id = $1`, staleLegacyID); err != nil {
					t.Fatal(err)
				}
				mixed, _ := livetv.ChannelKeys(tc.entries)
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: mixed}); err != nil {
					t.Fatal(err)
				}
				presentByName := map[string]livetv.SourceChannel{}
				var sawBase, sawLegacy bool
				for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
					if c.Present {
						presentByName[c.SourceName] = c
					}
					switch c.ID {
					case baseID:
						sawBase = true
						if !c.Present || !c.Enabled || c.Name != "My Current Base A" || c.SourceName != "Sample A" {
							t.Fatalf("current base row did not stay with Sample A: %+v", c)
						}
					case staleLegacyID:
						sawLegacy = true
						if c.Present || !c.Enabled || c.Name != "My Stale Legacy A" {
							t.Fatalf("stale legacy row was not retired absent: %+v", c)
						}
					}
				}
				if !sawBase || !sawLegacy || len(presentByName) != 4 {
					t.Fatalf("unexpected channel set: sawBase=%t sawLegacy=%t present=%+v", sawBase, sawLegacy, presentByName)
				}
				if presentByName["Sample A"].ID != baseID {
					t.Fatalf("Sample A got %s instead of current base %s", presentByName["Sample A"].ID, baseID)
				}
				for _, name := range []string{"Sample B", "Station X", "Station Y"} {
					c, ok := presentByName[name]
					if !ok || c.ID == baseID || c.ID == staleLegacyID || c.Enabled {
						t.Fatalf("%s got unexpected row: %+v", name, c)
					}
				}
			})
		}
	})

	// 12. If an older server (without BaseKey/HostKey) reinserts A under its
	// unqualified base key beside an existing host-qualified row for A, a later
	// single-host refresh for C must not inherit that base row's ID or overrides.
	t.Run("older_server_base_duplicate_not_reused_by_third_host", func(t *testing.T) {
		s := f.playlist("older-server-base-dup")
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: both}); err != nil {
			t.Fatal(err)
		}
		// Simulate an older server (5508fa163) applying A alone without BaseKey/HostKey.
		aBaseKey, aLegacyKey := livetv.LocatorKeys(one("acct2", "tok2").Address)
		olderServerA := livetv.LineupChannel{
			Key:       aBaseKey,
			KeyMethod: livetv.KeyLocator,
			LegacyKey: aLegacyKey,
			GuideID:   "one.example",
			Name:      "Station One",
			Locator:   one("acct2", "tok2").Address,
		}
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{olderServerA}}); err != nil {
			t.Fatal(err)
		}
		var olderBaseID string
		for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
			if c.SourceChannelID == aBaseKey {
				olderBaseID = c.ID
				break
			}
		}
		if olderBaseID == "" {
			t.Fatal("missing older-server base row")
		}
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Older Base A', name_overridden = true, enabled = true WHERE id = $1`, olderBaseID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: thirdOnly}); err != nil {
			t.Fatal(err)
		}
		var sawOlderBase, sawThree bool
		for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
			switch {
			case c.ID == olderBaseID:
				sawOlderBase = true
				if c.Present || !c.Enabled || c.Name != "My Older Base A" {
					t.Fatalf("older-server base row was reused by C: %+v", c)
				}
			case c.SourceName == "Station Three":
				sawThree = true
				if c.ID == olderBaseID || !c.Present || c.Enabled || c.Name != "Station Three" {
					t.Fatalf("Station Three inherited older-server base row: %+v", c)
				}
			}
		}
		if !sawOlderBase || !sawThree {
			t.Fatalf("expected both retired older-server base row (%t) and new Station Three (%t)", sawOlderBase, sawThree)
		}
	})

	// 13. Persisted collision history must protect an older-server base row
	// (and an older-server legacy query-only duplicate) even when its locator
	// is deleted, all source locators are deleted (full restore), or its
	// ciphertext is unreadable — with or without guide IDs across both URL
	// shapes.
	t.Run("persisted_collision_protects_unverified_base_and_legacy_rows", func(t *testing.T) {
		newSubPlaylist := func(t *testing.T, name string) livetv.Source {
			t.Helper()
			config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{
				Location:     livetv.Location{URL: livetv.NewSecret("http://lists.example/acct-name/acct-pass/list")},
				Headers:      map[string]livetv.Secret{"X-Token": livetv.NewSecret("header-secret")},
				AllowPrivate: true,
			}}
			src, err := f.store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(f.prefix + name), Config: &config})
			if err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, src.ID)
			})
			return src
		}
		type shape struct {
			name string
			path string
		}
		shapes := []shape{
			{name: "path_only", path: "/hls/livestream/index.m3u8"},
			{name: "folder_query", path: "/hls/sample/index.m3u8?quality=hd"},
		}
		locatorModes := []string{"delete_row_locator", "delete_all_locators", "corrupt_row_locator"}
		for _, sh := range shapes {
			for _, withGuide := range []bool{true, false} {
				for _, mode := range locatorModes {
					for _, reversedAB := range []bool{false, true} {
						guideTag := "no_guide"
						if withGuide {
							guideTag = "with_guide"
						}
						orderTag := "ab"
						if reversedAB {
							orderTag = "ba"
						}
						subName := fmt.Sprintf("%s_%s_%s_%s", sh.name, guideTag, mode, orderTag)
						t.Run(subName, func(t *testing.T) {
							s := newSubPlaylist(t, "persisted-base-"+subName)
							makeEntry := func(host, name, guide string) livetv.PlaylistEntry {
								if !withGuide {
									guide = ""
								}
								return livetv.PlaylistEntry{
									Name:    name,
									GuideID: guide,
									Address: livetv.NewSecret("https://" + host + sh.path),
								}
							}
							entryA := makeEntry("one.example", "Station A", "a.example")
							entryB := makeEntry("two.example", "Station B", "b.example")
							entryC := makeEntry("three.example", "Station C", "c.example")
							initial := []livetv.PlaylistEntry{entryA, entryB}
							if reversedAB {
								initial = []livetv.PlaylistEntry{entryB, entryA}
							}
							abLineup, _ := livetv.ChannelKeys(initial)
							if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: abLineup}); err != nil {
								t.Fatal(err)
							}
							// Simulate older server (5508fa163) applying A alone.
							aBase, aLegacy := livetv.LocatorKeys(entryA.Address)
							olderA := livetv.LineupChannel{
								Key:       aBase,
								KeyMethod: livetv.KeyLocator,
								LegacyKey: aLegacy,
								GuideID:   entryA.GuideID,
								Name:      entryA.Name,
								Locator:   entryA.Address,
							}
							if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{olderA}}); err != nil {
								t.Fatal(err)
							}
							var baseID string
							for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
								if c.SourceChannelID == aBase {
									baseID = c.ID
									break
								}
							}
							if baseID == "" {
								t.Fatal("missing older-server base row")
							}
							if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Older Base A', name_overridden = true, enabled = true WHERE id = $1`, baseID); err != nil {
								t.Fatal(err)
							}
							switch mode {
							case "delete_row_locator":
								if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, baseID); err != nil {
									t.Fatal(err)
								}
							case "delete_all_locators":
								if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, s.ID); err != nil {
									t.Fatal(err)
								}
							case "corrupt_row_locator":
								if _, err := f.pool.Exec(ctx, `UPDATE tv_channel_locators SET locator_ciphertext = 'unreadable-ciphertext' WHERE channel_id = $1`, baseID); err != nil {
									t.Fatal(err)
								}
							}
							cLineup, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{entryC})
							if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: cLineup}); err != nil {
								t.Fatal(err)
							}
							var sawBase, sawC bool
							for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
								switch {
								case c.ID == baseID:
									sawBase = true
									if c.Present || !c.Enabled || c.Name != "My Older Base A" {
										t.Fatalf("unverified base row was reused by C: %+v", c)
									}
								case c.SourceName == "Station C":
									sawC = true
									if c.ID == baseID || !c.Present || c.Enabled || c.Name != "Station C" {
										t.Fatalf("Station C inherited unverified base row: %+v", c)
									}
								}
							}
							if !sawBase || !sawC {
								t.Fatalf("expected both retired base row (%t) and new Station C (%t)", sawBase, sawC)
							}
						})
					}
				}
			}
		}

		// Restored legacy query-only duplicate alongside persisted collision
		// history must not transfer overrides to X alone at /index.m3u8?quality=hd.
		for _, mode := range locatorModes {
			t.Run("restored_legacy_duplicate_to_x_alone_"+mode, func(t *testing.T) {
				s := newSubPlaylist(t, "persisted-legacy-x-"+mode)
				ab, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA, sampleB})
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: ab}); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{legacySampleRow}}); err != nil {
					t.Fatal(err)
				}
				var legacyRowID string
				for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
					if c.SourceChannelID == legacySampleRow.Key {
						legacyRowID = c.ID
						break
					}
				}
				if legacyRowID == "" {
					t.Fatal("missing legacy row")
				}
				if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Restored Legacy Dup', name_overridden = true, enabled = true WHERE id = $1`, legacyRowID); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "delete_row_locator":
					if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, legacyRowID); err != nil {
						t.Fatal(err)
					}
				case "delete_all_locators":
					if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, s.ID); err != nil {
						t.Fatal(err)
					}
				case "corrupt_row_locator":
					if _, err := f.pool.Exec(ctx, `UPDATE tv_channel_locators SET locator_ciphertext = 'unreadable-ciphertext' WHERE channel_id = $1`, legacyRowID); err != nil {
						t.Fatal(err)
					}
				}
				xOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{queryOnlyX})
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: xOnly}); err != nil {
					t.Fatal(err)
				}
				var sawLegacy, sawX bool
				for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
					switch {
					case c.ID == legacyRowID:
						sawLegacy = true
						if c.Present || !c.Enabled || c.Name != "My Restored Legacy Dup" {
							t.Fatalf("restored legacy duplicate was reused by X alone: %+v", c)
						}
					case c.SourceName == "Station X":
						sawX = true
						if c.ID == legacyRowID || !c.Present || c.Enabled || c.Name != "Station X" {
							t.Fatalf("Station X inherited restored legacy duplicate: %+v", c)
						}
					}
				}
				if !sawLegacy || !sawX {
					t.Fatalf("expected both retired legacy row (%t) and new Station X (%t)", sawLegacy, sawX)
				}
			})
		}

		// Non-colliding folder sibling with intact locator also protects an
		// unverified legacy query-only duplicate from transferring overrides to
		// X alone.
		t.Run("non_colliding_folder_sibling_protects_unverified_legacy_to_x_alone", func(t *testing.T) {
			s := newSubPlaylist(t, "sibling-legacy-x")
			aOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA})
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: append(slices.Clone(aOnly), legacySampleRow)}); err != nil {
				t.Fatal(err)
			}
			var legacyRowID string
			for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
				if c.SourceChannelID == legacySampleRow.Key {
					legacyRowID = c.ID
					break
				}
			}
			if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Sibling Legacy Dup', name_overridden = true, enabled = true WHERE id = $1`, legacyRowID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id = $1`, legacyRowID); err != nil {
				t.Fatal(err)
			}
			xOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{queryOnlyX})
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: xOnly}); err != nil {
				t.Fatal(err)
			}
			var sawLegacy, sawX bool
			for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
				switch {
				case c.ID == legacyRowID:
					sawLegacy = true
					if c.Present || !c.Enabled || c.Name != "My Sibling Legacy Dup" {
						t.Fatalf("unverified legacy sibling row was reused by X alone: %+v", c)
					}
				case c.SourceName == "Station X":
					sawX = true
					if c.ID == legacyRowID || !c.Present || c.Enabled || c.Name != "Station X" {
						t.Fatalf("Station X inherited unverified legacy sibling row: %+v", c)
					}
				}
			}
			if !sawLegacy || !sawX {
				t.Fatalf("expected both retired legacy row (%t) and new Station X (%t)", sawLegacy, sawX)
			}
		})

		// Percent-encoded filename whose stream ID equals a superseded legacy
		// query-only key (while LegacyKey is empty) must still see persisted
		// legacy supersession after a full restore and must not inherit the
		// legacy row's ID or settings.
		t.Run("percent_encoded_current_key_matches_superseded_legacy_key", func(t *testing.T) {
			s := newSubPlaylist(t, "encoded-legacy-x")
			ab, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA, sampleB})
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: ab}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{legacySampleRow}}); err != nil {
				t.Fatal(err)
			}
			var legacyRowID string
			for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
				if c.SourceChannelID == legacySampleRow.Key {
					legacyRowID = c.ID
					break
				}
			}
			if legacyRowID == "" {
				t.Fatal("missing legacy row")
			}
			if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Encoded Legacy A', name_overridden = true, enabled = true WHERE id = $1`, legacyRowID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.pool.Exec(ctx, `DELETE FROM tv_channel_locators WHERE channel_id IN (SELECT id FROM tv_channels WHERE source_id = $1)`, s.ID); err != nil {
				t.Fatal(err)
			}
			encodedX := livetv.PlaylistEntry{
				Name:    "Encoded X",
				GuideID: "encoded-x.example",
				Address: livetv.NewSecret("https://other.example/%3Fquality=hd.m3u8"),
			}
			xLineup, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{encodedX})
			if len(xLineup) != 1 || xLineup[0].LegacyKey != "" || xLineup[0].Key != legacySampleRow.Key {
				t.Fatalf("unexpected encoded X keying: %+v (want empty LegacyKey and Key=%s)", xLineup, legacySampleRow.Key)
			}
			if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: xLineup}); err != nil {
				t.Fatal(err)
			}
			var sawLegacy, sawX bool
			for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
				switch {
				case c.ID == legacyRowID:
					sawLegacy = true
					if c.Present || !c.Enabled || c.Name != "My Encoded Legacy A" {
						t.Fatalf("restored legacy row was reused by encoded X: %+v", c)
					}
				case c.SourceName == "Encoded X":
					sawX = true
					if c.ID == legacyRowID || !c.Present || c.Enabled || c.Name != "Encoded X" {
						t.Fatalf("Encoded X inherited restored legacy row: %+v", c)
					}
				}
			}
			if !sawLegacy || !sawX {
				t.Fatalf("expected both retired legacy row (%t) and new Encoded X (%t)", sawLegacy, sawX)
			}
		})

		// Scaling: restoring 2,000 query-only channels where half are missing
		// locators must build the stored legacy-sibling index at most once per
		// refresh (O(N), not O(N^2)).
		t.Run("unverified_query_only_restore_scales_linearly", func(t *testing.T) {
			const n = 2000
			existing := make(map[string]importedChannel, n)
			entries := make([]livetv.PlaylistEntry, n)
			for i := range n {
				addr := fmt.Sprintf("https://scale.example/index.m3u8?quality=q%d", i)
				entries[i] = livetv.PlaylistEntry{
					Name:    fmt.Sprintf("Query %d", i),
					Address: livetv.NewSecret(addr),
				}
				key, _ := livetv.LocatorKeys(entries[i].Address)
				id := fmt.Sprintf("ch-%d", i)
				var loc string
				if i%2 == 0 {
					enc, err := f.store.cipher.Encrypt(addr, locatorAAD(id))
					if err != nil {
						t.Fatal(err)
					}
					loc = enc
				}
				existing[key] = importedChannel{
					id:        id,
					key:       key,
					keyMethod: string(livetv.KeyLocator),
					present:   true,
					locator:   loc,
				}
			}
			chans, _ := livetv.ChannelKeys(entries)
			lineup := livetv.Lineup{Channels: chans}
			start := time.Now()
			if err := f.store.resolveLegacyKeys(existing, &lineup); err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			if len(existing) != n {
				t.Fatalf("expected %d rows preserved, got %d", n, len(existing))
			}
			// O(N) should complete in tens of milliseconds; O(N^2) took ~4.7s.
			if elapsed > 500*time.Millisecond {
				t.Fatalf("resolveLegacyKeys on %d half-restored query-only channels took %v (want linear O(N) < 500ms)", n, elapsed)
			}
		})

		// Persisted identity across sibling expiry: when legacy A (or an older-
		// server base row) is reconciled while an absent host-qualified sibling
		// B still proves a base collision, A must move onto its host-qualified
		// key so expiring B before A does not let a later third host C steal
		// A's ID, enabled flag, or overrides.
		t.Run("persisted_identity_survives_host_sibling_expiry", func(t *testing.T) {
			samplePeer := livetv.PlaylistEntry{
				Name:    "Sample Peer",
				GuideID: "peer-sample.example",
				Address: livetv.NewSecret("https://peer.example/hls/sample/index.m3u8?quality=hd"),
			}
			sampleC := livetv.PlaylistEntry{
				Name:    "Sample C",
				GuideID: "sample-c.example",
				Address: livetv.NewSecret("https://three.example/hls/sample/index.m3u8?quality=hd"),
			}
			otherFolderD := livetv.PlaylistEntry{
				Name:    "Other Folder D",
				GuideID: "other-d.example",
				Address: livetv.NewSecret("https://other.example/hls/other/index.m3u8?quality=hd"),
			}
			otherUnrelated := livetv.PlaylistEntry{
				Name:    "Other Unrelated",
				GuideID: "other-u.example",
				Address: livetv.NewSecret("https://other.example/hls/unrelated/index.m3u8"),
			}
			_, _, hostA := livetv.LocatorIdentities(sampleA.Address)
			baseA, legacyA := livetv.LocatorKeys(sampleA.Address)
			olderBaseA := livetv.LineupChannel{
				Key:       baseA,
				KeyMethod: livetv.KeyLocator,
				LegacyKey: legacyA,
				GuideID:   sampleA.GuideID,
				Name:      sampleA.Name,
				Locator:   sampleA.Address,
			}

			enableExpiry := func(t *testing.T, name string) livetv.Source {
				t.Helper()
				s := newSubPlaylist(t, name)
				on := true
				never := time.Duration(0)
				oneDay := 1
				return f.edit(s, livetv.SourceEdit{
					Enabled:                 &on,
					RefreshInterval:         &never,
					RemoveUnlistedAfterDays: &oneDay,
				})
			}
			advanceClock := func(t *testing.T, sourceID string, d time.Duration) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET removal_clock_at = removal_clock_at - make_interval(secs => $2) WHERE id = $1`, sourceID, d.Seconds()); err != nil {
					t.Fatal(err)
				}
			}

			cases := []struct {
				name       string
				seedA      livetv.LineupChannel
				interloper livetv.PlaylistEntry
			}{
				{
					name:       "legacy_moved_on_shared_legacy_folder_refresh",
					seedA:      legacySampleRow,
					interloper: otherFolderD,
				},
				{
					name:       "legacy_coexisting_on_unrelated_refresh",
					seedA:      legacySampleRow,
					interloper: otherUnrelated,
				},
				{
					name:       "base_coexisting_on_unrelated_refresh",
					seedA:      olderBaseA,
					interloper: otherUnrelated,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					s := enableExpiry(t, "expiry-"+tc.name)
					// 1. Establish persisted host-qualified collision on /hls/sample/index.m3u8?quality=hd via B + Peer.
					bPeer, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleB, samplePeer})
					if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: bPeer}); err != nil {
						t.Fatal(err)
					}
					var siblingIDs []string
					for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
						siblingIDs = append(siblingIDs, c.ID)
					}
					if len(siblingIDs) != 2 {
						t.Fatalf("want 2 host-qualified siblings, got %d", len(siblingIDs))
					}

					// 2. Older server inserts A under legacy/base key, marking B + Peer absent at clock 0.
					if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{tc.seedA}}); err != nil {
						t.Fatal(err)
					}
					var aID string
					for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
						if c.SourceChannelID == tc.seedA.Key {
							aID = c.ID
							break
						}
					}
					if aID == "" {
						t.Fatal("missing seeded row A")
					}
					if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Expiry A', name_overridden = true, enabled = true WHERE id = $1`, aID); err != nil {
						t.Fatal(err)
					}

					// 3. Advance 12h and refresh a different folder: absent B + Peer still prove A's base collision,
					// and A becomes absent 12h after B + Peer.
					interLineup, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{tc.interloper})
					advanceClock(t, s.ID, 12*time.Hour)
					if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: interLineup}); err != nil {
						t.Fatal(err)
					}

					// 4. Advance 14h (26h for B + Peer >= 1d; 14h for A < 1d) and refresh again so B + Peer expire while A stays.
					advanceClock(t, s.ID, 14*time.Hour)
					res, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: interLineup})
					if err != nil {
						t.Fatal(err)
					}
					if res.Removed != 2 {
						t.Fatalf("expected both absent host siblings to expire (Removed=2), got %+v", res)
					}
					var retainedA *livetv.SourceChannel
					for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
						for _, sid := range siblingIDs {
							if c.ID == sid {
								t.Fatalf("sibling %s was not expired", sid)
							}
						}
						if c.ID == aID {
							cc := c
							retainedA = &cc
						}
					}
					if retainedA == nil {
						t.Fatal("expected A to be retained when B expired")
					}

					// 5. Import C alone on the same path as A: C must not inherit A's ID, enabled state, or name override.
					cOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleC})
					if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: cOnly}); err != nil {
						t.Fatal(err)
					}
					var sawA, sawC bool
					for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
						switch {
						case c.ID == aID:
							sawA = true
							if c.Present || !c.Enabled || c.Name != "My Expiry A" || c.SourceChannelID != hostA {
								t.Fatalf("A was reused or lost host key after sibling expiry: %+v (want hostKey=%s)", c, hostA)
							}
						case c.SourceName == "Sample C":
							sawC = true
							if c.ID == aID || !c.Present || c.Enabled || c.Name != "Sample C" {
								t.Fatalf("C inherited A's identity after sibling expiry: %+v", c)
							}
						}
					}
					if !sawA || !sawC {
						t.Fatalf("expected both retained A (%t) and new C (%t)", sawA, sawC)
					}

					// 6. Returning A alone still recovers A's original ID, enabled state, and name override.
					aOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleA})
					if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: aOnly}); err != nil {
						t.Fatal(err)
					}
					var returnedA *livetv.SourceChannel
					for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
						if c.ID == aID {
							cc := c
							returnedA = &cc
							break
						}
					}
					if returnedA == nil || !returnedA.Present || !returnedA.Enabled || returnedA.Name != "My Expiry A" || returnedA.SourceChannelID != hostA {
						t.Fatalf("returning A did not preserve identity: %+v", returnedA)
					}
				})
			}

			// Control: without any host-qualified collision history, migrating legacy A
			// during a different-folder refresh must keep A on its unqualified base key
			// so an ordinary single-provider domain move still preserves A's identity.
			t.Run("ordinary_domain_move_preserved_without_collision", func(t *testing.T) {
				s := newSubPlaylist(t, "domain-move-after-legacy")
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{legacySampleRow}}); err != nil {
					t.Fatal(err)
				}
				aID := readAll(t, f, s.ID, livetv.SourceChannelQuery{})[0].ID
				if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET name = 'My Domain Move A', name_overridden = true, enabled = true WHERE id = $1`, aID); err != nil {
					t.Fatal(err)
				}
				dOnly, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{otherFolderD})
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: dOnly}); err != nil {
					t.Fatal(err)
				}
				// Provider moves domain to three.example with the same stream path.
				moved, _ := livetv.ChannelKeys([]livetv.PlaylistEntry{sampleC})
				if _, err := f.store.ApplyLineup(ctx, s.ID, s.ConfigGeneration, livetv.Lineup{Channels: moved}); err != nil {
					t.Fatal(err)
				}
				var matched *livetv.SourceChannel
				for _, c := range readAll(t, f, s.ID, livetv.SourceChannelQuery{}) {
					if c.ID == aID {
						cc := c
						matched = &cc
						break
					}
				}
				if matched == nil || !matched.Present || !matched.Enabled || matched.Name != "My Domain Move A" || matched.SourceChannelID != baseA {
					t.Fatalf("ordinary domain move after legacy migration did not preserve A on base key: %+v (want base=%s)", matched, baseA)
				}
			})
		})
	})
}
