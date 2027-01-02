// Package livetvscale measures live sources at the size of a large
// provider's: a playlist of tens of thousands of channels and a guide file
// of thousands of stations. A measurement runs when SILO_TV_SCALE_CHANNELS
// names the sizes to measure (for example 20000,100000) and
// SILO_TEST_DATABASE_URL a migrated, disposable database, and it prints what
// it measured. The daily churn test is small and needs the database alone.
package livetvscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// guidePrograms is about how many programs the guide file has:
// SILO_TV_SCALE_PROGRAMS, or 200000. SILO_TV_SCALE_GUIDE_FIELDS, when set,
// gives each of them what a rich guide says beyond its titles.
func guidePrograms(t *testing.T) int {
	raw := os.Getenv("SILO_TV_SCALE_PROGRAMS")
	if raw == "" {
		return 200000
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("SILO_TV_SCALE_PROGRAMS=%q is not a count", raw)
	}
	return n
}

// sizes are the playlist sizes SILO_TV_SCALE_CHANNELS names.
func sizes(t *testing.T) []int {
	raw := os.Getenv("SILO_TV_SCALE_CHANNELS")
	if raw == "" {
		t.Skip("SILO_TV_SCALE_CHANNELS is not set: the scale measurement runs only when asked")
	}
	var out []int
	for field := range strings.SplitSeq(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err != nil || n <= 0 {
			t.Fatalf("SILO_TV_SCALE_CHANNELS: %q is not a size", field)
		}
		out = append(out, n)
	}
	return out
}

// measurement is what one step cost.
type measurement struct {
	Step        string
	Took        time.Duration
	PeakHeapMiB float64
	AllocMiB    float64
	Statements  int64
	LongestTx   time.Duration
	// Stalls are the longest waits of the probes that ran beside the step:
	// a plain read, a favorite's key-share lock and an edit's row lock on
	// one channel of the source.
	Read, KeyShare, Edit time.Duration
	Note                 string
}

func (m measurement) String() string {
	return fmt.Sprintf("| %s | %.2f s | %.0f MiB | %.0f MiB | %d | %.2f s | %v / %v / %v | %s |", m.Step, m.Took.Seconds(), m.PeakHeapMiB,
		m.AllocMiB, m.Statements, m.LongestTx.Seconds(), m.Read.Round(time.Millisecond), m.KeyShare.Round(time.Millisecond),
		m.Edit.Round(time.Millisecond), m.Note)
}

type harness struct {
	t      *testing.T
	pool   *pgxpool.Pool
	probe  *pgxpool.Pool
	cipher *secret.Cipher
	dir    string
	prefix string
}

