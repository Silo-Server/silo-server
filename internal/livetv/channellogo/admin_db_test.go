package channellogo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// adminLogoFixture is two playlist sources written by the store that owns
// them, their channels' logos on host: a source that is on, with a channel
// a viewer sees ("on"), one with an uploaded logo ("uploaded"), one turned
// off ("off") and one its source no longer lists ("gone"); and a source
// that is off with a channel turned on ("dark"). And a scheduled channel.
type adminLogoFixture struct {
	pool      *pgxpool.Pool
	store     *Store
	sources   *sourcestore.Store
	src, dark livetv.Source
	ids       map[string]string
	addresses map[string]string
	scheduled string
}

func newAdminLogoFixture(t *testing.T, host *logoHost) adminLogoFixture {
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
	cipher, err := secret.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("adminlogo-%d-", time.Now().UnixNano())
	sources := sourcestore.New(pool, cipher)
	f := adminLogoFixture{pool: pool, store: NewStore(pool, cipher), sources: sources, ids: map[string]string{}, addresses: map[string]string{}}
	source := func(name string, channels ...string) livetv.Source {
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/list")}}}
		src, err := sources.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(prefix + name), Config: &config})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, src.ID) })
		var lineup livetv.Lineup
		for i, name := range channels {
			f.addresses[name] = host.URL + "/l/" + name + ".png"
			lineup.Channels = append(lineup.Channels, livetv.LineupChannel{Key: "id:" + name, KeyMethod: livetv.KeyChannelID, Name: name,
				Locator: livetv.NewSecret(fmt.Sprintf("%s/media/%d.ts", host.URL, i)), Logo: livetv.NewSecret(f.addresses[name])})
		}
		if _, err := sources.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil {
			t.Fatal(err)
		}
		rows, err := pool.Query(ctx, `SELECT source_channel_id, id FROM tv_channels WHERE source_id = $1`, src.ID)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key, id string
			if err := rows.Scan(&key, &id); err != nil {
				t.Fatal(err)
			}
			f.ids[strings.TrimPrefix(key, "id:")] = id
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		return src
	}
	f.src = source("src", "on", "uploaded", "off", "gone")
	f.dark = source("dark", "dark")
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.src.ID)
	f.exec(t, `UPDATE tv_channels SET enabled = true WHERE id = ANY($1)`, []string{f.ids["on"], f.ids["uploaded"], f.ids["gone"], f.ids["dark"]})
	f.exec(t, `UPDATE tv_channels SET artwork_ref = 'channels/uploaded.webp' WHERE id = $1`, f.ids["uploaded"])
	f.exec(t, `UPDATE tv_channels SET present = false WHERE id = $1`, f.ids["gone"])
	f.scheduled = prefix + "scheduled"
	f.exec(t, `INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $2, $1, 'Scheduled')`, f.scheduled, tv.ScheduledSourceID)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, f.scheduled) })
	return f
}

