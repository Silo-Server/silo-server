package channellogo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// logoStoreFixture is a playlist source with three channels (one with a
// logo and a guide icon, one with only the icon, one with a logo and turned
// off) and a guide source, written by the stores that own them.
type logoStoreFixture struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher
	src    livetv.Source
	guide  livetv.GuideSource
	ids    map[string]string
}

func newLogoStoreFixture(t *testing.T) logoStoreFixture {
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
	prefix := fmt.Sprintf("channellogo-%d-", time.Now().UnixNano())
	sources, guides := sourcestore.New(pool, cipher), epg.NewStore(pool, cipher)

	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://lists.example/list")}}}
	src, err := sources.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new(prefix + "src"), Config: &config})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, src.ID) })
	guideConfig := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("http://guide.example/file")}}
	guide, err := guides.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(prefix + "guide"), Config: &guideConfig})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, guide.ID) })

	lineup := livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "id:both", KeyMethod: livetv.KeyChannelID, Name: "Both", Locator: livetv.NewSecret("http://media.example/1.ts"),
			Logo: livetv.NewSecret("http://img.example/both.png")},
		{Key: "id:icon", KeyMethod: livetv.KeyChannelID, Name: "Icon", Locator: livetv.NewSecret("http://media.example/2.ts")},
		{Key: "id:off", KeyMethod: livetv.KeyChannelID, Name: "Off", Locator: livetv.NewSecret("http://media.example/3.ts"),
			Logo: livetv.NewSecret("http://img.example/off.png")},
	}}
	if _, err := sources.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil {
		t.Fatal(err)
	}
	if err := guides.ReplaceGuideChannels(ctx, guide.ID, guide.ConfigGeneration, []livetv.GuideChannel{
		{Key: "g1", DisplayNames: []string{"G1"}, Icon: livetv.NewSecret("http://icons.example/g1.png")},
	}); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	rows, err := pool.Query(ctx, `SELECT source_channel_id, id FROM tv_channels WHERE source_id = $1`, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			t.Fatal(err)
		}
		ids[key] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	mapped := livetv.GuideMapping{GuideSourceID: guide.ID, ChannelKey: "g1", Match: livetv.GuideMatchID, Placeholder: 3600}
	if err := guides.SetMappings(ctx, map[string]livetv.GuideMapping{ids["id:both"]: mapped, ids["id:icon"]: mapped}); err != nil {
		t.Fatal(err)
	}
	// Sources start turned off; these are turned on, as in use.
	if _, err := pool.Exec(ctx, `UPDATE tv_sources SET enabled = true WHERE id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	// A refresh adds channels turned off; two of them are turned on.
	if _, err := pool.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE id = ANY($1)`, []string{ids["id:both"], ids["id:icon"]}); err != nil {
		t.Fatal(err)
	}

	return logoStoreFixture{pool: pool, cipher: cipher, src: src, guide: guide, ids: ids}
}

