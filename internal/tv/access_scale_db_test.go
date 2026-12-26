package tv

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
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
			if _, err := f.repo.ReachOf(ctx, f.sourceID, "", nil, 50); err != nil {
				t.Fatal(err)
			}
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
	report("everyone")
	f.setMode(t, AccessRestricted)
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.sourceID})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID},
		AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.other, Group: "Group 1"}, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.other, Group: "Group 2"})
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.adult.ProfileID}, AccessTarget{Kind: AccessTargetCollection, CollectionID: picked})
	var rows int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_access_allowances`).Scan(&rows); err != nil || rows != 4 {
		t.Fatalf("allowance rows: %d, %v; want 4, none a channel", rows, err)
	}
	report("restricted")

	measureAccessEditor(t, f, perSource)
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

func measureAccessEditor(t *testing.T, f *accessFixture, perSource int) {
	t.Helper()
	ctx := t.Context()
	// Fill the editor with shared targets and read a page far past the first.
	const accounts = 2500
	prefix := f.prefix + "editor-"
	f.exec(t, `
		WITH created AS (
			INSERT INTO users(username, role)
			SELECT $1 || n, 'user' FROM generate_series(1, $2::int) n RETURNING id
		)
		INSERT INTO tv_access_allowances(user_id, target, source_id, source_group)
		SELECT id, CASE WHEN id % 3 = 0 THEN 'all' WHEN id % 3 = 1 THEN 'source' ELSE 'source_group' END,
			CASE WHEN id % 3 <> 0 THEN $3::text END, CASE WHEN id % 3 = 2 THEN 'Group 1' END
		FROM created`, prefix, accounts, f.sourceID)
	f.exec(t, `ANALYZE tv_access_allowances`)
	after := AccessSubjectKey{Rank: 1}
	if err := f.pool.QueryRow(ctx, `SELECT id FROM users WHERE starts_with(username, $1) ORDER BY id OFFSET 1999 LIMIT 1`, prefix).Scan(&after.UserID); err != nil {
		t.Fatal(err)
	}
	page := func(cursor *AccessSubjectKey) time.Duration {
		return medianAccessTime(func() {
			got, err := f.repo.ReachOf(ctx, f.sourceID, "", cursor, 50)
			if err != nil || !got.More || len(got.Items) != 50 || cursor != nil && got.Items[0].Subject.UserID <= cursor.UserID {
				t.Fatalf("reach page: %d subjects, more %v, %v", len(got.Items), got.More, err)
			}
		})
	}
	first, later := page(nil), page(&after)

	counted := &statements{}
	repo := NewRepository(f.tracedPool(t, counted))
	subject := AccessSubject{Kind: AccessSubjectUser, UserID: after.UserID}
	targets := make([]AccessTarget, MaxAllowances)
	source := f.sourceID
	var statementsPerWrite int64
	replace := medianAccessTime(func() {
		before := counted.n.Load()
		for i := range targets {
			targets[i] = AccessTarget{Kind: AccessTargetSourceGroup, SourceID: source, Group: fmt.Sprintf("Group %d", i)}
		}
		_, now, err := repo.ReplaceAllowanceSetIf(ctx, subject, targets, f.adminID, nil)
		if err != nil || len(now.Allowances) != MaxAllowances {
			t.Fatalf("replacement: %d allowances, %v", len(now.Allowances), err)
		}
		for _, a := range now.Allowances {
			if a.Target.SourceID != source || a.Channels != perSource/MaxAllowances {
				t.Fatalf("unexpected group in replacement: %+v", a)
			}
		}
		statementsPerWrite = counted.n.Load() - before
		if source == f.sourceID {
			source = f.other
		} else {
			source = f.sourceID
		}
	})
	t.Logf("Editor with %d accounts: reach p50 %v first page, %v after 2000 accounts, replacing %d groups p50 %v (%d statements)",
		accounts, first, later, MaxAllowances, replace, statementsPerWrite)
}
