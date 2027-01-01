package tv

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// TestAccessAtScaleDB measures what Live TV access costs on a lineup the
// size of a large one: about 17,600 made-up channels in two live sources,
// each channel with a program on air, read by a profile in everyone mode
// and in restricted mode through a group's source, an account's groups and
// a profile's collection. It then measures first and later pages of
// configured access, and a complete replacement of 200 allowances.
// It runs when SILO_TV_ACCESS_SCALE is set.
func TestAccessAtScaleDB(t *testing.T) {
	if os.Getenv("SILO_TV_ACCESS_SCALE") == "" {
		t.Skip("set SILO_TV_ACCESS_SCALE to measure")
	}
	f := newAccessFixture(t)
	ctx := context.Background()
	const perSource = 8800
	now := time.Now().UTC().Truncate(time.Hour)
	for i, source := range []string{f.sourceID, f.other} {
		f.exec(t, `
			INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, enabled, present, source_group)
			SELECT $1 || '-' || n, $2, $1 || '-' || n, (1000 * $3 + n)::text, 'Channel ' || n, true, true, 'Group ' || (n % 200)
			FROM generate_series(1, $4) AS n`, fmt.Sprintf("%sscale%d", f.prefix, i), source, i+1, perSource)
	}
	f.exec(t, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin)
		SELECT 'scale-' || c.id, c.id, $1, $2, 'Program of ' || c.name, 'xmltv'
		FROM tv_channels c WHERE starts_with(c.id, $3)`, now, now.Add(2*time.Hour), f.prefix+"scale")
	var hundred []string
	if err := f.pool.QueryRow(ctx, `SELECT array_agg(id) FROM (SELECT id FROM tv_channels WHERE source_id = $1 ORDER BY id LIMIT 100) c`, f.other).
		Scan(&hundred); err != nil {
		t.Fatal(err)
	}
	picked := f.addCollection(t, "scale-picked", hundred...)
	f.exec(t, `ANALYZE tv_channels`)
	f.exec(t, `ANALYZE tv_epg_programs`)

	guidePage := func(projector *Projector, scope access.Scope) func() {
		return func() {
			page, err := projector.GuidePage(ctx, scope, GuideQuery{Limit: 50, From: now, To: now.Add(3 * time.Hour)})
			if err != nil || len(page.Rows) == 0 {
				t.Fatalf("guide page: %d rows, %v", len(page.Rows), err)
			}
		}
	}
	cached := NewProjector(f.repo)
	cached.EnableLineupCache()
	adminList := func() {
		page, err := f.projector.AdminChannels().List(ctx, AdminChannelQuery{Limit: 50})
		if err != nil || len(page.Channels) == 0 {
			t.Fatalf("admin list: %v", err)
		}
	}
	report := func(mode string) {
		cold := medianAccessTime(guidePage(f.projector, f.adult))
		cached.Drop(DropAll)
		guidePage(cached, f.adult)()
		warm := medianAccessTime(guidePage(cached, f.adult))
		listed, _, err := f.projector.VisibleChannels(ctx, f.adult, ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		list := medianAccessTime(adminList)
		reach := medianAccessTime(func() {
			state, err := f.repo.AccessSnapshot(ctx, AccessFacts{LiveOffered: true})
			if err != nil {
				t.Fatal(err)
			}
			state.Holders(liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.sourceID})
		})
		live := medianAccessTime(func() {
			forgetLiveAnswers()
			if _, err := f.projector.LiveAccess(ctx, f.adult, hundred[0], time.Now(), 0); err != nil {
				t.Fatalf("live access: %v", err)
			}
		})
		t.Logf("%s: the profile sees %d channels; guide page p50 %v uncached, %v cached; admin channel list page p50 %v; who reaches a source p50 %v; live access p50 %v",
			mode, len(listed), cold, warm, list, reach, live)
	}
	report("all channels")
	f.give(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.sourceID},
		liveaccess.Target{Kind: liveaccess.TargetSourceGroup, SourceID: f.other, Group: "Group 1"}, liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: picked})
	report("chosen channels")
}

func medianAccessTime(read func()) time.Duration {
	var took []time.Duration
	for range 21 {
		start := time.Now()
		read()
		took = append(took, time.Since(start))
	}
	slices.Sort(took)
	return took[len(took)/2]
}
