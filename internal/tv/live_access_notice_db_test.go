package tv

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// TestUpgradeNoticeDB reads what the upgrade stored: who lost the most comes
// first, what was deleted since is left out, and once dismissed there is
// nothing to tell.
func TestUpgradeNoticeDB(t *testing.T) {
	f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dbtest.Own(t)))
	ctx := t.Context()
	if notice, err := f.repo.UpgradeNotice(ctx); err != nil || notice != nil {
		t.Fatalf("a server whose upgrade changed nothing tells %+v, %v", notice, err)
	}
	adult, child := f.addProfile(t, "adult", false), f.addProfile(t, "child", true)
	made := f.addCollection(t, "made", f.channelID)
	f.exec(t, `INSERT INTO tv_access_notice (content) VALUES (jsonb_build_object('no_live_streams', 3, 'collections', jsonb_build_array($1::text, 'deleted'), 'profiles', jsonb_build_array(
		jsonb_build_object('user_id', $2::int, 'profile_id', $3::text, 'child_ceiling', true, 'lost', jsonb_build_object('count', 1, 'ids', jsonb_build_array('deleted'))),
		jsonb_build_object('user_id', $2::int, 'profile_id', 'deleted', 'lost', jsonb_build_object('count', 9, 'ids', '[]'::jsonb)),
		jsonb_build_object('user_id', $4::int, 'profile_id', $5::text, 'lost', jsonb_build_object('count', 60, 'ids', jsonb_build_array($6::text))))))`,
		made, child.UserID, child.ProfileID, adult.UserID, adult.ProfileID, f.channelID)
	notice, err := f.repo.UpgradeNotice(ctx)
	if err != nil || notice == nil {
		t.Fatalf("the notice: %+v, %v", notice, err)
	}
	if len(notice.Collections) != 1 || notice.Collections[0].ID != made || notice.NoLiveStreams != 3 || notice.Total != 2 || len(notice.Profiles) != 2 {
		t.Fatalf("the notice = %+v; want the collection, the accounts without a stream and the two profiles that are there", notice)
	}
	first, second := notice.Profiles[0], notice.Profiles[1]
	if first.Profile != (liveaccess.ProfileKey{UserID: adult.UserID, ProfileID: adult.ProfileID}) || first.LostCount != 60 || len(first.Lost) != 1 || first.Lost[0].Name == "" || first.ProfileName == "" {
		t.Errorf("first is %+v, want the adult, who lost the most", first)
	}
	if !second.ChildCeiling || second.LostCount != 1 || len(second.Lost) != 0 {
		t.Errorf("second is %+v, want the child, its one channel deleted since", second)
	}
	if err := f.repo.DismissUpgradeNotice(ctx); err != nil {
		t.Fatal(err)
	}
	if notice, err := f.repo.UpgradeNotice(ctx); err != nil || notice != nil {
		t.Errorf("dismissed, it still tells %+v, %v", notice, err)
	}
}
