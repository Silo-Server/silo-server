package livetvscale

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestGuideSuggestionsScaleDB measures a live channel's guide suggestions
// (the admin route's read) over a lineup of SILO_TV_SCALE_CHANNELS channels
// (the first size named) and SILO_TV_SCALE_GUIDES guide sources (10 unless
// set, the limit a server starts with; up to tv.MaxGuideSources) of SILO_TV_SCALE_GUIDE_CHANNELS stored channels each
// (100000 unless set; a refresh stores at most MaxGuideChannels, 50000):
// the first read, which reads and parses every guide one at a time within
// the cache's bound, with the most heap it took, and the reads after it. It
// prints what it measured.
func TestGuideSuggestionsScaleDB(t *testing.T) {
	n := sizes(t)[0]
	count := func(name string, fallback int) int {
		raw := os.Getenv(name)
		if raw == "" {
			return fallback
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			t.Fatalf("%s=%q is not a count", name, raw)
		}
		return v
	}
	guideSize, guides := count("SILO_TV_SCALE_GUIDE_CHANNELS", 100_000), count("SILO_TV_SCALE_GUIDES", tv.DefaultSettings().MaxGuideSources)
	h := newHarness(t)
	ctx := context.Background()
	if guides > tv.DefaultSettings().MaxGuideSources {
		if _, err := h.pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, tv.SettingMaxGuideSources, strconv.Itoa(guides)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = h.pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, tv.SettingMaxGuideSources)
		})
	}
	store := epg.NewStore(h.pool, h.cipher)
	shape := tunerfixture.Large{Channels: n, GuideChannels: guideSize, Start: time.Now()}
	guide, ids := seedSuggestionScale(t, h, store, shape, guides)
	start := time.Now()
	sources, err := store.ListGuideSources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.AllGuideChannels(ctx, sources[len(sources)-1].ID)
	if err != nil || len(stored) != len(guide) {
		t.Fatalf("%d guide channels read, %v", len(stored), err)
	}
	readGuide := time.Since(start)
	perChannel := livetv.NewGuideNames("one", stored).Bytes() / int64(len(stored))

	admin := &handlers.TVLiveGuide{Store: store}
	var base runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	start = time.Now()
	first, err := admin.SuggestGuideChannels(ctx, ids[0], 8)
	if err != nil {
		t.Fatal(err)
	}
	firstTook := time.Since(start)
	close(stop)
	<-sampled
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)

	var took []time.Duration
	offered, partial := 0, 0
	for i := 0; i < len(ids); i += max(1, len(ids)/200) {
		start := time.Now()
		got, err := admin.SuggestGuideChannels(ctx, ids[i], 8)
		if err != nil {
			t.Fatal(err)
		}
		took = append(took, time.Since(start))
		if len(got.Items) > 0 {
			offered++
		}
		if got.Partial {
			partial++
		}
	}
	slices.Sort(took)
	mib := func(b uint64) uint64 { return b >> 20 }
	t.Logf("guide suggestions, %d lineup channels, %d guide sources of %d guide channels, bound %d MiB", n, guides, len(guide), livetv.GuideNamesMaxBytes>>20)
	t.Logf("| names held per guide channel | %d bytes (%d MiB a guide) |", perChannel, int64(len(guide))*perChannel>>20)
	t.Logf("| read one stored guide | %v |", readGuide.Round(time.Millisecond))
	t.Logf("| first suggestion read (reads and parses the guides) | %v | peak heap %d MiB over %d MiB before; %d MiB kept after | partial %v |",
		firstTook.Round(time.Millisecond), mib(peak.Load()-min(peak.Load(), base.HeapAlloc)), mib(base.HeapAlloc),
		mib(after.HeapAlloc-min(after.HeapAlloc, base.HeapAlloc)), first.Partial)
	t.Logf("| later reads, %d channels | median %v, p95 %v, slowest %v | %d offered something, %d partial |", len(took),
		took[len(took)/2].Round(time.Millisecond), took[len(took)*95/100].Round(time.Millisecond), took[len(took)-1].Round(time.Millisecond), offered, partial)
}

// seedSuggestionScale stores guides guide sources of shape's guide and a
// playlist source of shape's channels, and answers the guide and the
// channels' ids.
func seedSuggestionScale(t *testing.T, h *harness, store *epg.Store, shape tunerfixture.Large, guides int) ([]livetv.GuideChannel, []string) {
	t.Helper()
	ctx := context.Background()
	n := shape.Channels
	var guide []livetv.GuideChannel
	for _, c := range shape.Guide() {
		guide = append(guide, livetv.GuideChannel{Key: c.Key, DisplayNames: c.Names, Declarations: 1, Declared: c.Names[:1]})
	}
	for g := range guides {
		name, enabled := fmt.Sprintf("%sguide-%d", h.prefix, g), true
		source, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &enabled,
			Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ReplaceGuideChannels(ctx, source.ID, source.ConfigGeneration, guide); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordPublished(ctx, source.ID, source.ConfigGeneration, livetv.GuideStats{Channels: len(guide)}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); err != nil {
			t.Fatal(err)
		}
	}

	lineup := h.prefix + "lineup"
	if _, err := h.pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, lineup); err != nil {
		t.Fatal(err)
	}
	rows := make([][]any, 0, n)
	var ids []string
	for i := 1; i <= n; i++ {
		e := shape.LargeEntry(i)
		id := fmt.Sprintf("%sch-%d", h.prefix, i)
		ids = append(ids, id)
		rows = append(rows, []any{id, lineup, id, e.Name, strings.TrimSpace(e.GuideID), e.Name})
	}
	if _, err := h.pool.CopyFrom(ctx, pgx.Identifier{"tv_channels"}, []string{"id", "source_id", "source_channel_id", "name", "guide_id", "source_name"},
		pgx.CopyFromRows(rows)); err != nil {
		t.Fatal(err)
	}

	return guide, ids
}
