package epg

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestGuideSourcesAreStoredEncryptedDB pins a guide source's row: created
// turned off, its address encrypted and read back only through Config, a
// new address a new generation, writes under the revision, and the bounds
// an administrator meets.
func TestGuideSourcesAreStoredEncryptedDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	const address = "https://guide.example.test/account-7/secret-9/guide.xml.gz"
	name := f.prefix + "web"
	source, err := f.store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Config: &livetv.GuideSourceConfig{
		Location: livetv.Location{URL: livetv.NewSecret(address)}, Headers: map[string]livetv.Secret{"X-Key": livetv.NewSecret("key-3")}, AllowPrivate: true}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if source.Enabled || !source.ConfigPresent || source.ConfigGeneration != 1 || source.RefreshInterval != livetv.DefaultGuideRefresh ||
		source.Status != livetv.SourceNeverRefreshed || source.Revision != 1 {
		t.Errorf("created = %+v", source)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_sources WHERE id = $1 AND (config_ciphertext LIKE '%secret-9%' OR config_ciphertext LIKE '%key-3%')`, source.ID); n != 0 {
		t.Error("the stored config holds the address or the header in clear")
	}
	config, generation, err := f.store.Config(ctx, source.ID)
	if err != nil || config.Location.URL.Reveal() != address || config.Headers["X-Key"].Reveal() != "key-3" || !config.AllowPrivate || generation != 1 {
		t.Errorf("config = %+v %d %v", config, generation, err)
	}

	renamed := name + " renamed"
	interval := time.Hour
	updated, err := f.store.UpdateGuideSource(ctx, source.ID, source.Revision, livetv.GuideSourceEdit{Name: &renamed, RefreshInterval: &interval})
	if err != nil || updated.Name != renamed || updated.ConfigGeneration != 1 || updated.Revision != 2 || updated.RefreshInterval != time.Hour {
		t.Errorf("rename = %+v, %v; want the generation kept", updated, err)
	}
	if _, err := f.store.UpdateGuideSource(ctx, source.ID, source.Revision, livetv.GuideSourceEdit{Name: &renamed}); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("an edit at an old revision: %v", err)
	}
	updated, err = f.store.UpdateGuideSource(ctx, source.ID, updated.Revision, livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil || updated.ConfigGeneration != 2 || updated.AddressFile != "guide.xml" || updated.AddressOrigin != "" {
		t.Errorf("new address = %+v, %v; want generation 2 and the file named", updated, err)
	}
	if config, _, _ := f.store.Config(ctx, source.ID); config.Location.File != "guide.xml" || !config.Location.URL.IsZero() || config.Headers != nil || config.AllowPrivate {
		t.Errorf("a new address replaces the headers and allow_private with it: %+v", config)
	}

	current, _ := f.store.GetGuideSource(ctx, source.ID)
	if _, err := f.store.DeleteGuideSourceChannels(ctx, source.ID, current.Revision-1); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a delete at an old revision: %v", err)
	}
	if _, err := f.store.DeleteGuideSourceChannels(ctx, source.ID, current.Revision); err != nil {
		t.Errorf("delete: %v", err)
	}
	if _, err := f.store.GetGuideSource(ctx, source.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("read after delete: %v", err)
	}
}

// TestTheGuideSourceLimitDB pins how many guide sources a server takes: ten
// until tv.max_guide_sources says otherwise, and lowered below what it holds,
// what it holds stays as it is and only a new one is refused. Of several
// creates at once for the last place one is taken.
func TestTheGuideSourceLimitDB(t *testing.T) {
	f := newGuideFixtureAt(t, dbtest.Own(t))
	create := func() error {
		_, err := f.store.CreateGuideSource(t.Context(), livetv.GuideSourceEdit{Name: new(f.prefix + "one"), Enabled: new(true)})
		return err
	}
	setLimit := func(value string) {
		f.exec(`INSERT INTO server_settings (key, value) VALUES ('tv.max_guide_sources', $1)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, value)
	}
	refused := func(limit int) {
		t.Helper()
		err := create()
		if full, ok := errors.AsType[*livetv.SourceLimitError](err); !ok || !full.Guide || full.Limit != limit || !errors.Is(err, livetv.ErrLimitReached) {
			t.Fatalf("a guide source past the limit: %v; want the guide source limit of %d", err, limit)
		}
	}
	for i := range 10 {
		if err := create(); err != nil {
			t.Fatalf("guide source %d: %v", i+1, err)
		}
	}
	refused(10)
	setLimit("12")
	if err := create(); err != nil {
		t.Fatalf("a guide source under the raised limit: %v", err)
	}
	var created atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			switch err := create(); {
			case err == nil:
				created.Add(1)
			case !errors.Is(err, livetv.ErrLimitReached):
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := created.Load(); n != 1 {
		t.Fatalf("%d creates took the last place, want 1", n)
	}
	before, err := f.store.ListGuideSources(t.Context())
	if err != nil || len(before) != 12 {
		t.Fatalf("%d guide sources, %v", len(before), err)
	}
	setLimit("3")
	refused(3)
	if after, err := f.store.ListGuideSources(t.Context()); err != nil || !reflect.DeepEqual(after, before) {
		t.Errorf("a lowered limit changed the guide sources the server holds (%v)", err)
	}
}