func (f adminLogoFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// server is a logo service reading the fixture's channels through the real
// store.
func (f adminLogoFixture) server(t *testing.T, configure func(*Config)) *harness {
	t.Helper()
	return newHarnessOf(t, func(h *harness, cfg *Config) {
		f.wire(h, cfg)
		if configure != nil {
			configure(cfg)
		}
	})
}

// wire has a service read the fixture's channels through the real store,
// and reach a logo's address only when SourceRequests, reading the source
// afresh, would: the logos themselves are on the harness's host.
func (f adminLogoFixture) wire(h *harness, cfg *Config) {
	cfg.Candidates = f.store
	requests := SourceRequests{Sources: func() livetv.SourceStore { return f.sources }}
	cfg.Requests = func(ctx context.Context, c Candidate) (Request, error) {
		if _, err := requests.Request(ctx, c); err != nil {
			return Request{}, err
		}
		return h.request, nil
	}
}

// adminURL is the admin URL AdminLogoURLs signs for a channel, "" for none.
func adminURL(h *harness, channelID string) string {
	return h.svc.AdminLogoURLs(context.Background(), []string{channelID})[channelID]
}

// The admin read finds the logo a live channel's source names whether or
// not a viewer may see the channel: beside an uploaded logo, turned off,
// no longer listed, or of a source that is off; the viewers' read still
// finds none of those. A source that is off is marked: its logo is never
// fetched. A scheduled channel has no source logo.
func TestTheAdminReadFindsEveryLiveChannelsSourceLogoDB(t *testing.T) {
	f := newAdminLogoFixture(t, tinyLogoHost(t))
	ctx := context.Background()
	all := []string{f.ids["on"], f.ids["uploaded"], f.ids["off"], f.ids["gone"], f.ids["dark"], f.scheduled}
	viewers, err := f.store.Candidates(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	if len(viewers) != 1 || len(viewers[f.ids["on"]]) != 1 {
		t.Fatalf("viewers' read: %d channels, want only the one a viewer sees", len(viewers))
	}
	admin, err := f.store.AdminCandidates(ctx, all)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"on", "uploaded", "off", "gone", "dark"} {
		list := admin[f.ids[name]]
		if len(list) != 1 || list[0].Address.Reveal() != f.addresses[name] || list[0].SourceOff != (name == "dark") {
			t.Errorf("%s: %d candidates (source off %v), want its logo, source off only for the source that is off", name, len(list),
				len(list) == 1 && list[0].SourceOff)
		}
	}
	if _, ok := admin[f.scheduled]; ok {
		t.Error("a scheduled channel has a source logo")
	}
}

// An admin URL serves the source logo of a channel no viewer sees, through
// the route, and is no viewer's: it carries a scope its signature covers,
// under a key of its own, so neither a viewer's URL nor an admin URL can be
// turned into the other, or moved to another channel.
func TestAnAdminLogoURLServesWhatViewersCannotSeeDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	h := f.server(t, nil)
	if got := h.svc.URLs(context.Background(), []string{f.ids["uploaded"], f.ids["off"], f.ids["gone"]}); len(got) != 0 {
		t.Fatalf("viewer URLs for channels a viewer cannot see: %v", got)
	}
	for _, name := range []string{"on", "uploaded", "off", "gone"} {
		u := adminURL(h, f.ids[name])
		if !strings.HasPrefix(u, Route) || !strings.Contains(u, "scope=admin") {
			t.Fatalf("%s: admin URL %q, want the route with the admin scope", name, u)
		}
		if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: the route: %v", name, err)
		}
	}
	admin, viewer := adminURL(h, f.ids["on"]), h.urlOf(f.ids["on"])
	parsed, _ := url.Parse(admin)
	query := parsed.Query()
	query.Del("scope")
	unscoped := parsed.Path + "?" + query.Encode()
	moved := strings.Replace(admin, url.PathEscape(f.ids["on"]), url.PathEscape(f.ids["off"]), 1)
	for what, forged := range map[string]string{
		"an admin URL without its scope":    unscoped,
		"a viewer URL given the scope":      viewer + "&scope=admin",
		"an admin URL for another channel":  moved,
		"an admin URL given a second scope": admin + "&scope=junk",
	} {
		if _, err := h.get(forged, "", nil); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: %v, want a bad signature", what, err)
		}
	}
	var at int64
	_, _ = fmt.Sscan(query.Get("exp"), &at)
	if left := time.Until(time.Unix(at, 0)); left > 2*time.Hour || left <= 0 {
		t.Errorf("an admin URL lives %v, want at most two hours", left)
	}
}

// The logo of a channel whose source is off is never asked of its
// provider: no admin URL while nothing is stored; once stored (fetched
// while the source was on), the stored one, with no new request.
func TestASourceThatIsOffIsNeverAskedForItsLogoDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	h := f.server(t, nil)
	if u := adminURL(h, f.ids["dark"]); u != "" {
		t.Fatalf("a source that is off, nothing stored: %q, want no URL", u)
	}
	if n := host.requests.Load(); n != 0 {
		t.Fatalf("%d requests to the provider of a source that is off", n)
	}
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.dark.ID)
	if rec, err := h.get(h.urlOf(f.ids["dark"]), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("while the source was on: %v", err)
	}
	asked := host.requests.Load()
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.dark.ID)
	h.advance(viewTTL)
	u := adminURL(h, f.ids["dark"])
	if u == "" {
		t.Fatal("a source that is off, its logo stored: no URL")
	}
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the stored logo of a source that is off: %v", err)
	}
	if n := host.requests.Load(); n != asked {
		t.Fatalf("%d requests to the provider after its source was turned off", n-asked)
	}
}

