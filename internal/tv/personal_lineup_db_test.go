package tv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
)

func TestPersonalLineupVisibilityDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	one, two := f.addProfile(t, "one", false), f.addProfile(t, "two", false)
	id := f.channelID
	group := f.addCollection(t, "shared", id)
	if err := f.projector.SetFavorite(ctx, one, id, true); err != nil {
		t.Fatal(err)
	}
	mark, err := f.projector.SetChannelHidden(ctx, one, id, true, new(false), "")
	if err != nil || mark == "" {
		t.Fatalf("mark = %q, %v", mark, err)
	}
	if _, err = f.projector.SetChannelHidden(ctx, one, id, false, new(true), mark); err != nil {
		t.Fatal(err)
	}
	if _, err = f.projector.SetChannelHidden(ctx, one, id, true, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = f.projector.SetChannelHidden(ctx, one, id, false, new(true), mark); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("undo after a new hide: %v", err)
	}
	if _, err := f.projector.SetChannelHidden(ctx, one, id, true, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.projector.SetChannelHidden(ctx, one, id, false, new(false), ""); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale show: %v", err)
	}
	ch, err := f.projector.VisibleChannel(ctx, one, id)
	if err != nil || !ch.Hidden || !ch.Favorite || ch.Listed {
		t.Fatalf("hidden favorite: %+v, %v", ch, err)
	}
	rows, _, err := f.projector.VisibleCollections(ctx, one, CollectionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rows {
		if c.ID == group {
			t.Fatal("empty collection listed")
		}
	}
	manage, _, err := f.projector.VisibleChannels(ctx, one, ChannelQuery{Manage: true, HiddenOnly: true})
	if err != nil || len(manage) != 1 || manage[0].ID != id {
		t.Fatalf("hidden channels: %+v %v", manage, err)
	}
	if err := f.projector.SetServerChannelsShown(ctx, one, false, new(true)); err != nil {
		t.Fatal(err)
	}
	future := f.addChannel(t, "New", true, "")
	ch, err = f.projector.VisibleChannel(ctx, one, future)
	if err != nil || ch.Listed || !ch.ServerHidden {
		t.Fatalf("new channel: %+v, %v", ch, err)
	}
	if err := f.projector.SetServerChannelsShown(ctx, one, true, new(false)); err != nil {
		t.Fatal(err)
	}
	ch, err = f.projector.VisibleChannel(ctx, one, id)
	if err != nil || ch.Listed || !ch.Hidden || !ch.Favorite {
		t.Fatalf("lost mark: %+v, %v", ch, err)
	}
	ch, err = f.projector.VisibleChannel(ctx, two, id)
	if err != nil || !ch.Listed || ch.Hidden || ch.Favorite {
		t.Fatalf("another profile: %+v, %v", ch, err)
	}
	child := f.addProfile(t, "child", true)
	f.grant(t, child, group)
	if _, err := f.projector.SetChannelHidden(ctx, child, future, true, nil, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ungranted: %v", err)
	}
	if _, err := f.projector.SetChannelHidden(ctx, child, id, true, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.projector.SetChannelHidden(ctx, child, id, false, nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalLineupPagingDB(t *testing.T) {
	f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t), 60))
	ctx := context.Background()
	one, two := f.addProfile(t, "one", false), f.addProfile(t, "two", false)
	f.exec(t, `INSERT INTO server_settings (key,value) VALUES ('tv.enabled','true'),('tv.personal_channels_enabled','true') ON CONFLICT(key) DO UPDATE SET value='true'`)

	id := "pc_" + f.prefix
	f.exec(t, `INSERT INTO tv_personal_channels (id,user_id,profile_id,name,selector,ordering,seed,anchor_at,build_state,built_revision,built_policy)
 VALUES ($1,$2,$3,'Comedies','{}','added',0,now(),'ready',1,$4)`, id, f.userID, one.ProfileID, personalPolicy(one))
	slotID := PersonalProgramPrefix + newProgramID()
	f.exec(t, `INSERT INTO tv_personal_programs (id,channel_id,start_at,end_at,title,file_id,origin)
 VALUES ($1,$2,$3,$4,'Evening show',$5,'scheduled')`, slotID, id, f.start, f.start.Add(time.Hour), f.fileIDs[0])
	f.projector.clock = func() time.Time { return f.start.Add(time.Minute) }
	limited := one
	limited.MaxPlaybackQuality = "1080p"
	detail, err := NewPersonalService(f.pool, nil, nil, nil).Get(ctx, limited, id)
	if err != nil || detail.BuildState != "pending" {
		t.Errorf("unrebuilt schedule after policy change: %s, %v", detail.BuildState, err)
	}
	filter := ChannelQuery{IncludePersonal: true}
	first, _, total, _, err := f.projector.VisibleChannelPage(ctx, one, filter, ListPosition{}, 1)
	if err != nil || total < 2 || len(first) != 1 || !first[0].Personal || first[0].ID != id {
		t.Fatalf("first page: %+v, %d, %v", first, total, err)
	}
	page, offset, _, _, err := f.projector.VisibleChannelPage(ctx, one, filter, ListPosition{Offset: 1}, 1)
	if err != nil || offset != 1 || len(page) != 1 || page[0].Personal {
		t.Fatalf("boundary: %+v %d %v", page, offset, err)
	}
	legacy, _, err := f.projector.VisibleChannels(ctx, one, ChannelQuery{})
	if err != nil || len(legacy) != total-1 {
		t.Fatalf("legacy: %+v %v", legacy, err)
	}
	at := f.projector.now()
	guide, err := f.projector.GuidePage(ctx, one, GuideQuery{ChannelQuery: filter, Limit: 2, From: at, To: at.Add(time.Minute)})
	if err != nil || len(guide.Rows) != 2 || len(guide.Rows[0].Cells) != 1 || guide.Rows[0].Cells[0].Program == nil || guide.Rows[0].Cells[0].Program.ID != slotID {
		t.Fatalf("mixed schedule: %+v, %v", guide, err)
	}
	now, err := f.projector.OnNow(ctx, one, OnNowQuery{ChannelQuery: filter, Limit: 2, At: at})
	if err != nil || len(now.Rows) != 2 || now.Rows[0].Now.Program == nil || now.Rows[0].Now.Program.ID != slotID {
		t.Fatalf("on now: %+v, %v", now, err)
	}
	found, _, err := f.projector.VisibleChannels(ctx, one, ChannelQuery{PersonalOnly: true, Search: "evening"})
	if err != nil || len(found) != 1 || found[0].Match == nil || found[0].Match.ProgramID != slotID {
		t.Fatalf("program search: %+v, %v", found, err)
	}
	if got, err := f.projector.VisibleProgram(ctx, one, slotID); err != nil || got.Channel.ID != id {
		t.Fatalf("detail: %+v, %v", got, err)
	}
	if _, err := f.projector.VisibleProgram(ctx, two, slotID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross profile detail: %v", err)
	}
	tune, err := f.projector.CanTune(ctx, one, id, at)
	if err != nil || tune.Program == nil || tune.Program.ID != slotID || tune.Position != time.Minute {
		t.Fatalf("tune: %+v, %v", tune, err)
	}
	if _, err := f.projector.CanTune(ctx, two, id, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross profile tune: %v", err)
	}
	if err := f.projector.SetFavorite(ctx, one, id, true); err != nil {
		t.Fatal(err)
	}
	if err := f.projector.SetFavorite(WithoutPersonalChannels(ctx), one, id, false); err != nil {
		t.Fatal(err)
	}
	own, _, err := f.projector.VisibleChannels(ctx, one, ChannelQuery{PersonalOnly: true, FavoritesOnly: true})
	if err != nil || len(own) != 1 || own[0].ID != id {
		t.Fatalf("own favorites: %+v, %v", own, err)
	}
	f.projector.EnableLineupCache()
	if _, err := f.projector.VisibleChannel(ctx, one, id); err != nil {
		t.Fatal(err)
	}
	before, err := f.projector.LineupMark(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE tv_personal_channels SET schedule_revision=schedule_revision+1 WHERE id=$1`, id)
	after, err := f.projector.LineupMark(ctx, one)
	if err != nil || before.Revision != after.Revision || before.ScheduleRevision == after.ScheduleRevision {
		t.Fatalf("schedule-only update: %v", err)
	}
	// An older replica can suspend and restore TV between worker polls.
	// It writes only the setting, without knowing about personal channels.
	for _, change := range []struct{ key, off, on string }{
		{SettingEnabled, "false", "true"},
		{SettingAccessMode, "restricted", "everyone"},
	} {
		for _, value := range []string{change.off, change.on} {
			f.exec(t, `INSERT INTO server_settings (key,value) VALUES ($1,$2)
				ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, change.key, value)
		}
		if _, err := f.projector.CanTune(ctx, one, id, at); !errors.Is(err, ErrNotFound) {
			t.Errorf("tuned a stale schedule after restoring %s: %v", change.key, err)
		}
		f.exec(t, `UPDATE tv_personal_channels SET build_state='ready',built_revision=revision,built_policy=$1 WHERE id=$2`, personalPolicy(one), id)
	}
	f.exec(t, `INSERT INTO server_settings(key,value) VALUES('tv.access_mode','restricted') ON CONFLICT (key) DO UPDATE SET value='restricted'`)
	grant := `INSERT INTO tv_access_allowances (user_id,profile_id,target) VALUES($1,$2,'all')`
	f.exec(t, grant, f.userID, one.ProfileID)
	f.exec(t, `UPDATE tv_personal_channels SET build_state='ready',built_revision=revision,built_policy=$1 WHERE id=$2`, personalPolicy(one), id)
	if _, err := f.projector.CanTune(ctx, one, id, at); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `DELETE FROM tv_access_allowances WHERE user_id=$1 AND profile_id=$2`, f.userID, one.ProfileID)
	f.exec(t, grant, f.userID, one.ProfileID)
	if _, err := f.projector.CanTune(ctx, one, id, at); !errors.Is(err, ErrNotFound) {
		t.Errorf("pre-suspension schedule was relisted: %v", err)
	}
	f.exec(t, `UPDATE tv_personal_channels SET build_state='ready',built_revision=revision,built_policy=$1 WHERE id=$2`, personalPolicy(one), id)
	if _, err := f.projector.VisibleChannel(ctx, one, id); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE user_profiles SET is_child=true WHERE id=$1`, one.ProfileID)
	if _, err := f.projector.OnNow(ctx, one, OnNowQuery{ChannelID: id, Limit: 1, At: at}); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked cached On Now: %v", err)
	}
	if _, err := f.projector.VisibleProgram(ctx, one, slotID); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked cached detail: %v", err)
	}
	if _, err := f.projector.CanTune(ctx, one, id, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("child tune: %v", err)
	}
}