// The addresses are written by the stores that own them and read back here,
// so a change to how either store binds its ciphertext to its row shows as
// logos that silently stop.
func TestStoreReadsPlaylistLogoThenGuideIconDB(t *testing.T) {
	f := newLogoStoreFixture(t)
	ctx := context.Background()
	pool, cipher, src, guide, ids := f.pool, f.cipher, f.src, f.guide, f.ids
	got, err := NewStore(pool, cipher).Candidates(ctx, []string{ids["id:both"], ids["id:icon"], ids["id:off"]})
	if err != nil {
		t.Fatal(err)
	}
	stampOf := func(id string, origin Origin) string {
		t.Helper()
		got, err := NewStore(pool, cipher).Candidates(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range got[id] {
			if c.Origin == origin {
				return c.Stamp
			}
		}
		return ""
	}
	describe := func(list []Candidate) []string {
		var out []string
		for _, c := range list {
			out = append(out, string(c.Origin)+" "+c.Address.Reveal()+" "+c.SourceID)
		}
		return out
	}
	want := map[string][]string{
		ids["id:both"]: {"playlist http://img.example/both.png " + src.ID, "guide http://icons.example/g1.png " + guide.ID},
		ids["id:icon"]: {"guide http://icons.example/g1.png " + guide.ID},
	}
	if len(got) != len(want) {
		t.Errorf("answered %d channels, want %d: the turned-off one has none", len(got), len(want))
	}
	for id, w := range want {
		if d := describe(got[id]); strings.Join(d, "|") != strings.Join(w, "|") {
			t.Errorf("channel %s: %q, want %q", id, d, w)
		}
	}

	// A failure is held against a source as it was: its stamp changes with
	// an edit (config generation) and with a refresh.
	sourceStamp, guideStamp := stampOf(ids["id:both"], OriginPlaylist), stampOf(ids["id:both"], OriginGuide)
	if sourceStamp == "" || guideStamp == "" {
		t.Fatalf("stamps %q and %q", sourceStamp, guideStamp)
	}
	if _, err := pool.Exec(ctx, `UPDATE tv_sources SET config_generation = config_generation + 1 WHERE id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tv_epg_sources SET last_refresh_at = now() WHERE id = $1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	if stampOf(ids["id:both"], OriginPlaylist) != "" || stampOf(ids["id:both"], OriginGuide) == guideStamp {
		t.Error("obsolete playlist logo offered or guide stamp unchanged")
	}
	requests := SourceRequests{Sources: func() livetv.SourceStore { return sourcestore.New(pool, cipher) }}
	if _, err := requests.Request(ctx, got[ids["id:both"]][0]); !errors.Is(err, errSourceOff) {
		t.Errorf("queued logo from a prior generation accepted new configuration: %v", err)
	}
	// The icon commits with the channel list, even when the schedule
	// publish that follows is interrupted.
	guides := epg.NewStore(pool, cipher)
	requests.Guides = func() livetv.GuideStore { return guides }
	if _, err := pool.Exec(ctx, `UPDATE tv_epg_sources SET config_generation = config_generation + 1 WHERE id = $1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	if err := guides.ReplaceGuideChannels(ctx, guide.ID, guide.ConfigGeneration+1, []livetv.GuideChannel{{Key: "g1", Icon: livetv.NewSecret("https://icons.example/new.png")}}); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewStore(pool, cipher).Candidates(ctx, []string{ids["id:icon"]})
	if err != nil || len(fresh[ids["id:icon"]]) != 1 {
		t.Fatalf("replacement guide icon: %v", err)
	}
	if _, err := requests.Request(ctx, fresh[ids["id:icon"]][0]); err != nil {
		t.Errorf("committed guide icon before schedule publication: %v", err)
	}
	if _, err := requests.Request(ctx, got[ids["id:icon"]][0]); !errors.Is(err, errSourceOff) {
		t.Errorf("previous guide icon: %v", err)
	}
	// A channel with an uploaded logo shows that one, none of its source's.
	if _, err := pool.Exec(ctx, `UPDATE tv_channels SET artwork_ref = 'tv-channel-images/x/logo/original.webp' WHERE id = $1`, ids["id:both"]); err != nil {
		t.Fatal(err)
	}
	if got, err := NewStore(pool, cipher).Candidates(ctx, []string{ids["id:both"]}); err != nil || len(got) != 0 {
		t.Errorf("a channel with an uploaded logo: %v, %v", got, err)
	}

	// A disabled source's channels, as the viewer's lineup drops them, and a
	// disabled guide source's icons, have no logo.
	if _, err := pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = false WHERE id = $1`, guide.ID); err != nil {
		t.Fatal(err)
	}
	if stampOf(ids["id:icon"], OriginGuide) != "" {
		t.Error("a disabled guide source's icon is offered")
	}
	if _, err := pool.Exec(ctx, `UPDATE tv_sources SET enabled = false WHERE id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := NewStore(pool, cipher).Candidates(ctx, []string{ids["id:icon"]}); err != nil || len(got) != 0 {
		t.Errorf("a disabled source's channel: %v, %v", got, err)
	}
}

// A channel whose guide id is shared by unrelated channels (shared_id)
// names a guide channel it is not matched to: that channel's icon is not
// its logo.
func TestASharedGuideIDLendsNoIconDB(t *testing.T) {
	f := newLogoStoreFixture(t)
	ctx := context.Background()
	shared := livetv.GuideMapping{GuideSourceID: f.guide.ID, ChannelKey: "g1", Match: livetv.GuideMatchSharedID, Placeholder: 3600}
	if err := epg.NewStore(f.pool, f.cipher).SetMappings(ctx, map[string]livetv.GuideMapping{f.ids["id:icon"]: shared}); err != nil {
		t.Fatal(err)
	}
	got, err := NewStore(f.pool, f.cipher).Candidates(ctx, []string{f.ids["id:icon"]})
	if err != nil || len(got[f.ids["id:icon"]]) != 0 {
		t.Errorf("a shared_id channel's candidates: %v, %v; want none", got, err)
	}
}

// Warming reads a stamp for each source and guide source that is turned
// on, which changes with a refresh, an edit of the source and an edit of
// its channels (turning them on among them), and the channels a viewer can
// see of each, in about the guide's order.
func TestStoreAnswersWhatToWarmDB(t *testing.T) {
	f := newLogoStoreFixture(t)
	ctx := context.Background()
	store := NewStore(f.pool, f.cipher)
	srcKey, guideKey := "source:"+f.src.ID, "guide:"+f.guide.ID
	stamps := func() map[string]string {
		t.Helper()
		got, err := store.WarmStamps(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	channels := func(key string) []string {
		t.Helper()
		got, err := store.WarmChannels(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	before := stamps()
	if before[srcKey] == "" || before[guideKey] == "" {
		t.Fatalf("stamps %v; want both of the fixture's", before)
	}
	if _, listed := before["source:"+tv.ScheduledSourceID]; listed {
		t.Error("the scheduled channels' source is warmed; it has no logos to fetch")
	}
	both, icon, off := f.ids["id:both"], f.ids["id:icon"], f.ids["id:off"]
	for _, key := range []string{srcKey, guideKey} {
		if got := channels(key); !sameSet(got, []string{both, icon}) {
			t.Errorf("%s: %v, want the two channels turned on", key, got)
		}
	}

	// Turning a channel on changes its source's stamp, and warms it.
	if _, err := sourcestore.New(f.pool, f.cipher).SwitchSourceChannels(ctx, f.src.ID,
		livetv.ChannelSwitch{Enabled: true, ChannelIDs: []string{off}}); err != nil {
		t.Fatal(err)
	}
	after := stamps()
	if after[srcKey] == before[srcKey] {
		t.Error("turning a channel on left its source's stamp as it was")
	}
	if got := channels(srcKey); !sameSet(got, []string{both, icon, off}) {
		t.Errorf("after turning one on: %v", got)
	}
	// A refresh changes the stamp.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_epg_sources SET last_refresh_at = now() + interval '1 minute' WHERE id = $1`, f.guide.ID); err != nil {
		t.Fatal(err)
	}
	if stamps()[guideKey] == after[guideKey] {
		t.Error("a guide refresh left its stamp as it was")
	}

	// In about the guide's order: by number, as numbers.
	for id, number := range map[string]string{both: "10", icon: "9", off: "100"} {
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET number = $2 WHERE id = $1`, id, number); err != nil {
			t.Fatal(err)
		}
	}
	if got := channels(srcKey); strings.Join(got, ",") != strings.Join([]string{icon, both, off}, ",") {
		t.Errorf("order %v, want 9, 10, 100", got)
	}

	// A channel with an uploaded logo has nothing to fetch.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET artwork_ref = 'tv-channel-images/x/logo/original.webp' WHERE id = $1`, off); err != nil {
		t.Fatal(err)
	}
	if got := channels(srcKey); !sameSet(got, []string{both, icon}) {
		t.Errorf("with an uploaded logo: %v", got)
	}

	// A source or guide source turned off has no stamp and no channels.
	if _, err := f.pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = false WHERE id = $1`, f.guide.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.src.ID); err != nil {
		t.Fatal(err)
	}
	now := stamps()
	for _, key := range []string{srcKey, guideKey} {
		if _, listed := now[key]; listed {
			t.Errorf("%s is turned off and still has a stamp", key)
		}
		if got := channels(key); len(got) != 0 {
			t.Errorf("%s is turned off and still answers %v", key, got)
		}
	}
	if got := channels("source:no-such"); len(got) != 0 {
		t.Errorf("an unknown key: %v", got)
	}
}

func sameSet(a, b []string) bool {
	return strings.Join(slices.Sorted(slices.Values(a)), ",") == strings.Join(slices.Sorted(slices.Values(b)), ",")
}