// statementCount is a pgx tracer that counts the statements a pool runs.
type statementCount struct{ n atomic.Int64 }

func (s *statementCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.n.Add(1)
	return ctx
}

func (*statementCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestListingGuideSourcesCostsTheSameForAnyNumberDB pins that the list and the
// lookup of an address run the same statements for one guide source as for
// many, and that a guide source whose address cannot be read is still listed,
// without it.
func TestListingGuideSourcesCostsTheSameForAnyNumberDB(t *testing.T) {
	f := newGuideFixtureAt(t, dbtest.Own(t))
	config, err := pgxpool.ParseConfig(f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	counted := &statementCount{}
	config.ConnConfig.Tracer = counted
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := NewStore(pool, f.store.cipher)
	statements := func() (list, lookup int64) {
		t.Helper()
		start := counted.n.Load()
		if _, err := store.ListGuideSources(t.Context()); err != nil {
			t.Fatal(err)
		}
		listed := counted.n.Load()
		if _, err := store.GuideSourceAt(t.Context(), livetv.NewSecret("https://guide.example.test/none.xml")); err != nil {
			t.Fatal(err)
		}
		return listed - start, counted.n.Load() - listed
	}
	first := f.guideSource("one", "one.xml")
	list, lookup := statements()
	for i := range 5 {
		f.guideSource(fmt.Sprintf("more-%d", i), "more.xml")
	}
	if l, a := statements(); l != list || a != lookup {
		t.Errorf("6 guide sources: %d statements to list and %d to look an address up; 1 took %d and %d", l, a, list, lookup)
	}
	f.exec(`UPDATE tv_epg_sources SET config_ciphertext = 'unreadable' WHERE id = $1`, first.ID)
	sources, err := store.ListGuideSources(t.Context())
	if err != nil || len(sources) != 6 || sources[0].ID != first.ID || sources[0].AddressFile != "" || sources[1].AddressFile != "more.xml" {
		t.Errorf("with one unreadable address: %+v, %v", sources, err)
	}
	address := livetv.NewSecret("https://guide.example.test/web.xml")
	web, err := store.CreateGuideSource(t.Context(), livetv.GuideSourceEdit{Name: new("web"), Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: address}}})
	if err != nil {
		t.Fatal(err)
	}
	if found, err := store.GuideSourceAt(t.Context(), address); err != nil || found != web.ID {
		t.Errorf("the address of %q is found at %q, %v", web.ID, found, err)
	}
}

// TestGuideSourceEditsAreBoundedDB pins the edits a guide source refuses,
// each on the member it names, and the refresh interval of 0 that means
// "only when asked".
func TestGuideSourceEditsAreBoundedDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("bounded", "guide.xml")
	const address = "https://guide.example.test/guide.xml"
	zero, tooShort, blank := time.Duration(0), 10*time.Minute, "  "
	for _, tc := range []struct {
		field string
		edit  livetv.GuideSourceEdit
	}{
		{"url", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(address), File: "x.xml"}}}},
		{"url", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("ftp://guide.example.test/x")}}}},
		{"url", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("https://user:pass@guide.example.test/x")}}}},
		{"refresh_interval_seconds", livetv.GuideSourceEdit{RefreshInterval: &tooShort}},
		{"headers", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "x"}, Headers: map[string]livetv.Secret{"Bad Name": livetv.NewSecret("v")}}}},
		{"url", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("http://127.0.0.1/guide.xml")}, AllowPrivate: true}}},
		{"url", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("http://10.20.30.40/guide.xml")}}}},
		{"headers", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "x"}, Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("a\x01b")}}}},
		{"headers", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "x"}, Headers: map[string]livetv.Secret{"Host": livetv.NewSecret("guide.example.test")}}}},
		{"name", livetv.GuideSourceEdit{Name: &blank}},
		{"file", livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "../../etc/guide.xml"}}}},
	} {
		_, err := f.store.UpdateGuideSource(ctx, source.ID, source.Revision, tc.edit)
		if field, ok := errors.AsType[*livetv.FieldError](err); !ok || field.Field != tc.field {
			t.Errorf("%+v: %v; want a field error on %s", tc.edit, err, tc.field)
		}
	}
	if _, err := f.store.UpdateGuideSource(ctx, source.ID, source.Revision, livetv.GuideSourceEdit{RefreshInterval: &zero}); err != nil {
		t.Errorf("an interval of 0 (only when asked): %v", err)
	}

}