// With a shared store, the logo of a channel whose source is off, which no
// viewer sees, is not handed out from the store: the route serves it, read
// from the store and not the provider, on a server that never had it on
// its disk.
func TestASourceThatIsOffGetsItsLogoFromTheSharedStoreDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	d := newDeployment()
	first := newHarnessOf(t, func(h *harness, cfg *Config) {
		f.wire(h, cfg)
		cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
	})
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.dark.ID)
	if rec, err := first.get(first.urlOf(f.ids["dark"]), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("while the source was on: %v", err)
	}
	digest := first.svc.signer.digest(f.addresses["dark"])
	waitFor(t, "the logo in the shared store", func() bool { _, ok := d.index.object(logoKind(), digest); return ok })
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.dark.ID)
	asked := host.requests.Load()

	second := newHarnessOf(t, func(h *harness, cfg *Config) {
		f.wire(h, cfg)
		cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
	})
	u := adminURL(second, f.ids["dark"])
	if !strings.HasPrefix(u, Route) {
		t.Fatalf("a source that is off, its logo in the shared store: %q, want the route", u)
	}
	if rec, err := second.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the route on a server that never had it: %v", err)
	}
	if n := host.requests.Load(); n != asked {
		t.Fatalf("%d requests to the provider after its source was turned off", n-asked)
	}
}

// A source turned off is not asked for a logo even while a view read
// before it was turned off still says it is on: the fetch reads the source
// afresh.
func TestASourceTurnedOffIsNotAskedWhileAnOlderViewLastsDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	h := f.server(t, nil)
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.dark.ID)
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.ids["dark"])
	u := adminURL(h, f.ids["dark"])
	if u == "" {
		t.Fatal("no admin URL while the source is on")
	}
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.dark.ID)
	if _, err := h.get(u, "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a source turned off since the view: %v, want not found", err)
	}
	if n := host.requests.Load(); n != 0 {
		t.Fatalf("%d requests to the provider of a source that is off", n)
	}
}

// An image only an administrator's read names (a channel no viewer sees) is
// fetched for the administrator and kept on this server's disk, never
// written to the shared store, and its admin URL stays the route's. One
// viewers use is in the store, and its admin URL is the store's.
func TestAnAdminOnlyLogoStaysOutOfTheSharedStoreDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	d := newDeployment()
	server := func() *harness {
		return newHarnessOf(t, func(h *harness, cfg *Config) {
			f.wire(h, cfg)
			cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
		})
	}
	h := server()
	if rec, err := h.get(h.urlOf(f.ids["on"]), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("a viewer's logo: %v", err)
	}
	on := h.svc.signer.digest(f.addresses["on"])
	waitFor(t, "the viewers' logo in the shared store", func() bool { _, ok := d.index.object(logoKind(), on); return ok })
	if u := adminURL(h, f.ids["on"]); !strings.HasPrefix(u, assetBase+"tv-images/logos/"+on+"/") {
		t.Fatalf("a logo viewers use, in the store: %q, want the store's URL", u)
	}
	u := adminURL(h, f.ids["off"])
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("an admin-only logo: %v", err)
	}
	off := h.svc.signer.digest(f.addresses["off"])
	if pending := h.svc.shared.uploadOf(off); pending != nil {
		<-pending
	}
	if _, ok := d.index.object(logoKind(), off); ok {
		t.Fatal("an admin-only logo was written to the shared store")
	}
	for _, key := range d.keys() {
		if strings.Contains(key, off) {
			t.Fatalf("an admin-only logo was written to the shared store: %s", key)
		}
	}
	for i, at := range []*harness{h, server()} {
		if u := adminURL(at, f.ids["off"]); !strings.HasPrefix(u, Route) {
			t.Fatalf("server %d: an admin-only logo: %q, want the route", i+1, u)
		}
	}
}

// While live channels are off the route serves no logo, so an
// administrator's read signs none.
func TestNoAdminLogoURLsWhileLiveChannelsAreOffDB(t *testing.T) {
	f := newAdminLogoFixture(t, tinyLogoHost(t))
	h := f.server(t, nil)
	h.live.Store(false)
	h.svc.SettingsWritten(context.Background())
	if got := h.svc.AdminLogoURLs(context.Background(), []string{f.ids["on"], f.ids["off"]}); len(got) != 0 {
		t.Fatalf("admin URLs with live channels off: %v", got)
	}
}