func newHarness(t *testing.T) *harness {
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
	probe, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(probe.Close)
	cipher, err := secret.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS pg_stat_statements`); err != nil {
		t.Logf("no statement counts: %v", err)
	}
	h := &harness{t: t, pool: pool, probe: probe, cipher: cipher, dir: t.TempDir(), prefix: fmt.Sprintf("scale-%d-", time.Now().UnixNano())}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE starts_with(name, $1)`, h.prefix)
		_, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE starts_with(name, $1)`, h.prefix)
	})
	return h
}

// publisher is a guide publisher that seals program images' addresses, as
// the server's does.
func (h *harness) publisher() *epg.Publisher {
	p := epg.NewPublisher(h.pool)
	p.Cipher = h.cipher
	return p
}

// measure runs fn and says what it cost. probeChannel, when not empty, is
// a channel the probes lock while fn runs.
func (h *harness) measure(step, probeChannel string, fn func() (string, error)) measurement {
	h.t.Helper()
	ctx := context.Background()
	_, _ = h.pool.Exec(ctx, `SELECT pg_stat_statements_reset()`)
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	done := make(chan struct{})
	var wg sync.WaitGroup
	var peak atomic.Uint64
	var longest atomic.Int64
	var stalls [3]atomic.Int64
	wg.Go(func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
			select {
			case <-done:
				return
			case <-tick.C:
			}
		}
	})
	wg.Go(func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			var age float64
			_ = h.probe.QueryRow(ctx, `/*probe*/ SELECT COALESCE(EXTRACT(EPOCH FROM max(clock_timestamp() - xact_start)), 0)::float8
				FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND xact_start IS NOT NULL
				AND backend_type = 'client backend'
				AND query NOT LIKE '%probe%'`).Scan(&age)
			if d := int64(age * float64(time.Second)); d > longest.Load() {
				longest.Store(d)
			}
			select {
			case <-done:
				return
			case <-tick.C:
			}
		}
	})
	if probeChannel != "" {
		for i, query := range []string{
			`/*probe*/ SELECT 1 FROM tv_channels WHERE id = $1`,
			`/*probe*/ SELECT 1 FROM tv_channels WHERE id = $1 FOR KEY SHARE`,
			`/*probe*/ SELECT 1 FROM tv_channels WHERE id = $1 FOR NO KEY UPDATE`,
		} {
			wg.Go(func() {
				for {
					started := time.Now()
					_ = pgx.BeginFunc(ctx, h.probe, func(tx pgx.Tx) error {
						_, err := tx.Exec(ctx, query, probeChannel)
						return err
					})
					if d := int64(time.Since(started)); d > stalls[i].Load() {
						stalls[i].Store(d)
					}
					select {
					case <-done:
						return
					case <-time.After(20 * time.Millisecond):
					}
				}
			})
		}
	}
	started := time.Now()
	note, err := fn()
	took := time.Since(started)
	close(done)
	wg.Wait()
	if err != nil {
		h.t.Fatalf("%s: %v", step, err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	var statements int64
	_ = h.pool.QueryRow(ctx, `SELECT COALESCE(sum(calls), 0)::bigint FROM pg_stat_statements
		WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND toplevel
		AND query NOT LIKE '%probe%' AND query NOT LIKE '%pg_stat_statements%'`).Scan(&statements)
	return measurement{Step: step, Took: took, PeakHeapMiB: float64(peak.Load()-min(peak.Load(), base.HeapAlloc)) / (1 << 20),
		AllocMiB: float64(after.TotalAlloc-base.TotalAlloc) / (1 << 20), Statements: statements, LongestTx: time.Duration(longest.Load()),
		Read: time.Duration(stalls[0].Load()), KeyShare: time.Duration(stalls[1].Load()), Edit: time.Duration(stalls[2].Load()), Note: note}
}

func (h *harness) writeFile(name string, write func(f *os.File) error) int64 {
	h.t.Helper()
	f, err := os.Create(filepath.Join(h.dir, name))
	if err != nil {
		h.t.Fatal(err)
	}
	if err := write(f); err != nil {
		h.t.Fatal(err)
	}
	info, _ := f.Stat()
	_ = f.Close()
	return info.Size()
}

// TestScaleDB measures a playlist source and a guide source at each size
// SILO_TV_SCALE_CHANNELS names: the reads, the refreshes of the lineup and
// of the guide, and whether the guide matched every channel as it must.
func TestScaleDB(t *testing.T) {
	for _, n := range sizes(t) {
		t.Run(strconv.Itoa(n), func(t *testing.T) { measureSize(t, n) })
	}
}

func measureSize(t *testing.T, n int) {
	h := newHarness(t)
	ctx := context.Background()
	shape := tunerfixture.Large{Channels: n, GuideChannels: 5000, Programs: guidePrograms(t), Fields: os.Getenv("SILO_TV_SCALE_GUIDE_FIELDS") != "",
		Start: time.Now()}
	var results []measurement
	report := func(m measurement) {
		results = append(results, m)
		t.Log(m.String())
	}

	sizeOf := func(l tunerfixture.Large, name string) int64 {
		return h.writeFile(name, func(f *os.File) error { return l.WritePlaylist(f) })
	}
	bytes := sizeOf(shape, "list.txt")
	changed := shape
	changed.Changed, changed.Gone = 1, 1
	sizeOf(changed, "changed.txt")
	guideBytes := h.writeFile("guide.xml", func(f *os.File) error { return shape.WriteGuide(f) })
	t.Logf("playlist %d channels, %.1f MiB; guide %.1f MiB", n, float64(bytes)/(1<<20), float64(guideBytes)/(1<<20))

	store := sourcestore.New(h.pool, h.cipher)
	adapter := ingest.NewPlaylist(h.dir)
	config := func(file string) livetv.SourceConfig {
		return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: file}}}
	}
	first := config("list.txt")
	src, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(h.prefix + "large"), Config: &first})
	if err != nil {
		t.Fatal(err)
	}
	ref := livetv.SourceRef{ID: src.ID, ConfigGeneration: src.ConfigGeneration}

	var lineup livetv.Lineup
	report(h.measure("read and key the playlist", "", func() (string, error) {
		var err error
		lineup, err = adapter.Lineup(ctx, ref, first)
		return fmt.Sprintf("%d channels, rejected %v", len(lineup.Channels), lineup.Rejected), err
	}))
	report(h.measure("first import", "", func() (string, error) {
		r, err := store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup)
		return fmt.Sprintf("%+v", r), err
	}))
	var probeChannel string
	if err := h.pool.QueryRow(ctx, `SELECT id FROM tv_channels WHERE source_id = $1 ORDER BY id DESC LIMIT 1`, src.ID).Scan(&probeChannel); err != nil {
		t.Fatal(err)
	}
	keysBefore := channelKeys(t, h.pool, src.ID)
	report(h.measure("unchanged re-import", probeChannel, func() (string, error) {
		r, err := store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup)
		return fmt.Sprintf("%+v", r), err
	}))

	// The guide source, refreshed once on the lineup as imported.
	guideStore := epg.NewStore(h.pool, h.cipher)
	refresher := &epg.Refresher{Store: guideStore, Publisher: h.publisher(), Parser: &epg.Parser{},
		Reader: &epg.Opener{ImportDir: h.dir}}
	guideConfig := livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}
	guide, err := guideStore.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(h.prefix + "guide"), Enabled: new(true), Config: &guideConfig})
	if err != nil {
		t.Fatal(err)
	}
	report(h.measure("guide refresh (all channels disabled)", probeChannel, func() (string, error) {
		r, err := refresher.RefreshReport(ctx, guide.ID, false)
		return fmt.Sprintf("mappings %v, published %+v, kept %d", r.Mappings, r.Published, r.Kept), err
	}))
	checkMatching(t, h.pool, src.ID, shape, lineup)

	// The changed list, read while the guide refreshes again.
	var changedLineup livetv.Lineup
	changedConfig := config("changed.txt")
	changedLineup, err = adapter.Lineup(ctx, ref, changedConfig)
	if err != nil {
		t.Fatal(err)
	}
	report(h.measure("re-import, 10% changed and 10% gone, beside a guide refresh", probeChannel, func() (string, error) {
		var guideErr error
		var guideReport epg.Report
		var wg sync.WaitGroup
		wg.Go(func() { guideReport, guideErr = refresher.RefreshReport(ctx, guide.ID, false) })
		r, err := store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, changedLineup)
		wg.Wait()
		return fmt.Sprintf("%+v; guide %v", r, guideReport.Published), errors.Join(err, guideErr)
	}))
	keysAfter := channelKeys(t, h.pool, src.ID)
	for key, id := range keysBefore {
		if keysAfter[key] != id {
			t.Errorf("channel %s changed id: %s then %s", key, id, keysAfter[key])
		}
	}
	report(h.measure("guide refresh after the change", probeChannel, func() (string, error) {
		r, err := refresher.RefreshReport(ctx, guide.ID, false)
		return fmt.Sprintf("mappings %v, published %+v", r.Mappings, r.Published), err
	}))
	checkMatching(t, h.pool, src.ID, changed, changedLineup)

	for _, m := range measureEnabled(t, h, src.ID, guide.ID, refresher, probeChannel, n) {
		report(m)
	}

	t.Log("| step | time | peak heap | allocated | statements | longest tx | stall read / key share / edit | note |")
	for _, m := range results {
		t.Log(m.String())
	}
}

// measureEnabled turns every channel of the source on, then refreshes the
// guide twice and reads what viewers read.
func measureEnabled(t *testing.T, h *harness, sourceID, guideID string, refresher *epg.Refresher, probeChannel string, n int) []measurement {
	ctx := context.Background()
	var out []measurement
	if _, err := h.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE source_id = $1`, sourceID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `UPDATE tv_sources SET enabled = true WHERE id = $1`, sourceID); err != nil {
		t.Fatal(err)
	}
	out = append(out, h.measure("guide refresh, every channel enabled", probeChannel, func() (string, error) {
		r, err := refresher.RefreshReport(ctx, guideID, false)
		return fmt.Sprintf("mappings %v, published %+v", r.Mappings, r.Published), err
	}))
	out = append(out, h.measure("guide refresh, every channel enabled, nothing changed", probeChannel, func() (string, error) {
		r, err := refresher.RefreshReport(ctx, guideID, false)
		return fmt.Sprintf("published %+v", r.Published), err
	}))
	var programs int
	_ = h.pool.QueryRow(ctx, `SELECT count(*) FROM tv_epg_programs p JOIN tv_channels c ON c.id = p.channel_id WHERE c.source_id = $1`, sourceID).Scan(&programs)
	var rowBytes float64
	_ = h.pool.QueryRow(ctx, `SELECT COALESCE(avg(pg_column_size(p.*)), 0)
		FROM tv_epg_programs p JOIN tv_channels c ON c.id = p.channel_id WHERE c.source_id = $1 AND p.origin = 'xmltv'`, sourceID).Scan(&rowBytes)
	t.Logf("rows: %d programs; a program's row is %.0f bytes on average", programs, rowBytes)
	return append(out, measureViewer(t, h, n)...)
}