// TestGuideChannelsArePagedAndSearchedDB pins the admin list of a document's
// channels: by key in byte order, a page at a time with the cursor going on
// from the last key, a search compared as names are matched, and a list
// replaced whole only at the generation the refresh read.
func TestGuideChannelsArePagedAndSearchedDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("listed", "guide.xml")
	var channels []livetv.GuideChannel
	for i := range 250 {
		channels = append(channels, livetv.GuideChannel{Key: fmt.Sprintf("ch%03d.example", i), DisplayNames: []string{fmt.Sprintf("Channel %d", i)},
			Icon: livetv.NewSecret("http://logo.example.test/" + strconv.Itoa(i))})
	}
	channels = append(channels, livetv.GuideChannel{Key: "Zeta.example", DisplayNames: []string{"Café Télé", "Second name"}},
		livetv.GuideChannel{Key: "alpha.example", DisplayNames: []string{"Alpha"}})
	if err := f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration+1, channels); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a list from another generation: %v", err)
	}
	if err := f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, channels); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_source_channels WHERE epg_source_id = $1 AND icon_ciphertext LIKE '%logo.example%'`, source.ID); n != 0 {
		t.Error("an icon address is stored in clear")
	}
	var keys []string
	query := livetv.GuideChannelQuery{Limit: 100}
	for pages := 0; ; pages++ {
		page, err := f.store.ListGuideChannels(ctx, source.ID, query)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range page.Channels {
			keys = append(keys, c.Key)
		}
		if !page.More {
			if pages != 2 {
				t.Errorf("%d pages; want three of at most 100", pages+1)
			}
			break
		}
		query.After = page.Channels[len(page.Channels)-1].Key
	}
	if len(keys) != 252 || keys[0] != "Zeta.example" || keys[1] != "alpha.example" || keys[251] != "ch249.example" {
		t.Errorf("%d keys from %v to %v; want all, in byte order", len(keys), keys[0], keys[len(keys)-1])
	}
	for search, want := range map[string]string{"CAFÉ-télé": "Zeta.example", "CH-007": "ch007.example", "second": "Zeta.example"} {
		page, err := f.store.ListGuideChannels(ctx, source.ID, livetv.GuideChannelQuery{Search: search, Limit: 5})
		if err != nil || len(page.Channels) != 1 || page.Channels[0].Key != want || page.More {
			t.Errorf("search %q = %+v, %v; want %s alone", search, page, err, want)
		}
	}
	page, _ := f.store.ListGuideChannels(ctx, source.ID, livetv.GuideChannelQuery{Search: "channel 1", Limit: 5})
	if len(page.Channels) != 5 || !page.More {
		t.Errorf("a search with many answers = %d, more %t; want a page and more", len(page.Channels), page.More)
	}
	if err := f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, channels[:3]); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_source_channels WHERE epg_source_id = $1`, source.ID); n != 3 {
		t.Errorf("after a second refresh %d channels; want the new list alone", n)
	}
	if _, err := f.store.ListGuideChannels(ctx, f.prefix+"missing", livetv.GuideChannelQuery{}); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("an unknown source's channels: %v", err)
	}
}

// TestTwoRefreshesReplaceAChannelListInTurnDB replaces a guide source's
// channel list from two refreshes at once, as two servers refreshing one
// source do: the second waits for the first and replaces its list whole,
// instead of failing on rows the first committed meanwhile.
func TestTwoRefreshesReplaceAChannelListInTurnDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("twice", "guide.xml")
	channels := []livetv.GuideChannel{{Key: "a.example"}, {Key: "b.example"}}
	if err := f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, channels); err != nil {
		t.Fatal(err)
	}
	// The first refresh, part way through its replacement: it took the
	// source as the store does and deleted the old list.
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := getSource(ctx, tx, source.ID, replaceLock); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_epg_source_channels WHERE epg_source_id = $1`, source.ID); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() { second <- f.store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, channels) }()
	f.waitBlockedBy(pid, second)
	if _, err := tx.Exec(ctx, `INSERT INTO tv_epg_source_channels (epg_source_id, channel_key) VALUES ($1, 'a.example'), ($1, 'b.example')`, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Errorf("the second replacement: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_source_channels WHERE epg_source_id = $1`, source.ID); n != 2 {
		t.Errorf("%d channels listed; want the two", n)
	}
}

// TestOneLiveChannelIsReadAsMatchingReadsItDB pins the one-channel read a
// channel's guide suggestions start from: the channel as Mappable lists it,
// and a scheduled channel, which has no guide mapping, not found.
func TestOneLiveChannelIsReadAsMatchingReadsItDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	id := f.channel("Alpha Sports", "alpha.test")
	got, err := f.store.MappableChannel(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	all, err := f.store.Mappable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(c livetv.MappableChannel) bool { return c.ID == id })
	if i < 0 || !reflect.DeepEqual(got, all[i]) || got.Name != "Alpha Sports" || got.GuideID != "alpha.test" {
		t.Fatalf("one channel = %+v; listed %+v", got, all[max(i, 0)])
	}
	scheduled := f.prefix + "scheduled"
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $2, $1, 'Scheduled')`, scheduled, tv.ScheduledSourceID)
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, scheduled) })
	for _, missing := range []string{scheduled, f.prefix + "missing"} {
		if _, err := f.store.MappableChannel(ctx, missing); !errors.Is(err, livetv.ErrNotFound) {
			t.Errorf("%s: %v, want not found", missing, err)
		}
	}
}