// Requests for a stored logo of a source that is off, on a server that has
// no copy on its disk, read the shared store once between them.
func TestStoredLogoReadsAreSharedDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	d := newDeployment()
	server := func() *harness {
		return newHarnessOf(t, func(h *harness, cfg *Config) {
			f.wire(h, cfg)
			cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
		})
	}
	first := server()
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.dark.ID)
	if rec, err := first.get(first.urlOf(f.ids["dark"]), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("while the source was on: %v", err)
	}
	digest := first.svc.signer.digest(f.addresses["dark"])
	waitFor(t, "the logo in the shared store", func() bool { _, ok := d.index.object(logoKind(), digest); return ok })
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.dark.ID)

	second := server()
	u := adminURL(second, f.ids["dark"])
	gate := make(chan struct{})
	d.store.getGate.Store(&gate)
	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() {
			rec, err := second.get(u, "", nil)
			if err == nil && rec.Code != http.StatusOK {
				err = fmt.Errorf("status %d", rec.Code)
			}
			errs <- err
		}()
	}
	waitFor(t, "a read of the store", func() bool { return d.store.getsOf(digest) >= 1 })
	deadline := time.Now().Add(300 * time.Millisecond)
	for d.store.getsOf(digest) < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // giving every request the time to reach the store
	}
	close(gate)
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := d.store.getsOf(digest); got != 1 {
		t.Fatalf("%d reads of the store for one image, want 1", got)
	}
}

// A stored logo of a source that is off, which the shared store holds but
// cannot hand over now (an error, or no answer in time), is not ready: the
// client asks again later. Only one the store does not hold is not found.
func TestAStoredLogoTheStoreCannotReadNowIsNotReadyDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	d := newDeployment()
	server := func() *harness {
		return newHarnessOf(t, func(h *harness, cfg *Config) {
			f.wire(h, cfg)
			cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
		})
	}
	first := server()
	f.exec(t, `UPDATE tv_sources SET enabled = true WHERE id = $1`, f.dark.ID)
	if rec, err := first.get(first.urlOf(f.ids["dark"]), "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("while the source was on: %v", err)
	}
	digest := first.svc.signer.digest(f.addresses["dark"])
	waitFor(t, "the logo in the shared store", func() bool { _, ok := d.index.object(logoKind(), digest); return ok })
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.dark.ID)

	failing := errors.New("the store is down")
	d.store.getErr.Store(&failing)
	second := server()
	u := adminURL(second, f.ids["dark"])
	if _, err := second.get(u, "", nil); !errors.Is(err, ErrNotReady) {
		t.Fatalf("the store failing: %v, want not ready", err)
	}
	d.store.getErr.Store(nil)
	gate := make(chan struct{})
	d.store.getGate.Store(&gate)
	_, err := second.get(u, "", nil)
	close(gate)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("the store not answering in time: %v, want not ready", err)
	}
	d.store.getGate.Store(nil)
	if rec, err := second.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the store back: %v", err)
	}
}

// A channel turned off is admin-only for the administrator's read at once,
// though the viewers' read of it moments before is still remembered: its
// logo, fetched for the administrator, is not written to the shared store.
func TestAChannelJustTurnedOffIsAdminOnlyAtOnceDB(t *testing.T) {
	host := tinyLogoHost(t)
	f := newAdminLogoFixture(t, host)
	d := newDeployment()
	h := newHarnessOf(t, func(h *harness, cfg *Config) {
		f.wire(h, cfg)
		cfg.Shared, cfg.sharedEvery = d.shared, testSharedEvery
	})
	h.urlOf(f.ids["on"])
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.ids["on"])
	u := adminURL(h, f.ids["on"])
	if rec, err := h.get(u, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("the administrator's read: %v", err)
	}
	digest := h.svc.signer.digest(f.addresses["on"])
	if pending := h.svc.shared.uploadOf(digest); pending != nil {
		<-pending
	}
	if _, ok := d.index.object(logoKind(), digest); ok {
		t.Fatal("the logo of a channel just turned off was written to the shared store")
	}
}
