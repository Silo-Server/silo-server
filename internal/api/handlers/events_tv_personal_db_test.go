package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestAGrantedAppIsNotToldOfPersonalChannelsDB: the owner's own connection
// learns that a personal channel changed. One of an app the owner granted
// access to, which may not read personal channels, sees no change at all.
func TestAGrantedAppIsNotToldOfPersonalChannelsDB(t *testing.T) {
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	f.exec(`INSERT INTO server_settings (key, value) VALUES ('tv.enabled', 'true'), ('tv.personal_channels_enabled', 'true')
		ON CONFLICT (key) DO UPDATE SET value = 'true'`)
	account := f.account()
	f.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, 'owner', 'owner')`, account)
	h := &EventsHandler{}
	h.SetTVLineups(tv.NewProjector(f.repo))
	r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(access.SetScope(t.Context(), access.Scope{UserID: account, ProfileID: "owner"}))
	read := func(kind auth.SessionKind) tv.LineupMark {
		t.Helper()
		mark, err := h.tvLineup(r, &auth.Claims{UserID: account, Role: models.RoleUser, TokenType: auth.TokenTypeAccess, SessionID: "s", SessionKind: kind}, "owner")
		if err != nil {
			t.Fatal(err)
		}
		return mark
	}
	own, app := read(""), read(auth.SessionKindGrantedApp)
	f.exec(`INSERT INTO tv_personal_channels (id, user_id, profile_id, name, selector, ordering, seed, anchor_at) VALUES ('pc_x', $1, 'owner', 'Mine', '{}', 'added', 0, now())`, account)
	if now := read(""); now.ScheduleRevision == own.ScheduleRevision {
		t.Error("the owner is not told of a new personal channel")
	}
	if now := read(auth.SessionKindGrantedApp); now.ScheduleRevision != app.ScheduleRevision || now.Revision != app.Revision || now.Allowed {
		t.Errorf("a granted app saw %+v, then %+v", app, now)
	}
}
