package tv

import (
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

// TestANewAccessGroupStartsWithoutLiveSourcesDB: a group an administrator
// creates has the virtual channels and no tuner or playlist, and one written
// without saying so has nothing.
func TestANewAccessGroupStartsWithoutLiveSourcesDB(t *testing.T) {
	f := newScheduleFixture(t)
	ctx := t.Context()
	group, err := access.NewGroupStore(f.pool).Create(ctx, access.CreateGroupInput{Name: fmt.Sprintf("new %d", time.Now().UnixNano())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.exec(t, `DELETE FROM access_groups WHERE id = $1`, group.ID) })
	var mode, targets, unset string
	if err := f.pool.QueryRow(ctx, `
		SELECT live_access, (SELECT string_agg(target, ',') FROM tv_access_targets WHERE access_group_id = g.id) FROM access_groups g WHERE id = $1`, group.ID).
		Scan(&mode, &targets); err != nil {
		t.Fatal(err)
	}
	if mode != "chosen" || targets != "virtual" {
		t.Errorf("a new group has %q of %q, want the virtual channels chosen", mode, targets)
	}
	if err := f.pool.QueryRow(ctx, `SELECT column_default FROM information_schema.columns WHERE table_name = 'access_groups' AND column_name = 'live_access'`).Scan(&unset); err != nil {
		t.Fatal(err)
	}
	if unset != "'none'::text" {
		t.Errorf("a group that says nothing of live access gets %s, want none", unset)
	}
}