func channelKeys(t *testing.T, pool *pgxpool.Pool, sourceID string) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT source_channel_id, id FROM tv_channels WHERE source_id = $1`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	type keyed struct{ Key, ID string }
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[keyed])
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(list))
	for _, k := range list {
		out[k.Key] = k.ID
	}
	return out
}

// checkMatching compares every present channel's guide mapping with what
// the generator says it must be: the guide channel of an id the guide has
// as written, in another case or with spaces around it, or of a name only
// one guide channel has; none for an id the guide does not have, an id two
// guide channels share once case is ignored, and a feed with neither.
func checkMatching(t *testing.T, pool *pgxpool.Pool, sourceID string, shape tunerfixture.Large, lineup livetv.Lineup) {
	t.Helper()
	want := map[string]tunerfixture.LargeEntryInfo{}
	for n := 1; n <= shape.Entries(); n++ {
		e := shape.LargeEntry(n)
		if _, seen := want[e.Address]; !seen && !e.Gone {
			want[e.Address] = e
		}
	}
	byKey := map[string]tunerfixture.LargeEntryInfo{}
	for _, ch := range lineup.Channels {
		e, ok := want[ch.Locator.Reveal()]
		if !ok {
			t.Fatalf("channel %s is no entry of the playlist", ch.Key)
		}
		byKey[ch.Key] = e
	}
	rows, err := pool.Query(context.Background(), `SELECT source_channel_id, guide_match, guide_channel_key FROM tv_channels
		WHERE source_id = $1 AND present`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	wrong := 0
	for rows.Next() {
		var key, match, guideKey string
		if err := rows.Scan(&key, &match, &guideKey); err != nil {
			t.Fatal(err)
		}
		e, ok := byKey[key]
		if !ok {
			t.Errorf("present channel %s is not in the lineup", key)
			continue
		}
		wantMatch := "guide_id"
		switch {
		case e.Want == "":
			wantMatch = "none"
		case e.Kind == tunerfixture.LargeNameOnly:
			wantMatch = "name"
		case e.Kind == tunerfixture.LargeStamped:
			wantMatch = string(livetv.GuideMatchSharedID)
		}
		counts[fmt.Sprintf("kind %d → %s", e.Kind, match)]++
		if match != wantMatch || guideKey != e.Want {
			if wrong++; wrong <= 10 {
				t.Errorf("channel %q (kind %d, guide id %q, name %q): mapped %s to %q, want %s to %q", key, e.Kind, e.GuideID, e.Name, match, guideKey, wantMatch, e.Want)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("matching: %d wrong of %d present; %v", wrong, len(byKey), counts)
}

// measureViewer reads what a viewer's pages read, with every channel of the
// source turned on: the channel list, a guide page, an On Now page and one
// live access check. Each rebuilds the profile's whole lineup; a response
// is a page of it.
func measureViewer(t *testing.T, h *harness, n int) []measurement {
	ctx := context.Background()
	restore := tv.SetLiveChannelsOffered(func(context.Context) bool { return true })
	t.Cleanup(restore)
	var userID int
	if err := h.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, h.prefix+"viewer").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	scope := access.Scope{UserID: userID, ProfileID: h.prefix + "profile"}
	if _, err := h.pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, scope.ProfileID, userID); err != nil {
		t.Fatal(err)
	}
	projector := tv.NewProjector(tv.NewRepository(h.pool))
	var out []measurement
	var listed []tv.VisibleChannel
	out = append(out, h.measure("viewer: channel list, one page", "", func() (string, error) {
		channels, _, err := projector.VisibleChannels(ctx, scope, tv.ChannelQuery{})
		listed = channels
		page := make([]apiv2.TVChannel, 0, 500)
		for _, c := range channels[:min(500, len(channels))] {
			page = append(page, apiv2.TVChannel{ID: apiv2.ID(c.ID), Number: c.Number, Name: c.Name, Mode: "live", Tags: apiv2.NonNil(c.Tags),
				Favorite: c.Favorite, Listed: c.Listed})
		}
		body, _ := json.Marshal(page)
		return fmt.Sprintf("lineup of %d; a page of 500 is %d KiB; %d pages to read all", len(channels), len(body)/1024, (len(channels)+499)/500), err
	}))
	now := time.Now().UTC()
	out = append(out, h.measure("viewer: guide page (25 channels, 3 h)", "", func() (string, error) {
		page, err := projector.GuidePage(ctx, scope, tv.GuideQuery{Limit: 25, From: now, To: now.Add(3 * time.Hour)})
		body, _ := json.Marshal(page)
		cells := 0
		for _, row := range page.Rows {
			cells += len(row.Cells)
		}
		return fmt.Sprintf("%d rows, %d cells, about %d KiB before the API's shaping", len(page.Rows), cells, len(body)/1024), err
	}))
	out = append(out, h.measure("viewer: On Now page (50 channels)", "", func() (string, error) {
		page, err := projector.OnNow(ctx, scope, tv.OnNowQuery{Limit: 50, At: now})
		body, _ := json.Marshal(page)
		return fmt.Sprintf("about %d KiB before the API's shaping", len(body)/1024), err
	}))
	if len(listed) > 0 {
		out = append(out, h.measure("viewer: one live access check", "", func() (string, error) {
			_, err := projector.LiveAccess(ctx, scope, listed[len(listed)/2].ID, now, 0)
			return "", err
		}))
	}
	return out
}
